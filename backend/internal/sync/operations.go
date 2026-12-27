package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

func (r *runner) flushText() error {
	if len(r.textBuf) == 0 {
		return nil
	}
	batch := r.textBuf
	r.textBuf, r.textSz = nil, 0
	items := make([]hindsight.MemoryItem, 0, len(batch))
	keys := make([]string, 0, len(batch))
	for _, j := range batch {
		tags, md := r.documentTagsAndMetadata(j.item)
		scopes, err := r.resolvedObservationScope(j.item)
		if err != nil {
			return err
		}
		mi := hindsight.MemoryItem{
			Filename:          orEmpty(j.content.FileName, j.item.Name),
			ObservationScopes: scopes,
			Blocks:            j.content.Blocks,
			Content:           j.content.Text,
			Context:           j.content.Context,
			Metadata:          md,
			DocumentID:        j.row.DestinationDocumentID,
			Tags:              tags,
			Strategy:          r.task.RetainStrategy,
			UpdateMode:        "replace",
		}
		if r.knowledge() {
			mi.Strategy = r.task.KnowledgeStrategy
			if name := strings.ToLower(mi.Filename); name != "" && !strings.HasSuffix(name, ".md") && !strings.HasSuffix(name, ".txt") {
				mi.Filename += ".md"
			}
		} else {
			md["_ingestion_write_run"] = r.run.ID
		}
		if j.content.TimestampUnset {
			mi.Timestamp = "unset"
		} else if ts := pickTime(j.content.Timestamp, j.item.ModifiedAt); !ts.IsZero() {
			mi.Timestamp = ts.UTC().Format(time.RFC3339Nano)
		}
		items = append(items, mi)
		keys = append(keys, j.row.DestinationDocumentID+"\x00"+j.row.TargetFingerprint)
	}
	operationID := OperationID(r.run.ID, keys)
	intent, err := r.beginWrite(batch, operationID, "")
	if err != nil {
		return err
	}
	ops, err := r.dest.RetainBatch(r.ctx, r.task.DestinationBankID, items, operationID)
	if err != nil {
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		// A destination failure is run-fatal: no point continuing.
		return fmt.Errorf("hindsight retain: %w", r.rejectKnownFailure(intent, err))
	}
	if err := r.acknowledge(intent, ops, "retain"); err != nil {
		return err
	}
	for _, j := range batch {
		r.pending = append(r.pending, pendingItem{row: j.row, ops: ops})
	}
	r.logf("debug", "Submitted %d document(s) to Hindsight", len(batch))
	return r.maybeAwaitPending()
}

func (r *runner) retainFile(job retainJob, tags []string, md map[string]string) error {
	item, row, content := job.item, job.row, job.content
	defer content.Body.Close()
	if err := r.flushText(); err != nil {
		return err
	}
	name := content.FileName
	if name == "" {
		name = item.Name
	}
	mimeType := content.MIMEType
	if mimeType == "" {
		mimeType = item.MIMEType
	}
	meta := hindsight.FileMeta{
		DocumentID: row.DestinationDocumentID,
		Context:    content.Context,
		Metadata:   md,
		Tags:       tags,
		Strategy:   r.task.RetainStrategy,
	}
	if content.TimestampUnset {
		meta.Timestamp = "unset"
	} else if ts := pickTime(content.Timestamp, item.ModifiedAt); !ts.IsZero() {
		meta.Timestamp = ts.UTC().Format(time.RFC3339Nano)
	}
	body := io.Reader(content.Body)
	if r.maxSz > 0 {
		body = &limitedReader{r: content.Body, n: r.maxSz}
	}
	token := uuid.NewString()
	if r.knowledge() {
		meta.Strategy = r.task.KnowledgeStrategy
	} else {
		md["_ingestion_write_run"] = r.run.ID
		md["_ingestion_fingerprint"] = token
	}
	intent, err := r.beginWrite([]retainJob{job}, "", token)
	if err != nil {
		return err
	}
	ops, err := r.dest.RetainFile(r.ctx, r.task.DestinationBankID, meta, name, mimeType, body)
	if err != nil {
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		row.DestinationPresent = true
		row.SyncedFingerprint = ""
		return r.fail(row, item, fmt.Errorf("upload file: %w", r.rejectKnownFailure(intent, err)))
	}
	if err := r.acknowledge(intent, ops, "file_retain"); err != nil {
		return err
	}
	r.pending = append(r.pending, pendingItem{row: row, ops: ops})
	r.logf("debug", "Uploaded file %s", displayName(item))
	return nil
}

