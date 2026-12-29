package findings_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
)

// pr29Issue is one concern audited from native prose (testdata/pr29-audit.md),
// not copied from saved model selections. The passage runs from the first
// start anchor to the next end anchor ("" = source end), trimmed. Compound
// passages yield several issues whose passages may be identical or nested.
type pr29Issue struct {
	issue      string // concern identity shared by duplicate reports
	start, end string
	path       string
	line       int
	residual   bool
	// comment is the controlled faithful normalized comment. retain lists
	// audited conditions, qualifiers and fixes that a faithful rewrite of this
	// passage keeps; it is an expectation for these controlled comments only,
	// not a semantic oracle for live model output.
	comment string
	retain  []string
}

type pr29Source struct {
	name   string
	issues []pr29Issue
	body   string
}

func pr29Corpus(t *testing.T, run string) []pr29Source {
	t.Helper()
	var sources []pr29Source
	if run == "first" {
		sources = []pr29Source{
			{name: "codex", issues: []pr29Issue{
				{issue: "jsonata-import", start: "- [P1]", path: "/work/checkout/infrastructure/test/stack.test.ts", line: 11,
					comment: "### Use a CommonJS import for `jsonata`\n\n`jsonata` is an `export =` CommonJS module and this tsconfig enables neither `esModuleInterop` nor `allowSyntheticDefaultImports`. The default import fails `npm run build` with TS1259 (and can transpile to an undefined `.default`), so the new infrastructure tests cannot run. Use `import jsonata = require(\"jsonata\")` or enable interop.",
					retain:  []string{`import jsonata = require("jsonata")`, "enable interop"}},
			}},
			{name: "claude-medium", issues: []pr29Issue{
				{issue: "slash-commands", start: "- `internal/reviewer/antigravity.go:67`", end: "\n\n**Areas", path: "internal/reviewer/antigravity.go", line: 67,
					comment: "### Confirm re-enabling Antigravity slash commands\n\nRemoving `--disable-slash-commands` re-enables native slash-command expansion for an agent that runs with `--dangerously-skip-permissions` in the PR checkout, so PR-authored command definitions become reachable. The change is documented as intentional; this asks to confirm the threat-model decision rather than reporting an accidental regression. Plausible, low severity.",
					retain:  []string{"documented as intentional", "confirm the threat-model decision", "low severity"}},
			}},
			{name: "claude-low", issues: []pr29Issue{
				{issue: "identity-assertion", start: "/work/checkout/", end: "\n\nNothing else", path: "/work/checkout/internal/prepare/identity.go", line: 62,
					comment: "### Unchecked type assertion on the `HTTPFailure` result\n\n`githubcli.HTTPFailure(\"GET\", path, resp.StatusCode, resp.Header, nil, nil).(*githubcli.RequestError)` is an unchecked type assertion on a success-path call made with no error and no body. If `HTTPFailure` returns a nil interface, or any value other than `*RequestError`, for a success status, every successful PR resolution panics inside the Lambda instead of returning the identity. Use the comma-ok form, or read the request-ID header directly.",
					retain:  []string{"If `HTTPFailure` returns", "comma-ok"}},
			}},
			{name: "grok-medium", issues: []pr29Issue{
				// Compound: critical-path latency, and an unstated Check update
				// with tests that assert only payload/handoff/Catch.
				{issue: "reporter-latency", start: "### 1.", end: "\n### 2.",
					comment: "### Join reporting runs the full reporter before Normalize\n\n`ReportJoined` runs the full status reporter (execution history, artifact reads, GitHub Check upsert, eyes reaction) between Map completion and Normalize. Reporting has reserved concurrency 1 and a 100s timeout, so an in-flight status event can stall normalization. Catch preserves the handoff, so this is latency and extra GitHub traffic, not a skipped join. A dedicated retain path would be cheaper. Fix or explicitly accept.",
					retain:  []string{"not a skipped join", "explicitly accept"}},
				{issue: "join-check-intent", start: "### 1.", end: "\n### 2.",
					comment: "### State whether the join Check update is intended\n\nIf updating the GitHub Check at the join is intentional, say so; the tests only assert the payload, handoff and Catch.",
					retain:  []string{"If updating the GitHub Check"}},
				{issue: "slash-commands", start: "### 2.", end: "\n### 3.",
					comment: "### Antigravity slash commands conflict with the no-PR-context decision\n\nThe 2026-09-20 decision forbids supplying PR descriptions, prior findings or discussion history, including optional access, yet this commit removes `--disable-slash-commands` while keeping `--dangerously-skip-permissions`. If Antigravity slash commands can pull PR or GitHub context, that channel reopens, as PR 28 showed for Grok. Keep slash commands disabled, or document which native commands remain possible. Confirm before merge.",
					retain:  []string{"If Antigravity slash commands can", "Confirm before merge"}},
				{issue: "conflict-timing", start: "### 3.", end: "\n### 4.", path: "internal/cloudstage/admission.go", line: 53,
					comment: "### Admission conflicts record a successful `write_handoff`\n\nOn `ErrAlreadyExists` or `ErrConditionalConflict`, `step(\"verify_existing_handoff\")` completes `write_handoff` with `nil` even though `PutImmutable` failed. Idempotent reuse is correct; the timing stream is not. Complete the write phase with the conflict error, or use a distinct `handoff_already_present` name. Nit (diagnostics).",
					retain:  []string{"Idempotent reuse is correct", "Nit"}},
				{issue: "extract-attribution", start: "### 4.", end: "\n### 5.", path: "internal/normalize/findings.go", line: 202,
					comment: "### Extract call-log identity is applied only to `Log[0]`\n\nCorrection or additional extract calls stay unattributed. Set identity when each `CallRecord` is created, or copy it onto every extract record. Nit.",
					retain:  []string{"Nit"}},
				{issue: "describe-run-id", start: "### 5.", end: "\n## What looks correct",
					comment: "### `describe_execution` has an empty `run_id`\n\n`BindRun` runs after DescribeExecution, so the `describe_execution` start and completion events lack the run ID. If that span should be correlatable, bind immediately after decoding the execution input. Nit.",
					retain:  []string{"If that span should be correlatable", "Nit"}},
				{issue: "jsonata-evaluator-gap", start: "The npm JSONata", end: "\n\nI did not run", residual: true,
					comment: "### Residual: JSONata tests do not use the AWS evaluator\n\nThe npm JSONata tests are not the AWS Choice evaluator. The new `$type(...) = 'array'` conjunct is standard JSONata, and if AWS errors on `$count` of a non-array, Choice should still take Default (blocked), which fails closed.",
					retain:  []string{"should still take Default", "fails closed"}},
			}},
			{name: "grok-high", issues: []pr29Issue{
				{issue: "slash-commands", start: "### 1.", end: "\n### 2.", path: "internal/reviewer/antigravity.go",
					comment: "### Antigravity loads slash commands from the reviewed checkout\n\n`internal/reviewer/antigravity.go` drops `--disable-slash-commands` while keeping `--dangerously-skip-permissions` and running in the checkout, and the tests now require the flag to be absent. Typical agent CLIs load project slash commands from the workspace, so a PR can add command files that run unattended with permission prompts skipped; disposable containers do not prevent that first execution. Keep slash expansion disabled, or isolate command discovery from the reviewed tree (vendor built-ins only). Decide this explicitly before merge.",
					retain:  []string{"Typical agent CLIs", "vendor built-ins only"}},
				{issue: "conflict-timing", start: "### 2.", end: "\n### 3.", path: "internal/cloudstage/admission.go", line: 53,
					comment: "### Admission conflict retries are recorded as successful writes\n\n`step()` completes the previous span with `nil`, so on `ErrAlreadyExists` or `ErrConditionalConflict` the failed `write_handoff` (and the policy-result write) is recorded as success. A retry that then fails `GetVerified` looks like a successful write followed by a failed verify. Complete the write span with the actual error, or a distinct outcome, before starting verify.",
					retain:  []string{"actual error"}},
				{issue: "undefined-join", start: "### 3.", end: "\n### 4.",
					comment: "### Join report payload is not defined-safe on AWS\n\nBoth join reports pass `results: \"{% $states.input.provider_results %}\"`. AWS Step Functions JSONata raises `States.QueryEvaluationError` for a missing field, and the new tests skip non-array payload cases and use the npm engine. `provider_results` should exist after a normal Map; if it does not, argument evaluation fails before the Lambda runs and join evidence is lost. Use a defined fallback such as `$exists(...) ? $states.input.provider_results : []`. Cheap insurance.",
					retain:  []string{"should exist after a normal Map", "if it does not", "$exists"}},
				{issue: "gofmt", start: "### 4.", end: "\n## Residual", path: "internal/reviewstatus/evidence.go",
					comment: "### `internal/reviewstatus/evidence.go` is not gofmt-clean\n\nThe standard-library `time` import follows third-party imports, so `gofmt` rewrites the file and any format check fails."},
				{issue: "native-range-caveat", start: "- **Claude `/review`:**", end: "\n- **“Optional", residual: true,
					comment: "### Residual: Claude `/review` could ignore the trailing range\n\nNot blocking. Dropping the extra `reviewInstruction` sentence is consistent with native `/review` plus the range, which is still in the prompt. This matters only if vendor `/review` ignores that trailing range; the contract tests now encode the new shape.",
					retain:  []string{"Not blocking", "only if"}},
				{issue: "discussion-access", start: "- **“Optional", end: "\n- **SQLSTATE", residual: true,
					comment: "### Residual: native tools can still fetch PR discussion\n\nNot blocking. MAR no longer supplies PR narrative, but nothing stops a native tool from fetching discussion itself. If \"including optional access\" in the decision means a hard isolation guarantee, that is not implemented here.",
					retain:  []string{"Not blocking", "If \"including optional access\""}},
				{issue: "sqlstate-test", start: "- **SQLSTATE", end: "\n- **Extraction replay", residual: true,
					comment: "### Residual: SQLSTATE is untested through the production wrap path\n\nNot blocking. Telemetry reads `SQLState()` through the unwrap chain (`*finalize.Error` → `*postgres.dbError` → `*pgconn.PgError`), but `dbError` does not implement `SQLState()` and the tests use a fake type. Add one test through `failCause` and `databaseError`.",
					retain:  []string{"Not blocking", "failCause"}},
			}},
		}
	} else {
		sources = []pr29Source{
			{name: "codex"},
			{name: "antigravity", issues: []pr29Issue{
				{issue: "transition-helper", start: "* **DRY Step", end: "\n---",
					comment: "### Optional helper for conditional phase transitions\n\nThe three-line phase close, operation assignment, and telemetry start block is duplicated in both conflict branches. It is clean and readable as-is; if more stages need conditional failure transitions, a helper could standardize them. Minor suggestion.",
					retain:  []string{"clean and readable as-is", "if more stages"}},
			}},
			// Claude medium explicitly declines to file its alarm observation.
			{name: "claude-medium"},
			{name: "claude-low", issues: []pr29Issue{
				{issue: "transition-helper", start: "`/work/checkout/", end: "\n\nNo correctness", path: "/work/checkout/internal/cloudstage/admission.go", line: 172,
					comment: "### Extract the duplicated phase-transition sequence\n\nThe \"close the previous phase with `err`, then start the next\" sequence is duplicated verbatim at lines 172-174 and 193-195 and is just `step()` plus an error argument. A small `stepAfter(err, name)` helper next to `step` would remove the copy and keep the two call sites from drifting.",
					retain:  []string{"stepAfter(err, name)"}},
			}},
			{name: "grok-medium", issues: []pr29Issue{
				{issue: "transition-helper", start: "**`step()` can", end: "\n\n**Skip-path",
					comment: "### `step()` can reintroduce the bug\n\nBoth conflict sites inline the same three lines because `step` cannot carry a previous error. An `advance(name, prev error)` helper, with `step` as `advance(name, nil)`, would make the next conflict path harder to get wrong. Nit.",
					retain:  []string{"advance(name, prev error)", "Nit"}},
				// Compound: missing handoff assertions on the retry, and a
				// nested missing mismatched-preparation.json case.
				{issue: "skip-retry-assertions", start: "**Skip-path", end: "\n\n**`assertAdmissionPhase`",
					comment: "### Skip-path retry does not assert the handoff phases\n\n`TestAdmissionSkipsAreDurableAndCannotPrepare` asserts policy reuse on the second call, but not the handoff write and verify on that same retry. Behavior matches the handoff path; only the assertions are uneven. Nit.",
					retain:  []string{"only the assertions are uneven", "Nit"}},
				{issue: "skip-mismatch-case", start: "there is still no mismatched", end: " Behavior is the same",
					comment: "### No mismatched `preparation.json` case\n\nThe skip path still has no test where the retained `preparation.json` does not match. Nit.",
					retain:  []string{"Nit"}},
				{issue: "assertion-specificity", start: "**`assertAdmissionPhase`", end: "\n\nOut of scope",
					comment: "### `assertAdmissionPhase` is looser than the older admission log test\n\nIt unmarshals every line and checks only name and outcome. That is fine here, but requiring `msg == \"stage_timing\"` and a non-nil `duration_ms` would match `TestAdmissionLogsInFlightDependencyAndCorrelatedResult`. Nit.",
					retain:  []string{"fine here", "Nit"}},
				{issue: "reporting-head", start: "Out of scope", end: "\n\nNo functional",
					comment: "### Out of scope: `writeReportingHead` records conflicts as success\n\nOutside this diff, `writeReportingHead` still swallows a matching conflict and records the `write_reporting_head` phase as success. It is the same class of diagnostic gap in a different helper.",
					retain:  []string{"Outside this diff"}},
			}},
			{name: "grok-high", issues: []pr29Issue{
				{issue: "first-write-coverage", start: "1. A successful", end: "\n2. Failed", residual: true,
					comment: "### Residual: a successful first write is unasserted\n\nNot blocking. These tests cover only the conflict branch, which is enough for this bug.",
					retain:  []string{"Not blocking", "enough for this bug"}},
				{issue: "alert-classification", start: "2. Failed", end: "\n\nNo behavior", residual: true,
					comment: "### Residual: failed write events cannot tell conflict types apart\n\nNot blocking. Failed write events show `outcome: \"failed\"` with a weak `error_type`, and because S3 replaces the API error with a sentinel, `error_code` cannot distinguish `AlreadyExists` from `ConditionalRequestConflict`. Pair the failed write with the following verify event; do not alert on `write_handoff` failed alone.",
					retain:  []string{"Not blocking", "do not alert on `write_handoff` failed alone"}},
			}},
		}
	}
	for i := range sources {
		b, err := os.ReadFile("testdata/pr29-" + run + "-" + sources[i].name + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		sources[i].body = string(b)
	}
	return sources
}

// span returns the trimmed audited byte range of an issue.
func (s pr29Source) span(i pr29Issue) (int, int) {
	start := strings.Index(s.body, i.start)
	if start < 0 {
		panic("missing audited start: " + i.start)
	}
	end := len(s.body)
	if i.end != "" {
		n := strings.Index(s.body[start:], i.end)
		if n < 0 {
			panic("missing audited end: " + i.end)
		}
		end = start + n
	}
	for end > start && strings.ContainsRune(" \t\r\n", rune(s.body[end-1])) {
		end--
	}
	return start, end
}

func (s pr29Source) passage(i pr29Issue) string {
	start, end := s.span(i)
	return s.body[start:end]
}

func (s pr29Source) providerSource(run string) findings.ProviderSource {
	return findings.ProviderSource{Provider: strings.Split(s.name, "-")[0], ReviewerID: s.name, Model: "retained", Attempt: "pr29-" + run, Classification: "success", Body: []byte(s.body)}
}

// pr29Agent stands in for the external model only. Normalization submits the
// audited entries to the real finding CLI as stdin JSON; consolidation returns the
// audited duplicate sets as a selection-only document.
type pr29Agent struct {
	sources []pr29Source
	// skip drops audited issues from normalization; their text becomes context.
	skip func(pr29Issue) bool
	// comments replaces the controlled comment for "reviewer/issue".
	comments map[string]string
	// primary selects a representative reviewer per issue; default first.
	primary  map[string]string
	warnings func(byIssue map[string]string) []findings.FidelityWarning
	badGroup bool
}

func (a pr29Agent) comment(s pr29Source, i pr29Issue) string {
	if c, ok := a.comments[s.name+"/"+i.issue]; ok {
		return c
	}
	return i.comment
}

func (a pr29Agent) Run(_ context.Context, req findings.Request) error {
	body, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	if req.Operation == findings.OpNormalize {
		for _, s := range a.sources {
			if s.body == string(body) {
				return a.extract(s, req)
			}
		}
		return fmt.Errorf("unknown source")
	}
	var input struct {
		Findings []struct{ ID, Source, Comment string }
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return err
	}
	consolidation := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
	at := map[string]int{}
	ids := map[string]string{}
	for _, f := range input.Findings {
		issue, reviewer := a.identify(f.Source, f.Comment)
		if issue == "" {
			return fmt.Errorf("finding %s matches no audited issue", f.ID)
		}
		ids[reviewer+"/"+issue] = f.ID
		i, ok := at[issue]
		if !ok {
			i = len(consolidation.Groups)
			at[issue] = i
			consolidation.Groups = append(consolidation.Groups, findings.FindingGroup{Representative: f.ID, Rationale: "Same independently audited concern: " + issue})
		}
		consolidation.Groups[i].Members = append(consolidation.Groups[i].Members, f.ID)
		if a.primary[issue] == reviewer {
			consolidation.Groups[i].Representative = f.ID
		}
	}
	if a.warnings != nil {
		consolidation.Warnings = a.warnings(ids)
	}
	if a.badGroup {
		consolidation.Groups = consolidation.Groups[1:]
	}
	out, err := json.Marshal(consolidation)
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, out, 0600)
}

