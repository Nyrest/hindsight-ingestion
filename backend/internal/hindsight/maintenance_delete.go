package hindsight

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

// ErrBulkUnavailable is returned only by a read-only preview. A caller may
// fall back to individual deletes before any asynchronous delete was submitted.
var ErrBulkUnavailable = errors.New("bulk document deletion is unavailable")

// DeleteSelection restricts a bulk delete to explicit IDs from a single
// write. The server resolves this selection when the worker executes it.
type DeleteSelection struct {
	TaskID string
	RunID  string
	IDs    []string
}

type deleteResponse struct {
	DryRun      *bool  `json:"dry_run"`
	OperationID string `json:"operation_id"`
	Counts      *struct {
		Documents *int `json:"documents"`
	} `json:"counts"`
}

func (c *Client) deleteSelection(ctx context.Context, bankID string, selection DeleteSelection, preview bool) (deleteResponse, error) {
	var out deleteResponse
	if c.IsKnowledge() || bankID == "" || selection.TaskID == "" || selection.RunID == "" || len(selection.IDs) == 0 {
		return out, fmt.Errorf("refusing invalid bulk delete selection")
	}
	body := map[string]any{
		"document_ids": selection.IDs,
		"tags":         []string{"ingestion_task:" + selection.TaskID},
		"tags_match":   "all_strict",
		"metadata":     map[string]string{"_ingestion_task_id": selection.TaskID, "_ingestion_write_run": selection.RunID},
		"dry_run":      preview,
	}
	err := c.singleAttempt().JSON(ctx, http.MethodPost, c.bankURL(bankID, "documents", "delete"), body, &out)
	if err != nil {
		if preview && (httpx.IsStatus(err, http.StatusNotFound) || httpx.IsStatus(err, http.StatusMethodNotAllowed) || httpx.IsStatus(err, http.StatusForbidden)) {
			return out, ErrBulkUnavailable
		}
		return out, err
	}
	if out.DryRun == nil || *out.DryRun != preview {
		return out, fmt.Errorf("unexpected response to bulk delete request")
	}
	return out, nil
}

func (c *Client) PreviewDelete(ctx context.Context, bankID string, selection DeleteSelection) (int, error) {
	out, err := c.deleteSelection(ctx, bankID, selection, true)
	if err != nil {
		return 0, err
	}
	if out.Counts == nil || out.Counts.Documents == nil || out.OperationID != "" {
		return 0, fmt.Errorf("invalid bulk delete preview")
	}
	return *out.Counts.Documents, nil
}

func (c *Client) SubmitDelete(ctx context.Context, bankID string, selection DeleteSelection) (string, error) {
	out, err := c.deleteSelection(ctx, bankID, selection, false)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out.OperationID) == "" {
		return "", fmt.Errorf("bulk delete did not return an operation ID")
	}
	return out.OperationID, nil
}
