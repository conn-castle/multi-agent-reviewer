package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type correctingRunner struct {
	t        *testing.T
	mu       sync.Mutex
	calls    map[string][]reviewer.ProcessSpec
	sessions map[string]string
	respond  func(int, reviewer.ProcessSpec, string) (string, string)
	// record may alter the Agent Layer invocation record of one turn.
	record   func(attempt int, record map[string]any)
	deadline time.Time
}

func fixtureInvocation(attempt int) string {
	return fmt.Sprintf("11111111-1111-4111-8111-%012d", attempt)
}

// writeInvocationFixture leaves the files a pinned Agent Layer invocation
// writes: its durable record, final answer and provider streams.
func writeInvocationFixture(dir string, record map[string]any, answer []byte) (string, error) {
	run := filepath.Join(dir, ".agent-layer/state/runs", record["id"].(string))
	if err := os.MkdirAll(run, 0700); err != nil {
		return "", err
	}
	result := filepath.Join(run, "result.md")
	if err := os.WriteFile(result, answer, 0600); err != nil {
		return "", err
	}
	body, _ := json.Marshal(record)
	if err := os.WriteFile(filepath.Join(run, "dispatch.json"), body, 0600); err != nil {
		return "", err
	}
	for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
		if err := os.WriteFile(filepath.Join(run, name), []byte("fixture\n"), 0600); err != nil {
			return "", err
		}
	}
	return result, nil
}

func (r *correctingRunner) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = map[string][]reviewer.ProcessSpec{}
		r.sessions = map[string]string{}
	}
	if ctx.Err() != nil {
		return reviewer.ProcessResult{}, ctx.Err()
	}
	prior := r.calls[spec.Dir]
	attempt := len(prior) + 1
	handle := r.sessions[spec.Dir]
	observation := dispatchObservation{Handle: handle, State: "completed", Stopped: true}
	if len(prior) > 0 {
		observation.Invocation = fixtureInvocation(len(prior))
	}
	observation.ResultPath = filepath.Join(spec.Dir, ".agent-layer/state/runs", observation.Invocation, "result.md")
	if spec.Args[1] == "wait" || spec.Args[1] == "cancel" || spec.Args[1] == "inspect" {
		body, _ := json.Marshal(observation)
		return reviewer.ProcessResult{Stdout: body}, nil
	}
	if attempt == 1 {
		handle = fmt.Sprintf("test-conversation-%d", len(r.sessions)+1)
		r.sessions[spec.Dir] = handle
		if spec.Args[1] != "start" {
			r.t.Error("initial call did not start")
		}
	} else {
		if spec.Args[1] != "continue" || spec.Args[2] != handle {
			r.t.Errorf("incorrect continuation: %v", spec.Args)
		}
		if envValue(spec.ExtraEnv, "CODEX_HOME") != envValue(prior[0].ExtraEnv, "CODEX_HOME") {
			r.t.Error("continuation changed private home")
		}
	}
	prompt, err := os.ReadFile(argument(spec.Args, "--prompt-file"))
	if err != nil {
		return reviewer.ProcessResult{}, err
	}
	spec.Stdin = prompt
	r.calls[spec.Dir] = append(prior, spec)
	answer, reportedHandle := r.respond(attempt, spec, handle)
	observation.Handle = reportedHandle
	observation.Invocation = fixtureInvocation(attempt)
	record := map[string]any{"id": observation.Invocation, "name": reportedHandle, "mode": "fresh", "state": "completed",
		"provider_launch_intent": true, "provider_session_id": "vendor-session-for-" + handle}
	if attempt > 1 {
		record["mode"], record["previous_run_id"] = "resume", fixtureInvocation(attempt-1)
	}
	if r.record != nil {
		r.record(attempt, record)
	}
	observation.ResultPath, err = writeInvocationFixture(spec.Dir, record, []byte(answer))
	if err != nil {
		return reviewer.ProcessResult{}, err
	}
	body, _ := json.Marshal(observation)
	return reviewer.ProcessResult{Stdout: body}, nil
}

