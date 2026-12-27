package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Nyrest/hindsight-ingestion/internal/connectors"
	"github.com/Nyrest/hindsight-ingestion/internal/hindsight"
	"github.com/Nyrest/hindsight-ingestion/internal/models"
	"github.com/Nyrest/hindsight-ingestion/internal/observations"
	"github.com/Nyrest/hindsight-ingestion/internal/postprocess"
	"github.com/Nyrest/hindsight-ingestion/internal/runner"
	"github.com/Nyrest/hindsight-ingestion/internal/scheduler"
	"github.com/Nyrest/hindsight-ingestion/internal/sync"
)

type taskStateDTO struct {
	LastStartedAt       *string `json:"lastStartedAt"`
	LastSuccessAt       *string `json:"lastSuccessAt"`
	LastFullReconcileAt *string `json:"lastFullReconcileAt"`
	HasCursor           bool    `json:"hasCursor"`
}

type taskDTO struct {
	ObservationScopeMode    string                `json:"observationScopeMode" enum:"global,override"`
	ObservationScope        observations.Scope    `json:"observationScope"`
	ID                      string                `json:"id"`
	Name                    string                `json:"name"`
	Enabled                 bool                  `json:"enabled"`
	SourceType              string                `json:"sourceType"`
	SourceCredentialID      string                `json:"sourceCredentialId"`
	SourceConfig            map[string]any        `json:"sourceConfig"`
	SourceFilter            connectors.Filter     `json:"sourceFilter"`
	DestinationCredentialID string                `json:"destinationCredentialId"`
	DestinationBankID       string                `json:"destinationBankId"`
	DestinationType         string                `json:"destinationType" enum:"memory,knowledge"`
	KnowledgeStrategy       string                `json:"knowledgeStrategy"`
	MaxDeletePercent        int                   `json:"maxDeletePercent"`
	RetainStrategy          string                `json:"retainStrategy"`
	CustomTags              []string              `json:"customTags"`
	CustomMetadata          map[string]string     `json:"customMetadata"`
	FilePolicyMode          string                `json:"filePolicyMode" enum:"global,override"`
	FilePolicy              connectors.FilePolicy `json:"filePolicy"`
	InlineMultimodalMode    string                `json:"inlineMultimodalMode" enum:"global,override"`
	InlineMultimodalEnabled bool                  `json:"inlineMultimodalEnabled"`
	PostProcessing          postprocess.Pipeline  `json:"postProcessing"`
	CronExpression          string                `json:"cronExpression"`
	ConfigRevision          int64                 `json:"configRevision"`
	PolicyRevision          int64                 `json:"policyRevision"`
	ReconcileRequired       bool                  `json:"reconcileRequired"`
	DestinationLocked       bool                  `json:"destinationLocked"`
	Running                 bool                  `json:"running"`
	NextRunAt               *string               `json:"nextRunAt"`
	LastRun                 *runDTO               `json:"lastRun"`
	ItemCount               int64                 `json:"itemCount"`
	State                   taskStateDTO          `json:"state"`
	CreatedAt               string                `json:"createdAt"`
	UpdatedAt               string                `json:"updatedAt"`
}

func normalizeFilterGroup(group *connectors.FilterGroup) {
	if group.Rules == nil {
		group.Rules = []connectors.FilterRule{}
	}
	for i := range group.Groups {
		normalizeFilterGroup(&group.Groups[i])
	}
}

