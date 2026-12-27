package sync

import (
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

func (r *runner) checkTaskRevision(db *gorm.DB) error {
	var current models.Task
	if err := db.Select("id", "config_revision").First(&current, "id = ?", r.task.ID).Error; err != nil {
		return err
	}
	if current.ConfigRevision != r.task.ConfigRevision {
		return fmt.Errorf("%s task configuration changed during this run; deletion and state commit skipped", strings.ToUpper(r.task.SourceType))
	}
	return nil
}

func (r *runner) reconcileDeletions(complete bool) error {
	if err := r.checkTaskRevision(r.e.DB.WithContext(r.ctx)); err != nil {
		return err
	}
	if complete {
		last := ""
		for {
			var gone []models.TaskItem
			q := r.e.DB.WithContext(r.ctx).Where("task_id = ? AND last_seen_generation < ? AND destination_present = ?", r.task.ID, r.gen, true)
			if last != "" {
				q = q.Where("source_item_id > ?", last)
			}
			if err := q.Order("source_item_id").Limit(500).Find(&gone).Error; err != nil {
				return err
			}
			for _, row := range gone {
				row.DesiredMatch = false
				if err := r.queueDelete(row); err != nil {
					return err
				}
			}
			if len(gone) < 500 {
				break
			}
			last = gone[len(gone)-1].SourceItemID
		}
		count, err := r.work.count("delete")
		if err != nil {
			return err
		}
		// A shared reference release removes no remote document. Only
		// inspect the references if they could change the guard result.
		if r.sharedDocs != nil && r.deletionGuard(count) != nil {
			err := r.work.each("delete", func(_ string, data []byte) error {
				var row models.TaskItem
				if err := json.Unmarshal(data, &row); err != nil {
					return err
				}
				other, err := r.sharedDocs.OtherReferences(r.ctx, row)
				if err != nil {
					return err
				}
				if other {
					count--
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if err := r.deletionGuard(count); err != nil {
			return err
		}
		if err := r.e.DB.WithContext(r.ctx).Where("task_id = ? AND last_seen_generation < ? AND destination_present = ?", r.task.ID, r.gen, false).Delete(&models.TaskItem{}).Error; err != nil {
			return err
		}
	}
	return r.work.each("delete", func(_ string, data []byte) error {
		var row models.TaskItem
		if err := json.Unmarshal(data, &row); err != nil {
			return err
		}
		if err := r.checkTaskRevision(r.e.DB.WithContext(r.ctx)); err != nil {
			return err
		}
		sharedReference := false
		if r.sharedDocs != nil {
			var err error
			sharedReference, err = r.sharedDocs.OtherReferences(r.ctx, row)
			if err != nil {
				return err
			}
		}
		if !sharedReference {
			if err := r.dest.DeleteDocument(r.ctx, r.task.DestinationBankID, row.DestinationDocumentID); err != nil {
				if r.ctx.Err() != nil {
					return r.ctx.Err()
				}
				return fmt.Errorf("delete %s from Hindsight: %w", row.DestinationDocumentID, err)
			}
			if r.sharedDocs != nil {
				if err := r.sharedDocs.Forget(r.ctx, row.DestinationDocumentID); err != nil {
					return err
				}
			}
		}
		if sharedReference {
			r.logf("info", "Released shared reference: %s", row.SourcePath)
		} else {
			r.run.DeletedCount++
			r.logf("info", "Deleted %s from Hindsight", orEmpty(row.SourcePath, orEmpty(row.SourceName, row.SourceItemID)))
		}
		row.DestinationPresent = false
		row.SyncedFingerprint = ""
		if row.LastSeenGeneration < r.gen && complete {
			// Item vanished from the source: drop it from the ledger.
			if err := r.e.DB.WithContext(r.ctx).Where("task_id = ? AND source_item_id = ?", row.TaskID, row.SourceItemID).
				Delete(&models.TaskItem{}).Error; err != nil {
				return err
			}
			return nil
		}
		if err := r.saveRow(row); err != nil {
			return err
		}
		return nil
	})
}

func (r *runner) queueSeen(row models.TaskItem) error {
	r.seen = append(r.seen, row)
	if len(r.seen) >= ledgerFlushSize {
		return r.flushSeen()
	}
	return nil
}

func (r *runner) flushSeen() error {
	if len(r.seen) == 0 {
		return nil
	}
	rows := r.seen
	r.seen = nil
	return r.upsertRows(rows)
}

func (r *runner) saveRow(row models.TaskItem) error { return r.upsertRows([]models.TaskItem{row}) }

func (r *runner) upsertRows(rows []models.TaskItem) error {
	if len(rows) == 0 {
		return nil
	}
	err := r.e.DB.WithContext(r.ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "task_id"}, {Name: "source_item_id"}},
		UpdateAll: true,
	}).CreateInBatches(rows, 100).Error
	if err != nil {
		return err
	}
	return r.work.ledgerRows(rows)
}

func (r *runner) deletionGuard(count int) error {
	limit := r.task.MaxDeletePercent
	if limit > 0 && r.priorPresent > 0 && count*100 > r.priorPresent*limit {
		return fmt.Errorf("deletion paused: %d of %d documents exceed the %d%% limit; review the source and filters before changing the limit", count, r.priorPresent, limit)
	}
	return nil
}

func (r *runner) hasFailedItems() bool { return r.priorFailures }

// loadLedger copies bounded pages to disk, avoiding per-item application DB queries.
func (r *runner) loadLedger() error {
	var err error
	r.work, err = newWorkingSet(r.ctx)
	if err != nil {
		return err
	}
	lastID := ""
	for {
		var batch []models.TaskItem
		q := r.e.DB.WithContext(r.ctx).Where("task_id = ?", r.task.ID)
		if lastID != "" {
			q = q.Where("source_item_id > ?", lastID)
		}
		if err := q.Order("source_item_id").Limit(1000).Find(&batch).Error; err != nil {
			return err
		}
		for _, row := range batch {
			if row.DestinationPresent {
				r.priorPresent++
			}
			if row.LastError != "" {
				r.priorFailures = true
			}
		}
		if err := r.work.ledgerRows(batch); err != nil {
			return err
		}
		if len(batch) < 1000 {
			return nil
		}
		lastID = batch[len(batch)-1].SourceItemID
	}
}
