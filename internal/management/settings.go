package management

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

//go:embed settings.js
var settingsScript []byte

//go:embed settings.html
var settingsHTML string

//go:embed reviewer-options.json
var reviewerOptionsJSON []byte

type reviewerChoices struct {
	Models  []string `json:"models"`
	Efforts []string `json:"efforts"`
}

var reviewerOptionCatalog = func() map[string]reviewerChoices {
	var catalog struct {
		Providers map[string]reviewerChoices `json:"providers"`
	}
	if err := json.Unmarshal(reviewerOptionsJSON, &catalog); err != nil {
		panic("invalid generated reviewer options: " + err.Error())
	}
	return catalog.Providers
}()

const customChoice = "__custom__"

type settingsRow struct {
	Repository, HasDefault                  bool
	DefaultLabel                            string
	Fields                                  map[string]bool
	Provider, Label                         string
	DefaultProvider                         string
	AgentChoices                            []string
	ID, Name                                string
	Inherited, Enabled, Synthesis           bool
	Model, Reasoning                        string
	ReviewIntensity, DefaultReviewIntensity string
	DefaultModel, DefaultReasoning          string
	DefaultEnabled                          bool
	Error                                   string
	InvalidField                            string
	EffortFixed                             bool
	ModelChoices, EffortChoices             []string
	ModelChoice, DefaultModelChoice         string
	EffortChoice, DefaultEffortChoice       string
}

type providerChoiceSet struct {
	Provider string
	Models   []string
	Efforts  []string
}

type settingsView struct {
	options                     map[string]reviewerChoices
	Catalog                     []catalogView
	ProviderDefaults            []reviewsettings.Instance
	ProviderChoices             []providerChoiceSet
	ReviewersInherited          bool
	Followups, DefaultFollowups string
	FollowupsInherited          bool
	Revision                    int64
	Repository                  Repository
	Repositories                []Repository
	Inaccessible                []Repository
	Rows                        []settingsRow
	InstallationRows            []settingsRow
	Error                       string
	Saved                       bool
	EnabledCount                int
	MaxEnabledReviewers         int
	HasFieldErrors              bool
	ResolutionFailed            bool
	EditsSubmitted              bool
	ReloadBeforeRetry           bool
	RepositoryError             string
	RepositorySettingsURL       string
	ListIncomplete              bool
	// ListTruncated: the installation has more than MaxListedRepositories,
	// so reloading cannot complete the list.
	ListTruncated         bool
	MaxListedRepositories int
}

func (h Handler) settings(w http.ResponseWriter, r *http.Request, c Config, session Record) {
	ctx := r.Context()
	if r.Method == "POST" && !checkSettingsPost(ctx, w, r) {
		return
	}
	if h.Settings == nil {
		operationFailed(ctx, 503, "settings_unconfigured", nil)
		failurePage(ctx, w, 503, "Review settings are not configured for this installation.")
		return
	}
	doc, err := h.Settings.Load(ctx)
	if err != nil {
		unavailable(ctx, w, "settings_load", err)
		return
	}
	v := settingsView{ProviderDefaults: reviewsettings.Defaults().ReviewerInstances(), MaxEnabledReviewers: reviewsettings.MaxEnabledReviewers, MaxListedRepositories: MaxListedRepositories, Revision: doc.Revision, Saved: r.Method == "GET" && r.URL.Query().Get("saved") == "1"}
	h.loadModelChoices(ctx, &v)
	id, removeID := settingsTargets(r)
	if !h.loadSettingsRepositories(ctx, w, r, doc, &v, id, removeID) {
		return
	}
	if removeID != "" && !checkOverrideRemoval(ctx, w, doc, &v, removeID) {
		return
	}
	if id != "" && !selectRepository(ctx, w, r, &v, id) {
		return
	}
	effective, ok := resolveSettings(ctx, w, r, doc, &v)
	if !ok {
		return
	}
	fillSettingsRows(&v, doc, effective, id)
	status := http.StatusOK
	if v.ResolutionFailed {
		status = http.StatusServiceUnavailable
	}
	if r.Method == "POST" {
		if status, ok = h.postSettings(ctx, w, r, &doc, &v, id, removeID); !ok {
			return
		}
	}
	fillRowChoices(&v)
	render(ctx, w, status, page{Title: "Review settings", User: session.User, Owner: c.Owner, CSRF: session.CSRF, Settings: &v})
}

