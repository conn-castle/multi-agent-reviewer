package normalize

import (
	"strings"
	"testing"
)

func TestParseMembershipContextAddDeleteAndRename(t *testing.T) {
	diff := []byte(`diff --git a/old.go b/new.go
rename from old.go
rename to new.go
--- a/old.go
+++ b/new.go
@@ -1,3 +1,3 @@
 context
-deleted
+added
 more
`)
	got, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Contains("new.go", SideRight, 1) || got.Contains("new.go", SideLeft, 1) {
		t.Fatal("context line must be RIGHT-only")
	}
	if !got.Contains("new.go", SideLeft, 2) || got.Contains("new.go", SideRight, 2) == false {
		t.Fatal("delete/add line membership is wrong")
	}
	if !got.Contains("new.go", SideRight, 3) || got.Contains("new.go", SideLeft, 3) {
		t.Fatal("trailing context must be RIGHT-only")
	}
	if got.Contains("old.go", SideRight, 1) {
		t.Fatal("rename used the old path")
	}
}

func TestParseMembershipLeftSkipsContextBetweenDeletions(t *testing.T) {
	diff := []byte(`diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,5 +1,3 @@
 keep
-del-a
 keep-mid
-del-b
 keep-end
`)
	got, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Contains("file.go", SideLeft, 2) || !got.Contains("file.go", SideLeft, 4) {
		t.Fatal("deletion lines missing from LEFT")
	}
	if got.Contains("file.go", SideLeft, 1) || got.Contains("file.go", SideLeft, 3) || got.Contains("file.go", SideLeft, 5) {
		t.Fatal("context lines were admitted on LEFT")
	}
	if !got.Contains("file.go", SideRight, 1) || !got.Contains("file.go", SideRight, 2) || !got.Contains("file.go", SideRight, 3) {
		t.Fatal("remaining new-file lines missing from RIGHT")
	}
}

func TestParseMembershipQuotedPathAndBinaryHaveNoLines(t *testing.T) {
	quoted := []byte(`diff --git "a/src/a b.go" "b/src/a b.go"
--- "a/src/a b.go"
+++ "b/src/a b.go"
@@ -1 +1 @@
-old
+new
`)
	got, err := ParseMembership(quoted)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Contains("src/a b.go", SideRight, 1) {
		t.Fatal("quoted path was not unquoted")
	}
	binary := []byte(`diff --git a/blob.bin b/blob.bin
index 1111111..2222222 100644
Binary files a/blob.bin and b/blob.bin differ
`)
	got, err = ParseMembership(binary)
	if err != nil {
		t.Fatal(err)
	}
	if got.Contains("blob.bin", SideRight, 1) {
		t.Fatal("binary change invented a hunk line")
	}
}

func TestParseMembershipModeOnlyAndMalformedFailClosed(t *testing.T) {
	mode := []byte(`diff --git a/script.sh b/script.sh
old mode 100644
new mode 100755
`)
	got, err := ParseMembership(mode)
	if err != nil {
		t.Fatal(err)
	}
	if got.Contains("script.sh", SideRight, 1) {
		t.Fatal("mode-only change invented a hunk line")
	}
	truncated := []byte(`diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,5 +1,5 @@
 line
`)
	if _, err := ParseMembership(truncated); err == nil || !strings.Contains(err.Error(), "reviewed diff could not be parsed") {
		t.Fatalf("truncated hunk err=%v", err)
	}
}

func TestParseMembershipStripsBinaryPayloadsWithoutExpandingThem(t *testing.T) {
	diff := []byte("diff --git a/blob.bin b/blob.bin\nindex 1111111..2222222 100644\nGIT binary patch\nliteral 4\nthis is not zlib and must not be decompressed\nliteral 0\n")
	got, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	if got.Contains("blob.bin", SideRight, 1) {
		t.Fatal("binary change invented a hunk line")
	}
}

func TestParseMembershipNoNewlineMarkerStillCounts(t *testing.T) {
	diff := []byte("diff --git a/file.go b/file.go\n--- a/file.go\n+++ b/file.go\n@@ -1 +1 @@\n-old\n+new\n\\ No newline at end of file\n")
	got, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Contains("file.go", SideRight, 1) || !got.Contains("file.go", SideLeft, 1) {
		t.Fatal("no-newline last line was dropped")
	}
}
