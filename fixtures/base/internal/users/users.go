package users

import "sync"

type User struct {
	ID    string
	Name  string
	Email string
	Role  string
}

type Store struct {
	mu    sync.RWMutex
	users map[string]User
}

func New() *Store {
	return &Store{users: map[string]User{
		"u1": {ID: "u1", Name: "Ada", Email: "ada@example.test", Role: "member"},
		"u2": {ID: "u2", Name: "Alan", Email: "alan@example.test", Role: "member"},
		"u3": {ID: "u3", Name: "Grace", Email: "grace@example.test", Role: "admin"},
	}}
}

func (s *Store) Get(id string) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, ok := s.users[id]
	return user, ok
}

func (s *Store) List() []User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]User, 0, len(s.users))
	for _, user := range s.users {
		out = append(out, user)
	}
	return out
}
