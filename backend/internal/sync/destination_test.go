package sync_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
	"github.com/Nyrest/hindsight-ingestion/internal/sync"
)

func (h *harness) useDestination(dest sync.Destination) {
	h.engine.NewDestination = func(connectors.Credential) (sync.Destination, error) { return dest, nil }
}

func TestDestinationVideoRequiresKnowledgeAndOptIn(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		enabled bool
		want    int
	}{
		{"memory", true, 0},
		{"knowledge", false, 0},
		{"knowledge", true, 1},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			h := newHarness(t)
			policy, err := json.Marshal(connectors.FilePolicy{Videos: tc.enabled})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.db.Model(&h.task).Updates(map[string]any{"destination_type": tc.kind, "file_policy_mode": "override", "file_policy_json": string(policy)}).Error; err != nil {
				t.Fatal(err)
			}
			h.setDocs(map[string]fakeDoc{"a": {name: "clip.mp4", file: true, rev: "1", content: "fixture"}})
			preview, err := h.engine.DryRun(t.Context(), h.task.ID)
			if err != nil || preview.CreatedCount != tc.want {
				t.Fatalf("preview: %+v %v", preview, err)
			}
			run := h.run("")
			expectStatus(t, run, models.RunSucceeded)
			if run.CreatedCount != tc.want || len(h.dest.files) != tc.want {
				t.Fatalf("unexpected video upload: %+v", run)
			}
		})
	}
}

func (h *harness) ledgerEntry(id string) models.TaskItem {
	h.t.Helper()
	var row models.TaskItem
	if err := h.db.First(&row, "task_id = ? AND source_item_id = ?", h.task.ID, id).Error; err != nil {
		h.t.Fatal(err)
	}
	return row
}

type resettingRetryDest struct {
	*fakeDest
	retries int
}

func (d *resettingRetryDest) GetOperation(context.Context, string, string) (hindsight.OperationStatus, error) {
	// The service resets its own retry count each time a caller retries.
	return hindsight.OperationStatus{Status: "failed", RetryCount: 0}, nil
}

func (d *resettingRetryDest) RetryOperation(context.Context, string, string) error {
	d.retries++
	if d.retries > sync.OperationRetryLimit {
		return errors.New("test stopped an unbounded retry loop")
	}
	return nil
}

func TestDestinationRetryBudgetSurvivesRemoteReset(t *testing.T) {
	h := newHarness(t)
	dest := &resettingRetryDest{fakeDest: h.dest}
	h.useDestination(dest)
	h.setDocs(map[string]fakeDoc{"doc": {content: "body", rev: "1"}})
	run := h.run("")
	expectStatus(t, run, models.RunFailed)
	var op models.HindsightOperation
	if err := h.db.First(&op, "run_id = ? AND type = ?", run.ID, "retain").Error; err != nil {
		t.Fatal(err)
	}
	if dest.retries != sync.OperationRetryLimit || op.ClientRetries != dest.retries || op.RetryCount != 0 || op.Status != "failed" {
		t.Fatalf("attempts=%d, saved operation=%+v", dest.retries, op)
	}
	if h.state().CommittedCursorJSON != "" || h.ledgerEntry("doc").SyncedFingerprint != "" {
		t.Fatal("committed an unsuccessful retain")
	}
}

type lostRetryDest struct {
	*fakeDest
	checks, retries int
}

func (d *lostRetryDest) GetOperation(context.Context, string, string) (hindsight.OperationStatus, error) {
	d.checks++
	switch d.checks {
	case 1:
		return hindsight.OperationStatus{Status: "failed"}, nil
	case 2:
		return hindsight.OperationStatus{Status: "processing"}, nil
	default:
		return hindsight.OperationStatus{Status: "completed"}, nil
	}
}

func (d *lostRetryDest) RetryOperation(context.Context, string, string) error {
	d.retries++
	return io.ErrUnexpectedEOF
}

func TestDestinationLostRetryReceiptChecksRemoteState(t *testing.T) {
	h := newHarness(t)
	dest := &lostRetryDest{fakeDest: h.dest}
	h.useDestination(dest)
	h.setDocs(map[string]fakeDoc{"doc": {content: "body", rev: "1"}})
	run := h.run("")
	expectStatus(t, run, models.RunSucceeded)
	var op models.HindsightOperation
	if err := h.db.First(&op, "run_id = ?", run.ID).Error; err != nil {
		t.Fatal(err)
	}
	if dest.retries != 1 || dest.checks != 3 || op.ClientRetries != 1 || op.Status != "completed" || h.ledgerEntry("doc").SyncedFingerprint == "" {
		t.Fatalf("retry was not confirmed: retries=%d checks=%d op=%+v", dest.retries, dest.checks, op)
	}
}

type conversionDest struct {
	*fakeDest
	verified int
	retries  int
}

