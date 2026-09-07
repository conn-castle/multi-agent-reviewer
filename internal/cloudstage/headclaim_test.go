package cloudstage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

type claimStore struct {
	memStore
	fail      error
	conflicts int
	puts      int
}

func (s *claimStore) PutImmutable(_ context.Context, _, key string, body io.Reader, _ int64, _, _ string) error {
	if s.fail != nil {
		return s.fail
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	if s.conflicts > 0 {
		s.conflicts--
		return artifacts.ErrConditionalConflict
	}
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.objects[key] = data
	return nil
}

func TestHeadClaimConcurrentTriggersChooseOneRunAndRetainIt(t *testing.T) {
	store := &claimStore{}
	const count = 20
	results := make(chan string, count)
	failures := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			run := fmt.Sprintf("run%013d", i)
			err := claimHead(context.Background(), store, "mar-dev-bucket", run, 42, 79, strings.Repeat("a", 40))
			if err == nil {
				results <- run
			} else if !errors.Is(err, errDuplicateHead) {
				failures <- err
			}
		}(i)
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if len(results) != 1 {
		t.Fatalf("winning runs=%d", len(results))
	}
	winner := <-results
	if err := claimHead(context.Background(), store, "mar-dev-bucket", winner, 42, 79, strings.Repeat("a", 40)); err != nil {
		t.Fatalf("original run retry=%v", err)
	}
	for _, change := range []struct {
		repo int64
		pr   int
		head string
	}{{43, 79, strings.Repeat("a", 40)}, {42, 80, strings.Repeat("a", 40)}, {42, 79, strings.Repeat("b", 40)}} {
		if err := claimHead(context.Background(), store, "mar-dev-bucket", "other-run", change.repo, change.pr, change.head); err != nil {
			t.Fatalf("distinct review was suppressed: %v", err)
		}
	}
}
func TestClaimStorageFailureIsNotDuplicateSuccess(t *testing.T) {
	want := errors.New("storage unavailable")
	err := claimHead(context.Background(), &claimStore{fail: want}, "mar-dev-bucket", "abcdefghijklmnop", 42, 79, strings.Repeat("a", 40))
	if !errors.Is(err, want) || errors.Is(err, errDuplicateHead) {
		t.Fatalf("err=%v", err)
	}
}

func TestClaimRetriesOneConditionalConflictWithoutOverwriting(t *testing.T) {
	store := &claimStore{conflicts: 1}
	if err := claimHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", 42, 79, strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 {
		t.Fatalf("puts=%d", store.puts)
	}
	store.conflicts = 1
	if err := claimHead(context.Background(), store, "mar-dev-bucket", "qrstuvwxyz123456", 42, 79, strings.Repeat("a", 40)); !errors.Is(err, errDuplicateHead) {
		t.Fatalf("loser=%v", err)
	}
	store = &claimStore{conflicts: 3}
	if err := claimHead(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", 42, 79, strings.Repeat("a", 40)); !errors.Is(err, artifacts.ErrConditionalConflict) {
		t.Fatalf("repeated conflict=%v", err)
	}
	if store.puts != 2 {
		t.Fatalf("unbounded retry: %d", store.puts)
	}
}
