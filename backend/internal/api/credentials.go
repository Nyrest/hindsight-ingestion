package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/connectors/caldav"
	"github.com/Nyrest/hindsight-ingestion/internal/connectors/email"
	"github.com/Nyrest/hindsight-ingestion/internal/connectors/sqlsource"
	"github.com/Nyrest/hindsight-ingestion/internal/connectors/steam"
	"github.com/Nyrest/hindsight-ingestion/internal/connectors/webcal"
	"github.com/Nyrest/hindsight-ingestion/internal/credentials"
	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/httpx"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
	"github.com/Nyrest/hindsight-ingestion/internal/oauth"
	"github.com/Nyrest/hindsight-ingestion/internal/proxy"
)

type credentialDTO struct {
	ProxyMode      string            `json:"proxyMode" enum:"global,override"`
	Proxy          proxy.Config      `json:"proxy"`
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	Config         map[string]any    `json:"config"`
	CustomHeaders  map[string]string `json:"customHeaders"`
	Status         string            `json:"status" enum:"active,reauth_required,pending_oauth,error"`
	StatusMessage  string            `json:"statusMessage"`
	OAuthConnected bool              `json:"oauthConnected"`
	OAuthExpiresAt *string           `json:"oauthExpiresAt"`
	OAuthRefreshAt *string           `json:"oauthRefreshAt"`
	UsedByTasks    int64             `json:"usedByTasks"`
	CreatedAt      string            `json:"createdAt"`
	UpdatedAt      string            `json:"updatedAt"`
}

func (s *Server) credentialView(m *models.Credential, used int64) credentialDTO {
	view, err := s.Creds.MaskedView(m)
	status, msg := m.Status, m.StatusMessage
	if err != nil {
		status, msg = models.CredentialError, "Stored secrets cannot be decrypted (was CREDENTIAL_ENCRYPTION_KEY changed?). Re-enter them."
	}

	var refreshAt *string
	if view.OAuthConnect && status == models.CredentialActive && m.OAuthExpiresAt != nil {
		at := m.OAuthExpiresAt.Add(-oauth.SafetyMargin)
		refreshAt = timePtr(&at)
	}
	return credentialDTO{
		ID: m.ID, Name: m.Name, Type: m.Type, ProxyMode: view.ProxyMode, Proxy: view.Proxy, Config: view.Config, CustomHeaders: view.CustomHeaders,
		Status: status, StatusMessage: msg, OAuthConnected: view.OAuthConnect,
		OAuthExpiresAt: timePtr(m.OAuthExpiresAt), OAuthRefreshAt: refreshAt, UsedByTasks: used,
		CreatedAt: timeStr(m.CreatedAt), UpdatedAt: timeStr(m.UpdatedAt),
	}
}

func (s *Server) listCredentials(w http.ResponseWriter, r *http.Request) {
	var rows []models.Credential
	if err := s.DB.WithContext(r.Context()).Order("name").Find(&rows).Error; err != nil {
		s.fail(w, err)
		return
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	usage, err := s.credentialUsage(r.Context(), ids)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]credentialDTO, 0, len(rows))
	for i := range rows {
		out = append(out, s.credentialView(&rows[i], usage[rows[i].ID]))
	}
	writeJSON(w, http.StatusOK, out)
}

type credentialProxyBody struct {
	Type     string  `json:"type" enum:"default,none,http,https,socks5"`
	Address  string  `json:"address"`
	Username string  `json:"username"`
	Password *string `json:"password"`
}

type credentialBody struct {
	ProxyMode     *string              `json:"proxyMode" enum:"global,override"`
	Proxy         *credentialProxyBody `json:"proxy"`
	Name          *string              `json:"name"`
	Type          string               `json:"type"`
	Config        map[string]any       `json:"config"`
	CustomHeaders *map[string]string   `json:"customHeaders"`
}

func (b credentialBody) input() credentials.Input {
	in := credentials.Input{ProxyMode: b.ProxyMode, Name: b.Name, Type: b.Type, Config: b.Config}
	if b.Proxy != nil {
		in.Proxy = &proxy.Config{Type: b.Proxy.Type, Address: b.Proxy.Address, Username: b.Proxy.Username}
		in.ProxyPasswordOmitted = b.Proxy.Password == nil
		if b.Proxy.Password != nil {
			in.Proxy.Password = *b.Proxy.Password
		}
	}
	if b.CustomHeaders != nil {
		in.HeadersSet = true
		in.CustomHeaders = *b.CustomHeaders
	}
	return in
}

