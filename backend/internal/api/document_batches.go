package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

const (
	bulkDeleteMin = 20
	bulkDeleteMax = 500
)

func (s *Server) deleteOwnedDocuments(ctx context.Context, task *models.Task, client *hindsight.Client, groups []hindsight.DeleteSelection, progress *documentCleanupProgress) (int, error) {
	deleted := 0
	canBulk := !client.IsKnowledge()
	for _, group := range groups {
		if canBulk && group.RunID != "" && len(group.IDs) >= bulkDeleteMin {
			used, err := s.deleteBatch(ctx, task, client, group)
			if errors.Is(err, hindsight.ErrBulkUnavailable) && !used {
				canBulk = false
			} else if err != nil {
				return deleted, err
			} else if used {
				deleted += len(group.IDs)
				for range group.IDs {
					progress.advance(true)
				}
				continue
			}
		}
		for _, id := range group.IDs {
			if err := client.DeleteDocument(ctx, task.DestinationBankID, id); err != nil {
				return deleted, err
			}
			deleted++
			progress.advance(true)
			if err := s.recordDocumentDeleted(ctx, task.ID, id); err != nil {
				return deleted, err
			}
		}
	}
	return deleted, nil
}

func (s *Server) deleteBatch(ctx context.Context, task *models.Task, client *hindsight.Client, group hindsight.DeleteSelection) (bool, error) {
	var runs int64
	if err := s.DB.WithContext(ctx).Model(&models.TaskRun{}).Where("id = ? AND task_id = ?", group.RunID, task.ID).Count(&runs).Error; err != nil || runs == 0 {
		return false, err
	}
	count, err := client.PreviewDelete(ctx, task.DestinationBankID, group)
	if err != nil {
		return false, err
	}
	if count != len(group.IDs) {
		return false, errDocumentOwnership
	}
	// A failed operation can commit a subset of its documents. A resumed sync
	// must verify or resend every affected item even if cleanup was interrupted.
	items := s.DB.WithContext(ctx).Model(&models.TaskItem{}).
		Where("task_id = ? AND destination_document_id IN ?", task.ID, group.IDs)
	if err := items.Update("synced_fingerprint", "").Error; err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Do not lose the receipt if the browser disconnects mid-request.
	submitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	remoteID, err := client.SubmitDelete(submitCtx, task.DestinationBankID, group)
	if err != nil {
		return true, err
	}
	op := models.HindsightOperation{
		ID: uuid.NewString(), RunID: group.RunID, RemoteOperationID: remoteID, Type: "bulk_delete", Status: "pending",
	}
	if err := s.DB.WithContext(submitCtx).Create(&op).Error; err != nil {
		return true, err
	}
	cancel()
	if err := s.waitForDelete(ctx, task.DestinationBankID, client, op); err != nil {
		return true, err
	}
	remaining, err := client.PreviewDelete(ctx, task.DestinationBankID, group)
	if err != nil {
		return true, err
	}
	if remaining != 0 {
		return true, fmt.Errorf("bulk delete left %d matching documents", remaining)
	}
	return true, s.DB.WithContext(ctx).Model(&models.TaskItem{}).
		Where("task_id = ? AND destination_document_id IN ?", task.ID, group.IDs).
		Updates(map[string]any{"destination_present": false, "synced_fingerprint": "", "last_error": ""}).Error
}

func (s *Server) waitForDelete(ctx context.Context, bankID string, client *hindsight.Client, op models.HindsightOperation) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	for delay := time.Second; ; delay = min(delay*2, 10*time.Second) {
		st, err := client.GetOperation(ctx, bankID, op.RemoteOperationID)
		if err != nil {
			return err
		}
		switch st.Status {
		case "pending", "processing", "retrying":
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		case "completed", "failed", "cancelled", "not_found":
			if err := s.DB.WithContext(ctx).Model(&op).Update("status", st.Status).Error; err != nil {
				return err
			}
			if st.Status != "completed" {
				return fmt.Errorf("bulk delete operation %s", st.Status)
			}
			return nil
		default:
			return fmt.Errorf("unexpected bulk delete operation status %q", st.Status)
		}
	}
}
