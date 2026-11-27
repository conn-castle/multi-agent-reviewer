package reviewindex_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"golang.org/x/sys/unix"
)

func TestUnknownFileKeysAreReportedWithoutOpening(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	fifo := runKey(i.RunID, "future-stream.dat")
	if err := unix.Mkfifo(s.path(fifo), 0600); err != nil {
		t.Fatal(err)
	}
	file := runKey(i.RunID, "future-record.json")
	put(t, s, file, []byte(`{"synthetic":true}`))

	// Observe file access during the foreground load. An ordinary recognized
	// input also verifies that the kernel delivers the expected events.
	unknown := watch(t, s.path(file), s.path(fifo))
	input := watch(t, s.path(runKey(i.RunID, cloudstage.StoredInputPath)))
	r := runLoad(t, url, s, false)
	if !slices.ContainsFunc(r.Unrecognized, func(issue reviewindex.Issue) bool {
		return issue.Key == file && issue.Reason == "unknown_version"
	}) || len(r.Unrecognized) != 1 {
		t.Fatalf("want only %s as unknown_version, got %v", file, r.Unrecognized)
	}
	// A wrong type is a fact about the key before its unknown name is.
	hasIssue(t, r, fifo, "invalid_record")
	unopened(t, unknown, input)
}

// watch reports opens and reads of the given paths.
func watch(t *testing.T, paths ...string) int {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for _, path := range paths {
		if _, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
			t.Fatal(err)
		}
	}
	return fd
}

// unopened requires no events on watched and at least one on control, which
// shows the kernel delivered events for this load.
func unopened(t *testing.T, watched, control int) {
	t.Helper()
	var events [256]byte
	if _, err := unix.Read(watched, events[:]); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("loader opened or read a watched file, or the event check failed: %v", err)
	}
	if n, err := unix.Read(control, events[:]); err != nil || n == 0 {
		t.Fatalf("expected file access events for the recognized input: got %d bytes, err %v", n, err)
	}
}

func TestMirrorRejectsSymlinkedFilesComponentsAndFIFO(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "deployed", reviewer.Grok)
	prepareRun(t, s, i)
	before := runLoad(t, url, s, false)
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews WHERE repository_id IS NOT NULL AND prepared_at IS NOT NULL`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.executions WHERE deployment_sha256 IS NOT NULL`)
	if len(before.Unrecognized) != 0 {
		t.Fatal(before.Unrecognized)
	}
	outside := t.TempDir()
	manifestKey := runKey(i.RunID, artifacts.PrepareResultPath)
	deployKey, err := deployment.Key(*i.Deployment)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{manifestKey, filepath.Dir(deployKey)} {
		target := filepath.Join(outside, filepath.Base(key))
		if err = os.Rename(s.path(key), target); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink(target, s.path(key)); err != nil {
			t.Fatal(err)
		}
	}
	fifo := recorder.ExecutionEndKey(i.RunID, 0, 0)
	if err := os.MkdirAll(filepath.Dir(s.path(fifo)), 0700); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mkfifo(s.path(fifo), 0600); err != nil {
		t.Fatal(err)
	}
	// A directory where an attempt manifest belongs is not layout.
	folder := runKey(i.RunID, manifests.ReviewResultPath(i.Providers[0].Provider, i.Providers[0].ReviewerKey(), i.Providers[0].ProviderAttemptID))
	if err = os.MkdirAll(s.path(folder), 0700); err != nil {
		t.Fatal(err)
	}
	// The symlinks' targets and the FIFO are never opened.
	targets := watch(t, filepath.Join(outside, filepath.Base(manifestKey)), filepath.Join(outside, filepath.Base(filepath.Dir(deployKey))), s.path(fifo))
	input := watch(t, s.path(runKey(i.RunID, cloudstage.StoredInputPath)))
	r := runLoad(t, url, s, false)
	unopened(t, targets, input)
	for _, key := range []string{manifestKey, deployKey, fifo, folder} {
		hasIssue(t, r, key, "invalid_record")
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.reviews WHERE repository_id IS NULL AND prepared_at IS NULL
		AND title IS NULL AND unavailable->>'prepared_at'='invalid_record'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.executions WHERE deployment_sha256 IS NULL
		AND unavailable->>'deployment_sha256'='invalid_record'`)

	alias := filepath.Join(outside, "mirror")
	if err = os.Symlink(s.dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err = reviewindex.Load(t.Context(), url, alias, false); err == nil || !strings.Contains(err.Error(), "open mirror directory") {
		t.Fatalf("source symlink should fail: %v", err)
	}
}
