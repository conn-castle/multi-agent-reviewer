package reviewindex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestSealedInventoryReadAndIssueOnce(t *testing.T) {
	const prefix = "runs/abcdefghijklmnop/"
	const folder = "review/codex/codex/codexattempt0001"
	key := prefix + folder + "/output/000001.gz"
	dir := t.TempDir()
	file := filepath.Join(dir, key)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("not the committed part"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.root.Close()
	p := projection{ctx: t.Context(), source: d, prefix: prefix, objects: map[string]object{}}
	attempts := map[string]*attempt{folder + "/" + manifests.ReviewResultFile: {
		review: &manifests.ReviewResult{Capture: &reviewer.SealedEvidence{
			Parts: []agentoutput.PartInfo{{Sequence: 1, Bytes: agentoutput.SealBytes, Size: 31, SHA256: strings.Repeat("a", 64)}},
		}},
	}}
	// An earlier read may inventory an object without verifying it against
	// the committed capture.
	if _, reason := p.read(key, agentoutput.MaxPartBytes); reason != "" {
		t.Fatal(reason)
	}
	p.checkSealedParts([]string{key}, attempts)
	if len(p.issues) != 1 || p.issues[0].Key != key || p.issues[0].Reason != mismatch {
		t.Fatalf("inventoried part issues=%+v", p.issues)
	}
	seen := p.objects[key]
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	p.checkSealedParts([]string{key}, attempts)
	if len(p.issues) != 1 || p.objects[key] != seen {
		t.Fatalf("an already checked part was read again: issues=%+v", p.issues)
	}
}
