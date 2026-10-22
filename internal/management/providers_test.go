package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestProviderDisplayNamesMatchCanonicalProviders(t *testing.T) {
	for _, provider := range reviewsettings.Providers {
		if name, ok := providerNames[provider]; !ok || name == "" {
			t.Errorf("missing display name for canonical provider %q", provider)
		}
	}
	for provider := range providerNames {
		if !reviewsettings.Known(provider) {
			t.Errorf("display name exists for noncanonical provider %q", provider)
		}
	}
}

func TestProviderFailuresIdentifyTheAffectedProvider(t *testing.T) {
	for _, provider := range reviewsettings.Providers {
		t.Run(provider, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			c := f.h.Connections
			c.Provider = provider
			cloud.failStart = true
			err := c.Start(context.Background(), "", time.Now())
			if err == nil || !strings.HasPrefix(err.Error(), providerNames[provider]+" start") {
				t.Fatalf("wrong provider in start error: %v", err)
			}
			r, err := c.current(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			cloud.failStatus = true
			_, err = c.status(context.Background(), r, time.Now())
			if err == nil || !strings.HasPrefix(err.Error(), providerNames[provider]+" connection") {
				t.Fatalf("wrong provider in status error: %v", err)
			}
		})
	}
}

func TestAllProviderHTTPFlowsAndReadiness(t *testing.T) {
	f, cloud := connectionFixture(t)
	doc := reviewsettings.Empty()
	muse := doc.Defaults.Instances[4].Reviewer
	muse.Enabled = true
	doc.Defaults.Instances[4].Reviewer = muse
	f.h.Settings = &settingsMemory{doc: doc}
	f.h.Connections.Machines = map[string]string{}
	for _, p := range reviewsettings.Providers {
		if providerNames[p] == "" {
			t.Fatalf("missing display name for provider %s", p)
		}
		f.h.Connections.Machines[p] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + p
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 1, Name: "acme/widget"}}, SettingsURL: "https://github.com/settings/installations/1"}, nil
	}
	cookie := f.login(t)
	for _, p := range reviewsettings.Providers {
		path := "/connections/" + p
		if w := f.request("GET", path, nil); w.Code != 401 {
			t.Fatal("anonymous provider access")
		}
		w := f.request("GET", path, nil, cookie)
		token := csrf(t, w)
		if w := f.request("POST", path, nil, cookie); w.Code != 403 {
			t.Fatal("missing CSRF accepted")
		}
		if w := f.request("POST", path, url.Values{"csrf": {token}}, cookie); w.Code != 303 {
			t.Fatal("start failed")
		}
		input := cloud.starts[len(cloud.starts)-1]
		req, err := cloudstage.DecodeAuth([]byte(*input.Input))
		if err != nil || req.Provider != p {
			t.Fatalf("request: %v", err)
		}
		checkpoint := authhandoff.Checkpoint{ResponseShape: "browser-device-approval", Code: "ABCD-1234", URL: codexApprovalURL}
		switch p {
		case "muse":
			checkpoint.URL = "https://auth.meta.com/oauth/device/?code=ABCD-1234"
		case "grok":
			checkpoint.URL = "https://accounts.x.ai/oauth2/device?user_code=ABCD-1234"
		case "claude":
			checkpoint = authhandoff.Checkpoint{ResponseShape: "authorization-code", URL: "https://claude.com/cai/oauth/authorize?code=true&response_type=code&state=synthetic&code_challenge=synthetic"}
		case "antigravity":
			checkpoint = authhandoff.Checkpoint{ResponseShape: "authorization-code", URL: "https://accounts.google.com/o/oauth2/auth?state=synthetic"}
		}
		raw, _ := json.Marshal(authhandoff.Envelope{Kind: "checkpoint", Provider: p, AttemptID: req.AttemptID, HandoffID: req.HandoffID, Checkpoint: &checkpoint})
		cloud.values[req.CheckpointParameter] = string(raw)
		w = f.request("GET", path, nil, cookie)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Open "+providerNames[p]+" approval page") {
			t.Fatal("missing approval")
		}
		if req.ResponseParameter != "" {
			if w.Header().Get("Refresh") != "" {
				t.Fatal("refresh destroys typed authorization code")
			}
			form := url.Values{"csrf": {token}, "attempt": {"stale"}, "action": {"respond"}, "response": {"synthetic-code"}}
			if w = f.request("POST", path, form, cookie); w.Code != 409 {
				t.Fatalf("stale response: %d, want 409", w.Code)
			}
			form.Set("attempt", req.AttemptID)
			if w = f.request("POST", path, form, cookie); w.Code != 303 {
				t.Fatal("response rejected")
			}
			var env authhandoff.Envelope
			if json.Unmarshal([]byte(cloud.values[req.ResponseParameter]), &env) != nil || env.Provider != p || env.AttemptID != req.AttemptID || env.Response != "synthetic-code" {
				t.Fatal("response binding lost")
			}
			w = f.request("GET", path, nil, cookie)
			if !strings.Contains(w.Body.String(), `data-poll="true"`) || !strings.Contains(w.Body.String(), "Completing sign-in") || strings.Contains(w.Body.String(), "name=\"response\"") {
				t.Fatal("submitted form did not resume progress checks")
			}
		} else {
			before := len(cloud.values)
			form := url.Values{"csrf": {token}, "action": {"respond"}, "attempt": {req.AttemptID}, "response": {"synthetic-code"}}
			if w = f.request("POST", path, form, cookie); w.Code != 400 || len(cloud.values) != before {
				t.Fatal("device approval provider accepted a pasted authorization code")
			}
		}
		w = f.request("GET", "/", nil, cookie)
		if strings.Contains(w.Body.String(), "ABCD-1234") || strings.Contains(w.Body.String(), "state=synthetic") || strings.Contains(w.Body.String(), "Review providers connected") {
			t.Fatal("home leaked approval or claimed ready")
		}
		r, _ := f.h.Connections.forProvider(p).current(context.Background())
		publishConnectionResult(t, f.h.Connections.forProvider(r.Connection.Provider), *r.Connection)
		cloud.states[r.Connection.arn()] = types.ExecutionStatusSucceeded
	}
	w := f.request("GET", "/", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Review providers connected") || !strings.Contains(w.Body.String(), "https://github.com/acme/widget/pulls") {
		t.Fatal("first review guidance unavailable")
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{}, errors.New("GitHub unavailable")
	}
	w = f.request("GET", "/", nil, cookie)
	// The page names the failure and its next step, never the unauthored text.
	if w.Code != 200 || strings.Contains(w.Body.String(), "Review providers connected") || !strings.Contains(w.Body.String(), "GitHub access needs attention") || strings.Contains(w.Body.String(), "GitHub unavailable") {
		t.Fatal("GitHub failure hidden, raw, or page unusable")
	}
}

