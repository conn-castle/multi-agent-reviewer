package webhook

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"

func textPointer(s string) *string { return &s }
func customReviewerBlock(edits map[string]reviewsettings.Reviewer) []reviewsettings.Instance {
	rows := reviewsettings.Defaults().ReviewerInstances()
	for i := range rows {
		if r, ok := edits[rows[i].ID]; ok {
			rows[i].Reviewer = r
		}
	}
	return rows
}
