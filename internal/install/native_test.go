package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func nativeHash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func nativeClient(f func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: roundTripFunc(f)}
}
func nativeResponse(status int, b []byte) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Header: http.Header{"Retry-After": []string{"0"}}}
}
func TestNativeDownloadRetriesIntegrityAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		body     []byte
		limit    int64
		want     string
		calls    int
	}{
		{"transient-success", []int{500, 429, 200}, []byte("native"), 100, "", 3},
		{"exhausted", []int{503, 503, 503, 503}, []byte("native"), 100, "http_503", 4},
		{"permanent", []int{403}, []byte("native"), 100, "http_403", 1},
		{"missing", []int{404}, []byte("native"), 100, "http_404", 1},
		{"hash", []int{200}, []byte("tamper"), 100, "checksum_mismatch", 1},
		{"size", []int{200}, []byte("native"), 3, "download_size_limit", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := EmbeddedNativeRecipe().Providers["claude"]
			tool.SHA256 = nativeHash([]byte("native"))
			tool.MaxDownload = tc.limit
			calls, retries := 0, 0
			client := nativeClient(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Fatal("credential header")
				}
				status := tc.statuses[calls]
				calls++
				return nativeResponse(status, tc.body), nil
			})
			err := nativeDownload(context.Background(), client, tool, filepath.Join(t.TempDir(), "download"), func(message string) error {
				if message == "Download interrupted. Retrying automatically." {
					retries++
				}
				return nil
			})
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if calls != tc.calls || retries != calls-1 {
				t.Fatalf("calls=%d retries=%d", calls, retries)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	client := nativeClient(func(*http.Request) (*http.Response, error) { calls++; return nativeResponse(503, nil), nil })
	err := nativeDownload(ctx, client, EmbeddedNativeRecipe().Providers["claude"], filepath.Join(t.TempDir(), "cancel"), func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancel: %v calls=%d", err, calls)
	}
}
func TestNativeTruncationRetryAfterAndRedirectSafety(t *testing.T) {
	tool := EmbeddedNativeRecipe().Providers["claude"]
	tool.SHA256 = nativeHash([]byte("native"))
	calls := 0
	client := nativeClient(func(*http.Request) (*http.Response, error) {
		calls++
		r := nativeResponse(200, []byte("native"))
		if calls == 1 {
			r.ContentLength = 20
		}
		return r, nil
	})
	if err := nativeDownload(context.Background(), client, tool, filepath.Join(t.TempDir(), "raw"), nil); err != nil || calls != 2 {
		t.Fatalf("truncation retry: %v calls %d", err, calls)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, value := range []string{"120", now.Add(time.Minute).Format(http.TimeFormat)} {
		d := retryDelay(value, 0, now)
		if d > 30*time.Second || d < 29*time.Second {
			t.Fatalf("Retry-After not capped: %s", d)
		}
	}
	for _, value := range []string{"http://example.com/a", "https://user:secret@example.com/a", "https://127.0.0.1/a", "https://169.254.169.254/a", "https://[::1]/a", "https://10.0.0.1/a", "https://100.100.100.200/a", "https://localhost/a"} {
		u, _ := url.Parse(value)
		if safeNativeURL(u) {
			t.Fatalf("unsafe URL %s", value)
		}
	}
	check := nativeHTTPClient().CheckRedirect
	u, _ := url.Parse("https://new-official-cdn.example/a")
	r := &http.Request{URL: u, Header: http.Header{"Authorization": []string{"secret"}, "Cookie": []string{"secret"}}}
	if err := check(r, make([]*http.Request, 5)); err != nil || len(r.Header) != 0 {
		t.Fatal("safe CDN redirect rejected or credentials retained")
	}
	if err := check(r, make([]*http.Request, 6)); err == nil {
		t.Fatal("redirect cap missing")
	}
}
func archiveFixture(t *testing.T, headers []*tar.Header, bodies []string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for i, h := range headers {
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(bodies[i]))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(bodies[i]))
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	gz.Close()
	return out.Bytes()
}
func TestNativeArchiveRejectsUnsafeMembersAndHonorsLayout(t *testing.T) {
	tool := EmbeddedNativeRecipe().Providers["codex"]
	tool.MaxFiles = 10
	tool.MaxExtracted = 1024
	good := &tar.Header{Name: tool.Member + "bin/codex", Typeflag: tar.TypeReg, Mode: 0755}
	for _, tc := range []struct {
		name    string
		headers []*tar.Header
		bodies  []string
		limit   int64
		count   int
		want    bool
	}{
		{"tree", []*tar.Header{good}, []string{"binary"}, 1024, 10, true},
		{"traversal", []*tar.Header{{Name: "../escape", Typeflag: tar.TypeReg}}, []string{"x"}, 1024, 10, false},
		{"absolute", []*tar.Header{{Name: "/absolute", Typeflag: tar.TypeReg}}, []string{"x"}, 1024, 10, false},
		{"duplicate", []*tar.Header{good, good}, []string{"x", "y"}, 1024, 10, false},
		{"hardlink", []*tar.Header{{Name: tool.Member + "hard", Typeflag: tar.TypeLink, Linkname: "bin/codex"}}, []string{""}, 1024, 10, false},
		{"special", []*tar.Header{{Name: tool.Member + "fifo", Typeflag: tar.TypeFifo}}, []string{""}, 1024, 10, false},
		{"escaping-link", []*tar.Header{{Name: tool.Member + "link", Typeflag: tar.TypeSymlink, Linkname: "../../../../../../tmp/x"}}, []string{""}, 1024, 10, false},
		{"safe-link", []*tar.Header{good, {Name: tool.Member + "bin/alias", Typeflag: tar.TypeSymlink, Linkname: "codex"}}, []string{"x", ""}, 1024, 10, true},
		{"size", []*tar.Header{good}, []string{"too big"}, 2, 10, false},
		{"count", []*tar.Header{good, {Name: "package/README", Typeflag: tar.TypeReg}}, []string{"x", "x"}, 1024, 1, false},
		{"missing-layout", []*tar.Header{{Name: "package/README", Typeflag: tar.TypeReg}}, []string{"x"}, 1024, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "archive")
			os.WriteFile(file, archiveFixture(t, tc.headers, tc.bodies), 0600)
			recipe := tool
			recipe.MaxExtracted = tc.limit
			recipe.MaxFiles = tc.count
			entries, err := nativeEntries(recipe, file, dir)
			if (err == nil) != tc.want {
				t.Fatalf("accepted=%v: %v", err == nil, err)
			}
			if tc.want {
				e := entries["opt/providers/codex/codex"]
				if e.link != "vendor/bin/codex" {
					t.Fatal("missing exact relative launcher")
				}
			}
		})
	}
	// Antigravity's archive name is intentionally different from its runtime name.
	dir := t.TempDir()
	file := filepath.Join(dir, "archive")
	a := EmbeddedNativeRecipe().Providers["antigravity"]
	os.WriteFile(file, archiveFixture(t, []*tar.Header{{Name: "antigravity", Mode: 0755, Typeflag: tar.TypeReg}}, []string{"agy"}), 0600)
	entries, err := nativeEntries(a, file, dir)
	if err != nil || entries["opt/providers/antigravity/agy"].mode != 0555 {
		t.Fatalf("agy layout: %v", err)
	}
}
func nativeBase(t *testing.T) v1.Image {
	t.Helper()
	cfg, _ := empty.Image.ConfigFile()
	cfg.OS = "linux"
	cfg.Architecture = "amd64"
	cfg.Config.Env = []string{"PATH=/old", "KEEP=present"}
	img, err := mutate.ConfigFile(empty.Image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return img
}
func TestNativeAssemblerDeterministicAppendPreservesBaseAndENV(t *testing.T) {
	for _, p := range NativeTargets {
		t.Run(p, func(t *testing.T) {
			recipe := EmbeddedNativeRecipe()
			tool := recipe.Providers[p]
			body := []byte("binary")
			if tool.Format == "tar.gz" {
				member := tool.Member
				if p == "codex" {
					member += "bin/codex"
				}
				body = archiveFixture(t, []*tar.Header{{Name: member, Mode: 0755, Typeflag: tar.TypeReg}}, []string{"binary"})
			}
			tool.SHA256 = nativeHash(body)
			recipe.Providers[p] = tool
			base := nativeBase(t)
			before, _ := base.Digest()
			var want string
			for i := 0; i < 2; i++ {
				client := nativeClient(func(*http.Request) (*http.Response, error) { return nativeResponse(200, body), nil })
				image, cleanup, err := assembleNative(context.Background(), base, recipe, p, nil, client)
				if err != nil {
					t.Fatal(err)
				}
				d, err := image.Digest()
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					want = d.String()
				} else if want != d.String() {
					t.Fatal("fresh acquisitions produced different digests")
				}
				layers, _ := image.Layers()
				oldLayers, _ := base.Layers()
				if len(layers) != len(oldLayers)+1 {
					t.Fatal("not one append layer")
				}
				cfg, _ := image.ConfigFile()
				env := strings.Join(cfg.Config.Env, "\n")
				if !strings.Contains(env, "KEEP=present") || strings.Contains(env, "PATH=/old") || !strings.Contains(env, "MAR_NATIVE_VERSION="+p+"-") {
					t.Fatalf("runtime env: %s", env)
				}
				after, _ := base.Digest()
				if after != before {
					t.Fatal("base was rewritten")
				}
				cleanup()
			}
		})
	}
}
func TestNativeAssemblerRejectsPhysicalSymlinkEscapeAndPreservesDirectAlias(t *testing.T) {
	for _, chain := range []bool{false, true} {
		t.Run(fmt.Sprint(chain), func(t *testing.T) {
			recipe := EmbeddedNativeRecipe()
			tool := recipe.Providers["codex"]
			headers := []*tar.Header{{Name: tool.Member + "bin/codex", Typeflag: tar.TypeReg, Mode: 0755}, {Name: tool.Member + "c", Typeflag: tar.TypeDir, Mode: 0755}, {Name: tool.Member + "a/b/x", Typeflag: tar.TypeSymlink, Linkname: "../../c"}}
			bodies := []string{"binary", "", ""}
			if chain {
				headers = append(headers, &tar.Header{Name: tool.Member + "a/b/y", Typeflag: tar.TypeSymlink, Linkname: "x/../../../evil"})
				bodies = append(bodies, "")
			}
			body := archiveFixture(t, headers, bodies)
			tool.SHA256 = nativeHash(body)
			recipe.Providers["codex"] = tool
			image, cleanup, err := assembleNative(context.Background(), nativeBase(t), recipe, "codex", nil, nativeClient(func(*http.Request) (*http.Response, error) { return nativeResponse(200, body), nil }))
			defer cleanup()
			if chain {
				if err == nil || NativeFailureCode(err) != "archive_symlink_chain" || NativeTransient(err) || image != nil {
					t.Fatalf("physical escape accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("qualified direct alias refused: %v", err)
			}
			layers, err := image.Layers()
			if err != nil {
				t.Fatal(err)
			}
			stream, err := layers[len(layers)-1].Uncompressed()
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			tr := tar.NewReader(stream)
			found := false
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(h.Name, "a/b/x") {
					found = h.Typeflag == tar.TypeSymlink && h.Linkname == "../../c"
				}
			}
			if !found {
				t.Fatal("assembler discarded safe relative alias")
			}
		})
	}
}

func TestNativeRecoveredDownloadRestoresApprovedProgressBeforeAssembly(t *testing.T) {
	recipe := EmbeddedNativeRecipe()
	tool := recipe.Providers["claude"]
	body := []byte("binary")
	tool.SHA256 = nativeHash(body)
	recipe.Providers["claude"] = tool
	calls := 0
	messages := []string{}
	image, cleanup, err := assembleNative(context.Background(), nativeBase(t), recipe, "claude", func(message string) error { messages = append(messages, message); return nil }, nativeClient(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nativeResponse(503, nil), nil
		}
		return nativeResponse(200, body), nil
	}))
	defer cleanup()
	if err != nil || image == nil || len(messages) != 2 || messages[0] != "Download interrupted. Retrying automatically." || messages[1] != "Preparing review tools" {
		t.Fatalf("recovered progress: %q %v", messages, err)
	}
}