func TestGitHubReadinessUsesIndependentDeadline(t *testing.T) {
	f, _ := connectionFixture(t)
	var remaining time.Duration
	f.h.Readiness = func(ctx context.Context) (InstallationStatus, error) {
		if err := ctx.Err(); err != nil {
			t.Errorf("GitHub readiness received a spent context: %v", err)
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("GitHub readiness inherited no deadline")
		}
		remaining = time.Until(deadline)
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 1, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	if w := f.request("GET", "/", nil, cookie); w.Code != 200 {
		t.Fatalf("home=%d", w.Code)
	}
	if remaining < 7*time.Second || remaining > 8*time.Second {
		t.Fatalf("GitHub deadline remaining=%s, want ~8s independent of the 12s provider checks", remaining)
	}
}

type unreadableReadinessSettings struct{ reviewsettings.Store }

func (unreadableReadinessSettings) Load(context.Context) (reviewsettings.Document, error) {
	return reviewsettings.Document{}, errors.New("raw settings storage failure")
}

func TestWorkspaceReadinessRequiresEnabledProvidersAndSynthesis(t *testing.T) {
	instances := func(enabled, disabled int) []reviewsettings.Instance {
		items := make([]reviewsettings.Instance, 0, enabled+disabled)
		for i := 0; i < enabled+disabled; i++ {
			items = append(items, reviewsettings.Instance{ID: fmt.Sprintf("codex-%02d", i), Label: fmt.Sprintf("Codex %d", i), Provider: "codex", Reviewer: reviewsettings.Reviewer{Enabled: i < enabled, Selection: reviewsettings.Selection{Model: "gpt-6-sol", Reasoning: "medium"}}})
		}
		return items
	}
	disableAll := func(d *reviewsettings.Document) {
		for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
			provider, r := fixtureReviewer.Provider, fixtureReviewer.Reviewer
			r.Enabled = false
			d.Defaults.Instances[providerIndex(provider)].Reviewer = r
		}
	}
	unlistedMuse := func(d *reviewsettings.Document) {
		muse := d.Defaults.Instances[4].Reviewer
		muse.Enabled = true
		d.Repositories["2"] = reviewsettings.Override{Name: "acme/unlisted", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"muse": muse})}
	}
	truncatedRepositories := make([]Repository, MaxListedRepositories)
	for i := range truncatedRepositories {
		truncatedRepositories[i] = Repository{ID: int64(i + 1), Name: fmt.Sprintf("acme/repo-%d", i+1)}
	}
	for _, tc := range []struct {
		name                  string
		configure             func(*reviewsettings.Document)
		connected             []string
		ready                 bool
		failure               string
		message               string
		rosterMessage         string
		incomplete, truncated bool
		repositories          []Repository
		total                 int
		rosterRepositoryID    int64
	}{
		{name: "default disabled Muse", connected: []string{"codex", "claude", "antigravity", "grok"}, ready: true},
		{name: "legacy defaults exceed reviewer limit", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(11, 0)
		}, connected: []string{"codex"}, message: "Too many reviewers are enabled for installation defaults"},
		{name: "legacy repository exceeds reviewer limit", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: instances(11, 0)}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, message: "Too many reviewers are enabled for acme/widget (ID 1)", rosterRepositoryID: 1},
		{name: "oversized defaults reported once across inheriting repositories", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(11, 0)
		}, connected: []string{"codex"}, message: "Too many reviewers are enabled for installation defaults", repositories: []Repository{{ID: 1, Name: "acme/widget"}, {ID: 2, Name: "acme/second"}}},
		{name: "truncated listed overrides cannot hide oversized inherited defaults", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(11, 0)
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: instances(1, 0)}
		}, connected: []string{"codex"}, incomplete: true, truncated: true, message: "Too many reviewers are enabled for installation defaults"},
		{name: "truncated stale override cannot hide oversized inherited defaults", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(11, 0)
			for _, repository := range truncatedRepositories {
				d.Repositories[fmt.Sprint(repository.ID)] = reviewsettings.Override{Name: repository.Name, Instances: instances(1, 0)}
			}
			// The hidden authorized repository (ID 1001) inherits defaults;
			// this inaccessible override makes the stored count equal Total.
			d.Repositories[fmt.Sprint(MaxListedRepositories+2)] = reviewsettings.Override{Name: "acme/stale", Instances: instances(1, 0)}
		}, connected: []string{"codex"}, incomplete: true, truncated: true, repositories: truncatedRepositories, message: "Too many reviewers are enabled for installation defaults"},
		{name: "truncated stale override does not prove enabled default inheritance", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(1, 0)
			for _, repository := range truncatedRepositories {
				d.Repositories[fmt.Sprint(repository.ID)] = reviewsettings.Override{Name: repository.Name, Instances: []reviewsettings.Instance{}}
			}
			// The unlisted override could cover the hidden authorized repository;
			// the list cannot prove whether that repository inherits defaults.
			d.Repositories[fmt.Sprint(MaxListedRepositories+2)] = reviewsettings.Override{Name: "acme/stale", Instances: []reviewsettings.Instance{}}
		}, connected: []string{"codex"}, incomplete: true, truncated: true, repositories: truncatedRepositories, message: "Enable at least one reviewer"},
		{name: "truncated hidden count exceeding unlisted overrides proves default inheritance", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(1, 0)
			for _, repository := range truncatedRepositories {
				d.Repositories[fmt.Sprint(repository.ID)] = reviewsettings.Override{Name: repository.Name, Instances: []reviewsettings.Instance{}}
			}
			// One unlisted override cannot cover both hidden authorized repositories.
			d.Repositories[fmt.Sprint(MaxListedRepositories+3)] = reviewsettings.Override{Name: "acme/stale", Instances: []reviewsettings.Instance{}}
		}, connected: []string{"codex"}, incomplete: true, truncated: true, repositories: truncatedRepositories, total: MaxListedRepositories + 2, ready: true},
		{name: "oversized unlisted override names feasible recovery", configure: func(d *reviewsettings.Document) {
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/unlisted", Instances: instances(11, 0)}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true, message: "Too many reviewers are enabled for unlisted repositories: acme/unlisted (ID 2)", rosterRepositoryID: 2},
		{name: "reviewer limit with disabled extra instances", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(10, 2)
		}, connected: []string{"codex"}, ready: true},
		{name: "authorized override replaces oversized defaults", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = instances(11, 0)
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: instances(1, 0)}
		}, connected: []string{"codex"}, ready: true},
		{name: "all reviewers disabled", configure: disableAll, connected: []string{"codex"}, message: "Enable at least one reviewer"},
		{name: "empty installation reviewer list", configure: func(d *reviewsettings.Document) {
			d.Defaults.Instances = []reviewsettings.Instance{}

		}, connected: []string{"codex"}, message: "Enable at least one reviewer"},
		{name: "repository disables every reviewer", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: []reviewsettings.Instance{}}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, message: "Enable at least one reviewer"},
		{name: "repository enables reviewer with defaults disabled", configure: func(d *reviewsettings.Document) {
			disableAll(d)
			grok := d.Defaults.Instances[3].Reviewer
			grok.Enabled = true
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: []reviewsettings.Instance{{ID: "grok", Provider: "grok", Label: "Grok", Reviewer: grok}}}
		}, connected: []string{"codex", "grok"}, ready: true},
		{name: "unauthorized repository cannot supply enabled reviewer", configure: func(d *reviewsettings.Document) {
			disableAll(d)
			unlistedMuse(d)
		}, connected: []string{"codex", "muse"}, message: "Enable at least one reviewer"},
		{name: "enabled Muse missing", configure: func(d *reviewsettings.Document) {
			r := d.Defaults.Instances[4].Reviewer
			r.Enabled = true
			d.Defaults.Instances[4].Reviewer = r
		}, connected: []string{"codex", "claude", "antigravity", "grok"}},
		{name: "disabled other providers", configure: func(d *reviewsettings.Document) {
			for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
				p, r := fixtureReviewer.Provider, fixtureReviewer.Reviewer
				r.Enabled = p == "grok"
				d.Defaults.Instances[providerIndex(p)].Reviewer = r
			}
		}, connected: []string{"codex", "grok"}, ready: true},
		{name: "independent Claude stages need no Codex connection", configure: func(d *reviewsettings.Document) {
			disableAll(d)
			r := d.Defaults.Instances[3].Reviewer
			r.Enabled = true
			d.Defaults.Instances[3].Reviewer = r
			d.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
			d.Defaults.Combination = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "high"}}
		}, connected: []string{"claude", "grok"}, ready: true},
		{name: "missing independent normalizer connection blocks readiness", configure: func(d *reviewsettings.Document) {
			d.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "muse", Selection: reviewsettings.Selection{Model: "muse", Reasoning: "high"}}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}},
		{name: "repository stage override requires its own connection", configure: func(d *reviewsettings.Document) {
			agent, model, reasoning := "muse", "muse", "high"
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", CombinationFields: &reviewsettings.AgentSelectionOverride{Agent: &agent, Model: &model, Reasoning: &reasoning}}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}},
		{name: "Codex required with reviewer disabled", configure: func(d *reviewsettings.Document) {
			for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
				p, r := fixtureReviewer.Provider, fixtureReviewer.Reviewer
				r.Enabled = p == "grok"
				d.Defaults.Instances[providerIndex(p)].Reviewer = r
			}
		}, connected: []string{"grok"}},
		{name: "duplicate instances and disabled Muse", configure: func(d *reviewsettings.Document) {
			grok := d.Defaults.Instances[3].Reviewer
			d.Defaults.Instances = []reviewsettings.Instance{
				{ID: "grok-one", Label: "First", Provider: "grok", Reviewer: grok},
				{ID: "grok-two", Label: "Second", Provider: "grok", Reviewer: grok},
				{ID: "muse", Label: "Optional", Provider: "muse", Reviewer: d.Defaults.Instances[4].Reviewer},
			}

		}, connected: []string{"codex", "grok"}, ready: true},
		{name: "repository override enables Muse", configure: func(d *reviewsettings.Document) {
			muse := d.Defaults.Instances[4].Reviewer
			muse.Enabled = true
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"muse": muse})}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}},
		{name: "repository instance enables Muse", configure: func(d *reviewsettings.Document) {
			muse := d.Defaults.Instances[4].Reviewer
			muse.Enabled = true
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: []reviewsettings.Instance{{ID: "muse", Label: "Muse", Provider: "muse", Reviewer: muse}}}
		}, connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, ready: true},
		{name: "repository instance requires missing Muse", configure: func(d *reviewsettings.Document) {
			muse := d.Defaults.Instances[4].Reviewer
			muse.Enabled = true
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: []reviewsettings.Instance{{ID: "muse", Label: "Muse", Provider: "muse", Reviewer: muse}}}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}},
		{name: "stale repository override names recovery", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
			d.Defaults.Instances = []reviewsettings.Instance{{ID: "grok-one", Label: "Grok", Provider: "grok", Reviewer: d.Defaults.Instances[3].Reviewer}}

		}, connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, message: "Review settings need attention for acme/widget (ID 1). Ask your AWS operator to repair"},
		{name: "resolve failure does not hide oversized defaults", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
			d.Defaults.Instances = instances(11, 0)
		}, connected: []string{"codex"}, repositories: []Repository{{ID: 1, Name: "acme/widget"}, {ID: 2, Name: "acme/second"}}, message: "Review settings need attention for acme/widget (ID 1). Ask your AWS operator to repair", rosterMessage: "Too many reviewers are enabled for installation defaults. Open review settings and disable or remove reviewers"},
		{name: "resolve failure does not hide oversized listed override", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
			d.Defaults.Instances = instances(1, 0)
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/second", Instances: instances(11, 0)}
		}, connected: []string{"codex"}, repositories: []Repository{{ID: 1, Name: "acme/widget"}, {ID: 2, Name: "acme/second"}}, message: "Review settings need attention for acme/widget (ID 1). Ask your AWS operator to repair", rosterMessage: "Too many reviewers are enabled for acme/second (ID 2). Open review settings and disable or remove reviewers", rosterRepositoryID: 2},
		{name: "resolve failure does not hide oversized unlisted override", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
			d.Defaults.Instances = instances(1, 0)
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/unlisted", Instances: instances(11, 0)}
		}, connected: []string{"codex"}, incomplete: true, truncated: true, message: "Review settings need attention for acme/widget (ID 1). Ask your AWS operator to repair", rosterMessage: "Too many reviewers are enabled for unlisted repositories: acme/unlisted (ID 2). Limit the GitHub App to fewer repositories", rosterRepositoryID: 2},
		{name: "unauthorized stale override does not block readiness", configure: func(d *reviewsettings.Document) {
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/old", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
			d.Defaults.Instances = []reviewsettings.Instance{{ID: "grok-one", Label: "Grok", Provider: "grok", Reviewer: d.Defaults.Instances[3].Reviewer}}

		}, connected: []string{"codex", "grok"}, ready: true},
		{name: "settings storage unavailable", connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, failure: "load"},
		{name: "settings not configured", connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, failure: "missing"},
		{name: "invalid settings", configure: func(d *reviewsettings.Document) { d.Defaults.Normalization.Model = "" }, connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, failure: "invalid"},
		{name: "incomplete repository list", connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, incomplete: true},
		{name: "truncated list without overrides", connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true, ready: true},
		{name: "truncated list with unseen override and all providers connected", configure: unlistedMuse, connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, incomplete: true, truncated: true, ready: true},
		{name: "truncated list with unseen override and missing provider", configure: unlistedMuse, connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true},
		{name: "truncated unlisted Codex override does not require Muse", configure: func(d *reviewsettings.Document) {
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/unlisted", Instances: instances(1, 0)}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true, ready: true},
		{name: "truncated unlisted disabled Muse does not require sign-in", configure: func(d *reviewsettings.Document) {
			d.Repositories["2"] = reviewsettings.Override{Name: "acme/unlisted", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"muse": d.Defaults.Instances[4].Reviewer})}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true, ready: true},
		{name: "truncated list with only listed overrides", configure: func(d *reviewsettings.Document) {
			d.Repositories["1"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"grok": d.Defaults.Instances[3].Reviewer})}
		}, connected: []string{"codex", "claude", "antigravity", "grok"}, incomplete: true, truncated: true, ready: true},
		{name: "truncated list with all reviewers disabled", configure: disableAll, connected: []string{"codex", "claude", "antigravity", "grok", "muse"}, incomplete: true, truncated: true, message: "Enable at least one reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			doc := reviewsettings.Empty()
			if tc.configure != nil {
				tc.configure(&doc)
			}
			f.h.Settings = &settingsMemory{doc: doc}
			if tc.failure == "load" {
				f.h.Settings = unreadableReadinessSettings{}
			} else if tc.failure == "missing" {
				f.h.Settings = nil
			}
			f.h.Connections.Machines = map[string]string{}
			for _, provider := range reviewsettings.Providers {
				f.h.Connections.Machines[provider] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + provider
			}
			for _, provider := range tc.connected {
				c := f.h.Connections.forProvider(provider)
				if err := c.Start(context.Background(), "", f.h.now()); err != nil {
					t.Fatal(err)
				}
				r, err := c.current(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				publishConnectionResult(t, f.h.Connections.forProvider(r.Connection.Provider), *r.Connection)
				cloud.states[r.Connection.arn()] = types.ExecutionStatusSucceeded
			}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				repositories := tc.repositories
				if repositories == nil {
					repositories = []Repository{{ID: 1, Name: "acme/widget"}}
				}
				total := len(repositories)
				if tc.truncated {
					total = MaxListedRepositories + 1
				}
				if tc.total != 0 {
					total = tc.total
				}
				return InstallationStatus{Total: total, Repositories: repositories, Incomplete: tc.incomplete, Truncated: tc.truncated}, nil
			}
			cookie := f.login(t)
			logs := captureLogs(t)
			w := f.request("GET", "/", nil, cookie)
			body := w.Body.String()
			if w.Code != 200 || strings.Contains(body, "Review providers connected") != tc.ready {
				t.Fatalf("status=%d, want ready=%v: %s", w.Code, tc.ready, body)
			}
			if !strings.Contains(body, `href="/connections/muse"`) {
				t.Fatal("Muse connection card disappeared")
			}
			if tc.failure != "" && (!strings.Contains(body, "Review settings could not be checked") || strings.Contains(body, "raw settings storage failure")) {
				t.Fatal("settings failure hidden or raw error displayed")
			}
			if tc.message != "" && (!strings.Contains(body, tc.message) || strings.Contains(body, "Review settings could not be checked")) {
				t.Fatalf("missing actionable settings guidance %q: %s", tc.message, body)
			}
			if tc.rosterMessage != "" {
				if !strings.Contains(body, tc.rosterMessage) {
					t.Fatalf("resolve failure hid roster guidance %q", tc.rosterMessage)
				}
				assertFields(t, logs.find("management_operation_failed", "settings_roster"), map[string]any{
					"level": "ERROR", "repository_id": int(tc.rosterRepositoryID), "response_status": 200,
				})
			}
			if strings.HasPrefix(tc.message, "Review settings need attention") {
				assertFields(t, logs.find("management_operation_failed", "settings_resolve"), map[string]any{
					"level": "ERROR", "repository_id": 1, "repository": "acme/widget", "response_status": 200,
				})
			}
			if strings.HasPrefix(tc.message, "Too many reviewers") {
				assertFields(t, logs.find("management_operation_failed", "settings_roster"), map[string]any{
					"level": "ERROR", "repository_id": int(tc.rosterRepositoryID), "response_status": 200,
				})
				if tc.rosterRepositoryID == 2 {
					if !strings.Contains(body, "Limit the GitHub App to fewer repositories") || !strings.Contains(body, "ask your AWS operator to repair") {
						t.Fatal("unlisted oversized roster recovery cannot be followed")
					}
				} else if !strings.Contains(body, "Open review settings and disable or remove reviewers") {
					t.Fatal("oversized roster did not explain dashboard recovery")
				}
				if tc.rosterRepositoryID == 0 && strings.Contains(body, "Too many reviewers are enabled for acme/") {
					t.Fatal("inheriting repositories obscured oversized defaults")
				}
			}
		})
	}
}

