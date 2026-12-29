package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// Run in a disposable root container with private /work and /var/lib/mar,
// the native-container marker, Git, Bash and loopback networking only.
func TestCloudStageDeadlineReserve(t *testing.T) {
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("requires an isolated root container")
	}
	for _, dir := range []string{"/work", "/var/lib/mar"} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("test requires an empty private mount at %s: %v", dir, err)
		}
		writeReserveFixture(t, filepath.Join(dir, ".deadline-test"), "", 0o600)
	}
	for _, scenario := range []string{"execution", "completion", "late", "native", "hung"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCloudStageDeadlineReserveChild$")
			cmd.Env = append(os.Environ(), "MAR_DEADLINE_RESERVE_TEST="+scenario)
			output, err := cmd.CombinedOutput()
			if scenario != "hung" {
				if err != nil {
					t.Fatalf("stage subprocess: %v\n%s", err, output)
				}
				return
			}
			var exit *exec.ExitError
			_, tail, found := strings.Cut(string(output), "hard deadline ")
			deadline, parseErr := time.Parse(time.RFC3339Nano, strings.SplitN(tail, "\n", 2)[0])
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || !found || parseErr != nil ||
				time.Now().Before(deadline) || time.Since(deadline) > 3*time.Second ||
				!bytes.Contains(output, []byte("diagnostic follower blocked\n")) || bytes.Contains(output, []byte("stage returned:")) {
				t.Fatalf("hard exit did not end the blocked diagnostic join at %s: %v\n%s", deadline, err, output)
			}
		})
	}
}

const (
	reserveRun     = "abcdefghijklmnop"
	reserveBucket  = "mar-deadline-test"
	reserveAttempt = "codexattempt0001"
	reserveNorm    = "normalattempt001"
	reserveOutput  = "pre-cutoff agent output"
)