func argument(args []string, name string) string {
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// groupFixtureFinding is one verified finding in a consolidation request.
const legacyGroupFixtureFinding = `{"id":"codex-entry-1","provider":"codex","model":"a","attempt":"1","source_sha256":"00","start_byte":0,"end_byte":7,"text":"Finding","comment":"### Finding\n\nFinding.","path":"","line":0,"side":"","quote":"","placement":"general"}`

const groupFixtureFinding = `{"id":"codex-entry-1","source":"Finding","comment":"### Finding\n\nFinding."}`

func correctionFixture(t *testing.T, runner reviewer.Runner) (reviewer.Config, Request) {
	t.Helper()
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, auth, "auth.json", `{"auth_mode":"test"}`)
	req := Request{Agent: "codex", Operation: OpConsolidate, Model: "configured", Reasoning: "medium", InputPath: writeFile(t, root, "input.json", `{"findings":[`+groupFixtureFinding+`]}`), SchemaPath: writeFile(t, root, "schema.json", consolidationSchema), OutputPath: filepath.Join(root, "output.json")}
	return reviewer.Config{Binary: "/bin/true", Runner: runner, AuthSource: auth, Runtime: filepath.Join(root, "runtime")}, req
}

const validSelection = `{"groups":[{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}],"warnings":[]}`
const invalidSelection = `{"groups":[],"warnings":[]}`

func TestCodexCorrectsInExactSession(t *testing.T) {
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		if attempt == 1 {
			return invalidSelection, session
		}
		if !strings.Contains(string(spec.Stdin), "reviewer groups") {
			t.Error("feedback did not identify the omitted finding")
		}
		return submitConsolidationFixture(t, spec, validSelection), session
	}}
	cfg, req := correctionFixture(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r.deadline, _ = ctx.Deadline()
	if err := NewDispatch(cfg).Run(ctx, req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(req.OutputPath)
	if err != nil || string(body) != validSelection {
		t.Fatalf("output=%s err=%v", body, err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].Output != invalidSelection || turns[1].Output != validSelection || turns[0].Classification != "invalid_output" || turns[1].Classification != "success" || turns[0].SessionID != turns[1].SessionID || turns[0].Failure == "" || turns[1].Feedback == "" {
		t.Fatalf("incomplete turns: %+v", turns)
	}
}

func readTurns(t *testing.T, output string) []TurnRecord {
	t.Helper()
	body, err := os.ReadFile(correctionHistoryPath(output))
	if err != nil {
		t.Fatal(err)
	}
	var turns []TurnRecord
	if err := json.Unmarshal(body, &turns); err != nil {
		t.Fatal(err)
	}
	return turns
}

func TestCodexCorrectionRejectsUnboundSessions(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		change        bool
	}{{"missing", "", false}, {"invalid", "other-reviewer", false}, {"changed", "22222222-2222-4222-8222-222222222222", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
				if tc.change && attempt == 1 {
					return invalidSelection, session
				}
				return submitConsolidationFixture(t, spec, validSelection), tc.session
			}}
			cfg, req := correctionFixture(t, r)
			err := NewDispatch(cfg).Run(context.Background(), req)
			wantClass := reviewer.InvalidOutput
			if tc.name == "missing" {
				wantClass = reviewer.NativeFailed
			}
			if reviewer.Classify(err) != wantClass {
				t.Fatalf("err=%v", err)
			}
			turns := readTurns(t, req.OutputPath)
			want := 1
			if tc.change {
				want = 2
			}
			if len(turns) != want {
				t.Fatalf("unexpected fresh fallback: %d turns", len(turns))
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("invalid session published output")
			}
		})
	}
}

func TestCodexCorrectionHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		cancel()
		return invalidSelection, session
	}}
	cfg, req := correctionFixture(t, r)
	if err := NewDispatch(cfg).Run(ctx, req); reviewer.Classify(err) != reviewer.Cancelled {
		t.Fatalf("err=%v", err)
	}
	if turns := readTurns(t, req.OutputPath); len(turns) != 1 || turns[0].Classification != "cancelled" {
		t.Fatalf("turns=%+v", turns)
	}
}

// agentTool runs one `reviewer findings` command with the session's own
// environment, as the normalization agent does inside its turn.
func agentTool(t *testing.T, spec reviewer.ProcessSpec, stdin string, args ...string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	code := RunFindingTool(args, strings.NewReader(stdin), &out, io.Discard, func(key string) string { return envValue(spec.ExtraEnv, key) })
	var response map[string]any
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatalf("findings %v: undecodable response %q", args, out.String())
	}
	if code != 0 {
		t.Fatalf("findings %v rejected: %s", args, out.String())
	}
	return response
}

