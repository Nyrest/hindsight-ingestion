package hindsight

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

type Tag struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type TagPage struct {
	Items  []Tag `json:"items"`
	Total  int   `json:"total"`
	Limit  int   `json:"limit"`
	Offset int   `json:"offset"`
}

func (c *Client) Tags(ctx context.Context, bankID, query string, limit, offset int) (TagPage, error) {
	page := TagPage{Items: []Tag{}}
	q := url.Values{"limit": {fmt.Sprint(limit)}, "offset": {fmt.Sprint(offset)}}
	if query != "" {
		q.Set("q", query)
	}
	err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "tags")+"?"+q.Encode(), nil, &page)
	return page, err
}

// Document contains the fields needed for reconciliation and ownership checks.
type Document struct {
	ID               string         `json:"id"`
	Tags             []string       `json:"tags"`
	Metadata         map[string]any `json:"document_metadata"`
	Status           string         `json:"status"`
	Error            string         `json:"error"`
	SourceDocumentID string         `json:"source_document_id"`
}

type wireDocument struct {
	Document
	KnowledgeID  string `json:"document_id"`
	RetainParams struct {
		Metadata map[string]any `json:"metadata"`
	} `json:"retain_params"`
}

func (c *Client) decodeDocument(row wireDocument) (Document, error) {
	doc := row.Document
	if c.knowledge {
		doc.ID = row.KnowledgeID
	} else if doc.Metadata == nil {
		doc.Metadata = row.RetainParams.Metadata
	}
	if doc.ID == "" {
		return Document{}, fmt.Errorf("hindsight document response is missing an ID")
	}
	return doc, nil
}

// Document returns a zero document for 404. Malformed responses are errors,
// since treating an invalid result as absence could trigger a second write.
func (c *Client) Document(ctx context.Context, bankID, documentID string) (Document, error) {
	var row wireDocument
	err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "documents", documentID), nil, &row)
	if httpx.IsStatus(err, http.StatusNotFound) {
		return Document{}, nil
	}
	if err != nil {
		return Document{}, err
	}
	doc, err := c.decodeDocument(row)
	if err != nil {
		return Document{}, err
	}
	if doc.ID != documentID {
		return Document{}, fmt.Errorf("hindsight returned a different document ID")
	}
	return doc, nil
}

// ListTaskDocuments collects unique tagged documents for cleanup.
func (c *Client) ListTaskDocuments(ctx context.Context, bankID, taskID string) ([]Document, error) {
	docs := []Document{}
	seen := map[string]bool{}
	err := c.WalkTaskDocuments(ctx, bankID, taskID, func(doc Document) error {
		if !seen[doc.ID] {
			docs = append(docs, doc)
			seen[doc.ID] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return docs, nil
}

// WalkTaskDocuments streams tagged documents for a second, local ownership
// check. The callback should tolerate duplicates on a changing offset list.
// Knowledge banks use offset paging. Memory banks may also return an opaque
// cursor, in which case offset is not valid on subsequent requests.
func (c *Client) WalkTaskDocuments(ctx context.Context, bankID, taskID string, visit func(Document) error) error {
	tag := "ingestion_task:" + taskID
	cursors := map[string]bool{}
	cursor := ""
	cursorTotal := 0
	for offset := 0; ; {
		var page struct {
			Items      []wireDocument `json:"items"`
			Documents  []wireDocument `json:"documents"`
			Total      *int           `json:"total"`
			NextCursor string         `json:"next_cursor"`
		}
		q := url.Values{"tags": {tag}, "limit": {"100"}}
		if !c.knowledge {
			q.Set("tags_match", "all_strict")
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		} else {
			q.Set("offset", fmt.Sprint(offset))
		}
		if err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "documents")+"?"+q.Encode(), nil, &page); err != nil {
			return err
		}
		rows := page.Items
		if c.knowledge {
			rows = page.Documents
		}
		if rows == nil {
			return fmt.Errorf("hindsight document list is missing the expected items")
		}
		if cursor == "" && (page.Total == nil || *page.Total < 0) {
			return fmt.Errorf("hindsight document list is missing a valid total")
		}
		for _, row := range rows {
			doc, err := c.decodeDocument(row)
			if err != nil {
				return err
			}
			// Some older servers ignore the tag filter.
			if slices.Contains(doc.Tags, tag) {
				if err := visit(doc); err != nil {
					return err
				}
			}
		}
		offset += len(rows)
		if !c.knowledge && page.NextCursor != "" {
			if cursor == "" {
				cursorTotal = *page.Total
			}
			if cursors[page.NextCursor] {
				return fmt.Errorf("hindsight repeated a document page cursor")
			}
			cursor = page.NextCursor
			cursors[cursor] = true
			continue
		}
		if cursor != "" {
			// Cursor pages use the first page's total. An incomplete walk
			// cannot establish which documents are missing from the bank.
			if offset < cursorTotal {
				return fmt.Errorf("hindsight document cursor ended before the reported total")
			}
			return nil
		}
		if offset >= *page.Total {
			return nil
		}
		if len(rows) == 0 {
			return fmt.Errorf("hindsight document list ended before the reported total")
		}
	}
}

func (c *Client) TaskDocuments(ctx context.Context, bankID, taskID string) ([]string, error) {
	docs, err := c.ListTaskDocuments(ctx, bankID, taskID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(docs))
	for i, doc := range docs {
		ids[i] = doc.ID
	}
	return ids, nil
}
