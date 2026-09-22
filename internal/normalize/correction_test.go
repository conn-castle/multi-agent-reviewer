package normalize

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	deadline time.Time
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
		observation.Invocation = fmt.Sprintf("11111111-1111-4111-8111-%012d", len(prior))
	}
	observation.ResultPath = filepath.Join(spec.Dir, ".agent-layer/tmp/runs", observation.Invocation, "result.md")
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
	observation.Invocation = fmt.Sprintf("11111111-1111-4111-8111-%012d", attempt)
	observation.ResultPath = filepath.Join(spec.Dir, ".agent-layer/tmp/runs", observation.Invocation, "result.md")
	if err := os.MkdirAll(filepath.Dir(observation.ResultPath), 0700); err != nil {
		return reviewer.ProcessResult{}, err
	}
	if err := os.WriteFile(observation.ResultPath, []byte(answer), 0600); err != nil {
		return reviewer.ProcessResult{}, err
	}
	record, _ := json.Marshal(map[string]any{"id": observation.Invocation, "state": "completed", "provider_launch_intent": true})
	if err := os.WriteFile(filepath.Join(filepath.Dir(observation.ResultPath), "dispatch.json"), record, 0600); err != nil {
		return reviewer.ProcessResult{}, err
	}
	for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(observation.ResultPath), name), []byte("fixture\n"), 0600); err != nil {
			return reviewer.ProcessResult{}, err
		}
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

func correctionFixture(t *testing.T, runner reviewer.Runner) (reviewer.Config, Request) {
	t.Helper()
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, auth, "auth.json", `{"auth_mode":"test"}`)
	req := Request{Operation: OpGroup, Model: "configured", Reasoning: "medium", InputPath: writeFile(t, root, "input.json", `{"findings":[],"providers":[{"Provider":"codex"}]}`), SchemaPath: writeFile(t, root, "schema.json", groupingSchema), OutputPath: filepath.Join(root, "output.json")}
	return reviewer.Config{Binary: "/bin/true", Runner: runner, AuthSource: auth, Runtime: filepath.Join(root, "runtime")}, req
}

const validSelection = `{"groups":[],"event":"COMMENT","overall_markdown":"Completed."}`
const invalidSelection = `{"groups":[],"event":"APPROVE","overall_markdown":"Completed."}`

func TestCodexCorrectsInExactSession(t *testing.T) {
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		if attempt == 1 {
			return invalidSelection, session
		}
		if !strings.Contains(string(spec.Stdin), "event must be COMMENT") {
			t.Error("feedback did not identify invalid event")
		}
		return validSelection, session
	}}
	cfg, req := correctionFixture(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r.deadline, _ = ctx.Deadline()
	if err := NewCodex(cfg).Normalize(ctx, req); err != nil {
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
				return validSelection, tc.session
			}}
			cfg, req := correctionFixture(t, r)
			err := NewCodex(cfg).Normalize(context.Background(), req)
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
	if err := NewCodex(cfg).Normalize(ctx, req); reviewer.Classify(err) != reviewer.Cancelled {
		t.Fatalf("err=%v", err)
	}
	if turns := readTurns(t, req.OutputPath); len(turns) != 1 || turns[0].Classification != "cancelled" {
		t.Fatalf("turns=%+v", turns)
	}
}

