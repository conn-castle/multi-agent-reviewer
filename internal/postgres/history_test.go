package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
)

// Execute the production SQL against real PostgreSQL while adapting only the
// Data API's named-parameter and JSON transport. No query result is fabricated.
type postgresDataAPI struct{ db *DB }

func (a postgresDataAPI) ExecuteStatement(ctx context.Context, in *rdsdata.ExecuteStatementInput, _ ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	args := []any{}
	parameters := map[string]string{}
	for _, p := range in.Parameters {
		args = append(args, p.Value.(*types.FieldMemberStringValue).Value)
		parameters[*p.Name] = "$" + strconv.Itoa(len(args))
	}
	sql := regexp.MustCompile(`:[a-z_]+`).ReplaceAllStringFunc(*in.Sql, func(name string) string {
		if value, ok := parameters[name[1:]]; ok {
			return value
		}
		return name
	})
	rows, err := a.db.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, value := range values {
			row[rows.FieldDescriptions()[i].Name] = value
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &rdsdata.ExecuteStatementOutput{FormattedRecords: aws.String(string(data))}, nil
}

func TestHistoryOrdersPagesScopesRepositoriesAndIgnoresSupersededFailures(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	repoID := uniqueReviewID()
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	var recovered Record
	for i := 0; i < 27; i++ {
		run := uniqueRunID(t)
		rec := successfulRecord(run, "providerattempt1", "normalizeattemp1", uniqueReviewID(), base.Add(time.Duration(i)*time.Minute))
		rec.Run.RepositoryID = repoID
		rec.Run.PullRequest = int64(i + 1)
		if _, err := db.Record(ctx, rec, nil); err != nil {
			t.Fatal(err)
		}
		if i == 26 {
			recovered = rec
		}
	}
	// A failed earlier native attempt remains audit evidence, but the current
	// successful attempt must keep the recovered review out of Needs attention.
	recovered.Attempts = append(recovered.Attempts, failedAttempt(recovered.Run.RunID, "codex", "oldfailedattempt", recovered.Run.RunManifestSHA256, recovered.Run.PreparedAt.Add(-time.Minute)))
	if _, err := db.Record(ctx, recovered, nil); err != nil {
		t.Fatal(err)
	}
	other := successfulRecord(uniqueRunID(t), "providerattempt1", "normalizeattemp1", uniqueReviewID(), base.Add(time.Hour))
	other.Run.RepositoryID = repoID + 1
	if _, err := db.Record(ctx, other, nil); err != nil {
		t.Fatal(err)
	}
	history := &History{API: postgresDataAPI{db}, Cluster: "cluster", Secret: "secret"}
	first, err := history.List(ctx, HistoryQuery{Repositories: []int64{repoID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 26 || first[0].Run.RunID != recovered.Run.RunID {
		t.Fatalf("first page: %d %+v", len(first), first)
	}
	for _, rec := range first {
		if rec.Run.RepositoryID != repoID {
			t.Fatal("history crossed repository authorization")
		}
		for _, a := range rec.Attempts {
			if a.Outcome != "success" {
				t.Fatal("superseded failure replaced current attempt")
			}
		}
	}
	last := first[24].Run
	next, err := history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, Before: last.PreparedAt, BeforeID: last.RunID})
	if err != nil || len(next) != 2 {
		t.Fatalf("second page: %d %v", len(next), err)
	}
	attention, err := history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, Attention: true})
	if err != nil || len(attention) != 0 {
		t.Fatalf("recovered runs in attention: %d %v", len(attention), err)
	}
	private, err := history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, RunID: other.Run.RunID})
	if err != nil || len(private) != 0 {
		t.Fatal("single-run lookup bypassed repository scope")
	}
	matched, err := history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, Search: "#27"})
	if err != nil || len(matched) != 1 {
		t.Fatalf("search: %d %v", len(matched), err)
	}
	// Search is a substring so it narrows as the user types: "#2" also
	// matches "#20" to "#27".
	matched, err = history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, Search: "#2"})
	if err != nil || len(matched) != 9 {
		t.Fatalf("substring search: %d %v", len(matched), err)
	}
	recorded, err := history.Recorded(ctx, []string{recovered.Run.RunID, other.Run.RunID, "zzzzzzzzzzzzzzzz"})
	if err != nil || len(recorded) != 2 || !recorded[recovered.Run.RunID] || !recorded[other.Run.RunID] {
		t.Fatalf("recorded runs: %v %v", recorded, err)
	}
	matched, err = history.List(ctx, HistoryQuery{Repositories: []int64{repoID}, Search: "' OR true --"})
	if err != nil || len(matched) != 0 {
		t.Fatal("search was interpreted as SQL")
	}
}

// countingAPI records the statements a History issues.
type countingAPI struct {
	HistoryAPI
	statements []string
}

func (c *countingAPI) ExecuteStatement(ctx context.Context, in *rdsdata.ExecuteStatementInput, opts ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	c.statements = append(c.statements, aws.ToString(in.Sql))
	return c.HistoryAPI.ExecuteStatement(ctx, in, opts...)
}

func TestHistoryProbesSchemaOnceAndRejectsInvalidQueries(t *testing.T) {
	_, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	api := &countingAPI{HistoryAPI: &transactionalDataAPI{conn: owner}}
	history := &History{API: api, Cluster: "cluster", Secret: "secret"}
	// Before the first Publish attempt the schema is absent: an explicit state,
	// never empty history, and it is probed again until it exists.
	for i := 0; i < 2; i++ {
		if _, err := history.List(ctx, HistoryQuery{Repositories: []int64{42}}); !errors.Is(err, ErrHistoryUninitialized) {
			t.Fatalf("uninitialized schema: %v", err)
		}
	}
	if recorded, err := history.Recorded(ctx, []string{"aaaaaaaaaaaaaaaa"}); err != nil || len(recorded) != 0 {
		t.Fatalf("uninitialized lookup: %v %v", recorded, err)
	}
	if len(api.statements) != 3 {
		t.Fatalf("uninitialized schema probes: %d", len(api.statements))
	}
	if _, err := owner.Exec(ctx, schemaSQL); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := history.List(ctx, HistoryQuery{Repositories: []int64{42}}); err != nil {
			t.Fatal(err)
		}
	}
	probes := 0
	for _, statement := range api.statements {
		if strings.Contains(statement, "to_regclass") {
			probes++
		}
	}
	if probes != 4 {
		t.Fatalf("initialized schema was probed on every read: %d probes", probes)
	}
	for name, q := range map[string]HistoryQuery{
		"invalid repository":       {Repositories: []int64{0}},
		"too many repositories":    {Repositories: make([]int64, 1001)},
		"search too long":          {Repositories: []int64{42}, Search: strings.Repeat("x", 201)},
		"page position without id": {Repositories: []int64{42}, Before: time.Now()},
		"invalid run":              {Repositories: []int64{42}, RunID: "../other"},
	} {
		if _, err := history.List(ctx, q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if records, err := history.List(ctx, HistoryQuery{}); err != nil || len(records) != 0 {
		t.Fatalf("no authorized repositories: %v %v", records, err)
	}
	if _, err := history.Recorded(ctx, []string{"not-a-run"}); err == nil {
		t.Fatal("invalid run identity accepted")
	}
}
