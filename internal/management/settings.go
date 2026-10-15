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
	LegacyStageForm             bool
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
	if r.Method == "POST" {
		for key, values := range r.PostForm {
			if key != "reviewer_order" && len(values) != 1 {
				reject(ctx, w, 400, "form_invalid", "Settings form contains duplicate fields.")
				return
			}
		}
		version := r.PostForm.Get("reviewer_list_version")
		if version != "" && version != "1" && version != "2" && version != "3" && version != "4" {
			reject(ctx, w, 409, "settings_form_outdated", "The settings form format changed. Reload settings before saving.")
			return
		}
		for _, key := range []string{"remove_all", "reset_list"} {
			if r.PostForm.Has(key) && r.PostForm.Get(key) != "on" {
				reject(ctx, w, 400, "form_invalid", "Invalid settings action.")
				return
			}
		}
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
	savedDefaults := doc.Defaults
	v := settingsView{ProviderDefaults: reviewsettings.Defaults().ReviewerInstances(), MaxEnabledReviewers: reviewsettings.MaxEnabledReviewers, MaxListedRepositories: MaxListedRepositories, Revision: doc.Revision, Saved: r.Method == "GET" && r.URL.Query().Get("saved") == "1"}
	optionCatalog := reviewerOptionCatalog
	if h.Catalog != nil {
		views, catalogErr := h.Catalog.Views(ctx, false, r.Method == "GET")
		if catalogErr != nil {
			slog.ErrorContext(ctx, "model_catalog_settings_unavailable", "reason", "catalog_unavailable")
		}
		v.Catalog = views
		optionCatalog = make(map[string]reviewerChoices)
		for _, view := range views {
			choices := reviewerOptionCatalog[view.Provider]
			if view.Updated > 0 {
				choices = reviewerChoices{Models: view.Models, Efforts: view.Efforts}
			}
			optionCatalog[view.Provider] = choices
		}
	}
	v.options = optionCatalog
	for _, provider := range reviewsettings.Providers {
		choices := optionCatalog[provider]
		v.ProviderChoices = append(v.ProviderChoices, providerChoiceSet{Provider: provider, Models: choices.Models, Efforts: choices.Efforts})
	}
	id := r.URL.Query().Get("repository")
	removeID := ""
	if r.Method == "POST" {
		id = r.PostForm.Get("repository")
		removeID = strings.TrimSpace(r.PostForm.Get("remove_inaccessible"))
		if removeID != "" {
			id = ""
		}
	}
	// installationSettings is the GitHub installation settings page the
	// readiness check reported, even with a failure it names as the fix.
	var installationSettings string
	loadRepositories := func() error {
		if h.Readiness == nil {
			return fail("readiness_unconfigured", "GitHub repository access cannot be checked", nil)
		}
		installation, err := h.Readiness(ctx)
		installationSettings = installation.SettingsURL
		if err == nil {
			v.Repositories = installation.Repositories
			v.ListIncomplete, v.ListTruncated = installation.Incomplete, installation.Truncated
		}
		return err
	}
	listUnavailable := func(err error) {
		// Never the raw readiness text: it can carry GitHub or SDK text.
		v.RepositoryError = readinessMessage("The GitHub repository list is unavailable", err) + " You can still edit installation defaults."
		v.RepositorySettingsURL = installationSettings
		readinessFailed(ctx, 200, "repository_list_unavailable", err)
	}
	// GitHub's current installation metadata is authoritative, not form names.
	// Saving installation defaults needs no repository-specific GitHub authority.
	listOK := false
	if r.Method == "GET" || id != "" || removeID != "" {
		if err := loadRepositories(); err != nil {
			if id != "" || removeID != "" {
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
				render(ctx, w, status, page{Title: "Unable to continue", Message: message, Installation: InstallationStatus{SettingsURL: installationSettings}})
				return
			}
			listUnavailable(err)
		} else {
			listOK = true
		}
	}
	if listOK && !v.ListIncomplete {
		accessible := map[string]struct{}{}
		for _, repo := range v.Repositories {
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
			v.Inaccessible = append(v.Inaccessible, Repository{ID: n, Name: override.Name})
		}
		sort.Slice(v.Inaccessible, func(i, j int) bool {
			if v.Inaccessible[i].Name != v.Inaccessible[j].Name {
				return v.Inaccessible[i].Name < v.Inaccessible[j].Name
			}
			return v.Inaccessible[i].ID < v.Inaccessible[j].ID
		})
	}
	if removeID != "" {
		for _, repo := range v.Repositories {
			if repo.ID > 0 && strconv.FormatInt(repo.ID, 10) == removeID {
				reject(ctx, w, 403, "repository_accessible", "This repository is accessible to the installed GitHub App. Edit it from the repository list.", "repository_id", repo.ID)
				return
			}
		}
		if v.ListIncomplete {
			listIncomplete(ctx, w, v.ListTruncated, "remove_override", true)
			return
		}
		if _, ok := doc.Repositories[removeID]; !ok {
			reject(ctx, w, 403, "override_absent", "No stored override exists for that repository.")
			return
		}
	}
	if id != "" {
		for _, repo := range v.Repositories {
			if repo.ID > 0 && strconv.FormatInt(repo.ID, 10) == id {
				v.Repository = repo
				break
			}
		}
		if v.Repository.ID == 0 {
			if v.ListIncomplete {
				listIncomplete(ctx, w, v.ListTruncated, "load_repository", r.Method == "POST")
				return
			}
			reject(ctx, w, 403, "repository_inaccessible", "This repository is not accessible to the installed GitHub App. Refresh the repository list.")
			return
		}
	}
	effective := doc.Defaults
	if v.Repository.ID > 0 {
		snapshot, resolveErr := doc.Resolve(v.Repository.ID)
		if resolveErr != nil {
			if r.Method != "GET" && r.PostForm.Get("remove_all") != "on" {
				unavailable(ctx, w, "settings_resolve", resolveErr, "repository_id", v.Repository.ID)
				return
			}
			if r.Method == "GET" {
				operationFailed(ctx, http.StatusServiceUnavailable, "settings_resolve", resolveErr, "repository_id", v.Repository.ID)
			}
			v.ResolutionFailed = true
			v.ReloadBeforeRetry = true
			v.Saved = false
			v.Error = "Stored repository overrides could not be resolved. Remove all repository overrides to inherit installation defaults, or restore the matching installation reviewer first."
		}
		if resolveErr == nil {
			effective = snapshot.Settings
		}
	}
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
	v.LegacyStageForm = r.Method == "POST" && removeID == "" && r.PostForm.Get("remove_all") != "on" && r.PostForm.Get("reviewer_list_version") != "3" && r.PostForm.Get("reviewer_list_version") != "4"
	if v.LegacyStageForm {
		if doc.Defaults.Normalization != nil || doc.Defaults.Combination != nil || override.NormalizationFields != nil || override.CombinationFields != nil {
			reject(ctx, w, 409, "settings_form_outdated", "Normalization and combination now have separate settings. Reload settings before saving.", "repository_id", v.Repository.ID)
			return
		}
		synthesisFields := override.ExplicitSynthesis()
		v.Rows = append(v.Rows, settingsRow{Repository: v.Repository.ID > 0, HasDefault: true, Provider: "codex", Fields: map[string]bool{"model": synthesisFields.Model == nil, "reasoning": synthesisFields.Reasoning == nil}, ID: "synthesis", Name: "Final review · Codex", Synthesis: true, Inherited: v.Repository.ID > 0 && override.Synthesis == nil, Model: effective.Synthesis.Model, Reasoning: effective.Synthesis.Reasoning, DefaultModel: doc.Defaults.Synthesis.Model, DefaultReasoning: doc.Defaults.Synthesis.Reasoning})
	} else {
		v.Rows = append(v.Rows, agentSettingsRows(effective, doc.Defaults, override, v.Repository.ID > 0)...)
	}
	for _, item := range doc.Defaults.ReviewerInstances() {
		v.InstallationRows = append(v.InstallationRows, settingsRow{ID: item.ID, Provider: item.Provider, Name: providerNames[item.Provider], Label: item.Label, DefaultLabel: item.Label, Enabled: item.Enabled, DefaultEnabled: item.Enabled, Model: item.Model, DefaultModel: item.Model, Reasoning: item.Reasoning, DefaultReasoning: item.Reasoning, ReviewIntensity: item.EffectiveReviewIntensity(), DefaultReviewIntensity: item.EffectiveReviewIntensity(), Repository: v.Repository.ID > 0, HasDefault: true, Fields: map[string]bool{"label": true, "enabled": true, "model": true, "reasoning": true, "review_intensity": true}})
	}
	status := http.StatusOK
	if v.ResolutionFailed {
		status = http.StatusServiceUnavailable
	}
	// A POST re-rendered as a client outcome (conflict or invalid input) logs
	// one rejection record before rendering; 503s log their own failure.
	var rejection string
	var rejectionErr error
	var rejectionField string
	rejectionRepository := any(v.Repository.ID)
	if r.Method == "POST" {
		revision, parseErr := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		v.Revision = revision
		if parseErr != nil || revision < 0 {
			reject(ctx, w, 400, "settings_revision_invalid", "Invalid settings revision. Reload the page.")
			return
		}
		if r.PostForm.Get("remove_all") == "on" {
			if v.Repository.ID <= 0 {
				reject(ctx, w, 400, "repository_required", "Select a repository before removing its overrides.")
				return
			}
			removeID = id
		}
		if removeID != "" {
			v.ReloadBeforeRetry = true
			// removeID names a stored override (checked above).
			rejectionRepository = removeID
			if revision != doc.Revision {
				v.Error = reviewsettings.ErrConflict.Error()
				status, rejection, rejectionErr = 409, "settings_revision_conflict", reviewsettings.ErrConflict
			} else {
				delete(doc.Repositories, removeID)
				err = h.Settings.Save(ctx, doc, revision)
				if errors.Is(err, reviewsettings.ErrConflict) {
					v.Error = err.Error()
					status, rejection, rejectionErr = 409, "settings_revision_conflict", err
				} else if rejected := saveRejection(err); rejected != "" {
					// The removed override is gone, so a refusal concerns
					// other saved settings.
					v.Error = removalRejectionMessage(err)
					status, rejection, rejectionErr = 400, rejected, saveRejectionCause(err)
				} else if err != nil {
					operationFailed(ctx, http.StatusServiceUnavailable, "settings_save", err, "repository_id", removeID)
					v.Error = "Repository override removal could not be confirmed. Reload saved settings to check their current state before retrying."
					status = http.StatusServiceUnavailable
				} else {
					event := "review_settings_inaccessible_override_removed"
					if id != "" {
						event = "review_settings_repository_overrides_removed"
					}
					slog.InfoContext(ctx, event, "repository_id", removeID, "revision", revision+1)
					location := "/settings?saved=1"
					if id != "" {
						location += "&repository=" + id
					}
					http.Redirect(w, r, location, http.StatusSeeOther)
					return
				}
			}
		} else {
			v.EditsSubmitted = true
			updated := reviewsettings.Override{Name: v.Repository.Name, Reviewers: map[string]reviewsettings.Reviewer{}}
			sparseForm := (r.PostForm.Get("reviewer_list_version") == "2" || r.PostForm.Get("reviewer_list_version") == "3" || r.PostForm.Get("reviewer_list_version") == "4") && v.Repository.ID > 0
			listForm := r.PostForm.Get("reviewer_list_version") == "1" || r.PostForm.Get("reviewer_list_version") == "2" || r.PostForm.Get("reviewer_list_version") == "3" || r.PostForm.Get("reviewer_list_version") == "4"
			if sparseForm {
				if r.PostForm.Get("reviewer_list_version") == "4" {
					updated = parseBlockSettings(r, doc, &v)
				} else {
					updated = parseSparseSettings(r, doc, &v)
				}
			} else {
				if !listForm && effective.Instances != nil {
					reject(ctx, w, 409, "settings_form_outdated", "The reviewer list format changed. Reload settings before saving.", "repository_id", v.Repository.ID)
					return
				}
				v.ReviewersInherited = v.Repository.ID > 0 && r.PostForm.Get("reviewers_inherit") == "on"
				if listForm && !v.ReviewersInherited {
					synthesis := []settingsRow{}
					for _, row := range v.Rows {
						if row.Synthesis {
							synthesis = append(synthesis, row)
						}
					}
					v.Rows = nil
					for _, rowID := range r.PostForm["reviewer_order"] {
						provider := r.PostForm.Get(rowID + "_provider")
						v.Rows = append(v.Rows, settingsRow{ID: rowID, Provider: provider, Label: strings.TrimSpace(r.PostForm.Get(rowID + "_label")), Name: providerNames[provider]})
					}
					v.Rows = append(v.Rows, synthesis...)
				}
				instances := []reviewsettings.Instance{}
				v.FollowupsInherited = v.Repository.ID > 0 && r.PostForm.Get("followups_inherit") == "on"
				if v.FollowupsInherited {
					v.Followups = v.DefaultFollowups
				} else if values, submitted := r.PostForm["automatic_followups"]; submitted {
					v.Followups = strings.TrimSpace(values[0])
					limit, parseErr := strconv.Atoi(v.Followups)
					if parseErr != nil || limit < 0 {
						v.Error = "Automatic follow-ups must be a non-negative whole number."
						rejectionField = "automatic_followups"
					} else if v.Repository.ID > 0 {
						updated.AutomaticFollowups = &limit
					} else {
						doc.Defaults.AutomaticFollowups = &limit
					}
				} else {
					// Older open forms do not erase a saved follow-up override.
					updated.AutomaticFollowups = override.AutomaticFollowups
				}
				for i := range v.Rows {
					row := &v.Rows[i]
					if row.Synthesis && !v.LegacyStageForm {
						previous := reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
						readAgentSettingsRow(r, row, v.Repository.ID > 0, previous, optionCatalog)
						if row.Error != "" {
							v.Error = "Settings were not saved. Check the highlighted rows below."
							v.HasFieldErrors = true
						}
						selection := reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
						if row.ID == "_normalization" {
							doc.Defaults.Normalization = &selection
						} else {
							doc.Defaults.Combination = &selection
						}
						continue
					}
					row.Inherited = v.Repository.ID > 0 && r.PostForm.Get(row.ID+"_inherit") == "on"
					if listForm && !row.Synthesis {
						row.Inherited = v.ReviewersInherited
					}
					if row.Inherited {
						row.Model, row.Reasoning, row.Enabled = row.DefaultModel, row.DefaultReasoning, row.DefaultEnabled
						row.ReviewIntensity = row.DefaultReviewIntensity
						continue
					}
					row.Enabled = r.PostForm.Get(row.ID+"_enabled") == "on"
					row.Model = submittedChoice(r, row.ID+"_model")
					row.Reasoning = submittedChoice(r, row.ID+"_reasoning")
					if row.Provider == "antigravity" {
						row.Model = antigravityModelID(row.Model)
						// A fixed Gemini variant has no effort control. Use its effort
						// only when the control was omitted; a submitted conflict must
						// fail validation instead of being replaced.
						if fixed := reviewsettings.AntigravityModelEffort(row.Model); fixed != "" && !r.PostForm.Has(row.ID+"_reasoning") {
							row.Reasoning = fixed
						}
					}
					selection := reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}
					if row.Provider == "claude" {
						// Preserve the saved intensity when an older open form omits it.
						if r.PostForm.Has(row.ID + "_review_intensity") {
							row.ReviewIntensity = strings.TrimSpace(r.PostForm.Get(row.ID + "_review_intensity"))
						}
						selection.ReviewIntensity = row.ReviewIntensity
					}
					validationErr := selection.ValidateForProvider(row.Provider)
					if row.Provider == "claude" && row.ReviewIntensity == "" {
						validationErr = &reviewsettings.SelectionError{Field: "review_intensity", Message: "Choose low, medium, or high review intensity"}
					}
					if validationErr != nil {
						row.Error = validationErr.Error()
						var fieldError *reviewsettings.SelectionError
						if errors.As(validationErr, &fieldError) {
							row.InvalidField = fieldError.Field
							if rejectionField == "" {
								rejectionField = fieldError.Field
							}
						}
						v.HasFieldErrors = true
						v.Error = "Settings were not saved. Check the highlighted rows below."
					}
					if row.Synthesis {
						if v.Repository.ID > 0 {
							updated.Synthesis = &selection
						} else {
							doc.Defaults.Synthesis = selection
						}
					} else {
						value := reviewsettings.Reviewer{Enabled: row.Enabled, Selection: selection}
						if listForm {
							instances = append(instances, reviewsettings.Instance{ID: row.ID, Provider: row.Provider, Label: row.Label, Reviewer: value})
						} else if v.Repository.ID > 0 {
							updated.Reviewers[row.ID] = value
						} else {
							doc.Defaults.Reviewers[row.ID] = value
						}
					}
				}
				if listForm && !v.ReviewersInherited {
					if err := reviewsettings.ValidateInstances(instances); err != nil {
						v.Error = err.Error()
						rejectionField = "reviewer_list"
					}
					if v.Repository.ID > 0 {
						updated.Instances = instances
						updated.Reviewers = nil
					} else {
						if err := doc.SetReviewerInstances(instances); err != nil {
							v.Error = err.Error()
							rejectionField = "reviewer_list"
						}
					}
				}
				if v.Repository.ID > 0 {
					v.ReviewersInherited = updated.Instances == nil
					for i := range v.Rows {
						row := &v.Rows[i]
						row.Repository = true
						defaults, exists := doc.Defaults.FindInstance(row.ID)
						row.HasDefault = exists && defaults.Provider == row.Provider
						row.DefaultLabel = defaults.Label
						row.DefaultEnabled = defaults.Enabled
						row.DefaultModel = defaults.Model
						row.DefaultReasoning = defaults.Reasoning
						row.DefaultReviewIntensity = defaults.EffectiveReviewIntensity()
						fields := updated.ExplicitFields(row.ID)
						row.Fields = map[string]bool{"label": fields.Label == nil, "enabled": fields.Enabled == nil, "model": fields.Model == nil, "reasoning": fields.Reasoning == nil, "review_intensity": fields.ReviewIntensity == nil}
						if row.Synthesis {
							synthesis := updated.ExplicitSynthesis()
							row.HasDefault = true
							row.Fields = map[string]bool{"model": synthesis.Model == nil, "reasoning": synthesis.Reasoning == nil}
							row.DefaultModel = doc.Defaults.Synthesis.Model
							row.DefaultReasoning = doc.Defaults.Synthesis.Reasoning
						}
					}
				}
			}
			if v.Repository.ID > 0 {
				v.ReviewersInherited = !updated.ReviewersCustomized()
				for i := range v.Rows {
					row := &v.Rows[i]
					row.Inherited = v.ReviewersInherited
					if row.Synthesis {
						row.Inherited = updated.ExplicitAgentSelection(strings.TrimPrefix(row.ID, "_")).Empty() && updated.ExplicitSynthesis().Empty()
					}
				}
			}
			if v.Error == "" && revision != doc.Revision {
				v.Error = reviewsettings.ErrConflict.Error()
				status, rejection, rejectionErr = 409, "settings_revision_conflict", reviewsettings.ErrConflict
			}
			if v.Error == "" {
				if v.Repository.ID > 0 {
					if updated.Empty() {
						delete(doc.Repositories, id)
					} else {
						doc.Repositories[id] = updated
					}
				}
				err = h.Settings.Save(ctx, doc, revision)
				if errors.Is(err, reviewsettings.ErrConflict) {
					v.Error = err.Error()
					status, rejection, rejectionErr = 409, "settings_revision_conflict", err
				} else if rejected := saveRejection(err); rejected != "" {
					outsideEdit := errors.Is(err, reviewsettings.ErrTooManyReviewers) && rosterOutsideEdit(doc, v.Repository.ID)
					v.ReloadBeforeRetry = outsideEdit
					v.Error = saveRejectionMessage(err, outsideEdit)
					status, rejection, rejectionErr = 400, rejected, saveRejectionCause(err)
				} else if err != nil {
					operationFailed(ctx, http.StatusServiceUnavailable, "settings_save", err, "repository_id", v.Repository.ID)
					v.Error = "Settings could not be saved. Your edits are preserved below; try saving again."
					status = http.StatusServiceUnavailable
				} else {
					slog.InfoContext(ctx, "review_settings_saved", "repository_id", v.Repository.ID, "revision", revision+1)
					location := "/settings?saved=1"
					if id != "" {
						location += "&repository=" + id
					}
					http.Redirect(w, r, location, http.StatusSeeOther)
					return
				}
			}
		}
		if status == 200 {
			// Validation messages can quote submitted values, so the record
			// carries only the reason, never v.Error.
			status, rejection = 400, "settings_invalid"
		}
		if rejection != "" {
			attrs := []any{"repository_id", rejectionRepository}
			if rejection == "too_many_reviewers" {
				attrs = append(attrs, "max_enabled_reviewers", reviewsettings.MaxEnabledReviewers)
			}
			if rejection == "settings_invalid" {
				if rejectionField == "" {
					rejectionField = "document"
				}
				attrs = append(attrs, "field", rejectionField)
			}
			rejectedFailure(ctx, status, rejection, rejectionErr, attrs...)
		}
		if id == "" && removeID == "" {
			if err := loadRepositories(); err != nil {
				listUnavailable(err)
			}
		}
	}
	// An older shared-stage form may fail validation or storage. Render its
	// retained draft in the current two-block UI so retry/reset has current intent.
	if v.LegacyStageForm {
		rows := []settingsRow{}
		for _, row := range v.Rows {
			if !row.Synthesis {
				rows = append(rows, row)
				continue
			}
			draft := reviewsettings.Settings{Synthesis: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
			explicit := reviewsettings.Override{}
			if !row.Inherited {
				explicit.Synthesis = &draft.Synthesis
			}
			stages := agentSettingsRows(draft, savedDefaults, explicit, v.Repository.ID > 0)
			for i := range stages {
				stages[i].Error, stages[i].InvalidField = row.Error, row.InvalidField
			}
			rows = append(rows, stages...)
		}
		v.Rows = rows
		v.LegacyStageForm = false
	}
	title := "Review settings"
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
		if row.Synthesis && row.ID == "synthesis" {
			provider = "codex"
		}
		choices := optionCatalog[provider]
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
	render(ctx, w, status, page{Title: title, User: session.User, Owner: c.Owner, CSRF: session.CSRF, Settings: &v})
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
