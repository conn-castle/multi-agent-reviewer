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
	for _, attempt := range agg.Attempts {
		if attempt.Preview == "" {
			continue
		}
		print("")
		print(attempt.Preview)
	}
}

func renderPreview(runID, provider, head string, review normalize.Review) string {
	rendered, err := finalize.Render(runID, provider, head, review)
	if err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s review preview\n", provider)
	fmt.Fprintf(&b, "event: %s\n", rendered.Event)
	b.WriteString("overall:\n")
	b.WriteString(strings.TrimRight(rendered.Body, "\n"))
	b.WriteByte('\n')
	if len(rendered.Comments) == 0 {
		b.WriteString("inline comments: none")
		return b.String()
	}
	b.WriteString("inline comments:\n")
	for i, comment := range rendered.Comments {
		fmt.Fprintf(&b, "%d. %s %s:%d\n", i+1, strconv.Quote(comment.Path), comment.Side, comment.Line)
		b.WriteString(strings.TrimRight(comment.Body, "\n"))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func printSummary(print func(string), agg Result) {
	print("")
	print("review-pr summary")
	print("run id: " + agg.RunID)
	print("s3 prefix: s3://" + agg.Bucket + "/" + agg.Prefix + "/")
	print("local run directory: " + agg.RunDir)
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "provider\treview\treview-class\treview-attempt\tnormalize\tnormalize-class\tnormalize-attempt\tartifact\tgithub")
	for _, attempt := range agg.Attempts {
		normOutcome := "skipped"
		normClass := ""
		normAttempt := ""
		if attempt.Normalization != nil {
			normOutcome = attempt.Normalization.Manifest.Outcome
			normClass = attempt.Normalization.Manifest.Classification
			normAttempt = attempt.Normalization.AttemptID
		}
		artifact := reviewArtifact(attempt)
		github := publicationSummary(attempt)
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			attempt.Provider,
			attempt.Manifest.Outcome,
			attempt.Manifest.Classification,
			attempt.AttemptID,
			normOutcome,
			normClass,
			normAttempt,
			artifact,
			github,
		)
	}
	_ = w.Flush()
	for _, line := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
		print(line)
	}
}

func publicationSummary(attempt ProviderAttempt) string {
	if attempt.FinalizerErr != nil {
		return "finalizer-failed"
	}
	if attempt.Finalization == nil {
		return ""
	}
	if attempt.Finalization.Publication != nil {
		status := "published"
		if attempt.Finalization.Reused {
			status = "reused"
		}
		return fmt.Sprintf("%s:%d", status, attempt.Finalization.Publication.ReviewID)
	}
	return "recorded"
}

func reviewArtifact(attempt ProviderAttempt) string {
	if attempt.Normalization != nil && attempt.Normalization.Manifest.NormalizedOutput != nil {
		return "normalized-output"
	}
	if attempt.Normalization != nil && attempt.Normalization.Manifest.DiscardedNormalizedOutput != nil {
		return "discarded-normalized"
	}
	if attempt.Manifest.NativeOutput != nil {
		return "native-output"
	}
	if attempt.Manifest.DiscardedNativeOutput != nil {
		return "discarded"
	}
	return ""
}
