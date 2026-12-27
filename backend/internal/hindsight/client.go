// Package hindsight is the Hindsight API client used as the sync destination.
package hindsight

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

// CredentialType is the credential type key for Hindsight.
const CredentialType = "hindsight"

// CredentialSpec is the Hindsight credential form.
var CredentialSpec = connectors.CredentialType{
	Type:        CredentialType,
	Name:        "Hindsight",
	Description: "Hindsight API endpoint used as a destination",
	Fields: []connectors.FieldSpec{
		{Key: "baseUrl", Label: "Base URL", Type: connectors.FieldURL, Required: true, Placeholder: "https://hindsight.example.com"},
		{Key: "apiKey", Label: "API key", Type: connectors.FieldPassword, Secret: true, Help: "Sent as a Bearer token. Leave empty if the instance has no authentication."},
	},
}

func init() {
	connectors.RegisterCredentialType(CredentialSpec)
}

// Client talks to one Hindsight instance.
type Client struct {
	baseURL   string
	http      *httpx.Client
	knowledge bool
	verifier  *writeVerifier
}

// NewClient builds a client from a decrypted credential.
func NewClient(cred connectors.Credential) (*Client, error) {
	base := strings.TrimRight(cred.String("baseUrl"), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("hindsight base URL must be an http(s) URL")
	}
	auth := map[string]string{}
	if key := cred.String("apiKey"); key != "" {
		auth["Authorization"] = "Bearer " + key
	}
	c := httpx.New(cred.Headers, auth, cred.Proxy)
	return &Client{baseURL: base, http: c, verifier: &writeVerifier{}}, nil
}

// ForBankType returns an independent view of this connection. Existing tasks
// with an unset type use the memory-bank API.
func (c *Client) ForBankType(kind string) *Client {
	view := *c
	view.knowledge = kind == "knowledge"
	return &view
}

func (c *Client) IsKnowledge() bool { return c.knowledge }

func (c *Client) banksURL() string {
	if c.knowledge {
		return c.baseURL + "/v1/default/knowledge-banks"
	}
	return c.baseURL + "/v1/default/banks"
}

func (c *Client) bankURL(bankID string, parts ...string) string {
	u := c.banksURL() + "/" + url.PathEscape(bankID)
	for _, p := range parts {
		u += "/" + url.PathEscape(p)
	}
	return u
}

// Bank is a summary of a bank visible to the current credential.
type Bank struct {
	BankID        string `json:"bank_id"`
	Name          string `json:"name"`
	DisplayAlias  string `json:"display_alias"`
	FactCount     int    `json:"fact_count"`
	DocumentCount int    `json:"document_count,omitempty"`
}

// ListBanks returns every visible bank.
func (c *Client) ListBanks(ctx context.Context) ([]Bank, error) {
	var all []Bank
	for offset := 0; ; {
		var out struct {
			Banks []Bank `json:"banks"`
			Total int    `json:"total"`
		}
		q := url.Values{"limit": {"100"}, "offset": {fmt.Sprint(offset)}}
		if err := c.http.JSON(ctx, http.MethodGet, c.banksURL()+"?"+q.Encode(), nil, &out); err != nil {
			return nil, err
		}
		if out.Banks == nil {
			return nil, fmt.Errorf("hindsight bank list is missing banks")
		}
		if c.knowledge {
			for i := range out.Banks {
				if out.Banks[i].Name == "" {
					out.Banks[i].Name = out.Banks[i].BankID
				}
			}
		}
		all = append(all, out.Banks...)
		offset += len(out.Banks)
		if len(out.Banks) == 0 || offset >= out.Total {
			return all, nil
		}
	}
}

// Strategies returns the bank's retain strategies and default strategy.
func (c *Client) Strategies(ctx context.Context, bankID string) (def string, names []string, err error) {
	if c.knowledge {
		// KB ingest strategies are server-defined and not in the bank config.
		return "", nil, nil
	}
	var out struct {
		Config map[string]any `json:"config"`
	}
	if err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "config"), nil, &out); err != nil {
		return "", nil, err
	}
	def = connectors.AsString(out.Config["retain_default_strategy"])
	if m, ok := out.Config["retain_strategies"].(map[string]any); ok {
		for k := range m {
			names = append(names, k)
		}
	}
	return def, names, nil
}

