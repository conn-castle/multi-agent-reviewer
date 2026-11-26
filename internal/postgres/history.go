package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
)

type HistoryAPI interface {
	ExecuteStatement(context.Context, *rdsdata.ExecuteStatementInput, ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error)
}

// History exposes fixed, bounded SELECTs, never caller-supplied SQL. It reads
// the same history finalized by trusted stages; it does not duplicate status.
type History struct {
	API             HistoryAPI
	Cluster, Secret string
	// initialized remembers a successful schema probe: Publish tasks create the
	// schema once and never drop it, so later reads skip the round trip.
	initialized atomic.Bool
}

type HistoryQuery struct {
	Repositories []int64
	Since        time.Time
	// Before and BeforeID together are the previous page's last row.
	Before   time.Time
	BeforeID string
	RunID    string
	// Search is a case-insensitive substring of "owner/name #number", so it
	// matches as the user types: "#2" also matches "#27".
	Search    string
	Attention bool
}

var ErrHistoryUninitialized = errors.New("review history schema has not been initialized")

// historyRunJSON and historyAttemptsJSON project every RunRow and AttemptRow
// field under its Go name. A test requires each field to be projected, and
// List rejects keys that match no field.
const historyRunJSON = `jsonb_build_object(
'RunID',r.run_id,'RepositoryOwner',r.repository_owner,'RepositoryName',r.repository_name,
'RepositoryID',r.repository_id,'PullRequest',r.pull_request,'HeadCommit',r.head_commit,
'BaseCommit',r.base_commit,'MergeBaseCommit',r.merge_base_commit,'SelectedReviewers',r.selected_reviewers,
'PreparedAt',r.prepared_at,'RunManifestPath',r.run_manifest_path,
'RunManifestSize',r.run_manifest_size_bytes,'RunManifestSHA256',r.run_manifest_sha256,
'ConsolidationAttemptID',coalesce(r.normalization_attempt_id,''),
'ConsolidationOutcome',coalesce(r.normalization_outcome,''),
'ConsolidationClassification',coalesce(r.normalization_classification,''),
'GitHubReviewID',r.github_review_id,'GitHubReviewURL',coalesce(r.github_review_url,''),
'GitHubReviewCommit',coalesce(r.github_review_commit,''),'PublisherLogin',coalesce(r.publisher_login,''),
'PublishCompletedAt',r.finalized_at)`

const historyAttemptsJSON = `coalesce((SELECT jsonb_agg(jsonb_build_object(
'RunID',a.run_id,'Scope',a.scope,'ReviewerID',coalesce(a.reviewer_id,''),
'Stage',a.stage,'AttemptID',a.attempt_id,'Outcome',a.outcome,'Classification',a.classification,
'Model',a.model,'Reasoning',a.reasoning,'StartedAt',a.started_at,'CompletedAt',a.completed_at,
'ElapsedMS',a.elapsed_ms,'ManifestPath',a.manifest_path,'ManifestSize',a.manifest_size_bytes,
'ManifestSHA256',a.manifest_sha256,'RetainedPath',coalesce(a.retained_output_path,''),
'RetainedSize',a.retained_output_size_bytes,'RetainedSHA256',coalesce(a.retained_output_sha256,''),
'DiscardedSHA256',coalesce(a.discarded_output_sha256,''),'DiscardedReason',coalesce(a.discarded_output_reason,''))
ORDER BY a.started_at,a.attempt_id) FROM stage_attempts a WHERE a.run_id=r.run_id AND (
(a.stage='normalization' AND a.attempt_id=r.normalization_attempt_id) OR
(a.stage='provider' AND ` + latestAttempt + `))),'[]'::jsonb)`

// latestAttempt holds for attempt a when no later attempt exists for the same
// reviewer. Both the attempt projection and Needs attention use this one rule.
const latestAttempt = `NOT EXISTS(SELECT 1 FROM stage_attempts newer
 WHERE newer.run_id=a.run_id AND newer.stage=a.stage
 AND coalesce(newer.reviewer_id,newer.scope)=coalesce(a.reviewer_id,a.scope)
 AND (newer.completed_at,newer.attempt_id)>(a.completed_at,a.attempt_id))`

