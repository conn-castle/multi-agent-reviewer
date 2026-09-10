package reviewer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEvidenceRetainsBothStreamsOnFailureAndParserOverflow(t *testing.T) {
	for _, test := range []struct {
		name, script string
		limit        int
	}{
		{"failure", "printf 'review progress\\n'; printf 'model is unavailable\\n' >&2; exit 1", 1024},
		{"overflow", "printf 'the whole native response beyond parser limit\\n'", 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			ref := &EvidenceReference{}
			result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", test.script}, Limit: test.limit, Evidence: &EvidenceConfig{Result: ref, Directory: dir, Prefix: "native", Provider: Codex}})
			defer result.Zero()
			if err == nil {
				t.Fatal("expected native/parsing failure")
			}
			index := readEvidenceIndex(t, dir)
			indexBytes, readErr := os.ReadFile(filepath.Join(dir, "index.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if ref.SHA256 != sha256Hex(indexBytes) || ref.SizeBytes != int64(len(indexBytes)) || !ref.Complete {
				t.Fatal("caller lacks an integrity-bound evidence index")
			}
			if !index.Complete {
				t.Fatalf("transport evidence incomplete: %+v", index)
			}
			var stdout, stderr strings.Builder
			for _, chunk := range index.Chunks {
				raw, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if chunk.Stream == "stdout" {
					stdout.Write(raw)
				}
				if chunk.Stream == "stderr" {
					stderr.Write(raw)
				}
			}
			if test.name == "failure" && (stdout.String() != "review progress\n" || stderr.String() != "model is unavailable\n") {
				t.Fatalf("lost emitted output: %q %q", stdout.String(), stderr.String())
			}
			if test.name == "overflow" && stdout.String() != "the whole native response beyond parser limit\n" {
				t.Fatal("parser limit truncated durable evidence")
			}
		})
	}
}

func TestEvidenceCancellationRetainsPartialAndDiagnosticOutput(t *testing.T) {
	dir := t.TempDir()
	debug := filepath.Join(t.TempDir(), "native.log")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `printf 'tool started\n'; printf 'native diagnostic\n' > "$1"; sleep 10`, "sh", debug}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}, DiagnosticFiles: []string{debug}})
	defer result.Zero()
	if err == nil {
		t.Fatal("cancelled invocation reported success")
	}
	index := readEvidenceIndex(t, dir)
	var all strings.Builder
	for _, chunk := range index.Chunks {
		b, e := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if e != nil {
			t.Fatal(e)
		}
		all.Write(b)
	}
	if !strings.Contains(all.String(), "tool started") || !strings.Contains(all.String(), "native diagnostic") {
		t.Fatal("partial output lost on cancellation")
	}
	if index.ExitCode == 0 && index.Signal == "" {
		t.Fatal("cancellation exit evidence missing")
	}
}

func readEvidenceIndex(t *testing.T, dir string) EvidenceIndex {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index EvidenceIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	return index
}

func TestPEMContinuationAfterCommitIsMarkedRedacted(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(&EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout").(*evidenceStream)
	_, _ = w.Write([]byte("-----BEGIN PRIVATE KEY-----\n"))
	c.mu.Lock()
	w.commit() // Deterministically exercise a timer boundary, without waiting.
	c.mu.Unlock()
	_, _ = w.Write([]byte("QUJDREVGR0hJSktMTU5PUA==\n"))
	c.mu.Lock()
	w.commit() // An empty commit must not forget that bytes were withheld.
	c.mu.Unlock()
	_, _ = w.Write([]byte("-----END PRIVATE KEY-----\nnext finding\n"))
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	if len(index.Chunks) != 2 || !index.Chunks[1].Redacted {
		t.Fatal("continuation omission not recorded")
	}
}

func TestEvidenceRedactsSplitKnownTokensAndPEM(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(&EvidenceConfig{Directory: dir, Prefix: "native", Secrets: []string{"synthetic-private-token"}})
	w := c.stream("stderr")
	for _, part := range []string{"diagnosis before synthetic-", "private-token after\n", "-----BEGIN PRIVATE KEY-----\n", "private payload\n", "-----END PRIVATE KEY-----\n", "recoverable error\n"} {
		_, _ = w.Write([]byte(part))
	}
	if err := c.finish(ProcessResult{ExitCode: 1}, nil); err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	var all strings.Builder
	for _, ch := range index.Chunks {
		raw, _ := os.ReadFile(filepath.Join(dir, filepath.Base(ch.Key)))
		all.Write(raw)
	}
	for _, secret := range []string{"synthetic-private-token", "private payload"} {
		if strings.Contains(all.String(), secret) {
			t.Fatal("credential retained")
		}
	}
	if !strings.Contains(all.String(), "diagnosis before [REDACTED] after") || !strings.Contains(all.String(), "recoverable error") {
		t.Fatalf("useful diagnostic discarded: %q", all.String())
	}
}

func TestEvidenceStorageFailureFailsProcess(t *testing.T) {
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}, Evidence: &EvidenceConfig{Prefix: "native"}})
	defer result.Zero()
	if err == nil || !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("missing capture failure: %v", err)
	}
}

