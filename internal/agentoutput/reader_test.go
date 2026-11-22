package agentoutput_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const step = "runs/abcdefghijklmnop/extraction/codex/normattempt00001"
const task = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"
const record1 = `{"stream":"stdout","data":"AAo=","call":1,"invocation":1}` + "\n"
const record2 = `{"stream":"diagnostic-2","data":"W1JFREFDVEVEXQ==","invocation":2,"redacted":true}` + "\n"

var denied = errors.New("fixture access denied")

type storedParts struct {
	objects map[string][]byte
	listErr error
}

func (s storedParts) ListKeys(_ context.Context, bucket, prefix string) ([]string, error) {
	if bucket != "test-bucket" || prefix != step+"/evidence/agent-output/" {
		return nil, errors.New("incorrect discovery prefix")
	}
	var keys []string
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	return keys, s.listErr
}

func (s storedParts) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	body := s.objects[key]
	if body == nil {
		return 0, "", denied
	}
	if int64(len(body)) > max {
		return 0, "", artifacts.ErrSizeLimit
	}
	_, err := dest.Write(body)
	return int64(len(body)), fmt.Sprintf("%x", sha256.Sum256(body)), err
}

func zip(t *testing.T, raw string) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	if _, err := z.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func objectPath(ordinal, number int, task string, body []byte) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(task))
	return fmt.Sprintf("%s/evidence/agent-output/%d/%s/%06d-%x.gz", step, ordinal, encoded, number, sha256.Sum256(body))
}

func terminalLine(schema string, first []byte, final string) string {
	return fmt.Sprintf(`{"schema_version":%q,"parts":[{"number":1,"sha256":"%x","size_bytes":%d},{"number":2,"sha256":"%x","size_bytes":%d}],"kept_bytes":12,"dropped_bytes":0}`+"\n",
		schema, sha256.Sum256(first), len(first), sha256.Sum256([]byte(final)), len(final))
}

func TestReadAgentOutputFromStepFolder(t *testing.T) {
	first := zip(t, record1)
	firstPath := objectPath(0, 1, task, first)
	last := zip(t, record2+terminalLine("agent-output.v1", first, record2))
	lastPath := objectPath(0, 2, task, last)
	wrongTable := zip(t, record2+terminalLine("agent-output.v1", []byte("different predecessor"), record2))
	wrongTablePath := objectPath(0, 2, task, wrongTable)
	for _, tc := range []struct {
		name     string
		objects  map[string][]byte
		gaps     []agentoutput.Gap
		wantErr  string
		retained int
	}{
		{"complete", map[string][]byte{firstPath: first, lastPath: last}, nil, "", 2},
		{"killed", map[string][]byte{firstPath: first}, []agentoutput.Gap{{Reason: "missing_terminal"}}, "", 1},
		{"hole", map[string][]byte{lastPath: last}, []agentoutput.Gap{{Reason: "missing_part", First: 1, Last: 1}}, "", 1},
		{"digest mismatch", map[string][]byte{firstPath: []byte("corrupt"), lastPath: last}, []agentoutput.Gap{{Reason: "digest_mismatch", First: 1, Last: 1}}, "integrity", 1},
		{"terminal table disagrees", map[string][]byte{firstPath: first, wrongTablePath: wrongTable}, []agentoutput.Gap{{Reason: "digest_or_size_mismatch", First: 1, Last: 1}}, "integrity", 2},
		{"read failed", map[string][]byte{firstPath: nil, lastPath: last}, []agentoutput.Gap{{Reason: "read_failed", First: 1, Last: 1}}, "access denied", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := agentoutput.Read(context.Background(), storedParts{objects: tc.objects}, "test-bucket", step)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if len(got) != 1 || got[0].TaskARN != task || got[0].LaunchOrdinal != 0 ||
				got[0].Complete != (tc.gaps == nil) || !reflect.DeepEqual(got[0].Gaps, tc.gaps) ||
				len(got[0].Records) != tc.retained {
				t.Fatalf("sequences = %+v", got)
			}
			if tc.gaps == nil {
				r := got[0].Records
				if !bytes.Equal(r[0].Data, []byte{0, '\n'}) || r[0].Stream != "stdout" || r[0].Call != 1 || r[0].Invocation != 1 ||
					string(r[1].Data) != "[REDACTED]" || r[1].Stream != "diagnostic-2" || r[1].Invocation != 2 || !r[1].Redacted {
					t.Fatalf("records = %+v", r)
				}
			}
		})
	}
}

