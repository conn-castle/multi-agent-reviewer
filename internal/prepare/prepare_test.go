package prepare

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestParseRepository(t *testing.T) {
	owner, name, err := ParseRepository("https://github.com/acme/widget.git")
	if err != nil || owner != "acme" || name != "widget" {
		t.Fatalf("url parse %s/%s err=%v", owner, name, err)
	}
	if _, _, err := ParseRepository("../etc/passwd"); err == nil {
		t.Fatal("traversal repository was accepted")
	}
	owner, name, err = ParseRepository("acme/.github")
	if err != nil || owner != "acme" || name != ".github" {
		t.Fatalf(".github parse %s/%s err=%v", owner, name, err)
	}
}

func TestValidateStandaloneManifestRejectsAdversarialIdentity(t *testing.T) {
	ok := Manifest{
		SchemaVersion:     RunManifestSchema,
		RunID:             "abcdefghijklmnop",
		Repository:        RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       3,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("c", 40),
		SelectedProviders: []string{"codex"},
		PreparedAt:        "2026-09-04T00:00:00Z",
		Artifacts: []Artifact{
			{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: strings.Repeat("a", 64)},
			{Path: "diff.patch", SizeBytes: 1, SHA256: strings.Repeat("b", 64)},
			{Path: "context/README.md", SizeBytes: 1, SHA256: strings.Repeat("c", 64)},
		},
	}
	if err := ValidateStandaloneManifest(ok); err != nil {
		t.Fatal(err)
	}
	cases := []Manifest{
		func() Manifest { m := ok; m.BaseCommit = strings.Repeat("A", 40); return m }(),
		func() Manifest { m := ok; m.PreparedAt = "yesterday"; return m }(),
		func() Manifest { m := ok; m.Repository.Owner = "../acme"; return m }(),
		func() Manifest {
			m := ok
			m.Artifacts = append(append([]Artifact{}, ok.Artifacts...), Artifact{Path: "../secret", SizeBytes: 1, SHA256: strings.Repeat("d", 64)})
			return m
		}(),
		func() Manifest {
			m := ok
			m.Artifacts = append(append([]Artifact{}, ok.Artifacts...), ok.Artifacts[0])
			return m
		}(),
		func() Manifest { m := ok; m.Artifacts = m.Artifacts[:2]; return m }(),
		func() Manifest { m := ok; m.HeadCommit = "not-a-commit"; return m }(),
		func() Manifest {
			m := ok
			m.Artifacts = []Artifact{
				{Path: "checkout.tar.gz", SizeBytes: -1, SHA256: strings.Repeat("a", 64)},
				ok.Artifacts[1],
				ok.Artifacts[2],
			}
			return m
		}(),
		func() Manifest {
			m := ok
			m.Artifacts = []Artifact{
				{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: strings.Repeat("A", 64)},
				ok.Artifacts[1],
				ok.Artifacts[2],
			}
			return m
		}(),
		func() Manifest { m := ok; m.Repository.Name = ""; return m }(),
	}
	for i, m := range cases {
		if err := ValidateStandaloneManifest(m); err == nil {
			t.Fatalf("case %d was accepted", i)
		}
	}
}

func TestFlattenSlurpRejectsConcatenatedPages(t *testing.T) {
	if _, err := flattenSlurp([]byte(`[{"id":1}][{"id":2}]`)); err == nil {
		t.Fatal("concatenated page arrays were accepted")
	}
	items, err := flattenSlurp([]byte(`[[{"id":1},{"id":2}]]`))
	if err != nil || len(items) != 2 {
		t.Fatalf("slurp flatten items=%d err=%v", len(items), err)
	}
}

func TestCountedCollectionRejectsTruncation(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "commits.json")
	hub := githubCLI{run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte(`[[{"sha":"one"}]]`), nil
	}}
	err := writeCountedCollection(context.Background(), hub, dest, time.Now().UTC(), "repos/acme/widget/pulls/1/commits?per_page=100", 2)
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("incomplete commit collection err=%v", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("truncated commit collection was persisted")
	}
}

