package normalize

import "testing"

func TestMembershipPreservesRepositoryDirectoriesNamedAB(t *testing.T) {
	for _, tc := range []struct {
		name string
		diff string
		side Side
	}{
		{"b/file.go", "diff --git a/b/file.go b/b/file.go\nindex 1111111..2222222 100644\n--- a/b/file.go\n+++ b/b/file.go\n@@ -1 +1 @@\n-old\n+new\n", SideRight},
		{"a/file.go", "diff --git a/a/file.go b/a/file.go\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/a/file.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-old\n", SideLeft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			membership, err := ParseMembership([]byte(tc.diff))
			if err != nil {
				t.Fatal(err)
			}
			if !membership.Contains(tc.name, tc.side, 1) {
				t.Fatal("valid repository path was changed")
			}
			if membership.Contains("file.go", tc.side, 1) {
				t.Fatal("manufactured a location in another file")
			}
		})
	}
}

func TestMembershipDoesNotTreatUnreadableDiffAsEmpty(t *testing.T) {
	if _, err := ParseMembership(nil); err != nil {
		t.Fatalf("an actual empty diff is valid: %v", err)
	}
	for _, input := range []string{
		"diff generation failed\n",
		"not a diff\n@@ -1 +1 @@\n-old\n+new\n",
		"unparsed prefix\ndiff --git a/file.go b/file.go\n--- a/file.go\n+++ b/file.go\n@@ -1 +1 @@\n-old\n+new\n",
	} {
		if _, err := ParseMembership([]byte(input)); err == nil {
			t.Errorf("unparsed input was treated as outside-diff evidence: %q", input)
		}
	}
}
