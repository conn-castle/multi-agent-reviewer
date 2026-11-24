package artifacts

import "testing"

func TestNormalizationKeysStayInTheirOwnPrefix(t *testing.T) {
	key, err := NormalizationKey("abcdefghijklmnop", "claude-medium", "normattempt00001", "manifest.json")
	if err != nil || key != "runs/abcdefghijklmnop/extraction/claude-medium/normattempt00001/manifest.json" {
		t.Fatalf("key=%q err=%v", key, err)
	}
	for _, tc := range []struct{ reviewer, norm, rel string }{
		{"../providers", "normattempt00001", "manifest.json"},
		{"claude/../../x", "normattempt00001", "manifest.json"},
		{"", "normattempt00001", "manifest.json"},
		{"claude", "NOT-AN-ID", "manifest.json"},
		{"claude", "normattempt00001", "../manifest.json"},
	} {
		if key, err := NormalizationKey("abcdefghijklmnop", tc.reviewer, tc.norm, tc.rel); err == nil {
			t.Fatalf("escaping extraction key accepted: %q", key)
		}
	}
}
