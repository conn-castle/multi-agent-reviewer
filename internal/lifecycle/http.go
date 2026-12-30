package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
)

type Actor struct {
	ID          int64
	Login, CSRF string
}

// HTTP is the update page, mounted behind management's shared GitHub
// sign-in/session/CSRF handler.
type HTTP struct {
	Controller Controller
	Target     func(context.Context) (Candidate, error)
	Pending    func(context.Context) (int, error)
}
type updatePage struct {
	State                                 State
	Operation                             *Operation
	Candidate                             *Candidate
	Actor                                 Actor
	Owner                                 bool
	Pending                               int
	Installation                          branding.Installation
	Steps                                 []branding.Step
	Heading, Description, Next, Blocker   string
	Readiness, Revision, Button, Command  string
	Confirmation, DiagnosticURL, Progress string
	Poll, Paused, Unreadable              bool
}

var updateTemplate = template.Must(template.New("update").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Update MAR</title>{{template "brand-head"}}{{template "journey-head"}}<link rel="stylesheet" href="/github/setup.css"><style>
main.update-page{max-width:920px}
.update-page .installation-summary{grid-template-columns:repeat(3,minmax(0,1fr));gap:12px;padding:14px 18px;margin-bottom:18px}
.update-page .installation-summary .metadata{grid-column:1/-1;display:flex;flex-wrap:wrap;gap:6px 8px;font-size:13px}
.update-page .metadata dt{margin:0}.update-page .metadata dd{font-weight:400;margin-right:16px}
.update-page .panel{padding:22px 26px}.update-page .milestones{gap:16px 20px;padding:0 0 20px}
.update-page .current{padding-top:20px}.update-page .current h2{margin:0 0 10px}.update-page .description{margin:0 0 12px}
.update-page .progress{margin:0 0 14px;font-size:14px;color:var(--muted)}
.update-page .guidance>div{padding:12px 0}.update-page .notice{margin:16px 0 0}
.update-page #action-feedback:empty{display:none}.update-page #update-freshness{margin:14px 0 0;font-size:13px}
.update-page details{overflow-wrap:anywhere;padding-top:14px;margin-top:16px}
.update-page details .journey-context{margin:12px 0 0;padding:14px 18px}
.update-page .options nav{display:flex;align-items:flex-start;flex-direction:column;gap:12px;margin-top:16px}
.update-page .options form{margin:0}
@media(max-width:700px){.update-page .panel{padding:18px}.update-page .milestones{gap:10px}}
@media(max-width:600px){.update-page .installation-summary{grid-template-columns:repeat(2,minmax(0,1fr))}.update-page .installation-summary>div:nth-child(3){grid-column:1/-1}.update-page .installation-summary .metadata{display:grid;grid-template-columns:auto 1fr}.update-page .metadata dd{margin:0}}
@media(max-width:360px){.update-page .installation-summary{grid-template-columns:minmax(0,1fr)}}
</style>{{if .Actor.ID}}<script src="/assets/update.js" defer></script>{{end}}</head><body class="aws-wizard">{{template "journey-header"}}<main class="update-page" data-revision="{{.State.Revision}}" data-progress="{{.Progress}}" data-pending="{{.Pending}}" data-unreadable="{{.Unreadable}}"><section aria-labelledby="journey-title"><p class="overline">Your AWS installation</p><h1 id="journey-title">Update MAR.</h1>{{if .Actor.ID}}<dl class="journey-context installation-summary" aria-label="Installation details"><div><dt>AWS account</dt><dd>{{.Installation.Account}}</dd></div><div><dt>Region</dt><dd>{{.Installation.Region}}</dd></div><div><dt>Version</dt><dd>{{.State.Binding.Version}}{{if .Candidate}} → {{.Candidate.Version}}{{end}}</dd></div><div class="metadata"><dt>GitHub administrator</dt><dd>@{{.Installation.Administrator}}</dd><dt>Waiting review requests</dt><dd>{{.Pending}}</dd></div></dl>{{end}}
<div class="panel">{{template "journey-steps" .Steps}}<section class="current" aria-labelledby="current-title"><h2 id="current-title">{{.Heading}}</h2><p class="description" role="status">{{.Description}}</p>{{if .Progress}}<p class="progress">{{.Progress}}</p>{{end}}<dl class="guidance"><div><dt>Next</dt><dd>{{template "wait-icon"}}<span>{{.Next}}</span></dd></div></dl>
{{if .Confirmation}}<p role="status">{{.Confirmation}}</p>{{end}}{{if .Paused}}<div class="notice warning" role="status">{{template "alert-icon"}}<span><strong>New reviews are paused.</strong> Waiting requests are saved and run when reviews reopen.</span></div>{{end}}{{if .Blocker}}<div class="notice warning" role="alert">{{template "alert-icon"}}<span>{{.Blocker}}</span></div>{{end}}
{{if not .Actor.ID}}{{template "sign-in-form"}}{{else}}
{{if .Owner}}{{if .Button}}<form action="/actions/{{.Command}}" method="post" data-busy-label="Starting…"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><input type="hidden" name="readiness" value="{{.Readiness}}"><div class="actions"><button>{{.Button}}</button></div></form>{{end}}{{else}}<p>Only the installation owner can start an update. Administrator access permits viewing status.</p>{{end}}<p id="action-feedback" role="status" aria-live="polite"></p><p id="update-freshness" class="muted">{{if .Poll}}Updates automatically. Closing this page does not stop the update.{{else}}Reload to check the latest status.{{end}}</p>
<details><summary>What the update does</summary><p>MAR prepares the new version while reviews keep running, pauses new reviews and waits for running reviews to finish, backs up review history and settings with AWS Backup, updates the installation with CloudFormation, checks it, then resumes reviews. Requests that arrive while reviews are paused run afterwards.</p><p>AWS Backup deletes the pre-update backups after ` + strconv.Itoa(backupRetentionDays) + ` days. The update refuses to run if it would remove or replace a database, table, bucket, file system, encryption key, backup vault or secret.</p></details>
{{if .Operation}}<details><summary>Update details</summary><dl class="journey-context"><div><dt>Update</dt><dd>{{.Operation.ID}}</dd></div><div><dt>Last reported</dt><dd>{{.Operation.Updated}}</dd></div><div><dt>AWS diagnostics</dt><dd>{{if .DiagnosticURL}}<a href="{{.DiagnosticURL}}" target="_blank" rel="noopener noreferrer">View the update in Step Functions</a>{{else}}Execution link unavailable{{end}}</dd></div>{{range $kind, $job := .Operation.Backups}}<div><dt>Backup · {{$kind}}</dt><dd>{{$job.State}} {{$job.Job}}</dd></div>{{end}}</dl></details>{{end}}
<details class="options"><summary>More options</summary><nav aria-label="Update options"><a href="/">Refresh status</a>{{if .State.Binding.ManagementOrigin}}<a href="{{.State.Binding.ManagementOrigin}}/">Open review dashboard</a>{{end}}<form action="/auth/logout" method="post"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><button class="text-button">Sign out</button></form></nav></details>{{end}}</section></div></section></main>{{template "journey-footer"}}</body></html>` + branding.Journey + branding.Templates))

const updateScript = `let polling=false,submitting=false;const root=document.querySelector('main');
document.addEventListener('submit',event=>{const form=event.target;if(!form.matches('form[method="post"]'))return;if(submitting){event.preventDefault();return}submitting=true;form.setAttribute('aria-busy','true');for(const button of document.querySelectorAll('form button')){button.dataset.label=button.textContent;button.disabled=true}const button=form.querySelector('button');if(button)button.textContent=form.dataset.busyLabel||'Submitting…';document.getElementById('action-feedback').textContent='Request sent. Waiting for confirmation…'});
window.addEventListener('pageshow',event=>{if(!event.persisted)return;submitting=false;for(const form of document.querySelectorAll('form[aria-busy]'))form.removeAttribute('aria-busy');for(const button of document.querySelectorAll('button[data-label]')){button.textContent=button.dataset.label;button.disabled=false;delete button.dataset.label}document.getElementById('action-feedback').textContent=''});
setInterval(async()=>{if(polling||submitting)return;polling=true;const controller=new AbortController();const deadline=setTimeout(()=>controller.abort(),10000);try{const r=await fetch('/api/status',{cache:'no-store',signal:controller.signal});if(!r.ok)throw Error('status unavailable');const s=await r.json();if(submitting)return;if(String(s.revision)!==root.dataset.revision||String(s.pending)!==root.dataset.pending||s.progress!==root.dataset.progress||String(!!s.unreadable)!==root.dataset.unreadable){location.reload();return}document.getElementById('update-freshness').textContent='Checked just now. No change reported.'}catch{if(!submitting)document.getElementById('update-freshness').textContent='The latest status could not be read. Refresh or sign in again.'}finally{clearTimeout(deadline);polling=false}},5000);`

// progress is short page text for the running step; it never includes AWS
// error text.
func progress(o *Operation) string {
	if o == nil || o.Phase != "running" {
		return ""
	}
	if !o.Cleanup.IsZero() {
		return "The update stopped. MAR is waiting for CloudFormation to finish creating this attempt's change sets so that it can delete them, then it records what failed."
	}
	// Prepare runs beside Pause and Back up.
	preparing := ""
	if !o.Prepared && slices.Contains(Steps[1:3], o.Step) {
		preparing = " Preparing the new version's images."
	}
	switch o.Step {
	case "prepare":
		return "Preparing the new version's images. Reviews keep running."
	case "pause":
		if o.Quiesced || o.Reviews != nil {
			return "Active reviews finished." + preparing
		}
		return "Checking active reviews." + preparing
	case "backup":
		done := 0
		for _, job := range o.Backups {
			if job.State == "COMPLETED" {
				done++
			}
		}
		return fmt.Sprintf("Backups finished: %d of 2.", done) + preparing
	case "apply":
		done := 0
		for _, c := range o.Changes {
			if c.State == "noop" || c.State == "updated" {
				done++
			}
		}
		return fmt.Sprintf("Stacks updated: %d of 3.", done)
	case "check":
		return "Checking stacks, endpoints and review history."
	}
	return "Reopening reviews."
}

func (h HTTP) Serve(w http.ResponseWriter, r *http.Request, a Actor) {
	if r.URL.Path == "/assets/update.js" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(updateScript))
		return
	}
	p := updatePage{Actor: a, Heading: "Sign in to view your update.", Description: "Use the GitHub account connected to this installation.", Next: "Sign in with GitHub.", Steps: branding.LabeledSteps(StepLabels, -1, 0)}
	if a.ID == 0 {
		if r.Method != "GET" || r.URL.Path != "/" {
			http.Error(w, "Sign in first.", 401)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = updateTemplate.Execute(w, p)
		return
	}
	st, e := h.Controller.Store.Read(r.Context())
	var unknown error
	if e == nil {
		// A running update whose workflow never started or already ended is
		// recorded here.
		var changed bool
		if changed, unknown = h.Controller.Launched(r.Context(), st); unknown != nil {
			slog.WarnContext(r.Context(), "lifecycle_execution_unreadable", "execution", st.Operation.Execution, "reason", SafeDiagnostic(unknown))
		} else if changed {
			st, e = h.Controller.Store.Read(r.Context())
		}
	}
	if e != nil {
		http.Error(w, "Update status could not be read.", 503)
		return
	}
	p.State, p.Operation = st, st.Operation
	p.Owner = a.ID == st.Binding.OwnerID
	p.Revision = strconv.FormatInt(st.Revision, 10)
	p.Installation = branding.Installation{Account: st.Binding.Account, Region: st.Binding.Region, Administrator: st.Binding.OwnerLogin}
	if p.Pending, e = h.Pending(r.Context()); e != nil {
		http.Error(w, "Waiting request count could not be read.", 503)
		return
	}
	p.Progress, p.Unreadable = progress(st.Operation), unknown != nil
	if r.URL.Path == "/api/status" && r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		status := struct {
			Revision   int64  `json:"revision"`
			Pending    int    `json:"pending"`
			Phase      string `json:"phase,omitempty"`
			Step       string `json:"step,omitempty"`
			Progress   string `json:"progress"`
			Unreadable bool   `json:"unreadable,omitempty"`
		}{Revision: st.Revision, Pending: p.Pending, Progress: p.Progress, Unreadable: p.Unreadable}
		if st.Operation != nil {
			status.Phase, status.Step = st.Operation.Phase, st.Operation.Step
		}
		_ = json.NewEncoder(w).Encode(status)
		return
	}
	idle := st.Operation == nil || st.Operation.Terminal() && !st.Operation.needsOperator()
	var target Candidate
	var unavailable error
	if idle {
		if h.Target == nil {
			unavailable = errors.New("no release catalog is configured")
		} else {
			lookup, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			target, unavailable = h.Target(lookup)
			cancel()
		}
		if unavailable == nil {
			p.Candidate = &target
			p.Readiness = Readiness(st, target)
		}
	}
	if r.Method == "POST" {
		if !p.Owner {
			http.Error(w, "Only the installation owner can control updates.", 403)
			return
		}
		rev, parse := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		if parse != nil || rev != st.Revision {
			http.Error(w, ErrStale.Error(), 409)
			return
		}
		switch r.URL.Path {
		case "/actions/start":
			if unavailable != nil {
				e = unavailable
			} else if !idle {
				e = errors.New("another update is still in progress")
			} else {
				e = h.Controller.Start(r.Context(), a.ID, r.PostForm.Get("readiness"), target)
			}
		case "/actions/retry-checks":
			e = h.Controller.RetryChecks(r.Context(), a.ID, rev)
		default:
			http.NotFound(w, r)
			return
		}
		if e != nil {
			http.Error(w, "The update did not start: "+SafeDiagnostic(e), 409)
			return
		}
		http.Redirect(w, r, "/", 303)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	o := st.Operation
	if o != nil {
		p.DiagnosticURL = executionConsoleURL(st.Binding.Region, o.Execution)
	}
	current := slices.Index(Steps, stepOf(o))
	p.Paused = !st.AdmissionOpen
	switch {
	case !idle && o.Phase == "running":
		p.Candidate, p.Poll = &o.Target, true
		p.Heading = StepLabels[current] + "."
		p.Description = map[string]string{
			"prepare": "Preparing the new version. Reviews keep running.",
			"pause":   "Active reviews finish before backing up. Only orphaned tasks left behind by ended reviews are stopped.",
			"backup":  "Backing up review history and settings with AWS Backup.",
			"apply":   "Updating the installation with CloudFormation. A failed stack update rolls back automatically.",
			"check":   "Checking that every stack is at the new version, the pages respond and no review history was lost.",
			"resume":  "Reopening reviews.",
		}[o.Step]
		p.Next = "MAR continues automatically and reopens reviews after the checks pass."
		if unknown != nil {
			p.Blocker = "The update's status could not be read from AWS Step Functions (execution " + o.Execution[strings.LastIndex(o.Execution, ":")+1:] + "). Reviews stay as they are until it can be read."
			p.Next = "Reload this page. If this message stays, open the update in Step Functions from Update details below and check its execution there."
		}
		p.Steps = branding.LabeledSteps(StepLabels, current, current)
		if current > 0 && current < 3 && !o.Prepared { // Prepare runs beside them
			p.Steps[0].Class, p.Steps[0].State, p.Steps[0].Number = "active", "In progress", "1"
		}
	case !idle && o.Phase == "checks_failed":
		p.Candidate = &o.Target
		p.Heading = "Checks need attention."
		p.Description = "Reviews stay paused because a check failed."
		p.Blocker = o.Failure
		p.Button, p.Command = "Run checks again", "retry-checks"
		p.Next = "Resolve the reported problem, then run the checks again. Reviews reopen when every check passes."
		// Resume can stop reviews from reopening without a check failing.
		if o.Step == "resume" && !strings.HasPrefix(p.Blocker, checkFailed) {
			p.Heading = "Resume needs attention."
			p.Description = "Reviews stay paused because the Resume step did not finish."
			p.Next = "Resolve the reported problem, then run the checks again. Reviews reopen when the checks pass and Resume finishes."
		}
		if o.operatorOwned() {
			p.Button, p.Command = "", ""
			p.Next = "Resolve the reported problem, then run the migrate-lambdas-to-zip command again where it was started. Reviews reopen when it finishes."
		}
		p.Steps = branding.LabeledSteps(StepLabels, current, current)
		p.Steps[current].State = "Needs attention"
	case o.needsOperator():
		p.Heading = "Finish moving to ZIP functions."
		p.Blocker = o.Failure
		p.Next = "Run the migrate-lambdas-to-zip command again where it was started to finish the move and cleanup."
		p.Steps = branding.LabeledSteps(StepLabels, current, current)
	default:
		p.Heading = "Review your update."
		p.Description = "MAR prepares the new version, pauses reviews, backs up, updates, checks and resumes reviews."
		p.Next = "Start once. MAR continues automatically and reopens reviews after the checks pass."
		p.Steps = branding.LabeledSteps(StepLabels, len(StepLabels), 0)
		if o != nil && o.Phase == "failed" {
			p.Confirmation = "The last update to " + o.Target.Version + " did not finish."
			p.Blocker = o.Failure
		} else if o != nil && o.Phase == "complete" {
			p.Confirmation = "MAR " + o.Target.Version + " is installed."
		}
		switch {
		case errors.Is(unavailable, ErrUpToDate):
			p.Heading, p.Description, p.Next = "MAR is up to date.", "No newer release is published.", "Reload this page later to check again."
			// With nothing newer to start, the steps show the recorded update
			// that finished rather than a prospective one.
			if o != nil && o.Phase == "complete" {
				p.Steps = branding.LabeledSteps(StepLabels, len(StepLabels), len(StepLabels))
			}
		case unavailable != nil:
			p.Blocker = strings.TrimSpace(p.Blocker + " Update unavailable: " + SafeDiagnostic(unavailable))
			p.Next = "Reload this page after a compatible release is published."
		default:
			p.Button, p.Command = "Start update", "start"
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = updateTemplate.Execute(w, p)
}

func stepOf(o *Operation) string {
	if o == nil {
		return ""
	}
	return o.Step
}

var consoleRegion = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)

func executionConsoleURL(region, execution string) string {
	if !consoleRegion.MatchString(region) || !strings.HasPrefix(execution, "arn:") {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: region + ".console.aws.amazon.com", Path: "/states/home", RawQuery: url.Values{"region": {region}}.Encode(), Fragment: "/executions/details/" + execution}).String()
}
