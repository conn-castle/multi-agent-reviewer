package containerrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Job is one provider container invocation.
type Job struct {
	CaptureInvocation    string
	ClaudeSetupTokenFile string
	Provider             string
	Name                 string
	Image                string
	Auth                 string
	SecretFile           string
	Checkout             string
	OutputDir            string
	OutputFile           string
	Base                 string
	Head                 string
	Model                string
	Reasoning            string
	ReviewIntensity      string
}

// FindingsAgentJob is one isolated findings-agent container invocation.
type FindingsAgentJob struct {
	CaptureInvocation    string
	ClaudeSetupTokenFile string
	Provider             string
	Name                 string
	Image                string
	Auth                 string
	InputDir             string
	SchemaDir            string
	OutputDir            string
	OutputFile           string
	InputFile            string
	SchemaFile           string
	Operation            string
	Model                string
	Reasoning            string
}

const (
	defaultStopGrace = 2 * time.Second
	// Let Review finish the private capture handoff before removing its container.
	reviewStopGrace       = reviewer.SealedCaptureDrainTimeout + reviewer.CapturePartPutMax + 10*time.Second
	providerImagePlatform = "linux/amd64"
	// CleanupTimeout bounds Docker stop/remove after a provider job ends.
	CleanupTimeout = 5 * time.Second
	// containerLogTailLines and containerLogMaxBytes bound the retained
	// container log captured after a nonzero exit.
	containerLogTailLines = "200"
	containerLogMaxBytes  = 256 << 10
)

// ExitError is a secret-safe nonzero container exit observed by Docker.
// OOMKilled is Docker's recorded out-of-memory kill for the container.
type ExitError struct {
	Code      int
	OOMKilled bool
}

func (e *ExitError) Error() string {
	if e == nil {
		return "provider container exited nonzero"
	}
	if e.OOMKilled {
		return fmt.Sprintf("provider container exited with code %d (out of memory)", e.Code)
	}
	return fmt.Sprintf("provider container exited with code %d", e.Code)
}

func (e *ExitError) AuthoredFailure() {}

// CleanupError reports that Docker did not confirm a container's removal.
// Reason is "present" (Docker still lists it) or "inspect_failed".
type CleanupError struct {
	Reason string
}

func (e *CleanupError) Error() string {
	return "container cleanup was not confirmed (" + e.Reason + ")"
}

func (e *CleanupError) AuthoredFailure() {}

func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = dockerClientEnv()
	return cmd
}

// cleanupContext bounds Docker cleanup after parent ends. It keeps parent's
// values, so cleanup records still carry the caller's logctx correlation
// (run_id, attempt IDs), but not its cancellation.
func cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), CleanupTimeout)
}

// BuildImages builds the selected provider images. A failed build's combined
// Docker output is retained in logDir/image-build-<provider>.log; the returned
// error names that file and never contains Docker's text. Failure records are
// logged with ctx, so they carry the caller's logctx correlation (run_id).
func BuildImages(ctx context.Context, repoRoot, logDir string, providers []string) error {
	for _, provider := range providers {
		image := ImageName(provider)
		native := slices.Contains(install.NativeTargets, provider)
		if native {
			image += "-base"
		}
		cmd := dockerCommand(ctx, "build",
			"--platform", providerImagePlatform,
			"--target", provider,
			"-t", image,
			"-f", filepath.Join(repoRoot, "docker", "Dockerfile"),
			repoRoot,
		)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			exit := dockerExitText(err)
			path := filepath.Join(logDir, "image-build-"+provider+".log")
			if writeErr := os.WriteFile(path, out, 0o600); writeErr != nil {
				slog.ErrorContext(ctx, "image_build_failed", "provider", provider, "docker_exit", dockerExitCode(err), "reason", "build_log_unwritable")
				return failure.Wrap(fmt.Sprintf("build %s image failed (%s); the build log could not be written", provider, exit), err)
			}
			slog.ErrorContext(ctx, "image_build_failed", "provider", provider, "docker_exit", dockerExitCode(err), "log_path", path)
			return failure.Wrap(fmt.Sprintf("build %s image failed (%s); see %s", provider, exit, path), err)
		}
		if native {
			identity, err := install.PrepareLocalNative(ctx, image, provider, ImageName(provider))
			if err != nil {
				slog.ErrorContext(ctx, "image_preparation_failed", "provider", provider, "reason", install.NativeFailureCode(err))
				return failure.Wrap("prepare "+provider+" review tool image failed ("+install.NativeFailureCode(err)+")", err)
			}
			raw, err := json.Marshal(identity)
			if err != nil {
				return err
			}
			if err = os.WriteFile(filepath.Join(logDir, "image-native-"+provider+".json"), append(raw, '\n'), 0600); err != nil {
				return failure.Wrap("prepared runtime identity could not be saved", err)
			}
		}
	}
	return nil
}

