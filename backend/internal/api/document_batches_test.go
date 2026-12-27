package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Nyrest/hindsight-ingestion/internal/models"
)

func TestScopedBulkCleanup(t *testing.T) {
	for _, scenario := range []string{"success", "unsupported", "wrong-count", "failed", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			e := newEnv(t)
			const runID = "original-write"
			ids := make([]string, 25)
			for i := range ids {
				ids[i] = fmt.Sprintf("document-%d", i)
			}
			var previews, submits, individual atomic.Int32
			var taskID string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/documents"):
					var items []map[string]any
					for _, id := range ids {
						items = append(items, map[string]any{
							"id": id, "tags": []string{"ingestion_task:" + taskID},
							"document_metadata": map[string]string{"_ingestion_task_id": taskID, "_ingestion_write_run": runID},
						})
					}
					json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/documents/delete"):
					var request struct {
						IDs       []string          `json:"document_ids"`
						Tags      []string          `json:"tags"`
						TagsMatch string            `json:"tags_match"`
						Metadata  map[string]string `json:"metadata"`
						DryRun    bool              `json:"dry_run"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !slices.Equal(request.IDs, ids) ||
						!slices.Equal(request.Tags, []string{"ingestion_task:" + taskID}) || request.TagsMatch != "all_strict" ||
						request.Metadata["_ingestion_task_id"] != taskID || request.Metadata["_ingestion_write_run"] != runID {
						t.Errorf("incomplete delete filter %+v, err=%v", request, err)
						w.WriteHeader(400)
						return
					}
					if request.DryRun {
						n := len(ids)
						if previews.Add(1) == 2 {
							n = 0
						}
						if scenario == "unsupported" {
							w.WriteHeader(405)
							return
						}
						if scenario == "wrong-count" {
							n--
						}
						fmt.Fprintf(w, `{"dry_run":true,"counts":{"documents":%d}}`, n)
						return
					}
					if previews.Load() != 1 {
						t.Error("delete sent without preview")
					}
					submits.Add(1)
					if scenario == "uncertain" {
						w.WriteHeader(503)
						return
					}
					io.WriteString(w, `{"dry_run":false,"operation_id":"delete-op"}`)
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/operations/delete-op"):
					if scenario == "failed" {
						io.WriteString(w, `{"status":"failed"}`)
						return
					}
					io.WriteString(w, `{"status":"completed"}`)
				case r.Method == "DELETE":
					individual.Add(1)
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected upstream %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			}))
			defer upstream.Close()
			taskID = makeTask(t, e, upstream.URL, "filesystem")
			if err := e.db.Create(&models.TaskRun{ID: runID, TaskID: taskID, Status: models.RunSucceeded}).Error; err != nil {
				t.Fatal(err)
			}
			ledger := make([]models.TaskItem, len(ids))
			for i, id := range ids {
				ledger[i] = models.TaskItem{TaskID: taskID, SourceItemID: id, DestinationDocumentID: id, DestinationPresent: true, SyncedFingerprint: "ok"}
			}
			if err := e.db.Create(&ledger).Error; err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			code := e.do("DELETE", "/api/tasks/"+taskID+"/documents", nil, &result)
			var present, synced int64
			for field, count := range map[string]*int64{"destination_present = true": &present, "synced_fingerprint <> ''": &synced} {
				if err := e.db.Model(&models.TaskItem{}).Where("task_id = ?", taskID).Where(field).Count(count).Error; err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "success", "unsupported":
				if code != 200 || result["deletedCount"] != float64(len(ids)) || present != 0 || synced != 0 {
					t.Fatal(code, result, present, synced)
				}
				if scenario == "success" && (previews.Load() != 2 || submits.Load() != 1 || individual.Load() != 0) {
					t.Fatal("bulk deletion was not verified")
				}
				if scenario == "unsupported" && (submits.Load() != 0 || individual.Load() != int32(len(ids))) {
					t.Fatal("older server did not fall back to individual deletes")
				}
			case "wrong-count":
				if code != 409 || submits.Load() != 0 || individual.Load() != 0 || synced != int64(len(ids)) {
					t.Fatal("preview mismatch did not abort before deletion", code, result, synced)
				}
			case "failed", "uncertain":
				if code != 502 || submits.Load() != 1 || individual.Load() != 0 || synced != 0 || present != int64(len(ids)) {
					t.Fatal("unconfirmed deletion retried or lost ledger rows", code, result, synced, present)
				}
			}
		})
	}
}
