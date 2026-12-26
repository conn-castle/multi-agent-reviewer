package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// These presentation types preserve reviewer identity and whole-block
// inheritance. Credentials and approval material are never in the snapshot.
type workspaceReviewer struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
	Enabled   bool   `json:"enabled"`
	Intensity string `json:"intensity,omitempty"`
}

type workspaceStage struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
}

type workspaceConfig struct {
	Reviewers   *[]workspaceReviewer `json:"reviewers,omitempty"`
	Normalize   *workspaceStage      `json:"normalize,omitempty"`
	Consolidate *workspaceStage      `json:"combine,omitempty"`
	Followups   *int                 `json:"followups,omitempty"`
}

type workspaceRepository struct {
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	Overrides workspaceConfig `json:"overrides"`
}

type workspaceConnection struct {
	Refresh    bool   `json:"refresh"`
	Disconnect bool   `json:"disconnect"`
	Provider   string `json:"provider"`
	Connected  bool   `json:"connected"`
	State      string `json:"state"`
	Message    string `json:"message"`
	Attempt    string `json:"attempt,omitempty"`
	Start      bool   `json:"start"`
	CheckedAt  string `json:"checkedAt"`
}

func workspaceRows(rows []reviewsettings.Instance) *[]workspaceReviewer {
	out := make([]workspaceReviewer, 0, len(rows))
	for _, r := range rows {
		out = append(out, workspaceReviewer{r.ID, r.Label, providerNames[r.Provider], r.Model, r.Reasoning, r.Enabled, r.ReviewIntensity})
	}
	return &out
}

func workspaceAgent(s reviewsettings.AgentSelection) *workspaceStage {
	return &workspaceStage{providerNames[s.Agent], s.Model, s.Reasoning}
}

func workspaceDefaults(s reviewsettings.Settings) workspaceConfig {
	limit := s.FollowupLimit()
	return workspaceConfig{workspaceRows(s.ReviewerInstances()), workspaceAgent(s.NormalizeSelection()), workspaceAgent(s.ConsolidateSelection()), &limit}
}

func workspaceOverride(o reviewsettings.Override, effective reviewsettings.Settings) workspaceConfig {
	var out workspaceConfig
	if o.Instances != nil {
		out.Reviewers = workspaceRows(o.Instances)
	}
	if o.NormalizeFields != nil {
		out.Normalize = workspaceAgent(effective.NormalizeSelection())
	}
	if o.ConsolidateFields != nil {
		out.Consolidate = workspaceAgent(effective.ConsolidateSelection())
	}
	out.Followups = o.AutomaticFollowups
	return out
}

func workspaceJSON(ctx context.Context, w http.ResponseWriter, status int, value any) {
	writeWorkspaceJSON(ctx, w, status, "application/json; charset=utf-8", value)
}

func writeWorkspaceJSON(ctx context.Context, w http.ResponseWriter, status int, contentType string, value any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.ErrorContext(ctx, "workspace_response_failed", "reason", "response_write_failed", logctx.CauseOf(err).Attr())
	}
}

func workspaceError(r *http.Request, w http.ResponseWriter, status int, reason, message string, causes ...error) {
	var cause error
	if len(causes) > 0 {
		cause = causes[0]
	}
	if status >= 500 {
		operationFailed(r.Context(), status, reason, cause)
	} else {
		rejected(r.Context(), status, reason)
	}
	workspaceJSON(r.Context(), w, status, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{reason, message})
}

// workspaceView is the authenticated workspace snapshot shared by the API and
// the initial page. Credentials and approval material are never included.
type workspaceView struct {
	Update              *lifecycle.Summary         `json:"update,omitempty"`
	CSRF                string                     `json:"csrf"`
	Revision            int64                      `json:"revision"`
	User                User                       `json:"user"`
	Owner               User                       `json:"owner"`
	Identity            branding.Installation      `json:"identity"`
	Defaults            workspaceConfig            `json:"defaults"`
	ProviderDefaults    workspaceConfig            `json:"providerDefaults"`
	Repositories        []workspaceRepository      `json:"repositories"`
	Connections         []workspaceConnection      `json:"connections"`
	Models              map[string]reviewerChoices `json:"models"`
	Catalog             []catalogView              `json:"catalog"`
	Administrators      []User                     `json:"administrators"`
	AccountLinked       bool                       `json:"accountLinked"`
	AccountWarning      string                     `json:"accountWarning,omitempty"`
	AccountMessage      string                     `json:"accountMessage"`
	Ready               bool                       `json:"ready"`
	GitHubReviewAccount string                     `json:"githubReviewAccount"`
	GitHubMessage       string                     `json:"githubMessage"`
	ProviderMessage     string                     `json:"providerMessage"`
	RepositoriesError   bool                       `json:"repositoriesError"`
	RepositoriesMore    bool                       `json:"repositoriesIncomplete"`
	GitHubSettingsURL   string                     `json:"githubSettingsURL"`
	AppPermissionsURL   *string                    `json:"githubPermissionsURL,omitempty"`
	Installed           bool                       `json:"installed"`
	InstallationMessage string                     `json:"installationMessage"`
}