func TestCheckRunsRequestAllAndRejectAPICap(t *testing.T) {
	runs := make([]map[string]int, 1000)
	for i := range runs {
		runs[i] = map[string]int{"id": i + 1}
	}
	rawRuns, err := json.Marshal(runs)
	if err != nil {
		t.Fatal(err)
	}
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		path := args[len(args)-1]
		if !strings.Contains(path, "filter=all") {
			t.Fatalf("check runs did not request all runs: %s", path)
		}
		return []byte(`[{"total_count":1000,"check_runs":` + string(rawRuns) + `}]`), nil
	}}
	_, err = writeChecks(context.Background(), hub, filepath.Join(t.TempDir(), "checks.json"), time.Now().UTC(), "acme", "widget", strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("capped check runs err=%v", err)
	}
}

func TestSanitizeGitHubResourceRemovesControlFieldsButKeepsAuthoredContent(t *testing.T) {
	raw := []byte(`{
		"temp_clone_token":"host-secret",
		"permissions":{"admin":true},
		"security_and_analysis":{"secret_scanning":{"status":"enabled"}},
		"custom_properties":{"internal-owner":"team"},
		"body":"review code that contains temp_clone_token and permissions",
		"head":{"repo":{"temp_clone_token":"nested-secret","name":"fork"}}
	}`)
	got, err := sanitizeGitHubResource(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"host-secret", "nested-secret", `"permissions":`, `"security_and_analysis":`, `"custom_properties":`} {
		if bytes.Contains(got, []byte(forbidden)) {
			t.Fatalf("retained excluded field %q in %s", forbidden, got)
		}
	}
	if !bytes.Contains(got, []byte("review code that contains temp_clone_token and permissions")) {
		t.Fatalf("removed authored content: %s", got)
	}
}

