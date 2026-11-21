package finalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/jackc/pgx/v5/pgconn"
)

type historyFailure struct{}

func (historyFailure) Error() string    { return "database write failed (SQLSTATE 23505)" }
func (historyFailure) SQLState() string { return "23505" }

type failingHistoryDB struct {
	Database
	cause error
}

func (d failingHistoryDB) Record(context.Context, postgres.Record, func(context.Context) error) error {
	return d.cause
}

func TestFinalizationRetainsHistoryWriteCause(t *testing.T) {
	fx := newFixture(t)
	cause := historyFailure{}
	_, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: failingHistoryDB{NewMemoryDB(), cause}, Publisher: &FakePublisher{Login: "mar[bot]"}})
	var sql interface{ SQLState() string }
	if !errors.Is(err, cause) || !errors.As(err, &sql) || sql.SQLState() != "23505" {
		t.Fatalf("history cause lost: %v", err)
	}
}

// A finalizer failure's message carries its cause only when the cause is
// MAR-authored; driver, SDK or wrapper text stays reachable through errors.As
// but never reaches the message that stage outcomes and logs report.
func TestFinalizationFailureMessageOmitsUnauthoredCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"plain error", errors.New("PRIVATE_DRIVER_TEXT"), "finalizer database: history write failed"},
		{"postgres server error", &pgconn.PgError{Code: "23505", Message: "PRIVATE_SERVER_TEXT"}, "finalizer database: history write failed"},
		{"authored cause behind raw wrapper", fmt.Errorf("PRIVATE_WRAPPER_TEXT: %w", failure.New("review history identity conflicts with a stored run")), "finalizer database: history write failed: review history identity conflicts with a stored run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			_, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: failingHistoryDB{NewMemoryDB(), tc.cause}, Publisher: &FakePublisher{Login: "mar[bot]"}})
			if !errors.Is(err, tc.cause) {
				t.Fatalf("cause lost: %v", err)
			}
			if got := reviewer.FailureMessage(err); got != tc.want || err.Error() != tc.want {
				t.Fatalf("FailureMessage=%q Error=%q, want %q", got, err.Error(), tc.want)
			}
		})
	}
}

func TestFinalizationDiagnosticsDistinguishPublicationAndHistory(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	db.FailCommit = true
	publisher := &FakePublisher{Login: "mar[bot]"}
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	deps := Deps{Store: fx.store, DB: db, Publisher: publisher}
	for _, recovery := range []bool{false, true} {
		logs.Reset()
		db.FailCommit = !recovery
		result, err := Run(telemetry.Local(context.Background(), "finalize", fx.runID), fx.request(true), deps)
		if (err == nil) != recovery || result.Publication == nil || publisher.Creates != 1 {
			t.Fatalf("result=%+v error=%v", result, err)
		}
		var summary struct {
			Message  string `json:"msg"`
			Created  bool   `json:"publication_created"`
			Reused   bool   `json:"publication_reused"`
			History  bool   `json:"history_recorded"`
			Failed   bool   `json:"failed"`
			ReviewID int64  `json:"review_id"`
		}
		phases := map[string]telemetry.Event{}
		for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
			var item struct {
				Message string          `json:"msg"`
				Event   telemetry.Event `json:"event"`
			}
			if json.Unmarshal(line, &item) != nil {
				t.Fatal("invalid structured log")
			}
			if item.Message == "finalization_completed" {
				if json.Unmarshal(line, &summary) != nil {
					t.Fatal("bad summary")
				}
			}
			if item.Message == "stage_timing" && item.Event.Phase == "completed" {
				phases[item.Event.Name] = item.Event
			}
		}
		if summary.Message == "" || summary.Created == recovery || summary.Reused != recovery || summary.History != recovery || summary.Failed == recovery || summary.ReviewID < 1 {
			t.Fatalf("wrong partial/recovery diagnostics: %+v", summary)
		}
		for _, name := range []string{"verify_artifacts", "github_publisher_identity", "render_publication", "database_publication_lookup", "github_marker_lookup", "build_history_record", "database_history_write"} {
			if _, ok := phases[name]; !ok {
				t.Fatalf("missing phase %s", name)
			}
		}
		expected := "failed"
		if recovery {
			expected = "success"
		}
		if phases["database_history_write"].Outcome != expected {
			t.Fatal("incorrect database outcome")
		}
		if strings.Contains(logs.String(), "Looks good.") {
			t.Fatal("review body in operational logs")
		}
	}
}