func taskConfigView(t *models.Task) taskDTO {
	d := taskDTO{
		ID: t.ID, Name: t.Name, Enabled: t.Enabled, SourceType: t.SourceType,
		SourceCredentialID: t.SourceCredentialID, DestinationCredentialID: t.DestinationCredentialID,
		DestinationBankID: t.DestinationBankID, RetainStrategy: t.RetainStrategy,
		DestinationType: destinationType(t.DestinationType), KnowledgeStrategy: t.KnowledgeStrategy,
		MaxDeletePercent: t.MaxDeletePercent,
		FilePolicyMode:   t.FilePolicyMode, CronExpression: t.CronExpression,
		InlineMultimodalMode: t.InlineMultimodalMode, InlineMultimodalEnabled: t.InlineMultimodalEnabled,
		ConfigRevision: t.ConfigRevision, PolicyRevision: t.PolicyRevision,
		ReconcileRequired: t.ReconcileRequired, DestinationLocked: t.DestinationLocked,
		CreatedAt: timeStr(t.CreatedAt), UpdatedAt: timeStr(t.UpdatedAt),
		SourceConfig: map[string]any{}, CustomTags: []string{}, CustomMetadata: map[string]string{},
		SourceFilter: connectors.Filter{Mode: "simple"}, PostProcessing: postprocess.Parse(t.PostProcessJSON),
	}
	d.ObservationScopeMode = t.ObservationScopeMode
	if d.ObservationScopeMode == "" {
		d.ObservationScopeMode = "global"
	}
	d.ObservationScope = observations.Default
	_ = json.Unmarshal([]byte(t.ObservationScopeJSON), &d.ObservationScope)
	_ = json.Unmarshal([]byte(t.SourceConfigJSON), &d.SourceConfig)
	_ = json.Unmarshal([]byte(t.SourceFilterJSON), &d.SourceFilter)
	if d.SourceFilter.Mode == "" {
		d.SourceFilter.Mode = "simple"
	}
	normalizeFilterGroup(&d.SourceFilter.Expression)
	_ = json.Unmarshal([]byte(t.CustomTagsJSON), &d.CustomTags)
	_ = json.Unmarshal([]byte(t.CustomMetadataJSON), &d.CustomMetadata)
	if err := json.Unmarshal([]byte(t.FilePolicyJSON), &d.FilePolicy); err != nil {
		d.FilePolicy = connectors.DefaultFilePolicy
	}

	return d
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	var rows []models.Task
	if err := s.DB.WithContext(r.Context()).Order("name").Find(&rows).Error; err != nil {
		s.fail(w, err)
		return
	}
	out, err := s.taskViews(r.Context(), rows)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	var t models.Task
	if err := s.DB.WithContext(r.Context()).First(&t, "id = ?", r.PathValue("id")).Error; err != nil {
		s.fail(w, err)
		return
	}
	s.writeTask(w, r, &t, http.StatusOK)
}

// taskBody is a create/patch request. Pointer fields are optional on patch.
type taskBody struct {
	ExpectedConfigRevision  *int64                 `json:"expectedConfigRevision"`
	ObservationScopeMode    *string                `json:"observationScopeMode" enum:"global,override"`
	ObservationScope        *observations.Scope    `json:"observationScope"`
	Name                    *string                `json:"name"`
	Enabled                 *bool                  `json:"enabled"`
	SourceType              *string                `json:"sourceType"`
	SourceCredentialID      *string                `json:"sourceCredentialId"`
	SourceConfig            map[string]any         `json:"sourceConfig"`
	SourceFilter            *connectors.Filter     `json:"sourceFilter"`
	DestinationCredentialID *string                `json:"destinationCredentialId"`
	DestinationBankID       *string                `json:"destinationBankId"`
	DestinationType         *string                `json:"destinationType" enum:"memory,knowledge"`
	KnowledgeStrategy       *string                `json:"knowledgeStrategy"`
	MaxDeletePercent        *int                   `json:"maxDeletePercent"`
	RetainStrategy          *string                `json:"retainStrategy"`
	CustomTags              *[]string              `json:"customTags"`
	CustomMetadata          *map[string]string     `json:"customMetadata"`
	FilePolicyMode          *string                `json:"filePolicyMode" enum:"global,override"`
	FilePolicy              *connectors.FilePolicy `json:"filePolicy"`
	InlineMultimodalMode    *string                `json:"inlineMultimodalMode" enum:"global,override"`
	InlineMultimodalEnabled *bool                  `json:"inlineMultimodalEnabled"`
	PostProcessing          *postprocess.Pipeline  `json:"postProcessing"`
	CronExpression          *string                `json:"cronExpression"`
}

type fieldErrors map[string]string