func TestWorkspaceReadinessWarningsHaveStableOrder(t *testing.T) {
	for _, kind := range []string{"resolve", "unlisted roster", "defaults and unlisted rosters"} {
		t.Run(kind, func(t *testing.T) {
			f, _ := connectionFixture(t)
			doc := reviewsettings.Empty()
			var oversized []reviewsettings.Instance
			for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
				oversized = append(oversized, reviewsettings.Instance{ID: fmt.Sprintf("codex-%d", i), Label: fmt.Sprintf("Codex %d", i), Provider: "codex", Reviewer: doc.Defaults.Instances[0].Reviewer})
			}
			doc.Defaults.Instances = oversized[:1]
			if kind == "defaults and unlisted rosters" {
				doc.Defaults.Instances = oversized
			}
			for _, id := range []string{"2", "3", "10"} {
				override := reviewsettings.Override{Name: "acme/repo-" + id, Instances: oversized}
				if kind == "resolve" {
					override.Instances = nil
					override.NormalizationFields = &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}
				}
				doc.Repositories[id] = override
			}
			f.h.Settings = &settingsMemory{doc: doc}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Total: MaxListedRepositories + 1, Repositories: []Repository{{ID: 1, Name: "acme/widget"}}, Incomplete: true, Truncated: true}, nil
			}
			cookie := f.login(t)
			// Warnings retain repository-key order across page reloads, including
			// lexicographic ordering of IDs 10 and 2, as in settings validation.
			for range 20 {
				w := f.request("GET", "/", nil, cookie)
				body := w.Body.String()
				if w.Code != 200 || strings.Contains(body, "Review providers connected") || !strings.Contains(body, "acme/repo-10 (ID 10), acme/repo-2 (ID 2), acme/repo-3 (ID 3)") {
					t.Fatalf("status=%d: warning order changed for %s", w.Code, kind)
				}
			}
		})
	}
}

