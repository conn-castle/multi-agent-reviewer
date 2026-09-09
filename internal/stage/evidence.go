package stage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

var evidenceName = regexp.MustCompile(`^(?:[0-9]{6}-(?:stdout|stderr|invocation|diagnostic-[0-9]+)|index\.json)$`)

// MirrorEvidence copies atomically published safe local chunks from an isolated
// container while it runs. No cloud credential enters that container. The
// host rechecks credential safety and refuses symlinks or mutable chunk names.
func MirrorEvidence(store artifacts.Store, bucket, prefix, dir string) func() error {
	stop := make(chan struct{})
	done := make(chan struct{})
	var result error
	var once sync.Once
	seen := map[string]string{}
	scan := func() error {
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
			f, err := os.OpenFile(filepath.Join(dir, entry.Name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return errors.New("local evidence file could not be opened")
			}
			info, err := f.Stat()
			if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
				f.Close()
				return errors.New("local evidence file is invalid")
			}
			body, err := io.ReadAll(io.LimitReader(f, 8<<20+1))
			f.Close()
			if err != nil || len(body) > 8<<20 {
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
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = store.PutImmutable(ctx, bucket, prefix+"/"+entry.Name(), bytes.NewReader(body), size, sum, "application/octet-stream")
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
					result = scan()
				}
				return
			case <-ticker.C:
				if result == nil {
					result = scan()
				}
			}
		}
	}()
	return func() error { once.Do(func() { close(stop); <-done }); return result }
}
