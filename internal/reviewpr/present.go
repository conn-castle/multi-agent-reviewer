package reviewpr

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func printPreviews(print func(string), agg Result) {
	if agg.Preview == "" {
		return
	}
	print("")
	print(agg.Preview)
}

// previewOrReason is the printed preview. A render failure is logged and
// takes the preview's place as its MAR-authored reason, so it is never silent.
func previewOrReason(runID string, a normalize.Attribution, head string, review normalize.Review) string {
	preview, err := renderAttemptPreview(runID, a, head, review)
	if err == nil {
		return preview
	}
	slog.Error("preview_render_failed", "run_id", runID, "normalization_attempt_id", a.AttemptID, "phase", failurePhase(err), "detail", reviewer.FailureMessage(err))
	return "preview unavailable: " + reviewer.FailureMessage(err)
}

// renderPreview knows no normalization attempt, so it accepts no attribution
// line.
func renderPreview(runID, head string, review normalize.Review) (string, error) {
	return renderAttemptPreview(runID, normalize.Attribution{}, head, review)
}

// previewAttribution is what the local run already holds about its
// normalization attempt: grouping ran over exactly the verified findings of
// its extractions, so an attribution line may name only those.
func previewAttribution(normalizationAttemptID string, attempts []ProviderAttempt) normalize.Attribution {
	known := map[string]bool{}
	for _, attempt := range attempts {
		for _, finding := range attempt.Extraction.Findings {
			known[finding.ID] = true
		}
	}
	return normalize.Attribution{AttemptID: normalizationAttemptID, IsFinding: func(id string) bool { return known[id] }}
}

func renderAttemptPreview(runID string, a normalize.Attribution, head string, review normalize.Review) (string, error) {
	rendered, err := finalize.RenderAttempt(runID, head, a, review)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "multi-agent review preview\n")
	fmt.Fprintf(&b, "event: %s\n", rendered.Event)
	b.WriteString("overall:\n")
	b.WriteString(strings.TrimRight(rendered.Body, "\n"))
	b.WriteByte('\n')
	writePreviewComments(&b, "inline comments", rendered.Comments)
	return strings.TrimRight(b.String(), "\n"), nil
}

func writePreviewComments(b *strings.Builder, heading string, comments []finalize.ReviewComment) {
	if len(comments) == 0 {
		b.WriteString(heading + ": none\n")
		return
	}
	b.WriteString(heading + ":\n")
	for i, comment := range comments {
		fmt.Fprintf(b, "%d. %s %s:%d\n", i+1, strconv.Quote(comment.Path), comment.Side, comment.Line)
		// As GitHub shows it: without the hidden attribution line.
		b.WriteString(strings.TrimRight(normalize.CommentContent(comment.Body), "\n"))
		b.WriteByte('\n')
	}
}

func printSummary(print func(string), agg Result) {
	print("")
	print("review-pr summary")
	print("run id: " + agg.RunID)
	print("s3 prefix: s3://" + agg.Bucket + "/" + agg.Prefix + "/")
	print("local run directory: " + agg.RunDir)
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "provider\treview\treview-class\treview-attempt\tartifact\textraction\textraction-class")
	for _, attempt := range agg.Attempts {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			attempt.Provider,
			attempt.Manifest.Outcome,
			attempt.Manifest.Classification,
			attempt.AttemptID,
			reviewArtifact(attempt),
			attempt.ExtractionStatus,
			extractionClass(attempt),
		)
	}
	_ = w.Flush()
	for _, line := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
		print(line)
	}
	normOutcome := "skipped"
	normClass := ""
	normAttempt := ""
	if agg.Normalization != nil && !agg.Normalization.Skipped {
		normOutcome = agg.Normalization.Manifest.Outcome
		normClass = agg.Normalization.Manifest.Classification
		normAttempt = agg.Normalization.AttemptID
	}
	print("normalize: " + normOutcome)
	if normClass != "" {
		print("normalize-class: " + normClass)
	}
	if normAttempt != "" {
		print("normalize-attempt: " + normAttempt)
	}
	if agg.Normalization != nil && len(agg.Normalization.Warnings) > 0 {
		// Advisory only; reasons stay in the protected warnings artifact.
		ids := make([]string, 0, len(agg.Normalization.Warnings))
		for _, w := range agg.Normalization.Warnings {
			ids = append(ids, w.FindingID)
		}
		print("fidelity-warnings: " + strings.Join(ids, ", "))
	}
	print("github: " + publicationSummary(agg))
}

func publicationSummary(agg Result) string {
	f := agg.Finalization
	if agg.FinalizerErr != nil {
		if f == nil || f.Publication == nil || !(f.Created || f.Reused) {
			return "finalizer-failed"
		}
		// The review exists on GitHub, but history was not recorded. Its ID
		// is absent when GitHub's response could not be verified.
		review := publicationStatus(*f)
		if f.Publication.ReviewID > 0 {
			review = fmt.Sprintf("%s:%d", review, f.Publication.ReviewID)
		}
		return "finalizer-failed; " + review + " (history not recorded)"
	}
	if f == nil {
		return ""
	}
	if f.Publication != nil {
		return fmt.Sprintf("%s:%d", publicationStatus(*f), f.Publication.ReviewID)
	}
	return "recorded"
}

func publicationStatus(f finalize.Result) string {
	if f.Reused {
		return "reused"
	}
	return "published"
}

func reviewArtifact(attempt ProviderAttempt) string {
	if attempt.Manifest.NativeOutput != nil {
		return "native-output"
	}
	if attempt.Manifest.DiscardedNativeOutput != nil {
		return "discarded"
	}
	return ""
}

func extractionClass(attempt ProviderAttempt) string {
	if attempt.ExtractionStatus == manifests.ExtractionSkippedNativeFailure {
		return ""
	}
	if attempt.Extraction.Manifest.Classification != "" {
		return attempt.Extraction.Manifest.Classification
	}
	return string(reviewer.Classify(attempt.Extraction.Err))
}
