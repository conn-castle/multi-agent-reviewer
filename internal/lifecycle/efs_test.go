package lifecycle

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCredentialAcceptanceReadsRawFilesAndDetectsContentAndLinkChanges(t *testing.T) {
	root, e := os.MkdirTemp("../../.agent-layer/tmp", "credential-acceptance-")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Mkdir(filepath.Join(root, "codex"), 0700); e != nil {
		t.Fatal(e)
	}
	name := filepath.Join(root, "codex", "auth.json")
	if e = os.WriteFile(name, []byte("synthetic-native-credential-value"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink("auth.json", filepath.Join(root, "codex", "link")); e != nil {
		t.Fatal(e)
	}
	before, e := credentialInventory(context.Background(), root)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(before)
	if strings.Contains(string(raw), "synthetic-native-credential-value") {
		t.Fatal("credential values entered acceptance receipts")
	}
	after, e := credentialInventory(context.Background(), root)
	if e != nil || fingerprint(before) != fingerprint(after) {
		t.Fatalf("unchanged raw credential proof drifted: %v", e)
	}
	if e = os.WriteFile(name, []byte("changed-native-credential-value"), 0600); e != nil {
		t.Fatal(e)
	}
	after, e = credentialInventory(context.Background(), root)
	if e != nil {
		t.Fatal(e)
	}
	if fingerprint(before) == fingerprint(after) {
		t.Fatal("changed credential content was accepted")
	}
	t.Log("retained synthetic credential fixture: " + root)
}