// dockerExitCode is the Docker CLI exit status, or -1 when the CLI did not run
// to completion (for example, the binary is missing).
func dockerExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func dockerExitText(err error) string {
	if code := dockerExitCode(err); code >= 0 {
		return fmt.Sprintf("docker exit %d", code)
	}
	return "docker could not run"
}

// Run starts and waits for one provider container.
func Run(ctx context.Context, job Job) ([]int, error) {
	grace := defaultStopGrace
	if job.CaptureInvocation != "" {
		grace = reviewStopGrace
	}
	if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != "" {
		if err := ValidateClaudeSetupTokenFile(job.ClaudeSetupTokenFile); err != nil {
			return nil, err
		}
		return runNamedContainer(ctx, job.Name, job.Provider, job.OutputDir, "provider container could not start", RunArgs(job), grace)
	}
	shared, err := sharedJobAuth(job.Provider, job.Auth)
	if err != nil {
		return nil, err
	}
	job.Auth = shared
	return runNamedContainer(ctx, job.Name, job.Provider, job.OutputDir, "provider container could not start", RunArgs(job), grace)
}

// RunNormalize starts and waits for one normalizer container.
func RunFindingsAgent(ctx context.Context, job FindingsAgentJob) ([]int, error) {
	if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != "" {
		if err := ValidateClaudeSetupTokenFile(job.ClaudeSetupTokenFile); err != nil {
			return nil, err
		}
		return runNamedContainer(ctx, job.Name, job.Provider, job.OutputDir, "normalizer container could not start", FindingsAgentArgs(job), defaultStopGrace)
	}
	shared, err := sharedJobAuth(job.Provider, job.Auth)
	if err != nil {
		return nil, err
	}
	job.Auth = shared
	return runNamedContainer(ctx, job.Name, job.Provider, job.OutputDir, "normalizer container could not start", FindingsAgentArgs(job), defaultStopGrace)
}

// ValidateClaudeSetupTokenFile checks the credential-file boundary before a
// local review or container launch; it never reads or exposes the token.
func ValidateClaudeSetupTokenFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || strings.ContainsAny(path, ":\n\r") {
		return reviewerClass(reviewer.AuthenticationRequired, reviewer.Claude, "auth-source", "Claude setup-token file must be a private regular file")
	}
	return nil
}

// sharedJobAuth imports credentials once into a dedicated product store. Never
// mount a developer home or copy stale credentials back after an invocation.
func sharedJobAuth(provider, durable string) (_ string, retErr error) {
	if strings.TrimSpace(durable) == "" {
		return "", reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription auth source is required")
	}
	shared := filepath.Join(filepath.Dir(durable), ".mar-auth", provider)
	if filepath.Base(filepath.Dir(durable)) == ".mar-auth" {
		shared = durable
	}
	require := provider == reviewer.Codex || provider == reviewer.Grok || provider == reviewer.Claude || provider == reviewer.Muse
	if info, err := os.Lstat(shared); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth store is not a real directory")
		}
		if require && !reviewer.HasRequiredCredentials(provider, shared) {
			return "", reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription authentication is required")
		}
		return shared, nil
	} else if !os.IsNotExist(err) {
		return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth store could not be accessed")
	}
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth parent could not be created")
	}
	dir, err := os.MkdirTemp(filepath.Dir(shared), ".initializing-")
	if err != nil {
		return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth store could not be initialized")
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			retErr = errors.Join(retErr, reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "temporary credential import could not be removed"))
		}
	}()
	if err := reviewer.ProjectCredentials(provider, durable, dir, require); err != nil {
		return "", err
	}
	// Even an initially empty Antigravity store is nonempty, making concurrent
	// directory rename publication exclusive instead of replacing another store.
	if err := os.WriteFile(filepath.Join(dir, ".initialized"), nil, 0o600); err != nil {
		return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth initialization marker could not be written")
	}
	if err := os.Rename(dir, shared); err != nil {
		if _, statErr := os.Stat(filepath.Join(shared, ".initialized")); statErr != nil {
			return "", reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "shared auth store could not be published")
		}
	}
	return shared, nil
}

