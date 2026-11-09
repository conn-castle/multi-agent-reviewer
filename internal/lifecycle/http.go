package lifecycle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
)

type Actor struct {
	ID          int64
	Login, CSRF string
}

// HTTP is mounted behind management's shared GitHub PKCE/session/CSRF handler.
// That handler uses a separate retained session namespace and this origin.
type HTTP struct {
	Controller Controller
	Target     func(context.Context) (Candidate, error)
	Reconcile  func(context.Context) error
}
type updatePage struct {
	State                                                            State
	Operation                                                        *Operation
	Candidate                                                        *Candidate
	Fix                                                              *Candidate
	FixBlocker, FixReadiness                                         string
	Actor                                                            Actor
	Owner                                                            bool
	Pending                                                          int
	Installation                                                     branding.Installation
	Steps                                                            []branding.Step
	Heading, Description, Action, Next, Blocker, Readiness, Revision string
	Button, Command                                                  string
	Confirmation, DiagnosticURL                                      string
	Cancel, Poll, Review, Details, Paused, Unconfirmed               bool
}

var updateTemplate = template.Must(template.New("update").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Update MAR</title>{{template "brand-head"}}{{template "journey-head"}}<link rel="stylesheet" href="/github/setup.css">{{if .Actor.ID}}<script src="/assets/update.js" defer></script>{{end}}</head><body>{{template "journey-header"}}<main data-revision="{{.State.Revision}}" data-pending="{{.Pending}}" data-automatic="{{.Poll}}" data-confirmed="{{not .Unconfirmed}}"><section aria-labelledby="journey-title"><p class="overline">Your AWS installation</p><h1 id="journey-title">Update MAR.</h1><p class="intro">Your update and recovery details stay available here, even if the review dashboard is unavailable.</p>{{if .Actor.ID}}{{template "journey-context" .Installation}}<dl class="context"><div><dt>Installed version</dt><dd>{{.State.Binding.Version}}{{if and .Operation .Operation.Hold (not .Operation.Terminal)}} (last verified){{end}}</dd></div><div><dt>Available version</dt><dd>{{if .Candidate}}{{.Candidate.DisplayVersion}}{{else}}No qualified update available{{end}}</dd></div><div><dt>Waiting review requests</dt><dd>{{.Pending}}</dd></div></dl>{{end}}<div class="panel">{{template "journey-steps" .Steps}}<section class="current" aria-labelledby="current-title"><h2 id="current-title">{{.Heading}}</h2><p class="description" role="status">{{.Description}}</p>{{template "journey-guidance" .}}{{if .Confirmation}}<p role="status">{{.Confirmation}}</p>{{end}}{{if and .Paused (not .Blocker)}}<div class="notice warning" role="status">{{template "alert-icon"}}<span><strong>New reviews are paused.</strong>Requests are saved in your AWS account and automatically checked against the latest PR state, access and settings after reopening.</span></div>{{end}}{{if .Blocker}}<div class="notice warning" role="alert">{{template "alert-icon"}}<span>{{.Blocker}}</span></div>{{end}}
{{if not .Actor.ID}}<form action="/auth/login" method="post"><div class="actions"><button>Sign in with GitHub</button></div></form>{{else}}
{{if .Review}}<h3>Before you start</h3><p>MAR pauses new review work and lets running work finish. Requests received during the update are saved in your AWS account and automatically checked against current PR state, access and settings after reopening. Only the latest eligible request per PR is processed.</p><p>A pre-update backup includes Aurora history, DynamoDB, EFS, all S3 object versions and encrypted configuration, including credentials. AWS backup and storage charges apply. Backups expire 60 days after creation; copies needed for an unresolved update or recovery remain held longer.</p><p>Backups protect the covered data in this AWS account. They are not cross-account disaster recovery or a full cloned application. Recovery uses separate resources, verification and explicit handling of newer data; it does not overwrite live data.</p><p>You can cancel until release assets or images begin changing. After that point, cancellation and rollback are unavailable.</p>{{if .Candidate}}<h3>Release notes · {{.Candidate.DisplayVersion}}</h3><p>{{.Candidate.Compatibility.Notes}}</p><p>Immutable release: <code>{{.Candidate.Compatibility.BundleID}}</code></p>{{end}}{{end}}
{{if .Fix}}<h3>Review a newer qualified fix · {{.Fix.DisplayVersion}}</h3><p>Current failed target: {{.Operation.Target.DisplayVersion}} (<code>{{.Operation.Target.Compatibility.BundleID}}</code>).</p><p>{{.Fix.Compatibility.Notes}}</p><p>Proposed immutable release: <code>{{.Fix.Compatibility.BundleID}}</code></p><p>Reviews remain paused. Choosing this fix reuses the original held backup and prepares a fresh release plan against your preserved installation identities.</p>{{if .Owner}}<form action="/actions/accept-fix" method="post"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><input type="hidden" name="readiness" value="{{.FixReadiness}}"><button>Choose this qualified fix</button></form>{{end}}{{end}}{{if .FixBlocker}}<p>Newer fix unavailable: {{.FixBlocker}}</p>{{end}}
{{if .Owner}}{{if .Button}}<form action="/actions/{{.Command}}" method="post"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><input type="hidden" name="readiness" value="{{.Readiness}}"><div class="actions"><button>{{.Button}}</button></div></form>{{end}}{{if .Cancel}}<form action="/actions/cancel" method="post"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><div class="actions"><button class="secondary">Cancel update</button></div></form>{{end}}{{else}}<p>Only the installation owner can start, cancel, resume or retry this update. Administrator access permits viewing status.</p>{{end}}
{{if .Operation}}<details{{if .Details}} open{{end}}><summary>Update and recovery details</summary><dl class="context"><div><dt>Operation</dt><dd>{{.Operation.ID}}</dd></div><div><dt>Last reported</dt><dd>{{.Operation.Updated}}</dd></div><div><dt>Stage</dt><dd>{{.Operation.Phase}} · {{.Operation.Subphase}}</dd></div><div><dt>AWS execution</dt><dd><a href="{{.DiagnosticURL}}" target="_blank" rel="noopener noreferrer">View AWS execution events and logs</a><br>{{.Operation.Execution}}</dd></div>{{if .Operation.Backup}}<div><dt>Backup hold</dt><dd>{{if .Operation.Hold}}Held while this operation or recovery is unresolved{{else}}Released{{end}}</dd></div><div><dt>Backup created / ordinary expiry</dt><dd>{{.Operation.Backup.Created}} / {{.Operation.Backup.Expires}}</dd></div><div><dt>Coverage</dt><dd>{{if .Operation.Backup.Complete}}Complete{{else}}Incomplete — not usable for an update{{end}}</dd></div>{{range .Operation.Backup.Resources}}<div><dt>{{.Kind}} · {{.Status}}{{if .Superseded}} · earlier incomplete copy{{end}}</dt><dd>{{.Copy}} {{.Job}}</dd></div>{{end}}{{end}}</dl>{{range $key,$value := .Operation.Native}}<p><code>{{$key}}</code>: {{$value}}</p>{{end}}{{if .Operation.Failure}}<p>{{.Operation.Failure}}</p>{{end}}<p>Preserve this operation, its recovery copies and all live data. Recovery requires restoring to separate resources, verifying history, artifacts and settings, and deciding how to preserve requests and data newer than the backup. Never restore a snapshot over the live lifecycle intent/control store or reactivate expired sessions or revoked access. Do not delete or manually update the application stacks to recover an update.</p></details>{{end}}
<p id="update-freshness" class="muted">{{if .Unconfirmed}}Last reported status. Native AWS status is unconfirmed. Reload to try again; do not assume work has stopped or resumed.{{else if .Poll}}Updates automatically. Closing this page does not stop AWS work.{{else}}Reload to check the latest status.{{end}}</p><div class="status-footer"><a href="/">{{if .Details}}Back to update{{else}}Refresh status{{end}}</a>{{if .State.Binding.ManagementOrigin}}<a href="{{.State.Binding.ManagementOrigin}}/">Open review dashboard</a>{{end}}<a href="/guide">Recovery guide</a>{{if .State.Binding.RecoveryOrigin}}<a href="{{.State.Binding.RecoveryOrigin}}/">Last verified recovery controller</a>{{end}}<form action="/auth/logout" method="post"><input type="hidden" name="csrf" value="{{.Actor.CSRF}}"><button class="text-button">Sign out</button></form></div>{{end}}</section></div></section></main>{{template "journey-footer"}}</body></html>` + branding.Journey + branding.Templates))

const updateScript = `let busy=false;const root=document.querySelector('main');setInterval(async()=>{if(busy)return;busy=true;try{const r=await fetch('/api/status',{cache:'no-store'});if(!r.ok)throw Error('status unavailable');const s=await r.json();if(s.native_confirmed!==true)throw Error('native status unconfirmed');if(root.dataset.confirmed!=='true')location.reload();if(String(s.revision)!==root.dataset.revision||String(s.pending)!==root.dataset.pending)location.reload();document.getElementById('update-freshness').textContent=(root.dataset.automatic==='true'?'Checked just now. AWS work continues automatically. Closing this page does not stop it.':'Checked just now. The saved status is current.')}catch{document.getElementById('update-freshness').textContent='Last reported status. The latest AWS status could not be read. Refresh or sign in again; do not assume the update has stopped or resumed.'}finally{busy=false}},5000);`

func (h HTTP) Serve(w http.ResponseWriter, r *http.Request, a Actor) {
	if r.URL.Path == "/assets/update.js" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(updateScript))
		return
	}
	p := updatePage{Actor: a, Heading: "Sign in to view your update.", Description: "Use the GitHub account connected to this installation.", Action: "Sign in with GitHub.", Next: "Review update availability or return to the saved operation.", Steps: branding.LabeledSteps([]string{"Prepare update", "Update MAR", "Verify and reopen"}, -1, 0)}
	if a.ID == 0 {
		if r.Method != "GET" || r.URL.Path != "/" {
			http.Error(w, "Sign in first.", 401)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = updateTemplate.Execute(w, p)
		return
	}
	var observation error
	if h.Reconcile != nil {
		observe, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		observation = h.Reconcile(observe)
		cancel()
	}
	if observation != nil && r.Method == "POST" {
		http.Error(w, "Native update status is unconfirmed. This action was refused. Reload the saved status or recovery guide; maintenance and backup holds remain.", 503)
		return
	}
	st, e := h.Controller.Store.Read(r.Context())
	if e != nil {
		http.Error(w, "Update status could not be read. Maintenance and backup holds have not been changed.", 503)
		return
	}
	p.Unconfirmed = observation != nil
	p.State = st
	p.Operation = st.Operation
	p.Owner = a.ID == st.Binding.OwnerID
	p.Revision = strconv.FormatInt(st.Revision, 10)
	p.Installation = branding.Installation{Account: st.Binding.Account, Region: st.Binding.Region, Administrator: st.Binding.OwnerLogin}
	intents, e := h.Controller.Store.Pending(r.Context())
	if e != nil {
		http.Error(w, "Waiting request count could not be read.", 503)
		return
	}
	p.Pending = len(intents)
	if r.URL.Path == "/api/status" && r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		status := struct {
			NativeConfirmed bool   `json:"native_confirmed"`
			Revision        int64  `json:"revision"`
			Pending         int    `json:"pending"`
			OperationID     string `json:"operation_id,omitempty"`
			Phase           string `json:"phase,omitempty"`
		}{NativeConfirmed: observation == nil, Revision: st.Revision, Pending: p.Pending}
		if st.Operation != nil {
			status.OperationID = st.Operation.ID
			status.Phase = st.Operation.Phase
		}
		_ = json.NewEncoder(w).Encode(status)
		return
	}
	var target Candidate
	if st.Operation != nil && !st.Operation.Terminal() {
		target = st.Operation.Target
	} else if observation != nil {
		e = errors.New("native AWS status is unconfirmed")
	} else if h.Target != nil {
		lookup, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		target, e = h.Target(lookup)
		if e != nil {
			e = errors.New(SafeDiagnostic(e))
		}
	} else {
		e = errors.New("no qualified release catalog is configured")
	}
	if e == nil && (st.Operation == nil || st.Operation.Terminal()) {
		e = target.Ready(st.Binding.Installed, st.Binding.Schema)
	}
	if e == nil {
		p.Candidate = &target
		p.Readiness = Readiness(st, target)
	} else {
		p.Blocker = "Update unavailable: " + e.Error()
	}
	if r.Method == "POST" {
		if !p.Owner {
			http.Error(w, "Only the installation owner can control updates.", 403)
			return
		}
		action := strings.TrimPrefix(r.URL.Path, "/actions/")
		rev, parse := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		if parse != nil || rev != st.Revision {
			http.Error(w, ErrStale.Error(), 409)
			return
		}
		if action == "accept-fix" {
			e = h.Controller.AcceptFix(r.Context(), a.ID, rev, r.PostForm.Get("readiness"))
		} else if action == "start" {
			if e != nil {
				http.Error(w, p.Blocker, 409)
				return
			}
			var entropy [32]byte
			if _, e = rand.Read(entropy[:]); e != nil {
				http.Error(w, "Operation identity could not be created. No update was started.", 503)
				return
			}
			sum := sha256.Sum256(entropy[:])
			e = h.Controller.Start(r.Context(), a.ID, r.PostForm.Get("readiness"), target, hex.EncodeToString(sum[:]))
		} else {
			e = h.Controller.Action(r.Context(), a.ID, rev, action)
		}
		if e != nil {
			suffix := ". Reload its saved status; maintenance and backup holds have not been cleared."
			if st.Operation != nil && !st.Operation.Hold {
				suffix = ". Reload its saved status."
			}
			http.Error(w, "Update action was not confirmed: "+SafeDiagnostic(e)+suffix, 409)
			return
		}
		http.Redirect(w, r, "/", 303)
		return
	}
	if r.URL.Path != "/" && r.URL.Path != "/guide" {
		http.NotFound(w, r)
		return
	}
	p.Details = r.URL.Path == "/guide"
	p.Heading = "Review your update."
	p.Description = "Starting authorizes preparation, backup, update and verification in one sequence."
	p.Action = "Review the release and choose Start update."
	p.Next = "Preparing review tools"
	p.Review = true
	p.Steps = branding.LabeledSteps([]string{"Prepare update", "Update MAR", "Verify and reopen"}, 3, 0)
	if p.Candidate != nil {
		p.Button = "Start update"
		p.Command = "start"
	}
	if o := st.Operation; o != nil && !o.Terminal() {
		p.Review = false
		p.Paused = !st.AdmissionOpen
		p.Blocker = ""
		p.Candidate = &o.Target
		p.Button = ""
		p.Cancel = !o.ApplyStarted && !o.Cancel
		p.Poll = !strings.HasSuffix(o.Phase, "_failed")
		p.Heading = "Preparing your update."
		p.Description = "Review requests are saved while new provider work is paused."
		p.Action = "No action needed. You can close this page."
		p.Next = "AWS continues preparation, then updates MAR and verifies preservation before reopening."
		current, done := 0, 0
		switch o.Phase {
		case "prepare":
			p.Heading = "Preparing review tools"
			p.Description = "Preparing review tools"
			if o.Subphase == "Download interrupted. Retrying automatically." {
				p.Description = o.Subphase
			}
			p.Next = ""
		case "prepare_failed":
			p.Heading = "Preparing review tools"
			p.Description = "Couldn’t prepare review tools. Your current version is still running."
			p.Button, p.Command = "Try preparation again", "retry-prepare"
			p.Action = ""
			p.Next = ""
			if o.Hold {
				p.Description = "Couldn’t prepare the selected fix."
				if p.Paused && o.Backup != nil && o.Backup.Hold {
					p.Description = "Couldn’t prepare the selected fix. Reviews remain paused and the original recovery copies stay held."
				}
				if o.RecoveryRequired {
					// Keep the status above; native recovery guidance is supplied below.
				} else if o.ApplyStarted && !o.heldFix() {
					p.Button, p.Command = "", ""
					p.Description = "Preparation is blocked because the original recovery evidence or controller state no longer permits choosing a fix. Keep reviews paused and preserve the original recovery copies."
					p.Action = "Inspect the saved failure in Update and recovery details and the Recovery guide before arranging separately authorized recovery."
				} else if !o.ApplyStarted {
					p.Description += " Inspect the saved diagnostics, then retry preparation or cancel safely."
				} else {
					p.Description += " Inspect the saved diagnostics before retrying preparation."
				}
			}
		case "drain":
			p.Description = "Waiting for running reviews and other admitted work to finish. They will not be force-stopped."
		case "backup":
			p.Description = "Creating and checking the independent pre-update recovery copies."
		case "apply":
			current, done = 1, 1
			p.Heading = "Updating MAR."
			p.Description = "Preparing to apply the exact inspected release. You can cancel until release changes begin."
			if o.ApplyStarted {
				p.Description = "Applying the exact inspected release. Cancellation is no longer available."
			}
			p.Next = "AWS verifies the updated installation before reopening."
		case "verify":
			current, done = 2, 2
			p.Heading = "Verifying before reopening."
			p.Description = "Checking preserved history, artifacts, settings, resource identities and health."
			p.Next = "Only passing checks reopen the prior admission state and process eligible waiting requests."
		case "plan_failed":
			p.Heading = "Preparation needs attention."
			p.Blocker = "Reviews remain paused and recovery copies stay held. The release plan could not be approved."
			p.Button, p.Command = "Try preparation again", "retry-plan"
			p.Action = "Review the diagnostics, then retry preparation or cancel the update."
			if o.ApplyStarted {
				p.Action = "Review the diagnostics, then retry preparation. Cancellation is no longer available."
			}
			p.Next = "Retry inspects fresh release plans using the saved backup. Reviews and ordinary writes remain paused."
		case "backup_failed":
			p.Heading = "Backup needs attention."
			p.Blocker = "Reviews remain paused. Recovery copies stay held until the owner retries or safely cancels this update."
			p.Button = "Try backup again"
			p.Command = "retry-backup"
			p.Action = "Review the diagnostics, then retry the backup or cancel the update."
			p.Next = "MAR stays paused until you choose an action. No release changes have begun."
		case "apply_failed":
			current, done = 1, 1
			p.Heading = "Update paused."
			p.Blocker = "Reviews remain paused and recovery copies stay held. Inspect AWS diagnostics, then resume this same release."
			p.Button = "Resume update"
			p.Command = "resume"
			p.Action = "Review the diagnostics, then choose Resume update."
			p.Next = "MAR stays paused. Resume reconciles native AWS work and continues this same release."
			if !o.ApplyStarted {
				p.Blocker = "Reviews remain paused and recovery copies stay held. No release changes have begun."
				p.Action = "Review the diagnostics, then resume this same release or cancel the update."
				p.Next = "MAR stays paused until you choose an action. Resume checks the saved release before starting changes."
			}
		case "checks_failed":
			current, done = 2, 2
			p.Heading = "Checks need attention."
			p.Blocker = "Reviews remain paused and recovery copies stay held until all checks pass."
			p.Button = "Run checks again"
			p.Command = "retry-checks"
			p.Action = "Resolve the reported problem, then run checks again."
			p.Next = "MAR stays paused with its recovery copies held. Checks do not reapply the release."
		}
		if o.RecoveryRequired {
			p.Button, p.Command = "", ""
			p.Action = "Preserve all live data and recovery copies. Inspect the saved AWS execution events."
			p.Next = "This native state requires separately authorized recovery before this operation can continue."
			p.Blocker = o.Failure
		}
		if o.Cancel {
			p.Poll = true
			p.Button = ""
			p.Heading = "Canceling update."
			p.Action = "No action needed. Wait for cancellation to finish."
			p.Next = "MAR safely restores the prior admission state, then processes eligible waiting requests."
		}
		p.Steps = branding.LabeledSteps([]string{"Prepare update", "Update MAR", "Verify and reopen"}, current, done)
		if strings.HasSuffix(o.Phase, "_failed") && !o.Cancel {
			p.Steps[current].State = "Needs attention"
		}
	} else if st.Operation != nil {
		p.Cancel = false
		if st.Operation.Phase == "canceled" {
			p.Confirmation = "Update canceled. No release changes were applied. The prior admission state is restored and eligible waiting requests are processed automatically."
		} else if p.Candidate == nil {
			p.Review = false
			p.Button = ""
			p.Blocker = ""
			p.Heading = "Update complete."
			p.Description = "Preservation and health checks passed. Eligible waiting requests are processed automatically."
			p.Action = "No action needed."
			p.Next = "Continue using MAR. Verified backups follow their ordinary expiry policy."
			p.Steps = branding.LabeledSteps([]string{"Prepare update", "Update MAR", "Verify and reopen"}, -1, 3)
		} else {
			p.Confirmation = "The previous update completed successfully. You can review the next qualified release below."
		}
	}
	if st.Operation != nil {
		p.DiagnosticURL = executionConsoleURL(st.Binding.Region, st.Operation.Execution)
	}
	if p.Review && p.Candidate == nil {
		p.Action = "No update can start. Check the readiness message."
		p.Next = "Reload this page after a qualified compatible release is available."
		p.Steps[0].State = "Needs attention"
	}

	if p.Unconfirmed {
		p.Button, p.Command = "", ""
		p.Cancel, p.Poll, p.Review = false, false, false
		p.Heading = "Native update status is unconfirmed."
		p.Description = "These are the retained operation and recovery details, not a fresh observation of AWS work."
		p.Blocker = "Native AWS inspection is unavailable. Maintenance and backup holds have not been cleared. Update actions are disabled until native status can be confirmed."
		p.Action = "Keep the saved diagnostics and recovery copies. Reload to try native inspection again."
		p.Next = "Do not assume work has stopped or resumed. The retained recovery details remain available below."
		if p.Operation != nil && !p.Operation.Terminal() {
			for i := range p.Steps {
				if p.Steps[i].Current {
					p.Steps[i].State = "Needs attention"
				}
			}
		}
	}
	if r.Method == "GET" && r.URL.Path == "/" && p.Owner && observation == nil && fixSupported(st) == nil {
		if h.Controller.FixTarget == nil {
			p.FixBlocker = "No qualified fix catalog is configured. You can still retry this release."
		} else {
			lookup, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			fix, err := h.Controller.FixTarget(lookup, st)
			cancel()
			if err != nil {
				p.FixBlocker = SafeDiagnostic(err)
			} else {
				p.Fix = &fix
				p.FixReadiness = Readiness(st, fix)
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if e = updateTemplate.Execute(w, p); e != nil {
		return
	}
}

var consoleRegion = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)

func executionConsoleURL(region, execution string) string {
	if !consoleRegion.MatchString(region) || execution == "" {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: region + ".console.aws.amazon.com", Path: "/states/home", RawQuery: url.Values{"region": {region}}.Encode(), Fragment: "/executions/details/" + execution}).String()
}
