package prepare

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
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
	for _, valid := range []string{"acme/_tools", "acme/.dotfiles", "acme/my.repo_1-2", strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100)} {
		if _, _, err := ParseRepository(valid); err != nil {
			t.Fatalf("ParseRepository(%q) rejected valid repository: %v", valid, err)
		}
	}
	for _, invalid := range []string{"acme/.", "acme/..", "acme/..git", "acme/...git", "acme/-repo", "-acme/repo", "my_org/repo", "my.org/repo", ".github/repo", strings.Repeat("o", 40) + "/repo", "acme/" + strings.Repeat("r", 101)} {
		if _, _, err := ParseRepository(invalid); err == nil {
			t.Fatalf("ParseRepository(%q) accepted invalid repository", invalid)
		}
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
		SelectedReviewers: []string{"codex"},
		PreparedAt:        "2026-09-04T00:00:00Z",
		Artifacts: []Artifact{
			{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: strings.Repeat("a", 64)},
			{Path: "diff.patch", SizeBytes: 1, SHA256: strings.Repeat("b", 64)},
		},
	}
	if err := ValidateStandaloneManifest(ok); err != nil {
		t.Fatal(err)
	}
	withArtifacts := func(arts ...Artifact) Manifest { m := ok; m.Artifacts = arts; return m }
	cases := []struct {
		m    Manifest
		want string
	}{
		{func() Manifest { m := ok; m.BaseCommit = strings.Repeat("A", 40); return m }(), "run manifest commits are invalid"},
		{func() Manifest { m := ok; m.PreparedAt = "yesterday"; return m }(), "run manifest timestamp is invalid"},
		{func() Manifest { m := ok; m.Repository.Owner = "../acme"; return m }(), "run manifest repository is invalid"},
		{withArtifacts(ok.Artifacts[0], ok.Artifacts[1], Artifact{Path: "../secret", SizeBytes: 1, SHA256: strings.Repeat("d", 64)}), "run manifest artifact path is invalid"},
		{withArtifacts(ok.Artifacts[0], ok.Artifacts[1], ok.Artifacts[0]), "run manifest lists duplicate artifact paths"},
		{withArtifacts(ok.Artifacts[0]), "run manifest is missing required input diff.patch"},
		{func() Manifest { m := ok; m.HeadCommit = "not-a-commit"; return m }(), "run manifest commits are invalid"},
		{withArtifacts(Artifact{Path: "checkout.tar.gz", SizeBytes: -1, SHA256: strings.Repeat("a", 64)}, ok.Artifacts[1]), "run manifest artifact metadata is invalid"},
		{withArtifacts(Artifact{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: strings.Repeat("A", 64)}, ok.Artifacts[1]), "run manifest artifact metadata is invalid"},
		{func() Manifest { m := ok; m.Repository.Name = ""; return m }(), "run manifest repository is invalid"},
		{func() Manifest { m := ok; m.Settings = &reviewsettings.Snapshot{RepositoryID: 0}; return m }(), "run settings are invalid: invalid settings snapshot identity"},
	}
	for i, tc := range cases {
		// Each rejection names its specific check, so a stage reports it
		// instead of the generic step-failed message.
		if err := ValidateStandaloneManifest(tc.m); err == nil || failure.Message(err) != tc.want || err.Error() != tc.want {
			t.Fatalf("case %d: err=%v want %q", i, err, tc.want)
		}
	}
}