func agentLayerTmp() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			scratch := filepath.Join(dir, ".agent-layer", "tmp")
			if err := os.MkdirAll(scratch, 0o700); err != nil {
				return "", err
			}
			return scratch, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("repository root could not be found")
		}
		dir = parent
	}
}

// runNamedContainer starts one detached container and waits for it. Every
// failure is classified and logged by reason; Docker's own output is never
// returned. After a nonzero exit, the container's tail log is retained next to
// outputDir (outside the container's mounts) before the container is removed.
// Every record is logged with ctx, so it carries the caller's logctx
// correlation (run_id, attempt_id or normalization_attempt_id).
func runNamedContainer(ctx context.Context, name, provider, outputDir, launchMessage string, args []string, stopGrace time.Duration) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start := dockerCommand(ctx, args...)
	out, err := start.CombinedOutput()
	if err != nil {
		cleanupCtx, cancelCleanup := cleanupContext(ctx)
		cleanupErr := cleanupContainer(cleanupCtx, name, provider, defaultStopGrace)
		cancelCleanup()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reason := launchReason(out, err)
		slog.ErrorContext(ctx, "container_launch_failed", "container", name, "provider", provider, "reason", reason, "docker_exit", dockerExitCode(err))
		launchErr := reviewerClass(reviewer.LaunchFailed, provider, "docker-run", launchMessage+" ("+reason+", "+dockerExitText(err)+")")
		return nil, withCleanup(launchErr, cleanupErr)
	}

	waitDone := make(chan error, 1)
	go func() {
		// Only stdout carries the exit code; Docker's text is never retained.
		waitOut, waitErr := dockerCommand(ctx, "wait", name).Output()
		if waitErr != nil {
			if ctx.Err() == nil {
				slog.ErrorContext(ctx, "container_wait_failed", "container", name, "provider", provider, "reason", "docker_wait_failed", "docker_exit", dockerExitCode(waitErr))
			}
			waitDone <- reviewerClass(reviewer.LaunchFailed, provider, "docker-wait", "docker wait failed ("+dockerExitText(waitErr)+")")
			return
		}
		code, convErr := strconv.Atoi(strings.TrimSpace(string(waitOut)))
		if convErr != nil {
			slog.ErrorContext(ctx, "container_wait_failed", "container", name, "provider", provider, "reason", "no_exit_code")
			waitDone <- reviewerClass(reviewer.LaunchFailed, provider, "docker-wait", "docker wait returned no exit code")
			return
		}
		if code != 0 {
			waitDone <- &ExitError{Code: code}
			return
		}
		waitDone <- nil
	}()

	stop := func(wait bool) []int {
		budget := CleanupTimeout + stopGrace - defaultStopGrace
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		observe, stopObserve := context.WithTimeout(cleanupCtx, 2*time.Second)
		pids := ContainerHostPIDs(observe, name)
		stopObserve()
		_ = cleanupContainer(cleanupCtx, name, provider, stopGrace)
		if wait {
			select {
			case <-waitDone:
			case <-cleanupCtx.Done():
			}
		}
		return pids
	}
	select {
	case err := <-waitDone:
		if ctx.Err() != nil {
			return stop(false), ctx.Err()
		}
		var exit *ExitError
		if errors.As(err, &exit) {
			recordContainerExit(ctx, name, provider, outputDir, exit)
		}
		cleanupCtx, cancelCleanup := cleanupContext(ctx)
		defer cancelCleanup()
		return nil, withCleanup(err, cleanupContainer(cleanupCtx, name, provider, defaultStopGrace))
	case <-ctx.Done():
		return stop(true), ctx.Err()
	}
}

