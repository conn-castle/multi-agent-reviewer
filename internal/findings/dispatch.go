package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

// agentLayerVersion is the only release the offline findings agent may run.
// AL_NO_NETWORK makes any other pin exit before dispatch, so the image,
// CI installer, and generated dispatch project must carry this same release.
const agentLayerVersion = "1.15.0"

const (
	dispatchRunsDir           = ".agent-layer/state/runs"
	dispatchLaunchTimeout     = 30 * time.Second
	dispatchExitTargetFailure = 70
	preDeliveryStderrLimit    = 64 << 10
)

// dispatchConversation uses Agent Layer's released CLI protocol. Agent Layer,
// not MAR, owns the vendor session identifier and continuation command.
type dispatchConversation struct {
	agent           string
	spec            reviewer.ProcessSpec
	sequence        *reviewer.ProcessSequence
	handle          string
	invocation      string
	stopped         bool
	cancelRequested bool
	// previous is the prior turn's invocation; empty for the starting turn.
	previous string
	// A startup retry before the first delivery continues the handle in fresh mode.
	retryFresh bool
	// providerSession is the vendor session Agent Layer recorded for the
	// conversation. Every completed continuation must resume exactly it.
	providerSession string
}

// dispatchRecord is the subset of Agent Layer's durable invocation record
// that proves conversation lineage and pre-delivery termination.
type dispatchRecord struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	Mode                 string     `json:"mode"`
	State                string     `json:"state"`
	Launch               bool       `json:"provider_launch_intent"`
	LaunchProtocol       string     `json:"launch_protocol"`
	LaunchFenced         bool       `json:"launch_fenced"`
	PreviousRunID        string     `json:"previous_run_id"`
	ProviderSessionID    string     `json:"provider_session_id"`
	PromptDelivery       string     `json:"prompt_delivery"`
	TerminationConfirmed bool       `json:"termination_confirmed"`
	PID                  int        `json:"pid"`
	ProcessGroupID       int        `json:"process_group_id"`
	ProcessStartIdentity string     `json:"process_start_identity"`
	LastOutputAt         *time.Time `json:"last_output_at"`
	TerminalExitCode     int        `json:"terminal_exit_code"`
}

type dispatchObservation struct {
	Handle                    string `json:"handle"`
	Invocation                string `json:"invocation_id"`
	State                     string `json:"state"`
	ResultPath                string `json:"result_path"`
	Error                     string `json:"error"`
	FailureKind               string `json:"failure_kind"`
	Stopped                   bool   `json:"termination_confirmed"`
	PromptDelivery            string `json:"prompt_delivery"`
	ResumableSessionConfirmed bool   `json:"resumable_session_confirmed"`
}

func (d *dispatchConversation) command(ctx context.Context, args ...string) (dispatchObservation, error) {
	spec := d.spec
	spec.ManagedSession = true
	spec.Args = append([]string{"dispatch"}, args...)
	result, err := d.sequence.Run(ctx, spec)
	defer result.Zero()
	if err == nil && result.ExitCode != 0 {
		err = classified(reviewer.NativeFailed, "dispatch", "the Agent Layer command failed; check the logs for this run")
	}
	var observation dispatchObservation
	if decodeErr := json.Unmarshal(result.Stdout, &observation); decodeErr != nil && err == nil {
		err = classified(reviewer.InvalidOutput, "dispatch", "Agent Layer returned invalid command JSON")
	}
	if err != nil {
		err = reviewer.ClassifyNativeFailure(d.selectedAgent(), "dispatch", result, err)
	}
	handle := d.handle
	if handle == "" && sessionUUID.MatchString(observation.Invocation) {
		handle = observation.Handle
	}
	d.sequence.Record(result, handle, err)
	return observation, err
}

