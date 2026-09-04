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

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Job is one provider container invocation.
type Job struct {
	Provider   string
	Name       string
	Image      string
	Auth       string
	SecretFile string
	Checkout   string
	ContextDir string
	ContextRel string
	InputDir   string
	OutputDir  string
	OutputFile string
	Base       string
	Head       string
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := RunArgs(job)
	start := dockerCommand(ctx, args...)
	out, err := start.CombinedOutput()
	if err != nil {
		cleanupCtx, cancelCleanup := cleanupContext()
		StopAndRemove(cleanupCtx, job.Name)
		cancelCleanup()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, reviewerClass(reviewer.LaunchFailed, job.Provider, "docker-run", "provider container could not start")
	}
	_ = bytes.TrimSpace(out)

	waitDone := make(chan error, 1)
	go func() {
		cmd := dockerCommand(ctx, "wait", job.Name)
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
			pids := ContainerHostPIDs(cleanupCtx, job.Name)
			StopAndRemove(cleanupCtx, job.Name)
			return pids, ctx.Err()
		}
		StopAndRemove(cleanupCtx, job.Name)
		return nil, err
	case <-ctx.Done():
		cleanupCtx, cancelCleanup := cleanupContext()
		defer cancelCleanup()
		pids := ContainerHostPIDs(cleanupCtx, job.Name)
		StopAndRemove(cleanupCtx, job.Name)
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

// RunArgs is the docker run argument list for one job.
func RunArgs(job Job) []string {
	uid, gid := hostUser()
	runtimeTmpfs := fmt.Sprintf("/runtime:rw,exec,nosuid,nodev,size=1073741824,uid=%d,gid=%d,mode=0770", uid, gid)
	args := []string{
		"run", "-d",
		"--init",
		"--name", job.Name,
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--read-only",
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=1073741824",
		"--tmpfs", runtimeTmpfs,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--network", "bridge",
		"-v", job.Auth + ":/auth:ro",
		"-v", job.Checkout + ":/checkout",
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
		"-e", "REVIEWER_AUTH_SOURCE=/auth",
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
