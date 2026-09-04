package normalize

import (
	"bytes"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestParseDiffLocationsAdditionDeletionAndContext(t *testing.T) {
	diff := []byte(`diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,3 +1,3 @@
 context
-deleted
+added
 context
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	want := []Location{
		{Path: "file.go", Side: SideRight, Line: 1},
		{Path: "file.go", Side: SideLeft, Line: 2},
		{Path: "file.go", Side: SideRight, Line: 2},
		{Path: "file.go", Side: SideRight, Line: 3},
	}
	for _, loc := range want {
		if _, ok := got[loc]; !ok {
			t.Fatalf("missing %#v in %#v", loc, got)
		}
	}
	if _, ok := got[Location{Path: "file.go", Side: SideLeft, Line: 1}]; ok {
		t.Fatal("context line 1 unexpectedly present on LEFT")
	}
	if _, ok := got[Location{Path: "file.go", Side: SideLeft, Line: 3}]; ok {
		t.Fatal("context line 3 unexpectedly present on LEFT")
	}
	if _, ok := got[Location{Path: "file.go", Side: SideLeft, Line: 2}]; !ok {
		t.Fatal("deletion on LEFT line 2 missing")
	}
	if _, ok := got[Location{Path: "file.go", Side: SideRight, Line: 2}]; !ok {
		t.Fatal("addition on RIGHT line 2 missing")
	}
}

func TestParseDiffLocationsRenameUsesHeadPath(t *testing.T) {
	diff := []byte(`diff --git a/old.go b/new.go
rename from old.go
rename to new.go
--- a/old.go
+++ b/new.go
@@ -1,2 +1,2 @@
 same
-old
+new
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[Location{Path: "new.go", Side: SideRight, Line: 2}]; !ok {
		t.Fatalf("rename head path missing: %#v", got)
	}
	if _, ok := got[Location{Path: "old.go", Side: SideRight, Line: 2}]; ok {
		t.Fatal("rename used the old path")
	}
}

func TestParseDiffLocationsNewFileIsRightOnly(t *testing.T) {
	diff := []byte(`diff --git a/new.go b/new.go
new file mode 100644
--- /dev/null
+++ b/new.go
@@ -0,0 +1,2 @@
+line1
+line2
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[Location{Path: "new.go", Side: SideRight, Line: 1}]; !ok {
		t.Fatalf("new file RIGHT missing: %#v", got)
	}
	if _, ok := got[Location{Path: "new.go", Side: SideLeft, Line: 1}]; ok {
		t.Fatal("new file produced a LEFT location")
	}
}

func TestParseDiffLocationsDeletedFileUsesOldPath(t *testing.T) {
	diff := []byte(`diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1,2 +0,0 @@
-line1
-line2
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[Location{Path: "gone.go", Side: SideLeft, Line: 1}]; !ok {
		t.Fatalf("deleted LEFT missing: %#v", got)
	}
	if _, ok := got[Location{Path: "gone.go", Side: SideRight, Line: 1}]; ok {
		t.Fatal("deleted file produced a RIGHT location")
	}
}

func TestParseDiffLocationsSkipsBinaryAndNoNewline(t *testing.T) {
	diff := []byte(`diff --git a/img.png b/img.png
index 111..222 100644
Binary files a/img.png and b/img.png differ
diff --git a/note.txt b/note.txt
--- a/note.txt
+++ b/note.txt
@@ -1 +1 @@
-old
+new
\ No newline at end of file
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[Location{Path: "img.png", Side: SideRight, Line: 1}]; ok {
		t.Fatal("binary file produced locations")
	}
	if _, ok := got[Location{Path: "note.txt", Side: SideRight, Line: 1}]; !ok {
		t.Fatalf("text location missing: %#v", got)
	}
}

func TestParseDiffLocationsPureRenameHasNoLocations(t *testing.T) {
	diff := []byte(`diff --git a/old.go b/new.go
similarity index 100%
rename from old.go
rename to new.go
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("pure rename locations=%#v", got)
	}
}

func TestParseDiffLocationsAcceptsPathsWithSpaces(t *testing.T) {
	diff := []byte("diff --git a/a b.txt b/a b.txt\n" +
		"--- a/a b.txt\t\n" +
		"+++ b/a b.txt\t\n" +
		"@@ -1 +1 @@\n" +
		"-old\n" +
		"+new\n")
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range []Location{
		{Path: "a b.txt", Side: SideLeft, Line: 1},
		{Path: "a b.txt", Side: SideRight, Line: 1},
	} {
		if _, ok := got[loc]; !ok {
			t.Fatalf("missing %#v in %#v", loc, got)
		}
	}
}

func TestParseDiffLocationsDoesNotMistakeChangedContentForFileHeaders(t *testing.T) {
	diff := []byte(`diff --git a/script.sh b/script.sh
--- a/script.sh
+++ b/script.sh
@@ -1 +1 @@
--- old heading
+++ new heading
`)
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range []Location{
		{Path: "script.sh", Side: SideLeft, Line: 1},
		{Path: "script.sh", Side: SideRight, Line: 1},
	} {
		if _, ok := got[loc]; !ok {
			t.Fatalf("missing %#v in %#v", loc, got)
		}
	}
}

func TestParseDiffLocationsAcceptsBackslashInRepositoryPath(t *testing.T) {
	diff := []byte("diff --git \"a/we\\\\ird.txt\" \"b/we\\\\ird.txt\"\n" +
		"--- \"a/we\\\\ird.txt\"\n" +
		"+++ \"b/we\\\\ird.txt\"\n" +
		"@@ -1 +1 @@\n" +
		"-old\n" +
		"+new\n")
	got, err := ParseDiffLocations(diff)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[Location{Path: `we\ird.txt`, Side: SideRight, Line: 1}]; !ok {
		t.Fatalf("backslash path missing: %#v", got)
	}
}

func TestParseDiffLocationsRejectsMalformedAndOverLimit(t *testing.T) {
	if _, err := ParseDiffLocations([]byte("diff\n")); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("malformed class=%s err=%v", reviewer.Classify(err), err)
	}
	big := bytes.Repeat([]byte("a"), DiffLimitBytes+1)
	if _, err := ParseDiffLocations(big); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("over-limit class=%s err=%v", reviewer.Classify(err), err)
	}
	if _, err := ParseDiffLocations(nil); err != nil {
		t.Fatal(err)
	}
	hunkMismatch := []byte(`diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1,2 +1,2 @@
-only-one
`)
	if _, err := ParseDiffLocations(hunkMismatch); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("hunk mismatch class=%s err=%v", reviewer.Classify(err), err)
	}
}