func (d *conversionDest) GetOperation(context.Context, string, string) (hindsight.OperationStatus, error) {
	return hindsight.OperationStatus{Status: "completed", OperationType: "file_convert_retain"}, nil
}

func (d *conversionDest) VerifyWrite(context.Context, string, string, string) (hindsight.OperationStatus, error) {
	return hindsight.OperationStatus{Status: "failed", ErrorMessage: "expected a known operation"}, nil
}

func (d *conversionDest) VerifyOperation(_ context.Context, _, id, marker string, op hindsight.OperationStatus) (hindsight.OperationStatus, error) {
	d.verified++
	if op.OperationType != "file_convert_retain" || marker == "" || marker != d.docs[id].Metadata["_ingestion_fingerprint"] {
		return hindsight.OperationStatus{Status: "failed", ErrorMessage: "invalid write verification marker"}, nil
	}
	if d.verified == 1 {
		return hindsight.OperationStatus{Status: "pending"}, nil
	}
	return hindsight.OperationStatus{Status: "failed", ErrorMessage: "downstream extraction failed"}, nil
}

func (d *conversionDest) RetryOperation(context.Context, string, string) error {
	d.retries++
	return errors.New("replaying conversion would queue a duplicate retain")
}

func TestDestinationWaitsForConvertedFileRetain(t *testing.T) {
	h := newHarness(t)
	dest := &conversionDest{fakeDest: h.dest}
	h.useDestination(dest)
	h.setDocs(map[string]fakeDoc{"file": {name: "manual.pdf", content: "bytes", rev: "1", file: true}})
	run := h.run("")
	expectStatus(t, run, models.RunFailed)
	row := h.ledgerEntry("file")
	if dest.verified != 2 || dest.retries != 0 || !strings.Contains(row.LastError, "downstream extraction failed") {
		t.Fatalf("verification calls=%d retries=%d error=%q", dest.verified, dest.retries, row.LastError)
	}
	if run.FailedCount != 1 || run.CreatedCount != 0 || h.state().CommittedCursorJSON != "" || row.SyncedFingerprint != "" {
		t.Fatal("reported successful ingestion before extraction finished")
	}
}