// MemoryItem is one retain item.
type MemoryItem struct {
	Filename          string                    `json:"-"`
	ObservationScopes json.RawMessage           `json:"observation_scopes,omitempty"`
	Blocks            []connectors.ContentBlock `json:"-"`
	Content           string                    `json:"content"`
	Timestamp         string                    `json:"timestamp,omitempty"`
	Context           string                    `json:"context,omitempty"`
	Metadata          map[string]string         `json:"metadata,omitempty"`
	DocumentID        string                    `json:"document_id"`
	Tags              []string                  `json:"tags,omitempty"`
	Strategy          string                    `json:"strategy,omitempty"`
	UpdateMode        string                    `json:"update_mode,omitempty"`
}

type plainMemoryItem MemoryItem

type memoryItemJSON struct {
	plainMemoryItem
	Content any `json:"content"`
}

func (item MemoryItem) wire() memoryItemJSON {
	var content any = item.Content
	if len(item.Blocks) > 0 {
		content = item.Blocks
	}
	return memoryItemJSON{plainMemoryItem(item), content}
}

func (item MemoryItem) MarshalJSON() ([]byte, error) { return json.Marshal(item.wire()) }

// RetainBatch submits items asynchronously and returns distinct operation IDs.
// Only memory banks support caller-provided operation IDs for safe retries.
func (c *Client) RetainBatch(ctx context.Context, bankID string, items []MemoryItem, operationID string) ([]string, error) {
	if c.knowledge {
		return c.ingestText(ctx, bankID, items)
	}
	// Avoid invoking a per-item Marshaler inside the request Marshaler, which
	// creates another full JSON copy of large attachment blocks.
	encodedItems := make([]memoryItemJSON, len(items))
	for i, item := range items {
		encodedItems[i] = item.wire()
	}
	body := map[string]any{"items": encodedItems, "async": true}
	if operationID != "" {
		body["operation_id"] = operationID
	}
	var out struct {
		Success      bool     `json:"success"`
		OperationID  string   `json:"operation_id"`
		OperationIDs []string `json:"operation_ids"`
	}
	if err := c.http.JSON(ctx, http.MethodPost, c.bankURL(bankID, "memories"), body, &out); err != nil {
		return nil, err
	}
	if !out.Success {
		return nil, fmt.Errorf("hindsight retain was not accepted")
	}
	return acceptedOperations(append([]string{out.OperationID}, out.OperationIDs...))
}

// FileMeta is per-file retain metadata.
type FileMeta struct {
	DocumentID string            `json:"document_id"`
	Context    string            `json:"context,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Tags       []string          `json:"tags,omitempty"`
	Timestamp  string            `json:"timestamp,omitempty"`
	Strategy   string            `json:"strategy,omitempty"`
}

// RetainFile streams a single file to the selected bank using an io.Pipe so the
// content is never fully buffered in memory.
func (c *Client) RetainFile(ctx context.Context, bankID string, meta FileMeta, fileName, mimeType string, body io.Reader) ([]string, error) {
	endpoint := "retain"
	request := map[string]any{"files_metadata": []FileMeta{meta}}
	if c.knowledge {
		if strings.TrimSpace(meta.DocumentID) == "" {
			return nil, fmt.Errorf("knowledge file is missing a document ID")
		}
		endpoint = "ingest"
		request = map[string]any{"files": []knowledgeOptions{{DocumentID: meta.DocumentID, Tags: meta.Tags, Strategy: meta.Strategy}}}
	}
	reqJSON, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			if err := mw.WriteField("request", string(reqJSON)); err != nil {
				return err
			}
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename="%s"`, escapeQuotes(fileName)))
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			h.Set("Content-Type", mimeType)
			part, err := mw.CreatePart(h)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, body); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()

	header := http.Header{"Content-Type": {mw.FormDataContentType()}, "Accept": {"application/json"}}
	resp, err := c.http.DoStream(ctx, http.MethodPost, c.bankURL(bankID, "files", endpoint), header, pr)
	pr.CloseWithError(io.ErrClosedPipe) // unblock writer if the request failed early
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out ingestResponse
	if err := json.NewDecoder(httpx.LimitResponse(resp.Body, httpx.MaxJSONResponseBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode file %s response: %w", endpoint, err)
	}
	if c.knowledge {
		return out.knowledgeOperations([]string{meta.DocumentID})
	}
	return acceptedOperations(out.OperationIDs)
}