func (d *dispatchConversation) turn(ctx context.Context, req Request, prompt []byte, number int, startupRetry bool) (dispatchObservation, error) {
	promptPath := filepath.Join(d.spec.Dir, fmt.Sprintf("prompt-%03d.txt", number))
	if err := writeDispatchFile(promptPath, prompt, d.spec); err != nil {
		return dispatchObservation{}, err
	}
	args := []string{"start", "--agent", d.selectedAgent(), "--model", req.Model}
	if d.selectedAgent() != reviewer.Antigravity {
		args = append(args, "--reasoning-effort", req.Reasoning)
	}
	args = append(args, "--prompt-file", promptPath)
	if d.handle != "" {
		args = []string{"continue", d.handle, "--prompt-file", promptPath}
	}
	priorRuns, err := d.runIDs()
	if err != nil {
		return dispatchObservation{}, err
	}
	oldHandle, oldInvocation := d.handle, d.invocation
	// A new turn must never inherit the previous turn's stop proof/evidence.
	d.invocation, d.stopped, d.previous = "", false, oldInvocation
	d.retryFresh = startupRetry && d.providerSession == ""
	d.cancelRequested = false
	// Let publication finish to obtain the detached worker's ID so close() can
	// always stop it, matching CompletionReserve's 30-second launch bound.
	// waitStartupRetry ensures a retry starts with enough stage deadline left
	// for this bounded launch.
	launchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatchLaunchTimeout)
	observation, err := d.command(launchCtx, args...)
	d.sequence.Snapshot("dispatch-prompt", prompt)
	defer cancel()
	identityInvalid := func(obs dispatchObservation) bool {
		return (oldHandle != "" && oldHandle != obs.Handle) || oldInvocation == obs.Invocation
	}
	if observation.Handle == "" || !sessionUUID.MatchString(observation.Invocation) || identityInvalid(observation) {
		if err == nil {
			if observation.Handle != "" && sessionUUID.MatchString(observation.Invocation) && identityInvalid(observation) {
				err = classified(reviewer.InvalidOutput, "dispatch", "Agent Layer continuation changed conversation or reused invocation")
			} else {
				err = classified(reviewer.NativeFailed, "dispatch", "Agent Layer omitted its conversation or invocation identifier")
			}
		}
		// Recover only from this isolated project's newly created invocation.
		// The launch error remains fatal; recovery is for cleanup and evidence.
		recoveryCtx, stopRecovery := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		recovered, recoverErr := d.recoverLaunch(recoveryCtx, priorRuns)
		stopRecovery()
		observation = dispatchObservation{}
		if recoverErr == nil {
			observation = recovered
		}
		err = reviewer.WithSecondary(err, recoverErr)
	}
	if observation.Handle != "" && sessionUUID.MatchString(observation.Invocation) {
		if identityInvalid(observation) {
			if err == nil {
				err = classified(reviewer.InvalidOutput, "dispatch", "Agent Layer continuation changed conversation or reused invocation")
			}
		} else {
			d.handle, d.invocation, d.stopped = observation.Handle, observation.Invocation, observation.Stopped
		}
	} else if err == nil {
		err = classified(reviewer.InvalidOutput, "dispatch", "Agent Layer omitted its conversation or invocation identifier")
	}
	if err != nil {
		if d.invocation == "" {
			d.sequence.EvidenceGap("Agent Layer launch could not be identified and termination was unconfirmed")
		}
		return observation, err
	}
	if ctx.Err() != nil {
		return observation, ctx.Err()
	}
	stopFollowing := d.sequence.FollowDispatchCaptures(d.spec.Dir, d.runRelative())
	defer stopFollowing()
	for {
		observation, err = d.command(ctx, "wait", d.invocation, "--condition", "termination_confirmed")
		// A cancelled CLI wait can still return durable stop proof. Preserve
		// that proof without overriding the caller's deadline/publication policy.
		if d.matches(observation) {
			d.stopped = observation.Stopped
		}
		if err != nil {
			return observation, err
		}
		if observation.Handle != d.handle || observation.Invocation != d.invocation {
			return observation, classified(reviewer.InvalidOutput, "dispatch", "Agent Layer wait returned another invocation")
		}
		d.stopped = observation.Stopped
		if observation.Stopped {
			return observation, nil
		}
		if ctx.Err() != nil {
			return observation, ctx.Err()
		}
	}
}

func (d *dispatchConversation) runIDs() (map[string]bool, error) {
	entries, err := os.ReadDir(filepath.Join(d.spec.Dir, dispatchRunsDir))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() && sessionUUID.MatchString(entry.Name()) {
			ids[entry.Name()] = true
		}
	}
	return ids, nil
}

