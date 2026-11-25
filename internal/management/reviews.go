package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type ReviewHistory interface {
	List(context.Context, postgres.HistoryQuery) ([]postgres.Record, error)
	// Recorded reports which run IDs have finalized history.
	Recorded(context.Context, []string) (map[string]bool, error)
}

// reviewHistoryError reports a resuming database as a retryable loading state;
// every other history read failure keeps its unavailable message.
func reviewHistoryError(r *http.Request, w http.ResponseWriter, err error, message string) {
	var resuming *rdsdatatypes.DatabaseResumingException
	if errors.As(err, &resuming) {
		w.Header().Set("Retry-After", "5")
		workspaceError(r, w, 503, "review_history_loading", "Loading your reviews…", err)
		return
	}
	workspaceError(r, w, 503, "review_history_unavailable", message, err)
}

type PullRequest struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Repo   string `json:"repo"`
	Author string `json:"author"`
	Head   string `json:"head"`
	State  string `json:"state"`
}
type PullRequests interface {
	List(context.Context, string) ([]PullRequest, error)
	// Get may return recently cached display metadata.
	Get(context.Context, string, int) (PullRequest, error)
	// Current confirms the pull request with GitHub before an action.
	Current(context.Context, string, int) (PullRequest, error)
}
type ReviewService struct {
	// Claims is bound to the application table independently of lifecycle
	// control, so admitted reviews remain confirmable during metadata outages.
	Claims          *reviewprogress.DynamoStore
	History         ReviewHistory
	Executions      hosted.SFNAPI
	Artifacts       artifacts.Store
	Pulls           PullRequests
	Bucket, Machine string
	Outputs         func(context.Context) (hosted.Outputs, error)
	Clients         hosted.Clients
	counts          verifiedCounts
	inputs          frozenInputs
}

// frozenInputs memoizes each execution's hash-verified, hydrated input by
// execution ARN. Step Functions inputs are immutable, so repeated list polls
// need no DescribeExecution or S3 read. It holds no authorization decision:
// every request filters rows against the current repository set.
type frozenInputs struct {
	mu     sync.Mutex
	values map[string]cloudstage.PrepareRequest
}

const maxFrozenInputs = 512

func (f *frozenInputs) get(arn string) (cloudstage.PrepareRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.values[arn]
	return req, ok
}

func (f *frozenInputs) put(arn string, req cloudstage.PrepareRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.values == nil || len(f.values) >= maxFrozenInputs {
		f.values = map[string]cloudstage.PrepareRequest{}
	}
	f.values[arn] = req
}

// verifiedCounts memoizes finding counts derived from immutable, hash-verified
// artifacts, keyed by those artifacts' identities. It is bounded and only
// holds counts whose attribution evidence verified, never fallback counts.
type verifiedCounts struct {
	mu     sync.Mutex
	values map[string]int
}

const maxVerifiedCounts = 512

func (c *verifiedCounts) get(key string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, ok := c.values[key]
	return value, ok
}

func (c *verifiedCounts) put(key string, value int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.values == nil || len(c.values) >= maxVerifiedCounts {
		c.values = map[string]int{}
	}
	c.values[key] = value
}

type reviewSummary struct {
	RepositoryID  int64      `json:"-"`
	ID            string     `json:"id"`
	Execution     string     `json:"execution,omitempty"`
	Number        int        `json:"number"`
	Title         string     `json:"title"`
	Repo          string     `json:"repo"`
	Branch        string     `json:"branch"`
	Author        string     `json:"author"`
	State         string     `json:"state"`
	Findings      *int       `json:"findings"`
	StartedAt     time.Time  `json:"startedAt"`
	CompletedAt   *time.Time `json:"completedAt,omitempty"`
	Duration      string     `json:"duration"`
	Agents        []string   `json:"agents"`
	Commit        string     `json:"commit"`
	Progress      string     `json:"progress"`
	GitHubURL     string     `json:"githubURL"`
	Configuration string     `json:"configuration"`
}
type reviewAgent struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
	State     string `json:"state"`
	Duration  string `json:"duration"`
	Message   string `json:"message"`
}
type reviewSource struct {
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Body     string `json:"body"`
}
type reviewFinding struct {
	ID       string         `json:"id"`
	Priority string         `json:"priority"`
	Title    string         `json:"title"`
	File     string         `json:"file"`
	Line     int            `json:"line"`
	Body     string         `json:"body"`
	Sources  []reviewSource `json:"sources"`
}
type reviewDetail struct {
	Review   reviewSummary   `json:"review"`
	Agents   []reviewAgent   `json:"agents"`
	Findings []reviewFinding `json:"findings"`
	Message  string          `json:"message"`
}
type reviewCursor struct {
	Time   time.Time `json:"time"`
	ID     string    `json:"id"`
	Active string    `json:"active,omitempty"`
	Scope  string    `json:"scope"`
}

