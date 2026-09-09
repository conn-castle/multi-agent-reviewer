package management

import (
	_ "embed"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

//go:embed settings.js
var settingsScript []byte

//go:embed settings.html
var settingsHTML string

type settingsRow struct {
	ID, Name                       string
	Inherited, Enabled, Synthesis  bool
	Model, Reasoning               string
	DefaultModel, DefaultReasoning string
	DefaultEnabled                 bool
	Error                          string
	InvalidField                   string
}

type settingsView struct {
	Revision        int64
	Repository      Repository
	Repositories    []Repository
	Rows            []settingsRow
	Error           string
	Saved           bool
	EnabledCount    int
	HasFieldErrors  bool
	RepositoryError string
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
	v := settingsView{Revision: doc.Revision, Saved: r.Method == "GET" && r.URL.Query().Get("saved") == "1"}
	id := r.URL.Query().Get("repository")
	if r.Method == "POST" {
		id = r.PostForm.Get("repository")
	}
	loadRepositories := func() error {
		if h.Readiness == nil {
			return errors.New("GitHub repository access cannot be checked")
		}
		installation, err := h.Readiness(r.Context())
		if err == nil {
			v.Repositories = installation.Repositories
		}
		return err
	}
	listUnavailable := func(err error) {
		v.RepositoryError = "The GitHub repository list is unavailable. You can still edit installation defaults. Reload this page to retry repository access."
		slog.Error("review settings repository list unavailable", "error", err.Error())
	}
	// GitHub's current installation metadata is authoritative, not form names.
	// Saving installation defaults needs no repository-specific GitHub authority.
	if r.Method == "GET" || id != "" {
		if err := loadRepositories(); err != nil {
			if id != "" {
				message := "GitHub repository access could not be verified. Retry shortly to load these settings."
				if r.Method == "POST" {
					message = "GitHub repository access could not be verified. No settings were changed. Retry shortly."
				}
				failure(w, 503, message)
				return
			}
			listUnavailable(err)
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
	for _, p := range reviewsettings.Providers {
		_, overridden := override.Reviewers[p]
		value := effective.Reviewers[p]
		defaults := doc.Defaults.Reviewers[p]
		v.Rows = append(v.Rows, settingsRow{ID: p, Name: providerNames[p], Inherited: v.Repository.ID > 0 && !overridden, Enabled: value.Enabled, Model: value.Model, Reasoning: value.Reasoning, DefaultModel: defaults.Model, DefaultReasoning: defaults.Reasoning, DefaultEnabled: defaults.Enabled})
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
		updated := reviewsettings.Override{Name: v.Repository.Name, Reviewers: map[string]reviewsettings.Reviewer{}}
		for i := range v.Rows {
			row := &v.Rows[i]
			row.Inherited = v.Repository.ID > 0 && r.PostForm.Get(row.ID+"_inherit") == "on"
			if row.Inherited {
				row.Model, row.Reasoning, row.Enabled = row.DefaultModel, row.DefaultReasoning, row.DefaultEnabled
				continue
			}
			row.Enabled = r.PostForm.Get(row.ID+"_enabled") == "on"
			row.Model = strings.TrimSpace(r.PostForm.Get(row.ID + "_model"))
			row.Reasoning = strings.TrimSpace(r.PostForm.Get(row.ID + "_reasoning"))
			selection := reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}
			if validationErr := selection.Validate(); validationErr != nil {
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
				if v.Repository.ID > 0 {
					updated.Reviewers[row.ID] = value
				} else {
					doc.Defaults.Reviewers[row.ID] = value
				}
			}
		}
		if v.Error == "" && revision != doc.Revision {
			v.Error = reviewsettings.ErrConflict.Error()
			status = 409
		}
		if v.Error == "" {
			if v.Repository.ID > 0 {
				if len(updated.Reviewers) == 0 && updated.Synthesis == nil {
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
		if status == 200 {
			status = 400
		}
		if id == "" {
			if err := loadRepositories(); err != nil {
				listUnavailable(err)
			}
		}
	}
	title := "Review settings"
	for _, row := range v.Rows {
		if !row.Synthesis && row.Enabled {
			v.EnabledCount++
		}
	}
	render(w, status, page{Title: title, User: session.User, Owner: c.Owner, CSRF: session.CSRF, Settings: &v})
}