func TestUnsafeOversizeRecordDoesNotEraseSafeSurroundings(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(&EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	_, _ = w.Write([]byte("before\n"))
	_, _ = w.Write([]byte(strings.Repeat("x", (4<<20)+1) + "\nafter\n"))
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("oversize record not reported")
	}
	index := readEvidenceIndex(t, dir)
	if index.Complete {
		t.Fatal("capture gap called complete")
	}
	var all strings.Builder
	for _, ch := range index.Chunks {
		b, _ := os.ReadFile(filepath.Join(dir, filepath.Base(ch.Key)))
		all.Write(b)
	}
	if !strings.Contains(all.String(), "before\n") || !strings.Contains(all.String(), "after\n") {
		t.Fatal("capture gap erased safe surrounding records")
	}
}

func TestEvidenceInvocationRecordsStdinDigestNotPayload(t *testing.T) {
	dir := t.TempDir()
	stdin := []byte(strings.Repeat("n", 4<<20))
	ref := &EvidenceReference{}
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path:  "/bin/sh",
		Args:  []string{"-c", "cat >/dev/null"},
		Stdin: stdin,
		Evidence: &EvidenceConfig{
			Result:    ref,
			Directory: dir,
			Prefix:    "native",
			Provider:  Codex,
		},
	})
	defer result.Zero()
	if err != nil {
		t.Fatalf("large stdin failed the process: %v", err)
	}
	if !ref.Complete {
		t.Fatalf("evidence incomplete: %+v", ref)
	}
	index := readEvidenceIndex(t, dir)
	var invocation strings.Builder
	var retainedInput strings.Builder
	for _, chunk := range index.Chunks {
		raw, readErr := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if chunk.Stream == "invocation" {
			if strings.Contains(string(raw), strings.Repeat("n", 32)) {
				t.Fatal("large stdin embedded in invocation JSON")
			}
			invocation.Write(raw)
		}
		if chunk.Stream == "stdin" {
			retainedInput.Write(raw)
		}
	}
	if retainedInput.String() != string(stdin) {
		t.Fatal("safe stdin was not retained separately")
	}
	var meta struct {
		Stdin       string `json:"stdin"`
		StdinBytes  int    `json:"stdin_bytes"`
		StdinSHA256 string `json:"stdin_sha256"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(invocation.String())), &meta); err != nil {
		t.Fatalf("invocation=%q err=%v", invocation.String(), err)
	}
	if meta.Stdin != "" || meta.StdinBytes != len(stdin) || meta.StdinSHA256 != sha256Hex(stdin) {
		t.Fatalf("invocation metadata=%+v", meta)
	}
}

func TestPublicationCredentialScreenDoesNotRejectSecurityFindings(t *testing.T) {
	cfg := Config{Evidence: &EvidenceConfig{Secrets: []string{"synthetic-private-token"}}}
	for _, body := range []string{"The raw Authorization header logs Bearer tokens in cleartext.", "Remove access_token = placeholder from the example."} {
		if err := cfg.CheckOutput([]byte(body)); err != nil {
			t.Fatalf("ordinary finding rejected: %v", err)
		}
	}
	for _, body := range []string{`synthetic-private-token`, `{"body":"synthetic-\u0070rivate-token"}`, `{"body":"-----BEGIN PRIVATE KEY-----\nQUJDREVGR0hJSktMTU5PUA=="}`} {
		if err := cfg.CheckOutput([]byte(body)); Classify(err) != CredentialDetected {
			t.Fatalf("credential accepted: %v", err)
		}
	}
}
