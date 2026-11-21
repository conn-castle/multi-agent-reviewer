package logbudgettest

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const tmp = "/host/tmp/run-0123456789"

// record is one line as the production writer writes it.
func record(t *testing.T, attrs ...any) []byte {
	t.Helper()
	var buf bytes.Buffer
	r := slog.NewRecord(time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC), slog.LevelInfo, "normalization_group_completed", 0)
	r.Add(attrs...)
	if err := logctx.New(&buf, "normalize").Handler().Handle(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// outcome is a stage outcome as the command writes it to stdout.
func outcome(t *testing.T, workDir string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"stage": "normalize", "work_dir": workDir})
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, '\n')
}

func TestMeasureCountsFixtureWorkAtTheDeployedWidth(t *testing.T) {
	for name, line := range map[string]func(dir string) []byte{
		"top-level field": func(dir string) []byte { return record(t, "work_dir", dir+"/normalization", "provider_count", 1) },
		"nested field": func(dir string) []byte {
			return record(t, slog.Group("event", slog.String("work_dir", dir+"/extraction/shard-01")))
		},
		"fixture root itself":                  func(dir string) []byte { return record(t, "work_dir", dir) },
		"suffix the writer leaves unescaped":   func(dir string) []byte { return record(t, "work_dir", dir+"/a<b&c") },
		"stdout suffix encoding/json escapes":  func(dir string) []byte { return outcome(t, dir+"/a<b>") },
		"two fixture paths in one record":      func(dir string) []byte { return record(t, "from", dir+"/a", "to", dir+"/b") },
		"path followed by text in one message": func(dir string) []byte { return record(t, "detail", dir+"/x could not be read") },
	} {
		t.Run(name, func(t *testing.T) {
			host, deployed := line(tmp+"/mar-fixture-1409468995"), line(logbudget.WorkRoot)
			got, err := measureAt(tmp, [][]byte{host})
			want, wantErr := measureAt(tmp, [][]byte{deployed})
			if err != nil || wantErr != nil || got.raw != len(deployed) || got.cost() != want.cost() || !maps.Equal(got.events, want.events) {
				t.Fatalf("host %s measured %+v, %v; deployed %s measures %+v, %v", host, got, err, deployed, want, wantErr)
			}
		})
	}
}

func TestMeasureRefusesHostDependentValues(t *testing.T) {
	for name, line := range map[string][]byte{
		"host path starting another string": record(t, "detail", tmp+"/checkout: permission denied"),
		"host path inside another string":   record(t, "detail", "open "+tmp+"/mar-fixture-1/normalization failed"),
		"host path in a nested string":      record(t, slog.Group("event", slog.String("dir", tmp+"/other"))),
		"second host path after a fixture":  record(t, "detail", tmp+"/mar-fixture-1/x copied from "+tmp+"/y"),
		"fixture root with non-digits":      record(t, "work_dir", tmp+"/mar-fixture-12x/extraction"),
		"fixture prefix without digits":     record(t, "work_dir", tmp+"/mar-fixture-/extraction"),
		"other directory":                   record(t, "work_dir", tmp+"/other"),
		"temporary directory itself":        record(t, "work_dir", tmp),
		"temporary directory as a prefix":   record(t, "work_dir", tmp+"mar-fixture-1"),
		"repeated key":                      []byte(`{"msg":"x","work_dir":"` + tmp + `/other","work_dir":"/work"}` + "\n"),
		"fixture path that leaves its root": record(t, "work_dir", tmp+"/mar-fixture-7/../outside"),
		"host path in an object key":        []byte(`{"msg":"x","dirs":{"` + tmp + `/mar-fixture-1/x":1}}` + "\n"),
		"fixture path with an escaped byte": []byte(`{"msg":"x","work_dir":"` + strings.Replace(tmp, "h", `\u0068`, 1) + `/mar-fixture-1/x"}` + "\n"),
		"non-JSON line":                     []byte("wrote " + tmp + "/other\n"),
		"fixture path in a non-JSON line":   []byte("wrote " + tmp + "/mar-fixture-1/x\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if m, err := measureAt(tmp, [][]byte{line}); err == nil {
				t.Fatalf("host-dependent record measured as %+v: %s", m, line)
			}
		})
	}
}

func TestMeasureRefusesATemporaryDirectoryItCannotAdjustExactly(t *testing.T) {
	for _, dir := range []string{".", "/", "tmp/run", `/host/t"mp`, `/host/t\mp`, "/host/t<mp", "/host/t>mp", "/host/t&mp", "/host/t\nmp", "/host/t mp", "/host/t\xffmp", "/host/tmp/", "/host//tmp"} {
		t.Setenv("TMPDIR", dir)
		if got, err := hostTemp(); err == nil || !strings.Contains(err.Error(), "plain absolute TMPDIR") {
			t.Errorf("TMPDIR %q: %q, %v", dir, got, err)
		}
	}
	t.Setenv("TMPDIR", tmp)
	if got, err := hostTemp(); got != tmp || err != nil {
		t.Fatalf("plain TMPDIR: %q, %v", got, err)
	}
}