func (d *dispatchConversation) recoverLaunch(ctx context.Context, prior map[string]bool) (dispatchObservation, error) {
	current, err := d.runIDs()
	if err != nil {
		return dispatchObservation{}, err
	}
	var candidate string
	for id := range current {
		if prior[id] {
			continue
		}
		if candidate != "" {
			return dispatchObservation{}, classified(reviewer.NativeFailed, "dispatch-recovery", "Agent Layer started more than one run, so MAR could not tell which one to use; check the logs for this run")
		}
		candidate = id
	}
	if candidate == "" {
		return dispatchObservation{}, nil
	}
	// The directory belongs to this isolated launch. Retain its exact cleanup
	// capability even if inspect cannot read/decode the invocation record yet.
	d.invocation = candidate
	observation, err := d.command(ctx, "inspect", candidate)
	if err == nil && (observation.Invocation != candidate || observation.Handle == "") {
		err = classified(reviewer.NativeFailed, "dispatch-recovery", "MAR could not find the Agent Layer run it started; check the logs for this run")
	}
	return observation, err
}

func (d *dispatchConversation) close(workCtx context.Context) error {
	if d.invocation == "" || d.stopped {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	observation, inspectErr := d.command(ctx, "inspect", d.invocation)
	if inspectErr == nil && d.matches(observation) && observation.Stopped {
		d.stopped = true
		return nil
	}
	// Read the reason after inspect: the work can end while it runs. Mark the
	// turn only once a line is attempted, so a later close can still write it.
	if reason := logctx.StopReason(workCtx); !d.cancelRequested && reason != "" {
		d.cancelRequested = true
		var attrs []slog.Attr
		if progress := stageprogress.From(workCtx); progress != nil && progress.AgentOutputBytes.Load() > 0 {
			attrs = append(attrs, slog.Bool("output_saved", false))
		}
		logctx.StopRequested(workCtx, reason, "native_process", attrs...)
	}
	observation, err := d.command(ctx, "cancel", d.invocation)
	if err != nil {
		// The worker can finish between inspect and cancel. Agent Layer
		// rejects cancel of a completed invocation; confirm it instead.
		confirmed, confirmErr := d.command(ctx, "inspect", d.invocation)
		if confirmErr == nil && d.matches(confirmed) && confirmed.Stopped {
			d.stopped = true
			return nil
		}
		if confirmErr == nil && d.matches(confirmed) && confirmed.State == "completed" {
			// Completion can precede the provider/process-group drain. Cancel
			// is rejected in this state, but wait can obtain durable stop proof.
			confirmed, confirmErr = d.command(ctx, "wait", d.invocation, "--condition", "termination_confirmed")
			if confirmErr == nil && d.matches(confirmed) && confirmed.Stopped {
				d.stopped = true
				return nil
			}
		}
		return reviewer.WithSecondary(err, confirmErr)
	}
	if !observation.Stopped {
		observation, err = d.command(ctx, "wait", d.invocation, "--condition", "termination_confirmed")
	}
	if err != nil {
		return err
	}
	if !d.matches(observation) || !observation.Stopped {
		return classified(reviewer.NativeFailed, "dispatch-cancel", "MAR could not confirm that the Agent Layer run had stopped")
	}
	d.stopped = true
	return nil
}

func (d *dispatchConversation) matches(observation dispatchObservation) bool {
	if observation.Invocation != d.invocation || observation.Handle == "" {
		return false
	}
	// Failed launch-output recovery may know the UUID before the handle.
	// Bind only from a response for that exact invocation.
	if d.handle == "" {
		d.handle = observation.Handle
	}
	return observation.Handle == d.handle
}

func writeDispatchFile(path string, body []byte, spec reviewer.ProcessSpec) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if spec.Credential != nil {
		return os.Chown(path, int(spec.Credential.Uid), int(spec.Credential.Gid))
	}
	return nil
}

func (d *dispatchConversation) runRelative() string {
	return filepath.Join(dispatchRunsDir, d.invocation)
}