func (s *Server) createCredential(w http.ResponseWriter, r *http.Request) {
	var body credentialBody
	if !decode(w, r, &body) {
		return
	}
	m := models.Credential{ID: uuid.NewString()}
	in := body.input()
	in.HeadersSet = true
	if err := s.Creds.Apply(&m, in, true); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.DB.WithContext(r.Context()).Create(&m).Error; err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("credential created", "credential", m.ID, "type", m.Type)
	s.writeCredential(w, r, &m, http.StatusCreated)
}

func (s *Server) getCredential(w http.ResponseWriter, r *http.Request) {
	m, err := s.Creds.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeCredential(w, r, m, http.StatusOK)
}

func (s *Server) patchCredential(w http.ResponseWriter, r *http.Request) {
	var body credentialBody
	if !decode(w, r, &body) {
		return
	}
	var m models.Credential
	// Read-modify-write under a row lock so a concurrent OAuth refresh
	// (which rotates the refresh token) is never overwritten.
	err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "id = ?", r.PathValue("id")).Error; err != nil {
			return err
		}
		if body.Type != "" && body.Type != m.Type {
			return &credentials.ValidationError{Message: "credential type cannot be changed", Fields: map[string]string{"type": "cannot be changed"}}
		}
		var oldConfig map[string]any
		_ = json.Unmarshal([]byte(m.ConfigJSON), &oldConfig)
		oldTarget := sqlsource.ConnectionTarget(m.Type, oldConfig)
		oldCalendarTarget := ""
		oldCalDAVTarget := ""
		oldSteamKey := ""
		if m.Type == steam.SourceType {
			oldCredential, err := s.Creds.Decrypt(&m)
			if err != nil {
				return err
			}
			oldSteamKey = steam.CredentialKey(oldCredential)
		}
		if m.Type == "webcal" {
			oldCredential, _ := s.Creds.Decrypt(&m)
			oldCalendarTarget = webcal.CredentialTarget(oldCredential)
		}
		if m.Type == "caldav" {
			oldCredential, err := s.Creds.Decrypt(&m)
			if err != nil {
				return err
			}
			oldCalDAVTarget = caldav.CredentialTarget(oldCredential)
		}
		if err := s.Creds.Apply(&m, body.input(), false); err != nil {
			return err
		}
		if m.Status == models.CredentialError {
			m.Status, m.StatusMessage = models.CredentialActive, ""
		}
		if err := tx.Save(&m).Error; err != nil {
			return err
		}
		var newConfig map[string]any
		_ = json.Unmarshal([]byte(m.ConfigJSON), &newConfig)
		if m.Type == hindsight.CredentialType && hindsightEndpoint(oldConfig) != hindsightEndpoint(newConfig) {
			var tasks []models.Task
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "destination_locked").
				Where("destination_credential_id = ?", m.ID).Order("id").Find(&tasks).Error; err != nil {
				return err
			}
			const reason = "A task is using this Hindsight instance. Create a new credential to change its address."
			locked := &credentials.ValidationError{Message: reason, Fields: map[string]string{"config.baseUrl": reason}}
			ids := make([]string, len(tasks))
			for i, task := range tasks {
				if task.DestinationLocked {
					return locked
				}
				ids[i] = task.ID
			}
			if inUse, err := destinationInUse(tx, ids...); err != nil {
				return err
			} else if inUse {
				return locked
			}
		}
		changedSource := ""
		if m.Type == steam.SourceType {
			newCredential, err := s.Creds.Decrypt(&m)
			if err != nil {
				return err
			}
			if oldSteamKey != steam.CredentialKey(newCredential) {
				changedSource = steam.SourceType
			}
		}
		if m.Type == email.CredentialType && email.AccountKey(connectors.Credential{Config: oldConfig}) != email.AccountKey(connectors.Credential{Config: newConfig}) {
			changedSource = email.SourceType
		}
		if sqlsource.IsCredential(m.Type) && oldTarget != sqlsource.ConnectionTarget(m.Type, newConfig) {
			changedSource = sqlsource.SourceType
		}
		if m.Type == "webcal" {
			newCredential, err := s.Creds.Decrypt(&m)
			if err != nil {
				return err
			}
			if oldCalendarTarget != webcal.CredentialTarget(newCredential) {
				changedSource = "webcal"
			}
		}
		if m.Type == "caldav" {
			newCredential, err := s.Creds.Decrypt(&m)
			if err != nil {
				return err
			}
			if oldCalDAVTarget != caldav.CredentialTarget(newCredential) {
				changedSource = "caldav"
			}
		}
		if changedSource != "" {
			tasks := tx.Model(&models.Task{}).Select("id").Where("source_type = ? AND source_credential_id = ?", changedSource, m.ID)
			if err := tx.Model(&models.Task{}).Where("source_type = ? AND source_credential_id = ?", changedSource, m.ID).Updates(map[string]any{"config_revision": gorm.Expr("config_revision + 1"), "reconcile_required": true}).Error; err != nil {
				return err
			}
			return tx.Model(&models.TaskState{}).Where("task_id IN (?)", tasks).Updates(map[string]any{"committed_cursor_json": "", "last_full_reconcile_at": nil}).Error
		}
		return nil
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeCredential(w, r, &m, http.StatusOK)
}