func TestCloudStageDeadlineReserveChild(t *testing.T) {
	scenario := os.Getenv("MAR_DEADLINE_RESERVE_TEST")
	if scenario == "" {
		return
	}
	marker, err := os.Stat("/opt/mar/native-container")
	initMarker, initErr := os.Stat("/proc/1/root/opt/mar/native-container")
	if os.Geteuid() != 0 || err != nil || initErr != nil || !os.SameFile(marker, initMarker) {
		t.Fatal("test requires the isolated native container")
	}
	for _, dir := range []string{"/work", "/var/lib/mar"} {
		if _, err := os.Stat(filepath.Join(dir, ".deadline-test")); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			switch entry.Name() {
			case ".deadline-test":
			case "input", "checkout", "output", "extraction", "runtime", "observe", "native", "hang", "auth":
				if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("unexpected data in test mount %s", dir)
			}
		}
	}
	for _, pair := range [][2]string{
		{"AWS_REGION", "us-east-1"}, {"AWS_ACCESS_KEY_ID", "test"}, {"AWS_SECRET_ACCESS_KEY", "test"},
		{"AWS_SESSION_TOKEN", ""}, {"AWS_EC2_METADATA_DISABLED", "true"}, {"ECS_CONTAINER_METADATA_URI_V4", ""},
		{"MAR_LIFECYCLE_TABLE", ""}, {"MAR_EXECUTION_DEADLINE", ""}, {"MAR_STAGE_AGENT", ""},
		{"REVIEWER_BINARY", "/work/native"},
	} {
		t.Setenv(pair[0], pair[1])
	}
	if err := os.Mkdir("/work/observe", 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("/work/observe", 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("/var/lib/mar/auth", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown("/var/lib/mar/auth", reviewer.NativeUID, reviewer.NativeUID); err != nil {
		t.Fatal(err)
	}
	auth := "/var/lib/mar/auth/auth.json"
	writeReserveFixture(t, auth, `{"fixture":"offline"}`, 0o600)
	if err := os.Chown(auth, reviewer.NativeUID, reviewer.NativeUID); err != nil {
		t.Fatal(err)
	}
	writeReserveFixture(t, "/work/native", reserveNative, 0o755)
	if scenario == "hung" {
		writeReserveFixture(t, "/work/hang", "", 0o600)
	}

	mode := "review"
	if scenario == "completion" {
		mode = "extract"
	}
	storeDir := t.TempDir()
	ran := make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/2015-03-31/functions/reserve-test/invocations" {
			var call ecscompletion.Request
			if json.NewDecoder(r.Body).Decode(&call) != nil || !call.NativeTerminated || !artifacts.ValidSHA256(call.ResultSHA256) {
				http.Error(w, "invalid completion", http.StatusBadRequest)
				return
			}
			ran <- time.Now()
			_ = json.NewEncoder(w).Encode(ecscompletion.Result{TaskARN: call.TaskARN, Stage: mode, ResultSHA256: call.ResultSHA256})
			return
		}
		serveReserveObjects(w, r, storeDir)
	}))
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)
	t.Setenv("AWS_ENDPOINT_URL_LAMBDA", server.URL)
	store, _, err := artifacts.LoadDefault(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	review := cloudstage.ReviewRequest{RunID: reserveRun, Bucket: reserveBucket, Provider: "codex", ProviderAttemptID: reserveAttempt}
	seedReserveRun(t, store, review)
	resultPath := manifests.ReviewResultPath(review.Provider, review.Provider, reserveAttempt)
	var request any = review
	if mode == "extract" {
		review.Fixture = true
		if _, err := cloudstage.Review(t.Context(), reserveJSON(t, review), cloudstage.Host{Store: store}); err != nil {
			t.Fatal(err)
		}
		request = cloudstage.NormalizeRequest{RunID: reserveRun, Bucket: reserveBucket, Provider: review.Provider, ProviderAttemptID: reserveAttempt, ConsolidationAttemptID: reserveNorm}
		resultPath = manifests.NormalizeResultPath(review.Provider, reserveNorm)
	}

	var logs bytes.Buffer
	out, err := os.CreateTemp(t.TempDir(), "outcome")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	old, oldLog := os.Stdout, slog.Default()
	os.Stdout = out
	defer func() { os.Stdout = old; slog.SetDefault(oldLog) }()
	slog.SetDefault(logctx.New(&logs, mode))
	t.Setenv(ecscompletion.TokenEnv, "OFFLINE_TEST_CAPABILITY")
	t.Setenv(ecscompletion.BrokerEnv, "reserve-test")
	t.Setenv(cloudstage.RequestEnv, string(reserveJSON(t, request)))
	// The cutoff names its stop where it is created, whichever deadline it precedes.
	reason := "deadline_reserve"
	now := time.Now()
	cutoff := now.Add(5 * time.Second)
	hard := cutoff.Add(reviewer.CompletionReserve)
	var completion time.Time
	switch scenario {
	case "execution":
		// Only the earlier execution deadline puts the cutoff here: one
		// computed from the ECS deadline alone falls after the hard deadline.
		t.Setenv("MAR_EXECUTION_DEADLINE", hard.Format(time.RFC3339Nano))
		completion = hard.Add(10 * time.Minute)
	case "late":
		hard = now.Add(15 * time.Second)
	case "native", "hung":
		run := cloudStages[mode]
		cloudStages[mode] = func(ctx context.Context, raw []byte, host cloudstage.Host) (cloudstage.Outcome, error) {
			if scenario == "hung" {
				// Compress the interval for this watchdog probe. The other
				// cases exercise Begin's production cutoff and full reserve.
				ctx = cloudstage.WithNativeDeadline(ctx, now.Add(5*time.Second))
				return run(ctx, raw, host)
			}
			work, cancel := context.WithDeadline(ctx, now.Add(3*time.Second))
			defer cancel()
			return run(logctx.WithDeadlineStopReason(work, ctx, "native_timeout"), raw, host)
		}
		if scenario == "native" {
			reason = "native_timeout"
			cutoff = now.Add(3 * time.Second)
		} else {
			hard = now.Add(12 * time.Second)
			fmt.Fprintln(os.Stderr, "hard deadline", hard.Format(time.RFC3339Nano))
			slog.SetDefault(logctx.New(hungFollowerLog{}, mode))
		}
	}
	if completion.IsZero() {
		completion = hard
	}
	t.Setenv(ecscompletion.DeadlineEnv, completion.Format(time.RFC3339Nano))
	code := runCloudStage([]string{mode}, &taskIdentity{read: func(context.Context) (string, error) {
		return "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef", nil
	}})
	if scenario == "hung" || code != 0 {
		t.Fatalf("stage returned: %d\n%s", code, &logs)
	}
	var callbackAt time.Time
	select {
	case callbackAt = <-ran:
		if !callbackAt.Before(hard) {
			t.Fatalf("completion arrived at %s, hard deadline %s", callbackAt, hard)
		}
	default:
		t.Fatal("completed command did not send the callback")
	}
	var outcome cloudstage.Outcome
	raw, err := os.ReadFile(out.Name())
	if err != nil || json.Unmarshal(raw, &outcome) != nil || outcome.Status != "recorded" || outcome.Classification != "timed_out" {
		t.Fatalf("timeout outcome: %s %v\n%s", raw, err, &logs)
	}
	if !bytes.Contains(logs.Bytes(), []byte(`"reason":"`+reason+`"`)) {
		t.Fatalf("no %s stop reason in logs\n%s", reason, &logs)
	}
	var committed struct {
		Classification string                     `json:"classification"`
		Evidence       reviewer.EvidenceReference `json:"execution_evidence"`
	}
	runDir := filepath.Join(storeDir, artifacts.RunPrefix(reserveRun))
	resultFile := filepath.Join(runDir, resultPath)
	raw, err = os.ReadFile(resultFile)
	if err != nil || json.Unmarshal(raw, &committed) != nil || committed.Classification != "timed_out" {
		t.Fatalf("timeout result was not committed: %s %v", raw, err)
	}
	assertReserveFileBefore(t, resultFile, callbackAt)
	// Every stage kind records the reserve timeout at its agent boundary; the
	// native timeout keeps its existing result.
	if reserved := outcome.Phase == "native_work" && outcome.Message == "the provider did not finish within the time allowed"; reserved != (reason == "deadline_reserve") {
		t.Fatalf("%s outcome: %+v", scenario, outcome)
	}
	if scenario == "late" {
		if _, err := os.Stat("/work/observe/started"); !os.IsNotExist(err) || committed.Evidence.Path != "" {
			t.Fatalf("native work started inside the reserve: %v %+v", err, committed.Evidence)
		}
		return
	}
	assertReserveFileBefore(t, "/work/observe/started", cutoff)
	assertReserveOutput(t, store, runDir, committed.Evidence, mode, callbackAt)
}

