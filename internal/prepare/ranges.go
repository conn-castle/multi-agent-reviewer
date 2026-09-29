package prepare

import (
	"context"
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// SharedCheckpointNote explains incremental coverage wherever a range is shown.
const SharedCheckpointNote = "The shared review checkpoint advances when any one reviewer succeeds, so a reviewer that failed or was added since then does not separately review the earlier changes."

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
	r := &ReviewRange{Scope: "full", BaseCommit: pr.BaseCommit, Reason: "no shared review checkpoint for this PR"}
	c := req.Admission.Checkpoint
	switch {
	case c == nil:
	case c.Base != pr.BaseCommit:
		r.Reason = "PR base changed"
	case c.Head == pr.HeadCommit:
		r.Reason = "same head already reviewed"
	default:
		if !validCommit(c.Head) {
			return nil, failure.New("stored checkpoint commit is invalid")
		}
		_, err := d.Run(ctx, "git", []string{"rev-parse", "--verify", "--quiet", c.Head + "^{commit}"}, RunOpts{Dir: dir, Env: gitEnv()})
		if err != nil {
			var ce *CommandError
			if !errors.As(err, &ce) || ce.ExitCode != 1 {
				return nil, failure.Wrap("prior review checkpoint could not be inspected", err)
			}
			r.Reason = "prior reviewed commit is absent from current history"
		} else {
			_, err = d.Run(ctx, "git", []string{"merge-base", "--is-ancestor", c.Head, pr.HeadCommit}, RunOpts{Dir: dir, Env: gitEnv()})
			if err == nil {
				r = &ReviewRange{Scope: "incremental", BaseCommit: c.Head, Reason: "changes since the shared review checkpoint"}
			} else {
				var ce *CommandError
				if !errors.As(err, &ce) || ce.ExitCode != 1 {
					return nil, failure.Wrap("review checkpoint ancestry could not be verified", err)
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
			return failure.New("review range requires admission")
		}
		return nil
	}
	a := m.Admission
	if a.Rejection != "" || a.RunID != m.RunID || a.Ordinal < 1 || a.Head != m.HeadCommit || a.Base != m.BaseCommit || a.Followups < 0 {
		return failure.New("run admission does not match manifest")
	}
	r := m.ReviewRange
	if r == nil || !validCommit(r.BaseCommit) || r.Reason == "" {
		return failure.New("invalid review range")
	}
	switch r.Scope {
	case "full":
		if r.BaseCommit != m.BaseCommit {
			return failure.New("full review base differs from PR base")
		}
	case "incremental":
		c := a.Checkpoint
		if c == nil || c.Head != r.BaseCommit || c.Head == m.HeadCommit || c.Base != m.BaseCommit {
			return failure.New("incremental review does not match checkpoint")
		}
	default:
		return failure.New("invalid review scope")
	}
	return nil
}