type workspaceFailure struct {
	status          int
	reason, message string
	err             error
}

func (h Handler) workspaceSnapshot(w http.ResponseWriter, r *http.Request, c Config, session Record) {
	if r.Method != http.MethodGet {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	grants, err := h.Store.List(r.Context(), grantsKey(c))
	if err != nil {
		workspaceError(r, w, 503, "workspace_administrators_unavailable", "Administrator access could not be read. Retry shortly.", err)
		return
	}
	p := page{Owner: c.Owner, User: session.User}
	h.readiness(r.Context(), &p)
	h.dashboardNext(r.Context(), &p)
	h.reportInstallationDetails(r.Context(), &p)
	view, failed := h.workspaceState(r.Context(), c, session, p, grants)
	if failed != nil {
		workspaceError(r, w, failed.status, failed.reason, failed.message, failed.err)
		return
	}
	workspaceJSON(r.Context(), w, 200, view)
}

// workspaceState builds the snapshot from readiness already computed into p,
// so a caller that also renders p performs those checks once.
func (h Handler) workspaceState(ctx context.Context, c Config, session Record, p page, grants []Record) (*workspaceView, *workspaceFailure) {
	if h.Settings == nil {
		return nil, &workspaceFailure{503, "settings_unconfigured", "Review settings are unavailable in this installation.", nil}
	}
	doc, err := h.Settings.Load(ctx)
	if err != nil {
		return nil, &workspaceFailure{503, "workspace_settings_unavailable", "Saved review settings could not be read. Retry shortly.", err}
	}
	installed, installationMessage := true, "The application infrastructure is deployed in your AWS account."
	if h.InstallationComplete != nil {
		var err error
		installed, installationMessage, err = h.InstallationComplete(ctx)
		if err != nil {
			operationFailed(ctx, 503, "workspace_installation_status_failed", err)
			installed = false
			installationMessage = "Installation status could not be confirmed. Open installation progress to retry."
			if errors.Is(err, ErrInstallationProgressMissing) {
				installationMessage = ErrInstallationProgressMissing.Error()
			}
		}
	}
	repositories := make([]workspaceRepository, 0, len(p.Installation.Repositories))
	for _, repository := range p.Installation.Repositories {
		id := strconv.FormatInt(repository.ID, 10)
		override, overridden := doc.Repositories[id]
		effective := doc.Defaults
		if overridden {
			// Load validates the stored document once. Resolve only this scope so
			// each override does not revalidate and marshal every other override.
			scope := reviewsettings.Document{Revision: doc.Revision, Defaults: doc.Defaults,
				Repositories: map[string]reviewsettings.Override{id: override}}
			snapshot, err := scope.Resolve(repository.ID)
			if err != nil {
				return nil, &workspaceFailure{503, "workspace_settings_invalid", "Repository settings could not be resolved. Open review settings to inspect the saved configuration.", err}
			}
			effective = snapshot.Settings
		}
		repositories = append(repositories, workspaceRepository{repository.ID, repository.Name, workspaceOverride(override, effective)})
	}
	connections := make([]workspaceConnection, 0, len(p.Providers))
	for _, provider := range p.Providers {
		connections = append(connections, workspaceConnection{provider.Refresh && !provider.Response, provider.Disconnect, provider.Name, provider.Connected, provider.State, provider.Message, provider.Attempt, provider.Start, h.now().UTC().Format(time.RFC3339)})
	}
	models := map[string]reviewerChoices{}
	for provider, choices := range reviewerOptionCatalog {
		models[providerNames[provider]] = choices
	}
	var catalog []catalogView
	if h.Catalog != nil {
		catalog, _ = h.Catalog.Views(ctx, false, false)
		for _, view := range catalog {
			if view.Updated > 0 {
				models[providerNames[view.Provider]] = reviewerChoices{view.Models, view.Efforts}
			}
		}
	}
	users := make([]User, 0, len(grants))
	for _, grant := range grants {
		users = append(users, grant.User)
	}
	update := p.Update
	return &workspaceView{update, session.CSRF, doc.Revision, session.User, c.Owner, branding.InstallationFrom(ctx), workspaceDefaults(doc.Defaults), workspaceDefaults(reviewsettings.Defaults()), repositories, connections, models, catalog, users, p.AccountLinked, p.AccountWarning, p.AccountConnection, p.Ready && p.AccountLinked && installed, p.ReviewAccount(), p.GitHubMessage, p.ProviderMessage, p.GitHubFailed, p.Installation.Incomplete, p.Installation.SettingsURL, p.Installation.PermissionsURL, installed, installationMessage}, nil
}

func workspaceProvider(name string) string {
	for key, label := range providerNames {
		if label == name {
			return key
		}
	}
	return ""
}

func (s workspaceStage) native() reviewsettings.AgentSelection {
	return reviewsettings.AgentSelection{Agent: workspaceProvider(s.Provider), Selection: reviewsettings.Selection{Model: s.Model, Reasoning: s.Reasoning}}
}

func (s workspaceConfig) native() reviewsettings.Settings {
	var out reviewsettings.Settings
	if s.Reviewers != nil {
		out.Instances = make([]reviewsettings.Instance, 0, len(*s.Reviewers))
		for _, r := range *s.Reviewers {
			out.Instances = append(out.Instances, reviewsettings.Instance{ID: r.ID, Label: r.Label, Provider: workspaceProvider(r.Provider), Reviewer: reviewsettings.Reviewer{Enabled: r.Enabled, Selection: reviewsettings.Selection{Model: r.Model, Reasoning: r.Reasoning, ReviewIntensity: r.Intensity}}})
		}
	}
	if s.Normalize != nil {
		value := s.Normalize.native()
		out.Normalize = &value
	}
	if s.Consolidate != nil {
		value := s.Consolidate.native()
		out.Consolidate = &value
	}
	out.AutomaticFollowups = s.Followups
	return out
}

func workspaceAgentOverride(s *reviewsettings.AgentSelection) *reviewsettings.AgentSelectionOverride {
	if s == nil {
		return nil
	}
	return &reviewsettings.AgentSelectionOverride{Agent: &s.Agent, Model: &s.Model, Reasoning: &s.Reasoning}
}

func (h Handler) workspaceSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	for key, values := range r.PostForm {
		if (key != "csrf" && key != "revision" && key != "repository" && key != "config") || len(values) != 1 {
			workspaceError(r, w, 400, "workspace_form_invalid", "Invalid settings submission.")
			return
		}
	}
	var submitted *workspaceConfig
	decoder := json.NewDecoder(bytes.NewBufferString(r.PostForm.Get("config")))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&submitted) != nil || submitted == nil || decoder.Decode(new(any)) != io.EOF {
		workspaceError(r, w, 400, "workspace_config_invalid", "Invalid review configuration.")
		return
	}
	revision, err := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	if err != nil || revision < 0 || h.Settings == nil {
		workspaceError(r, w, 400, "workspace_revision_invalid", "Reload saved settings before saving changes.")
		return
	}
	doc, err := h.Settings.Load(r.Context())
	if err != nil {
		workspaceError(r, w, 503, "workspace_settings_unavailable", "Saved settings could not be read. Your changes have not been saved.", err)
		return
	}
	if doc.Revision != revision {
		workspaceError(r, w, 409, "workspace_settings_conflict", "Settings changed in another session. Reload saved settings before retrying; your unsaved entries are retained.")
		return
	}
	settings := submitted.native()
	id := r.PostForm.Get("repository")
	if id == "" {
		if submitted.Reviewers == nil || submitted.Normalize == nil || submitted.Consolidate == nil || submitted.Followups == nil {
			workspaceError(r, w, 400, "workspace_defaults_incomplete", "Every installation-default block is required.")
			return
		}
		doc.Defaults = settings
	} else {
		repositoryID, parseErr := strconv.ParseInt(id, 10, 64)
		if parseErr != nil || repositoryID <= 0 || strconv.FormatInt(repositoryID, 10) != id || h.Readiness == nil {
			workspaceError(r, w, 400, "workspace_repository_invalid", "Choose a connected repository.")
			return
		}
		installation, err := h.Readiness(r.Context())
		if err != nil {
			workspaceError(r, w, 502, "workspace_repository_unverified", "GitHub repository access could not be verified. No settings were changed.", err)
			return
		}
		name := ""
		for _, repository := range installation.Repositories {
			if repository.ID == repositoryID {
				name = repository.Name
				break
			}
		}
		if name == "" {
			workspaceError(r, w, 403, "workspace_repository_inaccessible", "This repository is not in the installed GitHub App's current repository list.")
			return
		}
		if doc.Repositories == nil {
			doc.Repositories = map[string]reviewsettings.Override{}
		}
		override := reviewsettings.Override{Name: name, Instances: settings.Instances, NormalizeFields: workspaceAgentOverride(settings.Normalize), ConsolidateFields: workspaceAgentOverride(settings.Consolidate), AutomaticFollowups: settings.AutomaticFollowups}
		if override.Empty() {
			delete(doc.Repositories, id)
		} else {
			doc.Repositories[id] = override
		}
	}
	if err := doc.Validate(); err != nil {
		workspaceError(r, w, 400, "workspace_config_invalid", err.Error())
		return
	}
	if err := h.Settings.Save(r.Context(), doc, revision); err != nil {
		if errors.Is(err, reviewsettings.ErrConflict) {
			workspaceError(r, w, 409, "workspace_settings_conflict", "Settings changed in another session. Reload saved settings before retrying.")
		} else if errors.Is(err, reviewsettings.ErrInvalid) {
			workspaceError(r, w, 400, "workspace_config_invalid", saveRejectionMessage(err))
		} else {
			workspaceError(r, w, 503, "workspace_settings_save_failed", "Saving could not be confirmed. Your entries are retained; reload saved settings before retrying.", err)
		}
		return
	}
	workspaceJSON(r.Context(), w, 200, struct {
		Revision int64           `json:"revision"`
		Config   workspaceConfig `json:"config"`
	}{revision + 1, *submitted})
}

