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
	before, e := CredentialInventory(context.Background(), root)
	if e != nil {
		t.Fatal(e)
	}
	linkRecorded := false
	for _, file := range before {
		if file.Path == filepath.Join("codex", "link") {
			linkRecorded = file.Link == "auth.json" && file.Mode&os.ModeSymlink != 0
		}
	}
	if !linkRecorded {
		t.Fatal("child symlink provenance was not recorded")
	}
	raw, _ := json.Marshal(before)
	if strings.Contains(string(raw), "synthetic-native-credential-value") {
		t.Fatal("credential values entered acceptance receipts")
	}
	after, e := CredentialInventory(context.Background(), root)
	if e != nil || fingerprint(before) != fingerprint(after) {
		t.Fatalf("unchanged raw credential proof drifted: %v", e)
	}
	if e = os.WriteFile(name, []byte("changed-native-credential-value"), 0600); e != nil {
		t.Fatal(e)
	}
	after, e = CredentialInventory(context.Background(), root)
	if e != nil {
		t.Fatal(e)
	}
	if fingerprint(before) == fingerprint(after) {
		t.Fatal("changed credential content was accepted")
	}
	link := filepath.Join(root, "codex", "link")
	if e = os.Remove(link); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink("other.json", link); e != nil {
		t.Fatal(e)
	}
	changedLink, e := CredentialInventory(context.Background(), root)
	if e != nil || fingerprint(after) == fingerprint(changedLink) {
		t.Fatalf("changed child symlink provenance was accepted: %v", e)
	}
	t.Log("retained synthetic credential fixture: " + root)
}

func TestCredentialInventoryRejectsNonDirectoryRoot(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "directory")
	if e := os.Mkdir(directory, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(directory, "auth.json"), []byte("synthetic"), 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(root, "link")
	if e := os.Symlink(directory, link); e != nil {
		t.Fatal(e)
	}
	file := filepath.Join(root, "file")
	if e := os.WriteFile(file, []byte("synthetic"), 0600); e != nil {
		t.Fatal(e)
	}
	for _, path := range []string{link, file, filepath.Join(root, "missing")} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			_, e := CredentialInventory(context.Background(), path)
			if e == nil {
				t.Fatal("non-directory inventory root accepted")
			}
			if strings.Contains(e.Error(), path) || strings.HasPrefix(SafeDiagnostic(e), "dependency failure") {
				t.Fatalf("root failure lacks an authored diagnostic: %v", e)
			}
		})
	}
}
