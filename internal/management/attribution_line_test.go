package management

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

// unverifiedReview is the review detail response main returns for stored
// output carrying the reserved prefix, recorded from main.
const unverifiedReview = `{"error":"review_artifact_invalid","message":"The published findings could not be verified. Retry or open the GitHub Check."}` + "\n"

func commentLine(attempt string, findings ...string) string {
	return `<!-- mar-review-comment n="` + attempt + `" f="` + strings.Join(findings, " ") + `" -->` + "\n"
}

// withStoredOutput replaces a published run's normalized output with review,
// encoded as normalization stores it, and relinks the attempt manifest.
func withStoredOutput(t *testing.T, store *memoryArtifacts, record postgres.Record, review normalize.Review) postgres.Record {
	t.Helper()
	p := publishedRun{store: store}
	run, attempt := record.Run.RunID, record.Run.NormalizationAttemptID
	raw, err := json.MarshalIndent(review, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	size, sum := p.put(t, run, manifests.NormalizationOutputPath(attempt), append(raw, '\n'))
	key, err := artifacts.RunKey(run, manifests.NormalizationAttemptPath(attempt))
	if err != nil {
		t.Fatal(err)
	}
	var norm manifests.NormalizationAttempt
	if err := json.Unmarshal(store.objects[key], &norm); err != nil {
		t.Fatal(err)
	}
	norm.NormalizedOutput.SizeBytes, norm.NormalizedOutput.SHA256 = size, sum
	encoded, err := json.Marshal(norm)
	if err != nil {
		t.Fatal(err)
	}
	record.Attempts[0].ManifestSize, record.Attempts[0].ManifestSHA256 = p.put(t, run, manifests.NormalizationAttemptPath(attempt), encoded)
	return record
}

// A body that begins with its attempt's attribution line is read as the
// renderer's shape after the line, and shown without it. A line naming another
// attempt, or a finding the verified grouping evidence does not hold, is
// rejected as main rejects the reserved prefix.
func TestReviewDetailReadsBodiesWithTheirAttributionLine(t *testing.T) {
	const run = "aaaaaaaaaaaaaaaa"
	attempt := "normattempt" + run[:5]
	attributed := normalize.Review{OverallMarkdown: "2 findings.", Event: normalize.EventComment, InlineComments: []normalize.InlineComment{
		{Body: commentLine(attempt, "codex-entry-1", "claude-entry-1") + "**Codex · gpt-5 (primary)** — Also found by Claude · sonnet\n\nExpire revoked sessions.", Path: "auth.go", Line: 3, Side: "RIGHT"},
		{Body: commentLine(attempt, "claude-entry-2") + "**Claude · sonnet (primary)**\n\nLabel the logout button.", Path: "page.html", Line: 9, Side: "RIGHT"},
	}}
	plain := normalize.Review{OverallMarkdown: "2 findings.", Event: normalize.EventComment, InlineComments: []normalize.InlineComment{
		{Body: "Placeholder.", Path: "auth.go", Line: 3, Side: "RIGHT"},
	}}
	withBody := func(body string) normalize.Review {
		review := plain
		review.InlineComments = []normalize.InlineComment{{Body: body, Path: "auth.go", Line: 3, Side: "RIGHT"}}
		return review
	}
	// raw returns the detail response for a run whose stored output is review
	// and whose grouping evidence is groups; withoutEvidence leaves its
	// grouping call log unreadable.
	raw := func(t *testing.T, review normalize.Review, groups string, withoutEvidence bool) (int, string) {
		t.Helper()
		f, history, _, _, cookie, _ := reviewsFixture(t)
		store := &memoryArtifacts{}
		f.h.Reviews.Artifacts = store
		history.records = []postgres.Record{withStoredOutput(t, store, publishRun(t, store, run, f.now.Add(-time.Hour), plain, groups, withoutEvidence), review)}
		response := f.request("GET", "/api/workspace/reviews/"+run, nil, cookie)
		return response.Code, response.Body.String()
	}
	detail := func(t *testing.T, review normalize.Review, withoutEvidence bool) reviewDetail {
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
		// Grouping made no call because extraction found nothing.
		"a finding when there were none": {commentLine(attempt, "codex-entry-1") + "Expire revoked sessions.", "", false},
	} {
		t.Run(name+" is rejected as the reserved prefix", func(t *testing.T) {
			if code, body := raw(t, withBody(tc.body), tc.groups, tc.withoutEvidence); code != 503 || body != unverifiedReview {
				t.Fatalf("detail: %d %q", code, body)
			}
		})
	}
	// Without the grouping evidence the page holds no findings of the attempt,
	// so it checks the line's attempt and the IDs' form only.
	t.Run("without evidence only the attempt is checked", func(t *testing.T) {
		value := detail(t, withBody(commentLine(attempt, "codex-entry-999")+"Expire revoked sessions."), true)
		if len(value.Findings) != 2 || value.Findings[1].Body != "Expire revoked sessions." {
			t.Fatalf("detail: %+v", value.Findings)
		}
	})
}
