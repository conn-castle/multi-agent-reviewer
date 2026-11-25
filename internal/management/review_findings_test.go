package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type publishedRun struct {
	record postgres.Record
	store  *memoryArtifacts
}

func (p publishedRun) put(t *testing.T, run, path string, body []byte) (int64, string) {
	t.Helper()
	key, err := artifacts.RunKey(run, path)
	if err != nil {
		t.Fatal(err)
	}
	if p.store.objects == nil {
		p.store.objects = map[string][]byte{}
	}
	p.store.objects[key] = body
	return artifacts.HashBytes(body)
}

// publishRun stores the immutable artifacts a finalized run leaves: run
// manifest, consolidation manifest, canonical published review and, unless
// withoutAttribution, its consolidation call log. Empty groups is a run whose
// normalization results found nothing, so consolidation made no model call.
func publishRun(t *testing.T, store *memoryArtifacts, run string, prepared time.Time, review findings.Review, groups string, withoutAttribution bool, capture ...reviewer.EvidenceReference) postgres.Record {
	t.Helper()
	p := publishedRun{store: store}
	hash := func(seed string) string { return strings.Repeat(seed, 64) }
	manifest, _ := json.Marshal(prepare.Manifest{
		SelectedReviewers: []string{reviewer.Codex, reviewer.Claude}, SchemaVersion: prepare.RunManifestSchema, RunID: run,
		Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 42}, PullRequest: 7,
		BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		PreparedAt: prepared.Format(time.RFC3339), Artifacts: []prepare.Artifact{{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: hash("c")}, {Path: "diff.patch", SizeBytes: 1, SHA256: hash("d")}},
	})
	runSize, runSum := p.put(t, run, "run-manifest.json", manifest)
	canonical, err := findings.Canonicalize(mustJSON(t, review))
	if err != nil {
		t.Fatal(err)
	}
	attempt := "normattempt" + run[:5]
	outSize, outSum := p.put(t, run, manifests.ConsolidationOutputPath(attempt), canonical.Canonical)
	input := `{"findings":[{"id":"codex-entry-1","source":"The session survives revocation.","comment":"Expire revoked sessions."},{"id":"claude-entry-1","source":"Revoked administrators keep their session.","comment":"Recheck access for existing sessions."},{"id":"claude-entry-2","source":"The logout button is unlabeled.","comment":"Label the logout button."}]}`
	_, outputSum := artifacts.HashBytes([]byte(groups))
	_, inputSum := artifacts.HashBytes([]byte(input))
	call := findings.CallRecord{Operation: string(findings.OpConsolidate), Classification: "success", Input: input, InputSHA256: inputSum, Output: groups, OutputSHA256: outputSum}
	if len(capture) != 0 {
		call.ExecutionEvidence = &capture[0]
	}
	calls, _ := json.Marshal([]findings.CallRecord{call})
	if groups == "" {
		outputSum, calls = "", []byte("[]")
	}
	logSize, logSum := int64(len(calls)), ""
	if withoutAttribution {
		_, logSum = artifacts.HashBytes(calls)
	} else {
		logSize, logSum = p.put(t, run, manifests.ConsolidationCallLogPath(attempt), calls)
	}
	linked := manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: runSize, SHA256: runSum}
	norm, _ := json.Marshal(manifests.ConsolidationAttempt{
		Agent: reviewer.Codex, SchemaVersion: manifests.ConsolidationAttemptSchema, RunID: run, ConsolidationAttemptID: attempt,
		Input: &manifests.ConsolidationInput{RunManifest: linked, Diff: manifests.LinkedObject{Path: "diff.patch", SizeBytes: 1, SHA256: hash("d")}, Providers: []manifests.ConsolidationProviderInput{
			{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001", AttemptManifest: manifests.LinkedObject{Path: manifests.ProviderAttemptPath(reviewer.Codex, "codexattempt0001"), SizeBytes: 1, SHA256: hash("e")}},
		}},
		Model: "gpt-5", Reasoning: "low", Outcome: "success", Classification: "success",
		StartedAt: prepared.Format(time.RFC3339), CompletedAt: prepared.Add(time.Minute).Format(time.RFC3339), ElapsedMS: 60000,
		RawModelOutputSHA256: outputSum,
		Instruction:          &manifests.VersionedObject{Path: "instruction", SizeBytes: 1, SHA256: hash("f"), Version: findings.ConsolidationInstructionVersion},
		OutputSchema:         &manifests.VersionedObject{Path: findings.SchemaObjectName, SizeBytes: 1, SHA256: hash("f"), Version: findings.SchemaVersion},
		ConsolidatedOutput:   &manifests.RetainedObject{Path: findings.OutputFileName, SizeBytes: outSize, SHA256: outSum},
		CallLog:              &manifests.RetainedObject{Path: findings.CallLogFileName, SizeBytes: logSize, SHA256: logSum},
		Warnings:             &manifests.RetainedObject{Path: manifests.ConsolidationWarningsName, SizeBytes: 2, SHA256: hash("f")},
	})
	normSize, normSum := p.put(t, run, manifests.ConsolidationAttemptPath(attempt), norm)
	if _, err := manifests.DecodeConsolidationAttempt(norm); err != nil {
		t.Fatalf("fixture normalization manifest is invalid: %v", err)
	}
	return postgres.Record{
		Run: postgres.RunRow{RunID: run, RepositoryOwner: "acme", RepositoryName: "widget", RepositoryID: 42, PullRequest: 7, PreparedAt: prepared, PublishCompletedAt: prepared.Add(2 * time.Minute),
			RunManifestPath: "run-manifest.json", RunManifestSize: runSize, RunManifestSHA256: runSum, ConsolidationAttemptID: attempt, ConsolidationOutcome: "success", GitHubReviewURL: "https://github.com/acme/widget/pull/7#pullrequestreview-1"},
		Attempts: []postgres.AttemptRow{{RunID: run, Scope: "normalization", Stage: "normalization", AttemptID: attempt, Outcome: "success", Classification: "success", Model: "gpt-5", Reasoning: "low", ManifestPath: manifests.ConsolidationAttemptPath(attempt), ManifestSize: normSize, ManifestSHA256: normSum}},
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

const twoGroups = `{"groups":[{"members":["codex-entry-1","claude-entry-1"],"representative":"codex-entry-1","rationale":"Same session-revocation defect"},{"members":["claude-entry-2"],"representative":"claude-entry-2","rationale":"Distinct"}],"warnings":[]}`

var publishedReview = findings.Review{OverallMarkdown: "Two issues need attention.", Event: findings.EventComment, InlineComments: []findings.InlineComment{
	{Body: "**Session**\n\nExpire revoked sessions.", Path: "auth.go", Line: 3, Side: "RIGHT"},
	{Body: "**Logout**\n\nLabel the logout button.", Path: "page.html", Line: 9, Side: "RIGHT"},
	{Body: "**Extra**\n\nAn unattributed inline note.", Path: "page.html", Line: 12, Side: "RIGHT"},
}}

// generalOnlyReview has the renderer's general-finding shape
// (internal/findings/findings.go renderGroups): both findings are in the
// summary and none is an inline comment.
var generalOnlyReview = findings.Review{Event: findings.EventComment, InlineComments: []findings.InlineComment{}, OverallMarkdown: "2 of 2 reviewers completed. 3 findings consolidated into 2 comments (0 inline, 2 general)." +
	"\n\n**Codex · gpt-5 (primary)** — Also found by Claude · sonnet\n\nExpire revoked sessions.\n\nMAR placement: general finding; no source path was supplied." +
	"\n\n**Claude · sonnet (primary)**\n\nLabel the logout button.\n\nMAR placement: general finding; no source path was supplied."}

type listPage struct {
	Reviews          []reviewSummary `json:"reviews"`
	Message          string          `json:"message"`
	ActiveIncomplete bool            `json:"activeIncomplete"`
	NextCursor       string          `json:"nextCursor"`
}

func findingsFixture(t *testing.T) (*fixture, *historyFixture, *reviewCloud, *memoryArtifacts, func(string) (int, listPage), func(string) (int, reviewDetail)) {
	f, history, cloud, _, cookie, _ := reviewsFixture(t)
	store := &memoryArtifacts{}
	f.h.Reviews.Artifacts = store
	list := func(query string) (int, listPage) {
		response := f.request("GET", "/api/workspace/reviews?"+query, nil, cookie)
		var page listPage
		_ = json.Unmarshal(response.Body.Bytes(), &page)
		return response.Code, page
	}
	detail := func(id string) (int, reviewDetail) {
		response := f.request("GET", "/api/workspace/reviews/"+id, nil, cookie)
		var value reviewDetail
		_ = json.Unmarshal(response.Body.Bytes(), &value)
		return response.Code, value
	}
	return f, history, cloud, store, list, detail
}

// A finding takes a location only from the inline comment that publishes its
// prose in the renderer's shape, including a location correction for that
// comment. A general finding's prose quoted inside another comment does not.
func TestReviewDetailLocatesFindingsOnlyFromTheirOwnInlineComment(t *testing.T) {
	f, history, _, store, _, detail := findingsFixture(t)
	general := "2 findings.\n\n**Claude · sonnet (primary)**\n\nLabel the logout button.\n\nMAR placement: general finding; no source path was supplied."
	session := findings.InlineComment{Body: "**Codex · gpt-5 (primary)** — Also found by Claude · sonnet\n\nExpire revoked sessions.", Path: "auth.go", Line: 3, Side: "RIGHT"}
	corrected := publishRun(t, store, "aaaaaaaaaaaaaaaa", f.now.Add(-time.Hour), findings.Review{Event: findings.EventComment, OverallMarkdown: "2 findings.", InlineComments: []findings.InlineComment{
		session,
		{Body: "**Claude · sonnet (primary)**\n\nLabel the logout button.\n\nMAR location correction: `page.html:9` (RIGHT), verified against the reviewed diff. original source location is in reviewed diff.", Path: "page.html", Line: 9, Side: "RIGHT"},
	}}, twoGroups, false)
	embedded := publishRun(t, store, "bbbbbbbbbbbbbbbb", f.now.Add(-2*time.Hour), findings.Review{Event: findings.EventComment, InlineComments: []findings.InlineComment{
		session,
		{Body: "**Extra (primary)**\n\nThe header layout shifts.\n\nLabel the logout button.", Path: "page.html", Line: 12, Side: "RIGHT"},
	}, OverallMarkdown: general}, twoGroups, false)
	misplaced := publishRun(t, store, "cccccccccccccccc", f.now.Add(-3*time.Hour), findings.Review{Event: findings.EventComment, InlineComments: []findings.InlineComment{
		session,
		{Body: "**Extra (primary)**\n\nLabel the logout button.\n\nMAR location correction: `page.html:20` (RIGHT), verified against the reviewed diff. a correction naming another line.", Path: "page.html", Line: 14, Side: "RIGHT"},
	}, OverallMarkdown: general}, twoGroups, false)
	for _, tc := range []struct {
		record postgres.Record
		file   string
		line   int
		name   string
	}{
		{corrected, "page.html", 9, "corrected location"},
		{embedded, "", 0, "general finding quoted in another comment"},
		{misplaced, "", 0, "correction naming another position"},
	} {
		history.records = []postgres.Record{tc.record}
		code, value := detail(tc.record.Run.RunID)
		if code != 200 || len(value.Findings) != 3 {
			t.Fatalf("%s detail: %d %+v", tc.name, code, value.Findings)
		}
		if value.Findings[1].File != "auth.go" || value.Findings[1].Line != 3 {
			t.Fatalf("%s: ordinary inline location lost: %+v", tc.name, value.Findings[1])
		}
		if value.Findings[2].File != tc.file || value.Findings[2].Line != tc.line {
			t.Fatalf("%s: location %s:%d, want %q:%d", tc.name, value.Findings[2].File, value.Findings[2].Line, tc.file, tc.line)
		}
	}
}

func TestReviewDetailAttributesConsolidationWithEitherCaptureLayout(t *testing.T) {
	task := base64.RawURLEncoding.EncodeToString([]byte("arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"))
	for _, path := range []string{"evidence/call-01/index.json", "evidence/agent-output/0/" + task + "/"} {
		t.Run(path, func(t *testing.T) {
			f, history, _, store, _, detail := findingsFixture(t)
			const run = "aaaaaaaaaaaaaaaa"
			ref := reviewer.EvidenceReference{
				Path: "runs/" + run + "/normalization/normattemptaaaaa/" + path,
				Gap:  "terminal capture unavailable",
			}
			history.records = []postgres.Record{publishRun(t, store, run, f.now, publishedReview, twoGroups, false, ref)}
			code, result := detail(run)
			if code != 200 || result.Review.Findings == nil || *result.Review.Findings != 2 ||
				len(result.Findings) != 3 || len(result.Findings[1].Sources) != 2 {
				t.Fatalf("status = %d, detail = %+v", code, result)
			}
		})
	}
}

func TestCompletedReviewCountsMatchDetailAndKeepPublishedSummary(t *testing.T) {
	f, history, _, store, list, detail := findingsFixture(t)
	grouped := publishRun(t, store, "aaaaaaaaaaaaaaaa", f.now.Add(-time.Hour), publishedReview, twoGroups, false)
	clean := publishRun(t, store, "bbbbbbbbbbbbbbbb", f.now.Add(-2*time.Hour), findings.Review{OverallMarkdown: "No issues found.", Event: findings.EventComment}, "", false)
	fallback := publishRun(t, store, "cccccccccccccccc", f.now.Add(-3*time.Hour), publishedReview, twoGroups, true)
	unpublished := postgres.Record{Run: postgres.RunRow{RunID: "dddddddddddddddd", RepositoryOwner: "acme", RepositoryName: "widget", RepositoryID: 42, PullRequest: 7, PreparedAt: f.now.Add(-4 * time.Hour)}}
	// General findings live only in the summary. With consolidation evidence the
	// total is verified; without it (a legacy run) zero inline comments must
	// not be reported as zero findings.
	general := publishRun(t, store, "eeeeeeeeeeeeeeee", f.now.Add(-5*time.Hour), generalOnlyReview, twoGroups, false)
	legacyGeneral := publishRun(t, store, "ffffffffffffffff", f.now.Add(-6*time.Hour), generalOnlyReview, twoGroups, true)
	all := []postgres.Record{grouped, clean, fallback, unpublished, general, legacyGeneral}
	history.records = all
	code, page := list("period=all")
	if code != 200 || len(page.Reviews) != 6 {
		t.Fatalf("list: %d %+v", code, page)
	}
	if !strings.Contains(page.Message, "2 published reviews have no verified consolidation evidence") {
		t.Fatalf("unavailable counts were not explained: %q", page.Message)
	}
	want := map[string]*int{grouped.Run.RunID: aws.Int(2), clean.Run.RunID: aws.Int(0), fallback.Run.RunID: nil, unpublished.Run.RunID: nil, general.Run.RunID: aws.Int(2), legacyGeneral.Run.RunID: nil}
	for _, row := range page.Reviews {
		expected := want[row.ID]
		if (expected == nil) != (row.Findings == nil) || expected != nil && *expected != *row.Findings {
			t.Fatalf("%s list count %v, want %v", row.ID, row.Findings, expected)
		}
		if row.ID == unpublished.Run.RunID {
			continue // No artifacts were stored; the strict detail requires them.
		}
		history.records = nil
		for _, rec := range all {
			if rec.Run.RunID == row.ID {
				history.records = []postgres.Record{rec}
			}
		}
		code, value := detail(row.ID)
		if code != 200 || (value.Review.Findings == nil) != (row.Findings == nil) || row.Findings != nil && *value.Review.Findings != *row.Findings {
			t.Fatalf("%s detail count %v differs from list %v (%d)", row.ID, value.Review.Findings, row.Findings, code)
		}
		if row.ID == grouped.Run.RunID {
			if len(value.Findings) != 3 || value.Findings[0].ID != "overall" || value.Findings[0].Body != publishedReview.OverallMarkdown || len(value.Findings[0].Sources) != 0 || len(value.Findings[1].Sources) != 2 {
				t.Fatalf("grouped detail lost the summary or attribution: %+v", value.Findings)
			}
		}
		if row.ID == clean.Run.RunID && (len(value.Findings) != 1 || value.Findings[0].Body != "No issues found.") {
			t.Fatalf("zero-finding detail lost its published summary: %+v", value.Findings)
		}
		// Without consolidation evidence the verified summary and inline cards
		// remain, but no total is claimed.
		if row.ID == fallback.Run.RunID && (len(value.Findings) != 4 || !strings.Contains(value.Message, "total finding count are unavailable")) {
			t.Fatalf("fallback detail: %+v %q", value.Findings, value.Message)
		}
		if row.ID == legacyGeneral.Run.RunID && (len(value.Findings) != 1 || value.Findings[0].Body != generalOnlyReview.OverallMarkdown || !strings.Contains(value.Message, "may appear only in the review summary")) {
			t.Fatalf("general-only legacy detail: %+v %q", value.Findings, value.Message)
		}
		if row.ID == general.Run.RunID && (len(value.Findings) != 3 || value.Findings[0].ID != "overall") {
			t.Fatalf("general-only grouped detail: %+v", value.Findings)
		}
	}
	// An unavailable count is never memoized as a value: polling rereads the
	// legacy rows' artifacts and still reports null.
	history.records = all
	before := store.reads
	if code, page = list("period=all"); code != 200 {
		t.Fatal(code)
	}
	for _, row := range page.Reviews {
		if (row.ID == legacyGeneral.Run.RunID || row.ID == fallback.Run.RunID) && row.Findings != nil {
			t.Fatalf("unavailable count became %d on a later poll", *row.Findings)
		}
	}
	// Two legacy rows: run manifest, consolidation manifest, output and the
	// absent consolidation call log each; the verified rows read nothing.
	if reads := store.reads - before; reads != 8 {
		t.Fatalf("poll artifact reads %d; verified totals should be memoized and unavailable ones reread", reads)
	}
}

func TestCompletedReviewCountFailureDegradesOnlyThatRow(t *testing.T) {
	f, history, _, store, list, _ := findingsFixture(t)
	good := publishRun(t, store, "aaaaaaaaaaaaaaaa", f.now.Add(-time.Hour), publishedReview, twoGroups, false)
	bad := publishRun(t, store, "bbbbbbbbbbbbbbbb", f.now.Add(-2*time.Hour), publishedReview, twoGroups, false)
	key, _ := artifacts.RunKey(bad.Run.RunID, manifests.ConsolidationOutputPath(bad.Run.ConsolidationAttemptID))
	store.objects[key] = append([]byte(nil), store.objects[key]...)
	store.objects[key][0] = ' '
	history.records = []postgres.Record{good, bad}
	code, page := list("period=all")
	if code != 200 || len(page.Reviews) != 2 || !strings.Contains(page.Message, "could not be verified") {
		t.Fatalf("hash mismatch failed the page or was hidden: %d %+v", code, page)
	}
	for _, row := range page.Reviews {
		if row.ID == good.Run.RunID && (row.Findings == nil || *row.Findings != 2) || row.ID == bad.Run.RunID && row.Findings != nil {
			t.Fatalf("row %s count %v", row.ID, row.Findings)
		}
	}
	// A verified count is memoized by artifact identity: repeated polls do
	// not reread immutable artifacts for that row.
	before := store.reads
	if code, _ := list("period=all"); code != 200 {
		t.Fatal(code)
	}
	// Only the unverified row is retried: run manifest, consolidation
	// manifest, then its corrupt output.
	if reads := store.reads - before; reads != 3 {
		t.Fatalf("poll reread verified artifacts: %d reads", reads)
	}
}

func TestOneUnreadableActiveExecutionDoesNotHideOtherReviews(t *testing.T) {
	f, history, cloud, store, list, _ := findingsFixture(t)
	completed := publishRun(t, store, "aaaaaaaaaaaaaaaa", f.now.Add(-time.Hour), publishedReview, twoGroups, false)
	history.records = []postgres.Record{completed}
	valid := `{"run_id":"bbbbbbbbbbbbbbbb","repository":"acme/widget","pull_number":7,"bucket":"mar-artifacts","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"normalization_attempt_id":"normattempt00001"}`
	active := &activeCloud{reviewCloud: cloud, inputs: map[string]string{"valid": valid, "malformed": `{"run_id":`}}
	f.h.Reviews.Executions = active
	code, page := list("period=all")
	if code != 200 || !page.ActiveIncomplete || !strings.Contains(page.Message, "1 active review could not be read") {
		t.Fatalf("partial active state was hidden or failed the page: %d %+v", code, page)
	}
	ids := map[string]bool{}
	for _, row := range page.Reviews {
		ids[row.ID] = true
	}
	if !ids["bbbbbbbbbbbbbbbb"] || !ids[completed.Run.RunID] {
		t.Fatalf("verified rows were hidden by one unreadable execution: %+v", page.Reviews)
	}
	// Listing failure: history remains, explicitly flagged; Running fails.
	active.listErr = fmt.Errorf("throttled")
	code, page = list("period=all")
	if code != 200 || !page.ActiveIncomplete || len(page.Reviews) != 1 || !strings.Contains(page.Message, "Active review status is unavailable") {
		t.Fatalf("listing failure: %d %+v", code, page)
	}
	if code, _ = list("period=all&tab=running"); code != 502 {
		t.Fatalf("running-only view presented a listing failure as success: %d", code)
	}
}

// activeCloud is the review workflow's execution history: running inputs by
// name, plus stopped executions keyed by name with their terminal status.
type activeCloud struct {
	*reviewCloud
	inputs    map[string]string
	stopped   map[string]stoppedExecution
	listErr   error
	describes int
	// started overrides an execution's start time; runningNext is the
	// running listing's next-page token.
	started     map[string]time.Time
	runningNext string
	described   map[string]bool
	mu          sync.Mutex
}

type stoppedExecution struct {
	input  string
	status types.ExecutionStatus
}

func (c *activeCloud) arn(name string) *string {
	return aws.String("arn:aws:states:us-east-1:123456789012:execution:Reviews:" + name)
}

func (c *activeCloud) ListExecutions(_ context.Context, in *sfn.ListExecutionsInput, _ ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	if c.listErr != nil {
		return nil, c.listErr
	}
	out := &sfn.ListExecutionsOutput{}
	startOf := func(name string) time.Time {
		if at, ok := c.started[name]; ok {
			return at
		}
		return time.Now().Add(-time.Minute)
	}
	if in.StatusFilter == types.ExecutionStatusRunning {
		for name := range c.inputs {
			out.Executions = append(out.Executions, types.ExecutionListItem{Name: aws.String(name), ExecutionArn: c.arn(name), Status: types.ExecutionStatusRunning, StartDate: aws.Time(startOf(name))})
		}
		out.NextToken = optionalString(c.runningNext)
	}
	for name, e := range c.stopped {
		if e.status == in.StatusFilter {
			out.Executions = append(out.Executions, types.ExecutionListItem{Name: aws.String(name), ExecutionArn: c.arn(name), Status: e.status, StartDate: aws.Time(startOf(name)), StopDate: aws.Time(startOf(name).Add(time.Second))})
		}
	}
	return out, nil
}

func (c *activeCloud) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	name := aws.ToString(in.ExecutionArn)[strings.LastIndex(aws.ToString(in.ExecutionArn), ":")+1:]
	c.mu.Lock()
	c.describes++
	if c.described == nil {
		c.described = map[string]bool{}
	}
	c.described[name] = true
	c.mu.Unlock()
	if input, ok := c.inputs[name]; ok {
		return &sfn.DescribeExecutionOutput{ExecutionArn: in.ExecutionArn, Input: aws.String(input), Status: types.ExecutionStatusRunning, StartDate: aws.Time(time.Now())}, nil
	}
	if e, ok := c.stopped[name]; ok {
		return &sfn.DescribeExecutionOutput{ExecutionArn: in.ExecutionArn, Input: aws.String(e.input), Status: e.status, StartDate: aws.Time(time.Now()), StopDate: aws.Time(time.Now())}, nil
	}
	return nil, &types.ExecutionDoesNotExist{}
}

func executionInput(t *testing.T, run string, repositoryID int64) string {
	t.Helper()
	if repositoryID == 0 {
		return `{"run_id":"` + run + `","repository":"acme/widget","pull_number":7,"bucket":"mar-artifacts","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"normalization_attempt_id":"normattempt00001"}`
	}
	settings, err := reviewsettings.Empty().Resolve(repositoryID)
	if err != nil {
		t.Fatal(err)
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Settings: &settings, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-artifacts"})
	if err != nil {
		t.Fatal(err)
	}
	input.RunID = run
	raw, _ := json.Marshal(input)
	return string(raw)
}

// A review that fails before publication has no history record; it stays
// visible as interrupted until its run is recorded.
func TestStoppedReviewsWithoutHistoryRemainVisible(t *testing.T) {
	f, history, cloud, _, list, _ := findingsFixture(t)
	workflows := &activeCloud{reviewCloud: cloud, inputs: map[string]string{}, stopped: map[string]stoppedExecution{
		"prepfailed": {executionInput(t, "cccccccccccccccc", 42), types.ExecutionStatusFailed},
		"timedout":   {executionInput(t, "dddddddddddddddd", 42), types.ExecutionStatusTimedOut},
		"finalized":  {executionInput(t, "eeeeeeeeeeeeeeee", 42), types.ExecutionStatusFailed},
		// A different repository that later took the same name.
		"otherrepo": {executionInput(t, "ffffffffffffffff", 43), types.ExecutionStatusFailed},
	}}
	f.h.Reviews.Executions = workflows
	history.finalized = map[string]bool{"eeeeeeeeeeeeeeee": true}
	for _, tab := range []string{"all", "attention"} {
		code, page := list("period=all&tab=" + tab)
		if code != 200 {
			t.Fatalf("%s: %d", tab, code)
		}
		got := map[string]reviewSummary{}
		for _, row := range page.Reviews {
			got[row.ID] = row
		}
		for _, id := range []string{"cccccccccccccccc", "dddddddddddddddd"} {
			row, ok := got[id]
			if !ok || row.State != "interrupted" || row.Execution == "" || !strings.Contains(row.Progress, "stopped before its results were recorded") {
				t.Fatalf("%s: stopped review %s missing or misrepresented: %+v", tab, id, row)
			}
		}
		if _, ok := got["eeeeeeeeeeeeeeee"]; ok {
			t.Fatalf("%s: a recorded run was listed again from its stopped execution", tab)
		}
		if _, ok := got["ffffffffffffffff"]; ok {
			t.Fatalf("%s: an execution for an unauthorized repository ID was listed by name", tab)
		}
	}
	if code, page := list("period=all&tab=running"); code != 200 || len(page.Reviews) != 0 {
		t.Fatalf("running tab listed stopped reviews: %d %+v", code, page.Reviews)
	}
	// Frozen inputs are immutable: later polls neither describe nor hydrate.
	before := workflows.describes
	if code, _ := list("period=all"); code != 200 || workflows.describes != before {
		t.Fatalf("poll re-described executions: %d new describes", workflows.describes-before)
	}
}

func TestActiveRowsAreAuthorizedByFrozenRepositoryID(t *testing.T) {
	f, _, cloud, _, list, _ := findingsFixture(t)
	f.h.Reviews.Executions = &activeCloud{reviewCloud: cloud, inputs: map[string]string{
		"authorized": executionInput(t, "aaaaaaaaaaaaaaaa", 42),
		"samename":   executionInput(t, "bbbbbbbbbbbbbbbb", 43),
		"legacy":     executionInput(t, "cccccccccccccccc", 0),
	}}
	code, page := list("period=all&tab=running")
	ids := map[string]bool{}
	for _, row := range page.Reviews {
		ids[row.ID] = true
	}
	if code != 200 || !ids["aaaaaaaaaaaaaaaa"] || ids["bbbbbbbbbbbbbbbb"] || !ids["cccccccccccccccc"] {
		t.Fatalf("active authorization: %d %v", code, ids)
	}
}

func TestFindingCountsNotReachedBeforeTheDeadlineAreUnverified(t *testing.T) {
	f, _, _, store, _, _ := findingsFixture(t)
	recs := map[string]postgres.Record{}
	rows := []reviewSummary{}
	for i, run := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "cccccccccccccccc", "dddddddddddddddd", "eeeeeeeeeeeeeeee", "ffffffffffffffff"} {
		recs[run] = publishRun(t, store, run, f.now.Add(-time.Duration(i)*time.Hour), publishedReview, twoGroups, false)
		rows = append(rows, historySummary(recs[run]))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	unverified, _ := f.h.Reviews.countFindings(ctx, rows, recs)
	if unverified != len(rows) {
		t.Fatalf("rows skipped at the deadline were not counted as unverified: %d of %d", unverified, len(rows))
	}
	for _, row := range rows {
		if row.Findings != nil {
			t.Fatalf("a count was reported after the deadline: %+v", row)
		}
	}
}

// Executions that started before the selected period are dropped before
// they are described or their stored input is read.
func TestReviewListSkipsExecutionsOlderThanThePeriodBeforeReadingThem(t *testing.T) {
	f, _, cloud, store, list, _ := findingsFixture(t)
	cutoff := f.now.Add(-7 * 24 * time.Hour)
	workflows := &activeCloud{reviewCloud: cloud,
		inputs: map[string]string{
			"recentrun": executionInput(t, "aaaaaaaaaaaaaaaa", 42),
			"oldrun":    executionInput(t, "bbbbbbbbbbbbbbbb", 42),
		},
		stopped: map[string]stoppedExecution{
			"cutoff": {executionInput(t, "cccccccccccccccc", 42), types.ExecutionStatusFailed},
			"old":    {executionInput(t, "dddddddddddddddd", 42), types.ExecutionStatusFailed},
			// Recent but for another repository with the same name.
			"other": {executionInput(t, "eeeeeeeeeeeeeeee", 43), types.ExecutionStatusFailed},
		},
		started: map[string]time.Time{
			"recentrun": f.now.Add(-time.Hour), "oldrun": cutoff.Add(-time.Second),
			"cutoff": cutoff, "old": cutoff.Add(-time.Hour), "other": f.now.Add(-time.Hour),
		},
	}
	f.h.Reviews.Executions = workflows
	reads := store.reads
	code, page := list("period=7")
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	ids := map[string]bool{}
	for _, row := range page.Reviews {
		ids[row.ID] = true
	}
	if !ids["aaaaaaaaaaaaaaaa"] || !ids["cccccccccccccccc"] || ids["bbbbbbbbbbbbbbbb"] || ids["dddddddddddddddd"] || ids["eeeeeeeeeeeeeeee"] {
		t.Fatalf("period rows: %v", ids)
	}
	if workflows.described["oldrun"] || workflows.described["old"] {
		t.Fatalf("executions older than the period were described: %v", workflows.described)
	}
	if !workflows.described["cutoff"] || !workflows.described["other"] {
		t.Fatalf("in-period executions were not read: %v", workflows.described)
	}
	if store.reads != reads {
		t.Fatalf("plain inputs needed no artifact reads, got %d", store.reads-reads)
	}
	// All time is unfiltered.
	if code, page = list("period=all"); code != 200 || !workflows.described["oldrun"] || !workflows.described["old"] {
		t.Fatalf("all-time listing skipped executions: %d %v", code, workflows.described)
	}
	// The running listing's page token is kept even when its page is filtered out.
	workflows.inputs = map[string]string{"oldrun": executionInput(t, "bbbbbbbbbbbbbbbb", 42)}
	workflows.runningNext = "running-page-2"
	code, page = list("period=7&tab=running")
	if code != 200 || len(page.Reviews) != 0 || page.NextCursor == "" {
		t.Fatalf("running page token: %d %+v", code, page)
	}
	cursor, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	if err != nil || !strings.Contains(string(cursor), "running-page-2") {
		t.Fatalf("running cursor lost its token: %s %v", cursor, err)
	}
}

type streamingReviewArtifacts struct {
	*memoryArtifacts
	key   string
	reads int
	first []byte
}

func (s *streamingReviewArtifacts) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if key == s.key {
		return 0, "", fmt.Errorf("Consolidate result must be streamed")
	}
	return s.memoryArtifacts.GetExact(ctx, bucket, key, dest, maxBytes)
}

func (s *streamingReviewArtifacts) ReadExact(ctx context.Context, bucket, key string, maxBytes int64, consume func(io.Reader)) (int64, string, error) {
	if key != s.key {
		return artifacts.ReadExact(ctx, s.memoryArtifacts, bucket, key, maxBytes, consume)
	}
	if s.first != nil {
		s.reads++
		consume(bytes.NewReader(s.first))
	}
	s.reads++
	raw := s.objects[key]
	if int64(len(raw)) > maxBytes {
		return 0, "", artifacts.ErrSizeLimit
	}
	consume(bytes.NewReader(raw))
	size, sum := artifacts.HashBytes(raw)
	return size, sum, nil
}

func TestReviewDetailStreamsNewConsolidationAttribution(t *testing.T) {
	f, history, _, store, _, detail := findingsFixture(t)
	const run = "aaaaaaaaaaaaaaaa"
	rec := publishRun(t, store, run, f.now, publishedReview, twoGroups, false)
	i := &rec.Attempts[0]
	prefix := artifacts.RunPrefix(run) + "/"
	oldKey := prefix + i.ManifestPath
	m, err := manifests.DecodeConsolidationAttempt(store.objects[oldKey])
	if err != nil {
		t.Fatal(err)
	}
	attempt := m.ConsolidationAttemptID
	c := manifests.ConsolidateResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements(),
		Instruction: []byte("instruction"), OutputSchema: []byte("schema"), Warnings: []byte("[]"),
		Output: store.objects[prefix+manifests.ConsolidationOutputPath(attempt)]}
	var calls []findings.CallRecord
	if err := json.Unmarshal(store.objects[prefix+manifests.ConsolidationCallLogPath(attempt)], &calls); err != nil {
		t.Fatal(err)
	}
	calls[0].Agent, calls[0].Sequence = m.Agent, 1
	c.CallLog, err = findings.EncodeCallLog(calls)
	if err != nil {
		t.Fatal(err)
	}
	c.Manifest.CallLog.SizeBytes, c.Manifest.CallLog.SHA256 = artifacts.HashBytes(c.CallLog)
	c.Manifest.Instruction.SizeBytes, c.Manifest.Instruction.SHA256 = artifacts.HashBytes(c.Instruction)
	c.Manifest.OutputSchema.SizeBytes, c.Manifest.OutputSchema.SHA256 = artifacts.HashBytes(c.OutputSchema)
	c.Manifest.Warnings.SizeBytes, c.Manifest.Warnings.SHA256 = artifacts.HashBytes(c.Warnings)
	raw, err := c.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	delete(store.objects, oldKey)
	i.ManifestPath = manifests.ConsolidateResultPath(attempt)
	i.ManifestSize, i.ManifestSHA256 = publishedRun{store: store}.put(t, run, i.ManifestPath, raw)
	wrapped := &streamingReviewArtifacts{memoryArtifacts: store, key: prefix + i.ManifestPath}
	f.h.Reviews.Artifacts = wrapped
	history.records = []postgres.Record{rec}

	t.Run("complete read", func(t *testing.T) {
		code, result := detail(run)
		if code != 200 || wrapped.reads != 1 || result.Review.Findings == nil || *result.Review.Findings != 2 ||
			len(result.Findings) != 3 || len(result.Findings[1].Sources) != 2 {
			t.Fatalf("detail status=%d streamed reads=%d detail=%+v", code, wrapped.reads, result)
		}
	})
	t.Run("retry discards attribution from interrupted read", func(t *testing.T) {
		// The first response yields a verifiable call record whose input
		// cannot produce attribution. Removing the gzip footer interrupts
		// the response after the visitor has received the record.
		calls[0].Input = "incomplete attribution input"
		_, calls[0].InputSHA256 = artifacts.HashBytes([]byte(calls[0].Input))
		c.CallLog, err = findings.EncodeCallLog(calls)
		if err != nil {
			t.Fatal(err)
		}
		c.Manifest.CallLog.SizeBytes, c.Manifest.CallLog.SHA256 = artifacts.HashBytes(c.CallLog)
		provisional, err := c.EncodeCommit(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		wrapped.first, wrapped.reads = provisional[:len(provisional)-8], 0
		code, result := detail(run)
		if code != 200 || wrapped.reads != 2 || result.Review.Findings == nil || *result.Review.Findings != 2 ||
			len(result.Findings) != 3 || len(result.Findings[1].Sources) != 2 {
			t.Fatalf("detail after retry status=%d streamed reads=%d detail=%+v", code, wrapped.reads, result)
		}
	})
}
