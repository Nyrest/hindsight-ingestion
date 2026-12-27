package hindsight

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

// Pollers in one window share bounded snapshots. Do not retain document bodies,
// operation payloads, or data from a different bank.
type writeVerifier struct {
	mu           sync.Mutex
	bankURL      string
	operationsAt time.Time
	operations   map[retainKey]OperationStatus
	docsAt       time.Time
	docs         map[string]writeSummary
}

type retainKey struct {
	documentID string
	createdAt  time.Time
}

type writeSummary struct {
	ID         string    `json:"id"`
	DocumentID string    `json:"document_id"`
	Status     string    `json:"status"`
	Error      string    `json:"error"`
	UpdatedAt  time.Time `json:"updated_at"`
	Metadata   struct {
		Fingerprint string `json:"_ingestion_fingerprint"`
	} `json:"document_metadata"`
}

// VerifyWrite checks the current document directly, including after a lost
// acknowledgement. A ready KB document alone cannot identify an upload:
// resubmit the stable ID to confirm its contents after an ambiguous request.
func (c *Client) VerifyWrite(ctx context.Context, bankID, documentID, fingerprint string) (OperationStatus, error) {
	doc, err := c.Document(ctx, bankID, documentID)
	if err != nil {
		return OperationStatus{}, err
	}
	if doc.ID == "" {
		return OperationStatus{Status: "pending", ErrorMessage: "document has not appeared in Hindsight"}, nil
	}
	marker, _ := doc.Metadata["_ingestion_fingerprint"].(string)
	return c.writeStatus(fingerprint, marker, doc.Status, doc.Error), nil
}

func (c *Client) writeStatus(fingerprint, marker, status, message string) OperationStatus {
	if c.IsKnowledge() {
		switch status {
		case "ready":
			return OperationStatus{Status: "completed"}
		case "processing", "pending":
			return OperationStatus{Status: status}
		case "failed":
			if message == "" {
				message = "knowledge document ingestion failed"
			}
		default:
			message = fmt.Sprintf("unexpected knowledge document status %q", status)
		}
		return OperationStatus{Status: "failed", ErrorMessage: message}
	}
	if fingerprint == "" {
		return OperationStatus{Status: "failed", ErrorMessage: "missing file write identifier"}
	}
	if marker != fingerprint {
		return OperationStatus{Status: "pending", ErrorMessage: "waiting for the submitted file version in Hindsight"}
	}
	return OperationStatus{Status: "completed"}
}

// VerifyOperation runs after an acknowledged conversion or KB ingest. The
// operation ID returned by /files/retain tracks conversion, not extraction.
// A matching document alone can be visible while a large file is still being
// extracted, so wait for the downstream retain when it can be identified.
func (c *Client) VerifyOperation(ctx context.Context, bankID, documentID, fingerprint string, conversion OperationStatus) (OperationStatus, error) {
	if conversion.Status != "completed" {
		return conversion, nil
	}
	if c.verifier == nil || conversion.CompletedAt == nil {
		return c.VerifyWrite(ctx, bankID, documentID, fingerprint)
	}
	status, retained, err := c.checkSnapshots(ctx, bankID, documentID, fingerprint, conversion)
	if err != nil {
		return status, err
	}
	if status.Status == "" {
		status, err = c.VerifyWrite(ctx, bankID, documentID, fingerprint)
		if err != nil {
			return status, err
		}
	}
	if retained && status.Status == "pending" {
		// A positively identified downstream operation is already terminal.
		// A missing/mismatched write marker must not wait for the full polling
		// deadline on a server which does not preserve file metadata.
		return OperationStatus{Status: "failed", ErrorMessage: "retain completed without the submitted document version"}, nil
	}
	if !retained && !c.IsKnowledge() && conversion.OperationType == "file_convert_retain" && status.Status == "completed" {
		return c.verifyRetainHistory(ctx, bankID, documentID, *conversion.CompletedAt)
	}
	return status, err
}

// A busy bank can push the downstream retain beyond the recent operations
// window. History links the document to its exact operation, including while
// extraction is still in progress for a partially committed, multi-slice file.
// Older deployments and scoped credentials may expose only the write marker.
func (c *Client) verifyRetainHistory(ctx context.Context, bankID, documentID string, converted time.Time) (OperationStatus, error) {
	var history struct {
		Items []struct {
			DocumentID  string    `json:"document_id"`
			Kind        string    `json:"kind"`
			OperationID string    `json:"operation_id"`
			CreatedAt   time.Time `json:"created_at"`
		} `json:"items"`
	}
	endpoint := c.bankURL(bankID, "documents", documentID, "history") + "?limit=5"
	if err := c.http.JSON(ctx, http.MethodGet, endpoint, nil, &history); err != nil {
		if unavailableList(err) {
			return OperationStatus{Status: "completed"}, nil
		}
		return OperationStatus{}, err
	}
	// History is newest first and one operation may contribute several
	// events. A newer retain must not hide the operation we are verifying.
	seen := make(map[string]bool)
	for _, item := range history.Items {
		if item.Kind != "retain" || item.DocumentID != documentID || item.OperationID == "" || seen[item.OperationID] || item.CreatedAt.Before(converted) {
			continue
		}
		seen[item.OperationID] = true
		op, err := c.GetOperation(ctx, bankID, item.OperationID)
		if err != nil {
			return OperationStatus{}, err
		}
		if op.OperationType == "retain" && op.CreatedAt != nil && op.CreatedAt.Equal(converted) {
			return op, nil
		}
	}
	return OperationStatus{Status: "pending", ErrorMessage: "waiting for the converted file's retain operation"}, nil
}

