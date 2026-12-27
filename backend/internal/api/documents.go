package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gorm.io/gorm"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
	"github.com/Nyrest/hindsight-ingestion/internal/sync"
)

var errPendingRetain = errors.New("Hindsight is still processing this task's documents; try again after processing finishes")
var errDocumentOwnership = errors.New("Document ownership could not be verified. Check conflicting ingestion_task tags and task records before retrying cleanup.")

type deleteDocumentsDTO struct {
	DeletedCount int `json:"deletedCount"`
}

func (s *Server) deleteTaskDocuments(w http.ResponseWriter, r *http.Request) {
	ctx, release, err := s.Runs.BeginMaintenance(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	defer release()
	var task models.Task
	if err := s.DB.WithContext(ctx).First(&task, "id = ?", r.PathValue("id")).Error; err != nil {
		s.fail(w, err)
		return
	}
	count, err := s.clearDocuments(ctx, &task)
	if err != nil {
		s.documentCleanupError(w, count, err)
		return
	}
	writeJSON(w, http.StatusOK, deleteDocumentsDTO{count})
}

func (s *Server) clearDocuments(ctx context.Context, task *models.Task) (int, error) {
	progress := &documentCleanupProgress{state: documentCleanupProgressDTO{Phase: "preparing"}}
	s.documentCleanups.Store(task.ID, progress)
	defer s.documentCleanups.Delete(task.ID)
	if err := s.pauseForCleanup(ctx, task); err != nil {
		return 0, err
	}
	if task.SourceType == connectors.SourceCloudflareCrawl {
		client, err := s.taskDestination(ctx, task)
		if err != nil {
			return 0, err
		}
		return s.clearSharedDocuments(ctx, task, client, progress)
	}
	if err := s.checkPendingRetains(ctx, task); err != nil {
		return 0, err
	}
	client, err := s.taskDestination(ctx, task)
	if err != nil {
		return 0, err
	}
	groups, total, err := s.ownedDocuments(ctx, task, client)
	if err != nil {
		return 0, err
	}
	progress.setTotal(total)
	deleted, err := s.deleteOwnedDocuments(ctx, task, client, groups, progress)
	if err != nil {
		return deleted, err
	}
	// A prior request may have deleted remotely but lost its local acknowledgment.
	if err := s.DB.WithContext(ctx).Model(&models.TaskItem{}).Where("task_id = ? AND destination_present = ?", task.ID, true).
		Updates(map[string]any{"destination_present": false, "synced_fingerprint": "", "last_error": ""}).Error; err != nil {
		return deleted, err
	}
	return deleted, nil
}

// A tag alone is insufficient. Check all candidates before deleting any of
// them. A memory document written before an interrupted ledger update can be
// identified by its protected metadata and deterministic document ID.
func (s *Server) ownedDocuments(ctx context.Context, task *models.Task, client *hindsight.Client) ([]hindsight.DeleteSelection, int, error) {
	var ids []string
	if err := s.DB.WithContext(ctx).Model(&models.TaskItem{}).Where("task_id = ? AND destination_present = ?", task.ID, true).
		Pluck("destination_document_id", &ids).Error; err != nil {
		return nil, 0, err
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		seen[id] = false
	}
	// Stream pages into bounded groups of IDs. Retaining the full metadata
	// of every remote document until verification finishes is unnecessary.
	var groups []hindsight.DeleteSelection
	lastGroup := make(map[string]int)
	total := 0
	collect := func(doc hindsight.Document) error {
		if doc.Status == "pending" || doc.Status == "processing" {
			return errPendingRetain
		}
		if client.IsKnowledge() && doc.SourceDocumentID != "" {
			// Knowledge extensions may split files. The server removes child
			// documents with the parent. Never delete a child separately.
			return nil
		}
		if duplicate, inLedger := seen[doc.ID]; duplicate {
			return nil
		} else if !ownsTaskDocument(task, doc, inLedger) {
			return errDocumentOwnership
		}
		seen[doc.ID] = true
		// Restrict async deletes to a single write run so that delayed
		// requests cannot select a replacement written by a later sync.
		runID := ""
		if !client.IsKnowledge() && doc.Metadata["_ingestion_task_id"] == task.ID {
			runID, _ = doc.Metadata["_ingestion_write_run"].(string)
		}
		idx, exists := lastGroup[runID]
		if !exists || len(groups[idx].IDs) >= bulkDeleteMax {
			idx = len(groups)
			lastGroup[runID] = idx
			groups = append(groups, hindsight.DeleteSelection{TaskID: task.ID, RunID: runID})
		}
		groups[idx].IDs = append(groups[idx].IDs, doc.ID)
		total++
		return nil
	}
	if err := client.WalkTaskDocuments(ctx, task.DestinationBankID, task.ID, collect); err != nil {
		return nil, 0, err
	}
	// A document missing from the filtered list may already have been
	// deleted, or it may have lost its task tag. Only the former is safe.
	for _, id := range ids {
		if seen[id] || id == "" {
			continue
		}
		doc, err := client.Document(ctx, task.DestinationBankID, id)
		if err != nil {
			return nil, 0, err
		}
		if doc.ID != "" {
			if err := collect(doc); err != nil {
				return nil, 0, err
			}
		}
	}
	return groups, total, nil
}

func ownsTaskDocument(task *models.Task, doc hindsight.Document, inLedger bool) bool {
	tagged := false
	for _, tag := range doc.Tags {
		if tag == "ingestion_task:"+task.ID {
			tagged = true
		} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tag)), "ingestion_task:") {
			return false
		}
	}
	if !tagged || doc.ID == "" {
		return false
	}
	if owner, present := doc.Metadata["_ingestion_task_id"]; present && owner != task.ID {
		return false
	}
	if source, present := doc.Metadata["_ingestion_source_type"]; present && source != task.SourceType {
		return false
	}
	item, present := doc.Metadata["_ingestion_source_item_id"]
	if present {
		id, ok := item.(string)
		if !ok || id == "" || doc.ID != sync.DocumentID(task.SourceType, task.ID, id) {
			return false
		}
	}
	return inLedger || (task.DestinationType != "knowledge" && present && doc.Metadata["_ingestion_task_id"] == task.ID)
}

