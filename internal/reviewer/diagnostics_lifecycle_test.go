package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDiagnosticRenameRotation(t *testing.T) {
	for _, provider := range []string{"shared", "muse"} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before-first=%t", provider, before), func(t *testing.T) {
				root, dir := t.TempDir(), t.TempDir()
				source := DiagnosticSource{Root: root, Path: "logs", Pattern: regexp.MustCompile(`^(?P<source>native\.log)(?:\.1)?$`), Stream: "diagnostic"}
				path := filepath.Join(root, "logs/native.log")
				if provider == "muse" {
					source = museDiagnostic(root)
					path = museTracePath(root)
				}
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(os.MkdirAll(filepath.Dir(path), 0700))
				// Every segment must use the ordinary private secret and PEM screen.
				old := "old segment known-fixture-secret\n-----BEGIN PRIVATE KEY-----\nOLD_PRIVATE_PEM\n-----END PRIVATE KEY-----\n"
				fresh := "new segment known-fixture-secret\n-----BEGIN PRIVATE KEY-----\nNEW_PRIVATE_PEM\n-----END PRIVATE KEY-----\n"
				must(os.WriteFile(path, []byte(old), 0600))
				if before {
					must(os.Rename(path, path+".1"))
					must(os.WriteFile(path, []byte(fresh), 0600))
					if provider == "muse" {
						must(os.WriteFile(path+".2", []byte("older backup known-fixture-secret\n"), 0600))
					}
				}
				script := `mv "$1" "$1.1"; printf '%s' "$2" > "$1"; printf 'old appended known-fixture-secret\n' >> "$1.1"; sleep 2; rm "$1.1"; printf 'new appended known-fixture-secret\n' >> "$1"`
				if before {
					script = `printf 'old appended known-fixture-secret\n' >> "$1.1"; sleep 2; rm "$1.1"; printf 'new appended known-fixture-secret\n' >> "$1"`
				}
				result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", script, "sh", path, fresh}, DiagnosticSources: []DiagnosticSource{source}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Secrets: []string{"known-fixture-secret"}}})
				result.Zero()
				if err != nil {
					t.Fatal(err)
				}
				var index EvidenceIndex
				var text string
				if provider == "muse" {
					index, text = traceEvidence(t, dir)
				} else {
					index, text = diagnosticText(t, dir)
				}
				if !index.Complete {
					t.Fatalf("rotation was incomplete: %+v", index)
				}
				for _, tag := range []string{"old segment [REDACTED]", "new segment [REDACTED]", "old appended [REDACTED]", "new appended [REDACTED]"} {
					if strings.Count(text, tag) != 1 {
						t.Fatalf("lost or duplicate %q: %q", tag, text)
					}
				}
				if provider == "muse" && before && strings.Count(text, "older backup [REDACTED]") != 1 {
					t.Fatal("lost native .log.2 before first discovery")
				}
				for _, secret := range []string{"known-fixture-secret", "OLD_PRIVATE_PEM", "NEW_PRIVATE_PEM"} {
					if strings.Contains(text, secret) {
						t.Fatalf("unsafe segment: %q", text)
					}
				}
			})
		}
	}
}

func TestDispatchCaptureRecreationPolicy(t *testing.T) {
	for _, change := range []string{"empty unlinked", "nonempty unlinked", "empty linked", "symlink", "hardlink", "absent", "arbitrary optional"} {
		t.Run(change, func(t *testing.T) {
			root, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
			path := filepath.Join(root, "provider.stdout")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			old := ""
			if change == "nonempty unlinked" {
				old = "original capture\n"
			}
			if change != "absent" {
				must(os.WriteFile(path, []byte(old), 0600))
			}
			private := filepath.Join(outside, "private")
			must(os.WriteFile(private, []byte("OUTSIDE_CONTENT\n"), 0600))
			sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}}).NewProcessSequence(context.Background())
			var stop func()
			if change == "arbitrary optional" {
				stop = sequence.FollowOptionalFiles(root, []string{"provider.stdout"})
			} else {
				stop = sequence.FollowDispatchCaptures(root, ".")
			}
			defer stop()
			script := `rm "$1"; printf 'recreated capture\n' > "$1"`
			switch change {
			case "empty linked":
				script = `mv "$1" "$1.old"; printf 'recreated capture\n' > "$1"`
			case "symlink":
				script = `rm "$1"; ln -s "$2" "$1"`
			case "hardlink":
				script = `rm "$1"; ln "$2" "$1"`
			case "absent":
				script = "true"
			}
			result, err := sequence.Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", script, "sh", path, private}})
			result.Zero()
			if err != nil {
				t.Fatal(err)
			}
			stop()
			if err := sequence.Finish(nil); err != nil {
				t.Fatalf("supplementary capture failed success: %v", err)
			}
			index, text := diagnosticText(t, dir)
			complete := change == "empty unlinked" || change == "absent"
			if index.Complete != complete || (!complete && index.Gap == "") || strings.Contains(text, "OUTSIDE_CONTENT") {
				t.Fatalf("policy: %+v %q", index, text)
			}
			if change == "empty unlinked" && !strings.Contains(text, "recreated capture") {
				t.Fatal("lost safe recreation")
			}
			if !complete && strings.Contains(text, "recreated capture") {
				t.Fatal("unsafe replacement was admitted")
			}
		})
	}
}