func checkSettingsPost(ctx context.Context, w http.ResponseWriter, r *http.Request) bool {
	for key, values := range r.PostForm {
		if key != "reviewer_order" && len(values) != 1 {
			reject(ctx, w, 400, "form_invalid", "Settings form contains duplicate fields.")
			return false
		}
	}
	version := r.PostForm.Get("reviewer_list_version")
	if version != "4" {
		reject(ctx, w, 409, "settings_form_outdated", "Submit the settings form from this page.")
		return false
	}
	for _, key := range []string{"remove_all", "reset_list"} {
		if r.PostForm.Has(key) && r.PostForm.Get(key) != "on" {
			reject(ctx, w, 400, "form_invalid", "Invalid settings action.")
			return false
		}
	}
	return true
}

// loadModelChoices offers discovered model choices, or the packaged ones without a catalog.
func (h Handler) loadModelChoices(ctx context.Context, v *settingsView) {
	v.options = reviewerOptionCatalog
	if h.Catalog != nil {
		views, catalogErr := h.Catalog.Views(ctx, false, false)
		if catalogErr != nil {
			slog.ErrorContext(ctx, "model_catalog_settings_unavailable", "reason", "catalog_unavailable")
		}
		v.Catalog = views
		v.options = make(map[string]reviewerChoices)
		for _, view := range views {
			choices := reviewerOptionCatalog[view.Provider]
			if view.Updated > 0 {
				choices = reviewerChoices{Models: view.Models, Efforts: view.Efforts}
			}
			v.options[view.Provider] = choices
		}
	}
	for _, provider := range reviewsettings.Providers {
		choices := v.options[provider]
		v.ProviderChoices = append(v.ProviderChoices, providerChoiceSet{Provider: provider, Models: choices.Models, Efforts: choices.Efforts})
	}
}

// settingsTargets returns the repository to edit and the inaccessible override to remove.
func settingsTargets(r *http.Request) (id, removeID string) {
	if r.Method != "POST" {
		return r.URL.Query().Get("repository"), ""
	}
	removeID = strings.TrimSpace(r.PostForm.Get("remove_inaccessible"))
	if removeID != "" {
		return "", removeID
	}
	return r.PostForm.Get("repository"), ""
}

// loadRepositories also returns the installation settings page a readiness failure can name as its fix.
func (h Handler) loadRepositories(ctx context.Context, v *settingsView) (string, error) {
	if h.Readiness == nil {
		return "", fail("readiness_unconfigured", "GitHub repository access cannot be checked", nil)
	}
	installation, err := h.Readiness(ctx)
	if err == nil {
		v.Repositories = installation.Repositories
		v.ListIncomplete, v.ListTruncated = installation.Incomplete, installation.Truncated
	}
	return installation.SettingsURL, err
}

func repositoryListUnavailable(ctx context.Context, v *settingsView, settingsURL string, err error) {
	// Never the raw readiness text: it can carry GitHub or SDK text.
	v.RepositoryError = readinessMessage("The GitHub repository list is unavailable", err) + " You can still edit installation defaults."
	v.RepositorySettingsURL = settingsURL
	readinessFailed(ctx, 200, "repository_list_unavailable", err)
}