func (h Handler) reviewRepositories(r *http.Request, w http.ResponseWriter) ([]Repository, bool) {
	if h.Reviews == nil || h.Readiness == nil {
		workspaceError(r, w, 503, "reviews_unconfigured", "Reviews are unavailable in this installation.")
		return nil, false
	}
	installation, err := h.Readiness(r.Context())
	if err != nil {
		operationFailed(r.Context(), 502, "reviews_repository_check_failed", err)
		workspaceError(r, w, 502, "reviews_repository_check_failed", "GitHub repository access could not be verified. Retry shortly.")
		return nil, false
	}
	if installation.Incomplete {
		workspaceError(r, w, 503, "reviews_repository_list_incomplete", "GitHub repository access is incomplete. Reload after GitHub access has been checked.")
		return nil, false
	}
	return installation.Repositories, true
}

func historySummary(rec postgres.Record) reviewSummary {
	r := rec.Run
	state, progress := "complete", "Review published"
	if r.ConsolidationOutcome != "success" || r.GitHubReviewURL == "" {
		state, progress = "interrupted", "Review did not finish publishing. Open the GitHub Check for recovery."
	}
	agents := []string{}
	for _, a := range rec.Attempts {
		if a.Stage == "provider" {
			if !slices.Contains(agents, providerNames[a.Scope]) {
				agents = append(agents, providerNames[a.Scope])
			}
			if a.Outcome != "success" {
				state, progress = "interrupted", "One or more reviewers were unavailable. Open the GitHub Check for details and recovery."
			}
		}
	}
	var end *time.Time
	duration := "Unavailable"
	if !r.PublishCompletedAt.IsZero() {
		final := r.PublishCompletedAt
		end = &final
		duration = reviewDuration(final.Sub(r.PreparedAt))
	}
	return reviewSummary{ID: r.RunID, RepositoryID: r.RepositoryID, Number: int(r.PullRequest), Title: fmt.Sprintf("Pull request #%d", r.PullRequest), Repo: r.RepositoryOwner + "/" + r.RepositoryName, State: state, StartedAt: r.PreparedAt, CompletedAt: end, Duration: duration, Agents: agents, Commit: r.HeadCommit, Progress: progress, GitHubURL: fmt.Sprintf("https://github.com/%s/%s/pull/%d/checks", r.RepositoryOwner, r.RepositoryName, r.PullRequest), Configuration: "Frozen run configuration"}
}
func reviewDuration(d time.Duration) string {
	if d < 0 {
		return "Unavailable"
	}
	return d.Round(time.Second).String()
}

// active lists running executions.
func (s *ReviewService) active(ctx context.Context, token string, since time.Time) ([]reviewSummary, string, int, error) {
	return s.executions(ctx, types.ExecutionStatusRunning, token, since)
}

// stoppedStatuses end a workflow without success. A review that stops before
// its Publish task runs, such as a failed preparation, has no history record.
var stoppedStatuses = []types.ExecutionStatus{types.ExecutionStatusFailed, types.ExecutionStatusTimedOut, types.ExecutionStatusAborted}

// stopped lists the most recent page of each stopped status; more reports
// that older stopped executions exist beyond those pages.
func (s *ReviewService) stopped(ctx context.Context, since time.Time) (rows []reviewSummary, more bool, unreadable int, err error) {
	for _, status := range stoppedStatuses {
		found, next, failed, err := s.executions(ctx, status, "", since)
		if err != nil {
			return nil, false, 0, err
		}
		rows, unreadable, more = append(rows, found...), unreadable+failed, more || next != ""
	}
	return rows, more, unreadable, nil
}

// executions lists one page of executions with status. A listing failure or
// an ended request is an error. One execution that cannot be read is
// reported in unreadable, with a structured log record, and does not hide the
// executions that verified.
func (s *ReviewService) executions(ctx context.Context, status types.ExecutionStatus, token string, since time.Time) (rows []reviewSummary, next string, unreadable int, err error) {
	out, err := s.Executions.ListExecutions(ctx, &sfn.ListExecutionsInput{StateMachineArn: aws.String(s.Machine), StatusFilter: status, MaxResults: 100, NextToken: optionalString(token)})
	if err != nil {
		return nil, "", 0, err
	}
	// Executions that started before the selected period are never shown, so
	// they are not described or read. The caller's filter stays authoritative.
	items := make([]types.ExecutionListItem, 0, len(out.Executions))
	for _, e := range out.Executions {
		if since.IsZero() || !aws.ToTime(e.StartDate).Before(since) {
			items = append(items, e)
		}
	}
	found := make([]reviewSummary, len(items))
	errs := make([]error, len(found))
	slots := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, e := range items {
		wg.Add(1)
		go func(i int, e types.ExecutionListItem) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				errs[i] = ctx.Err()
				return
			}
			defer func() { <-slots }()
			req, err := s.frozenInput(ctx, aws.ToString(e.ExecutionArn))
			if err != nil {
				errs[i] = err
				return
			}
			// The list item carries the current status and times.
			found[i] = executionSummary(req, &sfn.DescribeExecutionOutput{ExecutionArn: e.ExecutionArn, Status: e.Status, StartDate: e.StartDate, StopDate: e.StopDate})
		}(i, e)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, "", 0, ctx.Err()
	}
	for i, err := range errs {
		if err != nil {
			unreadable++
			operationFailed(ctx, 502, "review_execution_unreadable", err, "execution_name", aws.ToString(items[i].Name), "execution_status", string(status))
			continue
		}
		rows = append(rows, found[i])
	}
	return rows, aws.ToString(out.NextToken), unreadable, nil
}