func TestPrepareExactCheckoutAndForkPullRef(t *testing.T) {
	origin, base, head := localRepo(t)
	if err := gitAt(origin, "update-ref", "refs/pull/7/head", head); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	req := Request{
		Owner:      "acme",
		Name:       "widget",
		PullNumber: 7,
		Providers:  []string{"codex"},
		RunID:      "abcdefghijklmnop",
		WorkDir:    work,
	}
	result, err := Prepare(context.Background(), req, Deps{
		Run:       githubStub(t, base, head),
		Now:       func() time.Time { return time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC) },
		RemoteURL: func(string, string) string { return origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.BaseCommit != base || result.HeadCommit != head || result.MergeBase != base {
		t.Fatalf("identity %+v", result)
	}
	gotHead, err := gitOutput(result.CheckoutDir, "rev-parse", "HEAD")
	if err != nil || gotHead != head {
		t.Fatalf("checkout head=%s err=%v", gotHead, err)
	}
	status, err := gitOutput(result.CheckoutDir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || status != "" {
		t.Fatalf("dirty checkout %q err=%v", status, err)
	}
	cfg, err := os.ReadFile(filepath.Join(result.CheckoutDir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfg), "remote") || strings.Contains(string(cfg), "credential") || strings.Contains(string(cfg), origin) {
		t.Fatalf("unsanitized git config: %s", cfg)
	}
	if _, err := os.Stat(filepath.Join(result.CheckoutDir, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatal("FETCH_HEAD was retained")
	}
	if result.Manifest.Artifacts[0].Path == "run-manifest.json" {
		t.Fatal("run manifest listed itself")
	}
	diff, err := os.ReadFile(filepath.Join(work, "diff.patch"))
	if err != nil || !strings.Contains(string(diff), "README") {
		t.Fatalf("diff=%s err=%v", diff, err)
	}
}

func TestPrepareFetchesUnadvertisedForkHeadThroughPullRef(t *testing.T) {
	origin, base, head := localRepo(t)
	if err := gitAt(origin, "update-ref", "refs/pull/7/head", head); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(origin, "update-ref", "HEAD", base); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(origin, "update-ref", "refs/heads/main", base); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range [][]string{
		{"uploadpack.allowAnySHA1InWant", "false"},
		{"uploadpack.allowReachableSHA1InWant", "false"},
		{"uploadpack.allowTipSHA1InWant", "false"},
		{"uploadpack.allowRefInWant", "true"},
	} {
		if err := gitAt(origin, append([]string{"config"}, cfg...)...); err != nil {
			t.Fatal(err)
		}
	}
	if err := gitAt(origin, "config", "--add", "transfer.hideRefs", "refs/pull"); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	result, err := Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", PullNumber: 7, Providers: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work,
	}, Deps{
		Run:       githubStub(t, base, head),
		Now:       func() time.Time { return time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC) },
		RemoteURL: func(string, string) string { return "file://" + origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.HeadCommit != head {
		t.Fatalf("head=%s", result.HeadCommit)
	}
	gotHead, err := gitOutput(result.CheckoutDir, "rev-parse", "HEAD")
	if err != nil || gotHead != head {
		t.Fatalf("checkout head=%s err=%v", gotHead, err)
	}
}

func TestContextREADMEWarnsOnlyForIncrementalRanges(t *testing.T) {
	dir := t.TempDir()
	head := strings.Repeat("b", 40)
	base := strings.Repeat("a", 40)
	resolved := &resolvedPR{Owner: "acme", Name: "widget", BaseCommit: base, HeadCommit: head, MergeBase: base}
	req := Request{
		Owner: "acme", Name: "widget", PullNumber: 1, Providers: []string{"codex"},
		Admission:    &reviewprogress.Admission{},
		ReviewRanges: map[string]ReviewRange{"codex": {Scope: "full", BaseCommit: base, Reason: "no successful provider coverage"}},
	}
	if err := writeREADME(dir, req, resolved, time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "codex review: full") || strings.Contains(string(body), "Earlier findings are not reassessed") {
		t.Fatalf("full review context=%s", body)
	}
	req.ReviewRanges["codex"] = ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("c", 40), Reason: "changes since successful provider review"}
	if err := writeREADME(dir, req, resolved, time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "Earlier findings are not reassessed") {
		t.Fatalf("incremental review context=%s", body)
	}
}

func TestPrepareRejectsMismatchedSettingsBeforeClaim(t *testing.T) {
	_, base, head := localRepo(t)
	work := t.TempDir()
	snapshot, err := reviewsettings.Empty().Resolve(99)
	if err != nil {
		t.Fatal(err)
	}
	claimed := false
	_, err = Prepare(context.Background(), Request{Owner: "acme", Name: "widget", PullNumber: 1, Providers: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work, Settings: &snapshot}, Deps{
		Run: githubStub(t, base, head),
		Admit: func(context.Context, int64, int, string, string) (reviewprogress.Admission, error) {
			claimed = true
			return reviewprogress.Admission{}, nil
		},
	})
	if claimed {
		t.Fatal("mismatched settings claimed the head")
	}
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("claimed=%v err=%v", claimed, err)
	}
	if _, err := os.Stat(filepath.Join(work, "checkout")); !os.IsNotExist(err) {
		t.Fatal("invalid settings cloned the head")
	}
}

func TestPrepareClaimsCurrentResolvedHeadBeforeClone(t *testing.T) {
	_, base, head := localRepo(t)
	work := t.TempDir()
	claimed := false
	duplicate := errors.New("already claimed")
	_, err := Prepare(context.Background(), Request{Owner: "acme", Name: "widget", PullNumber: 7, Providers: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work}, Deps{
		Run: githubStub(t, base, head),
		Admit: func(_ context.Context, repoID int64, pr int, sha, _ string) (reviewprogress.Admission, error) {
			claimed = true
			if repoID <= 0 || pr != 7 || sha != head {
				t.Fatalf("claim identity=%d/%d/%s", repoID, pr, sha)
			}
			return reviewprogress.Admission{}, duplicate
		},
	})
	if !claimed || !errors.Is(err, duplicate) {
		t.Fatalf("claimed=%v err=%v", claimed, err)
	}
	if _, err := os.Stat(filepath.Join(work, "checkout")); !os.IsNotExist(err) {
		t.Fatal("duplicate head was cloned")
	}
}

func TestPrepareFailsOnSubmoduleAndLFS(t *testing.T) {
	t.Run("submodule", func(t *testing.T) {
		origin, _, head := localRepo(t)
		if err := gitAt(origin, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/lib"); err != nil {
			t.Fatal(err)
		}
		if err := gitAt(origin, "commit", "--no-gpg-sign", "-m", "submodule"); err != nil {
			t.Fatal(err)
		}
		head, err := gitOutput(origin, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		base, err := gitOutput(origin, "rev-parse", "HEAD~1")
		if err != nil {
			t.Fatal(err)
		}
		if err := gitAt(origin, "update-ref", "refs/pull/1/head", head); err != nil {
			t.Fatal(err)
		}
		_, err = prepareAt(t, origin, base, head)
		if err == nil || !strings.Contains(err.Error(), "submodule") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("lfs", func(t *testing.T) {
		origin, base, _ := localRepo(t)
		pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 12\n"
		if err := os.WriteFile(filepath.Join(origin, "blob.bin"), []byte(pointer), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := gitAt(origin, "add", "blob.bin"); err != nil {
			t.Fatal(err)
		}
		if err := gitAt(origin, "commit", "--no-gpg-sign", "-m", "lfs"); err != nil {
			t.Fatal(err)
		}
		head, err := gitOutput(origin, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if err := gitAt(origin, "update-ref", "refs/pull/1/head", head); err != nil {
			t.Fatal(err)
		}
		_, err = prepareAt(t, origin, base, head)
		if err == nil || !strings.Contains(err.Error(), "LFS") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestWriteChangedFilesMarksBinaryRename(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.name", "Test"}, {"config", "user.email", "test@example.test"}} {
		if err := gitAt(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "old.bin"), []byte{0, 1, 2, 3, 0, 4}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "add", "old.bin"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "--no-gpg-sign", "-m", "base"); err != nil {
		t.Fatal(err)
	}
	base, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "old.bin"), filepath.Join(dir, "new.bin")); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "--no-gpg-sign", "-m", "rename"); err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "changed-files.json")
	if err := writeChangedFiles(context.Background(), Deps{Run: hostRunner}, dir, &resolvedPR{MergeBase: base, HeadCommit: head}, dest, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Items []changedFile `json:"items"`
	}
	raw, err := os.ReadFile(dest)
	if err != nil || json.Unmarshal(raw, &envelope) != nil {
		t.Fatalf("read changed files: %v", err)
	}
	if len(envelope.Items) != 1 || envelope.Items[0].Path != "new.bin" || envelope.Items[0].PreviousPath != "old.bin" || !envelope.Items[0].Binary {
		t.Fatalf("binary rename=%+v", envelope.Items)
	}
}

func TestArchiveDoesNotFollowLinksAndRejectsUnsafeExtract(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok.txt", filepath.Join(root, "rel-link")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "checkout.tar.gz")
	if err := PackCheckout(root, archive); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := ExtractCheckout(archive, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dest, "rel-link"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was followed or dropped")
	}

	bad := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(bad, "abs")); err != nil {
		t.Fatal(err)
	}
	if err := PackCheckout(bad, filepath.Join(t.TempDir(), "bad.tar.gz")); err == nil {
		t.Fatal("absolute symlink was packed")
	}

	unsafe := filepath.Join(t.TempDir(), "unsafe.tar.gz")
	writeTar(t, unsafe, tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Size: 4, Mode: 0644}, []byte("nope"))
	if err := ExtractCheckout(unsafe, t.TempDir()); err == nil {
		t.Fatal("traversal extract was accepted")
	}

	setuidArchive := filepath.Join(t.TempDir(), "setuid.tar.gz")
	writeTar(t, setuidArchive, tar.Header{Name: "setuid.sh", Typeflag: tar.TypeReg, Size: 2, Mode: 04755}, []byte("ok"))
	setuidDest := t.TempDir()
	if err := ExtractCheckout(setuidArchive, setuidDest); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(filepath.Join(setuidDest, "setuid.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("setuid bit was preserved: %v", info.Mode())
	}
}

func TestScanGitControlRejectsCredentialHelper(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[credential]\n\thelper = store\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := scanGitControl(dir); err == nil {
		t.Fatal("credential helper was accepted")
	}
}

func TestScanGitControlDoesNotTreatIndexPathsAsCredentials(t *testing.T) {
	dir := t.TempDir()
	if err := gitAt(dir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"credential-notes.txt", "helper-guide.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("safe\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := gitAt(dir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if err := scanGitControl(dir); err != nil {
		t.Fatalf("safe Git index was rejected: %v", err)
	}
}

func TestRejectLFSPointersRequiresGitExit1(t *testing.T) {
	deps := Deps{
		Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
			return nil, &CommandError{Name: "git", ExitCode: 128}
		},
	}
	if err := rejectLFSPointers(context.Background(), deps, t.TempDir(), strings.Repeat("a", 40)); err == nil {
		t.Fatal("git exit 128 was treated as no LFS match")
	}
	deps.Run = func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return nil, &CommandError{Name: "git", ExitCode: 1}
	}
	if err := rejectLFSPointers(context.Background(), deps, t.TempDir(), strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
}

func TestRejectGitlinksFailsOnScannerError(t *testing.T) {
	longLine := strings.Repeat("x", 70000) + "\n"
	deps := Deps{
		Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
			return []byte(longLine), nil
		},
	}
	err := rejectGitlinks(context.Background(), deps, t.TempDir(), strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "checkout tree could not be listed") {
		t.Fatalf("expected scanner failure on oversized line, got %v", err)
	}
}

func TestCheckAnnotationsRecordUnavailableRuns(t *testing.T) {
	dir := t.TempDir()
	hub := githubCLI{run: func(_ context.Context, _ string, _ []string, _ RunOpts) ([]byte, error) {
		return nil, &CommandError{Name: "gh", Stderr: []byte("HTTP 403")}
	}}
	path := filepath.Join(dir, "check-annotations.json")
	if err := writeCheckAnnotations(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", []json.RawMessage{json.RawMessage(`{"id":9}`)}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"complete": false`)) || !bytes.Contains(raw, []byte("unavailable")) {
		t.Fatalf("incomplete annotations=%s", raw)
	}
}

func TestCommitStatusPermissionErrorsIdentifyTheEndpoint(t *testing.T) {
	for _, suffix := range []string{"/status", "/statuses?per_page=100"} {
		t.Run(suffix, func(t *testing.T) {
			hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
				for _, arg := range args {
					if strings.HasSuffix(arg, suffix) {
						return nil, &CommandError{Name: "gh", Stderr: []byte("secret-response HTTP 403")}
					}
				}
				return []byte(`{"state":"success","statuses":[]}`), nil
			}}
			err := writeStatuses(context.Background(), hub, filepath.Join(t.TempDir(), "statuses.json"), time.Now(), "acme", "widget", strings.Repeat("a", 40))
			if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "Commit statuses read") || !strings.Contains(err.Error(), strings.Split(suffix, "?")[0]) || strings.Contains(err.Error(), "secret-response") {
				t.Fatalf("status error = %v", err)
			}
		})
	}
}

func TestLinkedIssuePermissionFailureIsExplicit(t *testing.T) {
	dir := t.TempDir()
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, opts RunOpts) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "graphql") {
			return []byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":2,"repository":{"owner":{"login":"acme"},"name":"widget"}}]}}}}}`), nil
		}
		return nil, &CommandError{Name: "gh", Stderr: []byte("HTTP 404")}
	}}
	path := filepath.Join(dir, "linked-issues.json")
	if err := writeLinkedIssues(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", 1, []byte(`{"body":""}`)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"complete": false`)) || !bytes.Contains(raw, []byte(`"available": false`)) {
		t.Fatalf("linked issues=%s", raw)
	}
}