// loadSettingsRepositories returns false after rendering a failure to verify repository access.
func (h Handler) loadSettingsRepositories(ctx context.Context, w http.ResponseWriter, r *http.Request, doc reviewsettings.Document, v *settingsView, id, removeID string) bool {
	// GitHub's current installation metadata is authoritative, not form names.
	// Saving installation defaults needs no repository-specific GitHub authority.
	if r.Method != "GET" && id == "" && removeID == "" {
		return true
	}
	settingsURL, err := h.loadRepositories(ctx, v)
	if err == nil {
		if !v.ListIncomplete {
			v.Inaccessible = inaccessibleOverrides(doc, v.Repositories)
		}
		return true
	}
	if id == "" && removeID == "" {
		repositoryListUnavailable(ctx, v, settingsURL, err)
		return true
	}
	message := readinessMessage("GitHub repository access could not be verified", err)
	if r.Method == "POST" {
		message += " No settings were changed."
	}
	// A failed GitHub call is an upstream failure (502); anything
	// else (such as unreadable App credentials or an installation
	// the owner must fix in GitHub) leaves the service unable to
	// verify access (503).
	status := http.StatusServiceUnavailable
	if _, _, _, githubCall := githubCallOf(err); githubCall {
		status = http.StatusBadGateway
	}
	readinessFailed(ctx, status, "repository_access_unverified", err)
	render(ctx, w, status, page{Title: "Unable to continue", Message: message, Installation: InstallationStatus{SettingsURL: settingsURL}})
	return false
}

// inaccessibleOverrides lists stored overrides of repositories missing from a complete list.
func inaccessibleOverrides(doc reviewsettings.Document, repositories []Repository) []Repository {
	var inaccessible []Repository
	accessible := map[string]struct{}{}
	for _, repo := range repositories {
		if repo.ID > 0 {
			accessible[strconv.FormatInt(repo.ID, 10)] = struct{}{}
		}
	}
	for storedID, override := range doc.Repositories {
		if _, ok := accessible[storedID]; ok {
			continue
		}
		n, parseErr := strconv.ParseInt(storedID, 10, 64)
		if parseErr != nil || n <= 0 {
			continue
		}
		inaccessible = append(inaccessible, Repository{ID: n, Name: override.Name})
	}
	sort.Slice(inaccessible, func(i, j int) bool {
		if inaccessible[i].Name != inaccessible[j].Name {
			return inaccessible[i].Name < inaccessible[j].Name
		}
		return inaccessible[i].ID < inaccessible[j].ID
	})
	return inaccessible
}

func checkOverrideRemoval(ctx context.Context, w http.ResponseWriter, doc reviewsettings.Document, v *settingsView, removeID string) bool {
	for _, repo := range v.Repositories {
		if repo.ID > 0 && strconv.FormatInt(repo.ID, 10) == removeID {
			reject(ctx, w, 403, "repository_accessible", "This repository is accessible to the installed GitHub App. Edit it from the repository list.", "repository_id", repo.ID)
			return false
		}
	}
	if v.ListIncomplete {
		listIncomplete(ctx, w, v.ListTruncated, "remove_override", true)
		return false
	}
	if _, ok := doc.Repositories[removeID]; !ok {
		reject(ctx, w, 403, "override_absent", "No stored override exists for that repository.")
		return false
	}
	return true
}

func selectRepository(ctx context.Context, w http.ResponseWriter, r *http.Request, v *settingsView, id string) bool {
	for _, repo := range v.Repositories {
		if repo.ID > 0 && strconv.FormatInt(repo.ID, 10) == id {
			v.Repository = repo
			return true
		}
	}
	if v.ListIncomplete {
		listIncomplete(ctx, w, v.ListTruncated, "load_repository", r.Method == "POST")
		return false
	}
	reject(ctx, w, 403, "repository_inaccessible", "This repository is not accessible to the installed GitHub App. Refresh the repository list.")
	return false
}