// findingEntry is the agreed add stdin for one unique passage of source.
func findingEntry(t *testing.T, source, passage, comment string) string {
	t.Helper()
	start := strings.Index(source, passage)
	if start < 0 || strings.Count(source, passage) != 1 {
		t.Fatalf("test passage must occur once: %q", passage)
	}
	body, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": start, "end_index": start + len(passage), "body": passage, "comment": comment})
	return string(body)
}

var consolidationInputFile = regexp.MustCompile(`Input file: "([^"]+)"`)

func TestNormalizationAndConsolidationEachCorrectInTheirOwnSession(t *testing.T) {
	r := &correctingRunner{t: t}
	r.respond = func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		initial := spec
		if attempt > 1 {
			initial = r.calls[spec.Dir][0]
		}
		if string(initial.Stdin) == normalizationInstruction {
			if attempt == 1 {
				return "Incomplete extraction.", session
			}
			source, err := os.ReadFile(envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE"))
			if err != nil {
				t.Fatal(err)
			}
			line := strings.TrimSuffix(string(source), "\n")
			agentTool(t, spec, findingEntry(t, string(source), line, "### Reported issue\n\n"+line), "add")
			agentTool(t, spec, "", "finish")
			return "Finding tool completed.", session
		}
		if envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE") != "" || envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE") != "" {
			t.Error("Consolidate session received finding tool state")
		}
		match := consolidationInputFile.FindSubmatch(initial.Stdin)
		if match == nil {
			t.Fatal("Consolidate prompt does not name its input file")
		}
		input, err := os.ReadFile(string(match[1]))
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Findings []consolidationFinding `json:"findings"`
		}
		if err := json.Unmarshal(input, &payload); err != nil {
			t.Fatal(err)
		}
		g := Consolidation{Groups: []FindingGroup{}, Warnings: []FidelityWarning{}}
		if attempt > 1 {
			for _, f := range payload.Findings {
				g.Groups = append(g.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct concern."})
			}
		}
		body, _ := json.Marshal(g)
		if attempt > 1 {
			submitConsolidationFixture(t, spec, string(body))
		}
		return string(body), session
	}
	cfg, _ := correctionFixture(t, r)
	n := NewDispatch(cfg)
	sources := []ProviderSource{
		{Provider: "codex", Model: "a", Classification: "success", Body: []byte("Codex: the map write is not synchronized.\n")},
		{Provider: "grok", Model: "b", Classification: "success", Body: []byte("Grok: the returned error is ignored.\n")},
	}
	var calls []CallRecord
	var findings []SourceFinding
	for _, source := range sources {
		result, err := RunNormalize(context.Background(), n, PipelineWork{Agent: "codex", Model: "configured", Reasoning: "medium", WorkDir: t.TempDir()}, source)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Findings) != 1 || result.Findings[0].Text != strings.TrimSuffix(string(source.Body), "\n") || !strings.HasPrefix(result.Findings[0].Comment, "### Reported issue") {
			t.Fatalf("Normalize lost source text or comment: %+v", result.Findings)
		}
		findings = append(findings, result.Findings...)
		calls = append(calls, result.Log...)
	}
	grouped, err := RunConsolidate(context.Background(), n, PipelineWork{Agent: "codex", Model: "configured", Reasoning: "medium", WorkDir: t.TempDir(), Diff: []byte(sampleDiff)}, sources, findings)
	if err != nil {
		t.Fatal(err)
	}
	calls = append(calls, grouped.Log...)
	if grouped.Final == nil || len(grouped.Groups) != 2 || len(calls) != 3 || len(r.sessions) != 3 {
		t.Fatalf("incomplete normalization: %+v", grouped)
	}
	sessions, vendor, homes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, call := range calls {
		if len(call.Turns) != 2 {
			t.Fatalf("turns lost: %+v", call)
		}
		first, second := call.Turns[0], call.Turns[1]
		var specs []reviewer.ProcessSpec
		for dir, handle := range r.sessions {
			if handle == first.SessionID {
				specs = r.calls[dir]
				break
			}
		}
		if len(specs) != 2 {
			t.Fatalf("call %d lost dispatched prompts", i)
		}
		if !strings.HasPrefix(string(specs[0].Stdin), call.Instruction) || strings.Count(string(specs[0].Stdin), agreedDispatchGuidance) != 1 || string(specs[1].Stdin) != second.Feedback {
			t.Fatalf("call %d retained instructions/feedback differ from dispatched prompts", i)
		}
		if call.Operation == string(OpNormalize) && (string(specs[0].Stdin) != call.Instruction || call.InstructionVersion != "source-extraction.v9") {
			t.Fatalf("Normalize call %d did not retain its exact versioned prompt", i)
		}
		if call.Operation == string(OpConsolidate) && (call.InstructionVersion != "duplicate-selection.v8" || !strings.HasPrefix(string(specs[0].Stdin), call.Instruction+"\n\nInput file: ")) {
			t.Fatalf("Consolidate call %d did not retain its versioned instructions", i)
		}
		if sessions[first.SessionID] || first.SessionID != second.SessionID || vendor[first.ProviderSessionID] || first.ProviderSessionID == "" || first.ProviderSessionID != second.ProviderSessionID {
			t.Fatalf("sessions crossed extraction/grouping boundaries: %+v", call.Turns)
		}
		sessions[first.SessionID], vendor[first.ProviderSessionID] = true, true
		if first.Output == "" || second.Feedback == "" {
			t.Fatal("failed output or feedback absent from host log")
		}
		wantFeedback := agreedDispatchGuidance + "Combination is incomplete or invalid:\n"
		if i < 2 {
			wantFeedback = agreedDispatchGuidance + "Extraction is incomplete or invalid:\n"
		}
		if !strings.HasPrefix(second.Feedback, wantFeedback) {
			t.Fatalf("call %d used the wrong correction prompt: %q", i, second.Feedback)
		}
	}
	for _, specs := range r.calls {
		home := envValue(specs[0].ExtraEnv, "CODEX_HOME")
		if homes[home] {
			t.Fatal("normalization calls shared a private Codex home")
		}
		homes[home] = true
	}
}

