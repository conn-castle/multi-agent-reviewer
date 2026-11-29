package nativebuild

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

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

func TestPublishPublicBaseReadback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		missing   int32
		mismatch  bool
		cancel    bool
		deadline  bool
		wantHeads int32
	}{
		{name: "visible", wantHeads: 1},
		{name: "temporarily-missing", status: 404, missing: 2, wantHeads: 3},
		{name: "persistent-missing-deadline", status: 404, missing: 1000, deadline: true, wantHeads: 1},
		{name: "cancel-after-missing", status: 404, missing: 1000, cancel: true, wantHeads: 1},
		{name: "forbidden", status: 403, missing: 1000, wantHeads: 1},
		{name: "bad-request", status: 400, missing: 1000, wantHeads: 1},
		{name: "digest-mismatch", mismatch: true, wantHeads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use only anonymous, loopback registry credentials.
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			image := nativeBase(t)
			digest, err := image.Digest()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var writes, heads atomic.Int32
			firstMissing := make(chan struct{})
			handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
					handler.ServeHTTP(w, r)
					writes.Add(1)
					return
				}
				// Ignore pre-write existence probes; faults begin after the manifest PUT.
				if writes.Load() > 0 && r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
					n := heads.Add(1)
					if n <= tc.missing {
						w.WriteHeader(tc.status)
						if n == 1 {
							close(firstMissing)
						}
						return
					}
					if tc.mismatch {
						w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("b", 64))
						w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
						w.Header().Set("Content-Length", "2")
						return
					}
				}
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			destination, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/mar/base:candidate")
			if err != nil {
				t.Fatal(err)
			}
			if tc.deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 200*time.Millisecond)
				defer stop()
			}
			if tc.cancel {
				done := make(chan struct{})
				defer func() { cancel(); <-done }()
				go func() {
					defer close(done)
					select {
					case <-firstMissing:
						time.Sleep(50 * time.Millisecond)
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			start := time.Now()
			err = publishPublicBase(ctx, destination, image, digest.String())
			switch {
			case tc.cancel:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("want cancellation, got %v", err)
				}
			case tc.deadline:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("want deadline, got %v", err)
				}
			case tc.mismatch:
				if err == nil || !strings.Contains(err.Error(), "manifest transport mismatch") {
					t.Fatalf("want mismatch, got %v", err)
				}
			case tc.status == 400 || tc.status == 403:
				var registryErr *transport.Error
				if !errors.As(err, &registryErr) || registryErr.StatusCode != tc.status {
					t.Fatalf("want HTTP %d, got %v", tc.status, err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if writes.Load() != 1 || heads.Load() != tc.wantHeads {
				t.Fatalf("manifest PUTs=%d, confirmation HEADs=%d; want 1, %d", writes.Load(), heads.Load(), tc.wantHeads)
			}
			if tc.cancel || tc.deadline {
				select {
				case <-firstMissing:
				default:
					t.Fatal("never reached post-write 404")
				}
				if time.Since(start) > time.Second {
					t.Fatal("cancellation/deadline did not interrupt readback wait")
				}
			}
		})
	}
}