// resolveSettings returns the settings the page edits; false means it rendered a failure.
func resolveSettings(ctx context.Context, w http.ResponseWriter, r *http.Request, doc reviewsettings.Document, v *settingsView) (reviewsettings.Settings, bool) {
	if v.Repository.ID <= 0 {
		return doc.Defaults, true
	}
	snapshot, err := doc.Resolve(v.Repository.ID)
	if err == nil {
		return snapshot.Settings, true
	}
	if r.Method != "GET" && r.PostForm.Get("remove_all") != "on" {
		unavailable(ctx, w, "settings_resolve", err, "repository_id", v.Repository.ID)
		return reviewsettings.Settings{}, false
	}
	if r.Method == "GET" {
		operationFailed(ctx, http.StatusServiceUnavailable, "settings_resolve", err, "repository_id", v.Repository.ID)
	}
	v.ResolutionFailed = true
	v.ReloadBeforeRetry = true
	v.Saved = false
	v.Error = "Stored repository overrides could not be resolved. Remove all repository overrides to inherit installation defaults, or restore the matching installation reviewer first."
	return doc.Defaults, true
}

// fillSettingsRows builds the rows for id, the selected repository's stored
// override key ("" for installation defaults).
func fillSettingsRows(v *settingsView, doc reviewsettings.Document, effective reviewsettings.Settings, id string) {
	override := doc.Repositories[id]
	v.Followups = strconv.Itoa(effective.FollowupLimit())
	v.DefaultFollowups = strconv.Itoa(doc.Defaults.FollowupLimit())
	v.FollowupsInherited = v.Repository.ID > 0 && override.AutomaticFollowups == nil
	v.ReviewersInherited = v.Repository.ID > 0 && !override.ReviewersCustomized()
	for _, instance := range effective.ReviewerInstances() {
		p := instance.ID
		value := instance.Reviewer
		defaults, hasDefault := doc.Defaults.FindInstance(p)
		hasDefault = hasDefault && defaults.Provider == instance.Provider
		fields := override.ExplicitFields(p)
		v.Rows = append(v.Rows, settingsRow{Repository: v.Repository.ID > 0, HasDefault: hasDefault, DefaultLabel: defaults.Label, Fields: map[string]bool{"label": fields.Label == nil, "enabled": fields.Enabled == nil, "model": fields.Model == nil, "reasoning": fields.Reasoning == nil, "review_intensity": fields.ReviewIntensity == nil}, ID: p, Provider: instance.Provider, Label: instance.Label, Name: providerNames[instance.Provider], Inherited: v.Repository.ID > 0 && v.ReviewersInherited, Enabled: value.Enabled, Model: value.Model, Reasoning: value.Reasoning, ReviewIntensity: value.EffectiveReviewIntensity(), DefaultReviewIntensity: defaults.EffectiveReviewIntensity(), DefaultModel: defaults.Model, DefaultReasoning: defaults.Reasoning, DefaultEnabled: defaults.Enabled})
	}
	v.Rows = append(v.Rows, agentSettingsRows(effective, doc.Defaults, override, v.Repository.ID > 0)...)
	for _, item := range doc.Defaults.ReviewerInstances() {
		v.InstallationRows = append(v.InstallationRows, settingsRow{ID: item.ID, Provider: item.Provider, Name: providerNames[item.Provider], Label: item.Label, DefaultLabel: item.Label, Enabled: item.Enabled, DefaultEnabled: item.Enabled, Model: item.Model, DefaultModel: item.Model, Reasoning: item.Reasoning, DefaultReasoning: item.Reasoning, ReviewIntensity: item.EffectiveReviewIntensity(), DefaultReviewIntensity: item.EffectiveReviewIntensity(), Repository: v.Repository.ID > 0, HasDefault: true, Fields: map[string]bool{"label": true, "enabled": true, "model": true, "reasoning": true, "review_intensity": true}})
	}
}