func TestNormalizationCorrectionKeepsAcceptedEntriesInSameSession(t *testing.T) {
	const source = "First: the map write is not synchronized.\nSecond: the returned error is ignored.\n"
	var firstID string
	var feedback string
	r := &correctingRunner{t: t}
	r.respond = func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
		initial := r.calls[spec.Dir][0]
		if envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE") != envValue(initial.ExtraEnv, "MAR_FINDINGS_STATE") || envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE") != envValue(initial.ExtraEnv, "MAR_FINDINGS_SOURCE") {
			t.Error("continuation changed the finding session")
		}
		if attempt == 1 {
			response := agentTool(t, spec, findingEntry(t, source, "First: the map write is not synchronized.", "### Synchronize map writes\n\nThe map write is not synchronized."), "add")
			firstID, _ = response["id"].(string)
			return "I saved the first finding.", handle
		}
		feedback = string(spec.Stdin)
		listed := agentTool(t, spec, "", "list")
		entries, _ := listed["entries"].([]any)
		if len(entries) != 1 || entries[0].(map[string]any)["id"] != firstID {
			t.Errorf("accepted entry not retained for correction: %v", listed)
		}
		agentTool(t, spec, findingEntry(t, source, "Second: the returned error is ignored.", "### Handle the returned error\n\nThe returned error is ignored."), "add")
		agentTool(t, spec, "", "finish")
		return "Finished.", handle
	}
	cfg, req := correctionFixture(t, r)
	req.Operation = OpNormalize
	req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", source)
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].Classification != "invalid_output" || turns[0].Failure == "" || turns[0].Artifact == "" || turns[1].Artifact == "" {
		t.Fatalf("correction evidence incomplete: %+v", turns)
	}
	want := "Extraction is incomplete or invalid:\n" + turns[0].Failure + "\n\nContinue using `reviewer findings` in the same session. Accepted entries remain saved. Correct the reported problem and run `reviewer findings finish`."
	if feedback != agreedDispatchGuidance+want || turns[1].Feedback != agreedDispatchGuidance+want {
		t.Fatalf("correction prompt is not the agreed text:\n%q", feedback)
	}
	raw, err := os.ReadFile(req.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := ValidateNormalization(ProviderSource{Provider: "codex", Body: []byte(source)}, raw)
	if err != nil || len(findings) != 2 || findings[0].ID != "codex-"+firstID || findings[1].ID == findings[0].ID {
		t.Fatalf("accepted identities changed across correction: %+v %v", findings, err)
	}
	if !strings.Contains(turns[0].Artifact, firstID) || strings.Contains(turns[0].Artifact, "returned error") {
		t.Fatalf("first turn artifact is not the partial state: %s", turns[0].Artifact)
	}
}