func TestReadAgentOutputRejectsAnUnknownTerminalSchema(t *testing.T) {
	first := zip(t, record1)
	last := zip(t, record2+terminalLine("agent-output.v9", first, record2))
	source := storedParts{objects: map[string][]byte{
		objectPath(1, 1, task, first): first,
		objectPath(1, 2, task, last):  last,
	}}
	got, err := agentoutput.Read(context.Background(), source, "test-bucket", step)
	if err == nil || !strings.Contains(err.Error(), "schema unsupported") ||
		len(got) != 1 || got[0].Complete || got[0].Terminal != nil {
		t.Fatalf("sequences = %+v, error = %v", got, err)
	}
}

func TestReadAgentOutputSeparatesTasksAndPropagatesListDenial(t *testing.T) {
	first := zip(t, record1)
	otherTask := strings.TrimSuffix(task, "f") + "0"
	source := storedParts{objects: map[string][]byte{
		objectPath(1, 1, task, first):         first,
		objectPath(1, 1, otherTask, first):    first,
		objectPath(2, 1, task, first):         first,
		step + "/evidence/call-01/index.json": []byte(`{"version":"execution-evidence.v1"}`),
	}}
	got, err := agentoutput.Read(context.Background(), source, "test-bucket", step)
	if err != nil || len(got) != 3 || got[0].TaskARN != otherTask || got[1].TaskARN != task || got[2].LaunchOrdinal != 2 {
		t.Fatalf("sequences = %+v, error = %v", got, err)
	}
	source.listErr = denied
	if got, err = agentoutput.Read(context.Background(), source, "test-bucket", step); got != nil || !errors.Is(err, denied) {
		t.Fatalf("list denial: sequences = %+v, error = %v", got, err)
	}
}

func TestReadAgentOutputReportsStrayKeysWithoutHidingOtherSequences(t *testing.T) {
	first := zip(t, record1)
	last := zip(t, record2+terminalLine("agent-output.v1", first, record2))
	otherTask := strings.TrimSuffix(task, "f") + "0"
	otherFolder := step + "/evidence/agent-output/0/" + base64.RawURLEncoding.EncodeToString([]byte(otherTask)) + "/"
	source := storedParts{objects: map[string][]byte{
		objectPath(0, 1, task, first):                  first,
		objectPath(0, 2, task, last):                   last,
		otherFolder:                                    {},
		otherFolder + "tmp.json":                       []byte("{}"),
		otherFolder + "../x":                           []byte("stray"),
		otherFolder + "x\x01":                          []byte("stray"),
		step + "/evidence/agent-output/notes.txt":      []byte("stray"),
		step + "/evidence/agent-output/7/not-a-task/x": []byte("stray"),
	}}
	got, err := agentoutput.Read(context.Background(), source, "test-bucket", step)
	if err == nil || !strings.Contains(err.Error(), "2 agent output keys are outside any launch sequence") ||
		strings.Count(err.Error(), "agent output launch 0 task "+otherTask+": key is not a part name") != 4 ||
		strings.Contains(err.Error(), "launch folder") {
		t.Fatalf("error = %v", err)
	}
	if len(got) != 2 || got[0].TaskARN != otherTask || got[1].TaskARN != task {
		t.Fatalf("sequences = %+v", got)
	}
	wantStray := []agentoutput.Gap{{Reason: "invalid_part_key"}, {Reason: "invalid_part_key"}, {Reason: "invalid_part_key"}, {Reason: "invalid_part_key"}, {Reason: "missing_terminal"}}
	if got[0].Complete || !reflect.DeepEqual(got[0].Gaps, wantStray) || len(got[0].Records) != 0 {
		t.Fatalf("stray sequence = %+v", got[0])
	}
	if !got[1].Complete || got[1].Gaps != nil || len(got[1].Records) != 2 || got[1].Terminal == nil {
		t.Fatalf("verified sequence = %+v", got[1])
	}
}