func (r *runner) operationRows(ops []string, typ string) []models.HindsightOperation {
	rows := make([]models.HindsightOperation, 0, len(ops))
	for _, op := range ops {
		rows = append(rows, models.HindsightOperation{
			ID: uuid.NewString(), RunID: r.run.ID, RemoteOperationID: op, Type: typ, Status: "pending",
		})
	}
	return rows
}

const pendingWindowSize = 500
const operationPollConcurrency = 4

type stagedPending struct {
	Row models.TaskItem
	Ops []string
}

func (r *runner) maybeAwaitPending() error {
	if len(r.pending) < pendingWindowSize {
		return nil
	}
	if r.task.SourceType == "email" {
		// IMAP FETCH literals must be consumed within their command deadline. Spill
		// metadata while reading mail; settle bounded windows after Scan returns.
		for _, p := range r.pending {
			if err := r.work.put("pending", p.row.SourceItemID, stagedPending{p.row, p.ops}); err != nil {
				return err
			}
		}
		r.pending = nil
		return nil
	}
	return r.awaitWindow()
}

// awaitPending settles the final window plus any metadata spooled during IMAP
// FETCH. Cursor advancement still occurs only after every window succeeds.
func (r *runner) awaitPending() error {
	if err := r.awaitWindow(); err != nil {
		return err
	}
	if err := r.work.each("pending", func(_ string, data []byte) error {
		var p stagedPending
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		r.pending = append(r.pending, pendingItem{row: p.Row, ops: p.Ops})
		if len(r.pending) >= pendingWindowSize {
			return r.awaitWindow()
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.awaitWindow(); err != nil {
		return err
	}
	_, err := r.work.db.ExecContext(r.ctx, "DELETE FROM work WHERE bucket='pending'")
	return err
}

// awaitWindow polls just this bounded group, then publishes its ledger rows.
func (r *runner) awaitWindow() error {
	if len(r.pending) == 0 {
		return nil
	}
	pollCtx, cancel := context.WithTimeout(r.ctx, OperationWaitTimeout)
	defer cancel()
	ids := map[string]bool{}
	for _, p := range r.pending {
		for _, id := range p.ops {
			ids[id] = true
		}
	}
	opIDs := make([]string, 0, len(ids))
	for id := range ids {
		opIDs = append(opIDs, id)
	}
	var opRows []models.HindsightOperation
	if len(opIDs) > 0 {
		if err := r.e.DB.WithContext(r.ctx).Where("run_id = ? AND remote_operation_id IN ? AND status <> ?", r.run.ID, opIDs, "completed").Find(&opRows).Error; err != nil {
			return err
		}
	}
	if len(opRows) > 0 {
		r.setStatus(models.RunWaitingOperations)
		r.logf("info", "Waiting for %d Hindsight operation(s)", len(opRows))
	}
	failedOps := map[string]string{}
	deadline := time.Now().Add(OperationWaitTimeout)
	delay := OperationPollInitial
	for len(opRows) > 0 {
		var still []models.HindsightOperation
		statuses := make([]hindsight.OperationStatus, len(opRows))
		pollErrors := make([]error, len(opRows))
		var polls errgroup.Group
		polls.SetLimit(operationPollConcurrency)
		for i, op := range opRows {
			polls.Go(func() error {
				statuses[i], pollErrors[i] = CheckOperation(pollCtx, r.dest, r.task.DestinationBankID, op)
				return nil
			})
		}
		_ = polls.Wait()
		updates := make([]models.HindsightOperation, 0, len(opRows))
		for i, op := range opRows {
			st, err := statuses[i], pollErrors[i]
			if err != nil {
				if r.ctx.Err() != nil {
					return r.ctx.Err()
				}
				r.logf("warn", "Operation status check failed: %v", err)
				still = append(still, op)
				continue
			}
			op.RetryCount = st.RetryCount
			switch st.Status {
			case "completed":
				op.Status = "completed"
			case "pending", "processing", "retrying":
				op.Status = st.Status
				still = append(still, op)
			case "failed":
				if op.ClientRetries < OperationRetryLimit && st.RetryCount < OperationRetryLimit && st.OperationType != "verification" {
					// The remote counter resets on POST /retry. Reserve a local
					// attempt before the call, even if its response goes missing.
					op.ClientRetries++
					if err := r.e.DB.WithContext(r.ctx).Model(&op).Update("client_retries", op.ClientRetries).Error; err != nil {
						return err
					}
					err := r.dest.RetryOperation(pollCtx, r.task.DestinationBankID, op.RemoteOperationID)
					if err == nil || !rejectedSubmission(err) || httpx.IsStatus(err, 409) {
						// The server may have accepted the retry even when its
						// response was lost. Keep the write fenced until we know.
						op.Status = "retrying"
						still = append(still, op)
						if err != nil {
							r.logf("warn", "Checking unconfirmed retry for Hindsight operation %s: %v", op.RemoteOperationID, err)
						} else {
							r.logf("warn", "Hindsight operation %s failed (%s); retrying", op.RemoteOperationID, st.ErrorMessage)
						}
						break
					}
				}
				op.Status = "failed"
				failedOps[op.RemoteOperationID] = orEmpty(st.ErrorMessage, "operation failed")
			default: // cancelled, not_found
				op.Status = st.Status
				failedOps[op.RemoteOperationID] = "operation " + st.Status
			}
			op.UpdatedAt = time.Now().UTC()
			updates = append(updates, op)
		}
		if len(updates) > 0 {
			if err := r.e.DB.WithContext(r.ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"status", "retry_count", "updated_at"})}).CreateInBatches(updates, 100).Error; err != nil {
				return err
			}
		}
		opRows = still
		if len(opRows) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d Hindsight operation(s)", len(opRows))
		}
		if err := sleepCtx(pollCtx, delay); err != nil {
			return err
		}
		delay = min(delay*2, OperationPollMax)
	}
	r.setStatus(models.RunRunning)

	now := time.Now().UTC()
	var rows []models.TaskItem
	for _, p := range r.pending {
		var failure string
		for _, op := range p.ops {
			if msg, bad := failedOps[op]; bad {
				failure = msg
			}
		}
		row := p.row
		if r.run.SyncMode == models.SyncReprocess {
			if failure != "" {
				r.run.FailedCount++
				r.recordFailure(row.SourceItemID, failure)
			} else {
				r.run.UpdatedCount++
			}
			continue
		}
		if failure != "" {
			r.run.FailedCount++
			r.recordFailure(row.SourceItemID, failure)
			row.LastError = truncate("Hindsight: "+failure, 2000)
			// The write may have partially landed; treat the document as
			// present so a later scope exit or disappearance deletes it
			// (deleting a missing document is a no-op). SyncedFingerprint
			// stays stale, so the item is retried.
			row.DestinationPresent = true
			r.logf("error", "Hindsight failed to ingest %s: %s", orEmpty(row.SourcePath, row.SourceName), failure)
		} else {
			if row.DestinationPresent {
				r.run.UpdatedCount++
			} else {
				r.run.CreatedCount++
			}
			row.DestinationPresent = true
			row.SyncedFingerprint = row.TargetFingerprint
			row.LastSyncedAt = &now
			row.LastError = ""
			if r.sharedDocs != nil {
				if err := r.sharedDocs.Confirm(r.ctx, row); err != nil {
					return err
				}
			}
		}
		rows = append(rows, row)
	}
	r.pending = nil
	return r.upsertRows(rows)
}
