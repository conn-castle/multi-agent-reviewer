package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

type ReviewStart struct {
	RepositoryID int64     `json:"repository_id"`
	Repository   string    `json:"repository"`
	Pull         int       `json:"pull"`
	Input        string    `json:"input"`
	Machine      string    `json:"machine"`
	Created      time.Time `json:"created"`
}

var reviewRequestID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type reviewStartConfigError struct{ Message string }

func (e reviewStartConfigError) Error() string {
	return e.Message
}

// A browser request freezes its immutable configuration once. Every retry of
// an ambiguous start uses the same execution name and bytes, including after
// settings or deployment changes. The workflow still performs normal admission.
func (h Handler) workspaceStartReview(w http.ResponseWriter, r *http.Request, session Record) {
	if r.Method != "POST" {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	for key, values := range r.PostForm {
		if (key != "csrf" && key != "repository" && key != "pull" && key != "request") || len(values) != 1 {
			workspaceError(r, w, 400, "review_start_invalid", "Invalid review request.")
			return
		}
	}
	repos, ok := h.reviewRepositories(r, w)
	if !ok {
		return
	}
	name := r.PostForm.Get("repository")
	index := slices.IndexFunc(repos, func(repo Repository) bool { return repo.Name == name })
	if index < 0 {
		workspaceError(r, w, 403, "repository_inaccessible", "Choose a connected repository.")
		return
	}
	pull, err := strconv.Atoi(r.PostForm.Get("pull"))
	requestID := r.PostForm.Get("request")
	if err != nil || pull < 1 || strconv.Itoa(pull) != r.PostForm.Get("pull") || !reviewRequestID.MatchString(requestID) {
		workspaceError(r, w, 400, "review_start_invalid", "Choose a valid pull request and retry from its current review dialog.")
		return
	}
	if h.Settings == nil || h.Reviews.Pulls == nil || h.Reviews.Outputs == nil {
		workspaceError(r, w, 503, "review_start_unconfigured", "Review initiation is unavailable.")
		return
	}
	pk := "review-start:" + strconv.FormatInt(session.User.ID, 10)
	record, err := h.Store.Get(r.Context(), pk, requestID)
	// Only a new request checks the pull request's current state. A frozen
	// request is confirmed exactly, even if the pull request closed after it
	// was frozen or GitHub is unavailable now.
	var verified *PullRequest
	if errors.Is(err, ErrMissing) {
		current, pullErr := h.Reviews.Pulls.Current(r.Context(), name, pull)
		if pullErr != nil {
			operationFailed(r.Context(), 502, "review_pull_unverified", pullErr)
			workspaceError(r, w, 502, "review_pull_unverified", "This pull request could not be verified with GitHub. No new review was requested.")
			return
		}
		if current.State != "open" {
			workspaceError(r, w, 409, "review_pull_closed", "This pull request is closed. No new review was requested. Reopen it or choose an open pull request.")
			return
		}
		// Same predicate as the workspace snapshot's ready flag. A frozen
		// request skips it and is confirmed exactly, including after this
		// state changes. This is not billing or usage admission.
		if message, ok := h.reviewStartAllowed(r.Context()); !ok {
			workspaceError(r, w, 409, "review_not_ready", message)
			return
		}
		verified = &current
		var next Record
		next, err = h.freezeReview(r.Context(), repos[index], pull)
		if err == nil {
			err = h.Store.Create(r.Context(), pk, requestID, next)
			if errors.Is(err, ErrExists) {
				record, err = h.Store.Get(r.Context(), pk, requestID)
			} else if err == nil {
				record = next
			}
		}
	}
	if err != nil || record.ReviewStart == nil {
		var configuration reviewStartConfigError
		if errors.As(err, &configuration) {
			workspaceError(r, w, 400, "review_settings_not_ready", configuration.Error())
			return
		}
		operationFailed(r.Context(), 503, "review_start_freeze_failed", err)
		workspaceError(r, w, 503, "review_start_freeze_failed", "The review request could not be confirmed. Retry this same dialog safely.")
		return
	}
	start := record.ReviewStart
	if start.RepositoryID != repos[index].ID || start.Repository != name || start.Pull != pull || start.Machine != h.Reviews.Machine {
		workspaceError(r, w, 409, "review_start_conflict", "This request already belongs to another review. Reopen the dialog for a new request.")
		return
	}
	input, err := cloudstage.DecodeExecutionInput([]byte(start.Input))
	if err != nil || input.Bucket != h.Reviews.Bucket || input.Repository != name || input.PullNumber != pull {
		workspaceError(r, w, 503, "review_start_record_invalid", "The saved review request could not be verified.")
		return
	}
	// AWS compares these exact frozen bytes; never re-encode them.
	_, err = h.Reviews.Executions.StartExecution(r.Context(), &sfn.StartExecutionInput{StateMachineArn: aws.String(start.Machine), Name: aws.String(input.RunID), Input: aws.String(start.Input)})
	var exists *types.ExecutionAlreadyExists
	if err != nil && !errors.As(err, &exists) {
		operationFailed(r.Context(), 503, "review_start_unconfirmed", err, "run_id", input.RunID)
		workspaceError(r, w, 503, "review_start_unconfirmed", "AWS has not confirmed the start. Retry this dialog to confirm the same review; do not create a second request.")
		return
	}
	execution, err := h.Reviews.Executions.DescribeExecution(r.Context(), &sfn.DescribeExecutionInput{ExecutionArn: aws.String(strings.Replace(start.Machine, ":stateMachine:", ":execution:", 1) + ":" + input.RunID)})
	if err != nil || execution == nil || aws.ToString(execution.Input) != start.Input {
		workspaceError(r, w, 503, "review_start_unconfirmed", "The saved request was submitted, but its current execution could not be confirmed. Retry this dialog safely.")
		return
	}
	// The summary describes the frozen schedule, which the compact input
	// references by hash. Hydrate a copy; the stored bytes stay unchanged.
	hydrated := input
	if err := cloudstage.HydrateExecution(r.Context(), h.Reviews.Artifacts, &hydrated); err != nil {
		operationFailed(r.Context(), 503, "review_start_configuration_unverified", err, "run_id", input.RunID)
		workspaceError(r, w, 503, "review_start_configuration_unverified", "The review was submitted, but its frozen configuration could not be verified. Retry this dialog to confirm the same review.")
		return
	}
	summary := executionSummary(hydrated, execution)
	if verified != nil {
		// The immutable reviewed commit is not the PR's current head; it stays
		// unavailable until the run's own verified data reports it.
		summary.Title, summary.Author, summary.Branch = verified.Title, verified.Author, verified.Head
	} else {
		rows := []reviewSummary{summary}
		h.Reviews.enrich(r.Context(), rows)
		summary = rows[0]
	}
	workspaceJSON(w, 200, summary)
}

// reviewStartAllowed reports whether a new review may be frozen. It reuses
// readiness, the MAR account link and installation completion; it does not
// invent a second definition of workspace readiness.
func (h Handler) reviewStartAllowed(ctx context.Context) (string, bool) {
	p := page{}
	h.readiness(ctx, &p)
	h.dashboardNext(ctx, &p)
	installed, installationMessage := true, ""
	if h.InstallationComplete != nil {
		var err error
		installed, installationMessage, err = h.InstallationComplete(ctx)
		if err != nil {
			operationFailed(ctx, 503, "workspace_installation_status_failed", err)
			installed = false
			installationMessage = "Installation status could not be confirmed. Open installation progress to retry."
		}
	}
	if p.Ready && p.AccountLinked && installed {
		return "", true
	}
	return reviewNotReadyMessage(p, installed, installationMessage), false
}

func reviewNotReadyMessage(p page, installed bool, installationMessage string) string {
	if !installed {
		if installationMessage != "" {
			return installationMessage
		}
		return "Finish installation before starting a review."
	}
	if p.ProviderMessage != "" {
		return p.ProviderMessage
	}
	for _, provider := range p.Providers {
		if provider.Required && !provider.Connected {
			if provider.Message != "" {
				return provider.Name + " is required and is not connected. " + provider.Message
			}
			return provider.Name + " is required and is not connected."
		}
	}
	if !p.AccountLinked {
		if p.AccountConnection != "" {
			return p.AccountConnection
		}
		return "Connect your MAR account before starting a review."
	}
	if p.GitHubMessage != "" {
		return p.GitHubMessage
	}
	return "Review setup needs attention before a review can start."
}

func (h Handler) freezeReview(ctx context.Context, repo Repository, pull int) (Record, error) {
	doc, err := h.Settings.Load(ctx)
	if err != nil {
		return Record{}, err
	}
	settings, err := doc.Resolve(repo.ID)
	if err != nil {
		return Record{}, err
	}
	if err := settings.Settings.ValidateRoster(); err != nil {
		return Record{}, reviewStartConfigError{Message: err.Error()}
	}
	if len(settings.Settings.Enabled()) == 0 {
		return Record{}, reviewStartConfigError{Message: "Enable at least one reviewer for this repository in review settings before starting a review."}
	}
	outputs, err := h.Reviews.Outputs(ctx)
	if err != nil {
		return Record{}, err
	}
	if outputs.StateMachineArn != h.Reviews.Machine || outputs.Bucket != h.Reviews.Bucket {
		return Record{}, errors.New("deployed review workflow differs from management configuration")
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Settings: &settings, Repository: repo.Name, PullNumber: pull, Bucket: outputs.Bucket})
	if err != nil {
		return Record{}, err
	}
	snapshot, err := hosted.LoadDeployment(ctx, h.Reviews.Clients.SSM, outputs.DeploymentParameter)
	if err != nil {
		return Record{}, err
	}
	input.Deployment, err = deployment.Retain(ctx, h.Reviews.Artifacts, outputs.Bucket, snapshot)
	if err != nil {
		return Record{}, err
	}
	raw, err := hosted.EncodeExecution(ctx, input, h.Reviews.Artifacts)
	if err != nil {
		return Record{}, err
	}
	// Decode our own frozen schedule through the same public workflow boundary.
	if _, err := cloudstage.DecodeExecutionInput(raw); err != nil {
		return Record{}, err
	}
	if !json.Valid(raw) {
		return Record{}, errors.New("review input encoding failed")
	}
	return Record{ReviewStart: &ReviewStart{RepositoryID: repo.ID, Repository: repo.Name, Pull: pull, Input: string(raw), Machine: outputs.StateMachineArn, Created: h.now().UTC()}, Expires: h.now().Add(7 * 24 * time.Hour).Unix()}, nil
}
