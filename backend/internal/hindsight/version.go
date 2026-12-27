package hindsight

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
)

// Features keeps an unknown capability distinct from one explicitly disabled.
type Features struct {
	KnowledgeBanks *bool `json:"knowledge_banks"`
	FileUploadAPI  *bool `json:"file_upload_api"`
	BankConfigAPI  *bool `json:"bank_config_api"`
}

type VersionInfo struct {
	APIVersion string   `json:"api_version"`
	Features   Features `json:"features"`
}

// VersionInfo prefers the API ingress, falling back for servers which only
// expose /version. A proxy may serve HTML instead of a 404 at the first path.
func (c *Client) VersionInfo(ctx context.Context) (VersionInfo, error) {
	var info VersionInfo
	client := c.singleAttempt()
	err := client.JSON(ctx, http.MethodGet, c.baseURL+"/v1/version", nil, &info)
	if err == nil && info.APIVersion != "" {
		return info, nil
	}
	var status *httpx.HTTPError
	if errors.As(err, &status) && status.Status != http.StatusNotFound && status.Status != http.StatusMethodNotAllowed {
		return VersionInfo{}, err
	}
	info = VersionInfo{}
	if err := client.JSON(ctx, http.MethodGet, c.baseURL+"/version", nil, &info); err != nil {
		return VersionInfo{}, err
	}
	if info.APIVersion == "" {
		return VersionInfo{}, fmt.Errorf("hindsight version response is missing api_version")
	}
	return info, nil
}

func (c *Client) Version(ctx context.Context) (string, error) {
	info, err := c.VersionInfo(ctx)
	return info.APIVersion, err
}

func (c *Client) Capabilities(ctx context.Context) (Features, error) {
	info, err := c.VersionInfo(ctx)
	return info.Features, err
}