func TestLinkedIssuesDoNotHydrateCrossRepositoryReferences(t *testing.T) {
	var restPaths []string
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "graphql") {
			return []byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`), nil
		}
		restPaths = append(restPaths, args[len(args)-1])
		return nil, fmt.Errorf("unexpected privileged read")
	}}
	path := filepath.Join(t.TempDir(), "linked-issues.json")
	pull := []byte(`{"body":"See https://github.com/private/secret/issues/42"}`)
	if err := writeLinkedIssues(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", 1, pull); err != nil {
		t.Fatal(err)
	}
	if len(restPaths) != 0 {
		t.Fatalf("cross-repository reference caused REST reads: %v", restPaths)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("private/secret")) {
		t.Fatalf("cross-repository reference was retained: %s", raw)
	}
}

func TestBranchProtectionEscapesSlash(t *testing.T) {
	var paths []string
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		paths = append(paths, args[len(args)-1])
		return nil, &CommandError{Name: "gh", Stderr: []byte("HTTP 404")}
	}}
	if err := writeMergeRequirements(context.Background(), hub, filepath.Join(t.TempDir(), "merge.json"), time.Now().UTC(), "acme", "widget", "release/1.0"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(paths, "\n")
	if !strings.Contains(joined, "branches/release%2F1.0/protection") {
		t.Fatalf("paths=%v", paths)
	}
	if strings.Contains(joined, "branches/release/1.0/protection") {
		t.Fatal("base branch was not escaped")
	}
}

func TestUnavailableMergeRequirementsAreExplicit(t *testing.T) {
	dir := t.TempDir()
	hub := githubCLI{run: func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		return nil, &CommandError{Name: "gh", Stderr: []byte("gh: Resource not accessible by integration (HTTP 403)")}
	}}
	path := filepath.Join(dir, "merge-requirements.json")
	if err := writeMergeRequirements(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", "main"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"available": false`)) || !bytes.Contains(raw, []byte("403")) {
		t.Fatalf("unavailable record=%s", raw)
	}
	if bytes.Contains(raw, []byte("gho_")) {
		t.Fatal("credential leaked into unavailable record")
	}
}

