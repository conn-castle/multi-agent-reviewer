package recovery

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// captureReference supplies hand-built stored evidence to the existing Resume
// fixture. It also supplies the exact reference that a stage would commit.
func (f *fixture) captureReference(t *testing.T, step, legacy string) *reviewer.EvidenceReference {
	t.Helper()
	step = strings.TrimSuffix(step, "/manifest.json")
	path := step + "/" + legacy
	prefix := "runs/" + runID + "/"
	var body []byte
	switch f.capture {
	case "":
		return &reviewer.EvidenceReference{Path: prefix + path, Gap: "controlled model has no native process"}
	case "legacy":
		body = []byte(`{"version":"execution-evidence.v1","complete":true,"chunks":[]}` + "\n")
	case "parts":
		const task = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"
		const records = `{"stream":"stdout","data":"dGVzdAo=","invocation":1}` + "\n"
		terminal := fmt.Sprintf(`{"schema_version":"agent-output.v1","parts":[{"number":1,"sha256":"%x","size_bytes":%d}],"kept_bytes":5,"dropped_bytes":0}`+"\n",
			sha256.Sum256([]byte(records)), len(records))
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := writer.Write([]byte(records + terminal)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		body = compressed.Bytes()
		path = fmt.Sprintf("%s/evidence/agent-output/0/%s/000001-%x.gz", step, base64.RawURLEncoding.EncodeToString([]byte(task)), sha256.Sum256(body))
	default:
		t.Fatalf("unknown test capture %q", f.capture)
	}
	put(t, f.s, path, body)
	return &reviewer.EvidenceReference{Path: prefix + path, SHA256: fmt.Sprintf("%x", sha256.Sum256(body)), SizeBytes: int64(len(body)), Complete: true}
}