func TestSequenceSupplementaryGapPreservesPrimaryOutcome(t *testing.T) {
	for _, primary := range []error{nil, &Error{Classification: NativeFailed, Phase: "process", Message: "native failed"}, context.Canceled, context.DeadlineExceeded} {
		t.Run(string(Classify(primary)), func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(root, "capture")
			must(os.WriteFile(path, []byte("before\n"), 0600))
			sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}}).NewProcessSequence(context.Background())
			stop := sequence.FollowOptionalFiles(root, []string{"capture"})
			must(os.Rename(path, path+".old"))
			must(os.WriteFile(path, []byte("after\n"), 0600))
			stop()
			err := sequence.Finish(primary)
			if Classify(err) != Classify(primary) || (primary == nil && err != nil) {
				t.Fatalf("primary changed: %v", err)
			}
			if primary != nil && (!errors.Is(err, primary) || !strings.Contains(err.Error(), "diagnostic file was replaced")) {
				t.Fatalf("lost primary/secondary: %v", err)
			}
			index, _ := diagnosticText(t, dir)
			if index.Complete || index.Gap == "" {
				t.Fatal("false complete evidence")
			}
		})
	}
}

// A capped copy ends on a record boundary. Evidence redaction screens
// complete records, so a cut mid-line could retain an unscreenable secret
// prefix while the capture is still marked incomplete. (A full 32 MiB
// end-to-end fixture is deliberately avoided: pushing that volume through
// the redaction pipeline costs minutes under the race detector.)
func TestTrimCopyToRecordEndsOnRecordBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("aaa\nbbb\nccc\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, tc := range []struct{ budget, want int64 }{
		{12, 12},
		{8, 8},
		{7, 4},
		{3, 0},
		{0, 0},
		{-1, 0},
		// A budget past end of file simulates shrinkage during the
		// scan: the short read must yield zero, not an overshoot.
		{100, 0},
	} {
		if got := trimCopyToRecord(f, 0, tc.budget); got != tc.want {
			t.Fatalf("budget %d: got %d want %d", tc.budget, got, tc.want)
		}
	}
}

func TestTrimCopyToRecordDropsSecretStraddlingBudget(t *testing.T) {
	secret := "token sk-ant-api03-" + strings.Repeat("D", 24)
	body := "ok\npartial " + secret + "\n"
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Each budget cuts inside the secret keeping too few trailing
	// characters to match a credential pattern: only a record-boundary cut
	// keeps it out of evidence.
	for _, budget := range []int64{20, 25, 30} {
		if got := trimCopyToRecord(f, 0, budget); got != 3 {
			t.Fatalf("budget %d: got %d want 3", budget, got)
		}
	}
	kept := make([]byte, 3)
	if _, err := f.ReadAt(kept, 0); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(kept), "sk-ant-api03") {
		t.Fatal("trimmed prefix still reaches the secret")
	}
}

func TestTrimCopyToRecordScansLargeWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	head := []byte("head\n")
	filler := make([]byte, 2<<20)
	if err := os.WriteFile(path, append(head, filler...), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// No newline past offset 5 within a multi-chunk window: the scan must
	// reach back to it instead of stopping at zero.
	if got := trimCopyToRecord(f, 0, int64(len(head)+len(filler))); got != int64(len(head)) {
		t.Fatalf("got %d want %d", got, len(head))
	}
}

