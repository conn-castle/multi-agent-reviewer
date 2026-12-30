// Package artifactstest provides single-bucket stores for pipeline tests.
package artifactstest

import (
	"context"
	"io"
	"sync"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

// Store implements artifacts.Store. Use Objects for setup and assertions
// only while the store is idle. Stored bodies are immutable.
type Store struct {
	mu      sync.Mutex
	Objects map[string][]byte
}

func (*Store) HeadBucket(context.Context, string) error { return nil }

func (s *Store) PutImmutable(_ context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if n, h := artifacts.HashBytes(body); n != size || h != sum {
		return artifacts.ErrIntegrity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	if s.Objects == nil {
		s.Objects = make(map[string][]byte)
	}
	s.Objects[key] = body
	return nil
}

func (s *Store) Lookup(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.Objects[key]
	return body, ok
}

func (s *Store) GetVerified(_ context.Context, _, key string, w io.Writer, size int64, sum string) error {
	body, ok := s.Lookup(key)
	if !ok {
		return testevidence.APIError{Code: "NoSuchKey", Status: 404}
	}
	if n, h := artifacts.HashBytes(body); n != size || h != sum {
		return artifacts.ErrIntegrity
	}
	_, err := w.Write(body)
	return err
}

func (s *Store) GetExact(_ context.Context, _, key string, w io.Writer, max int64) (int64, string, error) {
	body, ok := s.Lookup(key)
	if !ok {
		return 0, "", testevidence.APIError{Code: "NoSuchKey", Status: 404}
	}
	if int64(len(body)) > max {
		return 0, "", artifacts.ErrSizeLimit
	}
	if _, err := w.Write(body); err != nil {
		return 0, "", err
	}
	n, h := artifacts.HashBytes(body)
	return n, h, nil
}

// ProbedStore adds exact-key listing for callers with ListBucket access.
type ProbedStore struct{ Store }

func (s *ProbedStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	_, ok := s.Lookup(key)
	return ok, nil
}

func NewProbedStore() *ProbedStore {
	return &ProbedStore{Store: Store{Objects: make(map[string][]byte)}}
}