func (s *ReviewService) frozenInput(ctx context.Context, arn string) (cloudstage.PrepareRequest, error) {
	if req, ok := s.inputs.get(arn); ok {
		return req, nil
	}
	execution, err := s.Executions.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	if err != nil {
		return cloudstage.PrepareRequest{}, err
	}
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(execution.Input)))
	if err != nil || req.Bucket != s.Bucket {
		return cloudstage.PrepareRequest{}, errors.New("review execution identity is invalid")
	}
	if err = cloudstage.HydrateExecution(ctx, s.Artifacts, &req); err != nil {
		return cloudstage.PrepareRequest{}, err
	}
	s.inputs.put(arn, req)
	return req, nil
}

// authorizedRow applies the current repository set: by the frozen repository
// ID when the run recorded one, by name only for runs without frozen settings.
func authorizedRow(row reviewSummary, ids []int64, names map[string]bool) bool {
	if row.RepositoryID != 0 {
		return slices.Contains(ids, row.RepositoryID)
	}
	return names[row.Repo]
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}
func executionSummary(req cloudstage.PrepareRequest, e *sfn.DescribeExecutionOutput) reviewSummary {
	agents := []string{}
	for _, p := range req.Providers {
		if !slices.Contains(agents, providerNames[p.Provider]) {
			agents = append(agents, providerNames[p.Provider])
		}
	}
	r := reviewSummary{ID: req.RunID, Execution: aws.ToString(e.ExecutionArn), Number: req.PullNumber, Title: fmt.Sprintf("Pull request #%d", req.PullNumber), Repo: req.Repository, State: "running", StartedAt: aws.ToTime(e.StartDate), Duration: reviewDuration(time.Since(aws.ToTime(e.StartDate))), Agents: agents, Progress: "Review workflow running", GitHubURL: fmt.Sprintf("https://github.com/%s/pull/%d/checks", req.Repository, req.PullNumber), Configuration: "Frozen run configuration"}
	if req.Settings != nil {
		r.RepositoryID = req.Settings.RepositoryID
	}
	if e.Status != types.ExecutionStatusRunning {
		r.State = "interrupted"
		r.Progress = "Workflow stopped. Check GitHub for the published result or recovery."
		r.CompletedAt = e.StopDate
		if e.StopDate != nil {
			r.Duration = reviewDuration(e.StopDate.Sub(r.StartedAt))
		}
	}
	return r
}

