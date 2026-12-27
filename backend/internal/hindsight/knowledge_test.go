package hindsight

import (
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
	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

func testBankClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := NewClient(connectors.Credential{Config: map[string]any{"baseUrl": srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestVersionCapabilities(t *testing.T) {
	t.Run("ingress", func(t *testing.T) {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/version" {
				t.Errorf("wrong probe: %q", r.URL.Path)
			}
			io.WriteString(w, `{"api_version":"1.4.1","features":{"knowledge_banks":true,"file_upload_api":false}}`)
		})
		f, err := client.Capabilities(t.Context())
		if err != nil || f.KnowledgeBanks == nil || !*f.KnowledgeBanks || f.FileUploadAPI == nil || *f.FileUploadAPI || f.BankConfigAPI != nil {
			t.Fatalf("incorrect features: %+v, %v", f, err)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/version" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, `{"api_version":"1.2.1"}`)
		})
		info, err := client.VersionInfo(t.Context())
		if err != nil || info.APIVersion != "1.2.1" || info.Features != (Features{}) {
			t.Fatalf("legacy version: %+v, %v", info, err)
		}
	})
	t.Run("permission denied", func(t *testing.T) {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/version" {
				t.Errorf("unexpected fallback after permission error: %q", r.URL.Path)
			}
			w.WriteHeader(http.StatusForbidden)
		})
		if _, err := client.Version(t.Context()); !httpx.IsStatus(err, http.StatusForbidden) {
			t.Fatal(err)
		}
	})
}

func TestKnowledgeBankDiscoveryAndOperations(t *testing.T) {
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/default/banks":
			io.WriteString(w, `{"banks":[{"bank_id":"memory"}],"total":1}`)
		case "GET /v1/default/knowledge-banks":
			if r.URL.Query().Get("offset") == "0" {
				io.WriteString(w, `{"banks":[{"bank_id":"docs","document_count":7}],"total":2}`)
			} else {
				io.WriteString(w, `{"banks":[{"bank_id":"manuals"}],"total":2}`)
			}
		case "GET /v1/default/knowledge-banks/docs/tags":
			if r.URL.Query().Get("q") != "topic:*" {
				t.Error("missing query")
			}
			io.WriteString(w, `{"items":[{"tag":"topic:hiking","count":6}],"total":1}`)
		case "GET /v1/default/knowledge-banks/docs/operations/id":
			io.WriteString(w, `{"status":"pending","operation_type":"knowledge_ingest","created_at":"2026-12-24T01:00:00Z","next_retry_at":"2026-12-25T02:00:00+00:00","result_metadata":{"document_id":"doc"}}`)
		case "POST /v1/default/knowledge-banks/docs/operations/id/retry":
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /v1/default/knowledge-banks/docs/documents/doc":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	kb := client.ForBankType("knowledge")
	if !kb.IsKnowledge() || client.IsKnowledge() || kb.ForBankType("memory").IsKnowledge() {
		t.Fatal("bank client selection leaked between task views")
	}
	banks, err := kb.ListBanks(ctx)
	if err != nil || len(banks) != 2 || banks[0].Name != "docs" || banks[0].DocumentCount != 7 {
		t.Fatal(banks, err)
	}
	memory, err := client.ListBanks(ctx)
	if err != nil || len(memory) != 1 || memory[0].BankID != "memory" {
		t.Fatal(memory, err)
	}
	page, err := kb.Tags(ctx, "docs", "topic:*", 100, 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Count != 6 {
		t.Fatal(page, err)
	}
	status, err := kb.GetOperation(ctx, "docs", "id")
	if err != nil || status.CreatedAt == nil || status.NextRetryAt == nil || status.ResultMetadata["document_id"] != "doc" || status.OperationType != "knowledge_ingest" {
		t.Fatal(status, err)
	}
	if err := kb.RetryOperation(ctx, "docs", "id"); err != nil {
		t.Fatal(err)
	}
	if err := kb.DeleteDocument(ctx, "docs", "doc"); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeIngestRequests(t *testing.T) {
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("expected POST")
		}
		switch r.URL.Path {
		case "/v1/default/knowledge-banks/b/ingest":
			var envelope map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
				t.Error(err)
			}
			var items []map[string]any
			if len(envelope) != 2 || string(envelope["async"]) != "true" || json.Unmarshal(envelope["items"], &items) != nil || len(items) != 3 {
				t.Errorf("unexpected request fields: %v", envelope)
				return
			}
			if it := items[0]; len(it) != 5 || it["document_id"] != "a" || it["text"] != "hello" || it["filename"] != "guide.md" || it["tags"] == nil || it["strategy"] != "custom" {
				t.Errorf("unexpected KB text: %v", it)
			}
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"document_ids":["a","b","c"],"operation_ids":["parent","parent"],"unchanged_document_ids":["b"]}`)
		case "/v1/default/knowledge-banks/b/files/ingest":
			if err := r.ParseMultipartForm(1024); err != nil {
				t.Error(err)
				return
			}
			defer r.MultipartForm.RemoveAll()
			var req map[string][]map[string]any
			if err := json.Unmarshal([]byte(r.FormValue("request")), &req); err != nil || len(req) != 1 || len(req["files"]) != 1 {
				t.Errorf("unexpected file options: %v", req)
				return
			}
			if options := req["files"][0]; len(options) != 3 || options["document_id"] != "doc" || options["strategy"] != "pdf" || options["tags"] == nil {
				t.Errorf("invalid file options: %v", options)
			}
			f, h, err := r.FormFile("files")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			data, err := io.ReadAll(f)
			if err != nil || string(data) != "bytes" || h.Filename != "manual.pdf" || h.Header.Get("Content-Type") != "application/pdf" {
				t.Errorf("invalid file part: %v %v", h, err)
			}
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"document_ids":["doc"],"operation_ids":[],"unchanged_document_ids":["doc"]}`)
		default:
			t.Errorf("unexpected path: %q", r.URL.Path)
		}
	}).ForBankType("knowledge")
	ctx := t.Context()
	items := []MemoryItem{
		{Content: "hello", Filename: "guide.md", DocumentID: "a", Context: "internal", Timestamp: "unset", Tags: []string{"tag"}, Metadata: map[string]string{"private": "source"}, Strategy: "custom", UpdateMode: "replace"},
		{Content: "two", DocumentID: "b"}, {Content: "three", DocumentID: "c"},
	}
	ops, err := client.RetainBatch(ctx, "b", items, "memory-only")
	if err != nil || !slices.Equal(ops, []string{"parent"}) {
		t.Fatal(ops, err)
	}
	meta := FileMeta{DocumentID: "doc", Context: "memory-only", Metadata: items[0].Metadata, Tags: []string{"tag"}, Strategy: "pdf"}
	ops, err = client.RetainFile(ctx, "b", meta, "manual.pdf", "application/pdf", strings.NewReader("bytes"))
	if err != nil || len(ops) != 0 {
		t.Fatal(ops, err)
	}
}