func seedReserveRun(t *testing.T, store artifacts.Store, review cloudstage.ReviewRequest) {
	t.Helper()
	work := t.TempDir()
	repo := filepath.Join(work, "git")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Fixture",
			"GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture",
			"GIT_COMMITTER_EMAIL=fixture@example.test",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	writeReserveFixture(t, filepath.Join(repo, "README"), "repo\n", 0o644)
	git("add", "README")
	git("commit", "--no-gpg-sign", "-m", "base")
	base := git("rev-parse", "HEAD")
	writeReserveFixture(t, filepath.Join(repo, "README"), "repo fixture\n", 0o644)
	git("commit", "--no-gpg-sign", "-am", "head")
	head := git("rev-parse", "HEAD")
	if err := prepare.PackCheckoutContext(t.Context(), repo, filepath.Join(work, "checkout.tar.gz")); err != nil {
		t.Fatal(err)
	}
	writeReserveFixture(t, filepath.Join(work, "diff.patch"), "diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+repo fixture\n", 0o600)
	var list []prepare.Artifact
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		size, sum, err := artifacts.HashRegularFile(filepath.Join(work, rel))
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, prepare.Artifact{Path: rel, SizeBytes: size, SHA256: sum})
	}
	manifest := prepare.Manifest{
		SelectedReviewers: cloudstage.SelectedReviewers([]cloudstage.ProviderWork{{Provider: review.Provider, ProviderAttemptID: review.ProviderAttemptID}}),
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             reserveRun,
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       1,
		BaseCommit:        base,
		HeadCommit:        head,
		MergeBaseCommit:   base,
		PreparedAt:        time.Now().UTC().Format(time.RFC3339),
		Artifacts:         list,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	size, sum := artifacts.HashBytes(raw)
	result := prepare.Result{Manifest: manifest, ManifestBytes: raw, ManifestSHA256: sum, ManifestSize: size}
	if err := stage.UploadRun(t.Context(), store, reserveBucket, result, work); err != nil {
		t.Fatal(err)
	}
}

func serveReserveObjects(w http.ResponseWriter, r *http.Request, dir string) {
	bucketPath := "/" + reserveBucket
	key, ok := strings.CutPrefix(r.URL.Path, bucketPath+"/")
	if !ok {
		if r.URL.Path != bucketPath {
			http.NotFound(w, r)
			return
		}
		key = ""
	}
	// The root confines every key to the store.
	root, err := os.OpenRoot(dir)
	if err != nil {
		http.Error(w, "open store", http.StatusInternalServerError)
		return
	}
	defer root.Close()
	switch r.Method {
	case http.MethodGet:
		if key == "" && r.URL.Query().Get("list-type") == "2" {
			serveReserveObjectList(w, root.FS(), r.URL.Query().Get("prefix"))
			return
		}
		http.ServeFileFS(w, r, root.FS(), key)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil || root.MkdirAll(filepath.Dir(key), 0o700) != nil {
			http.Error(w, "read upload", http.StatusInternalServerError)
			return
		}
		f, err := root.OpenFile(key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) {
			http.Error(w, "already exists", http.StatusPreconditionFailed)
			return
		}
		if err != nil {
			http.Error(w, "open upload", http.StatusInternalServerError)
			return
		}
		_, err = f.Write(body)
		if errors.Join(err, f.Close()) != nil {
			http.Error(w, "write upload", http.StatusInternalServerError)
		}
	default:
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
	}
}