func (h Handler) workspaceReviews(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	repos, ok := h.reviewRepositories(r, w)
	if !ok {
		return
	}
	ids := []int64{}
	names := map[string]bool{}
	query := r.URL.Query()
	scope := query.Get("repo")
	for _, repo := range repos {
		if scope == "" || scope == "all" || scope == repo.Name {
			ids = append(ids, repo.ID)
			names[repo.Name] = true
		}
	}
	if scope != "" && scope != "all" && len(ids) == 0 {
		workspaceError(r, w, 403, "repository_inaccessible", "Choose a connected repository.")
		return
	}
	tab := query.Get("tab")
	if tab == "" {
		tab = "all"
	}
	if tab != "all" && tab != "running" && tab != "attention" {
		workspaceError(r, w, 400, "review_filter_invalid", "Choose a valid review filter.")
		return
	}
	period := query.Get("period")
	var since time.Time
	if period != "all" {
		if period == "" {
			period = "7"
		}
		days, err := strconv.Atoi(period)
		if err != nil || (days != 1 && days != 7 && days != 30 && days != 90) {
			workspaceError(r, w, 400, "review_period_invalid", "Choose a valid review period.")
			return
		}
		since = h.now().Add(-time.Duration(days) * 24 * time.Hour)
	}
	search := strings.TrimSpace(query.Get("search"))
	if len(search) > 200 {
		workspaceError(r, w, 400, "review_search_invalid", "Search is limited to 200 characters.")
		return
	}
	visible := func(row reviewSummary) bool {
		return authorizedRow(row, ids, names) && (since.IsZero() || !row.StartedAt.Before(since)) && (search == "" || strings.Contains(strings.ToLower(row.Repo+" #"+strconv.Itoa(row.Number)), strings.ToLower(search)))
	}
	fingerprint := digest(scope + "\n" + tab + "\n" + period + "\n" + search)
	cursor := reviewCursor{Scope: fingerprint}
	if raw := query.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(data) > 4096 || json.Unmarshal(data, &cursor) != nil || cursor.Scope != fingerprint || cursor.ID != "" && !artifacts.ValidID(cursor.ID) {
			workspaceError(r, w, 400, "review_cursor_invalid", "Reload the review list to continue paging.")
			return
		}
	}
	rows := []reviewSummary{}
	messages := []string{}
	activeIncomplete := false
	next := reviewCursor{Scope: fingerprint}
	if cursor.Time.IsZero() && tab != "attention" {
		active, token, unreadable, err := h.Reviews.active(r.Context(), cursor.Active, since)
		// Running has no other source, and an ended request is not partial
		// data. Elsewhere completed history stays useful, explicitly flagged.
		if err != nil && (tab == "running" || r.Context().Err() != nil) {
			operationFailed(r.Context(), 502, "active_reviews_unavailable", err)
			workspaceError(r, w, 502, "active_reviews_unavailable", "Active review state could not be read. Retry shortly.")
			return
		}
		if err != nil {
			operationFailed(r.Context(), 502, "active_reviews_unavailable", err)
			activeIncomplete = true
			messages = append(messages, "Active review status is unavailable, so reviews in progress are not shown. Completed history is current; retry shortly.")
		}
		if unreadable > 0 {
			activeIncomplete = true
			messages = append(messages, fmt.Sprintf("%d active %s could not be read and %s not shown. Retry shortly or check the pull request in GitHub.", unreadable, map[bool]string{true: "review", false: "reviews"}[unreadable == 1], map[bool]string{true: "is", false: "are"}[unreadable == 1]))
		}
		for _, row := range active {
			if visible(row) {
				rows = append(rows, row)
			}
		}
		if token != "" {
			if tab == "running" {
				next.Active = token
			} else {
				messages = append(messages, "More than 100 reviews are active. Open Running to page through all active reviews.")
			}
		}
	}
	// Reviews that stopped before their Publish task recorded history exist only
	// as stopped workflow executions; show them with the first history page.
	var stopped []reviewSummary
	if cursor.Time.IsZero() && tab != "running" {
		found, more, unreadable, err := h.Reviews.stopped(r.Context(), since)
		if err != nil && r.Context().Err() != nil {
			operationFailed(r.Context(), 502, "stopped_reviews_unavailable", err)
			workspaceError(r, w, 502, "stopped_reviews_unavailable", "Review workflow state could not be read. Retry shortly.")
			return
		}
		if err != nil {
			operationFailed(r.Context(), 502, "stopped_reviews_unavailable", err)
			activeIncomplete = true
			messages = append(messages, "Stopped review workflows could not be read, so reviews that ended before recording results are not shown. Retry shortly.")
		}
		if unreadable > 0 {
			activeIncomplete = true
			messages = append(messages, fmt.Sprintf("%d stopped review %s could not be read and %s not shown. Check the pull request in GitHub.", unreadable, map[bool]string{true: "workflow", false: "workflows"}[unreadable == 1], map[bool]string{true: "is", false: "are"}[unreadable == 1]))
		}
		if more {
			messages = append(messages, "Only the 100 most recent stopped workflows of each kind are checked for reviews without recorded results.")
		}
		seen := map[string]bool{}
		for _, row := range rows {
			seen[row.ID] = true
		}
		for _, row := range found {
			if visible(row) && !seen[row.ID] {
				seen[row.ID] = true
				row.Progress = "Review stopped before its results were recorded. Open the GitHub Check for details and recovery."
				stopped = append(stopped, row)
			}
		}
	}
	completed := map[string]postgres.Record{}
	if tab != "running" {
		records, err := h.Reviews.History.List(r.Context(), postgres.HistoryQuery{Repositories: ids, Since: since, Before: cursor.Time, BeforeID: cursor.ID, Search: search, Attention: tab == "attention"})
		if errors.Is(err, postgres.ErrHistoryUninitialized) {
			messages = append(messages, "Completed history will appear after the first review finishes.")
			err = nil
		}
		if err != nil {
			reviewHistoryError(r, w, err, "Review history could not be read. Retry shortly.")
			return
		}
		if len(records) > 25 {
			last := records[24].Run
			next.Time, next.ID = last.PreparedAt, last.RunID
			records = records[:25]
		}
		activeIDs := map[string]bool{}
		for _, row := range rows {
			activeIDs[row.ID] = true
		}
		for _, rec := range records {
			if !activeIDs[rec.Run.RunID] {
				rows = append(rows, historySummary(rec))
				completed[rec.Run.RunID] = rec
			}
		}
		runIDs := make([]string, 0, len(stopped))
		for _, row := range stopped {
			runIDs = append(runIDs, row.ID)
		}
		recorded, err := h.Reviews.History.Recorded(r.Context(), runIDs)
		if err != nil {
			reviewHistoryError(r, w, err, "Review history could not be read. Retry shortly.")
			return
		}
		for _, row := range stopped {
			// A recorded run is shown from its history, on whichever page.
			if !recorded[row.ID] {
				rows = append(rows, row)
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].StartedAt.After(rows[j].StartedAt) })
	unverified, unattributed := h.Reviews.countFindings(r.Context(), rows, completed)
	if r.Context().Err() != nil {
		// Counts not computed before the deadline are not presented as data.
		workspaceError(r, w, 503, "review_findings_count_timed_out", "Review findings could not be verified in time. Retry shortly.", r.Context().Err())
		return
	}
	if unverified > 0 || unattributed > 0 {
		if unverified > 0 {
			messages = append(messages, fmt.Sprintf("Findings counts for %d %s could not be verified and are not shown. Open the review or GitHub for its published findings.", unverified, map[bool]string{true: "review", false: "reviews"}[unverified == 1]))
		}
		if unattributed > 0 {
			messages = append(messages, fmt.Sprintf("%d published %s no verified consolidation evidence, so %s findings count is not shown. Open the review for its published summary and comments.", unattributed, map[bool]string{true: "review has", false: "reviews have"}[unattributed == 1], map[bool]string{true: "its", false: "their"}[unattributed == 1]))
		}
	}
	h.Reviews.enrich(r.Context(), rows)
	nextCursor := ""
	if !next.Time.IsZero() || next.Active != "" {
		data, _ := json.Marshal(next)
		nextCursor = base64.RawURLEncoding.EncodeToString(data)
	}
	workspaceJSON(r.Context(), w, 200, struct {
		Reviews          []reviewSummary `json:"reviews"`
		NextCursor       string          `json:"nextCursor"`
		Message          string          `json:"message"`
		ActiveIncomplete bool            `json:"activeIncomplete"`
	}{rows, nextCursor, strings.Join(messages, " "), activeIncomplete})
}