func TestRejectUnconfirmedIngest(t *testing.T) {
	for _, reply := range []ingestResponse{
		{DocumentIDs: []string{"doc"}},
		{DocumentIDs: []string{"doc"}, OperationIDs: []string{""}},
		{DocumentIDs: []string{"other"}, OperationIDs: []string{"id"}},
		{DocumentIDs: []string{"doc"}, UnchangedDocumentIDs: []string{"other"}},
		{DocumentIDs: []string{"doc"}, UnchangedDocumentIDs: []string{"doc", "doc"}},
		{DocumentIDs: []string{"doc"}, UnchangedDocumentIDs: []string{"doc"}, OperationIDs: []string{"id"}},
	} {
		if _, err := reply.knowledgeOperations([]string{"doc"}); err == nil {
			t.Errorf("accepted incomplete receipt: %+v", reply)
		}
	}
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"success":true,"operation_ids":[]}`)
	})
	ctx := t.Context()
	if _, err := client.RetainBatch(ctx, "b", []MemoryItem{{DocumentID: "doc", Content: "x"}}, "id"); err == nil {
		t.Error("accepted an asynchronous memory write without an operation ID")
	}
	if _, err := client.RetainFile(ctx, "b", FileMeta{DocumentID: "doc"}, "doc.pdf", "", strings.NewReader("x")); err == nil {
		t.Error("accepted a memory file without an operation ID")
	}
}

func TestKnowledgeNeverReplaysAmbiguousWrites(t *testing.T) {
	var posts atomic.Int32
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}).ForBankType("knowledge")
	items := []MemoryItem{{DocumentID: "d", Content: "body", Blocks: []connectors.ContentBlock{connectors.TextBlock("body")}}}
	if _, err := client.RetainBatch(t.Context(), "b", items, "id"); err == nil || posts.Load() != 0 {
		t.Fatal("inline blocks must be rejected before submitting")
	}
	items[0].Blocks = nil
	_, err := client.RetainBatch(t.Context(), "b", items, "id")
	if !httpx.IsStatus(err, http.StatusBadGateway) || posts.Load() != 1 {
		t.Fatal(posts.Load(), err)
	}
}

func TestTaskDocumentsUseBankSpecificPagination(t *testing.T) {
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("tags") != "ingestion_task:id" {
			t.Error("missing ownership tag")
		}
		switch r.URL.Path {
		case "/v1/default/banks/b/documents":
			if q.Get("tags_match") != "all_strict" {
				t.Error("missing strict memory tag condition")
			}
			if q.Get("cursor") == "" {
				io.WriteString(w, `{"items":[{"id":"m1","tags":["ingestion_task:id"],"document_metadata":{"version":"1"}}],"total":3,"next_cursor":"next+/="}`)
			} else {
				if q.Get("cursor") != "next+/=" || q.Has("offset") {
					t.Error("invalid cursor parameters")
				}
				io.WriteString(w, `{"items":[{"id":"m2","tags":["ingestion_task:id"]},{"id":"other","tags":[]}],"total":3}`)
			}
		case "/v1/default/knowledge-banks/b/documents":
			if q.Has("tags_match") || q.Has("cursor") {
				t.Error("memory parameters leaked to KB")
			}
			if q.Get("offset") == "0" {
				io.WriteString(w, `{"documents":[{"document_id":"k1","tags":["ingestion_task:id"],"status":"ready"}],"total":2}`)
			} else {
				io.WriteString(w, `{"documents":[{"document_id":"child","tags":["ingestion_task:id"],"source_document_id":"k1"}],"total":2}`)
			}
		default:
			t.Error(r.URL.Path)
		}
	})
	ctx := t.Context()
	docs, err := client.ListTaskDocuments(ctx, "b", "id")
	if err != nil || len(docs) != 2 || docs[0].ID != "m1" || docs[0].Metadata["version"] != "1" || docs[1].ID != "m2" {
		t.Fatal(docs, err)
	}
	kb := client.ForBankType("knowledge")
	docs, err = kb.ListTaskDocuments(ctx, "b", "id")
	if err != nil || len(docs) != 2 || docs[0].ID != "k1" || docs[0].Status != "ready" || docs[1].SourceDocumentID != "k1" {
		t.Fatal(docs, err)
	}
	sentinel := errors.New("stop")
	count := 0
	err = kb.WalkTaskDocuments(ctx, "b", "id", func(Document) error { count++; return sentinel })
	if !errors.Is(err, sentinel) || count != 1 {
		t.Fatal(count, err)
	}
}

func TestDocumentResponseIdentity(t *testing.T) {
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/v1/default/banks/b/documents/old":
			io.WriteString(w, `{"id":"old","retain_params":{"metadata":{"version":"1"}}}`)
		case "/v1/default/knowledge-banks/b/documents/k%2F1":
			io.WriteString(w, `{"document_id":"k/1","status":"failed","error":"unreadable"}`)
		case "/v1/default/knowledge-banks/b/documents/bad":
			io.WriteString(w, `{"document_id":"other"}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	doc, err := client.Document(ctx, "b", "old")
	if err != nil || doc.Metadata["version"] != "1" {
		t.Fatal(doc, err)
	}
	kb := client.ForBankType("knowledge")
	doc, err = kb.Document(ctx, "b", "k/1")
	if err != nil || doc.Status != "failed" || doc.Error != "unreadable" {
		t.Fatal(doc, err)
	}
	if _, err := kb.Document(ctx, "b", "bad"); err == nil {
		t.Error("mismatched document accepted")
	}
	if doc, err := kb.Document(ctx, "b", "missing"); err != nil || doc.ID != "" {
		t.Fatal(doc, err)
	}
}