func (f fieldErrors) add(field, msg string) {
	if _, ok := f[field]; !ok {
		f[field] = msg
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// applyTask merges and validates task configuration, then computes its sync effects.
// It returns whether the incremental cursor must be reset.
func (s *Server) applyTask(ctx context.Context, t *models.Task, b taskBody, creating bool) (resetCursor bool, errs fieldErrors) {
	errs = fieldErrors{}
	old := *t

	if b.Name != nil {
		t.Name = strings.TrimSpace(*b.Name)
	}
	if t.Name == "" {
		errs.add("name", "Name is required")
	}
	if b.Enabled != nil {
		t.Enabled = *b.Enabled
	}

	if b.SourceType != nil {
		if !creating && *b.SourceType != t.SourceType {
			errs.add("sourceType", "Source type cannot be changed; create a new task")
		}
		t.SourceType = *b.SourceType
	}
	src, ok := connectors.Source(t.SourceType)
	if !ok {
		errs.add("sourceType", "Unknown source type")
		return false, errs
	}
	info := src.Info()

	if b.SourceCredentialID != nil {
		t.SourceCredentialID = *b.SourceCredentialID
	}
	if len(info.CredentialTypes) == 0 {
		t.SourceCredentialID = ""
	} else if t.SourceCredentialID != "" || !info.CredentialOptional {
		if cred, err := s.Creds.Get(ctx, t.SourceCredentialID); err != nil {
			errs.add("sourceCredentialId", "Select a source credential")
		} else if !info.AcceptsCredential(cred.Type) {
			errs.add("sourceCredentialId", "Credential type does not match the source")
		}
	}
	if !creating && t.SourceType == "google_people" && old.SourceCredentialID != t.SourceCredentialID {
		if err := s.validatePeopleAccountChange(ctx, old, *t); err != nil {
			errs.add("sourceCredentialId", err.Error())
		}
	}

	cfg := map[string]any{}
	_ = json.Unmarshal([]byte(t.SourceConfigJSON), &cfg)
	oldCfg := cloneMap(cfg)
	if b.SourceConfig != nil {
		cfg = map[string]any{}
		for _, f := range info.Fields {
			if v, ok := b.SourceConfig[f.Key]; ok && (v != nil || f.Nullable) {
				cfg[f.Key] = v
			} else if f.Default != nil {
				cfg[f.Key] = f.Default
			}
		}
	}
	filter := connectors.Filter{Mode: "simple"}
	_ = json.Unmarshal([]byte(t.SourceFilterJSON), &filter)
	if b.SourceFilter != nil {
		filter = *b.SourceFilter
		if filter.Mode == "" {
			filter.Mode = "simple"
		}
		if filter.Mode == "simple" {
			filter.AdvancedQuery = ""
		}
	}
	normalizeFilterGroup(&filter.Expression)
	for _, f := range info.Fields {
		if f.RenderOnly && !connectors.AsBool(cfg["render"]) {
			continue
		}
		if f.Required && connectors.AsString(cfg[f.Key]) == "" {
			errs.add("sourceConfig."+f.Key, f.Label+" is required")
		}
	}
	if err := src.ValidateConfig(cfg, filter); err != nil {
		var fe *connectors.FieldError
		switch {
		case errors.As(err, &fe):
			if strings.HasPrefix(fe.Field, "sourceFilter") {
				errs.add(fe.Field, fe.Message)
			} else {
				errs.add("sourceConfig."+fe.Field, fe.Message)
			}
		case strings.Contains(err.Error(), "filter"):
			errs.add("sourceFilter", err.Error())
		default:
			errs.add("sourceConfig", err.Error())
		}
	}
	t.SourceConfigJSON = mustJSON(cfg)
	t.SourceFilterJSON = mustJSON(filter)

	t.DestinationType = destinationType(t.DestinationType)
	if b.DestinationType != nil {
		t.DestinationType = strings.TrimSpace(*b.DestinationType)
		if t.DestinationType != "memory" && t.DestinationType != "knowledge" {
			errs.add("destinationType", "Select memory or knowledge")
		}
	}
	destChanged := t.DestinationType != destinationType(old.DestinationType)
	if b.DestinationCredentialID != nil && *b.DestinationCredentialID != t.DestinationCredentialID {
		destChanged = true
		t.DestinationCredentialID = *b.DestinationCredentialID
	}
	if b.DestinationBankID != nil && strings.TrimSpace(*b.DestinationBankID) != t.DestinationBankID {
		destChanged = true
		t.DestinationBankID = strings.TrimSpace(*b.DestinationBankID)
	}
	if destChanged && t.DestinationLocked {
		errs.add("destinationBankId", "Destination is locked after the first successful run; clone the task to change it")
	}
	if cred, err := s.Creds.Get(ctx, t.DestinationCredentialID); err != nil {
		errs.add("destinationCredentialId", "Select a Hindsight credential")
	} else if cred.Type != hindsight.CredentialType {
		errs.add("destinationCredentialId", "Destination must be a Hindsight credential")
	}
	if t.DestinationBankID == "" {
		errs.add("destinationBankId", "Bank is required")
	} else if utf8.RuneCountInString(t.DestinationBankID) > 255 {
		errs.add("destinationBankId", "Bank ID must be at most 255 characters")
	}
	if b.RetainStrategy != nil {
		t.RetainStrategy = strings.TrimSpace(*b.RetainStrategy)
	}
	if b.KnowledgeStrategy != nil {
		t.KnowledgeStrategy = strings.TrimSpace(*b.KnowledgeStrategy)
	}
	if utf8.RuneCountInString(t.RetainStrategy) > 255 {
		errs.add("retainStrategy", "Strategy must be at most 255 characters")
	}
	if utf8.RuneCountInString(t.KnowledgeStrategy) > 255 {
		errs.add("knowledgeStrategy", "Strategy must be at most 255 characters")
	}
	if b.MaxDeletePercent != nil {
		t.MaxDeletePercent = *b.MaxDeletePercent
		if t.MaxDeletePercent < 0 || t.MaxDeletePercent > 100 {
			errs.add("maxDeletePercent", "Enter a percentage from 0 to 100")
		}
	}
	if b.CustomTags != nil {
		var tags []string
		for _, tag := range *b.CustomTags {
			tag = strings.TrimSpace(tag)
			if strings.HasPrefix(strings.ToLower(tag), "ingestion_task:") {
				errs.add("customTags", "Tags starting with ingestion_task: are reserved")
				continue
			}
			if tag != "" && !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
		if tags == nil {
			tags = []string{}
		}
		t.CustomTagsJSON = mustJSON(tags)
	} else if creating {
		t.CustomTagsJSON = "[]"
	}
	if b.CustomMetadata != nil {
		md := map[string]string{}
		for k, v := range *b.CustomMetadata {
			k = strings.TrimSpace(k)
			if k == "" {
				errs.add("customMetadata", "Metadata keys must not be empty")
				continue
			}
			if strings.HasPrefix(k, sync.ReservedMetadataPrefix) {
				errs.add("customMetadata", "Keys starting with _ingestion_ are reserved")
				continue
			}
			md[k] = v
		}
		t.CustomMetadataJSON = mustJSON(md)
	} else if creating {
		t.CustomMetadataJSON = "{}"
	}

	if b.ObservationScopeMode != nil {
		t.ObservationScopeMode = *b.ObservationScopeMode
	}
	if t.ObservationScopeMode == "" {
		t.ObservationScopeMode = "global"
	}
	if t.ObservationScopeMode != "global" && t.ObservationScopeMode != "override" {
		errs.add("observationScopeMode", "Must be global or override")
	}
	if b.ObservationScope != nil {
		scope, err := b.ObservationScope.Normalize()
		if err != nil {
			errs.add("observationScope", err.Error())
		} else {
			t.ObservationScopeJSON = mustJSON(scope)
		}
	} else if t.ObservationScopeJSON == "" {
		t.ObservationScopeJSON = mustJSON(observations.Default)
	}
	if b.FilePolicyMode != nil {
		t.FilePolicyMode = *b.FilePolicyMode
	}
	if t.FilePolicyMode == "" {
		t.FilePolicyMode = models.FilePolicyGlobal
	}
	if t.FilePolicyMode != models.FilePolicyGlobal && t.FilePolicyMode != models.FilePolicyOverride {
		errs.add("filePolicyMode", "Must be global or override")
	}
	if b.FilePolicy != nil {
		t.FilePolicyJSON = mustJSON(*b.FilePolicy)
	} else if t.FilePolicyJSON == "" {
		t.FilePolicyJSON = mustJSON(connectors.DefaultFilePolicy)
	}

	if b.CronExpression != nil {
		t.CronExpression = strings.TrimSpace(*b.CronExpression)
	} else if creating && (t.SourceType == "webcal" || t.SourceType == "caldav" || t.SourceType == "email" || t.SourceType == "steam" || t.SourceType == "google_people") {
		t.CronExpression = "0 * * * *"
	}
	if _, err := scheduler.ValidateCron(t.CronExpression, "UTC", 1); err != nil {
		errs.add("cronExpression", err.Error())
	}

	if b.InlineMultimodalMode != nil {
		t.InlineMultimodalMode = *b.InlineMultimodalMode
	}
	if t.InlineMultimodalMode == "" {
		t.InlineMultimodalMode = models.FilePolicyGlobal
	}
	if t.InlineMultimodalMode != models.FilePolicyGlobal && t.InlineMultimodalMode != models.FilePolicyOverride {
		errs.add("inlineMultimodalMode", "Must be global or override")
	}
	if b.InlineMultimodalEnabled != nil {
		t.InlineMultimodalEnabled = *b.InlineMultimodalEnabled
	}
	if t.DestinationType == "knowledge" {
		if t.RetainStrategy != "" {
			errs.add("retainStrategy", "Use a knowledge ingestion strategy for this bank")
		}
		if t.InlineMultimodalEnabled {
			errs.add("inlineMultimodalEnabled", "Knowledge banks accept separate files and plain text only")
		}
		if t.ObservationScopeMode == "override" {
			errs.add("observationScopeMode", "Observation scopes apply only to memory banks")
		}
		if t.CustomMetadataJSON != "" && t.CustomMetadataJSON != "{}" {
			errs.add("customMetadata", "Knowledge banks support tags only")
		}
	} else if t.KnowledgeStrategy != "" {
		errs.add("knowledgeStrategy", "Knowledge ingestion strategies apply only to knowledge banks")
	}
	if b.PostProcessing != nil {
		cfg, err := b.PostProcessing.Normalize()
		var fe *postprocess.FieldError
		switch {
		case errors.As(err, &fe):
			errs.add("postProcessing."+fe.Field, fe.Message)
		case err != nil:
			errs.add("postProcessing", err.Error())
		default:
			t.PostProcessJSON = mustJSON(cfg)
		}
	} else if t.PostProcessJSON == "" {
		t.PostProcessJSON = mustJSON(postprocess.Default())
	}
	if creating {
		return true, errs
	}
	policyChanged := destChanged || old.KnowledgeStrategy != t.KnowledgeStrategy ||
		old.RetainStrategy != t.RetainStrategy ||
		old.CustomMetadataJSON != t.CustomMetadataJSON || old.InlineMultimodalMode != t.InlineMultimodalMode ||
		old.InlineMultimodalEnabled != t.InlineMultimodalEnabled ||
		postprocess.Parse(old.PostProcessJSON).ExecutionKey() != postprocess.Parse(t.PostProcessJSON).ExecutionKey() ||
		((t.SourceType == "notion" || t.SourceType == "siyuan") && (old.ObservationScopeMode != t.ObservationScopeMode || (t.ObservationScopeMode == "override" && old.ObservationScopeJSON != t.ObservationScopeJSON)))
	if policyChanged {
		t.PolicyRevision++
	}
	// Tags are already part of each fingerprint. Keep the policy revision
	// stable for a tag-only edit so an unchanged document can use PATCH.
	tagsChanged := old.CustomTagsJSON != t.CustomTagsJSON
	if policyChanged || tagsChanged {
		t.ReconcileRequired = true
	}
	if destChanged || old.SourceCredentialID != t.SourceCredentialID {
		resetCursor = true
	}
	for _, f := range info.Fields {
		if reflect.DeepEqual(oldCfg[f.Key], cfg[f.Key]) {
			continue
		}
		switch f.Effect {
		case connectors.EffectRebaseline:
			resetCursor = true
		default:
			t.ReconcileRequired = true
		}
	}
	if old.SourceFilterJSON != t.SourceFilterJSON || old.FilePolicyMode != t.FilePolicyMode ||
		(t.FilePolicyMode == models.FilePolicyOverride && old.FilePolicyJSON != t.FilePolicyJSON) {
		t.ReconcileRequired = true
	}
	if resetCursor {
		t.ReconcileRequired = true
	}
	if old.SourceConfigJSON != t.SourceConfigJSON || old.SourceFilterJSON != t.SourceFilterJSON ||
		old.SourceCredentialID != t.SourceCredentialID || old.FilePolicyJSON != t.FilePolicyJSON ||
		old.FilePolicyMode != t.FilePolicyMode || old.PostProcessJSON != t.PostProcessJSON ||
		old.MaxDeletePercent != t.MaxDeletePercent || policyChanged || tagsChanged {
		t.ConfigRevision++
	}
	return resetCursor, errs
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var b taskBody
	if !decode(w, r, &b) {
		return
	}
	t := models.Task{ID: uuid.NewString(), Enabled: true, ConfigRevision: 1, PolicyRevision: 1}
	if _, errs := s.applyTask(r.Context(), &t, b, true); len(errs) > 0 {
		writeValidation(w, "Please fix the highlighted fields", errs)
		return
	}
	enabled := t.Enabled
	err := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockTaskCredentials(tx, &t); err != nil {
			return err
		}
		if err := tx.Create(&t).Error; err != nil {
			return err
		}
		// GORM substitutes the model's true default for a false zero value.
		if !enabled {
			t.Enabled = false
			if err := tx.Model(&t).Update("enabled", false).Error; err != nil {
				return err
			}
		}
		return tx.Create(&models.TaskState{TaskID: t.ID}).Error
	})
	if errors.Is(err, errTaskCredentialsChanged) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Sched.SyncTask(t); err != nil {
		s.Log.Error("schedule task", "task", t.ID, "error", err)
	}
	s.Log.Info("task created", "task", t.ID)
	s.writeTask(w, r, &t, http.StatusCreated)
}

func (s *Server) patchTask(w http.ResponseWriter, r *http.Request) {
	release, err := s.Runs.BeginEdit(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	defer release()
	var t models.Task
	if err = s.DB.WithContext(r.Context()).First(&t, "id = ?", r.PathValue("id")).Error; err != nil {
		s.fail(w, err)
		return
	}
	var b taskBody
	if !decode(w, r, &b) {
		return
	}
	origDestCred, origBank, origType := t.DestinationCredentialID, t.DestinationBankID, destinationType(t.DestinationType)
	originalRevision := t.ConfigRevision
	if t.SourceType == "email" && b.ExpectedConfigRevision != nil && *b.ExpectedConfigRevision != originalRevision {
		writeError(w, http.StatusConflict, "conflict", "Email task configuration changed; reload the task")
		return
	}
	resetCursor, errs := s.applyTask(r.Context(), &t, b, false)
	if len(errs) > 0 {
		writeValidation(w, "Please fix the highlighted fields", errs)
		return
	}
	destChanged := t.DestinationCredentialID != origDestCred || t.DestinationBankID != origBank || t.DestinationType != origType
	if _, active := s.Runs.Active(t.ID); destChanged && active {
		writeError(w, http.StatusConflict, "conflict", "The destination cannot change during a run")
		return
	}
	errLocked := errors.New("destination locked")
	errChanged := fmt.Errorf("%s task configuration changed; reload the task", strings.ToUpper(t.SourceType))
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockTaskCredentials(tx, &t); err != nil {
			return err
		}
		// Re-read engine-owned fields under a row lock: a run may have
		// locked the destination since the task was loaded.
		var cur models.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("destination_locked", "config_revision", "reconcile_required").First(&cur, "id = ?", t.ID).Error; err != nil {
			return err
		}
		if cur.ConfigRevision != originalRevision {
			return errChanged
		}
		if destChanged {
			inUse, err := destinationInUse(tx, t.ID)
			if err != nil {
				return err
			}
			if cur.DestinationLocked || inUse {
				return errLocked
			}
		}
		t.DestinationLocked = cur.DestinationLocked
		if t.SourceType == "email" && cur.ReconcileRequired {
			t.ReconcileRequired = true
		}
		if err := tx.Save(&t).Error; err != nil {
			return err
		}
		if resetCursor {
			// Require full rebaseline: forget the cursor, keep the ledger so
			// unchanged items are not re-uploaded and removed ones are deleted.
			return tx.Model(&models.TaskState{}).Where("task_id = ?", t.ID).
				Updates(map[string]any{"committed_cursor_json": "", "last_full_reconcile_at": nil}).Error
		}
		return nil
	})
	if errors.Is(err, errChanged) || errors.Is(err, errTaskCredentialsChanged) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if errors.Is(err, errLocked) {
		writeValidation(w, "Please fix the highlighted fields", map[string]string{
			"destinationBankId": "This destination has active or previous writes. Clone the task to change it."})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Sched.SyncTask(t); err != nil {
		s.Log.Error("schedule task", "task", t.ID, "error", err)
	}
	s.writeTask(w, r, &t, http.StatusOK)
}

func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, release, err := s.Runs.BeginMaintenance(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	defer release()
	r = r.WithContext(ctx)
	deleteDocuments := false
	if raw := r.URL.Query().Get("deleteDocuments"); raw != "" {
		deleteDocuments, err = strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "deleteDocuments must be a boolean")
			return
		}
	}
	var t models.Task
	if err = s.DB.WithContext(r.Context()).First(&t, "id = ?", id).Error; err != nil {
		s.fail(w, err)
		return
	}
	if t.SourceType == connectors.SourceCloudflareCrawl && !deleteDocuments {
		_, releaseBank, err := s.lockSharedDocuments(ctx, &t)
		if err != nil {
			s.fail(w, err)
			return
		}
		defer releaseBank()
	}
	if deleteDocuments {
		deleted, err := s.clearDocuments(ctx, &t)
		if err != nil {
			s.documentCleanupError(w, deleted, err)
			return
		}
	} else if err := s.checkPendingRetains(ctx, &t); err != nil {
		s.documentCleanupError(w, 0, err)
		return
	}
	if src, ok := connectors.Source(t.SourceType); ok {
		if cleaner, ok := src.(connectors.TaskCleaner); ok {
			if err := cleaner.CleanupTask(ctx, id); err != nil {
				s.fail(w, err)
				return
			}
		}
	}
	s.Sched.RemoveTask(id)
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var runIDs []string
		if err := tx.Model(&models.TaskRun{}).Where("task_id = ?", id).Pluck("id", &runIDs).Error; err != nil {
			return err
		}
		if len(runIDs) > 0 {
			if err := tx.Where("run_id IN ?", runIDs).Delete(&models.HindsightOperation{}).Error; err != nil {
				return err
			}
		}
		for _, m := range []any{&models.GooglePeopleScanContact{}, &models.GooglePeopleScanAlias{}, &models.GooglePeopleIdentity{}, &models.SteamPlayerSnapshot{}, &models.EmailScanOccurrence{}, &models.EmailScanIdentity{}, &models.EmailOccurrence{}, &models.EmailIdentity{}, &models.SourceJob{}, &models.TaskRun{}, &models.TaskItem{}, &models.TaskState{}} {
			if err := tx.Where("task_id = ?", id).Delete(m).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&models.Task{}, "id = ?", id).Error
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("task deleted", "task", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) runTask(mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var t models.Task
		if err := s.DB.WithContext(r.Context()).First(&t, "id = ?", id).Error; err != nil {
			s.fail(w, err)
			return
		}
		if mode == models.SyncReprocess && (destinationType(t.DestinationType) != "memory" || t.SourceType == connectors.SourceCloudflareCrawl) {
			writeError(w, http.StatusBadRequest, "bad_request", "Only non-shared memory bank tasks support reprocessing")
			return
		}
		runID, err := s.Runs.Start(id, models.TriggerManual, mode, nil, false)
		if errors.Is(err, runner.ErrAlreadyRunning) {
			writeError(w, http.StatusConflict, "conflict", err.Error())
			return
		}
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, runTriggeredDTO{runID})
	}
}

