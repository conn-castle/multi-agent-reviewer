package reviewstatus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const resumeSuffix = ", then choose **Resume review**. Only the MAR owner or a management administrator may start this paid action."
const resumeInstructions = "No review was published. Switch to a provider account with available usage, or wait for the usage limit to reset" + resumeSuffix
const licenseResumeInstructions = "No review was published. Fix the license or seat problem above" + resumeSuffix

// Checks written by earlier releases carry these instructions.
const earlierResumeInstructions = "No review was published. Restore provider capacity" + resumeSuffix
const earlierLicenseResumeInstructions = "No review was published. Resolve licensing or seat access" + resumeSuffix

const licenseResumeDescription = "Retry after fixing the license problem"
const checkSummaryLimit = 65535

const ResumeAction = "resume_review"
const RunReviewAction = "run_review"
const runReviewDescription = "Start a manual review of this PR"

// CheckExternalID separates a GitHub attempt from its unchanged logical run.
func CheckExternalID(run string, generation int64) string {
	if generation == 0 {
		return run
	}
	return fmt.Sprintf("%s/recovery/%d", run, generation)
}

func ParseCheckExternalID(id string) (string, int64, error) {
	run, suffix, recovery := strings.Cut(id, "/recovery/")
	if !artifacts.ValidID(run) {
		return "", 0, failure.New("invalid Check run identity")
	}
	if !recovery {
		return run, 0, nil
	}
	generation, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || generation < 1 || CheckExternalID(run, generation) != id {
		return "", 0, failure.New("invalid Check recovery identity")
	}
	return run, generation, nil
}

// ReviewLimitCheck reports whether c is the original skipped Check posted when
// the automatic review limit stopped run's review. Callers verify the app.
func ReviewLimitCheck(c CheckIdentity, run string) bool {
	return c.RunID == CheckExternalID(run, 0) && c.Name == CheckName && c.Status == "completed" &&
		c.Conclusion == "skipped" && c.Output.Title == limitTitle
}

// SkippedCheckDelivery is the waiting-request delivery identity of every
// manual review requested from run's skipped review-limit Check. Sharing it
// across webhook deliveries, clicks and administrators lets the lifecycle
// receipt start at most one review per skipped Check.
func SkippedCheckDelivery(run string) string {
	sum := sha256.Sum256([]byte("skipped-check-review:" + run))
	return hex.EncodeToString(sum[:])
}

// FailedCheck reports whether c is the completed, unsuccessful Check of this
// attempt at run's review. Callers verify the app.
func FailedCheck(c CheckIdentity, run string, generation int64) bool {
	return c.RunID == CheckExternalID(run, generation) && c.Name == CheckName && c.Status == "completed" &&
		slices.Contains([]string{"failure", "action_required", "timed_out", "cancelled"}, c.Conclusion)
}

type Action struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Identifier  string `json:"identifier"`
}

// CheckIdentity reads back trusted GitHub identity; event text is never authority.
type CheckIdentity struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Output     Output `json:"output"`
	Name       string `json:"name"`
	RunID      string `json:"external_id"`
	Head       string `json:"head_sha"`
	DetailsURL string `json:"details_url"`
	App        struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"app"`
}

func (g GitHub) ReadCheck(ctx context.Context, repo string, id int64) (CheckIdentity, error) {
	var c CheckIdentity
	if id <= 0 {
		return c, failure.New("invalid Check identity")
	}
	err := g.request(ctx, "GET", fmt.Sprintf("/repos/%s/check-runs/%d", repo, id), nil, &c)
	return c, err
}

// MarkSnapshotUnavailable updates a Check whose identity the caller verified.
func (g GitHub) MarkSnapshotUnavailable(ctx context.Context, repo string, check CheckIdentity) error {
	message := stage.ErrSnapshotUnavailable.Error()
	output := check.Output
	for _, instructions := range []string{resumeInstructions, licenseResumeInstructions, earlierResumeInstructions, earlierLicenseResumeInstructions} {
		output.Summary = strings.ReplaceAll(output.Summary, instructions+"\n", "")
	}
	if !strings.Contains(output.Summary, message) {
		budget := checkSummaryLimit - len(message) - 2
		if len(output.Summary) > budget {
			for !utf8.RuneStart(output.Summary[budget]) {
				budget--
			}
			output.Summary = output.Summary[:budget]
		}
		if output.Summary != "" {
			output.Summary += "\n\n"
		}
		output.Summary += message
	}
	patch := struct {
		Actions []Action `json:"actions"`
		Output  Output   `json:"output"`
	}{Actions: []Action{}, Output: output}
	var result CheckIdentity
	logctx.Phase(ctx, "write_github_check")
	if err := g.request(ctx, "PATCH", fmt.Sprintf("/repos/%s/check-runs/%d", repo, check.ID), patch, &result); err != nil {
		return err
	}
	if result.ID != check.ID || result.App.ID != g.AppID || result.Head != check.Head || result.RunID != check.RunID || !strings.Contains(result.Output.Summary, message) {
		return failure.New("GitHub Check response did not confirm the snapshot availability update")
	}
	checkReceipt(ctx, "updated", result, "")
	return nil
}

// Published also reconciles a review accepted before Publish task history was saved.
func (g GitHub) Published(ctx context.Context, repo string, pr int, marker, head, login string) (bool, error) {
	found := false
	for page := 1; ; page++ {
		var reviews []struct {
			Body      string `json:"body"`
			State     string `json:"state"`
			Submitted string `json:"submitted_at"`
			Commit    string `json:"commit_id"`
			ID        int64  `json:"id"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := g.request(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100&page=%d", repo, pr, page), nil, &reviews); err != nil {
			return false, err
		}
		for _, r := range reviews {
			// Another author's copy of the marker is not this App's publication.
			// Only the publishing login can make the marker ambiguous.
			if strings.EqualFold(r.State, "PENDING") || r.Submitted == "" || !strings.EqualFold(r.User.Login, login) || !publish.HasExactMarker(r.Body, marker) {
				continue
			}
			if r.ID <= 0 || r.Commit != head || found {
				return false, failure.New("existing review marker has ambiguous publication identity")
			}
			found = true
		}
		if len(reviews) < 100 {
			return found, nil
		}
	}
}

// CheckActionRequest is produced only after webhook signature verification.
type CheckActionRequest struct {
	Generation     int64  `json:"generation"`
	Action         string `json:"action"`
	Identifier     string `json:"identifier"`
	Delivery       string `json:"delivery"`
	SenderID       int64  `json:"sender_id"`
	InstallationID int64  `json:"installation_id"`
	RepositoryID   int64  `json:"repository_id"`
	AppID          int64  `json:"app_id"`
	CheckID        int64  `json:"check_id"`
	RunID          string `json:"run_id"`
	Repository     string `json:"repository"`
	Head           string `json:"head"`
}

type knownCheckIDKey struct{}

// WithKnownCheckID carries an already-created or discovered GitHub Check ID
// across OfferResume without changing its function signature.
func WithKnownCheckID(ctx context.Context, id int64) context.Context {
	if id <= 0 {
		return ctx
	}
	return context.WithValue(ctx, knownCheckIDKey{}, id)
}

// KnownCheckID returns the Check ID attached by WithKnownCheckID, or 0 if unset.
func KnownCheckID(ctx context.Context) int64 {
	id, _ := ctx.Value(knownCheckIDKey{}).(int64)
	return id
}
