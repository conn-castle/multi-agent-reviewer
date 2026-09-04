package users

type User struct {
	ID    string
	Name  string
	Email string
	Role  string
}

type Store struct {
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
	user, ok := s.users[id]
	return user, ok
}

func (s *Store) List() []User {
	out := make([]User, 0, len(s.users))
	for _, user := range s.users {
		out = append(out, user)
	}
	return out
}

func (s *Store) Delete(id string) {
	delete(s.users, id)
}

func (s *Store) Search(query string) []User {
	var out []User
	for _, user := range s.users {
		if stringsContains(user.Name+user.Email+user.Role, query) {
			out = append(out, user)
		}
	}
	return out
}

func stringsContains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && (haystack == needle || contains(haystack, needle)))
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