// countFindings fills Findings for displayed completed rows from the same
// verified artifacts as the review detail. A row that cannot be verified, or
// whose published review has no verified consolidation evidence, keeps a null
// count; it never fails the page or receives a guess. It returns how many
// rows failed verification and how many lacked consolidation evidence.
func (s *ReviewService) countFindings(ctx context.Context, rows []reviewSummary, completed map[string]postgres.Record) (unverified, unattributed int) {
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range rows {
		rec, ok := completed[rows[i].ID]
		if !ok {
			continue
		}
		wg.Add(1)
		go func(i int, rec postgres.Record) {
			defer wg.Done()
			acquired := false
			select {
			case slots <- struct{}{}:
				acquired = true
			case <-ctx.Done():
			}
			if acquired {
				defer func() { <-slots }()
			}
			if ctx.Err() != nil {
				// Not counted before the deadline: unverified, never omitted.
				mu.Lock()
				unverified++
				mu.Unlock()
				return
			}
			count, published, err := s.findingCount(ctx, rec)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				operationFailed(ctx, 503, "review_findings_count_unverified", err, "run_id", rec.Run.RunID)
				unverified++
			case published && count == nil:
				unattributed++
			}
			rows[i].Findings = count
		}(i, rec)
	}
	wg.Wait()
	return unverified, unattributed
}

// findingCount reports a run's verified total, and whether the run has a
// published review at all. It memoizes only verified totals, which depend
// solely on the immutable artifacts named in the key; an unavailable count is
// never memoized, so it is never served as zero.
func (s *ReviewService) findingCount(ctx context.Context, rec postgres.Record) (*int, bool, error) {
	attempt, ok := publishedAttempt(rec)
	if !ok {
		return nil, false, nil
	}
	key := strings.Join([]string{rec.Run.RunID, rec.Run.RunManifestSHA256, attempt.AttemptID, attempt.ManifestSHA256}, "/")
	if count, ok := s.counts.get(key); ok {
		return &count, true, nil
	}
	published, err := s.verifiedFindings(ctx, rec)
	if err != nil {
		return nil, true, err
	}
	if published.Count != nil {
		s.counts.put(key, *published.Count)
	}
	return published.Count, true, nil
}

