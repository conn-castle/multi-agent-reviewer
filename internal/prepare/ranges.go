package prepare

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

type ReviewRange struct {
	Scope      string `json:"scope"`
	BaseCommit string `json:"base_commit"`
	Reason     string `json:"reason"`
}

// ReviewBase preserves the historical full-PR base for manifests predating ranges.
func (m Manifest) ReviewBase(provider string) string {
	if r, ok := m.ReviewRanges[provider]; ok {
		return r.BaseCommit
	}
	return m.BaseCommit
}

// HasIncrementalRange reports whether any selected provider is reviewing incrementally.
func HasIncrementalRange(providers []string, ranges map[string]ReviewRange) bool {
	for _, provider := range providers {
		if ranges[provider].Scope == "incremental" {
			return true
		}
	}
	return false
}

func reviewRanges(ctx context.Context, d Deps, req Request, pr resolvedPR, dir string) (map[string]ReviewRange, error) {
	if req.Admission == nil {
		return nil, nil
	}
	out := map[string]ReviewRange{}
	for _, provider := range req.SelectedReviewerIDs() {
		r := ReviewRange{Scope: "full", BaseCommit: pr.BaseCommit, Reason: "no successful provider coverage"}
		c, ok := req.Admission.Coverage[provider]
		switch {
		case !ok:
		case c.Base != pr.BaseCommit:
			r.Reason = "PR base changed"
		case c.Fingerprint != reviewprogress.Fingerprint(req.Settings, provider):
			r.Reason = "reviewer settings changed"
		case c.Head == pr.HeadCommit:
			r.Reason = "same head already reviewed"
		default:
			if !validCommit(c.Head) {
				return nil, fmt.Errorf("stored coverage commit is invalid")
			}
			// rev-parse distinguishes a missing historical commit from an ancestry query failure.
			_, err := d.Run(ctx, "git", []string{"rev-parse", "--verify", "--quiet", c.Head + "^{commit}"}, RunOpts{Dir: dir, Env: gitEnv()})
			if err != nil {
				var ce *CommandError
				if !errors.As(err, &ce) || ce.ExitCode != 1 {
					return nil, fmt.Errorf("inspect prior provider coverage: %w", err)
				}
				r.Reason = "prior reviewed commit is absent from current history"
			} else {
				_, err = d.Run(ctx, "git", []string{"merge-base", "--is-ancestor", c.Head, pr.HeadCommit}, RunOpts{Dir: dir, Env: gitEnv()})
				if err == nil {
					r = ReviewRange{Scope: "incremental", BaseCommit: c.Head, Reason: "changes since successful provider review"}
				} else {
					var ce *CommandError
					if !errors.As(err, &ce) || ce.ExitCode != 1 {
						return nil, fmt.Errorf("verify provider coverage ancestry: %w", err)
					}
					r.Reason = "prior reviewed commit is not an ancestor of this head"
				}
			}
		}
		out[provider] = r
	}
	return out, nil
}
func validateReviewRanges(m Manifest) error {
	if m.Admission == nil {
		if len(m.ReviewRanges) > 0 {
			return fmt.Errorf("review ranges require admission")
		}
		return nil
	}
	a := m.Admission
	if a.Rejection != "" || a.RunID != m.RunID || a.Ordinal < 1 || a.Head != m.HeadCommit || a.Base != m.BaseCommit || a.Followups < 0 {
		return fmt.Errorf("run admission does not match manifest")
	}
	if len(m.ReviewRanges) != len(m.ReviewerIDs()) {
		return fmt.Errorf("review ranges do not match selected providers")
	}
	for p, r := range m.ReviewRanges {
		if !slices.Contains(m.ReviewerIDs(), p) || !validCommit(r.BaseCommit) || r.Reason == "" {
			return fmt.Errorf("invalid provider review range")
		}
		if r.Scope == "full" {
			if r.BaseCommit != m.BaseCommit {
				return fmt.Errorf("full review base differs from PR base")
			}
		} else if r.Scope == "incremental" {
			c, ok := a.Coverage[p]
			if !ok || c.Head != r.BaseCommit || c.Head == m.HeadCommit || c.Base != m.BaseCommit || c.Fingerprint != reviewprogress.Fingerprint(m.Settings, p) {
				return fmt.Errorf("incremental review does not match provider coverage")
			}
		} else {
			return fmt.Errorf("invalid review scope")
		}
	}
	return nil
}