// DeleteDocument deletes a document; a missing document is not an error.
func (c *Client) DeleteDocument(ctx context.Context, bankID, documentID string) error {
	if bankID == "" || documentID == "" {
		return fmt.Errorf("missing document identity for deletion")
	}
	resp, err := c.http.Do(ctx, httpx.Request{
		Method: http.MethodDelete,
		URL:    c.bankURL(bankID, "documents", documentID),
		Header: http.Header{"Accept": {"application/json"}},
	})
	if httpx.IsStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	// A proxy can return a sign-in page with HTTP 200. Only clear the
	// ledger after a positive receipt from the selected bank API.
	var receipt struct {
		Success    bool   `json:"success"`
		Deleted    bool   `json:"deleted"`
		DocumentID string `json:"document_id"`
	}
	if err := json.NewDecoder(httpx.LimitResponse(resp.Body, httpx.MaxJSONResponseBytes)).Decode(&receipt); err != nil {
		return fmt.Errorf("decode document deletion response: %w", err)
	}
	if receipt.DocumentID != "" && receipt.DocumentID != documentID {
		return fmt.Errorf("hindsight acknowledged deletion of a different document")
	}
	if c.knowledge && !receipt.Deleted || !c.knowledge && !receipt.Success {
		return fmt.Errorf("hindsight did not confirm document deletion")
	}
	return nil
}

// OperationStatus is an async operation's state.
type OperationStatus struct {
	CreatedAt      *time.Time     `json:"created_at"`
	CompletedAt    *time.Time     `json:"completed_at"`
	OperationType  string         `json:"operation_type"`
	ResultMetadata map[string]any `json:"result_metadata"`
	NextRetryAt    *time.Time     `json:"next_retry_at"`
	Status         string         `json:"status"`
	RetryCount     int            `json:"retry_count"`
	ErrorMessage   string         `json:"error_message"`
}

// GetOperation returns an operation's status.
func (c *Client) GetOperation(ctx context.Context, bankID, opID string) (OperationStatus, error) {
	var out struct {
		OperationStatus
		ID          string `json:"id"`
		OperationID string `json:"operation_id"`
	}
	err := c.http.JSON(ctx, http.MethodGet, c.bankURL(bankID, "operations", opID), nil, &out)
	if httpx.IsStatus(err, http.StatusNotFound) {
		return OperationStatus{Status: "not_found"}, nil
	}
	if err != nil {
		return OperationStatus{}, err
	}
	if out.OperationID != "" && out.OperationID != opID || out.ID != "" && out.ID != opID {
		return OperationStatus{}, fmt.Errorf("hindsight returned a different operation ID")
	}
	return out.OperationStatus, nil
}

// RetryOperation retries a failed operation.
func (c *Client) RetryOperation(ctx context.Context, bankID, opID string) error {
	// A lost response must not turn one retry attempt into several POSTs.
	return c.singleAttempt().JSON(ctx, http.MethodPost, c.bankURL(bankID, "operations", opID, "retry"), nil, nil)
}

func (c *Client) singleAttempt() *httpx.Client {
	once := *c.http
	once.MaxRetries = 0
	return &once
}

func acceptedOperations(ids []string) ([]string, error) {
	ops := uniq(ids)
	if len(ops) == 0 {
		return nil, fmt.Errorf("hindsight did not acknowledge the asynchronous write with an operation ID")
	}
	return ops, nil
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if strings.TrimSpace(s) != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", `"`, "\\\"", "\r", "", "\n", "").Replace(s)
}
