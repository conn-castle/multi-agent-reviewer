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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