func TestReadAgentOutputBoundsTheDeclaredKeptBytesWhenAPartIsMissing(t *testing.T) {
	// Part 1 decodes to two bytes and the terminal-only part 3 lists a part 2
	// that was never stored, which can add at most one part's plain bytes.
	first := zip(t, record1)
	missing := fmt.Sprintf("%x", sha256.Sum256([]byte("missing part")))
	terminal := func(kept int64) []byte {
		return zip(t, fmt.Sprintf(`{"schema_version":"agent-output.v1","parts":[{"number":1,"sha256":"%x","size_bytes":%d},{"number":2,"sha256":"%s","size_bytes":100},{"number":3,"sha256":"%x","size_bytes":0}],"kept_bytes":%d,"dropped_bytes":0}`+"\n",
			sha256.Sum256(first), len(first), missing, sha256.Sum256(nil), kept))
	}
	for _, tc := range []struct {
		name string
		kept int64
		gaps []agentoutput.Gap
	}{
		{"plausible total", 2 + 50, []agentoutput.Gap{{Reason: "missing_part", First: 2, Last: 2}}},
		{"largest plausible total", 2 + agentoutput.MaxPlainBytes, []agentoutput.Gap{{Reason: "missing_part", First: 2, Last: 2}}},
		{"below the verified bytes", 1, []agentoutput.Gap{{Reason: "missing_part", First: 2, Last: 2}, {Reason: "kept_size_mismatch", First: 3, Last: 3}}},
		{"beyond what the missing part can hold", 2 + agentoutput.MaxPlainBytes + 1, []agentoutput.Gap{{Reason: "missing_part", First: 2, Last: 2}, {Reason: "kept_size_mismatch", First: 3, Last: 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last := terminal(tc.kept)
			source := storedParts{objects: map[string][]byte{objectPath(0, 1, task, first): first, objectPath(0, 3, task, last): last}}
			got, err := agentoutput.Read(context.Background(), source, "test-bucket", step)
			mismatch := len(tc.gaps) == 2
			if (err != nil) != mismatch || len(got) != 1 || got[0].Complete || !reflect.DeepEqual(got[0].Gaps, tc.gaps) {
				t.Fatalf("sequences = %+v, error = %v", got, err)
			}
		})
	}
}

func TestReadAgentOutputRequiresEveryPartTableMember(t *testing.T) {
	first := zip(t, record1)
	line := fmt.Sprintf(`{"schema_version":"agent-output.v1","parts":[{"number":1,"sha256":"%x","size_bytes":%d},{"number":2,"sha256":"%x"}],"kept_bytes":2,"dropped_bytes":0}`+"\n",
		sha256.Sum256(first), len(first), sha256.Sum256(nil))
	last := zip(t, line)
	source := storedParts{objects: map[string][]byte{objectPath(0, 1, task, first): first, objectPath(0, 2, task, last): last}}
	got, err := agentoutput.Read(context.Background(), source, "test-bucket", step)
	want := []agentoutput.Gap{{Reason: "missing_terminal"}, {Reason: "invalid_part", First: 2, Last: 2}}
	if err == nil || len(got) != 1 || got[0].Complete || got[0].Terminal != nil || !reflect.DeepEqual(got[0].Gaps, want) {
		t.Fatalf("sequences = %+v, error = %v", got, err)
	}
	if err := agentoutput.VerifyTerminal(objectPath(0, 2, task, last), last, true); err == nil {
		t.Fatal("terminal without size_bytes verified")
	}
	complete := zip(t, strings.Replace(line, `"}],"kept`, `","size_bytes":0}],"kept`, 1))
	if err := agentoutput.VerifyTerminal(objectPath(0, 2, task, complete), complete, true); err != nil {
		t.Fatalf("explicit zero size rejected: %v", err)
	}
}