// postSettings applies a submitted form to doc, the loaded document it edits;
// false means it already wrote the response.
func (h Handler) postSettings(ctx context.Context, w http.ResponseWriter, r *http.Request, doc *reviewsettings.Document, v *settingsView, id, removeID string) (int, bool) {
	revision, parseErr := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	v.Revision = revision
	if parseErr != nil || revision < 0 {
		reject(ctx, w, 400, "settings_revision_invalid", "Invalid settings revision. Reload the page.")
		return 0, false
	}
	if r.PostForm.Get("remove_all") == "on" {
		if v.Repository.ID <= 0 {
			reject(ctx, w, 400, "repository_required", "Select a repository before removing its overrides.")
			return 0, false
		}
		removeID = id
	}
	// A POST re-rendered as a client outcome (conflict or invalid input) logs
	// one rejection record before rendering; 503s log their own failure.
	var status int
	var rejection, rejectionField string
	var rejectionErr error
	var done bool
	rejectionRepository := any(v.Repository.ID)
	if removeID != "" {
		// removeID names a stored override (checked above).
		rejectionRepository = removeID
		status, rejection, rejectionErr, done = h.removeOverride(ctx, w, r, doc, v, id, removeID, revision)
	} else {
		status, rejection, rejectionErr, done = h.saveEdits(ctx, w, r, doc, v, id, revision)
		for _, row := range v.Rows {
			if row.InvalidField != "" {
				rejectionField = row.InvalidField
				break
			}
		}
	}
	if done {
		return 0, false
	}
	if rejection != "" {
		logSettingsRejection(ctx, status, rejection, rejectionErr, rejectionRepository, rejectionField)
	}
	if id == "" && removeID == "" {
		if settingsURL, err := h.loadRepositories(ctx, v); err != nil {
			repositoryListUnavailable(ctx, v, settingsURL, err)
		}
	}
	return status, true
}

// removeOverride deletes removeID's stored override from doc and saves it;
// done means it redirected.
func (h Handler) removeOverride(ctx context.Context, w http.ResponseWriter, r *http.Request, doc *reviewsettings.Document, v *settingsView, id, removeID string, revision int64) (status int, rejection string, rejectionErr error, done bool) {
	v.ReloadBeforeRetry = true
	var err error
	if revision != doc.Revision {
		// A stale revision is refused as a conflict without saving.
		err = reviewsettings.ErrConflict
	} else {
		delete(doc.Repositories, removeID)
		if err = h.Settings.Save(ctx, *doc, revision); err == nil {
			event := "review_settings_inaccessible_override_removed"
			if id != "" {
				event = "review_settings_repository_overrides_removed"
			}
			slog.InfoContext(ctx, event, "repository_id", removeID, "revision", revision+1)
			http.Redirect(w, r, savedSettingsLocation(id), http.StatusSeeOther)
			return 0, "", nil, true
		}
	}
	// A stale revision never deleted the override. Otherwise Save refused a
	// document without it, so a validation refusal concerns other saved
	// settings, and doc keeps the unsaved deletion.
	status, rejection, rejectionErr = settingsSaveFailed(ctx, v, err, removeID, removalRejectionMessage(err), true, "Repository override removal could not be confirmed. Reload saved settings to check their current state before retrying.")
	return status, rejection, rejectionErr, false
}

