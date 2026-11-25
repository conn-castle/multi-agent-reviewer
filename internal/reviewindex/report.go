package reviewindex

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	real         = "real"
	fixtures     = "fixture_canary"
	unclassified = "unclassified"
	allRuns      = "all"
)

var cohorts = []string{real, fixtures, unclassified, allRuns}
var cohortNames = map[string]string{real: "Real", fixtures: "Fixture/canary", unclassified: "Unclassified", allRuns: "All"}
var coverageTables = []string{"reviews", "pull_requests", "executions", "steps", "timing", "token_use", "findings", "warnings", "publish_results", "schema_version", "load_state"}

type RunCounts struct {
	Found     int `json:"found"`
	Loaded    int `json:"loaded"`
	Unchanged int `json:"unchanged"`
	Failed    int `json:"failed"`
	Open      int `json:"open"`
}

type OpenRun struct {
	RunID       string   `json:"run_id"`
	PendingKeys []string `json:"pending_keys"`
}

type ColumnCounts struct {
	Known       int            `json:"known"`
	Unavailable map[string]int `json:"unavailable"`
}

type Report struct {
	Runs         map[string]RunCounts               `json:"runs"`
	Rows         map[string]map[string]int          `json:"rows"`
	Columns      map[string]map[string]ColumnCounts `json:"columns"`
	NameOnly     []string                           `json:"name_only_runs"`
	Open         []OpenRun                          `json:"open_runs"`
	Issues       []Issue                            `json:"key_issues"`
	Unrecognized []Issue                            `json:"unrecognized_keys"`
}

func (r Report) HasGaps() bool {
	return len(r.Issues) > 0 || len(r.Unrecognized) > 0 || len(r.Open) > 0
}

// Incomplete reports whether any run failed to load in this sweep.
func (r Report) Incomplete() bool {
	return r.Runs[allRuns].Failed > 0
}

func (r *Report) countRun(group string, unchanged, failed, open bool) {
	c := r.Runs[group]
	c.Found++
	switch {
	case failed:
		c.Failed++
	case unchanged:
		c.Unchanged++
	default:
		c.Loaded++
	}
	if open {
		c.Open++
	}
	r.Runs[group] = c
}

func (r *Report) normalizeIssues() {
	slices.SortFunc(r.Issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.Key, b.Key), cmp.Compare(a.SourceKey, b.SourceKey), cmp.Compare(a.Reason, b.Reason), slices.Compare(a.EventIDs, b.EventIDs))
	})
	r.Issues = slices.CompactFunc(r.Issues, func(a, b Issue) bool {
		return a.RunID == b.RunID && a.Key == b.Key && a.SourceKey == b.SourceKey && a.Reason == b.Reason && slices.Equal(a.EventIDs, b.EventIDs)
	})
	r.Unrecognized = []Issue{}
	for _, i := range r.Issues {
		if i.unrecognized {
			r.Unrecognized = append(r.Unrecognized, i)
		}
	}
	r.Issues = slices.DeleteFunc(r.Issues, func(i Issue) bool { return i.unrecognized })
	if r.Issues == nil {
		r.Issues = []Issue{}
	}
	if r.NameOnly == nil {
		r.NameOnly = []string{}
	}
	if r.Open == nil {
		r.Open = []OpenRun{}
	}
}

func (r *Report) coverage(ctx context.Context, c *pgx.Conn, found []string) error {
	r.Rows = map[string]map[string]int{}
	r.Columns = map[string]map[string]ColumnCounts{}
	for _, group := range cohorts {
		if _, ok := r.Runs[group]; !ok {
			r.Runs[group] = RunCounts{}
		}
		r.Rows[group] = map[string]int{}
		r.Columns[group] = map[string]ColumnCounts{}
		for _, table := range coverageTables {
			r.Rows[group][table] = 0
		}
	}
	for _, table := range coverageTables {
		cols, err := c.Query(ctx, `SELECT attname FROM pg_attribute
			WHERE attrelid = ('mar_index.' || $1)::regclass AND attnum > 0 AND NOT attisdropped`, table)
		if err != nil {
			return err
		}
		for cols.Next() {
			var column string
			if err = cols.Scan(&column); err != nil {
				cols.Close()
				return err
			}
			for _, group := range cohorts {
				r.Columns[group][table+"."+column] = ColumnCounts{Unavailable: map[string]int{}}
			}
		}
		if cols.Err() != nil {
			return cols.Err()
		}

		scope := `SELECT t.*, CASE WHEN r.fixture THEN 'fixture_canary' WHEN NOT r.fixture THEN 'real' ELSE 'unclassified' END AS cohort
			FROM mar_index.` + table + ` t JOIN mar_index.reviews r USING (run_id)
			WHERE t.run_id=ANY($1::text[])`
		if table == "schema_version" {
			scope = `SELECT v.*, 'all'::text AS cohort FROM mar_index.schema_version v WHERE $1::text[] IS NULL OR true`
		}
		if table == "pull_requests" {
			scope = `SELECT repository_id, pull_number,
				array_agg(DISTINCT repository_name ORDER BY repository_name) FILTER (WHERE repository_name IS NOT NULL) AS repository_names,
				coalesce(cohort,'all') AS cohort FROM (
					SELECT repository_id,pull_number,repository_name,
						CASE WHEN fixture THEN 'fixture_canary' WHEN NOT fixture THEN 'real' ELSE 'unclassified' END AS cohort
					FROM mar_index.reviews WHERE run_id=ANY($1::text[]) AND repository_id IS NOT NULL AND pull_number IS NOT NULL
				) eligible GROUP BY GROUPING SETS ((repository_id,pull_number,cohort),(repository_id,pull_number))`
		}
		rows, err := c.Query(ctx, `WITH scoped AS (`+scope+`)
			SELECT cohort, cell.key, CASE WHEN cell.value='null'::jsonb
				THEN coalesce(to_jsonb(scoped)->'unavailable'->>cell.key, 'not_recorded_in_layout')
				ELSE '' END AS reason, count(*)
			FROM scoped CROSS JOIN LATERAL jsonb_each(to_jsonb(scoped)-'cohort') AS cell
			GROUP BY GROUPING SETS ((cohort, cell.key, reason)`+allGrouping(table)+`)`, found)
		if err != nil {
			return err
		}
		for rows.Next() {
			var group *string
			var column, reason string
			var n int
			if err = rows.Scan(&group, &column, &reason, &n); err != nil {
				rows.Close()
				return err
			}
			g := allRuns
			if group != nil {
				g = *group
			}
			k := table + "." + column
			c := r.Columns[g][k]
			if reason == "" {
				c.Known += n
			} else {
				c.Unavailable[reason] += n
			}
			r.Columns[g][k] = c
		}
		if rows.Err() != nil {
			return rows.Err()
		}
		for _, group := range cohorts {
			rowKey := "run_id"
			if table == "pull_requests" {
				rowKey = "repository_id"
			}
			if table == "schema_version" {
				rowKey = "singleton"
			}
			r.Rows[group][table] = r.Columns[group][table+"."+rowKey].Known
		}
	}
	return nil
}

