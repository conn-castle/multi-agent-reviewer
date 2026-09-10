package reviewer

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestValidateRequestRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	head := initGitCheckout(t, checkout)
	contextPath := filepath.Join(dir, "context.md")
	if err := os.WriteFile(contextPath, []byte("pr"), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "out.txt")
	valid := ReviewRequest{
		CheckoutPath: checkout,
		ContextPath:  contextPath,
		BaseCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadCommit:   head,
		OutputPath:   output,
		Model:        "model",
		Reasoning:    "high",
	}
	if err := validateRequest(Codex, valid); err != nil {
		t.Fatal(err)
	}
	stale := valid
	if err := os.WriteFile(output, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Classify(validateRequest(Codex, stale)) != InvalidOutput {
		t.Fatal("existing output must be stale/invalid")
	}
	_ = os.Remove(output)
	same := valid
	same.HeadCommit = same.BaseCommit
	if Classify(validateRequest(Codex, same)) != InvalidRequest {
		t.Fatal("identical commits must be invalid")
	}
	rel := valid
	rel.CheckoutPath = "relative"
	if Classify(validateRequest(Codex, rel)) != InvalidRequest {
		t.Fatal("relative checkout must be invalid")
	}
}

func TestWriteAcceptedOutputRejectsEmptyNonUTF8OversizedAndCredentials(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string, body []byte) error {
		_, err := writeAcceptedOutput(Codex, filepath.Join(dir, name), body)
		return err
	}
	if Classify(write("empty", []byte("  \n"))) != InvalidOutput {
		t.Fatal("empty output")
	}
	if Classify(write("unicode-space", []byte("\u00a0\n"))) != InvalidOutput {
		t.Fatal("unicode whitespace-only output")
	}
	if Classify(write("utf", []byte{0xff, 0xfe})) != InvalidOutput {
		t.Fatal("non-utf8")
	}
	if Classify(write("big", bytes.Repeat([]byte("a"), OutputLimitBytes+1))) != InvalidOutput {
		t.Fatal("oversized")
	}
	credErr := write("cred", []byte("token sk-ant-api03-"+strings.Repeat("A", 24)))
	if Classify(credErr) != CredentialDetected {
		t.Fatalf("credential = %v", credErr)
	}
	if _, err := os.Stat(filepath.Join(dir, "cred")); !os.IsNotExist(err) {
		t.Fatal("credential body must not remain")
	}
	if strings.Contains(credErr.Error(), "sk-ant-") {
		t.Fatalf("error leaked credential: %v", credErr)
	}
	oauthErr := write("google-oauth", []byte("token ya29."+strings.Repeat("A", 24)))
	if Classify(oauthErr) != CredentialDetected {
		t.Fatalf("google oauth = %v", oauthErr)
	}
	refreshErr := write("google-refresh", []byte("token 1//"+strings.Repeat("B", 24)))
	if Classify(refreshErr) != CredentialDetected {
		t.Fatalf("google refresh = %v", refreshErr)
	}
	if _, err := writeAcceptedOutput(Codex, filepath.Join(dir, "ok"), []byte("findings\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := writeAcceptedOutput(Codex, filepath.Join(dir, "limit-discussion"), []byte("The retry loop can hit your session limit during a large review.")); err != nil {
		t.Fatalf("legitimate review discussion was rejected: %v", err)
	}
	if _, err := writeAcceptedOutput(Codex, filepath.Join(dir, "claude-limit-text"), []byte("You've hit your session limit · resets later")); err != nil {
		t.Fatalf("Claude-specific terminal text affected another provider: %v", err)
	}
}

func TestClaudeUsageLimitRetainsNonUTCResetTimezone(t *testing.T) {
	class, message, ok := classifyProviderBody(Claude, []byte("You've hit your session limit · resets 3am (America/New_York)"))
	if !ok || class != UsageLimit || !strings.Contains(message, "resets 3am (America/New_York)") {
		t.Fatalf("lost timezone: class=%s ok=%v message=%q", class, ok, message)
	}
	class, message, ok = classifyProviderBody(Claude, []byte("You've hit your session limit · resets 9:00am PST"))
	if !ok || class != UsageLimit || !strings.Contains(message, "resets 9:00am PST") {
		t.Fatalf("lost unparenthesized timezone: class=%s ok=%v message=%q", class, ok, message)
	}
}