// saveEdits applies the submitted settings blocks to doc and saves it; done
// means it redirected.
func (h Handler) saveEdits(ctx context.Context, w http.ResponseWriter, r *http.Request, doc *reviewsettings.Document, v *settingsView, id string, revision int64) (status int, rejection string, rejectionErr error, done bool) {
	v.EditsSubmitted = true
	updated := parseBlockSettings(r, *doc, v)
	if v.Repository.ID > 0 {
		v.ReviewersInherited = !updated.ReviewersCustomized()
		for i := range v.Rows {
			row := &v.Rows[i]
			row.Inherited = v.ReviewersInherited
			if row.Synthesis {
				row.Inherited = updated.ExplicitAgentSelection(strings.TrimPrefix(row.ID, "_")).Empty()
			}
		}
	}
	if v.Error != "" {
		// Validation messages can quote submitted values, so the record
		// carries only the reason, never v.Error.
		return http.StatusBadRequest, "settings_invalid", nil, false
	}
	var err error
	if revision != doc.Revision {
		// A stale revision is refused as a conflict without saving.
		err = reviewsettings.ErrConflict
	} else {
		// doc changes only for a Save attempt; rosterOutsideEdit reads the
		// attempted document if Save refuses it.
		if v.Repository.ID > 0 {
			if updated.Empty() {
				delete(doc.Repositories, id)
			} else {
				doc.Repositories[id] = updated
			}
		} else {
			doc.Defaults.Instances = updated.Instances
			doc.Defaults.AutomaticFollowups = updated.AutomaticFollowups
			if updated.NormalizationFields != nil {
				f := updated.NormalizationFields
				doc.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: *f.Agent, Selection: reviewsettings.Selection{Model: *f.Model, Reasoning: *f.Reasoning}}
			}
			if updated.CombinationFields != nil {
				f := updated.CombinationFields
				doc.Defaults.Combination = &reviewsettings.AgentSelection{Agent: *f.Agent, Selection: reviewsettings.Selection{Model: *f.Model, Reasoning: *f.Reasoning}}
			}
		}
		if err = h.Settings.Save(ctx, *doc, revision); err == nil {
			slog.InfoContext(ctx, "review_settings_saved", "repository_id", v.Repository.ID, "revision", revision+1)
			http.Redirect(w, r, savedSettingsLocation(id), http.StatusSeeOther)
			return 0, "", nil, true
		}
	}
	outsideEdit := errors.Is(err, reviewsettings.ErrTooManyReviewers) && rosterOutsideEdit(*doc, v.Repository.ID)
	// A validation refusal asks for a reload only when the roster limit
	// refused saved settings other than the ones shown.
	status, rejection, rejectionErr = settingsSaveFailed(ctx, v, err, v.Repository.ID, saveRejectionMessage(err, outsideEdit), outsideEdit, "Settings could not be saved. Your edits are preserved below; try saving again.")
	return status, rejection, rejectionErr, false
}

func savedSettingsLocation(id string) string {
	location := "/settings?saved=1"
	if id != "" {
		location += "&repository=" + id
	}
	return location
}

// settingsSaveFailed shows a refused or failed Save and returns its status and
// the rejection to log. A validation refusal shows rejectionMessage and sets
// ReloadBeforeRetry to reloadOnRejection.
func settingsSaveFailed(ctx context.Context, v *settingsView, err error, repositoryID any, rejectionMessage string, reloadOnRejection bool, failureMessage string) (int, string, error) {
	if errors.Is(err, reviewsettings.ErrConflict) {
		v.Error = err.Error()
		return 409, "settings_revision_conflict", err
	}
	if rejected := saveRejection(err); rejected != "" {
		v.Error = rejectionMessage
		v.ReloadBeforeRetry = reloadOnRejection
		return 400, rejected, saveRejectionCause(err)
	}
	operationFailed(ctx, http.StatusServiceUnavailable, "settings_save", err, "repository_id", repositoryID)
	v.Error = failureMessage
	return http.StatusServiceUnavailable, "", nil
}

func logSettingsRejection(ctx context.Context, status int, rejection string, err error, repositoryID any, field string) {
	attrs := []any{"repository_id", repositoryID}
	if rejection == "too_many_reviewers" {
		attrs = append(attrs, "max_enabled_reviewers", reviewsettings.MaxEnabledReviewers)
	}
	if rejection == "settings_invalid" {
		if field == "" {
			field = "document"
		}
		attrs = append(attrs, "field", field)
	}
	rejectedFailure(ctx, status, rejection, err, attrs...)
}

