package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

// consolidationCalls keeps the grouping facts from a streamed, verified call log.
type consolidationCalls struct {
	sawCall    bool
	outputHash string
	evidence   *findings.ConsolidationEvidence
	err        error
}

func (c *consolidationCalls) visit(call findings.CallRecord) error {
	c.sawCall = true
	if call.Operation != string(findings.OpConsolidate) || call.Classification != "success" || c.err != nil {
		return nil
	}
	_, inputHash := artifacts.HashBytes([]byte(call.Input))
	_, outputHash := artifacts.HashBytes([]byte(call.Output))
	if inputHash != call.InputSHA256 || outputHash != call.OutputSHA256 || c.outputHash != "" && outputHash != c.outputHash {
		c.err = errors.New("consolidation evidence hash mismatch")
		return nil
	}
	decoded, err := findings.DecodeConsolidationEvidence([]byte(call.Input), []byte(call.Output))
	c.err, c.evidence, c.outputHash = err, &decoded, outputHash
	return nil
}

func (c *consolidationCalls) result(norm manifests.ConsolidationAttempt) (*findings.ConsolidationEvidence, error) {
	if norm.CallLog == nil {
		return nil, errors.New("consolidation evidence is unavailable")
	}
	if c.err != nil {
		return nil, c.err
	}
	if c.evidence == nil {
		if norm.RawModelOutputSHA256 == "" && !c.sawCall {
			return nil, nil
		}
		return nil, errors.New("consolidation selection is unavailable")
	}
	if c.outputHash != norm.RawModelOutputSHA256 {
		return nil, errors.New("consolidation evidence hash mismatch")
	}
	return c.evidence, nil
}

func (s *ReviewService) readHistoricalConsolidationCalls(ctx context.Context, runID string, norm manifests.ConsolidationAttempt, calls *consolidationCalls) error {
	if norm.CallLog == nil {
		return nil
	}
	key, err := artifacts.RunKey(runID, manifests.ConsolidationCallLogPath(norm.ConsolidationAttemptID))
	if err != nil {
		return err
	}
	var decodeErr error
	size, sum, err := artifacts.ReadExact(ctx, s.Artifacts, s.Bucket, key, findings.CallLogLimitBytes, func(body io.Reader) {
		*calls = consolidationCalls{}
		decodeErr = findings.ReadCallLog(body, func(call findings.CallRecord, _ int) error { return calls.visit(call) })
	})
	if err != nil {
		return err
	}
	if size != norm.CallLog.SizeBytes || sum != norm.CallLog.SHA256 {
		return artifacts.ErrIntegrity
	}
	return decodeErr
}

// evidenceAttribution is what the verified consolidation evidence holds about the
// attempt: its ID and every finding it grouped (none without evidence).
func evidenceAttribution(attempt string, evidence *findings.ConsolidationEvidence) findings.Attribution {
	return findings.Attribution{AttemptID: attempt, IsFinding: func(id string) bool {
		if evidence == nil {
			return false
		}
		_, ok := evidence.Findings[id]
		return ok
	}}
}

// Read attribution from the hash-bound consolidation evidence. Never infer provider
// agreement by parsing rendered Markdown or by assigning current reviewer
// settings to a historical run.
func groupedFindings(run prepare.Manifest, evidence *findings.ConsolidationEvidence, review findings.Review) ([]reviewFinding, error) {
	if evidence == nil {
		return []reviewFinding{}, nil
	}
	findings := make([]reviewFinding, 0, len(evidence.Groups))
	for i, group := range evidence.Groups {
		selected := evidence.Findings[group.Representative]
		finding := reviewFinding{ID: group.Representative, Title: "Finding " + strconv.Itoa(i+1), Body: selected.Comment, Sources: []reviewSource{}}
		seen := map[string]bool{}
		for _, id := range group.Members {
			separator := strings.LastIndex(id, "-entry-")
			if separator < 1 {
				return nil, errors.New("consolidation reviewer identity is invalid")
			}
			key := id[:separator]
			provider, label := key, key
			if run.Settings != nil {
				instance, ok := run.Settings.Settings.FindInstance(key)
				if !ok {
					return nil, errors.New("consolidation reviewer differs from frozen configuration")
				}
				provider, label = instance.Provider, instance.Label
			}
			if providerNames[provider] == "" {
				return nil, errors.New("consolidation provider identity is invalid")
			}
			if !seen[key] {
				finding.Sources = append(finding.Sources, reviewSource{Label: label, Provider: providerNames[provider], Body: evidence.Findings[id].Source})
				seen[key] = true
			}
		}
		// Location is supplementary. Only an unambiguous canonical comment
		// publishing exactly the selected prose can supply it; otherwise retain
		// the finding without claiming a location.
		matches := 0
		for _, comment := range review.InlineComments {
			if publishesProse(comment, selected.Comment) {
				matches++
				finding.File, finding.Line = comment.Path, comment.Line
			}
		}
		if matches != 1 {
			finding.File, finding.Line = "", 0
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

// publishesProse reports whether comment has the renderer's inline shape for
// prose (internal/findings/findings.go renderGroups): one attribution line,
// then exactly the prose, then at most a location correction naming this
// comment's own position, after any hidden attribution line. Prose embedded in
// another comment never matches.
func publishesProse(comment findings.InlineComment, prose string) bool {
	header, body, ok := strings.Cut(findings.CommentContent(comment.Body), "\n\n")
	if !ok || prose == "" || !strings.HasPrefix(header, "**") || strings.Contains(header, "\n") {
		return false
	}
	if body == prose {
		return true
	}
	correction, ok := strings.CutPrefix(body, prose+"\n\n")
	return ok && !strings.Contains(correction, "\n") &&
		strings.HasPrefix(correction, fmt.Sprintf("MAR location correction: `%s:%d` (%s), verified against the reviewed diff. ", comment.Path, comment.Line, comment.Side))
}