func (s *ReviewService) enrich(ctx context.Context, rows []reviewSummary) {
	if s.Pulls == nil {
		return
	}
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			pr, err := s.Pulls.Get(ctx, rows[i].Repo, rows[i].Number)
			if err == nil {
				rows[i].Title, rows[i].Author, rows[i].Branch = pr.Title, pr.Author, pr.Head
			} else {
				operationFailed(ctx, 502, "review_pull_metadata_unavailable", err, "run_id", rows[i].ID)
				rows[i].Title += " · title unavailable"
				rows[i].Author = "Author unavailable"
				rows[i].Branch = "Branch unavailable"
			}
		}(i)
	}
	wg.Wait()
}

func (h Handler) workspacePulls(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	repos, ok := h.reviewRepositories(r, w)
	if !ok {
		return
	}
	name := r.URL.Query().Get("repository")
	if !slices.ContainsFunc(repos, func(repo Repository) bool { return repo.Name == name }) {
		workspaceError(r, w, 403, "repository_inaccessible", "Choose a connected repository.")
		return
	}
	if h.Reviews.Pulls == nil {
		workspaceError(r, w, 503, "pull_requests_unconfigured", "Pull requests are unavailable.")
		return
	}
	pulls, err := h.Reviews.Pulls.List(r.Context(), name)
	if err != nil {
		operationFailed(r.Context(), 502, "pull_requests_unavailable", err)
		workspaceError(r, w, 502, "pull_requests_unavailable", "GitHub pull requests could not be loaded. Retry shortly.")
		return
	}
	workspaceJSON(r.Context(), w, 200, struct {
		Pulls []PullRequest `json:"pulls"`
	}{pulls})
}

func (s *ReviewService) verified(ctx context.Context, run string, id manifests.ObjectIdentity, limit int64) ([]byte, error) {
	if id.SizeBytes < 1 || id.SizeBytes > limit {
		return nil, errors.New("review artifact exceeds its limit")
	}
	key, err := artifacts.RunKey(run, id.Path)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	if err := s.Artifacts.GetVerified(ctx, s.Bucket, key, &body, id.SizeBytes, id.SHA256); err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}

func (h Handler) workspaceReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		workspaceError(r, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	repos, ok := h.reviewRepositories(r, w)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/workspace/reviews/")
	if !artifacts.ValidID(id) {
		workspaceError(r, w, 404, "review_not_found", "Review not found.")
		return
	}
	if r.URL.Query().Get("execution") != "" {
		h.workspaceActiveReview(w, r, id, repos)
		return
	}
	ids := []int64{}
	for _, repo := range repos {
		ids = append(ids, repo.ID)
	}
	records, err := h.Reviews.History.List(r.Context(), postgres.HistoryQuery{Repositories: ids, RunID: id})
	if errors.Is(err, postgres.ErrHistoryUninitialized) {
		err = nil
	}
	if err != nil {
		reviewHistoryError(r, w, err, "Review history could not be read. Retry shortly.")
		return
	}
	if len(records) == 0 {
		h.workspaceActiveReview(w, r, id, repos)
		return
	}
	if len(records) != 1 {
		workspaceError(r, w, 503, "review_history_invalid", "Review identity could not be confirmed.")
		return
	}
	rec := records[0]
	published, err := h.Reviews.verifiedFindings(r.Context(), rec)
	if errors.Is(err, errRunUnverified) {
		workspaceError(r, w, 503, "review_artifact_invalid", "The review's immutable configuration could not be verified.")
		return
	}
	if err != nil {
		workspaceError(r, w, 503, "review_artifact_invalid", "The published findings could not be verified. Retry or open the GitHub Check.")
		return
	}
	detail := reviewDetail{Review: historySummary(rec), Agents: []reviewAgent{}, Findings: published.Findings}
	detail.Review.Findings = published.Count
	for _, attempt := range rec.Attempts {
		if attempt.Stage != "provider" {
			continue
		}
		key := manifests.ReviewerKey(attempt.Scope, attempt.ReviewerID)
		label := key
		if published.Manifest.Settings != nil {
			if instance, ok := published.Manifest.Settings.Settings.FindInstance(key); ok {
				label = instance.Label
			}
		}
		detail.Agents = append(detail.Agents, reviewAgent{key, label, providerNames[attempt.Scope], attempt.Model, attempt.Reasoning, attempt.Outcome, reviewDuration(time.Duration(attempt.ElapsedMS) * time.Millisecond), attempt.Classification})
	}
	if published.AttributionErr != nil {
		operationFailed(r.Context(), 503, "review_attribution_unavailable", published.AttributionErr, "run_id", id)
		detail.Message = "The published review is available, but its consolidation evidence could not be verified, so source attribution and the total finding count are unavailable. Some findings may appear only in the review summary. This is expected for older runs; open GitHub for publication details."
	} else {
		detail.Message = "Findings and source agreement come from the run’s verified consolidation evidence. Source panels show the original native reviews. Open GitHub for published inline context and recovery actions."
	}
	rows := []reviewSummary{detail.Review}
	h.Reviews.enrich(r.Context(), rows)
	detail.Review = rows[0]
	workspaceJSON(r.Context(), w, 200, detail)
}

