package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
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
	if err := json.Unmarshal(raw2, &got); err != nil || got.StoredInput == nil || got.Settings != nil {
		t.Fatalf("compact payload=%+v err=%v", got, err)
	}
	if bytes.Contains(raw2, []byte(`"path"`)) {
		t.Fatal("fixed-name input repeats its path")
	}
}

func TestEncodeExecutionRejectsExistingDescriptorFromAnotherOrigin(t *testing.T) {
	for _, field := range []string{"repository", "pull", "bucket", "automatic", "nested"} {
		t.Run(field, func(t *testing.T) {
			store := &recordingStore{objects: map[string][]byte{}}
			input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"})
			if err != nil {
				t.Fatal(err)
			}
			stored := input
			switch field {
			case "repository":
				stored.Repository = "another/repo"
			case "pull":
				stored.PullNumber++
			case "bucket":
				stored.Bucket = "another-bucket"
			case "automatic":
				stored.Automatic = !stored.Automatic
			case "nested":
				stored.StoredInput = &manifests.FixedObjectIdentity{}
			}
			body, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			key, err := artifacts.RunKey(input.RunID, cloudstage.StoredInputPath)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[key] = body
			if _, err := EncodeExecution(context.Background(), input, store); err == nil {
				t.Fatal("reused conflicting descriptor")
			}
		})
	}
}

func TestEncodeExecutionReusesInputAfterConditionalConflict(t *testing.T) {
	store := &recordingStore{objects: map[string][]byte{}, conflict: true, missingGets: 2}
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
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	raw2, err := EncodeExecution(ctx, second, store)
	if err != nil {
		t.Fatal(err)
	}
	if store.puts != 2 || store.gets < 3 || len(store.objects) != 1 || !bytes.Equal(raw1, raw2) {
		t.Fatalf("conflict did not reuse winner puts=%d gets=%d objects=%d", store.puts, store.gets, len(store.objects))
	}
}

type recordingStore struct {
	objects     map[string][]byte
	puts        int
	gets        int
	conflict    bool
	missingGets int
}

func (s *recordingStore) HeadBucket(context.Context, string) error { return nil }
func (s *recordingStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	s.puts++
	if _, ok := s.objects[key]; ok {
		if s.conflict {
			return artifacts.ErrConditionalConflict
		}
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
func (s *recordingStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sum string) error {
	body, ok := s.objects[key]
	if !ok {
		return errors.New("missing")
	}
	gotSize, gotSum := artifacts.HashBytes(body)
	if gotSize != size || gotSum != sum {
		return errors.New("identity mismatch")
	}
	_, err := dest.Write(body)
	return err
}
func (s *recordingStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	s.gets++
	if s.missingGets > 0 {
		s.missingGets--
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = dest.Write(raw)
	size, sha := artifacts.HashBytes(raw)
	return size, sha, nil
}
