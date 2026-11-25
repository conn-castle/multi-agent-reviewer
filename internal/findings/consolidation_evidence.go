package findings

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewer"

// ConsolidationEvidence is a read-only projection of the existing consolidation input
// and validated selection output. Source is native prose, not model-authored
// attribution. It never executes an agent or changes publication behavior.
type ConsolidationEvidence struct {
	Groups   []FindingGroup
	Findings map[string]GroupSource
}
type GroupSource struct{ ID, Source, Comment string }

func DecodeConsolidationEvidence(input, output []byte) (ConsolidationEvidence, error) {
	if len(input) > ModelInputLimitBytes || len(output) > OutputLimitBytes {
		return ConsolidationEvidence{}, classified(reviewer.InvalidOutput, "evidence", "Consolidate evidence exceeds its limit")
	}
	var in consolidationInput
	if err := strictFindingJSON(input, &in); err != nil {
		return ConsolidationEvidence{}, err
	}
	ids := make([]string, len(in.Findings))
	sources := map[string]GroupSource{}
	for i, f := range in.Findings {
		if f.Source == "" || f.Comment == "" || reviewer.ContainsCredential([]byte(f.Source)) || reviewer.ContainsCredential([]byte(f.Comment)) {
			return ConsolidationEvidence{}, classified(reviewer.InvalidOutput, "evidence", "Consolidate source is missing or unsafe")
		}
		ids[i] = f.ID
		sources[f.ID] = GroupSource{f.ID, f.Source, f.Comment}
	}
	groups, err := decodeConsolidationIDs(ids, output)
	if err != nil {
		return ConsolidationEvidence{}, err
	}
	return ConsolidationEvidence{Groups: groups.Groups, Findings: sources}, nil
}