// launchReason maps a failed docker run onto a bounded reason using fixed
// Docker message substrings, as ContainerAbsent does.
func launchReason(out []byte, err error) string {
	if dockerExitCode(err) < 0 {
		return "docker_unavailable"
	}
	text := strings.ToLower(string(out))
	switch {
	case strings.Contains(text, "unable to find image"), strings.Contains(text, "pull access denied"):
		return "image_missing"
	case strings.Contains(text, "cannot connect to the docker daemon"):
		return "daemon_unreachable"
	case strings.Contains(text, "is already in use"):
		return "name_conflict"
	default:
		return "docker_run_failed"
	}
}

// cleanupContainer removes a job container and reports an unconfirmed removal
// as a classified, logged failure.
func cleanupContainer(ctx context.Context, name, provider string, grace time.Duration) error {
	err := stopAndRemove(ctx, name, grace)
	var cleanup *CleanupError
	if !errors.As(err, &cleanup) {
		return nil
	}
	slog.WarnContext(ctx, "container_cleanup_unconfirmed", "container", name, "provider", provider, "reason", cleanup.Reason)
	return reviewerClass(reviewer.LaunchFailed, provider, "docker-cleanup", cleanup.Error())
}

// withCleanup keeps an unconfirmed cleanup as a secondary diagnostic of a
// classified failure. A successful or unclassified container result keeps its
// own shape; the cleanup failure is still logged by cleanupContainer.
func withCleanup(primary, cleanup error) error {
	var classified *reviewer.Error
	if cleanup == nil || !errors.As(primary, &classified) {
		return primary
	}
	return reviewer.WithSecondary(primary, cleanup)
}

// recordContainerExit captures Docker's exit state and the container's tail
// log before removal. The log is credential-screened and written next to
// outputDir, never inside a directory the container could have prepared.
func recordContainerExit(parent context.Context, name, provider, outputDir string, exit *ExitError) {
	ctx, cancel := cleanupContext(parent)
	defer cancel()
	stateInspected := false
	if state, err := dockerCommand(ctx, "inspect", "-f", "{{.State.OOMKilled}}|{{.State.ExitCode}}", name).Output(); err == nil {
		oom, _, ok := strings.Cut(strings.TrimSpace(string(state)), "|")
		stateInspected = ok
		exit.OOMKilled = ok && oom == "true"
	}
	if outputDir == "" {
		slog.ErrorContext(ctx, "container_exited_without_status", "container", name, "provider", provider, "exit_code", exit.Code, "oom_killed", exit.OOMKilled, "state_inspected", stateInspected, "log_path", "", "log_withheld", false)
		return
	}
	logPath := ""
	logWithheld := false
	// A failed docker logs call yields Docker's own text, not the container's,
	// so nothing is retained for it.
	if logs, err := dockerCommand(ctx, "logs", "--tail", containerLogTailLines, name).CombinedOutput(); err != nil {
		slog.WarnContext(ctx, "container_log_unavailable", "container", name, "provider", provider, "reason", "docker_logs_failed", "docker_exit", dockerExitCode(err))
	} else {
		if len(logs) > containerLogMaxBytes {
			logs = logs[len(logs)-containerLogMaxBytes:]
		}
		if !reviewer.SafeDiagnostic(logs) {
			logs = []byte("container log withheld: it did not pass the credential screen\n")
			logWithheld = true
		}
		path := filepath.Join(filepath.Dir(outputDir), "container.log")
		if err := writeNewPrivateFile(path, logs); err != nil {
			slog.WarnContext(ctx, "container_log_unavailable", "container", name, "provider", provider, "reason", "log_unwritable")
		} else {
			logPath = path
		}
	}
	if _, err := os.Lstat(filepath.Join(outputDir, "status.json")); os.IsNotExist(err) {
		slog.ErrorContext(ctx, "container_exited_without_status", "container", name, "provider", provider, "exit_code", exit.Code, "oom_killed", exit.OOMKilled, "state_inspected", stateInspected, "log_path", logPath, "log_withheld", logWithheld)
	}
}

