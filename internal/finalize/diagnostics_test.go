package finalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type historyFailure struct{}

func (historyFailure) Error() string    { return "database write failed (SQLSTATE 23505)" }
func (historyFailure) SQLState() string { return "23505" }

type failingHistoryDB struct {
	Database
	cause error
}

func (d failingHistoryDB) Record(context.Context, postgres.Record) error { return d.cause }

func TestFinalizationRetainsHistoryWriteCause(t *testing.T) {
	fx := newFixture(t)
	cause := historyFailure{}
	_, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: failingHistoryDB{NewMemoryDB(), cause}, Publisher: &FakePublisher{Login: "mar[bot]"}})
	var sql interface{ SQLState() string }
	if !errors.Is(err, cause) || !errors.As(err, &sql) || sql.SQLState() != "23505" {
		t.Fatalf("history cause lost: %v", err)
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
