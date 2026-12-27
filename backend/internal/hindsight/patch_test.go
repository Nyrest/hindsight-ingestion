package hindsight

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

const ownedDocument = `{"id":"d","tags":["ingestion","source:git","ingestion_task:t","old","external"],"document_metadata":{"_ingestion_task_id":"t","_ingestion_source_type":"git"}}`

func TestPatchTagsOnlyChangesManagedTags(t *testing.T) {
	var writes atomic.Int32
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/default/banks/b/documents/d" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Method == http.MethodGet {
			io.WriteString(w, ownedDocument)
			return
		}
		if r.Method != http.MethodPatch {
			t.Errorf("unexpected method %s", r.Method)
		}
		writes.Add(1)
		var change map[string][]string
		if err := json.NewDecoder(r.Body).Decode(&change); err != nil || len(change) != 2 ||
			!slices.Equal(change["add_tags"], []string{"new"}) || !slices.Equal(change["remove_tags"], []string{"old"}) {
			t.Errorf("unexpected tag delta %v (%v)", change, err)
		}
		io.WriteString(w, `{"success":true}`)
	})
	previous := []string{"ingestion", "source:git", "ingestion_task:t", "old"}
	updated := []string{"new", "new"}
	if ok, err := client.PatchTags(t.Context(), "b", "d", "t", previous, updated); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := client.PatchTags(t.Context(), "b", "d", "t", previous, previous); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if writes.Load() != 1 {
		t.Fatal("expected only the changed tag set to issue a write")
	}
}

func TestPatchTagsRefusesConflictingIdentity(t *testing.T) {
	for _, doc := range []string{
		`{"id":"d","tags":["ingestion_task:t"]}`,
		`{"id":"d","tags":["ingestion_task:t"],"document_metadata":{"_ingestion_task_id":"other"}}`,
		`{"id":"d","tags":["ingestion_task:t","INGESTION_TASK:other"],"document_metadata":{"_ingestion_task_id":"t"}}`,
		`{"id":"d","tags":[],"document_metadata":{"_ingestion_task_id":"t"}}`,
	} {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("updated a foreign document: %s", doc)
			}
			io.WriteString(w, doc)
		})
		if ok, err := client.PatchTags(t.Context(), "b", "d", "t", nil, []string{"new"}); ok || err == nil {
			t.Fatalf("ownership error must stop fallback for %s", doc)
		}
	}
}

func TestPatchTagsFallback(t *testing.T) {
	for _, status := range []int{404, 405, 422, 501, 403, 502} {
		client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && status != http.StatusNotFound {
				io.WriteString(w, ownedDocument)
				return
			}
			w.WriteHeader(status)
		})
		ok, err := client.PatchTags(t.Context(), "b", "d", "t", nil, []string{"new"})
		if ok || (err != nil) != (status == 403 || status == 502) {
			t.Fatalf("unexpected fallback after %d: %t, %v", status, ok, err)
		}
	}
}

func TestReprocessDocument(t *testing.T) {
	var calls atomic.Int32
	client := testBankClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost {
			t.Error(r.Method)
		}
		switch r.URL.EscapedPath() {
		case "/v1/default/banks/b/documents/key%2Fdoc/reprocess":
			io.WriteString(w, `{"success":true,"operation_id":"op","items_count":1}`)
		case "/v1/default/banks/b/documents/d/reprocess":
			io.WriteString(w, `{"success":true}`)
		case "/v1/default/banks/b/documents/missing/reprocess":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error(r.URL)
		}
	})
	ctx := t.Context()
	if id, err := client.ReprocessDocument(ctx, "b", "key/doc"); id != "op" || err != nil {
		t.Fatal(id, err)
	}
	if id, err := client.ReprocessDocument(ctx, "b", "d"); id != "" || err == nil {
		t.Fatal("accepted missing operation ID")
	}
	if _, err := client.ReprocessDocument(ctx, "b", "missing"); !httpx.IsStatus(err, http.StatusNotFound) {
		t.Fatal(err)
	}
	kb := client.ForBankType("knowledge")
	if _, err := kb.ReprocessDocument(ctx, "b", "d"); err == nil {
		t.Fatal("knowledge banks do not support reprocessing")
	}
	if ok, err := kb.PatchTags(ctx, "b", "d", "t", nil, []string{"new"}); ok || err != nil {
		t.Fatal("expected a full upload fallback for knowledge banks")
	}
	if calls.Load() != 3 {
		t.Fatal("unexpected extra request")
	}
}