// identify maps a consolidation input finding back to its audited issue by
// original review and normalized comment, which are unique per audited issue.
func (a pr29Agent) identify(source, comment string) (string, string) {
	for _, s := range a.sources {
		if s.body != source {
			continue
		}
		for _, i := range s.issues {
			if a.comment(s, i) == comment {
				return i.issue, s.name
			}
		}
	}
	return "", ""
}

func (a pr29Agent) extract(s pr29Source, req findings.Request) error {
	env := func(k string) string {
		switch k {
		case "MAR_FINDINGS_SOURCE":
			return req.InputPath
		case "MAR_FINDINGS_STATE":
			return req.OutputPath
		}
		return ""
	}
	tool := func(stdin any, args ...string) error {
		var in bytes.Buffer
		if stdin != nil {
			if err := json.NewEncoder(&in).Encode(stdin); err != nil {
				return err
			}
		}
		var out bytes.Buffer
		if findings.RunFindingTool(args, &in, &out, &out, env) != 0 {
			return fmt.Errorf("findings %v: %s", args, out.String())
		}
		return nil
	}
	covered := make([]bool, len(s.body))
	for _, i := range s.issues {
		if a.skip != nil && a.skip(i) {
			continue
		}
		start, end := s.span(i)
		entry := map[string]any{"kind": "finding", "start_index": start, "end_index": end, "body": s.body[start:end], "comment": a.comment(s, i)}
		// The retained PR29 comments use inline code copied from each native
		// passage. Supply its source byte ranges under the current contract.
		var codeSources []findings.CodeSource
		for _, match := range regexp.MustCompile("`([^`\\n]+)`").FindAllStringSubmatch(entry["comment"].(string), -1) {
			at := strings.Index(s.body[start:end], "`"+match[1]+"`")
			if at >= 0 {
				at++ // content inside the complete native code span
			} else {
				at = strings.Index(s.body[start:end], match[1])
			}
			if at < 0 {
				return fmt.Errorf("PR29 fixture code %q is absent from selected source", match[1])
			}
			codeSources = append(codeSources, findings.CodeSource{Start: start + at, End: start + at + len(match[1])})
		}
		if len(codeSources) > 0 {
			entry["code_sources"] = codeSources
		}
		if i.path != "" {
			entry["path"] = i.path
		}
		if i.line > 0 {
			entry["line"] = i.line
		}
		if err := tool(entry, "add"); err != nil {
			return err
		}
		for b := start; b < end; b++ {
			covered[b] = true
		}
	}
	for b := 0; b < len(s.body); {
		if covered[b] {
			b++
			continue
		}
		e := b
		for e < len(s.body) && !covered[e] {
			e++
		}
		if strings.TrimSpace(s.body[b:e]) != "" {
			if err := tool(map[string]any{"kind": "context", "start_index": b, "end_index": e, "body": s.body[b:e], "reason": "Overview, positive checks, disclosures or repeated assessment."}, "add"); err != nil {
				return err
			}
		}
		b = e
	}
	return tool(nil, "finish")
}