// writeNewPrivateFile replaces path with a new 0600 file without following a
// symlink at path.
func writeNewPrivateFile(path string, body []byte) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// StopAndRemove force-stops and removes a named container, then asks Docker
// to confirm it is gone. A nil error means Docker confirmed its absence; a
// *CleanupError names why it was not confirmed.
func StopAndRemove(ctx context.Context, name string) error {
	return stopAndRemove(ctx, name, defaultStopGrace)
}

func stopAndRemove(ctx context.Context, name string, grace time.Duration) error {
	_ = dockerCommand(ctx, "stop", "-t", strconv.Itoa(int(grace/time.Second)), name).Run()
	_ = dockerCommand(ctx, "kill", name).Run()
	_ = dockerCommand(ctx, "rm", "-f", name).Run()
	absent, err := ContainerAbsent(ctx, name)
	if err != nil {
		return &CleanupError{Reason: "inspect_failed"}
	}
	if !absent {
		return &CleanupError{Reason: "present"}
	}
	return nil
}

// ContainerHostPIDs lists host PIDs observed in a named container.
func ContainerHostPIDs(ctx context.Context, name string) []int {
	seen := map[int]struct{}{}
	if pid := containerPID(ctx, name); pid > 1 {
		for _, child := range processSubtree(pid) {
			seen[child] = struct{}{}
		}
	}
	out, err := dockerCommand(ctx, "top", name, "-eo", "pid").Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.EqualFold(line, "PID") {
				continue
			}
			pid, convErr := strconv.Atoi(line)
			if convErr != nil || pid <= 1 {
				continue
			}
			seen[pid] = struct{}{}
			for _, child := range processSubtree(pid) {
				seen[child] = struct{}{}
			}
		}
	}
	pids := make([]int, 0, len(seen))
	for pid := range seen {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}

func processSubtree(root int) []int {
	seen := map[int]struct{}{root: {}}
	queue := []int{root}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(data)) {
			child, convErr := strconv.Atoi(field)
			if convErr != nil || child <= 1 {
				continue
			}
			if _, ok := seen[child]; ok {
				continue
			}
			seen[child] = struct{}{}
			queue = append(queue, child)
		}
	}
	pids := make([]int, 0, len(seen))
	for pid := range seen {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}

// HostProcessesGone reports whether every captured host PID has exited.
func HostProcessesGone(pids []int) bool {
	if len(pids) == 0 {
		return false
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			return false
		}
	}
	return true
}

// ContainerAbsent reports whether a named container is confirmed gone by Docker.
// It returns (true, nil) only when Docker explicitly confirms the container does not exist.
// If the container exists, it returns (false, nil).
// If Docker inspect fails due to daemon, transport, context, or unrecognized errors,
// it returns (false, err).
func ContainerAbsent(ctx context.Context, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, failure.New("container name is empty")
	}
	cmd := dockerCommand(ctx, "inspect", name)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container") {
			return true, nil
		}
	}
	// Docker's own output is never retained in the error.
	return false, failure.Wrap("docker inspect of "+name+" failed ("+dockerExitText(err)+")", err)
}

func containerPID(ctx context.Context, name string) int {
	out, err := dockerCommand(ctx, "inspect", "-f", "{{.State.Pid}}", name).Output()
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return pid
}

func hostUser() (int, int) {
	uid := os.Getuid()
	gid := os.Getgid()
	if u, err := user.Current(); err == nil {
		if parsed, err := strconv.Atoi(u.Uid); err == nil {
			uid = parsed
		}
		if parsed, err := strconv.Atoi(u.Gid); err == nil {
			gid = parsed
		}
	}
	return uid, gid
}

func hardenedRunPrefix(name string) []string {
	uid, gid := hostUser()
	runtimeTmpfs := fmt.Sprintf("/runtime:rw,exec,nosuid,nodev,size=1073741824,uid=%d,gid=%d,mode=0770", uid, gid)
	return []string{
		"run", "-d",
		"--init",
		"--name", name,
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--read-only",
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=1073741824",
		"--tmpfs", runtimeTmpfs,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--network", "bridge",
	}
}

