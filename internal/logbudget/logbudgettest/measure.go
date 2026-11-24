// Package logbudgettest measures the byte streams of production boundaries.
package logbudgettest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// Capture installs the production writer. Use it in nonparallel tests and
// finish the work and its log-writing goroutines before reading the buffer.
func Capture(t *testing.T, component string, attrs ...any) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&buf, component).With(attrs...))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func Check(t *testing.T, unit logbudget.Unit, streams ...[]byte) {
	t.Helper()
	m := measure(t, streams)
	allowance := logbudget.Allowance(unit).Target
	delta := m.cost() - allowance
	t.Logf("%s: %d raw bytes, %d lines, %d bytes with event reserve (allowance %d, delta %+d). Largest contributors: %s",
		unit, m.raw, m.lines, m.cost(), allowance, delta, m.largest())
	if delta > 0 {
		t.Errorf("%s exceeds its byte allowance by %d bytes", unit, delta)
	}
}

// Shared reports an illustrative daily rate for the measured boundary.
// Lambda runtime costs remain a projection until those records are measured.
func Shared(t *testing.T, unit string, perDay, lambdaCalls int, streams ...[]byte) {
	t.Helper()
	m := measure(t, streams)
	platform := lambdaCalls * logbudget.PlatformBytes
	t.Logf("%s: %d MAR bytes/unit, %d lines/unit, %d units/day, %d MAR bytes/day. %d bytes/day including event and unconfirmed Lambda reserves. Largest contributors: %s",
		unit, m.raw, m.lines, perDay, m.raw*perDay, (m.cost()+platform)*perDay, m.largest())
}

type measurement struct {
	raw, lines int
	events     map[string]int
}

// A fixture stage puts its work directory under <tmp>/mar-fixture-<digits>
// (os.MkdirTemp in cloudstage); a deployed container puts it under
// logbudget.WorkRoot. Each logged string that is such a path is counted at
// the deployed width by subtracting the length difference; nothing is
// rewritten. This is exact only when <tmp> is clean, absolute and encodes as
// itself, so any other TMPDIR fails. Any other string or text that holds <tmp>
// fails, so a new host-dependent value is accounted for before it is counted.
var fixtureWork = regexp.MustCompile(`^/mar-fixture-[0-9]+(?:/|$)`)

func hostTemp() (string, error) {
	tmp := os.TempDir()
	if !filepath.IsAbs(tmp) || tmp == "/" || tmp != filepath.Clean(tmp) || !utf8.ValidString(tmp) || strings.ContainsFunc(tmp, func(r rune) bool {
		// Characters that encoding/json or log/slog escape in a string.
		return r < 0x20 || strings.ContainsRune(`"\<>&`+"\u2028\u2029", r)
	}) {
		return "", fmt.Errorf("log budget measurement needs a plain absolute TMPDIR (no quotes, backslashes, control characters, <, >, &, U+2028 or U+2029, and no trailing or repeated separators); the host temporary directory is %q", tmp)
	}
	return tmp, nil
}

// hostExcess returns how many bytes of line exceed its deployed width.
func hostExcess(tmp, name string, line []byte) (int, error) {
	if !json.Valid(line) {
		if bytes.Contains(line, []byte(tmp)) {
			return 0, fmt.Errorf("non-JSON record holds the host temporary directory %s; give it its deployed width in logbudgettest: %s", tmp, line)
		}
		return 0, nil
	}
	excess, adjusted := 0, 0
	err := walkStrings(json.NewDecoder(bytes.NewReader(line)), "", func(field, value string) error {
		if !strings.Contains(value, tmp) {
			return nil
		}
		rest, ok := strings.CutPrefix(value, tmp)
		root := ""
		if ok {
			root = fixtureWork.FindString(rest)
		}
		if root == "" || strings.Contains(rest[len(root):], tmp) || strings.Contains(rest, "/..") {
			return fmt.Errorf("%s field %s holds the host temporary directory %s outside a fixture work directory; give it its deployed width in logbudgettest: %q", name, field, tmp, value)
		}
		excess += len(tmp) + len(strings.TrimSuffix(root, "/")) - len(logbudget.WorkRoot)
		adjusted++
		return nil
	})
	// Each adjusted value holds <tmp> once, written as itself. Any other
	// occurrence, such as an object key, or an escaped spelling, is not adjusted.
	if err == nil && bytes.Count(line, []byte(tmp)) != adjusted {
		err = fmt.Errorf("%s holds the host temporary directory %s outside a plainly written string value; give it its deployed width in logbudgettest: %s", name, tmp, line)
	}
	return excess, err
}

// walkStrings visits every string value at any depth, including each value
// of a repeated key.
func walkStrings(dec *json.Decoder, field string, visit func(field, value string) error) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := token.(type) {
	case string:
		return visit(field, v)
	case json.Delim:
		for i := 0; dec.More(); i++ {
			child := fmt.Sprintf("%s[%d]", field, i)
			if v == '{' {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				child = strings.TrimPrefix(field+"."+key.(string), ".")
			}
			if err := walkStrings(dec, child, visit); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	return nil
}

func measure(t *testing.T, streams [][]byte) measurement {
	t.Helper()
	tmp, err := hostTemp()
	if err != nil {
		t.Fatal(err)
	}
	m, err := measureAt(tmp, streams)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func measureAt(tmp string, streams [][]byte) (measurement, error) {
	m := measurement{events: map[string]int{}}
	for _, stream := range streams {
		for len(stream) > 0 {
			line, rest, found := bytes.Cut(stream, []byte("\n"))
			n := len(line)
			if found {
				n++
			}
			var record struct {
				Message string `json:"msg"`
			}
			name := "stdout or unstructured record"
			if json.Unmarshal(line, &record) == nil && record.Message != "" {
				name = record.Message
			}
			excess, err := hostExcess(tmp, name, line)
			if err != nil {
				return m, err
			}
			m.raw += n - excess
			m.events[name] += n - excess + logbudget.EventBytes
			m.lines++
			stream = rest
		}
	}
	return m, nil
}

func (m measurement) cost() int { return m.raw + m.lines*logbudget.EventBytes }

func (m measurement) largest() string {
	var names []string
	for name := range m.events {
		names = append(names, name)
	}
	slices.Sort(names)
	slices.SortStableFunc(names, func(a, b string) int { return m.events[b] - m.events[a] })
	var result []string
	for _, name := range names[:min(3, len(names))] {
		result = append(result, fmt.Sprintf("%s=%d", name, m.events[name]))
	}
	return strings.Join(result, ", ")
}