func serveReserveObjectList(w http.ResponseWriter, store fs.FS, prefix string) {
	type object struct{ Key string }
	result := struct {
		XMLName  xml.Name `xml:"ListBucketResult"`
		Contents []object
	}{}
	// The caller probes with MaxKeys=1. WalkDir visits keys in lexical order.
	first := errors.New("first matching key")
	err := fs.WalkDir(store, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasPrefix(path, prefix) {
			result.Contents = []object{{Key: path}}
			return first
		}
		return nil
	})
	if err != nil && !errors.Is(err, first) {
		http.Error(w, "list objects", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(result)
}

func assertReserveOutput(t *testing.T, store artifacts.Store, runDir string, ref reviewer.EvidenceReference, mode string, callbackAt time.Time) {
	t.Helper()
	indexPath := filepath.Join(runDir, ref.Path)
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(raw)
	index, err := reviewer.DecodeEvidenceIndex(raw)
	if err != nil || ref.SHA256 != sum || ref.SizeBytes != size || index.Outcome != "timed_out" {
		t.Fatalf("terminal evidence was not readable: %v %+v", err, ref)
	}
	assertReserveFileBefore(t, indexPath, callbackAt)
	stream := "stdout"
	if mode == "extract" {
		stream = "dispatch-provider.stdout"
	}
	for _, chunk := range index.Chunks {
		if chunk.Stream != stream {
			continue
		}
		var body bytes.Buffer
		if err := store.GetVerified(t.Context(), reserveBucket, chunk.Key, &body, int64(chunk.Bytes), chunk.SHA256); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body.String(), reserveOutput) {
			relative := strings.TrimPrefix(chunk.Key, artifacts.RunPrefix(reserveRun)+"/")
			assertReserveFileBefore(t, filepath.Join(runDir, relative), callbackAt)
			return
		}
	}
	t.Fatalf("retained evidence did not contain the pre-cutoff output from %s", stream)
}

func assertReserveFileBefore(t *testing.T, path string, deadline time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.ModTime().After(deadline) {
		t.Fatalf("%s was not present before %s: %v, %v", path, deadline, info, err)
	}
}

func reserveJSON(t *testing.T, body any) []byte {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeReserveFixture(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

type hungFollowerLog struct{}

func (hungFollowerLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("native Codex session directory changed or could not be opened safely")) {
		fmt.Fprintln(os.Stderr, "diagnostic follower blocked")
		select {}
	}
	return os.Stderr.Write(p)
}

const reserveNative = `#!/bin/bash
set -eu
if [ "$1" = exec ]; then
    mkfifo "$HOME/review-wait"
    exec 3<>"$HOME/review-wait"
    trap 'if [ -f /work/hang ]; then ln -s /missing "$CODEX_HOME/sessions"; fi; exit 0' TERM
    printf '%s\n' '{"type":"fixture","message":"pre-cutoff agent output"}'
    touch /work/observe/started
    read -r -u 3
    exit
fi
id=01234567-0123-4123-8123-0123456789ab
dir=".agent-layer/state/runs/$id"
if [ "$1" = worker ]; then
    printf '%s\n' 'pre-cutoff agent output' >"$dir/provider.stdout"
    printf 'ready\n' >"$dir/ready"
    read -r <"$dir/stop"
    printf 'stopped\n' >"$dir/stopped"
    exit
fi
state=running
stopped=false
case "$2" in
    start)
        mkdir -p "$dir"
        touch "$dir/provider.stderr" "$dir/provider.events"
        mkfifo "$dir/ready" "$dir/stop" "$dir/stopped" "$dir/wait"
        printf '{"id":"%s","name":"fixture","mode":"fresh","state":"running","provider_launch_intent":true}\n' "$id" >"$dir/dispatch.json"
        "$0" worker </dev/null >/dev/null 2>&1 &
        read -r <"$dir/ready"
        touch /work/observe/started ;;
    wait)
        exec 3<>"$dir/wait"
        read -r -u 3 ;;
    inspect) ;;
    cancel)
        printf 'stop\n' >"$dir/stop"
        read -r <"$dir/stopped"
        state=cancelled
        stopped=true ;;
    *) exit 2 ;;
esac
printf '{"handle":"fixture","invocation_id":"%s","state":"%s","termination_confirmed":%s}\n' "$id" "$state" "$stopped"
`
