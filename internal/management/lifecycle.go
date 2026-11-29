package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sf "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// Reject binding drift before using another table to prove a claim absent.
// A nil lifecycle binding keeps admitted confirmations independent of control reads.
func (h Handler) reviewClaim(ctx context.Context, binding *lifecycle.Binding, repo int64, pull int, run string) (reviewprogress.Admission, bool, error) {
	if h.Reviews == nil || h.Reviews.Claims == nil {
		return reviewprogress.Admission{}, false, errors.New("application admission storage is unavailable")
	}
	if binding != nil && h.Reviews.Claims.Table != binding.AppTable {
		return reviewprogress.Admission{}, false, errors.New("lifecycle admission table differs from the application binding")
	}
	return h.Reviews.Claims.Lookup(ctx, repo, pull, run)
}

const lifecycleReviewTTL = 30 * 24 * time.Hour

type reviewAcceptanceMode uint8

const (
	retainReview reviewAcceptanceMode = iota
	acknowledgeReceipt
	confirmNativeReview
)

func reviewAdmitted(claim reviewprogress.Admission, run string) bool {
	return claim.RunID == run && claim.Ordinal > 0 && claim.Rejection == ""
}

// acknowledgeReceipt never creates an intent. Other modes may retain only a
// fenced, unadmitted request. confirmNativeReview also lets a newly proven
// original admission confirm the caller's already verified native execution.
func (h Handler) acceptReview(w http.ResponseWriter, r *http.Request, s Record, repo Repository, pull int, delivery string, frozen *cloudstage.PrepareRequest, mode reviewAcceptanceMode) bool {
	const acceptanceUnconfirmed = "We couldn't confirm whether your review request was saved. Retry this dialog safely."
	st, e := h.Lifecycle.Store.Read(r.Context())
	if e != nil {
		workspaceError(r, w, 503, "review_acceptance_unavailable", acceptanceUnconfirmed, e)
		return true
	}
	i := lifecycle.Intent{RepositoryID: repo.ID, Repository: repo.Name, Pull: pull, SenderID: s.User.ID, InstallationID: st.Binding.InstallationID, Delivery: delivery, Kind: "manual"}
	accepted, e := h.Lifecycle.Store.Accepted(r.Context(), i)
	if e != nil {
		if reviewStartConflict(w, r, e) {
			return true
		}
		workspaceError(r, w, 503, "review_acceptance_unavailable", acceptanceUnconfirmed, e)
		return true
	}
	// Accepted delivery receipts own this UUID permanently, including after
	// replay completed. Never send it down the unrelated synchronous path.
	if !accepted && mode == acknowledgeReceipt {
		return false
	}
	if !accepted {
		if frozen == nil {
			if st.AdmissionOpen {
				return false
			}
			// A concurrent browser request may have frozen this UUID since our
			// first read. Observe it after the fence before deciding it is new.
			record, read := h.Store.Get(r.Context(), "review-start:"+userKey(s.User.ID), delivery)
			if read == nil {
				input, decode := h.frozenReviewInput(record, repo, pull)
				if decode != nil {
					if !reviewStartConflict(w, r, decode) {
						workspaceError(r, w, 503, "review_start_record_invalid", "The saved review request could not be verified.", decode)
					}
					return true
				}
				frozen = &input
			} else if !errors.Is(read, ErrMissing) {
				workspaceError(r, w, 503, "review_acceptance_unavailable", "The original review request could not be read. No new request was accepted.", read)
				return true
			}
		}
		if frozen != nil {
			if frozen.LifecycleEpoch == st.AdmissionEpoch {
				return false
			}
			// Controller closure advances the epoch in the same control write.
			// After this observation, the original input cannot acquire a new
			// claim. A prior claim must already be visible to this strong read.
			claim, claimed, read := h.reviewClaim(r.Context(), &st.Binding, repo.ID, pull, frozen.RunID)
			if read != nil {
				workspaceError(r, w, 503, "review_start_unconfirmed", "The original review's admission could not be ruled out. Retry this dialog to confirm its execution; no replacement request was saved.", read)
				return true
			}
			if claimed {
				if mode == confirmNativeReview && reviewAdmitted(claim, frozen.RunID) {
					return false
				}
				workspaceError(r, w, 409, "review_already_admitted", "This review request was already saved, but its status could not be loaded. Check review history or retry shortly. To start another review, close and reopen this dialog.")
				return true
			}
		}
		if frozen == nil {
			logctx.Phase(r.Context(), "accept_manual_review")
			e = h.Lifecycle.Store.AcceptPaused(r.Context(), i, st.AdmissionEpoch)
		} else {
			e = h.Lifecycle.Store.Accept(r.Context(), i)
		}
	}
	if e != nil {
		if errors.Is(e, lifecycle.ErrStale) && frozen == nil {
			return false // No acceptance committed; reopen through normal validation.
		}
		if reviewStartConflict(w, r, e) {
			return true
		}
		workspaceError(r, w, 503, "review_not_saved", "The request was not confirmed saved. Retry the same request safely.", e)
		return true
	}
	if h.KickReplay != nil {
		if e = h.KickReplay(r.Context()); e != nil {
			operationFailed(r.Context(), 503, "waiting_request_kick_failed", e)
		}
	}
	countCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	pending, e := h.Lifecycle.Store.PendingCount(countCtx)
	if e != nil {
		workspaceJSON(r.Context(), w, 202, map[string]any{"queued": true, "message": "Your review request is saved. Its current waiting count is unavailable."})
		return true
	}
	workspaceJSON(r.Context(), w, 202, map[string]any{"queued": true, "pending": pending, "message": "Your review request is saved in your AWS account. MAR automatically checks the latest eligible PR revision, permissions and settings before starting it."})
	return true
}
func (h Handler) ReplayIntent(ctx context.Context, i lifecycle.Intent, epoch int64) (lifecycle.ReplayResult, error) {
	result := lifecycle.ReplayResult{RepositoryID: i.RepositoryID, Pull: i.Pull}
	if h.Lifecycle == nil || h.Reviews == nil || h.Reviews.Pulls == nil {
		return result, errors.New("application replay is not configured")
	}
	st, e := h.Lifecycle.Store.Read(ctx)
	if e != nil {
		return result, e
	}
	if !st.AdmissionOpen || st.AdmissionEpoch != epoch {
		return result, errors.New("review admission changed during replay")
	}
	if st.Binding.InstallationID != i.InstallationID {
		return result, errors.New("waiting request belongs to another GitHub installation")
	}
	c, e := h.Config(ctx)
	if e != nil {
		return result, e
	}
	if i.Kind != "automatic" {
		if _, e = h.grant(ctx, c, User{ID: i.SenderID}); errors.Is(e, ErrMissing) {
			result.Skipped = true
			return result, nil
		} else if e != nil {
			return result, e
		}
	}
	readiness, e := h.Readiness(ctx)
	if e != nil {
		return result, e
	}
	var repository Repository
	for _, repo := range readiness.Repositories {
		if repo.ID == i.RepositoryID && repo.Name == i.Repository {
			repository = repo
		}
	}
	if repository.ID == 0 {
		result.Skipped = true
		return result, nil
	}
	current, e := h.Reviews.Pulls.Current(ctx, i.Repository, i.Pull)
	if e != nil {
		return result, e
	}
	if current.State != "open" {
		result.Skipped = true
		return result, nil
	}
	doc, e := h.Settings.Load(ctx)
	if e != nil {
		return result, e
	}
	settings, e := doc.Resolve(i.RepositoryID)
	if e != nil {
		return result, e
	}
	if len(settings.Settings.Enabled()) == 0 {
		result.Skipped = true
		return result, nil
	}
	if message, ready := h.reviewStartAllowed(ctx); !ready {
		return result, errors.New(message)
	}
	sum := sha256.Sum256([]byte(i.Delivery))
	pk := "lifecycle-review:" + hex.EncodeToString(sum[:])
	record, e := h.Store.Get(ctx, pk, "attempt")
	newAttempt := errors.Is(e, ErrMissing)
	if e != nil && !newAttempt {
		return result, e
	}
	if record.ReviewStart != nil {
		input, e := cloudstage.DecodeExecutionInput([]byte(record.ReviewStart.Input))
		if e != nil {
			return result, e
		}
		result.RunID = input.RunID
		_, claimed, e := h.reviewClaim(ctx, &st.Binding, i.RepositoryID, i.Pull, input.RunID)
		if e != nil {
			return result, e
		}
		if claimed {
			return result, nil
		}
		arn := strings.Replace(record.ReviewStart.Machine, ":stateMachine:", ":execution:", 1) + ":" + input.RunID
		native, e := h.Reviews.Executions.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
		var missing *sf.ExecutionDoesNotExist
		if e != nil && !errors.As(e, &missing) {
			return result, e
		}
		if input.LifecycleEpoch != epoch {
			newAttempt = true
		} else if errors.As(e, &missing) || (native != nil && native.Status != sf.ExecutionStatusRunning && native.Status != sf.ExecutionStatusPendingRedrive) {
			return result, errors.New("saved review ended before admission; inspect its execution diagnostics or submit a new manual request")
		}
	}
	if newAttempt {
		next, e := h.freezeReviewMode(ctx, repository, i.Pull, i.Kind == "automatic", epoch)
		if e != nil {
			return result, e
		}
		next.Expires = h.now().Add(lifecycleReviewTTL).Unix() // Outlive 7-day review-start and multi-day recovery while bounding table growth.
		if record.ReviewStart == nil {
			e = h.Store.Create(ctx, pk, "attempt", next)
		} else {
			replace, ok := h.Store.(interface {
				Replace(context.Context, string, string, Record, Record) error
			})
			if !ok {
				return result, errors.New("replay store cannot conditionally replace a terminated unadmitted attempt")
			}
			e = replace.Replace(ctx, pk, "attempt", record, next)
		}
		if errors.Is(e, ErrExists) {
			record, e = h.Store.Get(ctx, pk, "attempt")
		} else if e == nil {
			record = next
		}
		if e != nil {
			return result, e
		}
	}
	if record.ReviewStart == nil {
		return result, errors.New("waiting request has no frozen native attempt")
	}
	input, e := cloudstage.DecodeExecutionInput([]byte(record.ReviewStart.Input))
	if e != nil {
		return result, e
	}
	result.RunID = input.RunID
	logctx.Phase(logctx.ReviewExecution(ctx, logctx.ExecutionFor(record.ReviewStart.Machine, input.RunID)), "launch_replayed_review")
	_, e = h.Reviews.Executions.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(record.ReviewStart.Machine), Name: aws.String(input.RunID), Input: aws.String(record.ReviewStart.Input)})
	var exists *sf.ExecutionAlreadyExists
	if e != nil && !errors.As(e, &exists) {
		return result, e
	}
	return result, nil
}

// ReportLifecycle uses the existing installation-scoped report credential in the
// application. The independent controller never receives that credential.
func (h Handler) ReportLifecycle(ctx context.Context) error {
	if h.Lifecycle == nil || h.Licensing == nil || h.Readiness == nil {
		return errors.New("installation update reporting is not configured")
	}
	st, e := h.Lifecycle.Store.Read(ctx)
	if e != nil {
		return e
	}
	if !st.AdmissionOpen || st.Binding.Setup {
		return nil
	}
	summary, e := h.Lifecycle.Summary(ctx)
	if e != nil {
		return e
	}
	installed, e := h.Readiness(ctx)
	if e != nil {
		return e
	}
	if !summary.AdmissionOpen || summary.Blocker != "" {
		return h.Licensing.ReportDetails(ctx, installed.Account)
	}
	return h.Licensing.ReportDetails(ctx, installed.Account, licensing.UpdateDetails{LifecycleURL: summary.URL, InstalledVersion: summary.Installed, AvailableVersion: summary.Available, VersionChecked: summary.Checked})
}