func TestValidateRequestRejectsNonSHACommits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	contextPath := filepath.Join(dir, "context.md")
	if err := os.WriteFile(contextPath, []byte("pr"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := ReviewRequest{
		CheckoutPath: checkout,
		ContextPath:  contextPath,
		BaseCommit:   "HEAD",
		HeadCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OutputPath:   filepath.Join(dir, "out.txt"),
		Model:        "model",
		Reasoning:    "high",
	}
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("non-hex commit must be invalid")
	}
	req.BaseCommit = "AAAAAAAAAA" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("uppercase commit must be invalid")
	}
	req.BaseCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("short commit must be invalid")
	}
}

func TestWriteOutputDoesNotLeaveUnvalidatedDestination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dest := filepath.Join(dir, "native-output")
	secret := "token sk-ant-api03-" + strings.Repeat("A", 24)
	if Classify(errorOf((Config{}).writeOutput(Codex, dest, []byte(secret)))) != CredentialDetected {
		t.Fatal("credential must be detected before copy")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("unvalidated body was retained at the destination")
	}
}

func errorOf(meta OutputMeta, err error) error { return err }

func TestExtractRequiresExactlyOneJSONDocument(t *testing.T) {
	t.Parallel()
	ok := []byte(`{"type":"result","subtype":"success","is_error":false,"result":"findings"}` + "\n")
	body, err := extractClaudeResult(ok)
	if err != nil || string(body) != "findings" {
		t.Fatalf("trailing newline body=%q err=%v", body, err)
	}
	two := []byte(`{"type":"result","subtype":"success","is_error":false,"result":"one"}{"type":"result","subtype":"success","is_error":false,"result":"two"}`)
	if Classify(errorExtract(extractClaudeResult(two))) != InvalidOutput {
		t.Fatal("second JSON document must be rejected")
	}
	grokOK := []byte(`{"stopReason":"end_turn","text":"ok"}` + "\n\n")
	if _, err := extractGrokResult(grokOK); err != nil {
		t.Fatal(err)
	}
	grokTwo := []byte(`{"stopReason":"end_turn","text":"one"}{"stopReason":"end_turn","text":"two"}`)
	if Classify(errorExtract(extractGrokResult(grokTwo))) != InvalidOutput {
		t.Fatal("grok second JSON document must be rejected")
	}
	for reason, want := range map[string]string{
		"max_tokens":        "max_tokens",
		"max_turn_requests": "max_turn_requests",
		"refusal":           "refusal",
		"cancelled":         "cancelled",
		"future_reason":     "unrecognized incomplete",
	} {
		_, err := extractGrokResult([]byte(`{"stopReason":"` + reason + `","text":"partial"}`))
		if Classify(err) != InvalidOutput || !strings.Contains(err.Error(), want) {
			t.Fatalf("stopReason %q err=%v", reason, err)
		}
	}
}

func errorExtract(body []byte, err error) error { return err }

func TestValidateRequestRejectsNonRegularContextAndMismatchedHead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	head := initGitCheckout(t, checkout)
	fifo := filepath.Join(dir, "context.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	req := ReviewRequest{
		CheckoutPath: checkout,
		ContextPath:  fifo,
		BaseCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadCommit:   head,
		OutputPath:   filepath.Join(dir, "out.txt"),
		Model:        "model",
		Reasoning:    "high",
	}
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("non-regular context must be invalid")
	}
	contextPath := filepath.Join(dir, "context.md")
	if err := os.WriteFile(contextPath, []byte("pr"), 0o644); err != nil {
		t.Fatal(err)
	}
	req.ContextPath = contextPath
	req.HeadCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("mismatched checkout HEAD must be invalid")
	}
	bare := filepath.Join(dir, "not-git")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	req.CheckoutPath = bare
	req.HeadCommit = head
	if Classify(validateRequest(Codex, req)) != InvalidRequest {
		t.Fatal("non-git checkout must be invalid")
	}
}

func TestTomlQuotedUsesTOMLEscapes(t *testing.T) {
	t.Parallel()
	got := tomlQuoted("line\x01\"\\")
	if strings.Contains(got, `\x01`) {
		t.Fatalf("go hex escape leaked into TOML: %q", got)
	}
	if got != `"line\u0001\"\\"` {
		t.Fatalf("toml quoted=%q", got)
	}
}
