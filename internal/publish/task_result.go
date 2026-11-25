package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const TaskResultSchema = "publish-result.v1"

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
	Outcome          string `json:"outcome"`
	Classification   string `json:"classification"`
	FailurePhase     string `json:"failure_phase,omitempty"`
	Fixture          bool   `json:"fixture,omitempty"`
	GitHubReviewID   int64  `json:"github_review_id,omitempty"`
	Marker           string `json:"marker,omitempty"`
	SourceFindings   *int   `json:"source_findings,omitempty"`
	InlineComments   *int   `json:"inline_comments,omitempty"`
	FidelityWarnings *int   `json:"fidelity_warnings,omitempty"`
	HistoryRunID     string `json:"history_run_id,omitempty"`
}

func TaskResultKey(run string, generation int64, redrive int32) string {
	return fmt.Sprintf("%s/publish/%d-%d/result.json", artifacts.RunPrefix(run), generation, redrive)
}

func DecodeTaskResult(body []byte, run string, generation int64, redrive int32) (TaskResult, error) {
	var r TaskResult
	if err := manifests.DecodeJSON(body, &r); err != nil {
		return r, failure.Wrap("publish result JSON is invalid", err)
	}
	if !artifacts.ValidID(run) || generation < 0 || redrive < 0 || r.SchemaVersion != TaskResultSchema ||
		r.RunID != run || r.Generation != generation || r.RedriveCount != redrive {
		return r, failure.New("publish result identity or schema is invalid")
	}
	// Zero is a valid identity component, but its omission is invalid.
	var identity struct {
		Generation   *int64 `json:"generation"`
		RedriveCount *int32 `json:"redrive_count"`
	}
	if err := json.Unmarshal(body, &identity); err != nil || identity.Generation == nil || identity.RedriveCount == nil {
		return r, failure.New("publish result identity is incomplete")
	}
	if logctx.Token(r.Classification) == "" || r.GitHubReviewID < 0 ||
		r.HistoryRunID != "" && r.HistoryRunID != run || r.Marker != "" && r.Marker != MarkerLine(run) ||
		r.GitHubReviewID > 0 && (r.Marker == "" || r.Fixture) {
		return r, failure.New("publish result facts are invalid")
	}
	switch r.Outcome {
	case "published":
		if r.GitHubReviewID < 1 || r.FailurePhase != "" || r.HistoryRunID == "" {
			return r, failure.New("published result is incomplete")
		}
	case "skipped":
		if r.GitHubReviewID != 0 || r.FailurePhase != "" || r.HistoryRunID == "" {
			return r, failure.New("skipped publish result is inconsistent")
		}
	case "failed":
		if logctx.Token(r.FailurePhase) == "" || r.HistoryRunID != "" {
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
	body, err := json.Marshal(r)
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
	if !reflect.DeepEqual(existing.TaskFacts, r.TaskFacts) {
		return failure.New("existing publish result disagrees with the publication facts")
	}
	return nil
}