func TestCodeFidelityRejectionCorrectsInExistingNormalizationSession(t *testing.T) {
	const original = `(?:(?:\\r)?\\n){2}`
	const mutated = `(?:(?:\r)?\n){2}`
	source := "First: the timeout is short.\nSecond: `" + original + "` mishandles separators.\n"
	var acceptedID string
	var rejectedResponse string
	r := &correctingRunner{t: t}
	r.respond = func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
		if attempt == 1 {
			acceptedID = agentTool(t, spec, findingEntry(t, source, "First: the timeout is short.", "### Timeout\n\nThe timeout is short."), "add")["id"].(string)
			start := strings.Index(source, "Second:")
			fragment := strings.TrimSpace(source[start:])
			codeStart := strings.Index(source, original)
			bad, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": start, "end_index": start + len(fragment), "body": fragment,
				"comment":      "### Separator\n\nThe regex `" + mutated + "` mishandles separators.",
				"code_sources": []CodeSource{{Start: codeStart, End: codeStart + len(original)}}})
			var out bytes.Buffer
			if RunFindingTool([]string{"add"}, bytes.NewReader(bad), &out, io.Discard, func(key string) string { return envValue(spec.ExtraEnv, key) }) == 0 {
				t.Fatal("mutated code was accepted")
			}
			rejectedResponse = out.String()
			return "The second finding needs correction.", handle
		}
		if !strings.Contains(string(spec.Stdin), "finding tool has not completed") {
			t.Fatalf("continuation did not explain incomplete Normalize: %s", spec.Stdin)
		}
		listed := agentTool(t, spec, "", "list")
		entries := listed["entries"].([]any)
		if len(entries) != 1 || entries[0].(map[string]any)["id"] != acceptedID {
			t.Fatalf("accepted entry was lost: %v", listed)
		}
		start := strings.Index(source, "Second:")
		fragment := strings.TrimSpace(source[start:])
		codeStart := strings.Index(source, original)
		good, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": start, "end_index": start + len(fragment), "body": fragment,
			"comment":      "### Separator\n\nThe regex `" + original + "` mishandles separators.",
			"code_sources": []CodeSource{{Start: codeStart, End: codeStart + len(original)}}})
		agentTool(t, spec, string(good), "add")
		agentTool(t, spec, "", "finish")
		return "Corrected.", handle
	}
	cfg, req := correctionFixture(t, r)
	req.Operation = OpNormalize
	req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", source)
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rejectedResponse, `"constraint":"code_fidelity"`) {
		t.Fatalf("CLI did not explain rejection: %s", rejectedResponse)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].SessionID == "" || turns[0].SessionID != turns[1].SessionID || turns[0].Classification != "invalid_output" || turns[1].Classification != "success" {
		t.Fatalf("correction did not retain exact session: %+v", turns)
	}
	raw, err := os.ReadFile(req.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := ValidateNormalization(ProviderSource{Provider: "codex", Body: []byte(source)}, raw)
	if err != nil || len(findings) != 2 || findings[0].ID != "codex-"+acceptedID || !strings.Contains(findings[1].Comment, original) {
		t.Fatalf("corrected output invalid: %+v %v", findings, err)
	}
}

