package hindsight

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Knowledge banks only accept the document identity, tags and ingest strategy.
// Memory-only metadata, observation scopes and content blocks stay off the wire.
type knowledgeOptions struct {
	DocumentID string   `json:"document_id"`
	Tags       []string `json:"tags,omitempty"`
	Strategy   string   `json:"strategy,omitempty"`
}

type knowledgeText struct {
	knowledgeOptions
	Text     string `json:"text"`
	Filename string `json:"filename,omitempty"`
}

type ingestResponse struct {
	DocumentIDs          []string `json:"document_ids"`
	OperationIDs         []string `json:"operation_ids"`
	UnchangedDocumentIDs []string `json:"unchanged_document_ids"`
}

func (c *Client) ingestText(ctx context.Context, bankID string, items []MemoryItem) ([]string, error) {
	if len(items) == 0 || len(items) > 100 {
		return nil, fmt.Errorf("knowledge ingest requires 1 to 100 documents")
	}
	texts := make([]knowledgeText, len(items))
	ids := make([]string, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		if len(item.Blocks) > 0 {
			return nil, fmt.Errorf("knowledge ingestion does not support inline content blocks")
		}
		if strings.TrimSpace(item.DocumentID) == "" || item.Content == "" {
			return nil, fmt.Errorf("knowledge ingest requires a document ID and non-empty text")
		}
		if seen[item.DocumentID] {
			return nil, fmt.Errorf("duplicate document ID in knowledge ingest")
		}
		seen[item.DocumentID] = true
		ids[i] = item.DocumentID
		texts[i] = knowledgeText{
			knowledgeOptions: knowledgeOptions{DocumentID: item.DocumentID, Tags: item.Tags, Strategy: item.Strategy},
			Text:             item.Content,
			Filename:         item.Filename,
		}
	}
	// There is no request idempotency key for KB. After an ambiguous failure
	// the caller must reconcile the stable document ID before resubmitting.
	var out ingestResponse
	body := map[string]any{"items": texts, "async": true}
	if err := c.singleAttempt().JSON(ctx, http.MethodPost, c.bankURL(bankID, "ingest"), body, &out); err != nil {
		return nil, err
	}
	return out.knowledgeOperations(ids)
}

// The server echoes every document ID in request order, but only queued
// documents have an operation ID. Several can share a single parent operation.
func (r ingestResponse) knowledgeOperations(ids []string) ([]string, error) {
	if !slices.Equal(r.DocumentIDs, ids) {
		return nil, fmt.Errorf("knowledge ingest response did not match the submitted document IDs")
	}
	unchanged := make(map[string]bool, len(r.UnchangedDocumentIDs))
	for _, id := range r.UnchangedDocumentIDs {
		if unchanged[id] || !slices.Contains(ids, id) {
			return nil, fmt.Errorf("knowledge ingest returned invalid unchanged document IDs")
		}
		unchanged[id] = true
	}
	if len(r.OperationIDs) != len(ids)-len(unchanged) {
		return nil, fmt.Errorf("knowledge ingest did not acknowledge each document as queued or unchanged")
	}
	for _, op := range r.OperationIDs {
		if strings.TrimSpace(op) == "" {
			return nil, fmt.Errorf("knowledge ingest returned an empty operation ID")
		}
	}
	return uniq(r.OperationIDs), nil
}