func TestDeleteRequiresMatchingReceipt(t *testing.T) {
	for _, tc := range []struct {
		bankType, response string
		accepted           bool
	}{
		{"memory", `{"success":true,"document_id":"doc"}`, true},
		{"knowledge", `{"deleted":true}`, true},
		{"memory", `{"success":true,"document_id":"other"}`, false},
		{"memory", `{"success":false}`, false},
		{"knowledge", `{"deleted":false}`, false},
		{"knowledge", `{"success":true}`, false},
		{"memory", `<html>Sign in</html>`, false},
	} {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, tc.response)
		}).ForBankType(tc.bankType)
		if err := client.DeleteDocument(t.Context(), "bank", "doc"); (err == nil) != tc.accepted {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestRejectUnrelatedOperationReceipts(t *testing.T) {
	for _, response := range []string{
		`{"operation_id":"other","status":"completed"}`,
		`{"operation_id":"ours","id":"other","status":"completed"}`,
	} {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, response)
		})
		if _, err := client.GetOperation(t.Context(), "bank", "ours"); err == nil {
			t.Errorf("accepted %s", response)
		}
	}
}

func TestRejectIncompleteDocumentInventories(t *testing.T) {
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/knowledge-banks/"):
			io.WriteString(w, `{"documents":[]}`)
		case r.URL.Query().Get("cursor") == "":
			io.WriteString(w, `{"items":[{"id":"one","tags":["ingestion_task:t"]}],"total":2,"next_cursor":"next"}`)
		default:
			io.WriteString(w, `{"items":[],"total":2}`)
		}
	})
	for _, kind := range []string{"memory", "knowledge"} {
		docs, err := client.ForBankType(kind).ListTaskDocuments(t.Context(), "b", "t")
		if err == nil || docs != nil {
			t.Errorf("accepted partial %s inventory: %v, %v", kind, docs, err)
		}
	}
}