func TestConcurrentNormalizationsKeepPrivateRuntimeAndState(t *testing.T) {
	r := &correctingRunner{t: t}
	r.respond = func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		source, err := os.ReadFile(envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE"))
		if err != nil {
			t.Error(err)
			return "", handle
		}
		line := strings.TrimSuffix(string(source), "\n")
		agentTool(t, spec, findingEntry(t, string(source), line, "### Issue\n\n"+line), "add")
		agentTool(t, spec, "", "finish")
		return "Finished.", handle
	}
	cfg, _ := correctionFixture(t, r)
	root := t.TempDir()
	sources := []string{"Reviewer A: missing lock.\n", "Reviewer B: ignored error.\n"}
	outputs := make([]string, len(sources))
	errs := make([]error, len(sources))
	var wg sync.WaitGroup
	for i, body := range sources {
		dir := filepath.Join(root, fmt.Sprint(i))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		req := Request{Agent: "codex", Operation: OpNormalize, Model: "configured", Reasoning: "medium", InputPath: writeFile(t, dir, "source.md", body), SchemaPath: writeFile(t, dir, "schema.json", normalizationSchema), OutputPath: filepath.Join(dir, "output.json")}
		outputs[i] = req.OutputPath
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = NewDispatch(cfg).Run(context.Background(), req)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(outputs[i])
		if err != nil {
			t.Fatal(err)
		}
		findings, err := ValidateNormalization(ProviderSource{Provider: "codex", Body: []byte(sources[i])}, raw)
		if err != nil || len(findings) != 1 || findings[0].Text != strings.TrimSuffix(sources[i], "\n") {
			t.Fatalf("Normalize %d crossed state: %+v %v", i, findings, err)
		}
	}
	seen := map[string]bool{}
	for dir, specs := range r.calls {
		for _, value := range []string{dir, envValue(specs[0].ExtraEnv, "HOME"), envValue(specs[0].ExtraEnv, "CODEX_HOME"), envValue(specs[0].ExtraEnv, "MAR_FINDINGS_STATE")} {
			if value == "" || seen[value] {
				t.Fatalf("concurrent Normalize results shared runtime or state: %q", value)
			}
			seen[value] = true
		}
	}
	if len(r.calls) != 2 {
		t.Fatalf("expected two private sessions, got %d", len(r.calls))
	}
}

func TestCodeFidelityCorrectionExhaustsHistoryWithoutPublishing(t *testing.T) {
	// Worst-case retained JSON expansion reaches the public history budget
	// quickly even though each individual response is below the output limit.
	const original = `(?:(?:\\r)?\\n){2}`
	const mutated = `(?:(?:\r)?\n){2}`
	source := "First: the timeout is short.\nSecond: `" + original + "` mishandles separators.\n"
	invalid := strings.Repeat("<", OutputLimitBytes-1024)
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		if attempt > 10 {
			t.Fatal("identical invalid responses bypassed history limit")
		}
		if attempt == 1 {
			agentTool(t, spec, findingEntry(t, source, "First: the timeout is short.", "### Timeout\n\nThe timeout is short."), "add")
		}
		start := strings.Index(source, "Second:")
		fragment := strings.TrimSpace(source[start:])
		codeStart := strings.Index(source, original)
		bad, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": start, "end_index": start + len(fragment), "body": fragment,
			"comment":      "### Separator\n\nThe regex `" + mutated + "` mishandles separators.",
			"code_sources": []CodeSource{{Start: codeStart, End: codeStart + len(original)}}})
		var out bytes.Buffer
		if RunFindingTool([]string{"add"}, bytes.NewReader(bad), &out, io.Discard, func(key string) string { return envValue(spec.ExtraEnv, key) }) == 0 || !strings.Contains(out.String(), `"constraint":"code_fidelity"`) {
			t.Fatalf("mutated code was not rejected: %s", out.String())
		}
		if entries := agentTool(t, spec, "", "list")["entries"].([]any); len(entries) != 1 {
			t.Fatalf("accepted entry changed after rejected code: %v", entries)
		}
		return invalid, session
	}}
	cfg, req := correctionFixture(t, r)
	req.Operation = OpNormalize
	req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", source)
	err := NewDispatch(cfg).Run(context.Background(), req)
	var typed *reviewer.Error
	if reviewer.Classify(err) != reviewer.InvalidOutput || !errors.As(err, &typed) || typed.Reason != "correction_exhausted" || strings.Contains(err.Error(), "test-conversation-") {
		t.Fatalf("err=%v", err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) < 2 {
		t.Fatal("no correction attempted")
	}
	for _, turn := range turns {
		if turn.Output != invalid || turn.Failure == "" {
			t.Fatal("exhausted turn lost")
		}
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("exhaustion published output")
	}
}

