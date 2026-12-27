package hindsight

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

// PatchTags changes only tags managed by this task. False with no error means
// the caller should submit the full document (missing or unsupported). An
// ownership conflict must never cause a fallback overwrite.
func (c *Client) PatchTags(ctx context.Context, bankID, documentID, taskID string, oldTags, tags []string) (bool, error) {
	if c.IsKnowledge() {
		return false, nil
	}
	if bankID == "" || documentID == "" || taskID == "" {
		return false, fmt.Errorf("missing document identity for tag update")
	}
	doc, err := c.Document(ctx, bankID, documentID)
	if httpx.IsStatus(err, http.StatusMethodNotAllowed) || httpx.IsStatus(err, http.StatusNotImplemented) {
		return false, nil
	}
	if err != nil || doc.ID == "" {
		return false, err
	}
	owner := "ingestion_task:" + taskID
	if doc.Metadata["_ingestion_task_id"] != taskID || !slices.Contains(doc.Tags, owner) {
		return false, fmt.Errorf("cannot verify ownership of document %q for tag update", documentID)
	}
	for _, group := range [][]string{doc.Tags, oldTags, tags} {
		for _, tag := range group {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tag)), "ingestion_task:") && tag != owner {
				return false, fmt.Errorf("conflicting task tags for document %q", documentID)
			}
		}
	}
	// The service applies these deltas to the current tag set transactionally.
	// A full replacement here would lose concurrent user edits on the bank.
	var change struct {
		Add    []string `json:"add_tags,omitempty"`
		Remove []string `json:"remove_tags,omitempty"`
	}
	for _, tag := range uniq(tags) {
		if !slices.Contains(doc.Tags, tag) {
			change.Add = append(change.Add, tag)
		}
	}
	source, _ := doc.Metadata["_ingestion_source_type"].(string)
	for _, tag := range uniq(oldTags) {
		if tag == owner || tag == "ingestion" || tag == "source:"+source || (source == "" && strings.HasPrefix(tag, "source:")) {
			continue
		}
		if slices.Contains(doc.Tags, tag) && !slices.Contains(tags, tag) {
			change.Remove = append(change.Remove, tag)
		}
	}
	if len(change.Add) == 0 && len(change.Remove) == 0 {
		return true, nil
	}
	var result struct {
		Success bool `json:"success"`
	}
	err = c.singleAttempt().JSON(ctx, http.MethodPatch, c.bankURL(bankID, "documents", documentID), change, &result)
	// Older servers either lack PATCH or only accept replacement tags.
	if httpx.IsStatus(err, http.StatusNotFound) || httpx.IsStatus(err, http.StatusMethodNotAllowed) ||
		httpx.IsStatus(err, http.StatusNotImplemented) || httpx.IsStatus(err, http.StatusUnprocessableEntity) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !result.Success {
		return false, fmt.Errorf("hindsight did not acknowledge the document tag change")
	}
	return true, nil
}

// ReprocessDocument requests a fresh extraction using the original text and
// saved retain parameters. The server does not accept a caller-supplied ID.
func (c *Client) ReprocessDocument(ctx context.Context, bankID, documentID string) (string, error) {
	if c.IsKnowledge() || bankID == "" || documentID == "" {
		return "", fmt.Errorf("reprocessing requires a memory bank and document ID")
	}
	var result struct {
		Success     bool   `json:"success"`
		OperationID string `json:"operation_id"`
	}
	err := c.singleAttempt().JSON(ctx, http.MethodPost, c.bankURL(bankID, "documents", documentID, "reprocess"), nil, &result)
	if err != nil {
		return "", err
	}
	if !result.Success || strings.TrimSpace(result.OperationID) == "" {
		return "", fmt.Errorf("hindsight did not return a reprocessing operation ID")
	}
	return result.OperationID, nil
}