// decodeCompletion decodes the finalization_completed record into dest.
func decodeCompletion(t *testing.T, logs *bytes.Buffer, dest any) {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var item struct {
			Msg string `json:"msg"`
		}
		if json.Unmarshal(line, &item) == nil && item.Msg == "finalization_completed" {
			if err := json.Unmarshal(line, dest); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// keyedStore fails one key the way artifacts.S3 does: a checksum mismatch is a
// MAR-authored integrity failure naming the key, and a service failure carries
// the allowlisted diagnosis.
type keyedStore struct {
	*memStore
	key     string
	service error
}

func (s keyedStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha string) error {
	if key != s.key {
		return s.memStore.GetVerified(ctx, bucket, key, dest, size, sha)
	}
	if s.service != nil {
		return s.service
	}
	return failure.Wrap(fmt.Sprintf("S3 object %s failed checksum or size verification", key), artifacts.ErrIntegrity)
}

func TestAttestedArtifactFailuresNameTheObjectAndKind(t *testing.T) {
	fx := newFixture(t)
	for _, tc := range []struct {
		path, kind string
	}{
		{manifests.NormalizationInstructionPath(fx.normID), "versioned artifact could not be verified"},
		{manifests.NormalizationCallLogPath(fx.normID), "retained output could not be verified"},
		{manifests.ExtractionPath(fx.extraction.ReviewerKey(), fx.normID, manifests.ExtractionInstructionName), "versioned artifact could not be verified"},
		{manifests.ExtractionPath(fx.extraction.ReviewerKey(), fx.normID, manifests.ExtractionCallLogName), "retained output could not be verified"},
	} {
		for _, storage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/storage=%v", tc.path, storage), func(t *testing.T) {
				key := fx.key(tc.path)
				store := keyedStore{memStore: fx.store, key: key}
				if storage {
					store.service = artifacts.ServiceFailure(context.Background(), "S3", "GetObject", key, finalizerServiceError{code: "AccessDenied", status: 403})
				}
				var logs bytes.Buffer
				prior := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
				defer slog.SetDefault(prior)
				_, err := Run(context.Background(), fx.request(true), Deps{Store: store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}})
				var fe *Error
				if !errors.As(err, &fe) || fe.Phase != "s3" {
					t.Fatalf("err=%v", err)
				}
				var summary struct {
					Level   string `json:"level"`
					Phase   string `json:"phase"`
					Failure string `json:"failure"`
				}
				decodeCompletion(t, &logs, &summary)
				if summary.Level != "ERROR" || summary.Phase != "s3" || !strings.Contains(summary.Failure, key) {
					t.Fatalf("failure is not attributable to %s: %+v", key, summary)
				}
				if storage {
					if !strings.Contains(fe.Message, "code=AccessDenied") || !strings.Contains(fe.Message, "request_id=request-789") {
						t.Fatalf("storage diagnosis lost: %q", fe.Message)
					}
					return
				}
				if fe.Message != tc.kind+": "+tc.path || !errors.Is(err, artifacts.ErrIntegrity) || !strings.Contains(summary.Failure, "failed checksum or size verification") || strings.Contains(summary.Failure, "code=") {
					t.Fatalf("integrity failure not distinguished: message=%q failure=%q", fe.Message, summary.Failure)
				}
			})
		}
	}
}

type lookupFailureDB struct {
	Database
	cause error
}

func (d lookupFailureDB) ExistingPublication(context.Context, string) (*postgres.Publication, error) {
	return nil, d.cause
}

// finalizationSummary installs the production JSON logger and returns the
// decoded finalization_completed record after run.
func finalizationSummary(t *testing.T, run func(ctx context.Context)) map[string]any {
	t.Helper()
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize"))
	defer slog.SetDefault(prior)
	run(telemetry.Local(context.Background(), "finalize", "abcdefghijklmnop"))
	var summary map[string]any
	decodeCompletion(t, &logs, &summary)
	if summary == nil {
		t.Fatalf("no finalization_completed record: %s", logs.String())
	}
	return summary
}

func TestFinalizationSummaryCarriesAttemptAndDeadline(t *testing.T) {
	fx := newFixture(t)
	summary := finalizationSummary(t, func(ctx context.Context) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, _ = Run(ctx, fx.request(true), Deps{})
	})
	if summary["normalization_attempt_id"] != fx.norm.NormalizationAttemptID || summary["deadline"] != "task_canceled" || summary["failed"] != true {
		t.Fatalf("finalization summary = %v", summary)
	}
}