func TestPreparedPinReusePrecedesExternalAccessAndWrongPinNeverWrites(t *testing.T) {
	server := httptest.NewServer(registry.New())
	defer server.Close()
	repository := strings.TrimPrefix(server.URL, "http://") + "/mar/runtime"
	base := nativeBase(t)
	digest, _ := base.Digest()
	b := testBundle()
	b.PreparedImages["codex"] = digest.String()
	tag, _ := name.NewTag(repository + ":" + b.Version + "-codex")
	if err := remote.Write(tag, base); err != nil {
		t.Fatal(err)
	}
	source := func() (authn.Authenticator, error) {
		t.Fatal("completed provider touched external source")
		return nil, nil
	}
	if err := prepareImage(context.Background(), b, "codex", repository, source, authn.Anonymous, nil, nil); err != nil {
		t.Fatal(err)
	}
	ref, _ := name.NewTag(repository + ":source")
	if err := remote.Write(ref, base); err != nil {
		t.Fatal(err)
	}
	b.Images["trusted"] = ref.Context().Digest(digest.String()).Name()
	// Wrong expected pin for an ordinary image uses the same pre-write guard.
	b.Images["trusted"] = ref.Context().Digest("sha256:" + strings.Repeat("b", 64)).Name()
	err := prepareImage(context.Background(), b, "trusted", repository, func() (authn.Authenticator, error) { return authn.Anonymous, nil }, authn.Anonymous, nil, nil)
	if err == nil {
		t.Fatal("wrong expected pin accepted")
	}
	final, _ := name.NewTag(repository + ":" + b.Version + "-trusted")
	if _, err = remote.Head(final); err == nil {
		t.Fatal("wrong pin wrote final manifest")
	}
}
func TestPublicBaseScannerRejectsHiddenLowerLayerPayload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "layer.tar.gz")
	os.WriteFile(file, archiveFixture(t, []*tar.Header{{Name: "opt/providers/claude/claude", Mode: 0555, Typeflag: tar.TypeReg}}, []string{"planted"}), 0600)
	layer, err := tarball.LayerFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	image, err := mutate.AppendLayers(nativeBase(t), layer)
	if err != nil {
		t.Fatal(err)
	}
	// A later whiteout cannot erase the presence of bytes in the lower layer.
	second := filepath.Join(dir, "whiteout.tar.gz")
	os.WriteFile(second, archiveFixture(t, []*tar.Header{{Name: "opt/providers/claude/.wh.claude", Mode: 0, Typeflag: tar.TypeReg}}, []string{""}), 0600)
	whiteout, _ := tarball.LayerFromFile(second)
	image, _ = mutate.AppendLayers(image, whiteout)
	if err = ScanPublicBase(context.Background(), image); err == nil {
		t.Fatal("lower-layer provider payload accepted")
	}
}

