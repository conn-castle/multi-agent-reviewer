package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const (
	TaskResultSchema   = "publish-result.v2"
	taskResultSchemaV1 = "publish-result.v1"
)

var finalizedAtFormat = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?Z$`)

// TaskResult records the first orderly exit for one workflow generation and
// redrive. It is evidence of the work whose decisions were made by Run.
type TaskResult struct {
	SchemaVersion string `json:"schema_version"`
	RunID         string `json:"run_id"`
	Generation    int64  `json:"generation"`
	RedriveCount  int32  `json:"redrive_count"`
	TaskFacts
	Measurements telemetry.TaskMeasurements `json:"measurements"`
	Resources    map[string]any             `json:"resources,omitempty"`
}

// TaskFacts are product facts that can be compared across task retries.
type TaskFacts struct {
	Outcome          string     `json:"outcome"`
	Classification   string     `json:"classification"`
	FailurePhase     string     `json:"failure_phase,omitempty"`
	Fixture          bool       `json:"fixture,omitempty"`
	GitHubReviewID   int64      `json:"github_review_id,omitempty"`
	GitHubReviewURL  string     `json:"github_review_url,omitempty"`
	PublisherLogin   string     `json:"publisher_login,omitempty"`
	FinalizedAt      *time.Time `json:"finalized_at,omitempty"`
	Marker           string     `json:"marker,omitempty"`
	SourceFindings   *int       `json:"source_findings,omitempty"`
	InlineComments   *int       `json:"inline_comments,omitempty"`
	FidelityWarnings *int       `json:"fidelity_warnings,omitempty"`
	HistoryRunID     string     `json:"history_run_id,omitempty"`
}

// V2 encodes IDs as decimal strings so every BIGINT is portable to JavaScript.
type taskResultV2 struct {
	TaskResult
	GitHubReviewID int64 `json:"github_review_id,omitempty,string"`
}

func TaskResultKey(run string, generation int64, redrive int32) string {
	return fmt.Sprintf("%s/publish/%d-%d/result.json", artifacts.RunPrefix(run), generation, redrive)
}

// exactResultFields follows the typed record, including its embedded facts.
// Free-form resource maps and scalar JSON types such as time.Time have no fields
// that encoding/json binds by name.
func exactResultFields(fields map[string]json.RawMessage, typ reflect.Type) bool {
	matched := 0
	for _, field := range reflect.VisibleFields(typ) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" || field.Anonymous && name == "" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		if raw, ok := fields[name]; ok {
			if !exactResultValue(raw, field.Type) {
				return false
			}
			matched++
		}
	}
	return matched == len(fields)
}

func exactResultValue(raw json.RawMessage, typ reflect.Type) bool {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		if typ == reflect.TypeFor[time.Time]() {
			return true
		}
		var fields map[string]json.RawMessage
		return json.Unmarshal(raw, &fields) == nil && exactResultFields(fields, typ)
	case reflect.Slice:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return false
		}
		for _, item := range items {
			if !exactResultValue(item, typ.Elem()) {
				return false
			}
		}
	}
	return true
}

func DecodeTaskResult(body []byte, run string, generation int64, redrive int32) (TaskResult, error) {
	var r TaskResult
	if len(body) > artifacts.MaxManifestBytes {
		return r, failure.New("publish result exceeds the size limit")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return r, failure.Wrap("publish result JSON is invalid", err)
	}
	if !exactResultFields(fields, reflect.TypeFor[TaskResult]()) {
		return r, failure.New("publish result has an unexpected field or object shape")
	}
	var schema string
	if err := json.Unmarshal(fields["schema_version"], &schema); err != nil {
		return r, failure.New("publish result schema is invalid")
	}
	switch schema {
	case TaskResultSchema:
		var v2 taskResultV2
		if err := manifests.DecodeJSON(body, &v2); err != nil {
			return r, failure.Wrap("publish result JSON is invalid", err)
		}
		r = v2.TaskResult
		r.GitHubReviewID = v2.GitHubReviewID
		if rawID := fields["github_review_id"]; rawID != nil {
			var id string
			if err := json.Unmarshal(rawID, &id); err != nil ||
				r.GitHubReviewID <= 0 || id != strconv.FormatInt(r.GitHubReviewID, 10) {
				return r, failure.New("publish result review ID must be a canonical positive decimal string")
			}
		}
	case taskResultSchemaV1:
		if err := manifests.DecodeJSON(body, &r); err != nil {
			return r, failure.Wrap("publish result JSON is invalid", err)
		}
	default:
		return r, failure.New("publish result identity or schema is invalid")
	}
	if !artifacts.ValidID(run) || generation < 0 || redrive < 0 ||
		r.SchemaVersion != schema || r.RunID != run || r.Generation != generation || r.RedriveCount != redrive {
		return r, failure.New("publish result identity or schema is invalid")
	}
	// Zero is a valid identity component, but omission and null are invalid.
	for _, name := range []string{"generation", "redrive_count"} {
		if field := fields[name]; field == nil || bytes.Equal(field, []byte("null")) {
			return r, failure.New("publish result identity is incomplete")
		}
	}
	recorded := r.HistoryRunID != ""
	hasReview := r.GitHubReviewID > 0
	fixtureReview := schema == TaskResultSchema && r.Fixture && recorded
	if logctx.Token(r.Classification) == "" || r.GitHubReviewID < 0 ||
		recorded && r.HistoryRunID != run || r.Marker != "" && r.Marker != MarkerLine(run) ||
		hasReview && (r.Marker == "" || r.Fixture && !fixtureReview) {
		return r, failure.New("publish result facts are invalid")
	}
	if schema == TaskResultSchema && recorded {
		var at string
		if r.FinalizedAt == nil || r.FinalizedAt.IsZero() || r.FinalizedAt.Year() == 0 ||
			json.Unmarshal(fields["finalized_at"], &at) != nil || !finalizedAtFormat.MatchString(at) {
			return r, failure.New("publish result requires a UTC finalization time at microsecond precision")
		}
	} else if fields["finalized_at"] != nil {
		return r, failure.New("publish result has an unexpected finalization time")
	}
	if schema == TaskResultSchema && recorded && hasReview {
		if !validPublicationURL(r.GitHubReviewURL) || r.PublisherLogin == "" {
			return r, failure.New("recorded review identity is incomplete")
		}
		if strings.ContainsRune(r.GitHubReviewURL, 0) || strings.ContainsRune(r.PublisherLogin, 0) {
			return r, failure.New("recorded review identity contains a NUL character")
		}
	} else if fields["github_review_url"] != nil || fields["publisher_login"] != nil {
		return r, failure.New("publish result has unexpected committed values")
	}
	switch r.Outcome {
	case "published":
		if !hasReview || r.Fixture || r.FailurePhase != "" || !recorded {
			return r, failure.New("published result is incomplete")
		}
	case "skipped":
		if hasReview && !fixtureReview || r.FailurePhase != "" || !recorded {
			return r, failure.New("skipped publish result is inconsistent")
		}
	case "failed":
		if logctx.Token(r.FailurePhase) == "" || recorded {
			return r, failure.New("failed publish result is inconsistent")
		}
	default:
		return r, failure.New("publish result outcome is invalid")
	}
	for _, count := range []*int{r.SourceFindings, r.InlineComments, r.FidelityWarnings} {
		if count != nil && *count < 0 {
			return r, failure.New("publish result count is invalid")
		}
	}
	if task := r.Measurements.Task; task != nil && (task.Version != "task-timing.v1" || logctx.ECSTaskARN(task.TaskARN) == "") {
		return r, failure.New("publish result task identity is invalid")
	}
	events := r.Measurements.Events
	for i, e := range events {
		final := e.Name == "stage" && e.Phase == "completed" && e.DurationMS == nil
		if e.Version != "stage-timing.v1" || e.RunID != run || e.Stage != "finalize" || logctx.Token(e.Name) == "" ||
			e.Time.IsZero() || e.ElapsedMS < 0 || final != (i == len(events)-1) || !final &&
			!(e.Phase == "started" && e.DurationMS == nil || e.Phase == "completed" && e.DurationMS != nil && *e.DurationMS >= 0) {
			return r, failure.New("publish result timing event is invalid")
		}
	}
	if len(events) == 0 {
		return r, failure.New("publish result timings are missing")
	}
	return r, nil
}

// WriteTaskResult conditionally creates the result. The winning invocation's
// measurements are retained when a retry confirms the same publication facts.
func WriteTaskResult(ctx context.Context, store artifacts.Store, bucket string, r TaskResult) error {
	body, err := json.Marshal(taskResultV2{TaskResult: r, GitHubReviewID: r.GitHubReviewID})
	if err != nil {
		return failure.Wrap("publish result could not be encoded", err)
	}
	if len(body) > artifacts.MaxManifestBytes {
		return failure.New("publish result exceeds the size limit")
	}
	if _, err := DecodeTaskResult(body, r.RunID, r.Generation, r.RedriveCount); err != nil {
		return err
	}
	key := TaskResultKey(r.RunID, r.Generation, r.RedriveCount)
	size, sum := artifacts.HashBytes(body)
	reader := bytes.NewReader(body)
	if retrying, ok := store.(interface {
		PutImmutableWithRetry(context.Context, string, string, io.ReadSeeker, int64, string, string) error
	}); ok {
		err = retrying.PutImmutableWithRetry(ctx, bucket, key, reader, size, sum, "application/json")
	} else {
		err = store.PutImmutable(ctx, bucket, key, reader, size, sum, "application/json")
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return err
	}
	var prior bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &prior, artifacts.MaxManifestBytes); err != nil {
		return failure.Wrap("existing publish result could not be read", err)
	}
	existing, err := DecodeTaskResult(prior.Bytes(), r.RunID, r.Generation, r.RedriveCount)
	if err != nil {
		return err
	}
	if !sameTaskFacts(existing, r) {
		return failure.New("existing publish result disagrees with the publication facts")
	}
	return nil
}

func sameTaskFacts(existing, next TaskResult) bool {
	prior, current := existing.TaskFacts, next.TaskFacts
	if existing.SchemaVersion == taskResultSchemaV1 {
		current.GitHubReviewURL, current.PublisherLogin = "", ""
		if prior.Fixture {
			current.GitHubReviewID = 0
		}
	} else if prior.FinalizedAt != nil && prior.GitHubReviewID > 0 &&
		(current.FinalizedAt == nil || !prior.FinalizedAt.Equal(*current.FinalizedAt)) {
		return false
	}
	// Without a saved review, retries can record a new finalization time.
	// The immutable result describes the invocation that wrote it.
	prior.FinalizedAt, current.FinalizedAt = nil, nil
	return reflect.DeepEqual(prior, current)
}