var historyRunID = regexp.MustCompile(`^[a-z0-9]{16}$`)

// List returns at most 26 rows (25 plus a pagination sentinel). Repository IDs
// are the GitHub App's current authorized set, including for individual reads.
func (h *History) List(ctx context.Context, q HistoryQuery) ([]Record, error) {
	if h.API == nil || h.Cluster == "" || h.Secret == "" {
		return nil, errors.New("history reader is not configured")
	}
	if len(q.Repositories) == 0 {
		return []Record{}, nil
	}
	if len(q.Repositories) > 1000 || len(q.Search) > 200 {
		return nil, errors.New("history query exceeds its limits")
	}
	if !q.Before.IsZero() && !historyRunID.MatchString(q.BeforeID) || q.RunID != "" && !historyRunID.MatchString(q.RunID) {
		return nil, errors.New("history page position is invalid")
	}
	if err := h.ready(ctx); err != nil {
		return nil, err
	}
	ids := make([]string, len(q.Repositories))
	for i, id := range q.Repositories {
		if id < 1 {
			return nil, errors.New("history repository identity is invalid")
		}
		ids[i] = strconv.FormatInt(id, 10)
	}
	parameters := []types.SqlParameter{{Name: aws.String("repositories"), Value: &types.FieldMemberStringValue{Value: strings.Join(ids, ",")}}}
	where := `r.repository_id=ANY(string_to_array(:repositories,',')::bigint[])`
	add := func(name, value string) {
		parameters = append(parameters, types.SqlParameter{Name: aws.String(name), Value: &types.FieldMemberStringValue{Value: value}})
	}
	if q.RunID != "" {
		where += ` AND r.run_id=:run`
		add("run", q.RunID)
	}
	if !q.Since.IsZero() {
		where += ` AND r.prepared_at>=CAST(:since AS timestamptz)`
		add("since", q.Since.UTC().Format(time.RFC3339Nano))
	}
	if !q.Before.IsZero() {
		where += ` AND (r.prepared_at,r.run_id)<(CAST(:before AS timestamptz),:before_id)`
		add("before", q.Before.UTC().Format(time.RFC3339Nano))
		add("before_id", q.BeforeID)
	}
	if q.Search != "" {
		where += ` AND strpos(lower(r.repository_owner||'/'||r.repository_name||' #'||r.pull_request::text),lower(:search))>0`
		add("search", q.Search)
	}
	if q.Attention {
		where += ` AND (r.normalization_outcome IS DISTINCT FROM 'success' OR r.github_review_url IS NULL OR EXISTS(SELECT 1 FROM stage_attempts a WHERE a.run_id=r.run_id AND a.stage='provider' AND a.outcome='failed' AND ` + latestAttempt + `))`
	}
	sql := `SELECT jsonb_build_object('Run',` + historyRunJSON + `,'Attempts',` + historyAttemptsJSON + `)::text AS data FROM review_runs r WHERE ` + where + ` ORDER BY r.prepared_at DESC,r.run_id DESC LIMIT 26`
	out, err := h.API.ExecuteStatement(ctx, &rdsdata.ExecuteStatementInput{ResourceArn: aws.String(h.Cluster), SecretArn: aws.String(h.Secret), Database: aws.String("mar"), Sql: aws.String(sql), Parameters: parameters, FormatRecordsAs: types.RecordsFormatTypeJson})
	if err != nil {
		return nil, databaseError("review history could not be read", err)
	}
	if out == nil || out.FormattedRecords == nil {
		return nil, errors.New("history reader returned no result")
	}
	var rows []struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal([]byte(*out.FormattedRecords), &rows); err != nil {
		return nil, errors.New("history reader returned invalid JSON")
	}
	if len(rows) > 26 {
		return nil, errors.New("history reader exceeded page size")
	}
	result := make([]Record, 0, len(rows))
	for i, row := range rows {
		rec, err := decodeHistoryRow(row.Data)
		if err != nil {
			// The decoder error names only fields and types, never row values.
			return nil, fmt.Errorf("history row %d could not be decoded: %w", i, err)
		}
		result = append(result, rec)
	}
	return result, nil
}

