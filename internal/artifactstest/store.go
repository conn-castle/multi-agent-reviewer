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
// Optional hooks run before the operation, outside the lock. Returning an
// error stops the operation. Set hooks before use and synchronize shared state.
type Store struct {
	OnPut, OnGetExact, OnGetVerified func(context.Context, string) error
	mu                               sync.Mutex
	Objects                          map[string][]byte
}

func (*Store) HeadBucket(context.Context, string) error { return nil }

func (s *Store) PutImmutable(ctx context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	if s.OnPut != nil {
		if err := s.OnPut(ctx, key); err != nil {
			return err
		}
	}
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

func (s *Store) GetVerified(ctx context.Context, _, key string, w io.Writer, size int64, sum string) error {
	if s.OnGetVerified != nil {
		if err := s.OnGetVerified(ctx, key); err != nil {
			return err
		}
	}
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

func (s *Store) GetExact(ctx context.Context, _, key string, w io.Writer, max int64) (int64, string, error) {
	if s.OnGetExact != nil {
		if err := s.OnGetExact(ctx, key); err != nil {
			return 0, "", err
		}
	}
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
type ProbedStore struct {
	Store
	OnExists func(context.Context, string) error
}

func (s *ProbedStore) ExactObjectExists(ctx context.Context, _, key string) (bool, error) {
	if s.OnExists != nil {
		if err := s.OnExists(ctx, key); err != nil {
			return false, err
		}
	}
	_, ok := s.Lookup(key)
	return ok, nil
}

func NewProbedStore() *ProbedStore {
	return &ProbedStore{Store: Store{Objects: make(map[string][]byte)}}
}