func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request) {
	if !s.Runs.Cancel(r.PathValue("id")) {
		cancelled, err := s.Runs.RetrySourceCancellation(r.Context(), r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusBadGateway, "upstream", err.Error())
			return
		}
		if cancelled {
			writeJSON(w, http.StatusAccepted, cancelDTO{true})
			return
		}
		writeError(w, http.StatusConflict, "conflict", "task is not running")
		return
	}
	writeJSON(w, http.StatusAccepted, cancelDTO{true})
}

func (s *Server) validateCron(w http.ResponseWriter, r *http.Request) {
	var b cronBody
	if !decode(w, r, &b) {
		return
	}
	global, err := s.Settings.Get(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	next, err := scheduler.ValidateCron(b.CronExpression, global.Timezone, 3)
	if err != nil {
		writeJSON(w, http.StatusOK, cronDTO{false, err.Error(), []string{}})
		return
	}
	runs := make([]string, 0, len(next))
	for _, t := range next {
		runs = append(runs, t.Format(time.RFC3339))
	}
	writeJSON(w, http.StatusOK, cronDTO{true, "", runs})
}

func (s *Server) dryRunTask(w http.ResponseWriter, r *http.Request) {
	preview, err := s.Runs.DryRun(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, runner.ErrAlreadyRunning):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, gorm.ErrRecordNotFound):
		s.fail(w, err)
	case err != nil:
		writeError(w, http.StatusBadGateway, "upstream", err.Error())
	default:
		writeJSON(w, http.StatusOK, preview)
	}
}
