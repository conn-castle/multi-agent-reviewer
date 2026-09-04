package demo

import (
	"bytes"
	"context"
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

type dockerJob struct {
	Provider   string
	Name       string
	Image      string
	Auth       string
	SecretFile string
	Checkout   string
	ContextDir string
	ContextRel string
	OutputDir  string
	OutputFile string
	Base       string
	Head       string
	Model      string
	Reasoning  string
}

const (
	providerImagePlatform = "linux/amd64"
	dockerCleanupTimeout  = 5 * time.Second
)

func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = dockerClientEnv()
	return cmd
}

func cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), dockerCleanupTimeout)
}

func buildImages(ctx context.Context, repoRoot string, providers []string) error {
	for _, provider := range providers {
		cmd := dockerCommand(ctx, "build",
			"--platform", providerImagePlatform,
			"--target", provider,
			"-t", imageName(provider),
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

func runDockerJob(ctx context.Context, job dockerJob) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := dockerRunArgs(job)
	start := dockerCommand(ctx, args...)
	out, err := start.CombinedOutput()
	if err != nil {
		cleanupCtx, cancelCleanup := cleanupContext()
		stopAndRemove(cleanupCtx, job.Name)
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
			waitDone <- fmt.Errorf("container exit %d", code)
			return
		}
		waitDone <- nil
	}()

	select {
	case err := <-waitDone:
		cleanupCtx, cancelCleanup := cleanupContext()
		defer cancelCleanup()
		if ctx.Err() != nil {
			pids := containerHostPIDs(cleanupCtx, job.Name)
			stopAndRemove(cleanupCtx, job.Name)
			return pids, ctx.Err()
		}
		stopAndRemove(cleanupCtx, job.Name)
		return nil, err
	case <-ctx.Done():
		cleanupCtx, cancelCleanup := cleanupContext()
		defer cancelCleanup()
		pids := containerHostPIDs(cleanupCtx, job.Name)
		stopAndRemove(cleanupCtx, job.Name)
		select {
		case <-waitDone:
		case <-cleanupCtx.Done():
		}
		return pids, ctx.Err()
	}
}

func stopAndRemove(ctx context.Context, name string) {
	_ = dockerCommand(ctx, "stop", "-t", "2", name).Run()
	_ = dockerCommand(ctx, "kill", name).Run()
	_ = dockerCommand(ctx, "rm", "-f", name).Run()
}

func containerHostPIDs(ctx context.Context, name string) []int {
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

func hostProcessesGone(pids []int) bool {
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

func containerAbsent(ctx context.Context, name string) bool {
	return dockerCommand(ctx, "inspect", name).Run() != nil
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

func dockerRunArgs(job dockerJob) []string {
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
		"-v", job.ContextDir + ":/context:ro",
		"-v", job.OutputDir + ":/output",
	}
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
		"--context", "/context/"+job.ContextRel,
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

func classifyWait(provider string, err error) error {
	if err == nil {
		return nil
	}
	if class := reviewer.Classify(err); class == reviewer.TimedOut || class == reviewer.Cancelled {
		return reviewerClass(class, provider, "docker-wait", err.Error())
	}
	return err
}

func timeNow() time.Time { return time.Now().UTC() }