func (s *Server) taskDestination(ctx context.Context, task *models.Task) (*hindsight.Client, error) {
	cred, err := s.Creds.Load(ctx, task.DestinationCredentialID)
	if err != nil {
		return nil, err
	}
	client, err := hindsight.NewClient(cred)
	if err != nil {
		return nil, err
	}
	return client.ForBankType(task.DestinationType), nil
}

func (s *Server) checkPendingRetains(ctx context.Context, task *models.Task) error {
	var ops []models.HindsightOperation
	if err := s.DB.WithContext(ctx).Where("run_id IN (?)", s.DB.Model(&models.TaskRun{}).Select("id").Where("task_id = ?", task.ID)).
		Where("status NOT IN ?", []string{"completed", "failed", "not_found", "cancelled"}).Find(&ops).Error; err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	client, err := s.taskDestination(ctx, task)
	if err != nil {
		return err
	}
	for _, op := range ops {
		status, err := sync.CheckOperation(ctx, client, task.DestinationBankID, op)
		if err != nil {
			return err
		}
		switch status.Status {
		case "completed", "failed", "not_found", "cancelled":
			if err := s.DB.WithContext(ctx).Model(&models.HindsightOperation{}).Where("id = ?", op.ID).Update("status", status.Status).Error; err != nil {
				return err
			}
		default:
			return errPendingRetain
		}
	}
	return nil
}

func (s *Server) pauseForCleanup(ctx context.Context, task *models.Task) error {
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(task).Updates(map[string]any{"enabled": false, "reconcile_required": true, "config_revision": gorm.Expr("config_revision + 1")}).Error; err != nil {
			return err
		}
		return tx.Model(&models.TaskState{}).Where("task_id = ?", task.ID).Updates(map[string]any{"committed_cursor_json": "", "last_full_reconcile_at": nil}).Error
	})
	if err == nil {
		s.Sched.RemoveTask(task.ID)
		task.Enabled = false
	}
	return err
}

func (s *Server) recordDocumentDeleted(ctx context.Context, taskID, documentID string) error {
	return s.DB.WithContext(ctx).Model(&models.TaskItem{}).Where("task_id = ? AND destination_document_id = ?", taskID, documentID).
		Updates(map[string]any{"destination_present": false, "synced_fingerprint": "", "last_error": ""}).Error
}

func (s *Server) documentCleanupError(w http.ResponseWriter, deleted int, err error) {
	if errors.Is(err, errPendingRetain) || errors.Is(err, errDocumentOwnership) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	s.Log.Warn("document cleanup failed", "deletedCount", deleted, "error", err)
	writeError(w, http.StatusBadGateway, "upstream", fmt.Sprintf("Document cleanup failed after deleting %d documents. The task was not deleted. Retry to finish cleanup.", deleted))
}

func (s *Server) credentialTags(w http.ResponseWriter, r *http.Request) {
	kind, valid := destinationQuery(w, r)
	if !valid {
		return
	}
	bankID := strings.TrimSpace(r.URL.Query().Get("bankId"))
	if bankID == "" {
		writeValidation(w, "Select a bank", map[string]string{"bankId": "Required"})
		return
	}
	cred, err := s.Creds.Load(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if cred.Type != hindsight.CredentialType {
		writeValidation(w, "Select a Hindsight credential", nil)
		return
	}
	client, err := hindsight.NewClient(cred)
	if err != nil {
		s.fail(w, err)
		return
	}
	limit, offset := pageParams(r)
	page, err := client.ForBankType(kind).Tags(r.Context(), bankID, r.URL.Query().Get("q"), limit, offset)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream", "Could not load tags from Hindsight")
		return
	}
	writeJSON(w, http.StatusOK, page)
}