// RunArgs is the docker run argument list for one job.
func RunArgs(job Job) []string {
	args := append(hardenedRunPrefix(job.Name), "-v", job.Checkout+":/checkout:ro")
	auth := "/auth"
	if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != "" {
		auth = "/runtime"
		args = append(args, "-v", job.ClaudeSetupTokenFile+":/claude-setup-token:ro", "-e", "MAR_CLAUDE_SETUP_TOKEN_FILE=/claude-setup-token")
	} else {
		args = append(args, "-v", job.Auth+":/auth")
	}
	args = append(args, "-v", job.OutputDir+":/output")
	if job.SecretFile != "" {
		args = append(args, "-v", job.SecretFile+":/antigravity-secret:ro")
	}
	args = append(args,
		"-e", "REVIEWER_AUTH_SOURCE="+auth,
		"-e", "REVIEWER_RUNTIME=/runtime",
		"-e", "HOME=/runtime/home",
	)
	if job.SecretFile != "" {
		args = append(args, "-e", "ANTIGRAVITY_SECRET_FILE=/antigravity-secret")
	}
	args = append(args,
		"--workdir", "/checkout",
		job.Image,
		"review",
		"--provider", job.Provider,
		"--checkout", "/checkout",
		"--base", job.Base,
		"--head", job.Head,
		"--output", "/output/"+job.OutputFile,
		"--model", job.Model,
		"--reasoning", job.Reasoning,
	)
	if job.CaptureInvocation != "" {
		args = append(args, "--capture-invocation", job.CaptureInvocation)
	}
	if job.Provider == reviewer.Claude && job.ReviewIntensity != "" {
		args = append(args, "--review-intensity", job.ReviewIntensity)
	}
	return args
}

// NormalizeArgs is the docker run argument list for one normalizer job.
func FindingsAgentArgs(job FindingsAgentJob) []string {
	inputFile := job.InputFile
	if inputFile == "" {
		inputFile = "model-input"
	}
	schemaFile := job.SchemaFile
	if schemaFile == "" {
		schemaFile = findings.SchemaFileName
	}
	outputFile := job.OutputFile
	if outputFile == "" {
		outputFile = "normalized-output"
	}
	args := hardenedRunPrefix(job.Name)
	auth := "/auth"
	if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != "" {
		auth = "/runtime"
		args = append(args, "-v", job.ClaudeSetupTokenFile+":/claude-setup-token:ro", "-e", "MAR_CLAUDE_SETUP_TOKEN_FILE=/claude-setup-token")
	} else {
		args = append(args, "-v", job.Auth+":/auth")
	}
	args = append(args,
		"-v", job.InputDir+":/input:ro",
		"-v", job.SchemaDir+":/schema:ro",
		"-v", job.OutputDir+":/output",
		"-e", "REVIEWER_AUTH_SOURCE="+auth,
		"-e", "REVIEWER_RUNTIME=/runtime",
		"-e", "HOME=/runtime/home",
		"--workdir", "/tmp",
		job.Image,
		"normalize",
		"--input", "/input/"+inputFile,
		"--schema", "/schema/"+schemaFile,
		"--output", "/output/"+outputFile,
		"--model", job.Model,
		"--reasoning", job.Reasoning,
	)
	if job.CaptureInvocation != "" {
		args = append(args, "--capture-invocation", job.CaptureInvocation)
	}
	if job.Operation != "" {
		args = append(args, "--operation", job.Operation)
	}
	if job.Provider != "" && job.Provider != reviewer.Codex {
		args = append(args, "--agent", job.Provider)
	}
	return args
}

func dockerClientEnv() []string {
	allow := map[string]struct{}{
		"PATH":              {},
		"HOME":              {},
		"DOCKER_HOST":       {},
		"DOCKER_TLS_VERIFY": {},
		"DOCKER_CERT_PATH":  {},
		"DOCKER_CONTEXT":    {},
		"DOCKER_CONFIG":     {},
		"XDG_RUNTIME_DIR":   {},
	}
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if _, ok := allow[key]; ok {
			env = append(env, item)
		}
	}
	return env
}

func reviewerClass(class reviewer.Classification, provider, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

// ClassifyWait maps container wait cancellation onto a secret-safe error.
func ClassifyWait(provider string, err error) error {
	if err == nil {
		return nil
	}
	if class := reviewer.Classify(err); class == reviewer.TimedOut || class == reviewer.Cancelled {
		return reviewerClass(class, provider, "docker-wait", err.Error())
	}
	return err
}
