package management

import (
	_ "embed"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

//go:embed settings.js
var settingsScript []byte

//go:embed settings.html
var settingsHTML string

type settingsRow struct {
	Provider, Label                         string
	ID, Name                                string
	Inherited, Enabled, Synthesis           bool
	Model, Reasoning                        string
	ReviewIntensity, DefaultReviewIntensity string
	DefaultModel, DefaultReasoning          string
	DefaultEnabled                          bool
	Error                                   string
	InvalidField                            string
	ModelDisplay, DefaultModelDisplay       string
	FixedReasoning                          string
}

type settingsView struct {
	ProviderDefaults            []reviewsettings.Instance
	ReviewersInherited          bool
	Followups, DefaultFollowups string
	FollowupsInherited          bool
	Revision                    int64
	Repository                  Repository
	Repositories                []Repository
	Inaccessible                []Repository
	Rows                        []settingsRow
	Error                       string
	Saved                       bool
	EnabledCount                int
	HasFieldErrors              bool
	RepositoryError             string
	ListIncomplete              bool
}

func (h Handler) settings(w http.ResponseWriter, r *http.Request, c Config, session Record) {
	if h.Settings == nil {
		failure(w, 503, "Review settings are not configured for this installation.")
		return
	}
	doc, err := h.Settings.Load(r.Context())
	if err != nil {
		unavailable(w, err)
		return
	}
	v := settingsView{ProviderDefaults: reviewsettings.Defaults().ReviewerInstances(), Revision: doc.Revision, Saved: r.Method == "GET" && r.URL.Query().Get("saved") == "1"}
	id := r.URL.Query().Get("repository")
	removeID := ""
	if r.Method == "POST" {
		id = r.PostForm.Get("repository")
		removeID = strings.TrimSpace(r.PostForm.Get("remove_inaccessible"))
		if removeID != "" {
			id = ""
		}
	}
	loadRepositories := func() error {
		if h.Readiness == nil {
			return errors.New("GitHub repository access cannot be checked")
		}
		installation, err := h.Readiness(r.Context())
		if err == nil {
			v.Repositories = installation.Repositories
			v.ListIncomplete = installation.Incomplete
		}
		return err
	}
	listUnavailable := func(err error) {
		v.RepositoryError = "The GitHub repository list is unavailable. You can still edit installation defaults. Reload this page to retry repository access."
		slog.Error("review settings repository list unavailable", "error", err.Error())
	}
	// GitHub's current installation metadata is authoritative, not form names.
	// Saving installation defaults needs no repository-specific GitHub authority.
	listOK := false
	if r.Method == "GET" || id != "" || removeID != "" {
		if err := loadRepositories(); err != nil {
			if id != "" || removeID != "" {
				message := "GitHub repository access could not be verified. Retry shortly to load these settings."
				if r.Method == "POST" {
					message = "GitHub repository access could not be verified. No settings were changed. Retry shortly."
				}
				failure(w, 503, message)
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
				failure(w, 403, "This repository is accessible to the installed GitHub App. Edit it from the repository list.")
				return
			}
		}
		if v.ListIncomplete {
			failure(w, 503, "GitHub repository list is incomplete. No settings were changed. Retry shortly.")
			return
		}
		if _, ok := doc.Repositories[removeID]; !ok {
			failure(w, 403, "No stored override exists for that repository.")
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
				message := "GitHub repository list is incomplete. Retry shortly to load these settings."
				if r.Method == "POST" {
					message = "GitHub repository list is incomplete. No settings were changed. Retry shortly."
				}
				failure(w, 503, message)
				return
			}
			failure(w, 403, "This repository is not accessible to the installed GitHub App. Refresh the repository list.")
			return
		}
	}
	effective := doc.Defaults
	if v.Repository.ID > 0 {
		snapshot, resolveErr := doc.Resolve(v.Repository.ID)
		if resolveErr != nil {
			unavailable(w, resolveErr)
			return
		}
		effective = snapshot.Settings
	}
	override := doc.Repositories[id]
	v.Followups = strconv.Itoa(effective.FollowupLimit())
	v.DefaultFollowups = strconv.Itoa(doc.Defaults.FollowupLimit())
	v.FollowupsInherited = v.Repository.ID > 0 && override.AutomaticFollowups == nil
	v.ReviewersInherited = v.Repository.ID > 0 && override.Instances == nil && len(override.Reviewers) == 0
	for _, instance := range effective.ReviewerInstances() {
		p := instance.ID
		_, overridden := override.Reviewers[p]
		value := instance.Reviewer
		defaults, _ := doc.Defaults.FindInstance(p)
		v.Rows = append(v.Rows, settingsRow{ID: p, Provider: instance.Provider, Label: instance.Label, Name: providerNames[instance.Provider], Inherited: v.Repository.ID > 0 && !overridden && override.Instances == nil, Enabled: value.Enabled, Model: value.Model, Reasoning: value.Reasoning, ReviewIntensity: value.EffectiveReviewIntensity(), DefaultReviewIntensity: defaults.EffectiveReviewIntensity(), DefaultModel: defaults.Model, DefaultReasoning: defaults.Reasoning, DefaultEnabled: defaults.Enabled})
	}
	v.Rows = append(v.Rows, settingsRow{ID: "synthesis", Name: "Final review · Codex", Synthesis: true, Inherited: v.Repository.ID > 0 && override.Synthesis == nil, Model: effective.Synthesis.Model, Reasoning: effective.Synthesis.Reasoning, DefaultModel: doc.Defaults.Synthesis.Model, DefaultReasoning: doc.Defaults.Synthesis.Reasoning})
	status := http.StatusOK
	if r.Method == "POST" {
		revision, parseErr := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		v.Revision = revision
		if parseErr != nil || revision < 0 {
			failure(w, 400, "Invalid settings revision. Reload the page.")
			return
		}
		if removeID != "" {
			if revision != doc.Revision {
				v.Error = reviewsettings.ErrConflict.Error()
				status = 409
			} else {
				delete(doc.Repositories, removeID)
				err = h.Settings.Save(r.Context(), doc, revision)
				if errors.Is(err, reviewsettings.ErrConflict) {
					v.Error = err.Error()
					status = 409
				} else if err != nil {
					slog.Error("review settings save failed", "error", err.Error())
					v.Error = "Settings could not be saved. Your edits are preserved below; try saving again."
					status = http.StatusServiceUnavailable
				} else {
					slog.Info("review settings inaccessible override removed", "actor_id", session.User.ID, "repository_id", removeID, "revision", revision+1)
					http.Redirect(w, r, "/settings?saved=1", http.StatusSeeOther)
					return
				}
			}
		} else {
			updated := reviewsettings.Override{Name: v.Repository.Name, Reviewers: map[string]reviewsettings.Reviewer{}}
			listForm := r.PostForm.Get("reviewer_list_version") == "1"
			if !listForm && effective.Instances != nil {
				failure(w, 409, "The reviewer list format changed. Reload settings before saving.")
				return
			}
			v.ReviewersInherited = v.Repository.ID > 0 && r.PostForm.Get("reviewers_inherit") == "on"
			if listForm && !v.ReviewersInherited {
				synthesis := v.Rows[len(v.Rows)-1]
				v.Rows = nil
				for _, rowID := range r.PostForm["reviewer_order"] {
					provider := r.PostForm.Get(rowID + "_provider")
					v.Rows = append(v.Rows, settingsRow{ID: rowID, Provider: provider, Label: strings.TrimSpace(r.PostForm.Get(rowID + "_label")), Name: providerNames[provider]})
				}
				v.Rows = append(v.Rows, synthesis)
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
				row.Model = strings.TrimSpace(r.PostForm.Get(row.ID + "_model"))
				row.Reasoning = strings.TrimSpace(r.PostForm.Get(row.ID + "_reasoning"))
				if row.Provider == "antigravity" {
					row.Model = antigravityModelID(row.Model)
					if fixed := reviewsettings.AntigravityModelEffort(row.Model); fixed != "" {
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
				}
				if v.Repository.ID > 0 {
					updated.Instances = instances
					updated.Reviewers = nil
				} else {
					if err := doc.SetReviewerInstances(instances); err != nil {
						v.Error = err.Error()
					}
				}
			}
			if v.Error == "" && revision != doc.Revision {
				v.Error = reviewsettings.ErrConflict.Error()
				status = 409
			}
			if v.Error == "" {
				if v.Repository.ID > 0 {
					if updated.Instances == nil && len(updated.Reviewers) == 0 && updated.Synthesis == nil && updated.AutomaticFollowups == nil {
						delete(doc.Repositories, id)
					} else {
						doc.Repositories[id] = updated
					}
				}
				err = h.Settings.Save(r.Context(), doc, revision)
				if errors.Is(err, reviewsettings.ErrConflict) {
					v.Error = err.Error()
					status = 409
				} else if err != nil {
					slog.Error("review settings save failed", "error", err.Error())
					v.Error = "Settings could not be saved. Your edits are preserved below; try saving again."
					status = http.StatusServiceUnavailable
				} else {
					slog.Info("review settings saved", "actor_id", session.User.ID, "repository_id", v.Repository.ID, "revision", revision+1)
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
			status = 400
		}
		if id == "" && removeID == "" {
			if err := loadRepositories(); err != nil {
				listUnavailable(err)
			}
		}
	}
	title := "Review settings"
	for i := range v.Rows {
		row := &v.Rows[i]
		row.ModelDisplay, row.DefaultModelDisplay = row.Model, row.DefaultModel
		if row.Provider == "antigravity" {
			row.ModelDisplay, row.DefaultModelDisplay = antigravityModelLabel(row.Model), antigravityModelLabel(row.DefaultModel)
			row.FixedReasoning = reviewsettings.AntigravityModelEffort(row.Model)
		}
		if !row.Synthesis && row.Enabled {
			v.EnabledCount++
		}
	}
	render(w, status, page{Title: title, User: session.User, Owner: c.Owner, CSRF: session.CSRF, Settings: &v})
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

func antigravityModelLabel(model string) string {
	level := reviewsettings.AntigravityModelEffort(model)
	if level == "" {
		return model
	}
	parts := strings.Split(strings.TrimSuffix(model, "-"+level), "-")
	for i, part := range parts {
		if part != "" {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, " ") + " (" + strings.ToUpper(level[:1]) + level[1:] + ")"
}
