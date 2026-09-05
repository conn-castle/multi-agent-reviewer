package reviewpr

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func printPreviews(print func(string), agg Result) {
	if agg.Preview == "" {
		return
	}
	print("")
	print(agg.Preview)
}

func renderPreview(runID, owner, repo, head, mergeBase string, review normalize.Review) string {
	rendered, err := finalize.Render(runID, owner, repo, head, mergeBase, review)
	if err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "multi-agent review preview\n")
	fmt.Fprintf(&b, "event: %s\n", rendered.Event)
	b.WriteString("overall:\n")
	b.WriteString(strings.TrimRight(rendered.Body, "\n"))
	b.WriteByte('\n')
	writePreviewComments(&b, "inline comments", rendered.Comments)
	writePreviewFileComments(&b, rendered.FileComments)
	return strings.TrimRight(b.String(), "\n")
}

func writePreviewComments(b *strings.Builder, heading string, comments []finalize.ReviewComment) {
	if len(comments) == 0 {
		b.WriteString(heading + ": none\n")
		return
	}
	b.WriteString(heading + ":\n")
	for i, comment := range comments {
		fmt.Fprintf(b, "%d. %s %s:%d\n", i+1, strconv.Quote(comment.Path), comment.Side, comment.Line)
		b.WriteString(strings.TrimRight(comment.Body, "\n"))
		b.WriteByte('\n')
	}
}

func writePreviewFileComments(b *strings.Builder, comments []finalize.FileComment) {
	if len(comments) == 0 {
		b.WriteString("file comments: none")
		return
	}
	b.WriteString("file comments:\n")
	for i, comment := range comments {
		fmt.Fprintf(b, "%d. %s\n", i+1, strconv.Quote(comment.Path))
		b.WriteString(strings.TrimRight(comment.Body, "\n"))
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
	_, _ = fmt.Fprintln(w, "provider\treview\treview-class\treview-attempt\tartifact")
	for _, attempt := range agg.Attempts {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			attempt.Provider,
			attempt.Manifest.Outcome,
			attempt.Manifest.Classification,
			attempt.AttemptID,
			reviewArtifact(attempt),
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
	print("github: " + publicationSummary(agg))
}

func publicationSummary(agg Result) string {
	if agg.FinalizerErr != nil {
		return "finalizer-failed"
	}
	if agg.Finalization == nil {
		return ""
	}
	if agg.Finalization.Publication != nil {
		status := "published"
		if agg.Finalization.Reused {
			status = "reused"
		}
		return fmt.Sprintf("%s:%d", status, agg.Finalization.Publication.ReviewID)
	}
	return "recorded"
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