func fillRowChoices(v *settingsView) {
	for i := range len(v.Rows) + len(v.InstallationRows) {
		var row *settingsRow
		if i < len(v.Rows) {
			row = &v.Rows[i]
		} else {
			row = &v.InstallationRows[i-len(v.Rows)]
		}
		fixedEffort := ""
		if row.Provider == "antigravity" {
			fixedEffort = reviewsettings.AntigravityModelEffort(row.Model)
			if row.Synthesis {
				fixedEffort = (reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model}}).FixedEffort()
			}
		}
		// Hide the control only when the stored effort already matches. A
		// conflict stays visible so saving cannot replace it unnoticed.
		row.EffortFixed = fixedEffort != "" && row.Reasoning == fixedEffort && row.InvalidField != "reasoning"
		provider := row.Provider
		choices := v.options[provider]
		selectedModel, selectedEffort := row.Model, row.Reasoning
		if row.InvalidField == "model" {
			selectedModel = ""
		}
		if row.InvalidField == "reasoning" {
			selectedEffort = ""
		}
		row.ModelChoices = choicesWithSaved(choices.Models, selectedModel, row.DefaultModel)
		row.EffortChoices = choicesWithSaved(choices.Efforts, selectedEffort, row.DefaultReasoning)
		row.ModelChoice, row.DefaultModelChoice = catalogChoice(row.ModelChoices, row.Model), catalogChoice(row.ModelChoices, row.DefaultModel)
		if row.Synthesis && row.Model == "" {
			row.ModelChoice = ""
		}
		row.EffortChoice, row.DefaultEffortChoice = catalogChoice(row.EffortChoices, row.Reasoning), catalogChoice(row.EffortChoices, row.DefaultReasoning)
		if i < len(v.Rows) && !row.Synthesis && row.Enabled {
			v.EnabledCount++
		}
	}
}

func submittedChoice(r *http.Request, name string) string {
	value := strings.TrimSpace(r.PostForm.Get(name))
	if value == customChoice {
		value = strings.TrimSpace(r.PostForm.Get(name + "_custom"))
	}
	return value
}

func catalogChoice(choices []string, value string) string {
	for _, choice := range choices {
		if choice == value {
			return value
		}
	}
	return customChoice
}

func choicesWithSaved(catalog []string, values ...string) []string {
	choices := append([]string(nil), catalog...)
	for _, value := range values {
		if value != "" && catalogChoice(choices, value) == customChoice {
			choices = append(choices, value)
		}
	}
	return choices
}

// listIncomplete refuses an action that needs a repository missing from an
// incomplete list. A list the check ran out of time to finish needs a retry
// (ERROR, it failed to load); one longer than MaxListedRepositories never
// completes, so the page names the limit and the fix in GitHub (WARN, the
// installation's size is the owner's choice).
func listIncomplete(ctx context.Context, w http.ResponseWriter, truncated bool, action string, changed bool) {
	unchanged := ""
	if changed {
		unchanged = " No settings were changed."
	}
	if truncated {
		slog.WarnContext(ctx, "management_readiness_not_ready", "reason", "repository_list_truncated", "readiness_reason", "list_truncated", "response_status", 503, "action", action, "max_listed_repositories", MaxListedRepositories)
		failurePage(ctx, w, 503, fmt.Sprintf("The GitHub App can access more than %d repositories, and this page lists only the first %d, so this repository cannot be managed here.%s Limit the App to fewer repositories in its GitHub installation settings, then reload.", MaxListedRepositories, MaxListedRepositories, unchanged))
		return
	}
	operationFailed(ctx, 503, "repository_list_incomplete", nil, "action", action)
	message := "GitHub repository list is incomplete. Retry shortly to load these settings."
	if changed {
		message = "GitHub repository list is incomplete. No settings were changed. Retry shortly."
	}
	failurePage(ctx, w, 503, message)
}

// saveRejection is the client-outcome reason of a Save that the settings
// document's own validation refused: retrying cannot succeed, so it is never
// reported as a storage outage. It is empty for any other Save error.
func saveRejection(err error) string {
	switch {
	case errors.Is(err, reviewsettings.ErrTooLarge):
		return "settings_too_large"
	case errors.Is(err, reviewsettings.ErrTooManyReviewers):
		return "too_many_reviewers"
	case errors.Is(err, reviewsettings.ErrInvalid):
		return "settings_invalid"
	}
	return ""
}

