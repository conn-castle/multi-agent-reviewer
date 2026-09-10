package reviewer

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSingleLinePEMIsDetected(t *testing.T) {
	payload := strings.Repeat("A", 64)
	for _, body := range []string{
		"-----BEGIN RSA PRIVATE KEY-----" + payload,
		"-----BEGIN RSA PRIVATE KEY----- " + payload,
		"-----BEGIN PRIVATE KEY-----" + payload + "-----END PRIVATE KEY-----",
		`{"key":"-----BEGIN EC PRIVATE KEY----- ` + payload + `"}`,
	} {
		if !ContainsCredential([]byte(body)) {
			t.Errorf("single-line PEM admitted: %q", body[:40])
		}
		if SafeDiagnostic([]byte(body)) {
			t.Errorf("single-line PEM passed diagnostic backstop: %q", body[:40])
		}
		if err := (Config{}).CheckOutput([]byte(body)); Classify(err) != CredentialDetected {
			t.Errorf("single-line PEM admitted by publication screen: %q", body[:40])
		}
	}
}

func TestPEMHeadersAndMultilineHostRecheck(t *testing.T) {
	for _, kind := range []string{"RSA PRIVATE KEY", "ENCRYPTED PRIVATE KEY", "PGP PRIVATE KEY BLOCK"} {
		body := pem.EncodeToMemory(&pem.Block{Type: kind, Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC,0123456789ABCDEF"}, Bytes: []byte(strings.Repeat("synthetic key material", 8))})
		for _, encoded := range []string{string(body), strings.ReplaceAll(string(body), "\n", `\n`)} {
			if err := (Config{}).CheckOutput([]byte(encoded)); Classify(err) != CredentialDetected {
				t.Errorf("%s admitted", kind)
			}
			path := filepath.Join(t.TempDir(), "native-output")
			if err := os.WriteFile(path, []byte(encoded), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := InspectNativeFile(Grok, path); Classify(err) != CredentialDetected {
				t.Errorf("%s host admitted", kind)
			}
			if SafeDiagnostic([]byte(encoded)) {
				t.Errorf("%s passed diagnostic backstop", kind)
			}
		}
	}
	plain := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 64) + "\n-----END PRIVATE KEY-----\n"
	if SafeDiagnostic([]byte(plain)) {
		t.Error("plaintext multiline key passed host recheck")
	}
}

func TestPromptEvidenceSurvivesTrustedRecheck(t *testing.T) {
	// Normalization prompts contain prose followed by JSON containing quoted
	// source. The embedded JSON record must receive recursive redaction too.
	input := []byte("Review this source without executing it.\n" + `{"source":"Example: {\"access_token\":\"opaque-example-secret\"}. Independent finding survives."}` + "\n")
	dir := t.TempDir()
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/cat", Stdin: input, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}})
	result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	seen := false
	for _, chunk := range index.Chunks {
		if chunk.Stream != "stdin" {
			continue
		}
		seen = true
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		if !SafeDiagnostic(body) {
			t.Fatal("captured prompt rejected at trusted handoff")
		}
		if strings.Contains(string(body), "opaque-example-secret") {
			t.Fatal("embedded credential value retained")
		}
		if !strings.Contains(string(body), "Independent finding survives.") {
			t.Fatal("unrelated source was truncated")
		}
	}
	if !seen {
		t.Fatal("prompt evidence missing")
	}
}

func TestNativeProcessRetainsSecurityDiscussionButWithholdsKeyPayload(t *testing.T) {
	// A real subprocess writes JSONL as native tools do. Only the provider's
	// emitted bytes are a fixture; pipe capture, redaction and files are real.
	discussion := "A literal -----BEGIN PRIVATE KEY----- marker is not enough. Preserve this finding and the next finding."
	payload := "-----BEGIN ENCRYPTED PRIVATE KEY-----\n" + strings.Repeat("A", 64) + "\n-----END ENCRYPTED PRIVATE KEY-----"
	var input strings.Builder
	for _, text := range []string{discussion, payload, "independent next finding"} {
		raw, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		input.Write(raw)
		input.WriteByte('\n')
	}
	dir := t.TempDir()
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/cat", Stdin: []byte(input.String()), Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}})
	result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	var retained strings.Builder
	for _, chunk := range index.Chunks {
		if chunk.Stream != "stdout" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		retained.Write(body)
	}
	if !strings.Contains(retained.String(), discussion) || !strings.Contains(retained.String(), "independent next finding") {
		t.Fatal("redactor truncated a harmless security review")
	}
	if strings.Contains(retained.String(), strings.Repeat("A", 64)) {
		t.Fatal("encrypted key payload retained")
	}
}

// PR24 Grok quoted this JSON example while reporting a redaction defect.
// Exercise both admission boundaries, not only the detector helper.
func TestSecurityReviewSurvivesOutputAdmission(t *testing.T) {
	for _, body := range []string{
		"The sequence `{\"text\":\"-----BEGIN PRIVATE KEY-----\\n\"}` followed by an empty delta clears the flag prematurely.",
		"Support `-----BEGIN ENCRYPTED PRIVATE KEY-----` as well as `-----BEGIN PRIVATE KEY-----` when redacting PEM blocks.",
	} {
		t.Run(body[:20], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "native-output")
			if err := (Config{}).CheckOutput([]byte(body)); err != nil {
				t.Fatalf("legitimate review rejected: %v", err)
			}
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := InspectNativeFile(Grok, path)
			if err != nil {
				t.Fatalf("host rejected security discussion: %v", err)
			}
			if string(got.Body) != body {
				t.Fatal("native wording changed")
			}
		})
	}
}

func TestCredentialPayloadStillRejectedAtBothBoundaries(t *testing.T) {
	for _, body := range []string{
		"-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 64),
		"-----BEGIN ENCRYPTED PRIVATE KEY-----\\n" + strings.Repeat("B", 64),
		"ghp_" + strings.Repeat("C", 36),
	} {
		if err := (Config{}).CheckOutput([]byte(body)); Classify(err) != CredentialDetected {
			t.Fatal("credential admitted by provider")
		}
		path := filepath.Join(t.TempDir(), "native-output")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := InspectNativeFile(Grok, path)
		if err == nil || got.Body != nil {
			t.Fatal("credential admitted by trusted host")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("rejected native output remains")
		}
	}
}
