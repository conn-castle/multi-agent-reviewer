//go:build linux

package githubcli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"golang.org/x/sys/unix"
)

// Keep the leader unreaped until group cleanup completes: its reserved PID
// cannot become an unrelated group ID. Cancellation and cleanup share the
// same lifetime lock, and group signalling is disabled before cmd.Wait reaps.
func runCommand(ctx context.Context, cmd *exec.Cmd, managed bool) error {
	if !managed {
		return cmd.Run()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var mu sync.Mutex
	signalGroup := true
	signalled := false
	kill := func(canceled bool) error {
		mu.Lock()
		defer mu.Unlock()
		if !signalGroup {
			return os.ErrProcessDone
		}
		if cmd.Process == nil {
			return nil
		}
		if canceled && !signalled {
			logctx.StopRequested(ctx, logctx.StopReason(ctx), "native_process")
		}
		signalled = true
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	var cancellationCause error
	cmd.Cancel = func() error {
		err := kill(true)
		if err == nil {
			mu.Lock()
			cancellationCause = errors.Join(ctx.Err(), context.Cause(ctx))
			mu.Unlock()
		}
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var info unix.Siginfo
	var waitErr error
	for {
		waitErr = unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(waitErr, syscall.EINTR) {
			break
		}
	}
	var cleanup error
	if waitErr == nil {
		cleanup = kill(false)
		deadline := time.Now().Add(2 * time.Second)
		for cleanup == nil {
			active, err := activeCommandGroup(cmd.Process.Pid)
			if err != nil {
				cleanup = err
				break
			}
			if !active {
				break
			}
			if !time.Now().Before(deadline) {
				cleanup = errors.New("trusted command process group did not terminate")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	mu.Lock()
	signalGroup = false
	mu.Unlock()
	runErr := cmd.Wait()
	mu.Lock()
	cause := cancellationCause
	mu.Unlock()
	// A nonzero ordinary exit remains the primary operation failure even if
	// later group cleanup crosses the context deadline.
	if cause != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() <= 0 {
		runErr = errors.Join(runErr, cause)
	}
	return errors.Join(waitErr, cleanup, runErr)
}
func activeCommandGroup(group int) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, errors.New("trusted command termination inventory unavailable")
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		// Kernel group identity does not require reading unrelated proc files.
		pg, err := syscall.Getpgid(pid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return false, errors.New("trusted command group identity unavailable")
		}
		if pg != group {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			// A member that exits between Getpgid and this read is gone: its
			// stat entry disappears (ENOENT) or the read itself fails (ESRCH).
			if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return false, errors.Join(errors.New("trusted command termination proof unavailable"), err)
		}
		split := strings.LastIndex(string(raw), ") ")
		if split < 0 {
			return false, errors.New("trusted command process state invalid")
		}
		fields := strings.Fields(string(raw)[split+2:])
		if len(fields) < 3 {
			return false, errors.New("trusted command process state incomplete")
		}
		observedGroup, err := strconv.Atoi(fields[2])
		if err != nil {
			return false, errors.New("trusted command process group invalid")
		}
		if observedGroup == group && fields[0] != "Z" && fields[0] != "X" {
			return true, nil
		}
	}
	return false, nil
}