// decodeHistoryRow strictly decodes one projected row and returns its
// instants in UTC, as Record stores them.
func decodeHistoryRow(data string) (Record, error) {
	var rec Record
	decoder := json.NewDecoder(strings.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rec); err != nil {
		return Record{}, err
	}
	if decoder.More() {
		return Record{}, errors.New("trailing data after the row")
	}
	rec.Run.PreparedAt, rec.Run.PublishCompletedAt = rec.Run.PreparedAt.UTC(), rec.Run.PublishCompletedAt.UTC()
	for i := range rec.Attempts {
		rec.Attempts[i].StartedAt, rec.Attempts[i].CompletedAt = rec.Attempts[i].StartedAt.UTC(), rec.Attempts[i].CompletedAt.UTC()
	}
	return rec, nil
}

// ready confirms the schema exists. A new installation initializes it on its
// first Publish attempt; that state is ErrHistoryUninitialized, never an empty
// history, and service errors stay errors.
func (h *History) ready(ctx context.Context) error {
	if h.initialized.Load() {
		return nil
	}
	probe, err := h.API.ExecuteStatement(ctx, &rdsdata.ExecuteStatementInput{ResourceArn: aws.String(h.Cluster), SecretArn: aws.String(h.Secret), Database: aws.String("mar"), Sql: aws.String(`SELECT to_regclass('public.review_runs') IS NOT NULL AS initialized`), FormatRecordsAs: types.RecordsFormatTypeJson})
	if err != nil {
		return databaseError("review history schema could not be checked", err)
	}
	var state []struct {
		Initialized bool `json:"initialized"`
	}
	if probe == nil || probe.FormattedRecords == nil || json.Unmarshal([]byte(*probe.FormattedRecords), &state) != nil || len(state) != 1 {
		return errors.New("history schema check returned an invalid result")
	}
	if !state[0].Initialized {
		return ErrHistoryUninitialized
	}
	h.initialized.Store(true)
	return nil
}

// Recorded reports which of runIDs have finalized history. It reads only run
// identities; callers still apply repository authorization to what they show.
func (h *History) Recorded(ctx context.Context, runIDs []string) (map[string]bool, error) {
	recorded := map[string]bool{}
	if len(runIDs) == 0 {
		return recorded, nil
	}
	if h.API == nil || h.Cluster == "" || h.Secret == "" {
		return nil, errors.New("history reader is not configured")
	}
	if len(runIDs) > 1000 {
		return nil, errors.New("history query exceeds its limits")
	}
	for _, id := range runIDs {
		if !historyRunID.MatchString(id) {
			return nil, errors.New("history run identity is invalid")
		}
	}
	if err := h.ready(ctx); errors.Is(err, ErrHistoryUninitialized) {
		return recorded, nil
	} else if err != nil {
		return nil, err
	}
	out, err := h.API.ExecuteStatement(ctx, &rdsdata.ExecuteStatementInput{ResourceArn: aws.String(h.Cluster), SecretArn: aws.String(h.Secret), Database: aws.String("mar"),
		Sql:        aws.String(`SELECT run_id FROM review_runs WHERE run_id=ANY(string_to_array(:runs,','))`),
		Parameters: []types.SqlParameter{{Name: aws.String("runs"), Value: &types.FieldMemberStringValue{Value: strings.Join(runIDs, ",")}}}, FormatRecordsAs: types.RecordsFormatTypeJson})
	if err != nil {
		return nil, databaseError("review history could not be read", err)
	}
	var rows []struct {
		RunID string `json:"run_id"`
	}
	if out == nil || out.FormattedRecords == nil || json.Unmarshal([]byte(*out.FormattedRecords), &rows) != nil {
		return nil, errors.New("history reader returned invalid JSON")
	}
	for _, row := range rows {
		recorded[row.RunID] = true
	}
	return recorded, nil
}