func TestPublicationLookupFailureIsADatabaseFailure(t *testing.T) {
	fx := newFixture(t)
	cause := &pgconn.PgError{Code: "57014", Message: "PRIVATE_SERVER_TEXT"}
	publisher := &FakePublisher{Login: "publisher"}
	var err error
	summary := finalizationSummary(t, func(ctx context.Context) {
		_, err = Run(ctx, fx.request(true), Deps{Store: fx.store, DB: lookupFailureDB{NewMemoryDB(), cause}, Publisher: publisher})
	})
	var fe *Error
	if !errors.As(err, &fe) || fe.Phase != "database" || fe.Message != "stored publication lookup failed" || !errors.Is(err, cause) {
		t.Fatalf("err=%v", err)
	}
	if summary["level"] != "ERROR" || summary["phase"] != "database" || summary["sqlstate"] != "57014" || summary["run_id"] != fx.runID || summary["component"] != "finalize" || summary["stage"] != nil ||
		!strings.Contains(summary["failure"].(string), "stored publication lookup failed") || strings.Contains(fmt.Sprint(summary), "PRIVATE_") {
		t.Fatalf("summary=%v", summary)
	}
	if publisher.Creates != 0 {
		t.Fatal("publisher was called after the lookup failed")
	}
}

func TestGitHubReasonReachesFinalizationSummary(t *testing.T) {
	fx := newFixture(t)
	rejected := failCause("github", "GitHub review rejected", githubcli.HTTPFailure("POST", "repos/acme/widget/pulls/3/reviews", 422, nil, []byte(`{"message":"Validation Failed","errors":["Line could not be resolved"]}`), nil))
	summary := finalizationSummary(t, func(ctx context.Context) {
		_, _ = Run(ctx, fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher", CreateErr: rejected}})
	})
	if summary["phase"] != "github" || summary["github_reason"] != "review_line_unresolved" || strings.Contains(fmt.Sprint(summary), "Line could not be resolved") {
		t.Fatalf("summary=%v", summary)
	}
}

// A history conflict carries the database reason on the summary, so an
// operator can tell an identity conflict from a query failure without parsing
// the failure text. Real PostgreSQL decides the conflict.
func TestHistoryConflictReasonReachesFinalizationSummary(t *testing.T) {
	if postgres.URLFromEnv() == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	ctx := context.Background()
	db, err := postgres.Open(ctx, postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fx := newFixture(t)
	if fx.runID, err = artifacts.NewID(); err != nil {
		t.Fatal(err)
	}
	fx.run.RunID, fx.provider.RunID, fx.norm.RunID = fx.runID, fx.runID, fx.runID
	fx.extraction.RunID, fx.warnings.RunID = fx.runID, fx.runID
	fx.store.objects = map[string][]byte{}
	fx.provider.Outcome, fx.provider.Classification, fx.provider.NativeOutput = "failed", "native_failed", nil
	fx.putAll()
	deps := Deps{Store: fx.store, DB: db, Publisher: &FakePublisher{}}
	if _, err := Run(ctx, fx.request(false), deps); err != nil {
		t.Fatal(err)
	}
	fx.provider.ElapsedMS++ // same attempt ID, different committed manifest
	fx.putAll()
	summary := finalizationSummary(t, func(ctx context.Context) {
		_, err = Run(ctx, fx.request(false), deps)
	})
	if postgres.Reason(err) != "attempt_identity_conflict" {
		t.Fatalf("err=%v reason=%q", err, postgres.Reason(err))
	}
	if summary["level"] != "ERROR" || summary["phase"] != "database" || summary["reason"] != "attempt_identity_conflict" || summary["history_recorded"] != false ||
		!strings.Contains(summary["failure"].(string), "history write failed") {
		t.Fatalf("summary=%v", summary)
	}
}

func TestHistoryTimingCompletesWhenBoundaryRejectsWrite(t *testing.T) {
	fx := newFixture(t)
	ctx, cancel := context.WithCancel(telemetry.Local(context.Background(), "finalize", fx.runID))
	defer cancel()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	deps := Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "bot"}, AfterGitHub: func() error { cancel(); return nil }}
	if _, err := Run(ctx, fx.request(true), deps); err == nil {
		t.Fatal("rejected history write succeeded")
	}
	completed := 0
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var record struct {
			Event telemetry.Event `json:"event"`
		}
		if json.Unmarshal(line, &record) == nil && record.Event.Name == "database_history_write" && record.Event.Phase == "completed" && record.Event.Outcome == "failed" {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("history rejection has %d terminal timing events", completed)
	}
}