type agentRunnerFunc func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error)

func (f agentRunnerFunc) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	return f(ctx, spec)
}

func TestCodexCorrectionOriginalDeadlineExpiresDuringResume(t *testing.T) {
	// Allow real Git workspace initialization even under parallel race/build
	// load; the mock resume waits for this same original deadline to expire.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		return invalidSelection, session
	}}
	r.deadline, _ = ctx.Deadline()
	cfg, req := correctionFixture(t, agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "wait" && len(r.calls[spec.Dir]) > 1 {
			<-ctx.Done()
			return reviewer.ProcessResult{}, ctx.Err()
		}
		return r.Run(ctx, spec)
	}))
	err := NewDispatch(cfg).Run(ctx, req)
	if reviewer.Classify(err) != reviewer.TimedOut {
		t.Fatalf("err=%v", err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].Output != invalidSelection || turns[1].Classification != "timed_out" || turns[1].Feedback == "" {
		t.Fatalf("deadline history=%+v", turns)
	}
}

func TestCodexCorrectionRetainsNativeEvidenceAcrossProcesses(t *testing.T) {
	cfg, req := correctionFixture(t, nil)
	build := exec.Command("go", "build", "-o", filepath.Join(filepath.Dir(req.OutputPath), "reviewer"), "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	// Agent Layer canonicalizes the project root; MAR must compare result paths
	// against the same canonical path even with a symlinked runtime parent.
	actualRuntime := cfg.Runtime + "-actual"
	if err := os.MkdirAll(actualRuntime, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actualRuntime, cfg.Runtime); err != nil {
		t.Fatal(err)
	}
	// Offline native-process fixture: one persisted session, then an exact resume.
	script := []byte(`#!/bin/sh
if [ "${1:-}" = --version ]; then echo 'codex-cli 0.153.0'; exit; fi
resume=false
for arg do
  if [ "$arg" = resume ]; then resume=true; fi
done
prompt=$(cat)
if [ "$resume" = true ]; then
  test -f "$CODEX_HOME/session-marker" || exit 3
  case "$prompt" in *'reviewer groups'*) ;; *) exit 4 ;; esac
  printf '%s\n' '{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}' | reviewer groups add >&2
  reviewer groups finish >&2
  body='` + validSelection + `'
else
  printf 'session retained\n' > "$CODEX_HOME/session-marker"
  body='` + invalidSelection + `'
fi
printf '%s\n' '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'
escaped=$(printf '%s' "$body" | sed 's/\\/\\\\/g;s/"/\\"/g')
printf '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}\n' "$escaped"
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`)
	providerBinary := filepath.Join(filepath.Dir(req.OutputPath), "codex")
	t.Setenv("PATH", filepath.Dir(providerBinary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg.Binary = ""
	if err := os.WriteFile(providerBinary, script, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(req.OutputPath), "evidence")
	ref := &reviewer.EvidenceReference{}
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: dir, Prefix: "native", Provider: reviewer.Codex, Operation: "group", Result: ref}
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		logFixtureDispatchFailures(t, cfg.Runtime)
		t.Fatal(err)
	}
	if !ref.Complete {
		t.Fatalf("incomplete evidence: %+v", ref)
	}
	body, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index reviewer.EvidenceIndex
	if err := json.Unmarshal(body, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Invocations) != 4 || index.Invocations[0].ConversationID == "" || index.Invocations[0].ConversationID != index.Invocations[1].ConversationID || index.Invocations[1].ConversationID != index.Invocations[3].ConversationID {
		t.Fatalf("invocations=%+v", index.Invocations)
	}
	streams := map[int]map[string]string{}
	for _, chunk := range index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		if streams[chunk.Invocation] == nil {
			streams[chunk.Invocation] = map[string]string{}
		}
		streams[chunk.Invocation][chunk.Stream] += string(body)
	}
	if !strings.Contains(streams[2]["dispatch-result.md"], invalidSelection) || !strings.Contains(streams[4]["dispatch-result.md"], validSelection) || !strings.Contains(streams[3]["dispatch-prompt"], "reviewer groups") || !strings.Contains(streams[3]["invocation"], "continue") {
		t.Fatalf("native transcripts incomplete: %+v", streams)
	}
	// Agent Layer's own records bind both turns to one handle and to the
	// vendor session the provider reported, not to MAR-constructed values.
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].SessionID == "" || turns[0].SessionID != turns[1].SessionID || turns[0].SessionID == turns[0].InvocationID ||
		turns[0].ProviderSessionID != "11111111-1111-4111-8111-111111111111" || turns[1].ProviderSessionID != turns[0].ProviderSessionID || turns[0].InvocationID == turns[1].InvocationID {
		t.Fatalf("continuation identity not retained: %+v", turns)
	}
}

