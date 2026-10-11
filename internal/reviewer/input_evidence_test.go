package reviewer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Exercise retained stdin through the real native subprocess boundary. Expected
// bytes include both lossless diagnostic text and removal of synthetic secrets.
func TestNativeInputEvidencePreservesTextAndRemovesCredentials(t *testing.T) {
	binaryText := append([]byte("café\rquoted \\n and Unicode separator \u2028 "), 0xff, 0xc0, 0xaf)
	cases := []struct {
		name        string
		input, want []byte
		secrets     []string
		redacted    bool
		hostReject  bool
	}{
		{
			name:  "plain text preserves original bytes",
			input: binaryText, want: binaryText,
		},
		{
			name:  "malformed JSON remains diagnostic text",
			input: []byte(`{"text":"keep"`), want: []byte(`{"text":"keep"`),
		},
		{
			name:  "safe JSON preserves formatting",
			input: []byte(` {"text":"keep", "number":1} `), want: []byte(` {"text":"keep", "number":1} `),
		},
		{
			name:    "embedded JSON removes an escaped registered credential",
			input:   []byte("Review this source.\n" + `{"source":"private\u002dfixture","safe":"keep"}` + "\n"),
			want:    []byte("Review this source.\n" + `{"safe":"keep","source":"[REDACTED]"}` + "\n"),
			secrets: []string{"private-fixture"}, redacted: true,
		},
		{
			name:  "redaction removes a registered credential formed by masking",
			input: []byte("Bearer abc suffix"), want: []byte("[REDACTED]"),
			secrets: []string{"[REDACTED] suffix"}, redacted: true,
		},
		{
			name:  "multiline private key preserves surrounding text",
			input: []byte("before -----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 64) + "\n-----END PRIVATE KEY-----\nafter\n"),
			want:  []byte("before [REDACTED PRIVATE KEY]\nafter\n"), redacted: true,
		},
		{
			name:  "recursive JSON decodes an escaped credential prefix",
			input: []byte(`{"nested":[{"text":"\u0067hp_` + strings.Repeat("A", 36) + `"}],"safe":"keep"}`),
			want:  []byte("{\"nested\":[{\"text\":\"[REDACTED]\"}],\"safe\":\"keep\"}\n"), redacted: true, hostReject: true,
		},
		{
			name:  "JSONL decodes an escaped credential prefix",
			input: []byte("{\"text\":\"\\u0067hp_" + strings.Repeat("A", 36) + "\"}\n{\"text\":\"keep\"}\n"),
			want:  []byte("{\"text\":\"[REDACTED]\"}\n{\"text\":\"keep\"}\n"), redacted: true, hostReject: true,
		},
		{
			name:    "registered secret masking creates a credential word boundary",
			input:   []byte("maskmeghp_" + strings.Repeat("A", 36)),
			want:    []byte("[REDACTED][REDACTED]"),
			secrets: []string{"maskme"}, redacted: true,
		},
	}
	// Exercise each accepted credential form through capture and the trusted
	// host recheck, including case-insensitive forms without a literal prefix.
	var credentialInput, credentialWant strings.Builder
	for _, form := range []struct{ name, token string }{
		{"aws id", "AKIA" + strings.Repeat("A", 16)},
		{"github personal", "ghp_" + strings.Repeat("A", 36)},
		{"github oauth", "gho_" + strings.Repeat("A", 36)},
		{"github user", "ghu_" + strings.Repeat("A", 36)},
		{"github server", "ghs_" + strings.Repeat("A", 36)},
		{"github refresh", "ghr_" + strings.Repeat("A", 36)},
		{"github fine grained", "github_pat_" + strings.Repeat("A", 20)},
		{"anthropic", "sk-ant-" + strings.Repeat("A", 20)},
		{"openai", "sk-" + strings.Repeat("A", 20)},
		{"openai project", "sk-proj-" + strings.Repeat("A", 20)},
		{"openai service", "sk-svcacct-" + strings.Repeat("A", 20)},
		{"xai", "xai-" + strings.Repeat("A", 20)},
		{"google", "AIza" + strings.Repeat("A", 20)},
		{"google oauth", "ya29." + strings.Repeat("A", 20)},
		{"google refresh", "1//" + strings.Repeat("A", 20)},
		{"postgres", "postgres://user:password@"},
		{"mysql uppercase", "MYSQL://user:password@"},
		{"mongodb", "mongodb://user:password@"},
		{"redis", "redis://user:password@"},
		{"postgres unicode case", "poſtgreſ://user:password@"},
		{"mysql unicode case", "myſql://user:password@"},
		{"redis unicode case", "rediſ://user:password@"},
		{"aws secret", "aws_secret_access_key = opaque"},
		{"aws secret uppercase", "AWS-SECRET-ACCESS-KEY: opaque"},
		{"aws secret camel case", "awsSecretAccessKey=opaque"},
		{"aws secret unicode case", "awſ_ſecret_acceſſ_Key=opaque"},
	} {
		t.Run("credential form "+form.name, func(t *testing.T) {
			if reviewer.SafeDiagnostic([]byte("before " + form.token + " after")) {
				t.Fatal("trusted host accepted unredacted credential material")
			}
		})
		fmt.Fprintf(&credentialInput, "%s: before %s after\n", form.name, form.token)
		fmt.Fprintf(&credentialWant, "%s: before [REDACTED] after\n", form.name)
	}
	// One real capture verifies every expected replacement without repeating
	// subprocess startup and durable writes for each small credential fixture.
	cases = append(cases, struct {
		name        string
		input, want []byte
		secrets     []string
		redacted    bool
		hostReject  bool
	}{
		name:  "all credential forms retained safely",
		input: []byte(credentialInput.String()), want: []byte(credentialWant.String()),
		redacted: true, hostReject: true,
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hostReject && reviewer.SafeDiagnostic(tc.input) {
				t.Fatal("trusted host accepted unredacted credential material")
			}
			dir := t.TempDir()
			ref := &reviewer.EvidenceReference{}
			result, err := (reviewer.NativeRunner{}).Run(context.Background(), reviewer.ProcessSpec{
				Path: "/bin/cat", Stdin: tc.input,
				Evidence: &reviewer.EvidenceConfig{Directory: dir, Prefix: "native", Provider: reviewer.Codex, Secrets: tc.secrets, Result: ref},
			})
			defer result.Zero()
			if err != nil || result.ExitCode != 0 || !bytes.Equal(result.Stdout, tc.input) {
				t.Fatalf("native input was not delivered unchanged: %v", err)
			}
			indexBytes, err := os.ReadFile(filepath.Join(dir, "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			var index reviewer.EvidenceIndex
			if err := json.Unmarshal(indexBytes, &index); err != nil {
				t.Fatal(err)
			}
			if !index.Complete || !ref.Complete || index.Gap != "" || ref.Gap != "" || ref.SizeBytes != int64(len(indexBytes)) || ref.SHA256 != fmt.Sprintf("%x", sha256.Sum256(indexBytes)) {
				t.Fatal("capture lost completeness or terminal index integrity")
			}
			var stdin, invocation []byte
			stdinChunks := 0
			for _, chunk := range index.Chunks {
				body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if chunk.Bytes != len(body) || chunk.SHA256 != fmt.Sprintf("%x", sha256.Sum256(body)) {
					t.Fatal("retained chunk lost its byte count or digest")
				}
				switch chunk.Stream {
				case "stdin":
					stdinChunks++
					stdin = append(stdin, body...)
					if chunk.Redacted != tc.redacted {
						t.Fatal("retained stdin has the wrong redaction flag")
					}
				case "invocation":
					invocation = append(invocation, body...)
				}
			}
			if stdinChunks != 1 || !bytes.Equal(stdin, tc.want) {
				t.Fatal("retained stdin changed diagnostic bytes or retained credential material")
			}
			if !reviewer.SafeDiagnostic(stdin) {
				t.Fatal("trusted host rejected sanitized stdin")
			}
			var meta struct {
				Stdin       string `json:"stdin"`
				StdinBytes  int    `json:"stdin_bytes"`
				StdinSHA256 string `json:"stdin_sha256"`
			}
			if err := json.Unmarshal(invocation, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.Stdin != "" || meta.StdinBytes != len(tc.input) || meta.StdinSHA256 != fmt.Sprintf("%x", sha256.Sum256(tc.input)) {
				t.Fatal("invocation embedded the input or lost its original size or digest")
			}
		})
	}
}