func stringRef(value string) *string { return &value }

// The first action follows what the installation actually lacks. Reading
// progress must not create approvals, delete handoff material or start logins.
func TestWorkspaceNextActionAndReadOnlyStatus(t *testing.T) {
	for _, tc := range []struct {
		name, title                                                 string
		providers, linked, nonOwner, githubFailure, settingsFailure bool
	}{
		{name: "GitHub before providers", title: "Check GitHub repository access.", githubFailure: true},
		{name: "unknown settings never optional", title: "Check your review settings.", settingsFailure: true},
		{name: "required providers first", title: "Connect your review providers."},
		{name: "owner links MAR next", title: "Connect your MAR account.", providers: true},
		{name: "administrator needs owner", title: "Ask the owner to connect MAR.", providers: true, nonOwner: true},
		{name: "connections done then first review", title: "Ready for your first review.", providers: true, linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			ctx := context.Background()
			f.h.Licensing = &LicenseConnection{Store: f.store}
			f.h.Connections.Machines = map[string]string{}
			for _, provider := range reviewsettings.Providers {
				f.h.Connections.Machines[provider] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + provider
			}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				if tc.githubFailure {
					return InstallationStatus{}, errors.New("private GitHub response")
				}
				return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			if tc.settingsFailure {
				f.h.Settings = &unreadableReadinessSettings{}
			}
			if tc.providers {
				for _, provider := range reviewsettings.Providers {
					c := f.h.Connections.forProvider(provider)
					if err := c.Start(ctx, "", f.now); err != nil {
						t.Fatal(err)
					}
					record, err := c.current(ctx)
					if err != nil {
						t.Fatal(err)
					}
					cloud.states[record.Connection.arn()] = types.ExecutionStatusSucceeded
					publishConnectionResult(t, c, *record.Connection)
				}
			}
			if tc.linked {
				if err := f.store.Create(ctx, "licensing", "state", Record{License: &licenseState{Connection: "connected"}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.nonOwner {
				f.user = User{ID: 20, Login: "alice", Type: "User"}
				if err := f.store.Create(ctx, grantsKey(f.config), userKey(f.user.ID), Record{User: f.user, Grant: secret()}); err != nil {
					t.Fatal(err)
				}
			}
			session := f.login(t)
			beforeWrites, beforeDeletes, beforeStarts := cloud.writes, cloud.deletes, len(cloud.starts)
			cloud.failCleanup = true
			response := f.request("GET", "/", nil, session)
			body := response.Body.String()
			if response.Code != 200 || !strings.Contains(body, `id="workspace-next-title">`+tc.title) {
				t.Fatalf("wrong next action: %d %s", response.Code, body)
			}
			if tc.settingsFailure || tc.githubFailure {
				if strings.Contains(body, "Not required by current settings") || !strings.Contains(body, "Requirements not confirmed") {
					t.Fatal("unknown requirements presented as optional")
				}
			} else if !strings.Contains(body, "Not required by current settings") || !strings.Contains(body, `class="required-badge">Required`) {
				t.Fatal("required and optional providers indistinguishable")
			}
			if tc.providers {
				if w := f.request("GET", "/connections/codex", nil, session); w.Code != 200 || !strings.Contains(w.Body.String(), "<h2>Connected</h2>") {
					t.Fatal("read lost saved connection")
				}
			}
			if cloud.writes != beforeWrites || cloud.deletes != beforeDeletes || len(cloud.starts) != beforeStarts {
				t.Fatal("a status GET mutated provider handoff or started login")
			}
			if tc.nonOwner && strings.Contains(body, `href="/license"`) {
				t.Fatal("administrator offered owner's MAR approval")
			}
		})
	}
}
