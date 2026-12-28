package prepare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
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

// LFSNote tells a PR reader which changed Git LFS assets the review could not
// open. It is empty when the review range changed none. Paths that do not fit in
// limit bytes are counted, with a way to find them in the pinned review range.
func (m Manifest) LFSNote(limit int) string {
	if len(m.ChangedLFSPaths) == 0 {
		return ""
	}
	const end = "\n</details>\n\n"
	total := len(m.ChangedLFSPaths) + m.ChangedLFSOmitted
	// The PR's own diff can lack these files: an incremental range may undo them.
	omitted := func(n int) string {
		if n == 0 {
			return ""
		}
		commits := m.ReviewBase() + "..." + m.HeadCommit
		return fmt.Sprintf("- %d more not listed here to fit the size limit. They changed in [this review's range](https://github.com/%s/%s/compare/%s); in a clone that has both commits, `git diff --name-only --no-renames --text -G'^oid sha256:' %s` finds changed pointers.\n",
			n, m.Repository.Owner, m.Repository.Name, commits, commits)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Git LFS contents were not reviewed.** MAR does not download Git LFS objects. For the LFS versions of the files below, which changed in this review's range, reviewers had only the Git pointer (object ID and size). The review covers that pointer metadata and the other Git changes; having no findings says nothing about the asset contents.\n\n<details open>\n<summary>Changed Git LFS files: %d</summary>\n\n", total)
	left := total
	for _, path := range m.ChangedLFSPaths {
		item := "- " + findings.CodeSpan(path) + "\n"
		if b.Len()+len(item)+len(omitted(left-1))+len(end) > limit {
			break
		}
		b.WriteString(item)
		left--
	}
	return b.String() + omitted(left) + end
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
