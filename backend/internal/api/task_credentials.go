package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/models"
	"github.com/Nyrest/hindsight-ingestion/internal/runner"
)

var errTaskCredentialsChanged = errors.New("task credentials changed; reload credentials")

func destinationType(kind string) string {
	if kind == "" {
		return "memory"
	}
	return kind
}

func destinationQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	kind := destinationType(strings.TrimSpace(r.URL.Query().Get("destinationType")))
	if kind != "memory" && kind != "knowledge" {
		writeValidation(w, "Invalid destination type", map[string]string{"destinationType": "Select memory or knowledge"})
		return "", false
	}
	return kind, true
}

// A failed first run may have remote writes before destination_locked is set.
// Rebinding a task in that state could move its recovery or deletion to another bank.
// Reuse the same correlated query in task summaries and destination edits.
func destinationRuns(tx *gorm.DB) *gorm.DB {
	operations := tx.Model(&models.HindsightOperation{}).Select("1").
		Where("run_id = task_runs.id AND status NOT IN ?", []string{"cancelled", "not_found"})
	return tx.Model(&models.TaskRun{}).Select("1").
		Where("task_id = tasks.id").Where("status IN ? OR EXISTS (?)", runner.ActiveStatuses, operations)
}

func destinationInUse(tx *gorm.DB, taskIDs ...string) (bool, error) {
	for ids := range slices.Chunk(taskIDs, 500) {
		items := tx.Model(&models.TaskItem{}).Select("1").Where("task_id = tasks.id AND destination_present = ?", true)
		var found int
		err := tx.Model(&models.Task{}).Select("1").Where("id IN ?", ids).
			Where("EXISTS (?) OR EXISTS (?)", items, destinationRuns(tx)).Limit(1).Scan(&found).Error
		if err != nil || found != 0 {
			return found != 0, err
		}
	}
	return false, nil
}

func lockTaskCredentials(tx *gorm.DB, task *models.Task) error {
	ids := []string{task.DestinationCredentialID}
	if task.SourceCredentialID != "" {
		ids = append(ids, task.SourceCredentialID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var rows []models.Credential
	// Task writes and credential deletion use the same locks, in ID order.
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(ids) {
		return errTaskCredentialsChanged
	}
	return nil
}
