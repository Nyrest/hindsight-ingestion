package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Nyrest/hindsight-ingestion/internal/models"
	syncengine "github.com/Nyrest/hindsight-ingestion/internal/sync"
)

func TestDestinationValidationAndBinding(t *testing.T) {
	e := newEnv(t)
	id := makeTask(t, e, e.hsrv.URL, "notion")
	path := "/api/tasks/" + id
	var task map[string]any
	if code := e.do("GET", path, nil, &task); code != 200 || task["destinationType"] != "memory" || task["maxDeletePercent"] != float64(0) {
		t.Fatal(code, task)
	}
	for _, body := range []map[string]any{
		{"destinationType": "unknown"},
		{"destinationBankId": strings.Repeat("b", 256)},
		{"retainStrategy": strings.Repeat("r", 256)},
		{"destinationType": "knowledge", "knowledgeStrategy": strings.Repeat("k", 256)},
		{"maxDeletePercent": -1},
		{"maxDeletePercent": 101},
		{"customTags": []string{"team", " ingestion_task:other"}},
		{"knowledgeStrategy": "docs"},
		{"destinationType": "knowledge", "retainStrategy": "docs"},
		{"destinationType": "knowledge", "customMetadata": map[string]string{"author": "author"}},
		{"destinationType": "knowledge", "inlineMultimodalEnabled": true},
		{"destinationType": "knowledge", "observationScopeMode": "override"},
	} {
		if code := e.do("PATCH", path, body, nil); code != 422 {
			t.Fatalf("invalid edit %v returned %d", body, code)
		}
	}
	if code := e.do("PATCH", path, map[string]any{
		"destinationType": "knowledge", "knowledgeStrategy": " docs ", "maxDeletePercent": 20,
	}, &task); code != 200 || task["destinationType"] != "knowledge" || task["knowledgeStrategy"] != "docs" ||
		task["maxDeletePercent"] != float64(20) || task["policyRevision"] != float64(2) {
		t.Fatal(code, task)
	}
	if code := e.do("PATCH", "/api/settings", map[string]any{"observationScope": map[string]any{"rule": "shared"}}, nil); code != 200 {
		t.Fatal(code)
	}
	if code := e.do("GET", path, nil, &task); code != 200 || task["policyRevision"] != float64(2) {
		t.Fatal("global observation scope invalidated a knowledge task", code, task)
	}
	if code := e.do("PATCH", path, map[string]any{"knowledgeStrategy": "images"}, &task); code != 200 || task["policyRevision"] != float64(3) {
		t.Fatal("knowledge strategy change did not invalidate the policy", code, task)
	}
	// A crashed first run has not locked the bank yet.
	if err := e.db.Create(&models.TaskRun{ID: "interrupted", TaskID: id, Status: models.RunInterrupted}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Create(&models.HindsightOperation{ID: "pending", RunID: "interrupted", Status: "pending", Type: "knowledge_ingest", ClientRetries: 2, RetryCount: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if code := e.do("GET", path, nil, &task); code != 200 || task["destinationLocked"] != true || task["itemCount"] != float64(0) {
		t.Fatal("task view did not expose the pending destination lock", code, task)
	}
	var run struct {
		Operations []struct{ ClientRetries, RetryCount int }
	}
	if code := e.do("GET", "/api/runs/interrupted", nil, &run); code != 200 || len(run.Operations) != 1 ||
		run.Operations[0].ClientRetries != 2 || run.Operations[0].RetryCount != 1 {
		t.Fatal("retry counters are not independent", code, run)
	}
	if code := e.do("PATCH", path, map[string]any{"destinationType": "memory", "knowledgeStrategy": ""}, nil); code != 422 {
		t.Fatalf("pending write allowed a destination change, status %d", code)
	}
	credPath := "/api/credentials/" + task["destinationCredentialId"].(string)
	if code := e.do("PATCH", credPath, map[string]any{"config": map[string]any{"baseUrl": "https://other.invalid"}}, nil); code != 422 {
		t.Fatalf("pending write allowed changing the endpoint, status %d", code)
	}
	if code := e.do("PATCH", credPath, map[string]any{"config": map[string]any{"baseUrl": e.hsrv.URL + "/", "apiKey": "rotated"}}, nil); code != 200 {
		t.Fatalf("key rotation was blocked, status %d", code)
	}
}

func TestKnowledgeBankLifecycle(t *testing.T) {
	e := newEnv(t)
	const collection = "/v1/default/knowledge-banks"
	const bank = collection + "/bank"
	type item struct {
		ID       string   `json:"document_id"`
		Strategy string   `json:"strategy"`
		Text     string   `json:"text"`
		Tags     []string `json:"tags"`
		Status   string   `json:"status"`
		Parent   string   `json:"source_document_id"`
	}
	var mu sync.Mutex
	docs := map[string]item{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/version":
			io.WriteString(w, `{"api_version":"1.4.1","features":{"knowledge_banks":true,"file_upload_api":false}}`)
		case r.URL.Path == "/v1/default/banks":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == collection:
			io.WriteString(w, `{"banks":[{"bank_id":"bank","document_count":2}],"total":1}`)
		case r.URL.Path == bank+"/tags":
			io.WriteString(w, `{"items":[{"tag":"manual","count":1}],"total":1}`)
		case r.URL.Path == bank+"/ingest" || r.URL.Path == bank+"/files/ingest":
			var payload item
			if r.URL.Path == bank+"/ingest" {
				var body struct {
					Items []item `json:"items"`
					Async bool   `json:"async"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Items) != 1 || !body.Async || body.Items[0].Text != "hello" {
					t.Errorf("invalid text request %+v, err=%v", body, err)
					w.WriteHeader(400)
					return
				}
				payload = body.Items[0]
			} else {
				var body struct {
					Files []item `json:"files"`
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				defer r.MultipartForm.RemoveAll()
				if err := json.Unmarshal([]byte(r.FormValue("request")), &body); err != nil || len(body.Files) != 1 || len(r.MultipartForm.File["files"]) != 1 {
					t.Errorf("invalid file request %+v, err=%v", body, err)
					w.WriteHeader(400)
					return
				}
				payload = body.Files[0]
			}
			if payload.Strategy != "manuals" || !slices.Contains(payload.Tags, "manual") {
				t.Errorf("missing strategy or tags %+v", payload)
			}
			payload.Status = "ready"
			docs[payload.ID] = payload
			w.WriteHeader(202)
			json.NewEncoder(w).Encode(map[string]any{"document_ids": []string{payload.ID}, "operation_ids": []string{"op-" + payload.ID}})
		case strings.HasPrefix(r.URL.Path, bank+"/operations/"):
			io.WriteString(w, `{"status":"completed","operation_type":"knowledge_ingest"}`)
		case r.URL.Path == bank+"/documents":
			items := []item{}
			for _, doc := range docs {
				items = append(items, doc, item{ID: "child-" + doc.ID, Parent: doc.ID, Status: "ready", Tags: doc.Tags})
			}
			json.NewEncoder(w).Encode(map[string]any{"documents": items, "total": len(items)})
		case strings.HasPrefix(r.URL.Path, bank+"/documents/"):
			id := strings.TrimPrefix(r.URL.Path, bank+"/documents/")
			doc, found := docs[id]
			if !found {
				t.Errorf("unexpected document %s", id)
				w.WriteHeader(404)
				return
			}
			if r.Method == "DELETE" {
				delete(docs, id)
				w.WriteHeader(204)
				return
			}
			json.NewEncoder(w).Encode(doc)
		default:
			t.Errorf("unexpected upstream %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	dir := t.TempDir()
	for _, filename := range []string{"manual.md", "book.pdf"} {
		if err := os.WriteFile(filepath.Join(dir, filename), []byte("hello"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var dest, source, task, out map[string]any
	if code := e.do("POST", "/api/credentials", map[string]any{"name": "KB", "type": "hindsight", "config": map[string]any{"baseUrl": upstream.URL}}, &dest); code != 201 {
		t.Fatal(code, dest)
	}
	credPath := "/api/credentials/" + dest["id"].(string)
	if code := e.do("POST", credPath+"/test", nil, &out); code != 200 || out["ok"] != true || out["features"].(map[string]any)["knowledgeBanks"] != true {
		t.Fatal(code, out)
	}
	for method, suffix := range map[string]string{"POST": "/browse?destinationType=", "GET": "/tags?bankId=bank&destinationType="} {
		if code := e.do(method, credPath+suffix+"knowledge", nil, &out); code != 200 || len(out["items"].([]any)) != 1 {
			t.Fatal(code, out)
		}
		if code := e.do(method, credPath+suffix+"nonsense", nil, nil); code != 422 {
			t.Fatal("unknown destination was accepted", code)
		}
	}
	if code := e.do("POST", "/api/credentials", map[string]any{"name": "Files", "type": "filesystem", "config": map[string]any{"rootPath": dir}}, &source); code != 201 {
		t.Fatal(code, source)
	}
	if code := e.do("POST", "/api/tasks", map[string]any{
		"name": "manuals", "sourceType": "filesystem", "sourceCredentialId": source["id"],
		"destinationType": "knowledge", "destinationCredentialId": dest["id"], "destinationBankId": "bank",
		"knowledgeStrategy": "manuals", "customTags": []string{"manual"},
	}, &task); code != 201 {
		t.Fatal(code, task)
	}
	id := task["id"].(string)
	taskPath := "/api/tasks/" + id
	for mode, count := range []struct {
		path      string
		unchanged float64
	}{{"/run", 0}, {"/full-reconcile", 1}} {
		if mode == 1 {
			mu.Lock()
			delete(docs, syncengine.DocumentID("filesystem", id, "manual.md"))
			mu.Unlock()
		}
		if code := e.do("POST", taskPath+count.path, nil, &out); code != 202 {
			t.Fatal(code, out)
		}
		waitIdle(t, e.runs, id)
		if code := e.do("GET", "/api/runs/"+out["runId"].(string), nil, &out); code != 200 || out["status"] != "succeeded" || out["unchangedCount"] != count.unchanged {
			t.Fatal(code, out)
		}
		mu.Lock()
		n := len(docs)
		mu.Unlock()
		if n != 2 {
			t.Fatalf("expected two documents, found %d", n)
		}
	}
	if code := e.do("PATCH", taskPath, map[string]any{"destinationType": "memory", "knowledgeStrategy": ""}, nil); code != 422 {
		t.Fatalf("destination unlocked after successful run, status %d", code)
	}
	if code := e.do("DELETE", taskPath+"/documents", nil, &out); code != 200 || out["deletedCount"] != float64(2) {
		t.Fatal(code, out)
	}
}

func TestCleanupChecksDocumentOwner(t *testing.T) {
	e := newEnv(t)
	id := makeTask(t, e, e.hsrv.URL, "filesystem")
	tag := "ingestion_task:" + id
	docID := syncengine.DocumentID("filesystem", id, "source")
	var out map[string]any
	for _, test := range []struct {
		tags     []string
		owner    string
		expected int
	}{
		{[]string{tag}, "", 409},
		{[]string{tag}, "another-owner", 409},
		{[]string{tag, "ingestion_task:another-owner"}, id, 409},
		{[]string{tag, " INGESTION_TASK:another-owner "}, id, 409},
		{[]string{tag}, id, 200},
	} {
		md := map[string]any{"_ingestion_source_item_id": "source"}
		if test.owner != "" {
			md["_ingestion_task_id"] = test.owner
		}
		e.hs.mu.Lock()
		e.hs.docs[docID] = map[string]any{"tags": test.tags, "metadata": md}
		e.hs.mu.Unlock()
		if code := e.do("DELETE", "/api/tasks/"+id+"/documents", nil, &out); code != test.expected {
			t.Fatal(code, out, test)
		}
		e.hs.mu.Lock()
		_, present := e.hs.docs[docID]
		e.hs.mu.Unlock()
		if present != (test.expected == 409) {
			t.Fatal("unexpected document presence", present, test)
		}
	}
}

func TestCleanupRejectsConflictingSourceIdentity(t *testing.T) {
	e := newEnv(t)
	id := makeTask(t, e, e.hsrv.URL, "filesystem")
	docID := syncengine.DocumentID("filesystem", id, "source")
	if err := e.db.Create(&models.TaskItem{TaskID: id, SourceItemID: "source", DestinationDocumentID: docID, DestinationPresent: true}).Error; err != nil {
		t.Fatal(err)
	}
	e.hs.mu.Lock()
	e.hs.docs[docID] = map[string]any{
		"tags":     []string{"ingestion_task:" + id},
		"metadata": map[string]string{"_ingestion_task_id": id, "_ingestion_source_item_id": "other"},
	}
	e.hs.mu.Unlock()
	if code := e.do("DELETE", "/api/tasks/"+id+"/documents", nil, nil); code != 409 {
		t.Fatalf("ledger entry overrode conflicting source metadata: %d", code)
	}
	e.hs.mu.Lock()
	defer e.hs.mu.Unlock()
	if _, exists := e.hs.docs[docID]; !exists {
		t.Fatal("deleted document with conflicting source metadata")
	}
}

func TestReprocessTaskAction(t *testing.T) {
	e := newEnv(t)
	sharedID, _ := cloudAPITasks(t, e)
	kbID := makeTask(t, e, e.hsrv.URL, "filesystem")
	if c := e.do("PATCH", "/api/tasks/"+kbID, map[string]any{"destinationType": "knowledge"}, nil); c != 200 {
		t.Fatal(c)
	}
	for _, id := range []string{sharedID, kbID} {
		if c := e.do("POST", "/api/tasks/"+id+"/reprocess", nil, nil); c != 400 {
			t.Fatalf("unsupported reprocess accepted for %q, status %d", id, c)
		}
	}
	var calls atomic.Int32
	var documentID string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/default/banks/bank/documents/"+documentID+"/reprocess":
			calls.Add(1)
			io.WriteString(w, `{"success":true,"operation_id":"reprocess-doc"}`)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/operations/reprocess-doc"):
			io.WriteString(w, `{"status":"completed"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	id := makeTask(t, e, upstream.URL, "filesystem")
	documentID = syncengine.DocumentID("filesystem", id, "guide")
	if err := e.db.Create(&models.TaskItem{TaskID: id, SourceItemID: "guide", DestinationDocumentID: documentID, DestinationPresent: true, SyncedFingerprint: "confirmed"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&models.TaskState{}).Where("task_id = ?", id).Update("committed_cursor_json", "saved").Error; err != nil {
		t.Fatal(err)
	}
	var start map[string]string
	if c := e.do("POST", "/api/tasks/"+id+"/reprocess", nil, &start); c != 202 {
		t.Fatal(c, start)
	}
	waitIdle(t, e.runs, id)
	var run map[string]any
	if c := e.do("GET", "/api/runs/"+start["runId"], nil, &run); c != 200 || calls.Load() != 1 || run["status"] != "succeeded" ||
		run["syncMode"] != "reprocess" || run["cursorAfter"] != "saved" || run["updatedCount"] != float64(1) {
		t.Fatal(c, run)
	}
}

func TestCleanupWaitsForFileRetentionAndVerifiesMissingTags(t *testing.T) {
	e := newEnv(t)
	taskID := makeTask(t, e, e.hsrv.URL, "filesystem")
	path := "/api/tasks/" + taskID + "/documents"
	id := syncengine.DocumentID("filesystem", taskID, "manual.pdf")
	for _, row := range []any{
		&models.TaskRun{ID: "interrupted", TaskID: taskID, Status: models.RunInterrupted},
		&models.TaskItem{TaskID: taskID, SourceItemID: "manual.pdf", DestinationDocumentID: id, DestinationPresent: true, SyncedFingerprint: "old"},
		&models.HindsightOperation{ID: "receipt", RunID: "interrupted", Type: "file_retain", RemoteOperationID: "convert", Status: "pending", DocumentID: id, Fingerprint: "new"},
	} {
		if err := e.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"old", "new"} {
		e.hs.mu.Lock()
		e.hs.docs[id] = map[string]any{
			"metadata": map[string]string{"_ingestion_task_id": taskID, "_ingestion_fingerprint": version},
			"tags":     []string{"manual"},
		}
		e.hs.mu.Unlock()
		var out map[string]any
		if code := e.do("DELETE", path, nil, &out); code != 409 {
			t.Fatal("cleanup ignored unfinished conversion or missing task tag", version, code, out)
		}
		var op models.HindsightOperation
		if err := e.db.First(&op, "id = ?", "receipt").Error; err != nil || (op.Status == "completed") != (version == "new") {
			t.Fatal("wrong verification state", version, op.Status, err)
		}
	}
	// A previous delete may have succeeded after the browser disconnected.
	e.hs.mu.Lock()
	delete(e.hs.docs, id)
	e.hs.mu.Unlock()
	if code := e.do("DELETE", path, nil, nil); code != 200 {
		t.Fatal(code)
	}
	var item models.TaskItem
	if err := e.db.First(&item, "task_id = ?", taskID).Error; err != nil || item.DestinationPresent || item.SyncedFingerprint != "" {
		t.Fatal("stale ledger after confirmed remote absence", item, err)
	}
}