// pr29Pipeline runs one private normalization per successful source, then one
// consolidation over every source, through the exported stage boundaries.
func pr29Pipeline(t *testing.T, run string, corpus []pr29Source, agent pr29Agent, diff []byte) ([]findings.ProviderSource, []findings.SourceFinding, findings.PipelineResult, error) {
	t.Helper()
	schemas, err := findings.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	work := func() findings.PipelineWork {
		return findings.PipelineWork{Agent: "codex", Model: "controlled", Reasoning: "high", WorkDir: t.TempDir(), Diff: diff, Schemas: schemas}
	}
	var sources []findings.ProviderSource
	var sourceFindings []findings.SourceFinding
	for _, s := range corpus {
		source := s.providerSource(run)
		sources = append(sources, source)
		extracted, err := findings.RunNormalize(context.Background(), agent, work(), source)
		if err != nil {
			t.Fatalf("normalize %s: %v", s.name, err)
		}
		sourceFindings = append(sourceFindings, extracted.Findings...)
	}
	result, err := findings.RunConsolidate(context.Background(), agent, work(), sources, sourceFindings)
	return sources, sourceFindings, result, err
}

func pr29Diff(path string, line int) []byte {
	return []byte(fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -%d +%d @@\n-old\n+new\n", path, path, path, path, line, line))
}

func TestPR29AuditedNormalizationAndConsolidation(t *testing.T) {
	for _, run := range []string{"first", "followup"} {
		for _, mode := range []string{"complete", "omitted-group", "misclassified-residuals", "merged-compound"} {
			if run == "followup" && mode == "merged-compound" {
				continue
			}
			t.Run(run+"/"+mode, func(t *testing.T) {
				corpus := pr29Corpus(t, run)
				// A small explicit diff places one real native location in each
				// run; everything else must remain general, without invented locations.
				path, line, primary := "infrastructure/test/stack.test.ts", 11, map[string]string{"slash-commands": "grok-high", "conflict-timing": "grok-medium"}
				if run == "followup" {
					path, line, primary = "internal/cloudstage/admission.go", 172, map[string]string{"transition-helper": "claude-low"}
				}
				agent := pr29Agent{sources: corpus, primary: primary, badGroup: mode == "omitted-group"}
				switch mode {
				case "misclassified-residuals":
					agent.skip = func(i pr29Issue) bool { return i.residual }
				case "merged-compound":
					agent.skip = func(i pr29Issue) bool { return i.issue == "join-check-intent" }
				}
				_, sourceFindings, result, err := pr29Pipeline(t, run, corpus, agent, pr29Diff(path, line))
				if mode == "omitted-group" {
					if err == nil || result.Final != nil {
						t.Fatal("omitted findings reached publication")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if mode != "complete" {
					// Byte coverage accepted the lost concerns: accounting for all
					// source text cannot prove semantic classification. The
					// independently audited inventory must catch it.
					if err := agent.checkInventory(sourceFindings); err == nil {
						t.Fatal("audit accepted lost concerns")
					}
					return
				}
				if err := agent.checkInventory(sourceFindings); err != nil {
					t.Fatal(err)
				}
				if bad := agent.unfaithful(sourceFindings); len(bad) != 0 {
					t.Fatalf("controlled comments lost audited qualifiers: %v", bad)
				}
				wantFindings, wantGroups := 17, 14
				if run == "followup" {
					wantFindings, wantGroups = 9, 7
				}
				if len(result.Findings) != wantFindings || len(result.Groups) != wantGroups || len(result.Warnings) != 0 {
					t.Fatalf("findings=%d groups=%d warnings=%d", len(result.Findings), len(result.Groups), len(result.Warnings))
				}
				review := result.Final.Review
				if review.Event != findings.EventComment {
					t.Fatal("review must be advisory")
				}
				wantLead := fmt.Sprintf("%d of %d reviewers completed. %d findings consolidated into %d comments (1 inline, %d general).", len(corpus), len(corpus), wantFindings, wantGroups, wantGroups-1)
				if !strings.HasPrefix(review.OverallMarkdown, wantLead+"\n\n") {
					t.Fatalf("host summary: %.200s", review.OverallMarkdown)
				}
				payload, err := publish.RenderAttempt("pr29"+run, strings.Repeat("a", 40), findings.Attribution{}, review)
				if err != nil {
					t.Fatal(err)
				}
				if len(payload.Comments) != 1 || payload.Comments[0].Path != path || payload.Comments[0].Line != line || payload.Comments[0].Side != "RIGHT" {
					t.Fatalf("want one inline comment at %s:%d, got %+v", path, line, payload.Comments)
				}
				pr29CheckPublication(t, payload, result)
				// Reviewer instances of one provider keep separate attribution.
				if run == "first" && (!strings.Contains(payload.Body, "**Grok · retained · grok-high (primary)** — Also found by Claude · retained · claude-medium, Grok · retained · grok-medium") ||
					!strings.Contains(payload.Body, "**Grok · retained · grok-medium (primary)** — Also found by Grok · retained · grok-high")) {
					t.Fatal("lost reviewer-instance attribution")
				}
			})
		}
	}
}

// pr29CheckPublication requires every group to publish exactly its selected
// normalized comment, unchanged, with reviewer attribution; unselected
// comments are never published.
func pr29CheckPublication(t *testing.T, payload publish.ReviewRequest, result findings.PipelineResult) {
	t.Helper()
	all := payload.Body
	for _, c := range payload.Comments {
		all += "\n" + c.Body
	}
	byID := map[string]findings.SourceFinding{}
	for _, f := range result.Findings {
		byID[f.ID] = f
	}
	for _, g := range result.Groups {
		primary := byID[g.Representative]
		if strings.Count(all, primary.Comment) != 1 || !strings.Contains(all, "**"+primary.ReviewerDisplay+" (primary)**") {
			t.Fatalf("selected comment %s not published exactly once with attribution", primary.ID)
		}
		for _, id := range g.Members {
			if id != g.Representative && strings.Contains(all, byID[id].Comment) {
				t.Fatalf("unselected duplicate %s was published", id)
			}
		}
	}
}

// checkInventory requires exactly one finding per audited issue, carrying the
// audited source bytes, reviewer-instance provenance, location and the agent's
// normalized comment, and no unaudited findings.
func (a pr29Agent) checkInventory(actual []findings.SourceFinding) error {
	want := 0
	ids := map[string]bool{}
	for _, f := range actual {
		ids[f.ID] = true
	}
	if len(ids) != len(actual) {
		return fmt.Errorf("finding IDs are not unique")
	}
	for _, s := range a.sources {
		provider := strings.Split(s.name, "-")[0]
		label := map[string]string{"codex": "Codex", "claude": "Claude", "grok": "Grok", "antigravity": "Antigravity"}[provider] + " · retained"
		if s.name != provider {
			label += " · " + s.name
		}
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(s.body)))
		for _, issue := range s.issues {
			want++
			start, end := s.span(issue)
			matches := 0
			for _, f := range actual {
				if f.ReviewerID == s.name && f.Provider == provider && f.ReviewerDisplay == label && f.SourceSHA256 == sum &&
					f.Start == start && f.End == end && f.Text == s.body[start:end] && f.Comment == a.comment(s, issue) && f.Path == issue.path && f.Line == issue.line {
					matches++
				}
			}
			if matches != 1 {
				return fmt.Errorf("%s: expected exactly one complete %s, got %d", s.name, issue.issue, matches)
			}
		}
	}
	if len(actual) != want {
		return fmt.Errorf("expected %d findings, got %d", want, len(actual))
	}
	return nil
}

// unfaithful lists findings whose normalized comment drops an audited
// condition, qualifier or fix. It checks controlled comments against
// hand-audited expectations; it is not a generic semantic validator.
func (a pr29Agent) unfaithful(actual []findings.SourceFinding) []string {
	var bad []string
	for _, f := range actual {
		var original string
		for _, s := range a.sources {
			if s.name == f.ReviewerID {
				original = s.body
			}
		}
		issue, reviewer := a.identify(original, f.Comment)
		for _, s := range a.sources {
			for _, i := range s.issues {
				if s.name != reviewer || i.issue != issue {
					continue
				}
				for _, phrase := range i.retain {
					if !strings.Contains(f.Comment, phrase) {
						bad = append(bad, f.ID)
						break
					}
				}
			}
		}
	}
	return bad
}
