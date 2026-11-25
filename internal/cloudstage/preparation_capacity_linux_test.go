package cloudstage

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// Run with the packaged Git and a private 16 MiB scratch tmpfs.
func TestPackagedPinnedFetchCapacityAllowsOnlyUncommittedFallback(t *testing.T) {
	if os.Getenv("MAR_PREPARE_CAPACITY_TEST") != "1" {
		t.Skip("requires trusted image and private bounded scratch")
	}
	for _, mode := range []string{"loose", "pack-cleanup", "archive"} {
		t.Run(mode, func(t *testing.T) { packagedCapacity(t, mode) })
	}
}

func packagedCapacity(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer os.RemoveAll("/scratch/prepare")
	origin := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = origin
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--initial-branch=main")
	large := make([]byte, 24<<20)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "large.bin"), large, 0600); err != nil {
		t.Fatal(err)
	}
	// Keep the large object in the pinned checkout and fetch, with a small
	// review diff that stays within the normal Prepare limit.
	git("add", "large.bin")
	git("commit", "--quiet", "--no-gpg-sign", "-m", "base")
	base := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(origin, "README"), []byte("fixture change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "README")
	git("commit", "--quiet", "--no-gpg-sign", "-m", "head")
	head := git("rev-parse", "HEAD")
	git("update-ref", "refs/pull/3/head", head)
	if mode == "archive" {
		archive := "/scratch/checkout.tar.gz"
		defer os.Remove(archive)
		err := prepare.PackCheckout(origin, archive)
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatal("real archive did not exhaust scratch", err)
		}
		store := &probingStore{memStore: &memStore{objects: map[string][]byte{}}}
		var capacity *PrepareCapacity
		if !errors.As(preparationCapacity(ctx, Host{CapacityCheck: IsStorageExhausted}, store, PrepareRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket"}, "/scratch", err), &capacity) {
			t.Fatal("archive capacity lost fallback")
		}
		return
	}
	req := admissionRequest()
	// Reclaim a real block before forwarding Git stderr. The exact remaining
	// block count varies with Git and tmpfs; kernel ENOSPC remains the proof.
	// The pack-cleanup case additionally reclaims the entire object database
	// before the stage classifies the original failure.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	reserve := "/scratch/.capacity-reclaimed"
	if err := os.WriteFile(reserve, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(reserve) })
	diagnostic := filepath.Join(bin, "git.stderr")
	script := "#!/bin/sh\n" + quote(realGit) + " \"$@\" 2>" + quote(diagnostic) + "\nstatus=$?\nif [ \"$status\" -ne 0 ]; then rm -f " + quote(reserve) + "; fi\ncat " + quote(diagnostic) + " >&2\nexit \"$status\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	handoff := AdmissionHandoff{Schema: "admission.v1", InputSHA256: admissionInputHash(req), RepositoryID: 42, Admission: reviewprogress.Admission{RunID: req.RunID, Ordinal: 1, Head: head, Base: base}}
	encoded, _ := json.Marshal(handoff)
	size, sum := artifacts.HashBytes(encoded)
	req.Admission = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	raw, _ := json.Marshal(req)
	store := &probingStore{memStore: &memStore{objects: map[string][]byte{artifacts.RunPrefix(req.RunID) + "/" + AdmissionPath: encoded}}}
	fetches := 0
	capacityProof := false
	runner := func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		if name == "git" {
			fetch := false
			for i, arg := range args {
				if arg == "fetch" {
					fetches++
					fetch = true
					if mode == "pack-cleanup" {
						args = append(append(append([]string{}, args[:i+1]...), "--keep"), args[i+1:]...)
					}
					break
				}
			}
			out, err := githubcli.Run(ctx, name, args, opts)
			if fetch && err != nil {
				var stat syscall.Statfs_t
				if e := syscall.Statfs(opts.Dir, &stat); e != nil {
					t.Fatal(e)
				}
				t.Logf("actual Git %s failure: Bavail=%d blocksize=%d errno=%v", mode, stat.Bavail, stat.Bsize, errors.Is(err, syscall.ENOSPC))
				if errors.Is(err, syscall.ENOSPC) {
					capacityProof = true
				}
				_, ordinary := githubcli.Run(ctx, "git", []string{"mar-no-such-command"}, opts)
				if ordinary == nil || IsStorageExhausted(opts.Dir, ordinary) {
					t.Fatal("ordinary Git failure misclassified on nearly full scratch", ordinary)
				}
				if mode == "pack-cleanup" {
					// Reclaim partial objects before Prepare's postcommand check.
					objects := filepath.Join(opts.Dir, ".git", "objects")
					if e := os.RemoveAll(objects); e != nil {
						t.Fatal(e)
					}
					if e := os.MkdirAll(objects, 0700); e != nil {
						t.Fatal(e)
					}
					if e := syscall.Statfs(opts.Dir, &stat); e != nil || stat.Bavail == 0 {
						t.Fatal("cleanup did not reclaim capacity")
					}
				}
			}
			return out, err
		}
		endpoint := args[len(args)-1]
		if endpoint == "repos/acme/widget" {
			return []byte(`{"id":42,"full_name":"acme/widget"}`), nil
		}
		if endpoint == "repos/acme/widget/pulls/3" {
			return json.Marshal(map[string]any{"base": map[string]string{"sha": base}, "head": map[string]string{"sha": head}})
		}
		t.Fatalf("unexpected GitHub boundary: %s", endpoint)
		return nil, nil
	}
	out, err := Prepare(ctx, raw, Host{Store: store, PrepareRoot: "/scratch", CapacityCheck: IsStorageExhausted, Mint: mintedToken, TokenRunner: func(string) prepare.Runner { return runner }, Prepare: func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
		deps.RemoteURL = func(string, string) string { return origin }
		return prepare.Prepare(ctx, r, deps)
	}})
	var capacity *PrepareCapacity
	if !errors.As(err, &capacity) || out.Phase != "prepare_snapshot" || fetches == 0 || !capacityProof {
		t.Fatalf("real fetch must classify precommit capacity: %+v %v fetches=%d", out, err, fetches)
	}
	commits, partials, _ := preparationKeys(req.RunID)
	keys := append(commits, partials...)
	for _, name := range keys {
		if _, ok := store.objects[name]; ok {
			t.Fatalf("capacity fallback published %s", name)
		}
	}
	// Re-run the existing production preparer on larger scratch with the same
	// admission/run identity and original deadline, as the ECS fallback does.
	larger := t.TempDir()
	out, err = Prepare(ctx, raw, Host{Store: store, PrepareRoot: larger, Mint: mintedToken,
		TokenRunner: func(string) prepare.Runner { return runner }, Prepare: func(ctx context.Context, r prepare.Request, deps prepare.Deps) (prepare.Result, error) {
			deps.RemoteURL = func(string, string) string { return origin }
			return prepare.Prepare(ctx, r, deps)
		}})
	if err != nil || out.Classification != "success" {
		t.Fatalf("larger scratch fallback failed: %+v %v", out, err)
	}
	if _, ok := store.objects[artifacts.RunPrefix(req.RunID)+"/"+artifacts.PrepareResultPath]; !ok {
		t.Fatal("larger fallback failed to commit same run")
	}
}
