package reviewpr

import (
	"fmt"
	"strings"
	"text/tabwriter"
)

func printSummary(print func(string), agg Result) {
	print("")
	print("review-pr summary")
	print("run id: " + agg.RunID)
	print("s3 prefix: s3://" + agg.Bucket + "/" + agg.Prefix + "/")
	print("local run directory: " + agg.RunDir)
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "provider\toutcome\tclassification\tattempt\tartifact")
	for _, attempt := range agg.Attempts {
		artifact := ""
		if attempt.Manifest.NativeOutput != nil {
			artifact = "native-output"
		} else if attempt.Manifest.DiscardedNativeOutput != nil {
			artifact = "discarded"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			attempt.Provider,
			attempt.Manifest.Outcome,
			attempt.Manifest.Classification,
			attempt.AttemptID,
			artifact,
		)
	}
	_ = w.Flush()
	for _, line := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
		print(line)
	}
}
