package install

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestPublicBaseAllowsProviderNamedDirectoriesButRejectsPayloadPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   byte
		mode   int64
		reject bool
	}{
		{"usr/share/doc/claude", tar.TypeDir, 0755, false},
		{"opt/mar/skills/codex", tar.TypeDir, 0755, false},
		{"opt/providers/muse", tar.TypeDir, 0755, false},
		{"usr/local/bin/codex", tar.TypeReg, 0555, true},
		{"etc/muse", tar.TypeReg, 0644, true},
		{"usr/bin/agy", tar.TypeSymlink, 0777, true},
		{"opt/providers/claude/payload", tar.TypeReg, 0644, true},
		{"tmp/codex.tgz", tar.TypeReg, 0644, true},
		{"usr/lib/codex/bin/codex-linux", tar.TypeReg, 0555, true},
		{"usr/share/claude/repacked", tar.TypeReg, 0644, true},
		{"usr/lib/muse/current", tar.TypeSymlink, 0777, true},
		{"usr/../opt/providers/x/y", tar.TypeReg, 0644, true},
		{".//opt/providers/x/y", tar.TypeReg, 0644, true},
		{"///opt//providers/./x/y", tar.TypeReg, 0644, true},
		{"usr/lib/../lib/codex/./bin/renamed", tar.TypeReg, 0555, true},
		{"usr/share/doc/muse/copyright", tar.TypeReg, 0644, true},
		{"usr/share/doc/../doc/claude", tar.TypeDir, 0755, false},
		{".//opt/providers/codex", tar.TypeDir, 0755, false},
		{"usr/share/doc/mar/third-party/README.md", tar.TypeReg, 0644, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := &tar.Header{Name: tc.name, Mode: tc.mode, Typeflag: tc.kind}
			body := ""
			if tc.kind == tar.TypeReg {
				body = "untrusted payload"
			}
			if tc.kind == tar.TypeSymlink {
				header.Linkname = "/tmp/payload"
			}
			file := filepath.Join(t.TempDir(), "layer.tar.gz")
			if err := os.WriteFile(file, archiveFixture(t, []*tar.Header{header}, []string{body}), 0600); err != nil {
				t.Fatal(err)
			}
			layer, err := tarball.LayerFromFile(file)
			if err != nil {
				t.Fatal(err)
			}
			image, err := mutate.AppendLayers(nativeBase(t), layer)
			if err != nil {
				t.Fatal(err)
			}
			err = ScanPublicBase(context.Background(), image)
			if (err != nil) != tc.reject {
				t.Fatalf("scan error=%v reject=%v", err, tc.reject)
			}
		})
	}
}

func TestBrowserPreparationReportsProgressOnceForCachedImages(t *testing.T) {
	b := localRelease(t)
	destination := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	routeDestination(t, destination)
	// Existing private provider pins are authoritative; no provider is downloaded.
	seedPrivateProviders(t, &b)
	cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, lifecycleCatalogDefault: "https://multiagentreviewer.com/api/releases", ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
	useAWS(t, cloud)
	preparing := 0
	err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1", LifecycleTemplateBucket: "independent-setup-cache", NativeProgress: func(message string) error {
		if message == "Preparing review tools" {
			preparing++
		}
		return nil
	}}, true)
	if err != nil || preparing != 1 {
		t.Fatalf("err=%v preparation status writes=%d", err, preparing)
	}
}

func TestBrowserPreparationPreservesRegistryRefusalCause(t *testing.T) {
	for _, scenario := range []string{"forbidden", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			b := localRelease(t)
			registryHandler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
			routeDestination(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "forbidden" && strings.Contains(r.URL.Path, "/manifests/") {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				registryHandler.ServeHTTP(w, r)
			}))
			if scenario == "conflict" {
				tag, err := name.NewTag(installedAssets["RepositoryUri"] + ":" + b.Version + "-trusted")
				if err != nil {
					t.Fatal(err)
				}
				if err = remote.Write(tag, nativeBase(t), remote.WithTransport(registryTransport)); err != nil {
					t.Fatal(err)
				}
			}
			cloud := &fakeAWS{t: t, calls: map[string]int{}, assetOutputs: installedAssets, ecrToken: base64.StdEncoding.EncodeToString([]byte("AWS:password"))}
			useAWS(t, cloud)
			err := BrowserPhase(context.Background(), b, Options{LambdaArchives: testArchives, Account: "123456789012", Region: "us-east-1"}, true)
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != "native_tool_preparation_failed" || typed.ImageTarget != "trusted" || cloud.calls["PutObject"] != 0 {
				t.Fatalf("err=%v detail=%+v calls=%v", err, typed, cloud.calls)
			}
			want := "ecr_tag_conflict"
			if scenario == "forbidden" {
				want = "image_copy_failed"
				var cause *transport.Error
				if !errors.As(err, &cause) || cause.StatusCode != http.StatusForbidden || typed.HTTPStatus != http.StatusForbidden {
					t.Fatalf("permission refusal cause lost: %v", err)
				}
			}
			if NativeFailureCode(err) != want || NativeTransient(err) {
				t.Fatalf("permanent cause lost: code=%s err=%v", NativeFailureCode(err), err)
			}
		})
	}
}

func TestNativeFailureCodeKeepsOuterTypedReasonOverJoinedCause(t *testing.T) {
	inner := errors.Join(errors.New("untyped detail"), fmt.Errorf("second detail"))
	for _, failure := range []error{
		fail("image_copy_mismatch", "authored mismatch", inner),
		fmt.Errorf("outer context: %w", fail("image_copy_mismatch", "authored mismatch", inner)),
		preparationFailure(fail("image_copy_mismatch", "authored mismatch", inner)),
	} {
		if code := NativeFailureCode(failure); code != "image_copy_mismatch" {
			t.Fatalf("lost authoritative reason: %s", code)
		}
	}
	native := &NativeDownloadError{Code: "checksum_mismatch", Transient: false}
	if code := NativeFailureCode(fmt.Errorf("native: %w", native)); code != "checksum_mismatch" {
		t.Fatalf("lost native code: %s", code)
	}
}
