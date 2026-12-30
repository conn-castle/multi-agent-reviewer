package browserinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestReleaseDownloadVerifiesSmallOriginalBytesAndIsolatesBearer(t *testing.T) {
	body := []byte(" {\n\"version\":\"v1.2.3\"}\n")
	sum := sha256.Sum256(body)
	checksum := hex.EncodeToString(sum[:])
	for _, scenario := range []string{"valid", "checksum", "length", "oversize", "origin", "redirect"} {
		t.Run(scenario, func(t *testing.T) {
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			downloads := 0
			http.DefaultTransport = testevidence.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				status := 200
				var raw []byte
				if r.URL.Host == "multiagentreviewer.com" {
					if r.URL.Path != "/api/installation-downloads/release" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("s", 43) {
						t.Fatal("incorrect authorization boundary")
					}
					grant := downloadGrant{URL: "https://assets.s3.amazonaws.com/release.json", SHA256: checksum, Bytes: int64(len(body))}
					switch scenario {
					case "length":
						grant.Bytes++
					case "oversize":
						grant.Bytes = maxReleaseBytes + 1
					case "origin":
						grant.URL = "https://evil.example/release.json"
					case "redirect":
						status = 302
					}
					raw, _ = json.Marshal(grant)
				} else {
					downloads++
					if r.Header.Get("Authorization") != "" {
						t.Fatal("bearer forwarded to S3")
					}
					raw = body
					if scenario == "checksum" {
						raw = bytes.Repeat([]byte("x"), len(body))
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
			})
			path := filepath.Join(t.TempDir(), "release.json")
			err := downloadRelease(context.Background(), strings.Repeat("s", 43), checksum, path)
			if scenario == "valid" {
				got, _ := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("original bytes: %q %v", got, err)
				}
			} else if err == nil {
				t.Fatal("invalid transfer accepted")
			}
			if (scenario == "oversize" || scenario == "origin" || scenario == "redirect") && downloads != 0 {
				t.Fatal("download occurred before grant validation")
			}
		})
	}
}
