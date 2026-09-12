package containerrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Job is one provider container invocation.
type Job struct {
	ClaudeSetupTokenFile string
	Provider             string
	Name                 string
	Image                string
	Auth                 string
	SecretFile           string
	Checkout             string
	ContextDir           string
	ContextRel           string
	InputDir             string
	OutputDir            string
	OutputFile           string
	Base                 string
	Head                 string
	Model                string
	Reasoning            string
	ReviewIntensity      string
}

// NormalizeJob is one isolated normalizer container invocation.
type NormalizeJob struct {
	Provider   string
	Name       string
	Image      string
	Auth       string
	InputDir   string
	SchemaDir  string
	OutputDir  string
	OutputFile string
	InputFile  string
	SchemaFile string
	Operation  string
	Model      string
	Reasoning  string
}

const (
	providerImagePlatform = "linux/amd64"
	// CleanupTimeout bounds Docker stop/remove after a provider job ends.
	CleanupTimeout = 5 * time.Second
)

// ExitError is a secret-safe nonzero container exit observed by Docker.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	if e == nil {
		return "provider container exited nonzero"
	}
	return fmt.Sprintf("provider container exited with code %d", e.Code)
}

func (e *ExitError) AuthoredFailure() {}

func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = dockerClientEnv()
	return cmd
}

func cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), CleanupTimeout)
}

// BuildImages builds the selected provider images.
func BuildImages(ctx context.Context, repoRoot string, providers []string) error {
	for _, provider := range providers {
		cmd := dockerCommand(ctx, "build",
			"--platform", providerImagePlatform,
			"--target", provider,
			"-t", ImageName(provider),
			"-f", filepath.Join(repoRoot, "docker", "Dockerfile"),
			repoRoot,
		)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("build %s image: %w\n%s", provider, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Run starts and waits for one provider container.
func Run(ctx context.Context, job Job) ([]int, error) {
	if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != "" {
		info, err := os.Lstat(job.ClaudeSetupTokenFile)
		if err != nil || !filepath.IsAbs(job.ClaudeSetupTokenFile) || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || strings.ContainsAny(job.ClaudeSetupTokenFile, ":\n\r") {
			return nil, reviewerClass(reviewer.AuthenticationRequired, job.Provider, "auth-source", "Claude setup-token file must be a private regular file")
		}
		return runNamedContainer(ctx, job.Name, job.Provider, "provider container could not start", RunArgs(job))
	}
	shared, err := sharedJobAuth(job.Provider, job.Auth)
	if err != nil {
		return nil, err
	}
	job.Auth = shared
	return runNamedContainer(ctx, job.Name, job.Provider, "provider container could not start", RunArgs(job))
}

// RunNormalize starts and waits for one normalizer container.
func RunNormalize(ctx context.Context, job NormalizeJob) ([]int, error) {
	shared, err := sharedJobAuth(job.Provider, job.Auth)
	if err != nil {
		return nil, err
	}
	job.Auth = shared
	return runNamedContainer(ctx, job.Name, job.Provider, "normalizer container could not start", NormalizeArgs(job))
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
	require := provider == reviewer.Codex || provider == reviewer.Grok || provider == reviewer.Claude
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

func runNamedContainer(ctx context.Context, name, provider, launchMessage string, args []string) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start := dockerCommand(ctx, args...)
	out, err := start.CombinedOutput()
	if err != nil {
		cleanupCtx, cancelCleanup := cleanupContext()
		StopAndRemove(cleanupCtx, name)
		cancelCleanup()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, reviewerClass(reviewer.LaunchFailed, provider, "docker-run", launchMessage)
	}
	_ = bytes.TrimSpace(out)

	waitDone := make(chan error, 1)
	go func() {
		cmd := dockerCommand(ctx, "wait", name)
		waitOut, waitErr := cmd.CombinedOutput()
		if waitErr != nil {
			waitDone <- waitErr
			return
		}
		code, convErr := strconv.Atoi(strings.TrimSpace(string(waitOut)))
		if convErr != nil {
			waitDone <- convErr
			return
		}
		if code != 0 {
			waitDone <- &ExitError{Code: code}
			return
		}
		waitDone <- nil
	}()

	select {
	case err := <-waitDone:
		cleanupCtx, cancelCleanup := cleanupContext()
		defer cancelCleanup()
		if ctx.Err() != nil {
			pids := ContainerHostPIDs(cleanupCtx, name)
			StopAndRemove(cleanupCtx, name)
			return pids, ctx.Err()
		}
		StopAndRemove(cleanupCtx, name)
		return nil, err
	case <-ctx.Done():
		cleanupCtx, cancelCleanup := cleanupContext()
		defer cancelCleanup()
		pids := ContainerHostPIDs(cleanupCtx, name)
		StopAndRemove(cleanupCtx, name)
		select {
		case <-waitDone:
		case <-cleanupCtx.Done():
		}
		return pids, ctx.Err()
	}
}

// StopAndRemove force-stops a named container.
func StopAndRemove(ctx context.Context, name string) {
	_ = dockerCommand(ctx, "stop", "-t", "2", name).Run()
	_ = dockerCommand(ctx, "kill", name).Run()
	_ = dockerCommand(ctx, "rm", "-f", name).Run()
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
		return false, errors.New("container name is empty")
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
	trimmed := strings.TrimSpace(string(out))
	if trimmed != "" {
		return false, fmt.Errorf("docker inspect %s: %w: %s", name, err, trimmed)
	}
	return false, fmt.Errorf("docker inspect %s: %w", name, err)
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
	contextPath := "/context/" + job.ContextRel
	if job.InputDir != "" {
		args = append(args, "-v", job.InputDir+":/input:ro")
		contextPath = "/input/context/README.md"
	} else {
		args = append(args, "-v", job.ContextDir+":/context:ro")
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
		"--context", contextPath,
		"--base", job.Base,
		"--head", job.Head,
		"--output", "/output/"+job.OutputFile,
		"--model", job.Model,
		"--reasoning", job.Reasoning,
	)
	if job.Provider == reviewer.Claude && job.ReviewIntensity != "" {
		args = append(args, "--review-intensity", job.ReviewIntensity)
	}
	return args
}

// NormalizeArgs is the docker run argument list for one normalizer job.
func NormalizeArgs(job NormalizeJob) []string {
	inputFile := job.InputFile
	if inputFile == "" {
		inputFile = "model-input"
	}
	schemaFile := job.SchemaFile
	if schemaFile == "" {
		schemaFile = normalize.SchemaFileName
	}
	outputFile := job.OutputFile
	if outputFile == "" {
		outputFile = "normalized-output"
	}
	args := append(hardenedRunPrefix(job.Name),
		"-v", job.Auth+":/auth",
		"-v", job.InputDir+":/input:ro",
		"-v", job.SchemaDir+":/schema:ro",
		"-v", job.OutputDir+":/output",
		"-e", "REVIEWER_AUTH_SOURCE=/auth",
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
	if job.Operation != "" {
		args = append(args, "--operation", job.Operation)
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