func TestPartialMergeRequirementsAreMarkedIncomplete(t *testing.T) {
	dir := t.TempDir()
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		path := args[len(args)-1]
		if strings.Contains(path, "/protection") {
			return []byte(`{"required_status_checks":{"strict":true}}`), nil
		}
		return nil, &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("HTTP 403")}
	}}
	path := filepath.Join(dir, "merge-requirements.json")
	if err := writeMergeRequirements(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", "main"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"available": true`)) || !bytes.Contains(raw, []byte(`"complete": false`)) || !bytes.Contains(raw, []byte(`"repository_rulesets"`)) {
		t.Fatalf("partial merge requirements=%s", raw)
	}
}

func TestMergeRequirementsFetchFullRulesetDetails(t *testing.T) {
	var paths []string
	hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		path := args[len(args)-1]
		paths = append(paths, path)
		switch {
		case strings.Contains(path, "/protection"):
			return nil, &CommandError{Name: "gh", Stderr: []byte("HTTP 404")}
		case path == "repos/acme/widget/rulesets?per_page=100":
			return []byte(`[[{"id":7,"name":"summary"}]]`), nil
		case path == "repos/acme/widget/rulesets/7":
			return []byte(`{"id":7,"name":"full","rules":[{"type":"required_signatures"}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected path %s", path)
		}
	}}
	path := filepath.Join(t.TempDir(), "merge-requirements.json")
	if err := writeMergeRequirements(context.Background(), hub, path, time.Now().UTC(), "acme", "widget", "main"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"required_signatures"`)) || !bytes.Contains(raw, []byte(`"complete": true`)) {
		t.Fatalf("ruleset details were not complete: %s", raw)
	}
	if !slices.Contains(paths, "repos/acme/widget/rulesets/7") {
		t.Fatalf("ruleset detail was not requested: %v", paths)
	}
}

