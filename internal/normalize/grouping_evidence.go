package normalize

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewer"

// GroupingEvidence is a read-only projection of the existing grouping input
// and validated selection output. Source is native prose, not model-authored
// attribution. It never executes an agent or changes publication behavior.
type GroupingEvidence struct {
	Groups   []FindingGroup
	Findings map[string]GroupSource
}
type GroupSource struct{ ID, Source, Comment string }

func DecodeGroupingEvidence(input, output []byte) (GroupingEvidence, error) {
	if len(input) > ModelInputLimitBytes || len(output) > OutputLimitBytes {
		return GroupingEvidence{}, classified(reviewer.InvalidOutput, "evidence", "grouping evidence exceeds its limit")
	}
	var in groupingInput
	if err := strictFindingJSON(input, &in); err != nil {
		return GroupingEvidence{}, err
	}
	ids := make([]string, len(in.Findings))
	sources := map[string]GroupSource{}
	for i, f := range in.Findings {
		if f.Source == "" || f.Comment == "" || reviewer.ContainsCredential([]byte(f.Source)) || reviewer.ContainsCredential([]byte(f.Comment)) {
			return GroupingEvidence{}, classified(reviewer.InvalidOutput, "evidence", "grouping source is missing or unsafe")
		}
		ids[i] = f.ID
		sources[f.ID] = GroupSource{f.ID, f.Source, f.Comment}
	}
	groups, err := decodeGroupingIDs(ids, output)
	if err != nil {
		return GroupingEvidence{}, err
	}
	return GroupingEvidence{Groups: groups.Groups, Findings: sources}, nil
}
