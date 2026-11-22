package reviewrecord_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

func FuzzProjectedDescriptionRoundTrips(f *testing.F) {
	f.Add("  Fork ü  ", "octocat", "topic", "main", "another/fork", "acme/widget", float64(1<<53), uint8(0))
	f.Add(strings.Repeat("<", 1024), strings.Repeat("&", 100), strings.Repeat(">", 1024),
		strings.Repeat(">", 1024), strings.Repeat("<", 250), strings.Repeat("<", 250), 1.0, uint8(0))
	f.Add("ghp_"+strings.Repeat("A", 36), "\x00", "\ufffd", "\u2028", "\xff", "ü", 1.5, uint8(7))
	f.Add("", "", "", "", "", "", -1.0, uint8(0))
	f.Add("title", "ghost", "deleted branch", "main", "x", "y", float64(1<<53)+2, uint8(32))
	f.Fuzz(func(t *testing.T, title, login, head, base, headRepo, baseRepo string, id float64, shape uint8) {
		pull := map[string]any{
			"title": title, "user": map[string]any{"id": id, "login": login},
			"head": map[string]any{"ref": head, "repo": map[string]any{"full_name": headRepo}},
			"base": map[string]any{"ref": base, "repo": map[string]any{"full_name": baseRepo}},
		}
		switch shape % 6 {
		case 1:
			pull["user"] = nil
			pull["head"].(map[string]any)["repo"] = nil
		case 2:
			pull["user"].(map[string]any)["id"] = "123"
			pull["base"].(map[string]any)["ref"] = []any{base}
		case 3:
			pull["user"] = true
			pull["head"].(map[string]any)["repo"] = "x"
		case 4:
			delete(pull, "title")
			delete(pull["head"].(map[string]any), "ref")
		case 5:
			pull["title"] = nil
			pull["user"].(map[string]any)["login"] = nil
		}
		want := reviewrecord.ProjectDescription(pull)
		if want == nil {
			t.Fatal("pull with optional keys projected no member")
		}
		want.ObservedAt = time.Date(2026, 11, 22, 12, 0, 0, 123, time.UTC)
		want.RunManifest = manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: 1, SHA256: strings.Repeat("a", 64)}
		raw, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		got, err := reviewrecord.DecodeDescription(raw)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("reader changed or rejected a projected member: %s (%v)", raw, err)
		}
	})
}