func TestDestinationKnowledgeSingleWritesAndUnchangedReceipt(t *testing.T) {
	h := newHarness(t)
	if err := h.db.Model(&h.task).Updates(map[string]any{
		"destination_type": "knowledge", "knowledge_strategy": "manuals", "custom_metadata_json": "{}",
	}).Error; err != nil {
		t.Fatal(err)
	}
	h.setDocs(map[string]fakeDoc{
		"a": {name: "guide.pdf", content: "converted", rev: "1"},
		"b": {name: "index.md", content: "index", rev: "1"},
	})
	var posts, polls atomic.Int32
	const prefix = "/v1/default/knowledge-banks/bank/"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + prefix + "ingest":
			posts.Add(1)
			var req struct {
				Items []struct {
					ID       string `json:"document_id"`
					Filename string `json:"filename"`
					Strategy string `json:"strategy"`
					Text     string `json:"text"`
				} `json:"items"`
				Async       bool   `json:"async"`
				OperationID string `json:"operation_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Items) != 1 || !req.Async || req.OperationID != "" {
				t.Errorf("invalid ingest envelope: %+v, %v", req, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			item := req.Items[0]
			if item.Strategy != "manuals" {
				t.Errorf("missing ingestion strategy: %+v", item)
			}
			ack := map[string][]string{"document_ids": {item.ID}, "operation_ids": {}}
			switch item.ID {
			case h.documentID("a"):
				if item.Filename != "guide.pdf.md" || item.Text != "converted" {
					t.Errorf("bad text projection: %+v", item)
				}
				ack["operation_ids"] = []string{"queued"}
			case h.documentID("b"):
				if item.Filename != "index.md" || item.Text != "index" {
					t.Errorf("bad text projection: %+v", item)
				}
				ack["unchanged_document_ids"] = []string{item.ID}
			default:
				t.Error("unexpected document", item.ID)
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(ack)
		case "GET " + prefix + "operations/queued":
			polls.Add(1)
			io.WriteString(w, `{"status":"completed","operation_type":"knowledge_ingest"}`)
		case "GET " + prefix + "documents/" + h.documentID("a"):
			json.NewEncoder(w).Encode(map[string]string{"document_id": h.documentID("a"), "status": "ready"})
		default:
			t.Errorf("unexpected KB request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, err := hindsight.NewClient(connectors.Credential{Config: map[string]any{"baseUrl": server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	h.useDestination(c)
	run := h.run("")
	expectStatus(t, run, models.RunSucceeded)
	if posts.Load() != 2 || polls.Load() != 1 || h.state().CommittedCursorJSON == "" {
		t.Fatalf("posts=%d polls=%d run=%+v", posts.Load(), polls.Load(), run)
	}
	for _, id := range []string{"a", "b"} {
		row := h.ledgerEntry(id)
		if row.SyncedFingerprint == "" || row.SyncedFingerprint != row.TargetFingerprint {
			t.Fatalf("unconfirmed document %s", id)
		}
	}
}

func TestDestinationDeleteLimitMatchesDryRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove string
		block  bool
	}{{"at limit", "e", false}, {"above limit", "de", true}, {"empty scan", "abcde", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.db.Model(&h.task).Update("max_delete_percent", 20).Error; err != nil {
				t.Fatal(err)
			}
			docs := map[string]fakeDoc{}
			for _, id := range "abcde" {
				docs[string(id)] = fakeDoc{content: "text", rev: string(id)}
			}
			h.setDocs(docs)
			expectStatus(t, h.run(""), models.RunSucceeded)
			cursor := h.state().CommittedCursorJSON
			for _, id := range tc.remove {
				delete(docs, string(id))
			}
			h.setDocs(docs)
			preview, err := h.runs.DryRun(t.Context(), h.task.ID)
			if err != nil || preview.DeletedCount != len(tc.remove) || strings.Contains(preview.Error, "20%") != tc.block {
				t.Fatalf("preview=%+v, err=%v", preview, err)
			}
			if len(h.dest.deleted) != 0 || h.state().CommittedCursorJSON != cursor {
				t.Fatal("dry run mutated the destination or cursor")
			}
			run := h.run(models.SyncFull)
			if tc.block {
				expectStatus(t, run, models.RunFailed)
				if !strings.Contains(run.ErrorMessage, "20%") || len(h.dest.deleted) != 0 || h.state().CommittedCursorJSON != cursor {
					t.Fatalf("guard allowed a partial delete or cursor advance: %+v", run)
				}
			} else {
				expectStatus(t, run, models.RunSucceeded)
				if run.DeletedCount != 1 || !slices.Equal(h.dest.deleted, []string{h.documentID("e")}) {
					t.Fatalf("deletion at threshold: %+v", run)
				}
			}
		})
	}
}

type inventoryDest struct {
	*fakeDest
	fail bool
}

func (d *inventoryDest) WalkTaskDocuments(_ context.Context, _, _ string, visit func(hindsight.Document) error) error {
	for id, doc := range d.docs {
		if err := visit(hindsight.Document{ID: id, Tags: doc.Tags}); err != nil {
			return err
		}
	}
	if d.fail {
		return errors.New("inventory truncated")
	}
	return nil
}

func TestDestinationFullReconcileRepairsMissingDocument(t *testing.T) {
	h := newHarness(t)
	dest := &inventoryDest{fakeDest: h.dest}
	h.useDestination(dest)
	docs := map[string]fakeDoc{"a": {rev: "1", content: "alpha"}, "b": {rev: "1", content: "beta"}}
	h.setDocs(docs)
	expectStatus(t, h.run(""), models.RunSucceeded)
	delete(dest.docs, h.documentID("b"))
	h.setDocs(docs)
	dest.fail = true
	expectStatus(t, h.run(models.SyncFull), models.RunFailed)
	if len(h.opened()) != 0 || len(dest.docs) != 1 {
		t.Fatal("incomplete remote inventory was used for updates")
	}
	dest.fail = false
	run := h.run(models.SyncFull)
	expectStatus(t, run, models.RunSucceeded)
	if run.UnchangedCount != 1 || !slices.Equal(h.opened(), []string{"b"}) || dest.docs[h.documentID("b")].Content != "beta" {
		t.Fatalf("repaired the wrong documents: opened=%v, run=%+v", h.opened(), run)
	}
}

func TestDestinationFailedRepairRetriesBelowCursor(t *testing.T) {
	h := newHarness(t)
	dest := &inventoryDest{fakeDest: h.dest}
	h.useDestination(dest)
	docs := map[string]fakeDoc{"a": {rev: "1", content: "alpha"}, "b": {rev: "2", content: "beta"}}
	h.setDocs(docs)
	expectStatus(t, h.run(""), models.RunSucceeded)
	delete(dest.docs, h.documentID("a"))
	dest.failNext = true
	expectStatus(t, h.run(models.SyncFull), models.RunFailed)
	h.setDocs(docs)
	run := h.run("")
	expectStatus(t, run, models.RunSucceeded)
	if !slices.Equal(h.opened(), []string{"a"}) || dest.docs[h.documentID("a")].Content != "alpha" || h.ledgerEntry("a").LastError != "" {
		t.Fatalf("failed repair hidden by cursor: opened=%v run=%+v", h.opened(), run)
	}
}

func TestDestinationDeletionLimitExcludesReferenceReleases(t *testing.T) {
	h, f := cloudHarness(t)
	if err := h.db.Model(&h.task).Update("max_delete_percent", 20).Error; err != nil {
		t.Fatal(err)
	}
	expectStatus(t, h.run(models.SyncFull), models.RunSucceeded)
	var row models.TaskItem
	if err := h.db.First(&row, "task_id = ?", h.task.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Upgraded installations may have two tasks referencing a legacy shared ID.
	row.TaskID = duplicateCloudTask(t, h).ID
	if err := h.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.records, f.total = nil, 0
	f.mu.Unlock()
	preview, err := h.engine.DryRun(t.Context(), h.task.ID)
	if err != nil || preview.Error != "" || preview.ReleasedCount != 1 || preview.DeletedCount != 0 {
		t.Fatal(preview, err)
	}
	run := h.run(models.SyncFull)
	expectStatus(t, run, models.RunSucceeded)
	if len(h.dest.deleted) != 0 || run.DeletedCount != 0 || len(h.dest.docs) != 1 {
		t.Fatal("released document still referenced by another task")
	}
}

type maintenanceDest struct {
	*fakeDest
	patched, reprocessed []string
}

func (d *maintenanceDest) PatchTags(_ context.Context, _, id, task string, oldTags, tags []string) (bool, error) {
	doc := d.docs[id]
	if task == "" || !slices.Equal(doc.Tags, oldTags) || !slices.Contains(tags, "ingestion_task:"+task) {
		return false, errors.New("wrong managed tag history")
	}
	doc.Tags = tags
	d.docs[id] = doc
	d.patched = append(d.patched, id)
	return true, nil
}

func (d *maintenanceDest) ReprocessDocument(_ context.Context, _, id string) (string, error) {
	d.reprocessed = append(d.reprocessed, id)
	d.opStatus["reprocess-"+id] = "completed"
	return "reprocess-" + id, nil
}

func TestDestinationPatchTagsWithoutReopeningSource(t *testing.T) {
	h := newHarness(t)
	dest := &maintenanceDest{fakeDest: h.dest}
	h.useDestination(dest)
	h.setDocs(map[string]fakeDoc{"a": {rev: "1", content: "alpha"}, "b": {rev: "1", content: "beta"}})
	expectStatus(t, h.run(""), models.RunSucceeded)
	if err := h.db.Model(&h.task).Updates(map[string]any{"custom_tags_json": `["team:b"]`, "reconcile_required": true}).Error; err != nil {
		t.Fatal(err)
	}
	h.setDocs(map[string]fakeDoc{"a": {rev: "1", content: "alpha"}, "b": {rev: "2", content: "changed"}})
	run := h.run("")
	expectStatus(t, run, models.RunSucceeded)
	if run.UpdatedCount != 2 || !slices.Equal(h.opened(), []string{"b"}) || !slices.Equal(dest.patched, []string{h.documentID("a")}) {
		t.Fatalf("opened=%v patched=%v run=%+v", h.opened(), dest.patched, run)
	}
	if tags := dest.docs[h.documentID("a")].Tags; !slices.Contains(tags, "team:b") || slices.Contains(tags, "team:a") {
		t.Fatal(tags)
	}
	if next := h.run(models.SyncFull); next.UnchangedCount != 2 || len(dest.patched) != 1 {
		t.Fatalf("patch did not persist: %+v", next)
	}
}

func TestDestinationReprocessKeepsSourceAndLedgerUntouched(t *testing.T) {
	h := newHarness(t)
	dest := &maintenanceDest{fakeDest: h.dest}
	h.useDestination(dest)
	h.setDocs(map[string]fakeDoc{"a": {rev: "1", content: "alpha"}})
	expectStatus(t, h.run(""), models.RunSucceeded)
	before, first := h.state(), h.ledgerEntry("a")
	h.setDocs(map[string]fakeDoc{"b": {rev: "2", content: "new"}})
	h.src.scanErr = errors.New("reprocess must not scan the source")
	run := h.run(models.SyncReprocess)
	expectStatus(t, run, models.RunSucceeded)
	after, last := h.state(), h.ledgerEntry("a")
	if run.UpdatedCount != 1 || !slices.Equal(dest.reprocessed, []string{h.documentID("a")}) || len(h.opened()) != 0 || len(dest.deleted) != 0 {
		t.Fatalf("reprocess changed source state: %+v", run)
	}
	if before.ScanGeneration != after.ScanGeneration || before.CommittedCursorJSON != after.CommittedCursorJSON ||
		run.CursorBefore != before.CommittedCursorJSON || run.CursorAfter != before.CommittedCursorJSON || first.SyncedFingerprint != last.SyncedFingerprint || first.LastSeenGeneration != last.LastSeenGeneration {
		t.Fatal("reprocess advanced a cursor or ledger item")
	}
}
