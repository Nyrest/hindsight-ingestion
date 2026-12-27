package hindsight

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
)

func verificationClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(connectors.Credential{Config: map[string]any{"baseUrl": server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestVerifyWrite(t *testing.T) {
	for _, tc := range []struct {
		name, kind, body, want string
	}{
		{"unavailable", "memory", "", "pending"},
		{"stale", "memory", `{"id":"doc","document_metadata":{"_ingestion_fingerprint":"old"}}`, "pending"},
		{"new", "memory", `{"id":"doc","document_metadata":{"_ingestion_fingerprint":"write"}}`, "completed"},
		{"missing metadata", "memory", `{"id":"doc"}`, "pending"},
		{"wrong document", "memory", `{"id":"other","document_metadata":{"_ingestion_fingerprint":"write"}}`, "error"},
		{"ready", "knowledge", `{"document_id":"doc","status":"ready"}`, "completed"},
		{"processing", "knowledge", `{"document_id":"doc","status":"processing"}`, "processing"},
		{"unknown", "knowledge", `{"document_id":"doc","status":"unsupported"}`, "failed"},
		{"failed", "knowledge", `{"document_id":"doc","status":"failed","error":"parser failed"}`, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := verificationClient(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/documents/doc") {
					t.Errorf("unexpected request: %s", r.URL)
				}
				if tc.body == "" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				io.WriteString(w, tc.body)
			}).ForBankType(tc.kind)
			got, err := client.VerifyWrite(t.Context(), "bank", "doc", "write")
			if tc.want == "error" {
				if err == nil {
					t.Fatalf("wrong document accepted: %+v", got)
				}
				return
			}
			if err != nil || got.Status != tc.want || (tc.want == "failed" && got.ErrorMessage == "") {
				t.Fatalf("verification=%+v, error=%v", got, err)
			}
		})
	}
}

func completedConversion() OperationStatus {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return OperationStatus{Status: "completed", OperationType: "file_convert_retain", CompletedAt: &at}
}

func TestConversionWaitsForMatchingRetain(t *testing.T) {
	for _, status := range []string{"pending", "processing", "failed", "cancelled", "completed"} {
		t.Run(status, func(t *testing.T) {
			client := verificationClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/default/banks/b/operations":
					if r.URL.Query().Get("type") != "retain" || r.URL.Query().Has("include_payload") {
						t.Errorf("unexpected query: %s", r.URL)
					}
					fmt.Fprintf(w, `{"total":3,"operations":[
						{"task_type":"retain","status":"%s","document_id":"doc","created_at":"2026-12-01T08:00:00+08:00","error_message":"extraction error"},
						{"task_type":"retain","status":"failed","document_id":"doc","created_at":"2026-11-24T00:00:00Z"},
						{"task_type":"retain","status":"failed","document_id":"other","created_at":"2026-12-01T00:00:00Z"}
					]}`, status)
				case "/v1/default/banks/b/documents":
					// The marker can be visible even when extraction has not completed.
					io.WriteString(w, `{"items":[{"id":"doc","document_metadata":{"_ingestion_fingerprint":"write"}}]}`)
				default:
					t.Errorf("unexpected request: %s", r.URL)
				}
			})
			got, err := client.VerifyOperation(t.Context(), "b", "doc", "write", completedConversion())
			want := status
			if status == "cancelled" {
				want = "failed"
			}
			if err != nil || got.Status != want || (want == "failed" && !strings.Contains(got.ErrorMessage, "extraction error")) {
				t.Fatalf("verification=%+v, error=%v", got, err)
			}
		})
	}
}

