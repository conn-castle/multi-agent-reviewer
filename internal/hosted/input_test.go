package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

func TestEncodeExecutionReusesExistingInput(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}}
	first, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	first.RunID = "abcdefghijklmnop"
	raw1, err := EncodeExecution(context.Background(), first, store)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.NormalizationAttemptID = "otherattempt0001"
	raw2, err := EncodeExecution(context.Background(), second, store)
	if err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 || len(store.objects) != 1 || !bytes.Equal(raw1, raw2) {
		t.Fatalf("existing input was not reused puts=%d objects=%d", store.puts, len(store.objects))
	}
	var got ExecutionInput
	if err := json.Unmarshal(raw2, &got); err != nil || got.StoredInput == nil || got.StoredInput.Path != cloudstage.StoredInputPath || got.Settings != nil {
		t.Fatalf("compact payload=%+v err=%v", got, err)
	}
}

type recordingStore struct {
	objects map[string][]byte
	puts    int
}

func (s *recordingStore) HeadBucket(context.Context, string) error { return nil }
func (s *recordingStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	s.puts++
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	raw, err := io.ReadAll(body)
	if err != nil || int64(len(raw)) != size {
		return errors.New("bad body")
	}
	_, got := artifacts.HashBytes(raw)
	if got != sha {
		return errors.New("bad digest")
	}
	s.objects[key] = append([]byte(nil), raw...)
	return nil
}
func (s *recordingStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("unused")
}
func (s *recordingStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", errors.New("missing")
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = dest.Write(raw)
	size, sha := artifacts.HashBytes(raw)
	return size, sha, nil
}