func allGrouping(table string) string {
	switch table {
	case "schema_version", "pull_requests":
		return ""
	}
	return ", (cell.key, reason)"
}

func (r Report) WriteMarkdown(w io.Writer) error {
	var output strings.Builder
	fmt.Fprintln(&output, "| Runs | Found | Loaded | Unchanged | Failed | Open |")
	fmt.Fprintln(&output, "| --- | ---: | ---: | ---: | ---: | ---: |")
	for _, group := range cohorts {
		c := r.Runs[group]
		fmt.Fprintf(&output, "| %s | %d | %d | %d | %d | %d |\n", cohortNames[group], c.Found, c.Loaded, c.Unchanged, c.Failed, c.Open)
	}
	fmt.Fprintln(&output, "\nRows by table/view\n\n| Table/view | Real | Fixture/canary | Unclassified | All |\n| --- | ---: | ---: | ---: | ---: |")
	for _, table := range coverageTables {
		fmt.Fprintf(&output, "| %s", table)
		for _, group := range cohorts {
			fmt.Fprintf(&output, " | %d", r.Rows[group][table])
		}
		fmt.Fprintln(&output, " |")
	}
	fmt.Fprintln(&output, "\nColumn coverage (known | unavailable by reason)\n\n| Column | Real | Fixture/canary | Unclassified | All |\n| --- | --- | --- | --- | --- |")
	for _, table := range coverageTables {
		columns := map[string][]string{}
		var order []string
		for _, field := range slices.Sorted(maps.Keys(r.Columns[allRuns])) {
			name, ok := strings.CutPrefix(field, table+".")
			if !ok {
				continue
			}
			var cells strings.Builder
			for _, group := range cohorts {
				c := r.Columns[group][field]
				fmt.Fprintf(&cells, " | %d", c.Known)
				for _, reason := range slices.Sorted(maps.Keys(c.Unavailable)) {
					fmt.Fprintf(&cells, " / %s %d", reason, c.Unavailable[reason])
				}
			}
			coverage := cells.String()
			if _, ok := columns[coverage]; !ok {
				order = append(order, coverage)
			}
			columns[coverage] = append(columns[coverage], name)
		}
		for _, coverage := range order {
			fmt.Fprintf(&output, "| %s [%s]%s |\n", table, strings.Join(columns[coverage], ", "), coverage)
		}
	}
	fmt.Fprintln(&output, "\nOpen runs and key issues")
	for _, open := range r.Open {
		fmt.Fprintf(&output, "\n- %s pending %s\n", open.RunID, strings.Join(open.PendingKeys, ", "))
	}
	for _, issue := range r.Issues {
		printIssue(&output, issue)
	}
	fmt.Fprintln(&output, "\nName-only runs")
	for _, run := range r.NameOnly {
		fmt.Fprintf(&output, "\n- %s\n", run)
	}
	fmt.Fprintln(&output, "\nUnrecognized keys")
	for _, issue := range r.Unrecognized {
		printIssue(&output, issue)
	}
	_, err := io.WriteString(w, output.String())
	return err
}

func printIssue(out *strings.Builder, issue Issue) {
	fmt.Fprint(out, "\n- ")
	if issue.RunID != "" {
		fmt.Fprintf(out, "%s ", issue.RunID)
	}
	fmt.Fprintf(out, "%s %s", strconv.Quote(issue.Key), strconv.Quote(issue.Reason))
	if issue.SourceKey != "" {
		fmt.Fprintf(out, " (source %s)", strconv.Quote(issue.SourceKey))
	}
	if issue.Detail != "" {
		// The detail quotes its own identifiers.
		fmt.Fprintf(out, " %s", issue.Detail)
	}
	if len(issue.EventIDs) > 0 {
		fmt.Fprintf(out, " %v", issue.EventIDs)
	}
	fmt.Fprintln(out)
}

func (r Report) WriteJSON(w io.Writer) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}