func TestPrepareExactCheckoutAndForkPullRef(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	origin, base, head := localRepo(t)
	if err := gitAt(origin, "update-ref", "refs/pull/7/head", head); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	req := Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  7,
		ReviewerIDs: []string{"codex"},
		RunID:       "abcdefghijklmnop",
		WorkDir:     work,
	}
	result, err := Prepare(telemetry.Local(context.Background(), "prepare", req.RunID), req, Deps{
		Run:       githubStub(t, base, head),
		Now:       func() time.Time { return time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC) },
		RemoteURL: func(string, string) string { return origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), `"msg":"stage_timing"`) {
		t.Fatal(logs.String())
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
	if _, err := os.Stat(filepath.Join(work, "context", "README.md")); !os.IsNotExist(err) {
		t.Fatalf("reviewer README must not be generated: %v", err)
	}
	for _, art := range result.Manifest.Artifacts {
		if art.Path == "context/README.md" {
			t.Fatal("manifest advertises removed reviewer README")
		}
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
		Owner: "acme", Name: "widget", PullNumber: 7, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work,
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

func TestPrepareRejectsMismatchedAdmissionRepositoryBeforeClone(t *testing.T) {
	_, base, head := localRepo(t)
	work := t.TempDir()
	_, err := Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", RepositoryID: 99, PullNumber: 1,
		ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work,
		Admission: &reviewprogress.Admission{Head: head, Base: base},
	}, Deps{Run: githubStub(t, base, head)})
	if err == nil || reviewer.FailureMessage(err) != "preparation repository differs from admission" {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "checkout")); !os.IsNotExist(err) {
		t.Fatal("mismatched admission cloned the head")
	}
}

func TestPrepareRejectsMismatchedSettingsBeforeClone(t *testing.T) {
	_, base, head := localRepo(t)
	work := t.TempDir()
	snapshot, err := reviewsettings.Empty().Resolve(99)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Prepare(context.Background(), Request{Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work, Settings: &snapshot}, Deps{
		Run: githubStub(t, base, head),
	})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "checkout")); !os.IsNotExist(err) {
		t.Fatal("invalid settings cloned the head")
	}
}

func TestPrepareFailsOnSubmodule(t *testing.T) {
	origin, _, base := localRepo(t)
	mustGit(t, origin, "update-index", "--add", "--cacheinfo", "160000,"+base+",vendor/lib")
	mustGit(t, origin, "commit", "-m", "submodule")
	head := mustGit(t, origin, "rev-parse", "HEAD")
	mustGit(t, origin, "update-ref", "refs/pull/1/head", head)
	if _, err := prepareAt(t, origin, base, head, ""); err == nil || reviewer.FailureMessage(err) != "git submodules are not supported" {
		t.Fatalf("err=%v", err)
	}
}