func TestPreparedRuntimeRejectsWrongPinAndReconcilesCommittedLostResponse(t *testing.T) {
	image := nativeBase(t)
	digest, _ := image.Digest()
	registryHandler := registry.New()
	writes := 0
	lost := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
			writes++
			if lost {
				rr := httptest.NewRecorder()
				registryHandler.ServeHTTP(rr, r)
				http.Error(w, "lost commit response", 403)
				return
			}
		}
		registryHandler.ServeHTTP(w, r)
	}))
	defer server.Close()
	repository := strings.TrimPrefix(server.URL, "http://") + "/runtime"
	tag := repository + ":final"
	err := writePreparedImage(context.Background(), image, "sha256:"+strings.Repeat("a", 64), tag, authn.Anonymous, nil)
	if err == nil || writes != 0 {
		t.Fatalf("wrong expected pin wrote: %v writes=%d", err, writes)
	}
	if err = writePreparedImage(context.Background(), image, digest.String(), tag, authn.Anonymous, nil); err != nil || writes != 1 {
		t.Fatalf("committed lost response was not reconciled: %v writes=%d", err, writes)
	}
	// A fresh process uses only the authoritative immutable final tag.
	ready, err := inspectPrepared(context.Background(), tag, digest.String(), authn.Anonymous)
	if err != nil || !ready || writes != 1 {
		t.Fatalf("restart lost completion: %v %v", ready, err)
	}
	lost = false
	rejected := errors.New("canceled owner")
	if err = writePreparedImage(context.Background(), image, digest.String(), repository+":canceled", authn.Anonymous, func() error { return rejected }); !errors.Is(err, rejected) || writes != 1 {
		t.Fatalf("canceled owner wrote manifest: %v writes=%d", err, writes)
	}
	// A cancellation AFTER upload starts is fenced again at the manifest request.
	calls := 0
	err = writePreparedImage(context.Background(), image, digest.String(), repository+":late-cancel", authn.Anonymous, func() error {
		calls++
		if calls > 1 {
			return rejected
		}
		return nil
	})
	if err == nil || calls < 2 || writes != 1 {
		t.Fatalf("manifest publication lacked live fence: %v calls=%d writes=%d", err, calls, writes)
	}
}