func TestDiagnosticBudgetsAcrossFollowers(t *testing.T) {
	t.Run("eleven correction turns", func(t *testing.T) {
		root, dir := t.TempDir(), t.TempDir()
		sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}}).NewProcessSequence(context.Background())
		for turn := 0; turn < 11; turn++ {
			run := fmt.Sprintf("turn-%d", turn)
			if err := os.Mkdir(filepath.Join(root, run), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
				if err := os.WriteFile(filepath.Join(root, run, name), []byte(fmt.Sprintf("turn %d %s\n", turn, name)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := sequence.Run(context.Background(), ProcessSpec{Path: "/bin/true"})
			result.Zero()
			if err != nil {
				t.Fatal(err)
			}
			sequence.FollowDispatchCaptures(root, run)()
		}
		if err := sequence.Finish(nil); err != nil {
			t.Fatal(err)
		}
		index, text := diagnosticText(t, dir)
		if !index.Complete {
			t.Fatalf("slots not released: %+v", index)
		}
		for turn := 0; turn < 11; turn++ {
			for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
				if strings.Count(text, fmt.Sprintf("turn %d %s\n", turn, name)) != 1 {
					t.Fatal("lost correction evidence")
				}
			}
		}
	})
	t.Run("shared simultaneous descriptor cap", func(t *testing.T) {
		root, dir := t.TempDir(), t.TempDir()
		sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}}).NewProcessSequence(context.Background())
		var paths []string
		for i := 0; i < 33; i++ {
			name := fmt.Sprintf("capture-%02d", i)
			if err := os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("descriptor %02d\n", i)), 0600); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, name)
		}
		first := sequence.FollowOptionalFiles(root, paths[:20])
		second := sequence.FollowOptionalFiles(root, paths[20:])
		second()
		first()
		if err := sequence.Finish(nil); err != nil {
			t.Fatal(err)
		}
		index, text := diagnosticText(t, dir)
		if index.Complete || strings.Count(text, "descriptor ") != 32 || strings.Contains(text, "descriptor 32") {
			t.Fatalf("independent budgets: %+v %q", index, text)
		}
		found := false
		for _, gap := range index.Gaps {
			if gap.Reason == "native diagnostic concurrent file limit exceeded" {
				found = true
			}
		}
		if !found {
			t.Fatal("missing concurrent limit gap")
		}
	})
	t.Run("cumulative bytes across separate turns", func(t *testing.T) {
		root, dir := t.TempDir(), t.TempDir()
		sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}}).NewProcessSequence(context.Background())
		for i := 0; i < 2; i++ {
			name := fmt.Sprintf("capture-%d", i)
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte("start\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, 17<<20); err != nil {
				t.Fatal(err)
			}
			sequence.FollowOptionalFiles(root, []string{name})()
		}
		if err := sequence.Finish(nil); err != nil {
			t.Fatal(err)
		}
		index, _ := diagnosticText(t, dir)
		found := false
		for _, gap := range index.Gaps {
			if gap.Reason == "native diagnostic cumulative byte limit exceeded" {
				found = true
			}
		}
		if index.Complete || !found {
			t.Fatalf("bytes reset across turns: %+v", index)
		}
	})
}

// Native rotation may split a diagnostic record or PEM block. Backups already
// present before discovery must still be screened as one chronological source.
func TestDiagnosticRotationPreservesRecordAndPEMState(t *testing.T) {
	for _, provider := range []string{"shared", "muse"} {
		t.Run(provider, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			source := DiagnosticSource{Root: root, Path: "logs", Pattern: regexp.MustCompile(`^(?P<source>native\.log)(?:\.[1-9][0-9]*)?$`), Stream: "diagnostic"}
			path := filepath.Join(root, "logs/native.log")
			if provider == "muse" {
				source = museDiagnostic(root)
				path = museTracePath(root)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			for suffix, body := range map[string]string{".2": "marker before known-fixture-", ".1": "secret\n-----BEGIN PRIVATE KEY-----\nROTATING_PRIVATE_PART_A\n", "": "ROTATING_PRIVATE_PART_B\n-----END PRIVATE KEY-----\nmarker after\n"} {
				if err := os.WriteFile(path+suffix, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", DiagnosticSources: []DiagnosticSource{source}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Secrets: []string{"known-fixture-secret"}}})
			result.Zero()
			if err != nil {
				t.Fatal(err)
			}
			var index EvidenceIndex
			var text string
			if provider == "muse" {
				index, text = traceEvidence(t, dir)
			} else {
				index, text = diagnosticText(t, dir)
			}
			if !index.Complete || !strings.Contains(text, "marker before [REDACTED]") || !strings.Contains(text, "marker after") || strings.Contains(text, "known-fixture-") || strings.Contains(text, "ROTATING_PRIVATE_PART_") {
				t.Fatalf("split credential record leaked or lost: %+v %q", index, text)
			}
		})
	}
}