func TestPrepareLFSChangesInReviewRange(t *testing.T) {
	origin, _, _ := localRepo(t)
	commit := func(files map[string]string) string {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(origin, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustGit(t, origin, "add", "-A")
		mustGit(t, origin, "commit", "-m", "change")
		return mustGit(t, origin, "rev-parse", "HEAD")
	}
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 12\n"
	base := commit(map[string]string{
		".gitattributes": "*.wav filter=lfs diff=lfs merge=lfs binary\n",
		"keep.wav":       pointer, "edit.wav": pointer, "gone.wav": pointer, "inlined.wav": pointer,
	})
	config := commit(map[string]string{"app.conf": "a=1\n"})
	mustGit(t, origin, "rm", "gone.wav")
	assets := commit(map[string]string{
		"edit.wav": strings.ReplaceAll(pointer, strings.Repeat("a", 64), strings.Repeat("b", 64)), "inlined.wav": "RIFF", "new\n1.wav": pointer,
		"crlf.wav":     strings.ReplaceAll(pointer, "\n", "\r\n"),
		"hawser.wav":   strings.Replace(pointer, "git-lfs", "hawser", 1),
		"media.wav":    strings.TrimSpace(strings.Replace(pointer, "https://git-lfs.github.com/spec/v1", "http://git-media.io/v/2", 1)),
		"ext.wav":      strings.Replace(pointer, "oid", "ext-0-example sha256:"+strings.Repeat("8", 64)+"\noid", 1),
		"song\xfe.wav": pointer, "song\xff.wav": pointer,
		"toobig.wav": strings.Replace(pointer, "size 12", "size 9223372036854775808", 1),
		"guide.md":   "Example pointer:\n" + pointer, "large.txt": pointer + strings.Repeat("x", 2048),
	})
	followup := commit(map[string]string{"app.conf": "a=2\n"})
	mustGit(t, origin, "checkout", "--detach", base)
	advanced := commit(map[string]string{"keep.wav": "changed on base only"})
	changed := []string{`"crlf.wav"`, `"edit.wav"`, `"ext.wav"`, `"gone.wav"`, `"hawser.wav"`, `"inlined.wav"`, `"media.wav"`, `"new\n1.wav"`, `"song\xfe.wav"`, `"song\xff.wav"`}
	check := func(base, head, checkpoint string, want []string) {
		t.Helper()
		result, err := prepareAt(t, origin, base, head, checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		var stored Manifest
		if err := json.Unmarshal(result.ManifestBytes, &stored); err != nil {
			t.Fatal(err)
		}
		if got := stored.ChangedLFSPaths; !slices.Equal(got, want) {
			t.Fatalf("changed LFS paths %q, want %q", got, want)
		}
		if kept, err := os.ReadFile(filepath.Join(result.CheckoutDir, "keep.wav")); err != nil || string(kept) != pointer {
			t.Fatalf("pointer missing from snapshot: %q %v", kept, err)
		}
	}
	check(base, config, "", nil)
	check(advanced, config, "", nil)
	check(base, followup, "", changed)
	check(base, assets, config, changed)
	check(base, followup, assets, nil)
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
	if err := PackCheckoutContext(t.Context(), root, archive); err != nil {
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
	if err := PackCheckoutContext(t.Context(), bad, filepath.Join(t.TempDir(), "bad.tar.gz")); err == nil ||
		failure.Message(err) != "checkout archive contained an unsafe link" ||
		reviewer.FailureMessage(err) != "checkout archive contained an unsafe link" ||
		err.Error() != "checkout archive contained an unsafe link" {
		t.Fatalf("unsafe link rejection lost its actionable diagnostic: %v", err)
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

func TestChangedLFSPathsReadsMoreThanOneCommandCanReturn(t *testing.T) {
	dir, _, head := localRepo(t)
	var files bytes.Buffer
	files.WriteString("commit refs/heads/many\ncommitter T <t@example.test> 0 +0000\ndata 0\n")
	for i := range 33500 {
		fmt.Fprintf(&files, "M 100644 inline %d/%d.txt\ndata 1020\n%01020d\n", i%200, i, i)
	}
	deps := Deps{}.defaults()
	if _, err := deps.Run(t.Context(), "git", []string{"fast-import", "--quiet"}, RunOpts{Dir: dir, Env: gitEnv(), Stdin: files.Bytes()}); err != nil {
		t.Fatal(err)
	}
	if paths, err := changedLFSPaths(t.Context(), deps, dir, head, "many"); err != nil || len(paths) != 0 {
		t.Fatalf("paths=%q err=%v", paths, err)
	}
}

func TestChangedLFSPathsFailsOnMissingBlob(t *testing.T) {
	dir, _, head := localRepo(t)
	// git cat-file --batch-check exits successfully even for a missing object.
	mustGit(t, dir, "update-index", "--add", "--info-only", "--cacheinfo", "100644,"+strings.Repeat("a", 40)+",missing.wav")
	tree := mustGit(t, dir, "write-tree", "--missing-ok")
	if _, err := changedLFSPaths(t.Context(), Deps{}.defaults(), dir, head, tree); failure.Message(err) != "changed Git LFS pointers could not be inspected" {
		t.Fatalf("err=%v", err)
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

func TestManifestOmitsSelfAndIsDeterministic(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "diff.patch"), []byte("diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "checkout.tar.gz"), []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Unrelated scratch files must not enter the immutable product handoff.
	if err := os.WriteFile(filepath.Join(work, "unrelated.json"), []byte("not an input"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := Request{WorkDir: work, RunID: "abcdefghijklmnop", PullNumber: 3, ReviewerIDs: []string{"codex", "grok"}}
	resolved := &resolvedPR{Owner: "acme", Name: "widget", RepositoryID: 9, BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBase: strings.Repeat("a", 40)}
	snapshot, err := reviewsettings.Empty().Resolve(9)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Settings.Normalize = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "separate-synthesis", Reasoning: "high"}}
	req.Settings = &snapshot
	paths := slices.Repeat([]string{strings.Repeat("a", 206) + ".wav"}, 5000)
	first, raw1, err := buildManifest(req, resolved, time.Date(2026, 9, 4, 1, 0, 0, 0, time.UTC), paths)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Manifest
	if err := json.Unmarshal(raw1, &decoded); err != nil {
		t.Fatal(err)
	}
	if listed := len(decoded.ChangedLFSPaths); len(raw1) > artifacts.MaxManifestBytes || listed == 0 || listed+decoded.ChangedLFSOmitted != len(paths) {
		t.Fatalf("manifest of %d bytes accounts for %d+%d LFS paths", len(raw1), listed, decoded.ChangedLFSOmitted)
	}
	if decoded.Settings == nil || decoded.Settings.RepositoryID != 9 || decoded.Settings.Settings.Normalize.Model != "separate-synthesis" {
		t.Fatal("settings missing from serialized run manifest")
	}
	bad := decoded
	bad.Repository.ID = 10
	if err := validateSettings(bad); err == nil {
		t.Fatal("settings identity mismatch accepted")
	}
	disabled := snapshot.Settings.Instances[providerIndex("codex")].Reviewer
	disabled.Enabled = false
	snapshot.Settings.Instances[providerIndex("codex")].Reviewer = disabled
	if _, _, err := buildManifest(req, resolved, time.Now(), paths); err == nil {
		t.Fatal("disabled provider accepted by preparation")
	}
	disabled.Enabled = true
	snapshot.Settings.Instances[providerIndex("codex")].Reviewer = disabled
	second, raw2, err := buildManifest(req, resolved, time.Date(2026, 9, 4, 1, 0, 0, 0, time.UTC), paths)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("manifest encoding is not deterministic")
	}
	if first.SchemaVersion != RunManifestSchema || len(second.Artifacts) != 2 {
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

func prepareAt(t *testing.T, origin, base, head, checkpoint string) (Result, error) {
	t.Helper()
	var admission *reviewprogress.Admission
	if checkpoint != "" {
		admission = &reviewprogress.Admission{RunID: "abcdefghijklmnop", Ordinal: 2, Head: head, Base: base,
			Checkpoint: &reviewprogress.Checkpoint{Head: checkpoint, Base: base}}
	}
	work := t.TempDir()
	return Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: work, Admission: admission,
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
		"number": 1,

		"title": "change",
		"body":  "fixes #2",
		"base":  map[string]any{"sha": base, "ref": "main"},
		"head":  map[string]any{"sha": head, "ref": "feature"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name == "git" {
			return hostRunner(ctx, name, args, opts)
		}
		path := args[len(args)-1]
		path, _, _ = strings.Cut(path, "?")
		switch {
		case path == "repos/acme/widget":
			return repo, nil
		case strings.HasPrefix(path, "repos/acme/widget/pulls/") && strings.Count(path, "/") == 4:
			return pull, nil
		default:
			return nil, fmt.Errorf("unexpected GitHub request: %s", path)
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

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOutput(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return out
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

func TestPrepareInvalidPullResponseLogCarriesRunCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "prepare"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	_, _, head := localRepo(t)
	stub := githubStub(t, head, head) // base == head is an unusable pull response
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop")
	_, err := Prepare(ctx, Request{
		Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: t.TempDir(),
	}, Deps{Run: stub})
	if err == nil {
		t.Fatal("unusable pull response was accepted")
	}
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil || record["msg"] != "github_invalid_response" {
			continue
		}
		found = true
		if record["level"] != "WARN" || record["run_id"] != "abcdefghijklmnop" || record["component"] != "prepare" || record["endpoint"] != "repos/acme/widget/pulls/1" {
			t.Fatalf("record=%v", record)
		}
	}
	if !found {
		t.Fatalf("no github_invalid_response record: %s", logs.String())
	}
}

// A rejected GitHub read reports which resource failed, while the allowlisted
// request diagnostics stay reachable for logging.
func TestPrepareGitHubRejectionsNameTheResource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		repoStatus int
		pullStatus int
		want       string
	}{
		{name: "missing repository", repoStatus: 404, want: "GitHub repository acme/widget was not found"},
		{name: "missing pull request", repoStatus: 200, pullStatus: 404, want: "GitHub pull request acme/widget#1 was not found"},
		{name: "unauthenticated", repoStatus: 401, want: "GitHub authentication is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(_ context.Context, name string, args []string, _ RunOpts) ([]byte, error) {
				path := args[len(args)-1]
				status := tc.repoStatus
				if strings.Contains(path, "/pulls/") {
					status = tc.pullStatus
				}
				if status == 200 {
					return []byte(`{"id":1,"full_name":"acme/widget"}`), nil
				}
				return []byte(fmt.Sprintf("HTTP/2.0 %d Error\r\n\r\n{\"message\":\"PRIVATE body\"}", status)), &githubcli.CommandError{Name: "gh", ExitCode: 1}
			}
			_, err := Prepare(context.Background(), Request{
				Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: t.TempDir(),
			}, Deps{Run: run})
			var request *githubcli.RequestError
			if !strings.HasPrefix(reviewer.FailureMessage(err), tc.want+": GitHub GET repos/acme/widget") || !errors.As(err, &request) || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestPrepareCapturesAuthorInResultWithoutChangingManifest(t *testing.T) {
	origin, base, head := localRepo(t)
	if err := gitAt(origin, "update-ref", "refs/pull/7/head", head); err != nil {
		t.Fatal(err)
	}
	repoJSON, _ := json.Marshal(map[string]any{"id": 1, "full_name": "acme/widget", "default_branch": "main"})
	pullJSON, _ := json.Marshal(map[string]any{
		"number": 7,
		"title":  "bump deps",
		"base":   map[string]any{"sha": base, "ref": "main"},
		"head":   map[string]any{"sha": head, "ref": "dependabot/go"},
		"user":   map[string]any{"id": 49699333, "login": "dependabot[bot]", "type": "Bot"},
	})
	run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name == "git" {
			return hostRunner(ctx, name, args, opts)
		}
		path, _, _ := strings.Cut(args[len(args)-1], "?")
		if path == "repos/acme/widget" {
			return repoJSON, nil
		}
		return pullJSON, nil
	}
	result, err := Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", PullNumber: 7, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: t.TempDir(),
	}, Deps{
		Run:       run,
		Now:       func() time.Time { return time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC) },
		RemoteURL: func(string, string) string { return origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	want := PullAuthor{ID: 49699333, Login: "dependabot[bot]", Type: "Bot"}
	if result.Author == nil || *result.Author != want {
		t.Fatalf("result.Author = %+v, want %+v", result.Author, want)
	}
	if strings.Contains(string(result.ManifestBytes), "dependabot") || strings.Contains(string(result.ManifestBytes), `"author"`) {
		t.Fatalf("run-manifest.json must not include PR author identity: %s", string(result.ManifestBytes))
	}

	// Out-of-bounds author ID in pull JSON must fail resolvePullRequest.
	badPull, _ := json.Marshal(map[string]any{
		"number": 7,
		"base":   map[string]any{"sha": base},
		"head":   map[string]any{"sha": head},
		"user":   map[string]any{"id": 9007199254740992, "login": "bad", "type": "User"},
	})
	if _, err := Prepare(context.Background(), Request{
		Owner: "acme", Name: "widget", PullNumber: 7, ReviewerIDs: []string{"codex"}, RunID: "abcdefghijklmnop", WorkDir: t.TempDir(),
	}, Deps{
		Run: func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
			if name == "git" {
				return hostRunner(ctx, name, args, opts)
			}
			if path, _, _ := strings.Cut(args[len(args)-1], "?"); path == "repos/acme/widget" {
				return repoJSON, nil
			}
			return badPull, nil
		},
		RemoteURL: func(string, string) string { return origin },
	}); err == nil {
		t.Fatal("accepted out-of-range author ID")
	}
}