func hindsightEndpoint(config map[string]any) string {
	raw := connectors.AsString(config["baseUrl"])
	if normalized, err := httpx.NormalizeURL(raw); err == nil {
		raw = normalized
	}
	return strings.TrimRight(raw, "/")
}

func (s *Server) deleteCredential(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	errInUse := errors.New("credential is used by one or more tasks")
	err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var row models.Credential
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		var used int64
		if err := tx.Model(&models.Task{}).Where("source_credential_id = ? OR destination_credential_id = ?", id, id).Count(&used).Error; err != nil {
			return err
		}
		if used > 0 {
			return errInUse
		}
		return tx.Delete(&row).Error
	})
	if errors.Is(err, errInUse) {
		writeError(w, http.StatusConflict, "conflict", "credential is used by one or more tasks")
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Sched.CancelRefresh(id)
	w.WriteHeader(http.StatusNoContent)
}

// loadFresh loads a credential and refreshes OAuth tokens if needed.
func (s *Server) loadFresh(ctx context.Context, id string) (connectors.Credential, error) {
	cred, err := s.Creds.Load(ctx, id)
	if err != nil {
		return cred, err
	}
	return s.OAuth.EnsureFresh(ctx, cred)
}

func (s *Server) testCredential(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	id := r.PathValue("id")
	cred, err := s.loadFresh(ctx, id)
	if errors.Is(err, credentials.ErrNotFound) {
		s.fail(w, err)
		return
	}
	var msg string
	if err == nil && cred.Type == hindsight.CredentialType {
		writeJSON(w, http.StatusOK, testHindsight(ctx, cred))
		return
	}
	if err == nil {
		msg, err = validateCredential(ctx, cred)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, testDTO{Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, testDTO{OK: true, Message: msg})
}

func testHindsight(ctx context.Context, cred connectors.Credential) testDTO {
	c, err := hindsight.NewClient(cred)
	if err != nil {
		return testDTO{Message: err.Error()}
	}
	// Version can be public or hidden by a reverse proxy. Require an actual
	// authorized list response from at least one supported bank type.
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	info, _ := c.VersionInfo(probeCtx)
	cancel()
	features := info.Features
	out := testDTO{Features: &hindsightFeaturesDTO{features.KnowledgeBanks, features.FileUploadAPI, features.BankConfigAPI}}
	memory, memoryErr := c.ListBanks(ctx)
	var visible []string
	if memoryErr == nil {
		visible = append(visible, itoa(len(memory))+" memory")
	}
	if features.KnowledgeBanks == nil || *features.KnowledgeBanks {
		banks, kbErr := c.ForBankType("knowledge").ListBanks(ctx)
		if kbErr == nil {
			visible = append(visible, itoa(len(banks))+" knowledge")
			enabled := true
			out.Features.KnowledgeBanks = &enabled
		}
	}
	if len(visible) == 0 {
		out.Message = memoryErr.Error()
		return out
	}
	out.OK = true
	out.Message = strings.TrimSpace("Connected to Hindsight "+info.APIVersion) + " (" + strings.Join(visible, ", ") + " banks visible)"
	return out
}

func validateCredential(ctx context.Context, cred connectors.Credential) (string, error) {
	for _, src := range connectors.Sources() {
		if src.AcceptsCredential(cred.Type) {
			conn, _ := connectors.Source(src.Type)
			return conn.ValidateCredential(ctx, cred)
		}
	}
	return "", errors.New("no connector for credential type " + cred.Type)
}

func (s *Server) refreshCredential(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, err := s.Creds.Get(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if _, err := s.OAuth.Refresh(r.Context(), id); err != nil {
		msg := err.Error()
		if errors.Is(err, oauth.ErrReauthRequired) {
			msg = "The account must be reconnected (refresh token rejected or missing)"
		}
		writeError(w, http.StatusBadRequest, "upstream", msg)
		return
	}
	m, err = s.Creds.Get(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeCredential(w, r, m, http.StatusOK)
}

func (s *Server) browseCredential(w http.ResponseWriter, r *http.Request) {
	var req connectors.BrowseRequest
	if r.ContentLength != 0 && !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cred, err := s.loadFresh(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			s.fail(w, err)
			return
		}
		writeError(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	var res connectors.BrowseResult
	if cred.Type == hindsight.CredentialType {
		kind, ok := destinationQuery(w, r)
		if !ok {
			return
		}
		res, err = browseBanks(ctx, cred, kind)
	} else {
		var conn connectors.SourceConnector
		for _, src := range connectors.Sources() {
			if src.AcceptsCredential(cred.Type) {
				conn, _ = connectors.Source(src.Type)
			}
		}
		if conn == nil {
			writeError(w, http.StatusBadRequest, "bad_request", "credential type cannot be browsed")
			return
		}
		res, err = conn.Browse(ctx, cred, req)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	if res.Items == nil {
		res.Items = []connectors.BrowseItem{}
	}
	res.ParentID = req.ParentID
	writeJSON(w, http.StatusOK, res)
}

func browseBanks(ctx context.Context, cred connectors.Credential, kind string) (connectors.BrowseResult, error) {
	c, err := hindsight.NewClient(cred)
	if err != nil {
		return connectors.BrowseResult{}, err
	}
	banks, err := c.ForBankType(kind).ListBanks(ctx)
	if err != nil {
		return connectors.BrowseResult{}, err
	}
	res := connectors.BrowseResult{Breadcrumbs: []connectors.Breadcrumb{{ID: "", Name: "Banks"}}}
	for _, b := range banks {
		name := b.BankID
		// A promoted alias is for display. Keep the stable ID in selections.
		if alias := strings.TrimSpace(b.DisplayAlias); alias != "" && alias != b.BankID {
			name = alias + " (" + b.BankID + ")"
		} else if b.Name != "" && b.Name != b.BankID {
			name = b.Name + " (" + b.BankID + ")"
		}
		res.Items = append(res.Items, connectors.BrowseItem{ID: b.BankID, Name: name, Kind: connectors.KindBank, Path: b.BankID, Selectable: true})
	}
	sort.Slice(res.Items, func(i, j int) bool { return res.Items[i].ID < res.Items[j].ID })
	return res, nil
}

func (s *Server) credentialStrategies(w http.ResponseWriter, r *http.Request) {
	bankID := r.URL.Query().Get("bankId")
	if bankID == "" {
		writeValidation(w, "bankId is required", map[string]string{"bankId": "required"})
		return
	}
	cred, err := s.Creds.Load(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if cred.Type != hindsight.CredentialType {
		writeError(w, http.StatusBadRequest, "bad_request", "not a Hindsight credential")
		return
	}
	c, err := hindsight.NewClient(cred)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	def, names, err := c.Strategies(r.Context(), bankID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	sort.Strings(names)
	if names == nil {
		names = []string{}
	}
	writeJSON(w, http.StatusOK, strategiesDTO{def, names})
}

func (s *Server) listConnectors(w http.ResponseWriter, r *http.Request) {
	types := append([]connectors.CredentialType{}, connectors.CredentialTypes()...)
	for i := range types {
		if types[i].Fields == nil {
			types[i].Fields = []connectors.FieldSpec{}
		}
	}
	sources := connectors.Sources()
	for i := range sources {
		if sources[i].FilterFields == nil {
			sources[i].FilterFields = []connectors.FilterFieldSpec{}
		}
	}
	writeJSON(w, http.StatusOK, connectorsDTO{types, sources})
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