func TestPipelineCorrectsEachReviewerAndGroupingIndependently(t *testing.T) {
	r := &correctingRunner{t: t}
	r.respond = func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		initial := spec
		if attempt > 1 {
			initial = r.calls[spec.Dir][0]
		}
		if strings.HasPrefix(string(initial.Stdin), extractionInstruction) {
			if attempt == 1 {
				return "Incomplete extraction.", session
			}
			if err := saveTestFinding(envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE"), envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE")); err != nil {
				t.Fatal(err)
			}
			return "Finding tool completed.", session
		}
		input, readErr := os.ReadFile(envValue(initial.ExtraEnv, "MAR_FINDINGS_SOURCE"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		var payload struct {
			Findings []SourceFinding `json:"findings"`
		}
		if err := json.Unmarshal(input, &payload); err != nil {
			t.Fatal(err)
		}
		g := Grouping{Event: EventComment, OverallMarkdown: "", Groups: []FindingGroup{}}
		if attempt > 1 {
			for _, f := range payload.Findings {
				g.Groups = append(g.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct concern."})
			}
		}
		body, _ := json.Marshal(g)
		return string(body), session
	}
	cfg, _ := correctionFixture(t, r)
	sources := []ProviderSource{{Provider: "codex", Model: "a", Classification: "success", Body: []byte("Finding\n\nDetails\n")}, {Provider: "grok", Model: "b", Classification: "success", Body: []byte("Other finding\n\nDetails\n")}}
	input, err := ComposeModelInput(sources, []byte(hunkDiff))
	if err != nil {
		t.Fatal(err)
	}
	result, err := RunPipeline(context.Background(), NewCodex(cfg), PipelineWork{Model: "configured", Reasoning: "medium", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
	if err != nil {
		t.Fatal(err)
	}
	if result.Final == nil || len(result.Findings) != 2 || len(result.Groups) != 2 || len(result.Log) != 3 || len(r.sessions) != 3 {
		t.Fatalf("incomplete pipeline: %+v", result)
	}
	seen := map[string]bool{}
	for _, call := range result.Log {
		if len(call.Turns) != 2 {
			t.Fatalf("turns lost: %+v", call)
		}
		id := call.Turns[0].SessionID
		if seen[id] || id != call.Turns[1].SessionID {
			t.Fatal("sessions crossed reviewer/group boundaries")
		}
		seen[id] = true
		if call.Turns[0].Output == "" || call.Turns[1].Feedback == "" {
			t.Fatal("failed output or feedback absent from host log")
		}
	}
}

func TestCodexCorrectionExhaustsHistoryWithoutPublishing(t *testing.T) {
	// Worst-case retained JSON expansion reaches the public history budget
	// quickly even though each individual response is below the output limit.
	invalid := strings.Repeat("<", OutputLimitBytes-1024)
	r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		if attempt > 10 {
			t.Fatal("identical invalid responses bypassed history limit")
		}
		return invalid, session
	}}
	cfg, req := correctionFixture(t, r)
	err := NewCodex(cfg).Normalize(context.Background(), req)
	if reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "correction exhausted for session") {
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

type normalizeRunnerFunc func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error)

func (f normalizeRunnerFunc) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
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
	cfg, req := correctionFixture(t, normalizeRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "wait" && len(r.calls[spec.Dir]) > 1 {
			<-ctx.Done()
			return reviewer.ProcessResult{}, ctx.Err()
		}
		return r.Run(ctx, spec)
	}))
	err := NewCodex(cfg).Normalize(ctx, req)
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
	// Agent Layer canonicalizes the project root; MAR must compare result paths
	// against the same canonical path even with a symlinked runtime parent.
	actualRuntime := cfg.Runtime + "-actual"
	if err := os.MkdirAll(actualRuntime, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actualRuntime, cfg.Runtime); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/codex-correction.sh")
	if err != nil {
		t.Fatal(err)
	}
	providerBinary := filepath.Join(filepath.Dir(req.OutputPath), "codex")
	t.Setenv("PATH", filepath.Dir(providerBinary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg.Binary = ""
	if err := os.WriteFile(providerBinary, script, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(req.OutputPath), "evidence")
	ref := &reviewer.EvidenceReference{}
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: dir, Prefix: "native", Provider: reviewer.Codex, Operation: "extract", Result: ref}
	if err := NewCodex(cfg).Normalize(context.Background(), req); err != nil {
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
	if !strings.Contains(streams[2]["dispatch-result.md"], `"event":"APPROVE"`) || !strings.Contains(streams[4]["dispatch-result.md"], `"event":"COMMENT"`) || !strings.Contains(streams[3]["dispatch-prompt"], "event must be COMMENT") || !strings.Contains(streams[3]["invocation"], "continue") {
		t.Fatalf("native transcripts incomplete: %+v", streams)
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
				return validSelection, session
			}}
			cfg, req := correctionFixture(t, r)
			cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(req.OutputPath), "evidence"), Secrets: []string{"synthetic-private-token"}}
			err := NewCodex(cfg).Normalize(context.Background(), req)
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
					if _, err := os.Lstat(filepath.Join(dir, ".agent-layer/tmp/runs", turns[0].InvocationID, "result.md")); !os.IsNotExist(err) {
						t.Fatal("credential output remained in runtime")
					}
				}
			}
		})
	}
}

func TestExtractionDiscardsCredentialBearingFindingArtifact(t *testing.T) {
	const secret = "synthetic-private-token"
	var statePath string
	r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		statePath = envValue(spec.ExtraEnv, "MAR_FINDINGS_STATE")
		if err := saveTestFinding(envValue(spec.ExtraEnv, "MAR_FINDINGS_SOURCE"), statePath); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var document FindingDocument
		if err := json.Unmarshal(body, &document); err != nil {
			t.Fatal(err)
		}
		document.Selections[0].Reason = secret
		body, _ = json.Marshal(document)
		if err := os.WriteFile(statePath, body, 0600); err != nil {
			t.Fatal(err)
		}
		return "Extraction completed.", handle
	}}
	cfg, req := correctionFixture(t, r)
	req.Operation = OpExtract
	req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "Original issue.\n")
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(req.OutputPath), "evidence"), Secrets: []string{secret}}
	if err := NewCodex(cfg).Normalize(context.Background(), req); reviewer.Classify(err) != reviewer.CredentialDetected {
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