func TestManifestOmitsSelfAndIsDeterministic(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "diff.patch"), []byte("diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "context"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "context", "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := Request{RunID: "abcdefghijklmnop", PullNumber: 3, Providers: []string{"codex", "grok"}}
	resolved := &resolvedPR{Owner: "acme", Name: "widget", RepositoryID: 9, BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBase: strings.Repeat("a", 40)}
	snapshot, err := reviewsettings.Empty().Resolve(9)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Settings.Synthesis = reviewsettings.Selection{Model: "separate-synthesis", Reasoning: "high"}
	req.Settings = &snapshot
	first, raw1, err := buildManifest(req, resolved, time.Date(2026, 9, 4, 1, 0, 0, 0, time.UTC), work)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Manifest
	if err := json.Unmarshal(raw1, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Settings == nil || decoded.Settings.RepositoryID != 9 || decoded.Settings.Settings.Synthesis.Model != "separate-synthesis" {
		t.Fatal("settings missing from serialized run manifest")
	}
	bad := decoded
	bad.Repository.ID = 10
	if err := validateSettings(bad); err == nil {
		t.Fatal("settings identity mismatch accepted")
	}
	disabled := snapshot.Settings.Reviewers["codex"]
	disabled.Enabled = false
	snapshot.Settings.Reviewers["codex"] = disabled
	if _, _, err := buildManifest(req, resolved, time.Now(), work); err == nil {
		t.Fatal("disabled provider accepted by preparation")
	}
	disabled.Enabled = true
	snapshot.Settings.Reviewers["codex"] = disabled
	second, raw2, err := buildManifest(req, resolved, time.Date(2026, 9, 4, 1, 0, 0, 0, time.UTC), work)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("manifest encoding is not deterministic")
	}
	if first.SchemaVersion != "run-manifest.v1" || len(second.Artifacts) != 2 {
		t.Fatalf("%+v", first)
	}
	for _, art := range first.Artifacts {
		if art.Path == "run-manifest.json" {
			t.Fatal("self-listed")
		}
		if err := artifacts.ValidRelativePath(art.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareAt(t *testing.T, origin, base, head string) (Result, error) {
	t.Helper()
	work := t.TempDir()
	return Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", PullNumber: 1, Providers: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work,
	}, Deps{
		Run:       githubStub(t, base, head),
		Now:       func() time.Time { return time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC) },
		RemoteURL: func(string, string) string { return origin },
	})
}