var errRunUnverified = errors.New("review run manifest could not be verified")

// publishedFindings is the hash-verified published result of one completed
// run, shared by the review list and detail so their counts cannot diverge.
type publishedFindings struct {
	Manifest prepare.Manifest
	// Findings holds the published summary card, when present, then either the
	// verified attribution groups or, without attribution, the inline comments.
	Findings []reviewFinding
	// Count is the verified total: the number of consolidation evidence groups,
	// excluding the summary card. Rendering may place findings in the summary
	// as general findings, so inline comments alone are not a total. Count is
	// nil without a successful consolidation or without verified consolidation
	// evidence (AttributionErr says why).
	Count          *int
	AttributionErr error
}

func publishedAttempt(rec postgres.Record) (postgres.AttemptRow, bool) {
	for _, attempt := range rec.Attempts {
		if attempt.Stage == "normalization" && attempt.AttemptID == rec.Run.ConsolidationAttemptID && attempt.Outcome == "success" {
			return attempt, true
		}
	}
	return postgres.AttemptRow{}, false
}

func (s *ReviewService) verifiedFindings(ctx context.Context, rec postgres.Record) (publishedFindings, error) {
	id := rec.Run.RunID
	out := publishedFindings{Findings: []reviewFinding{}}
	loaded, err := stage.LoadRunManifest(ctx, s.Artifacts, s.Bucket, id)
	if err == nil {
		out.Manifest = loaded.Manifest
		if rec.Run.RunManifestPath != stage.LegacyManifestPath || loaded.Size != rec.Run.RunManifestSize ||
			loaded.SHA256 != rec.Run.RunManifestSHA256 || out.Manifest.Repository.ID != rec.Run.RepositoryID {
			err = errors.New("run manifest identity differs from history")
		}
	}
	if err != nil {
		return out, errors.Join(errRunUnverified, err)
	}
	attempt, ok := publishedAttempt(rec)
	if !ok {
		return out, nil
	}
	var calls consolidationCalls
	commit, ref, err := stage.LoadConsolidateResult(ctx, s.Artifacts, s.Bucket, id, attempt.AttemptID, func() func(findings.CallRecord) error {
		calls = consolidationCalls{}
		return calls.visit
	})
	norm, raw := commit.Manifest, commit.Output
	if err == nil && (ref != (manifests.ObjectIdentity{Path: attempt.ManifestPath, SizeBytes: attempt.ManifestSize, SHA256: attempt.ManifestSHA256}) || norm.ConsolidatedOutput == nil) {
		err = errors.New("consolidation identity mismatch")
	}
	if err == nil {
		if ref.Path == manifests.ConsolidationAttemptPath(attempt.AttemptID) {
			output := norm.ConsolidatedOutput
			raw, err = s.verified(ctx, id, manifests.ObjectIdentity{Path: manifests.ConsolidationOutputPath(attempt.AttemptID), SizeBytes: output.SizeBytes, SHA256: output.SHA256}, findings.OutputLimitBytes)
		}
	}
	var review findings.Review
	if err == nil {
		review, err = findings.RevalidateAttempt(raw, findings.Attribution{AttemptID: attempt.AttemptID})
	}
	if err != nil {
		return out, err
	}
	if ref.Path == manifests.ConsolidationAttemptPath(attempt.AttemptID) {
		if err := s.readHistoricalConsolidationCalls(ctx, id, norm, &calls); err != nil {
			calls.err = err
		}
	}
	evidence, attributionErr := calls.result(norm)
	if attributionErr == nil {
		// The verified consolidation evidence holds every finding of the attempt:
		// a hidden line naming any other is rejected as the Publish task rejects
		// it. Without that evidence the attempt check above is all it has.
		if _, err := findings.RevalidateAttempt(raw, evidenceAttribution(attempt.AttemptID, evidence)); err != nil {
			return out, err
		}
	}
	if review.OverallMarkdown != "" {
		out.Findings = append(out.Findings, reviewFinding{ID: "overall", Title: "Review summary", Body: review.OverallMarkdown, Sources: []reviewSource{}})
	}
	var groups []reviewFinding
	if attributionErr == nil {
		groups, attributionErr = groupedFindings(out.Manifest, evidence, review)
	}
	if attributionErr != nil {
		out.AttributionErr = attributionErr
		for i, comment := range review.InlineComments {
			// The page shows the body as GitHub does, without its hidden
			// attribution line.
			out.Findings = append(out.Findings, reviewFinding{ID: strconv.Itoa(i + 1), Title: "Review finding", File: comment.Path, Line: comment.Line, Body: findings.CommentContent(comment.Body), Sources: []reviewSource{}})
		}
		return out, nil
	}
	out.Findings = append(out.Findings, groups...)
	count := len(groups)
	out.Count = &count
	return out, nil
}

