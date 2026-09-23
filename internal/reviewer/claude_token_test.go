package reviewer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalSetupTokenUsesHostedCredentialContract(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "setup-token")
	token := "sk-ant-oat01-" + strings.Repeat("a", 32)
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadClaudeSetupToken(path)
	if err != nil || got != token {
		t.Fatal("setup token could not be read")
	}
	inv, err := openInvocation(Claude, Config{AuthSource: root, Runtime: filepath.Join(root, "runtime"), ClaudeOAuthToken: got})
	if err != nil {
		t.Fatal(err)
	}
	// Native Claude atomically replaces its private credentials file. With
	// setup-token auth this must not fail, copy state back, or touch the token.
	if err := atomicReplaceFile(filepath.Join(inv.Auth, claudeCredentialsRel), []byte("native private metadata"), 0600, nil); err != nil {
		t.Fatal(err)
	}
	if err := inv.finish(nil); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != token+"\n" {
		t.Fatal("native metadata overwrote the setup token")
	}
	if _, err := os.Stat(filepath.Join(root, claudeCredentialsRel)); !os.IsNotExist(err) {
		t.Fatal("private native credentials copied to shared storage")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClaudeSetupToken(link); err == nil {
		t.Fatal("symlink token accepted")
	}
	if err := os.WriteFile(path, []byte("not-a-setup-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClaudeSetupToken(path); err == nil {
		t.Fatal("arbitrary credentials accepted")
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClaudeSetupToken(path); err == nil {
		t.Fatal("group/other-readable setup-token accepted")
	}
}

func TestCredentialReadSupportsContainerRootMount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "setup-token")
	token := []byte("sk-ant-oat01-" + strings.Repeat("b", 32))
	if err := os.WriteFile(path, token, 0600); err != nil {
		t.Fatal(err)
	}
	// Docker can mount one credential directly below /. Resolve the actual
	// temporary file through a filesystem-root anchor to exercise that case.
	got, err := readConfinedCredential("/", strings.TrimPrefix(path, "/"))
	if err != nil || string(got) != string(token) {
		t.Fatal("filesystem-root credential anchor failed")
	}
}

func TestValidClaudeSetupTokenForm(t *testing.T) {
	for _, token := range []string{
		"sk-ant-oat01-" + strings.Repeat("a", 20),
		"sk-ant-oat01-" + strings.Repeat("Z9_-", 128),
	} {
		if !ValidClaudeSetupToken(token) {
			t.Fatalf("valid setup token rejected: %d bytes", len(token))
		}
	}
	for _, token := range []string{
		"",
		"not-a-token",
		"sk-ant-oat01-" + strings.Repeat("a", 19),
		"sk-ant-oat01-" + strings.Repeat("a", 513),
		"sk-ant-api03-" + strings.Repeat("a", 32),
		" sk-ant-oat01-" + strings.Repeat("a", 32),
		"sk-ant-oat01-" + strings.Repeat("a", 32) + "\n",
		"sk-ant-oat01-" + strings.Repeat("a", 32) + "!",
	} {
		if ValidClaudeSetupToken(token) {
			t.Fatalf("invalid setup token accepted: %q", token)
		}
	}
}