// saveRejectionCause is the fixed sentinel logged as the rejection's detail;
// a specific validation message can quote submitted values.
func saveRejectionCause(err error) error {
	switch {
	case errors.Is(err, reviewsettings.ErrTooLarge):
		return reviewsettings.ErrTooLarge
	case errors.Is(err, reviewsettings.ErrTooManyReviewers):
		return reviewsettings.ErrTooManyReviewers
	}
	return reviewsettings.ErrInvalid
}

// rosterOutsideEdit reports whether the enabled-reviewer limit is exceeded
// only outside the scope this save edited (repositoryID, or the installation
// defaults when it is 0), for example by a repository saved before the limit
// existed. Document.Validate skips repositories that do not resolve, so such
// a repository is never the failing scope.
func rosterOutsideEdit(doc reviewsettings.Document, repositoryID int64) bool {
	if repositoryID == 0 {
		return doc.Defaults.ValidateRoster() == nil
	}
	snapshot, err := doc.Resolve(repositoryID)
	return err != nil || snapshot.Settings.ValidateRoster() == nil
}

// saveRejectionMessage is the page text for a Save the document's validation
// refused. Validation messages are MAR-authored and name the rule and the
// scope to fix, so the specific one is shown; Save always carries one. When
// the roster refusal concerns other saved settings (outsideEdit), the values
// on the page are not the cause, so the page says to fix that scope.
func saveRejectionMessage(err error, outsideEdit bool) string {
	if errors.Is(err, reviewsettings.ErrTooLarge) {
		return fmt.Sprintf("Settings were not saved: they would exceed the %d KiB settings storage limit. Remove unused repository overrides (set repositories to inherit the installation defaults, or remove stored overrides without GitHub access) and save again.", reviewsettings.MaxDocumentBytes/1024)
	}
	message := failure.Message(err)
	if message == "" {
		message = reviewsettings.ErrInvalid.Error()
	}
	message = "Settings were not saved: " + strings.TrimSuffix(message, ".") + "."
	if outsideEdit && errors.Is(err, reviewsettings.ErrTooManyReviewers) {
		return message + " Those settings are not the ones shown below: open them from Installation or repository above and reduce their enabled reviewers (or remove the stored override if the GitHub App can no longer access that repository), then save these again."
	}
	return message + " Check the values below and save again."
}

func removalRejectionMessage(err error) string {
	if errors.Is(err, reviewsettings.ErrTooLarge) {
		return fmt.Sprintf("Repository overrides were not removed: settings would exceed the %d KiB storage limit. No settings were changed. Remove unused repository overrides, then reload saved settings and retry the removal.", reviewsettings.MaxDocumentBytes/1024)
	}
	message := failure.Message(err)
	if message == "" {
		message = reviewsettings.ErrInvalid.Error()
	}
	message = "Repository overrides were not removed: " + strings.TrimSuffix(message, ".") + ". No settings were changed."
	if errors.Is(err, reviewsettings.ErrTooManyReviewers) {
		return message + " Open the affected saved settings from Installation or repository above and reduce their enabled reviewers (or remove that stored override if the GitHub App can no longer access its repository). Then reload saved settings and retry the removal."
	}
	return message + " Fix this error in the identified saved scope. For unresolved reviewer references, restore the matching installation reviewer ID and provider from Installation, or reset the affected repository override. Then reload saved settings and retry the removal."
}

func antigravityModelID(value string) string {
	if strings.HasPrefix(value, "Gemini ") {
		for _, level := range []string{"Low", "Medium", "High"} {
			if strings.HasSuffix(value, " ("+level+")") {
				name := strings.TrimSuffix(value, " ("+level+")")
				return strings.ToLower(strings.ReplaceAll(name, " ", "-") + "-" + level)
			}
		}
	}
	return value
}