func TestConversionConfirmsMarkerWithScopedAndLegacyAPIs(t *testing.T) {
	client := verificationClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/default/banks/legacy/operations":
			io.WriteString(w, `{"operations":[{"task_type":"retain","document_id":"doc","created_at":"2026-12-01T00:00:00Z","status":"completed"}]}`)
		case r.URL.Path == "/v1/default/banks/legacy/documents/doc":
			io.WriteString(w, `{"id":"doc"}`)
		case strings.HasSuffix(r.URL.Path, "/documents/doc"):
			io.WriteString(w, `{"id":"doc","retain_params":{"metadata":{"_ingestion_fingerprint":"write"}}}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	for _, tc := range []struct{ bank, marker, want string }{
		{"legacy", "write", "failed"},
		{"scoped", "old", "pending"},
		{"scoped", "write", "completed"},
		{"scoped", "", "failed"},
	} {
		got, err := client.VerifyOperation(t.Context(), tc.bank, "doc", tc.marker, completedConversion())
		if err != nil || got.Status != tc.want {
			t.Errorf("%+v: verification=%+v, error=%v", tc, got, err)
		}
	}
}

func TestRetainOutsideRecentWindowUsesDocumentHistory(t *testing.T) {
	var historyReady atomic.Bool
	client := verificationClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/default/banks/b/operations":
			io.WriteString(w, `{"total":700,"operations":[{"task_type":"retain","document_id":"other","created_at":"2026-12-02T00:00:00Z","status":"completed"}]}`)
		case "/v1/default/banks/b/documents":
			io.WriteString(w, `{"items":[{"id":"doc","document_metadata":{"_ingestion_fingerprint":"write"}}]}`)
		case "/v1/default/banks/b/documents/doc/history":
			io.WriteString(w, `{"items":[
				{"kind":"retain","document_id":"doc","operation_id":"newer","created_at":"2026-12-01T00:02:00Z"},
				{"kind":"retain","document_id":"doc","operation_id":"newer","created_at":"2026-12-01T00:02:00Z"},
				{"kind":"retain","document_id":"doc","operation_id":"previous","created_at":"2026-11-30T00:00:00Z"},
				{"kind":"retain","document_id":"doc","operation_id":"current","created_at":"2026-12-01T00:01:00Z"}
			]}`)
		case "/v1/default/banks/b/operations/newer":
			io.WriteString(w, `{"operation_type":"retain","created_at":"2026-12-01T00:02:00Z","status":"failed"}`)
		case "/v1/default/banks/b/operations/current":
			status := "processing"
			if historyReady.Load() {
				status = "completed"
			}
			fmt.Fprintf(w, `{"operation_type":"retain","created_at":"2026-12-01T00:00:00Z","status":"%s"}`, status)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	})
	for _, want := range []string{"processing", "completed"} {
		got, err := client.VerifyOperation(t.Context(), "b", "doc", "write", completedConversion())
		if err != nil || got.Status != want {
			t.Fatalf("want %s, got %+v, error %v", want, got, err)
		}
		historyReady.Store(true)
	}
}

func TestKnowledgeVerificationDoesNotReusePreviousReady(t *testing.T) {
	var summaries, details atomic.Int32
	client := verificationClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/default/knowledge-banks/b/documents":
			summaries.Add(1)
			io.WriteString(w, `{"documents":[{"document_id":"doc","status":"ready","updated_at":"2026-12-01T00:00:00Z"}]}`)
		case "/v1/default/knowledge-banks/b/documents/doc":
			details.Add(1)
			io.WriteString(w, `{"document_id":"doc","status":"failed","error":"bad input"}`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	}).ForBankType("knowledge")
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	before := at.Add(-time.Second)
	after := at.Add(time.Second)
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			got, err := client.VerifyOperation(t.Context(), "b", "doc", "", OperationStatus{Status: "completed", CreatedAt: &before, CompletedAt: &at})
			if err != nil || got.Status != "completed" {
				t.Errorf("first verification=%+v, error=%v", got, err)
			}
		})
	}
	group.Wait()
	if summaries.Load() != 1 || details.Load() != 0 {
		t.Errorf("expected one shared summary lookup, got %d summaries and %d details", summaries.Load(), details.Load())
	}
	got, err := client.VerifyOperation(t.Context(), "b", "doc", "", OperationStatus{Status: "completed", CreatedAt: &at, CompletedAt: &after})
	if err != nil || got.Status != "failed" || got.ErrorMessage != "bad input" || details.Load() != 1 {
		t.Fatalf("stale summary reused: %+v, error=%v", got, err)
	}
}
