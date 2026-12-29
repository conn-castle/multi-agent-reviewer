package management

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

// unverifiedReview is the review detail response main returns for stored
// output carrying the reserved prefix, recorded from main.
const unverifiedReview = `{"error":"review_artifact_invalid","message":"The published findings could not be verified. Retry or open the GitHub Check."}` + "\n"

func commentLine(attempt string, findings ...string) string {
	return `<!-- mar-review-comment n="` + attempt + `" f="` + strings.Join(findings, " ") + `" -->` + "\n"
}

// withStoredOutput replaces a published run's consolidated output with review,
// encoded as consolidation stores it, and relinks the attempt manifest.
func withStoredOutput(t *testing.T, store *memoryArtifacts, record postgres.Record, review findings.Review) postgres.Record {
	t.Helper()
	p := publishedRun{store: store}
	run, attempt := record.Run.RunID, record.Run.ConsolidationAttemptID
	raw, err := json.MarshalIndent(review, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := manifests.ConsolidateResultPath(attempt)
	key, err := artifacts.RunKey(run, path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := testevidence.ReadGzip[manifests.ConsolidateResult](store.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	result.Output = append(raw, '\n')
	result.Manifest.ConsolidatedOutput.SizeBytes, result.Manifest.ConsolidatedOutput.SHA256 = artifacts.HashBytes(result.Output)
	encoded, err := manifests.EncodeConsolidateResult(result)
	if err != nil {
		t.Fatal(err)
	}
	record.Attempts[0].ManifestSize, record.Attempts[0].ManifestSHA256 = p.put(t, run, path, encoded)
	return record
}

// A body that begins with its attempt's attribution line is read as the
// renderer's shape after the line, and shown without it. A line naming another
// attempt, or a finding the verified consolidation evidence does not hold, is
// rejected as main rejects the reserved prefix.
func TestReviewDetailReadsBodiesWithTheirAttributionLine(t *testing.T) {
	const run = "aaaaaaaaaaaaaaaa"
	attempt := "normattempt" + run[:5]
	attributed := findings.Review{OverallMarkdown: "2 findings.", Event: findings.EventComment, InlineComments: []findings.InlineComment{
		{Body: commentLine(attempt, "codex-entry-1", "claude-entry-1") + "**Codex · gpt-5 (primary)** — Also found by Claude · sonnet\n\nExpire revoked sessions.", Path: "auth.go", Line: 3, Side: "RIGHT"},
		{Body: commentLine(attempt, "claude-entry-2") + "**Claude · sonnet (primary)**\n\nLabel the logout button.", Path: "page.html", Line: 9, Side: "RIGHT"},
	}}
	plain := findings.Review{OverallMarkdown: "2 findings.", Event: findings.EventComment, InlineComments: []findings.InlineComment{
		{Body: "Placeholder.", Path: "auth.go", Line: 3, Side: "RIGHT"},
	}}
	withBody := func(body string) findings.Review {
		review := plain
		review.InlineComments = []findings.InlineComment{{Body: body, Path: "auth.go", Line: 3, Side: "RIGHT"}}
		return review
	}
	// raw returns the detail response for a run whose stored output is review
	// and whose consolidation evidence is groups; withoutEvidence leaves its
	// consolidation call log unreadable.
	raw := func(t *testing.T, review findings.Review, groups string, withoutEvidence bool) (int, string) {
		t.Helper()
		f, history, _, _, cookie, _ := reviewsFixture(t)
		store := &memoryArtifacts{}
		f.h.Reviews.Artifacts = store
		history.records = []postgres.Record{withStoredOutput(t, store, publishRun(t, store, run, f.now.Add(-time.Hour), plain, groups, withoutEvidence), review)}
		response := f.request("GET", "/api/workspace/reviews/"+run, nil, cookie)
		return response.Code, response.Body.String()
	}
	detail := func(t *testing.T, review findings.Review, withoutEvidence bool) reviewDetail {
		t.Helper()
		code, body := raw(t, review, twoGroups, withoutEvidence)
		var value reviewDetail
		if err := json.Unmarshal([]byte(body), &value); code != 200 || err != nil {
			t.Fatalf("detail: %d %s", code, body)
		}
		return value
	}
	t.Run("grouped findings take their locations", func(t *testing.T) {
		value := detail(t, attributed, false)
		if len(value.Findings) != 3 || value.Findings[1].File != "auth.go" || value.Findings[1].Line != 3 ||
			value.Findings[2].File != "page.html" || value.Findings[2].Line != 9 {
			t.Fatalf("detail: %+v", value.Findings)
		}
	})
	t.Run("unattributed bodies are shown without the line", func(t *testing.T) {
		value := detail(t, attributed, true)
		want := []string{
			"**Codex · gpt-5 (primary)** — Also found by Claude · sonnet\n\nExpire revoked sessions.",
			"**Claude · sonnet (primary)**\n\nLabel the logout button.",
		}
		if len(value.Findings) != 3 {
			t.Fatalf("detail: %+v", value.Findings)
		}
		for i, finding := range value.Findings[1:] {
			if finding.Body != want[i] {
				t.Fatalf("finding %d shows %q, want %q", i, finding.Body, want[i])
			}
		}
	})
	for name, tc := range map[string]struct {
		body            string
		groups          string
		withoutEvidence bool
	}{
		"another attempt's line":                  {commentLine("otherattempt0000", "codex-entry-1") + "Expire revoked sessions.", twoGroups, false},
		"another attempt's line without evidence": {commentLine("otherattempt0000", "codex-entry-1") + "Expire revoked sessions.", twoGroups, true},
		"a finding the evidence does not hold":    {commentLine(attempt, "codex-entry-999") + "Expire revoked sessions.", twoGroups, false},
		"one finding the evidence does not hold":  {commentLine(attempt, "codex-entry-1", "codex-entry-999") + "Expire revoked sessions.", twoGroups, false},
		// Consolidation made no call because normalization found nothing.
		"a finding when there were none": {commentLine(attempt, "codex-entry-1") + "Expire revoked sessions.", "", false},
	} {
		t.Run(name+" is rejected as the reserved prefix", func(t *testing.T) {
			if code, body := raw(t, withBody(tc.body), tc.groups, tc.withoutEvidence); code != 503 || body != unverifiedReview {
				t.Fatalf("detail: %d %q", code, body)
			}
		})
	}
	// Without the consolidation evidence the page holds no findings of the attempt,
	// so it checks the line's attempt and the IDs' form only.
	t.Run("without evidence only the attempt is checked", func(t *testing.T) {
		value := detail(t, withBody(commentLine(attempt, "codex-entry-999")+"Expire revoked sessions."), true)
		if len(value.Findings) != 2 || value.Findings[1].Body != "Expire revoked sessions." {
			t.Fatalf("detail: %+v", value.Findings)
		}
	})
}