func (h Handler) workspaceActiveReview(w http.ResponseWriter, r *http.Request, id string, repos []Repository) {
	prefix := strings.Replace(h.Reviews.Machine, ":stateMachine:", ":execution:", 1) + ":"
	arn := r.URL.Query().Get("execution")
	if arn == "" {
		arn = prefix + id
	}
	if !strings.HasPrefix(arn, prefix) || len(arn) > len(prefix)+80 || strings.ContainsAny(strings.TrimPrefix(arn, prefix), ":/\\ \n\r\t") {
		workspaceError(r, w, 404, "review_not_found", "Review not found.")
		return
	}
	execution, err := h.Reviews.Executions.DescribeExecution(r.Context(), &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	var missing *types.ExecutionDoesNotExist
	if errors.As(err, &missing) {
		workspaceError(r, w, 404, "review_not_found", "Review not found.")
		return
	}
	if err != nil {
		workspaceError(r, w, 503, "review_status_unavailable", "Review execution could not be read. Retry shortly.")
		return
	}
	req, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(execution.Input)))
	if err == nil {
		err = cloudstage.HydrateExecution(r.Context(), h.Reviews.Artifacts, &req)
	}
	if err != nil || req.RunID != id || req.Bucket != h.Reviews.Bucket {
		workspaceError(r, w, 503, "review_input_invalid", "Review configuration could not be verified.")
		return
	}
	if !slices.ContainsFunc(repos, func(repo Repository) bool {
		if req.Settings != nil {
			return req.Settings.RepositoryID == repo.ID
		}
		return repo.Name == req.Repository
	}) {
		workspaceError(r, w, 404, "review_not_found", "Review not found.")
		return
	}
	if execution.Status != types.ExecutionStatusRunning && r.URL.Query().Get("execution") != "" {
		ids := make([]int64, len(repos))
		for i, repo := range repos {
			ids[i] = repo.ID
		}
		records, e := h.Reviews.History.List(r.Context(), postgres.HistoryQuery{Repositories: ids, RunID: id})
		if e != nil && !errors.Is(e, postgres.ErrHistoryUninitialized) {
			reviewHistoryError(r, w, e, "The workflow stopped, but completed history could not be read. Retry shortly.")
			return
		}
		if len(records) > 0 {
			http.Redirect(w, r, "/api/workspace/reviews/"+id, http.StatusTemporaryRedirect)
			return
		}
	}
	summary := executionSummary(req, execution)
	rows := []reviewSummary{summary}
	h.Reviews.enrich(r.Context(), rows)
	detail := reviewDetail{Review: rows[0], Agents: []reviewAgent{}, Findings: []reviewFinding{}, Message: "Final findings become available after publication. The GitHub Check has the latest progress and recovery actions."}
	for _, p := range req.Providers {
		key := p.ReviewerKey()
		a := reviewAgent{ID: key, Provider: providerNames[p.Provider], Label: key, State: "Awaiting result", Model: "Pending", Reasoning: "Pending", Duration: "—"}
		if req.Settings != nil {
			if instance, ok := req.Settings.Settings.FindInstance(key); ok {
				a.Label, a.Model, a.Reasoning = instance.Label, instance.Model, instance.Reasoning
			}
		}
		detail.Agents = append(detail.Agents, a)
	}
	var progress sync.WaitGroup
	for i, p := range req.Providers {
		progress.Add(1)
		go func(i int, p cloudstage.ProviderWork) {
			defer progress.Done()
			detail.Agents[i] = h.Reviews.providerProgress(r.Context(), req, p, detail.Agents[i])
		}(i, p)
	}
	progress.Wait()
	if commit, _, err := stage.LoadConsolidateManifest(r.Context(), h.Reviews.Artifacts, req.Bucket, req.RunID, req.ConsolidationAttemptID); err == nil {
		if commit.Manifest.Outcome == "failed" {
			detail.Message = "Consolidate failed. " + commit.Manifest.Failure
		}
	} else if !errors.Is(err, stage.ErrMissing) {
		operationFailed(r.Context(), 503, "consolidation_progress_invalid", err, "run_id", req.RunID)
		detail.Message = "Consolidate progress could not be verified. Check GitHub or retry shortly."
	}
	workspaceJSON(r.Context(), w, 200, detail)
}
