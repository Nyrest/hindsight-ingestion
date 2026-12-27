package sync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

func (r *runner) knowledge() bool { return r.task.DestinationType == "knowledge" }

func selectDestination(dest Destination, kind string) Destination {
	if c, ok := dest.(*hindsight.Client); ok {
		return c.ForBankType(kind)
	}
	return dest
}

type inventoryReader interface {
	WalkTaskDocuments(context.Context, string, string, func(hindsight.Document) error) error
}

// An explicit full reconciliation also repairs documents removed outside the
// sync service. Only publish the inventory after the very last page succeeded.
func (r *runner) inventoryDestination() error {
	reader, ok := r.dest.(inventoryReader)
	if !ok {
		return nil
	}
	err := reader.WalkTaskDocuments(r.ctx, r.task.DestinationBankID, r.task.ID, func(doc hindsight.Document) error {
		if r.knowledge() && doc.Status != "ready" {
			if doc.Status == "processing" || doc.Status == "pending" {
				return fmt.Errorf("knowledge document %s is still processing", doc.ID)
			}
			return nil
		}
		if doc.SourceDocumentID != "" {
			return nil
		}
		return r.work.put("remote", doc.ID, true)
	})
	r.checkRemote = err == nil
	return err
}

// Persist the ledger and the pending operation together before any bytes leave
// the process. KB and streamed uploads only receive a remote ID in the reply.
func (r *runner) beginWrite(batch []retainJob, requestID, token string) (models.HindsightOperation, error) {
	op := models.HindsightOperation{ID: uuid.NewString(), RunID: r.run.ID, RemoteOperationID: requestID, Type: "retain_intent", Status: "submitted"}
	if r.sharedDocs != nil {
		op.Status = "submitting"
	}
	if r.knowledge() || token != "" {
		op.Type = "file_intent"
		if r.knowledge() {
			op.Type = "knowledge_intent"
		}
		op.RemoteOperationID = ""
		op.DocumentID = batch[0].row.DestinationDocumentID
		op.Fingerprint = token
	}
	rows := make([]models.TaskItem, len(batch))
	for i, job := range batch {
		rows[i] = job.row
		rows[i].LastError = "Hindsight write has not been confirmed"
		rows[i].DestinationPresent = true
		rows[i].SyncedFingerprint = ""
	}
	err := r.e.DB.WithContext(r.ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(rows, 100).Error; err != nil {
			return err
		}
		if r.sharedDocs != nil {
			d := *r.sharedDocs
			d.DB = tx
			for _, row := range rows {
				if err := d.Confirm(r.ctx, row); err != nil {
					return err
				}
			}
		}
		return tx.Create(&op).Error
	})
	if err == nil {
		err = r.work.ledgerRows(rows)
	}
	return op, err
}

func (r *runner) acknowledge(intent models.HindsightOperation, ids []string, kind string) error {
	if r.knowledge() {
		kind = "knowledge_ingest"
	} else if len(ids) == 0 {
		return errors.New("asynchronous Hindsight write returned no operation ID")
	}
	rows := r.operationRows(ids, kind)
	for i := range rows {
		rows[i].DocumentID = intent.DocumentID
		rows[i].Fingerprint = intent.Fingerprint
	}
	return r.e.DB.WithContext(r.ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&intent).Error; err != nil {
			return err
		}
		// KB has explicitly returned unchanged_document_ids.
		if len(rows) == 0 {
			return nil
		}
		return tx.Create(&rows).Error
	})
}

func rejectedSubmission(cause error) bool {
	var he *httpx.HTTPError
	return errors.As(cause, &he) && he.Status >= 400 && he.Status < 500 && he.Status != 408
}

func (r *runner) rejectKnownFailure(op models.HindsightOperation, cause error) error {
	if rejectedSubmission(cause) {
		return errors.Join(cause, r.e.DB.WithContext(r.ctx).Model(&op).Update("status", "failed").Error)
	}
	return cause
}

type writeVerifier interface {
	VerifyWrite(context.Context, string, string, string) (hindsight.OperationStatus, error)
	VerifyOperation(context.Context, string, string, string, hindsight.OperationStatus) (hindsight.OperationStatus, error)
}

// CheckOperation is shared by normal polling, recovery and maintenance. A
// completed conversion may still have a separate retain waiting on the worker.
func CheckOperation(ctx context.Context, dest Destination, bankID string, op models.HindsightOperation) (hindsight.OperationStatus, error) {
	verifier, canVerify := dest.(writeVerifier)
	if op.Type == "knowledge_intent" || op.Type == "file_intent" {
		if !canVerify {
			return hindsight.OperationStatus{Status: "not_found"}, nil
		}
		st, err := verifier.VerifyWrite(ctx, bankID, op.DocumentID, op.Fingerprint)
		// With no receipt a request may never have reached Hindsight. Leave
		// the item's fingerprint stale so the next scan resubmits its content.
		if err == nil && st.Status == "pending" && st.ErrorMessage != "" && time.Since(op.CreatedAt) > OperationWaitTimeout {
			st.Status = "not_found"
		}
		return st, err
	}
	st, err := dest.GetOperation(ctx, bankID, op.RemoteOperationID)
	if err != nil || st.Status != "completed" || op.DocumentID == "" || (op.Type != "file_retain" && op.Type != "knowledge_ingest") {
		return st, err
	}
	if !canVerify {
		if st.OperationType == "file_convert_retain" {
			return hindsight.OperationStatus{Status: "failed", OperationType: "verification", ErrorMessage: "cannot verify the converted file"}, nil
		}
		return st, nil
	}
	st, err = verifier.VerifyOperation(ctx, bankID, op.DocumentID, op.Fingerprint, st)
	st.OperationType = "verification"
	if err == nil && st.Status == "pending" && st.ErrorMessage != "" && time.Since(op.CreatedAt) > OperationWaitTimeout {
		st.Status = "failed"
		st.ErrorMessage = "write verification timed out: " + st.ErrorMessage
	}
	return st, err
}
