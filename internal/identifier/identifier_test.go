package identifier

import (
	"strings"
	"testing"
)

func TestGitHubNames(t *testing.T) {
	for _, tc := range []struct {
		name         string
		owner, login bool
	}{
		{"a", true, true},
		{"conn-castle", true, true},
		{strings.Repeat("a", 39), true, true},
		{"acme-", true, false},
		{"ac--me", true, false},
		{strings.Repeat("a", 40), false, false},
		{"", false, false},
		{"-acme", false, false},
		{"my_org", false, false},
		{".github", false, false},
		{"acme/repo", false, false},
		{"acme\n", false, false},
	} {
		if owner, login := ValidGitHubOwner(tc.name), ValidGitHubLogin(tc.name); owner != tc.owner || login != tc.login {
			t.Errorf("%q: owner=%v login=%v, want %v %v", tc.name, owner, login, tc.owner, tc.login)
		}
	}
}

func TestUUIDv4(t *testing.T) {
	for id, want := range map[string]bool{
		"c39b4041-1eb8-4811-9654-23ebd3e24a43":   true,
		"c39b4041-1eb8-1811-9654-23ebd3e24a43":   false,
		"c39b4041-1eb8-4811-c654-23ebd3e24a43":   false,
		"C39B4041-1EB8-4811-9654-23EBD3E24A43":   false,
		"c39b40411eb84811965423ebd3e24a43":       false,
		"c39b4041-1eb8-4811-9654-23ebd3e24a43\n": false,
	} {
		if ValidUUIDv4(id) != want {
			t.Errorf("ValidUUIDv4(%q) = %v", id, !want)
		}
	}
}