func (h Handler) workspaceConnection(w http.ResponseWriter, r *http.Request) {
	provider := strings.TrimPrefix(r.URL.Path, "/api/workspace/connections/")
	connection := h.Connections.forProvider(provider)
	if !reviewsettings.Known(provider) || connection == nil {
		workspaceError(r, w, 404, "workspace_connection_unavailable", "This provider connection is unavailable.")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == http.MethodPost {
		for key, values := range r.PostForm {
			if (key != "csrf" && key != "action" && key != "attempt" && key != "response") || len(values) != 1 {
				workspaceError(r, w, 400, "workspace_form_invalid", "Invalid connection submission.")
				return
			}
		}
		var err error
		switch r.PostForm.Get("action") {
		case "start":
			err = connection.Start(r.Context(), r.PostForm.Get("attempt"), h.now())
		case "disconnect":
			err = connection.Disconnect(r.Context(), r.PostForm.Get("attempt"), h.now())
		case "check":
			// Read authoritative saved-connection status below. This is not a model or quota test.
		case "respond":
			err = connection.respond(r.Context(), r.PostForm.Get("attempt"), r.PostForm.Get("response"), h.now())
		default:
			workspaceError(r, w, 400, "workspace_connection_action_invalid", "Unsupported connection action.")
			return
		}
		if err != nil {
			status := 503
			if errors.Is(err, errAttemptStale) {
				status = 409
			}
			if errors.Is(err, errResponseInvalid) {
				status = 400
			}
			workspaceError(r, w, status, "workspace_connection_request_failed", "The connection request could not be confirmed. Reload its current status before retrying. Approval codes must come from the current provider approval page.", err)
			return
		}
	}
	record, err := connection.current(r.Context())
	if err != nil {
		workspaceError(r, w, 503, "workspace_connection_unavailable", "The connection status could not be read. Retry shortly.", err)
		return
	}
	view, err := connection.status(r.Context(), record, h.now())
	if err != nil {
		workspaceError(r, w, 503, "workspace_connection_unavailable", "The connection status could not be confirmed. Retry shortly.", err)
		return
	}
	workspaceJSON(r.Context(), w, 200, view)
}