// checkSnapshots returns an empty status for an exact lookup on a cache miss.
func (c *Client) checkSnapshots(ctx context.Context, bankID, documentID, fingerprint string, conversion OperationStatus) (OperationStatus, bool, error) {
	v := c.verifier
	v.mu.Lock()
	defer v.mu.Unlock()
	if bank := c.bankURL(bankID); v.bankURL != bank {
		v.bankURL = bank
		v.operationsAt, v.docsAt = time.Time{}, time.Time{}
	}
	retained := false
	if !c.IsKnowledge() && conversion.OperationType == "file_convert_retain" {
		if time.Since(v.operationsAt) >= time.Second {
			if err := c.loadRetains(ctx, bankID); err != nil {
				return OperationStatus{}, false, err
			}
		}
		if op, ok := v.operations[retainKey{documentID, conversion.CompletedAt.UTC()}]; ok {
			switch op.Status {
			case "completed":
				retained = true
			case "failed", "cancelled":
				return OperationStatus{Status: "failed", ErrorMessage: "file retain " + op.Status + ": " + op.ErrorMessage}, false, nil
			case "processing", "pending", "retrying":
				return op, false, nil
			default:
				return OperationStatus{}, false, fmt.Errorf("unexpected file retain status %q", op.Status)
			}
		}
	}
	if time.Since(v.docsAt) >= time.Second {
		if err := c.loadWriteSummaries(ctx, bankID); err != nil {
			return OperationStatus{}, false, err
		}
	}
	if d, ok := v.docs[documentID]; ok {
		// A previous version with this stable ID may still be in the
		// snapshot. KB has no per-write metadata, so use server timestamps.
		if c.IsKnowledge() && conversion.CreatedAt != nil && d.UpdatedAt.After(*conversion.CreatedAt) ||
			!c.IsKnowledge() && fingerprint != "" && d.Metadata.Fingerprint == fingerprint {
			return c.writeStatus(fingerprint, d.Metadata.Fingerprint, d.Status, d.Error), retained, nil
		}
	}
	return OperationStatus{}, retained, nil
}

func unavailableList(err error) bool {
	return httpx.IsStatus(err, http.StatusForbidden) || httpx.IsStatus(err, http.StatusNotFound) || httpx.IsStatus(err, http.StatusMethodNotAllowed)
}

// Hindsight 1.4.1 inserts the retain and completes its conversion in the same
// transaction. On PostgreSQL the two timestamps match exactly. Never attribute
// an earlier operation to this submission by ID or filename alone. On older or
// scoped servers without a match, verify the unique marker on the document.
func (c *Client) loadRetains(ctx context.Context, bankID string) error {
	ops := make(map[retainKey]OperationStatus)
	for offset := 0; offset < 500; offset += 100 {
		var page struct {
			Total      int `json:"total"`
			Operations []struct {
				OperationStatus
				DocumentID string `json:"document_id"`
				TaskType   string `json:"task_type"`
			} `json:"operations"`
		}
		endpoint := c.bankURL(bankID, "operations") + fmt.Sprintf("?type=retain&limit=100&offset=%d", offset)
		if err := c.http.JSON(ctx, http.MethodGet, endpoint, nil, &page); err != nil {
			if unavailableList(err) {
				break
			}
			return err
		}
		for _, op := range page.Operations {
			if op.DocumentID != "" && op.CreatedAt != nil && (op.OperationType == "retain" || op.TaskType == "retain") {
				ops[retainKey{op.DocumentID, op.CreatedAt.UTC()}] = op.OperationStatus
			}
		}
		if len(page.Operations) < 100 || offset+len(page.Operations) >= page.Total {
			break
		}
	}
	c.verifier.operations, c.verifier.operationsAt = ops, time.Now()
	return nil
}

// List summaries omit the original text and potentially thousands of passages.
func (c *Client) loadWriteSummaries(ctx context.Context, bankID string) error {
	var page struct {
		Items     []writeSummary `json:"items"`
		Documents []writeSummary `json:"documents"`
	}
	err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "documents")+"?limit=500", nil, &page)
	if err != nil && !unavailableList(err) {
		return err
	}
	docs := make(map[string]writeSummary)
	if c.IsKnowledge() {
		for _, d := range page.Documents {
			docs[d.DocumentID] = d
		}
	} else {
		for _, d := range page.Items {
			docs[d.ID] = d
		}
	}
	c.verifier.docs, c.verifier.docsAt = docs, time.Now()
	return nil
}