// Read the pinned release's complete retained files, not the 64 KB display
// excerpt returned by dispatch output. Root confinement prevents path escape.
func (d *dispatchConversation) retainArtifacts() (verified dispatchRecord, stderr []byte, err error) {
	if d.invocation == "" {
		return dispatchRecord{}, nil, nil
	}
	root, err := os.OpenRoot(d.spec.Dir)
	if err != nil {
		return dispatchRecord{}, nil, err
	}
	defer root.Close()
	// These streams are created before provider launch intent is recorded.
	// No launch means they may legitimately be absent. After launch (or
	// completion), absence is lost evidence, not an optional diagnostic.
	recordFile, err := openDispatchArtifact(root, filepath.Join(d.runRelative(), "dispatch.json"))
	var captureErr, lineageErr error
	var record dispatchRecord
	if err != nil {
		captureErr = d.evidenceGap("Agent Layer invocation record is missing or unreadable")
	} else {
		body, readErr := io.ReadAll(io.LimitReader(recordFile, (1<<20)+1))
		_ = recordFile.Close()
		if readErr != nil || len(body) > 1<<20 || json.Unmarshal(body, &record) != nil || record.ID != d.invocation {
			captureErr = d.evidenceGap("Agent Layer invocation record is invalid")
		} else {
			verified = record
			lineageErr = d.bindSession(record)
		}
		zero(body)
	}
	for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events", "result.md", "prompt.txt", "worker.log", "dispatch.json"} {
		path := filepath.Join(d.runRelative(), name)
		info, err := root.Lstat(path)
		if os.IsNotExist(err) {
			if (record.Launch || record.State == "completed") && (name == "provider.stdout" || name == "provider.stderr" || name == "provider.events") {
				captureErr = d.evidenceGap("Agent Layer provider stream is missing after launch")
			}
			continue
		}
		if err != nil {
			captureErr = d.evidenceGap("Agent Layer artifact metadata could not be read")
			continue
		}
		if !info.Mode().IsRegular() {
			captureErr = d.evidenceGap("Agent Layer artifact is not a regular file")
			continue
		}
		file, err := openDispatchArtifact(root, path)
		if err != nil {
			captureErr = d.evidenceGap("Agent Layer artifact could not be read safely")
			continue
		}
		var reader io.Reader = file
		if name == "provider.stderr" && verified.PromptDelivery == "not_delivered" {
			// Read even without an evidence sink. Replay the prefix into the
			// snapshot so the full stream still goes through redaction once.
			stderr, err = io.ReadAll(io.LimitReader(file, preDeliveryStderrLimit+1))
			reader = io.MultiReader(bytes.NewReader(stderr), file)
		}
		readErr := d.sequence.SnapshotReader("dispatch-"+name, reader)
		_ = file.Close()
		if err != nil || readErr != nil {
			captureErr = d.evidenceGap("Agent Layer artifact read failed")
		}
	}
	return verified, stderr, reviewer.WithSecondary(lineageErr, captureErr)
}

// bindSession checks Agent Layer's own record of this turn against the
// conversation MAR started: same handle, a fresh start first (or one explicit
// fresh retry via continue after an undelivered first turn), then resumes of
// the immediately preceding invocation in the same vendor session. A turn that
// did not complete may not have reported its vendor session yet.
func (d *dispatchConversation) bindSession(record dispatchRecord) error {
	mismatch := func(message string) error {
		return classified(reviewer.InvalidOutput, "dispatch-session", message)
	}
	if d.handle != "" && record.Name != d.handle {
		return mismatch("Agent Layer record names another conversation handle")
	}
	if d.previous == "" || d.retryFresh {
		if record.Mode != "fresh" || record.PreviousRunID != d.previous {
			return mismatch("Agent Layer did not start a fresh invocation with the expected predecessor")
		}
		d.providerSession = record.ProviderSessionID
		return nil
	}
	if record.Mode != "resume" || record.PreviousRunID != d.previous {
		return mismatch("Agent Layer continuation did not resume the preceding invocation")
	}
	if record.ProviderSessionID == "" && record.State != "completed" {
		return nil
	}
	if d.providerSession == "" || record.ProviderSessionID != d.providerSession {
		return mismatch("Agent Layer continuation did not resume the same provider session")
	}
	return nil
}

// turn and retainArtifacts already verified the wait identity, stop proof
// and record lineage. Require both sources to rule out prompt delivery.
func (r dispatchRecord) preDelivery(agent string, obs dispatchObservation) bool {
	if obs.State != "failed" || obs.PromptDelivery != "not_delivered" ||
		(r.State != "failed" && r.State != "interrupted") || r.PromptDelivery != "not_delivered" ||
		!r.TerminationConfirmed || !r.LaunchFenced || r.LaunchProtocol != "intent-before-start" || r.LastOutputAt != nil {
		return false
	}
	beforeLaunch := !r.Launch && r.PID == 0 && r.ProcessGroupID == 0 && r.ProcessStartIdentity == ""
	acpSetup := r.Launch && (agent == reviewer.Antigravity || agent == reviewer.Grok)
	if !beforeLaunch && !acpSetup {
		return false
	}
	if r.Mode == "fresh" {
		return r.ProviderSessionID == "" && !obs.ResumableSessionConfirmed
	}
	return r.Mode == "resume" && r.ProviderSessionID != "" && obs.ResumableSessionConfirmed
}

