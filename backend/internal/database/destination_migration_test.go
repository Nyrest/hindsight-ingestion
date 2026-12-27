package database_test

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/Nyrest/hindsight-ingestion/internal/database"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

func TestDestinationUpgradePreservesMemoryTask(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		checkDestinationUpgrade(t, "sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	})
	// As with other migration tests, use disposable databases only.
	for dialect, key := range map[string]string{"postgres": "TEST_POSTGRES_DSN", "mysql": "TEST_MYSQL_DSN"} {
		if dsn := os.Getenv(key); dsn != "" {
			t.Run(dialect, func(t *testing.T) { checkDestinationUpgrade(t, dialect, dsn) })
		}
	}
}

func checkDestinationUpgrade(t *testing.T, dialect, dsn string) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := database.Open(dialect, dsn, log)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := db.DB()
	defer conn.Close()

	// Recreate a locked, partially synced installation from before bank selection.
	task := models.Task{ID: uuid.NewString(), Name: "old", DestinationBankID: "notes", DestinationLocked: true, PolicyRevision: 5}
	row := models.TaskItem{TaskID: task.ID, SourceItemID: "one", DestinationDocumentID: "doc", DestinationPresent: true, SyncedFingerprint: "confirmed"}
	op := models.HindsightOperation{ID: uuid.NewString(), RunID: uuid.NewString(), RemoteOperationID: "remote", Type: "retain", Status: "pending", RetryCount: 2}
	for _, table := range []struct {
		value   any
		columns []string
	}{
		{&task, []string{"DestinationType", "KnowledgeStrategy", "MaxDeletePercent"}},
		{&row, []string{"ManagedTagsJSON"}},
		{&op, []string{"DocumentID", "Fingerprint", "ClientRetries"}},
	} {
		if err := db.Create(table.value).Error; err != nil {
			t.Fatal(err)
		}
		defer db.Delete(table.value)
		for _, column := range table.columns {
			if err := db.Migrator().DropColumn(table.value, column); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 2 {
		if err := database.Migrate(db); err != nil {
			t.Fatal(err)
		}
		var got models.Task
		if err := db.First(&got, "id = ?", task.ID).Error; err != nil {
			t.Fatal(err)
		}
		if got.DestinationType != "memory" || got.KnowledgeStrategy != "" || got.MaxDeletePercent != 0 ||
			!got.DestinationLocked || got.DestinationBankID != task.DestinationBankID || got.PolicyRevision != task.PolicyRevision {
			t.Fatalf("unexpected task after upgrade: %+v", got)
		}
		var item models.TaskItem
		if err := db.First(&item, "task_id = ? AND source_item_id = ?", task.ID, row.SourceItemID).Error; err != nil {
			t.Fatal(err)
		}
		if item.ManagedTagsJSON != "" || !item.DestinationPresent || item.DestinationDocumentID != row.DestinationDocumentID || item.SyncedFingerprint != row.SyncedFingerprint {
			t.Fatalf("unexpected ledger after upgrade: %+v", item)
		}
		var pending models.HindsightOperation
		if err := db.First(&pending, "id = ?", op.ID).Error; err != nil {
			t.Fatal(err)
		}
		if pending.ClientRetries != 0 || pending.RemoteOperationID != op.RemoteOperationID || pending.Status != op.Status || pending.RetryCount != op.RetryCount {
			t.Fatalf("unexpected operation after upgrade: %+v", pending)
		}
	}
}