func githubStub(t *testing.T, base, head string) Runner {
	t.Helper()
	repo, err := json.Marshal(map[string]any{"id": 1, "full_name": "acme/widget", "default_branch": "main", "description": "d"})
	if err != nil {
		t.Fatal(err)
	}
	pull, err := json.Marshal(map[string]any{
		"number":  1,
		"commits": 1,
		"title":   "change",
		"body":    "fixes #2",
		"base":    map[string]any{"sha": base, "ref": "main"},
		"head":    map[string]any{"sha": head, "ref": "feature"},
	})
	if err != nil {
		t.Fatal(err)
	}
	emptySlurp := []byte(`[[]]`)
	emptyChecks := []byte(`[{"total_count":0,"check_runs":[]}]`)
	emptyGQL := []byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]},"closingIssuesReferences":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`)
	return func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name == "git" {
			return hostRunner(ctx, name, args, opts)
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "graphql") {
			return emptyGQL, nil
		}
		path := args[len(args)-1]
		path, _, _ = strings.Cut(path, "?")
		switch {
		case path == "repos/acme/widget":
			return repo, nil
		case strings.HasPrefix(path, "repos/acme/widget/pulls/") && strings.Count(path, "/") == 4:
			return pull, nil
		case strings.HasPrefix(path, "repos/acme/widget/pulls/") && strings.HasSuffix(path, "/commits"):
			return []byte(`[[{"sha":"` + head + `"}]]`), nil
		case strings.Contains(path, "check-runs"):
			return emptyChecks, nil
		case strings.Contains(path, "/protection") || path == "repos/acme/widget/rulesets":
			return nil, &CommandError{Name: "gh", Stderr: []byte("HTTP 404")}
		case strings.Contains(path, "/status") && !strings.Contains(path, "statuses"):
			return []byte(`{"state":"success","statuses":[],"sha":"` + head + `"}`), nil
		default:
			return emptySlurp, nil
		}
	}
}

func localRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	if err := gitAt(dir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "config", "user.email", "test@example.test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "add", "README"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "--no-gpg-sign", "-m", "base"); err != nil {
		t.Fatal(err)
	}
	base, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "add", "README"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "--no-gpg-sign", "-m", "head"); err != nil {
		t.Fatal(err)
	}
	head, err = gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, base, head
}

func gitAt(dir string, args ...string) error {
	_, err := gitOutput(dir, args...)
	return err
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=maintenance.auto",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.test",
		"GIT_AUTHOR_DATE=2026-01-15T12:00:00Z",
		"GIT_COMMITTER_DATE=2026-01-15T12:00:00Z",
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func writeTar(t *testing.T, path string, header tar.Header, body []byte) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}