func openDispatchArtifact(root *os.Root, path string) (*os.File, error) {
	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, classified(reviewer.InvalidOutput, "dispatch-artifact", "Agent Layer artifact is not a regular file")
	}
	return file, nil
}

func (d *dispatchConversation) evidenceGap(message string) error {
	d.sequence.EvidenceGap(message)
	return classified(reviewer.InvalidOutput, "dispatch-evidence", message)
}

func (d *dispatchConversation) answer(observation dispatchObservation) (InspectedRaw, error) {
	expected := filepath.Join(d.spec.Dir, d.runRelative(), "result.md")
	if observation.ResultPath != expected {
		return InspectedRaw{}, classified(reviewer.NativeFailed, "dispatch-output", "Agent Layer returned an unexpected result path")
	}
	root, err := os.OpenRoot(d.spec.Dir)
	if err != nil {
		return InspectedRaw{}, err
	}
	defer root.Close()
	file, err := openDispatchArtifact(root, filepath.Join(d.runRelative(), "result.md"))
	if err != nil {
		return InspectedRaw{}, classified(reviewer.NativeFailed, "dispatch-output", "Agent Layer final answer is missing or unreadable")
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, OutputLimitBytes+1))
	if err != nil {
		return InspectedRaw{}, err
	}
	inspected := inspectRawBytes(body)
	if inspected.Classification != reviewer.Success {
		zero(body)
		return inspected, classified(inspected.Classification, "dispatch-output", inspected.Message)
	}
	return inspected, nil
}

func (d *dispatchConversation) selectedAgent() string {
	return d.agent
}

// The project contains only MAR-generated settings: no repository instructions,
// skills, external MCP servers, inherited settings, or prior session state.
// Agent Layer's built-in dispatch server remains projected; max_depth=1 blocks
// nested provider work by the normalizer.
func prepareAgentDispatchProject(ctx context.Context, spec reviewer.ProcessSpec, agent string) error {
	// Agent Layer's native Codex command requires a Git workspace. Initialize
	// an empty repository, not a checkout of the reviewed PR. Disable templates
	// so host/system Git hooks cannot enter the isolated invocation.
	git, err := exec.LookPath("git")
	if err != nil {
		return classified(reviewer.LaunchFailed, "dispatch-project", "Git is not installed; check the MAR worker image")
	}
	initSpec := spec
	initSpec.Path = git
	initSpec.Args = []string{"init", "--quiet", "--template=", spec.Dir}
	result, err := (reviewer.NativeRunner{}).Run(ctx, initSpec)
	defer result.Zero()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || result.ExitCode != 0 {
		return classified(reviewer.LaunchFailed, "dispatch-project", "MAR could not prepare the Agent Layer work folder; check the task's disk space and permissions")
	}
	root := filepath.Join(spec.Dir, ".agent-layer")
	for _, path := range []string{root, filepath.Join(root, "instructions"), filepath.Join(root, "skills")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		if spec.Credential != nil {
			if err := os.Chown(path, int(spec.Credential.Uid), int(spec.Credential.Gid)); err != nil {
				return err
			}
		}
	}
	config := `[dispatch]
max_depth = 1
[approvals]
mode = "yolo"
[agents.codex]
enabled = true
local_config_dir = false
[agents.claude]
enabled = false
[agents.antigravity]
enabled = false
[agents.grok]
enabled = false
[agents.muse]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[warnings]
noise_mode = "quiet"
`
	if agent == reviewer.Codex {
		// An override for an inactive Codex agent makes Grok's sync fail.
		config += "[agents.codex.agent_specific]\nweb_search = \"disabled\"\n"
	} else {
		config = strings.Replace(config, "[agents.codex]\nenabled = true", "[agents.codex]\nenabled = false", 1)
		selected := "[agents." + agent + "]\nenabled = true"
		switch agent {
		case reviewer.Claude, reviewer.Grok:
			selected += "\nlocal_config_dir = false"
		}
		config = strings.Replace(config, "[agents."+agent+"]\nenabled = false", selected, 1)
	}
	for name, body := range map[string]string{"config.toml": config, ".env": "", "commands.allow": "", "gitignore.block": "/.mcp.json\n", "version": agentLayerVersion + "\n"} {
		if err := writeDispatchFile(filepath.Join(root, name), []byte(body), spec); err != nil {
			return err
		}
	}
	return nil
}
