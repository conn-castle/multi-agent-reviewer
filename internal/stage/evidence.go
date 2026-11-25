package stage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

var evidenceName = regexp.MustCompile(`^(?:[0-9]{6}-(?:stdout|stderr|stdin|invocation|process|diagnostic-[0-9]+|muse-(?:trace|session)-[0-9]+|finding-artifact|group-artifact|dispatch-(?:prompt(?:\.txt)?|provider\.(?:stdout|stderr|events)|result\.md|worker\.log|dispatch\.json))|index\.json)$`)

func mirrorPutTimeout(size int64) time.Duration {
	timeout := 5 * time.Second
	if size > 0 {
		timeout += time.Duration(size/(1<<20)) * time.Second
	}
	if timeout > reviewer.CapturePartPutMax {
		return reviewer.CapturePartPutMax
	}
	return timeout
}

// MirrorEvidence copies atomically published safe local chunks from an isolated
// container while it runs. No cloud credential enters that container. The
// host rechecks credential safety and refuses symlinks or mutable chunk names.
// Uploads outlive ctx's cancellation (the final scan runs after the caller's
// work ends) but keep its values, so service_failure records carry the
// caller's correlation attributes.
func MirrorEvidence(ctx context.Context, store artifacts.Store, bucket, prefix, dir string) func() error {
	uploadCtx := context.WithoutCancel(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	var result error
	var once sync.Once
	seen := map[string]string{}
	scan := func(final bool) error {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return errors.New("local evidence directory is unreadable")
		}
		for _, entry := range entries {
			if !evidenceName.MatchString(entry.Name()) {
				continue
			}
			// Published chunks are immutable. Poll only new identities; re-read
			// every byte at completion, never trusting size/mtime as integrity.
			if _, ok := seen[entry.Name()]; ok && !final {
				continue
			}
			f, err := os.OpenFile(filepath.Join(dir, entry.Name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return errors.New("local evidence file could not be opened")
			}
			info, err := f.Stat()
			limit := int64(8 << 20)
			if strings.HasSuffix(entry.Name(), "-stdin") {
				limit = reviewer.TransportLimitBytes
			}
			if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
				f.Close()
				return errors.New("local evidence file is invalid")
			}
			body, err := io.ReadAll(io.LimitReader(f, limit+1))
			f.Close()
			if err != nil || int64(len(body)) > limit {
				return errors.New("local evidence exceeds mirror limit")
			}
			size, sum := artifacts.HashBytes(body)
			if previous, ok := seen[entry.Name()]; ok {
				if previous != sum {
					return errors.New("local execution evidence changed after publication")
				}
				continue
			}
			if !reviewer.SafeDiagnostic(body) {
				return errors.New("unsafe local execution evidence withheld")
			}
			putCtx, cancel := context.WithTimeout(uploadCtx, mirrorPutTimeout(info.Size()))
			err = store.PutImmutable(putCtx, bucket, prefix+"/"+entry.Name(), bytes.NewReader(body), size, sum, "application/octet-stream")
			cancel()
			if err != nil {
				return errors.New("local execution evidence upload failed")
			}
			seen[entry.Name()] = sum
		}
		return nil
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				if result == nil {
					result = scan(true)
				}
				return
			case <-ticker.C:
				if result == nil {
					result = scan(false)
				}
			}
		}
	}()
	return func() error { once.Do(func() { close(stop); <-done }); return result }
}