func TestCodexCorrectionMalformedJSONAndCredentialFailure(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       reviewer.Classification
		turns      int
	}{
		{"malformed", `{"segments":`, reviewer.Success, 2},
		{"credential", `{"segments":[],"token":"synthetic-private-token"}`, reviewer.CredentialDetected, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
				if attempt == 1 {
					return tc.body, session
				}
				return submitConsolidationFixture(t, spec, validSelection), session
			}}
			cfg, req := correctionFixture(t, r)
			cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(req.OutputPath), "evidence"), Secrets: []string{"synthetic-private-token"}}
			err := NewDispatch(cfg).Run(context.Background(), req)
			if reviewer.Classify(err) != tc.want {
				t.Fatalf("err=%v", err)
			}
			turns := readTurns(t, req.OutputPath)
			if len(turns) != tc.turns {
				t.Fatalf("turns=%d", len(turns))
			}
			if tc.want == reviewer.CredentialDetected {
				if turns[0].Output != "" || turns[0].OutputSHA256 == "" {
					t.Fatal("credential response was not safely discarded")
				}
				for dir := range r.calls {
					if _, err := os.Lstat(filepath.Join(dir, ".agent-layer/state/runs", turns[0].InvocationID, "result.md")); !os.IsNotExist(err) {
						t.Fatal("credential output remained in runtime")
					}
				}
			}
		})
	}
}

func TestNormalizationDiscardsCredentialBearingFindingArtifact(t *testing.T) {
	const secret = "synthetic-private-token"
	var statePath string
	r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		statePath = envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE")
		agentTool(t, spec, findingEntry(t, "Original issue.\n", "Original issue.", "### Original issue\n\nOriginal issue."), "add")
		agentTool(t, spec, "", "finish")
		body, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var document FindingDocument
		if err := json.Unmarshal(body, &document); err != nil {
			t.Fatal(err)
		}
		document.Selections[0].Comment = secret
		body, _ = json.Marshal(document)
		if err := os.WriteFile(statePath, body, 0600); err != nil {
			t.Fatal(err)
		}
		return "Extraction completed.", handle
	}}
	cfg, req := correctionFixture(t, r)
	req.Operation = OpNormalize
	req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "Original issue.\n")
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(req.OutputPath), "evidence"), Secrets: []string{secret}}
	if err := NewDispatch(cfg).Run(context.Background(), req); reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("artifact credential accepted: %v", err)
	}
	if _, err := os.Lstat(statePath); !os.IsNotExist(err) {
		t.Fatal("credential artifact remained on disk")
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 1 || turns[0].Artifact != "" || turns[0].ArtifactSHA256 == "" {
		t.Fatalf("unsafe or missing rejection evidence: %+v", turns)
	}
}

// submitConsolidationFixture models an agent's successful tool calls, independently
// of the diagnostic chat returned by the native-process fixture.
func submitConsolidationFixture(t *testing.T, spec reviewer.ProcessSpec, body string) string {
	t.Helper()
	var consolidation Consolidation
	if err := json.Unmarshal([]byte(body), &consolidation); err != nil {
		t.Fatal(err)
	}
	run := func(input any, args ...string) {
		t.Helper()
		payload, _ := json.Marshal(input)
		var out bytes.Buffer
		if code := RunGroupTool(args, bytes.NewReader(payload), &out, io.Discard, func(k string) string { return envValue(spec.ExtraEnv, k) }); code != 0 {
			t.Fatalf("groups %v: %s", args, out.String())
		}
	}
	for _, group := range consolidation.Groups {
		run(group, "add")
	}
	for _, warning := range consolidation.Warnings {
		run(warning, "warn")
	}
	run(nil, "finish")
	return body
}
