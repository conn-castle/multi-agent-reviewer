package publish

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestPublishRejectsUnknownAgentOutputTerminalSchema(t *testing.T) {
	fx := newFixture(t)
	const task = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	_, err := fmt.Fprintf(z, `{"schema_version":"agent-output.v9","parts":[{"number":1,"sha256":%q,"size_bytes":0}],"kept_bytes":0,"dropped_bytes":0}`+"\n", sumOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sumOf(body.Bytes())
	path := manifests.NormalizationPath(fx.normalization.ReviewerKey(), fx.normID,
		"evidence/agent-output/0/"+base64.RawURLEncoding.EncodeToString([]byte(task))+"/000001-"+digest+".gz")
	fx.putBytes(path, body.Bytes())
	fx.normalization.ExecutionEvidence = &reviewer.EvidenceReference{Path: path, SHA256: digest, SizeBytes: int64(body.Len()), Complete: true}
	fx.putManifests()
	requireRejected(t, fx, "normalization execution evidence is invalid")
}
