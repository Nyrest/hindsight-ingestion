package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

type tagPatcher interface {
	PatchTags(context.Context, string, string, string, []string, []string) (bool, error)
}

func (r *runner) patchTagsOnly(item connectors.SourceItem, row models.TaskItem, oldJSON string, tags []string, md map[string]string) (bool, error) {
	if r.knowledge() || r.sharedDocs != nil || r.reing || !row.DestinationPresent || row.LastError != "" || row.NeedsImageRetry ||
		oldJSON == "" || oldJSON == row.ManagedTagsJSON || row.SyncedFingerprint == "" {
		return false, nil
	}
	patcher, ok := r.dest.(tagPatcher)
	if !ok {
		return false, nil
	}
	if scopes, err := r.resolvedObservationScope(item); err != nil || len(scopes) > 0 {
		return false, err
	}
	var old []string
	// Recompute with the old tags. Any content or policy change must still
	// go through a normal retain, even if the task tags also changed.
	if json.Unmarshal([]byte(oldJSON), &old) != nil || row.SyncedFingerprint != r.itemFingerprint(item, old, md) {
		return false, nil
	}
	return patcher.PatchTags(r.ctx, r.task.DestinationBankID, row.DestinationDocumentID, r.task.ID, old, tags)
}

type reprocessor interface {
	ReprocessDocument(context.Context, string, string) (string, error)
}

// Reprocessing replays stored text at Hindsight. Never fetch a source,
// reconcile deletions, modify item fingerprints or advance the source cursor.
func (r *runner) reprocess() error {
	client, ok := r.dest.(reprocessor)
	if !ok || r.knowledge() || r.task.SourceType == connectors.SourceCloudflareCrawl {
		return errors.New("reprocessing requires a non-shared memory bank destination")
	}
	r.run.SyncMode = models.SyncReprocess
	r.run.CursorBefore = r.state.CommittedCursorJSON
	r.run.CursorAfter = r.state.CommittedCursorJSON
	r.logf("info", "Re-extracting memories from confirmed Hindsight documents")
	db := r.e.DB.WithContext(r.ctx)
	if err := db.Model(r.run).Update("cursor_before", r.run.CursorBefore).Error; err != nil {
		return err
	}
	last := ""
	for {
		var rows []models.TaskItem
		if err := db.Where("task_id = ? AND destination_present = ? AND synced_fingerprint <> '' AND source_item_id > ?", r.task.ID, true, last).
			Order("source_item_id").Limit(50).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		if err := r.checkTaskRevision(db); err != nil {
			return err
		}
		for _, row := range rows {
			last = row.SourceItemID
			r.run.DiscoveredCount++
			if row.LastError != "" || row.DestinationDocumentID != DocumentID(r.task.SourceType, r.task.ID, row.SourceItemID) {
				r.run.SkippedCount++
				continue
			}
			op, err := client.ReprocessDocument(r.ctx, r.task.DestinationBankID, row.DestinationDocumentID)
			if err != nil {
				return errors.Join(fmt.Errorf("reprocess %s: %w", row.SourceName, err), r.awaitWindow())
			}
			operations := r.operationRows([]string{op}, "reprocess")
			operations[0].DocumentID = row.DestinationDocumentID
			if err := db.Create(&operations).Error; err != nil {
				return err
			}
			r.pending = append(r.pending, pendingItem{row: row, ops: []string{op}})
		}
		if err := r.awaitWindow(); err != nil {
			return err
		}
		r.snapshot(false)
		if r.run.FailedCount != 0 {
			return fmt.Errorf("%d document(s) failed to reprocess", r.run.FailedCount)
		}
	}
	return nil
}
