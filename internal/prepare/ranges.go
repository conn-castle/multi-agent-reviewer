package prepare

import (
	"context"
	"errors"
	"fmt"
)

type ReviewRange struct {
	Scope      string `json:"scope"`
	BaseCommit string `json:"base_commit"`
	Reason     string `json:"reason"`
}

func (m Manifest) ReviewBase() string {
	if m.ReviewRange != nil {
		return m.ReviewRange.BaseCommit
	}
	return m.BaseCommit
}

func reviewRange(ctx context.Context, d Deps, req Request, pr resolvedPR, dir string) (*ReviewRange, error) {
	if req.Admission == nil {
		return nil, nil
	}
	r := &ReviewRange{Scope: "full", BaseCommit: pr.BaseCommit, Reason: "no prior successful review"}
	c := req.Admission.Checkpoint
	switch {
	case c == nil:
	case c.Base != pr.BaseCommit:
		r.Reason = "PR base changed"
	case c.Head == pr.HeadCommit:
		r.Reason = "same head already reviewed"
	default:
		if !validCommit(c.Head) {
			return nil, fmt.Errorf("stored checkpoint commit is invalid")
		}
		_, err := d.Run(ctx, "git", []string{"rev-parse", "--verify", "--quiet", c.Head + "^{commit}"}, RunOpts{Dir: dir, Env: gitEnv()})
		if err != nil {
			var ce *CommandError
			if !errors.As(err, &ce) || ce.ExitCode != 1 {
				return nil, fmt.Errorf("inspect prior review checkpoint: %w", err)
			}
			r.Reason = "prior reviewed commit is absent from current history"
		} else {
			_, err = d.Run(ctx, "git", []string{"merge-base", "--is-ancestor", c.Head, pr.HeadCommit}, RunOpts{Dir: dir, Env: gitEnv()})
			if err == nil {
				r = &ReviewRange{Scope: "incremental", BaseCommit: c.Head, Reason: "changes since successful review"}
			} else {
				var ce *CommandError
				if !errors.As(err, &ce) || ce.ExitCode != 1 {
					return nil, fmt.Errorf("verify review checkpoint ancestry: %w", err)
				}
				r.Reason = "prior reviewed commit is not an ancestor of this head"
			}
		}
	}
	return r, nil
}

func validateReviewRange(m Manifest) error {
	if m.Admission == nil {
		if m.ReviewRange != nil {
			return fmt.Errorf("review range requires admission")
		}
		return nil
	}
	a := m.Admission
	if a.Rejection != "" || a.RunID != m.RunID || a.Ordinal < 1 || a.Head != m.HeadCommit || a.Base != m.BaseCommit || a.Followups < 0 {
		return fmt.Errorf("run admission does not match manifest")
	}
	r := m.ReviewRange
	if r == nil || !validCommit(r.BaseCommit) || r.Reason == "" {
		return fmt.Errorf("invalid review range")
	}
	switch r.Scope {
	case "full":
		if r.BaseCommit != m.BaseCommit {
			return fmt.Errorf("full review base differs from PR base")
		}
	case "incremental":
		c := a.Checkpoint
		if c == nil || c.Head != r.BaseCommit || c.Head == m.HeadCommit || c.Base != m.BaseCommit {
			return fmt.Errorf("incremental review does not match checkpoint")
		}
	default:
		return fmt.Errorf("invalid review scope")
	}
	return nil
}
