//go:build linux

package githubcli

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Git/gh can start children. CommandContext must stop the entire local group,
// and successful foreground exits must not leave maintenance work behind.
func commandGroup(cmd *exec.Cmd) func() error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.Cancel = kill
	return func() error {
		if err := kill(); err != nil {
			return err
		}
		if cmd.Process == nil {
			return nil
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			active, err := activeCommandGroup(cmd.Process.Pid)
			if err != nil {
				return err
			}
			if !active {
				return nil
			}
			if !time.Now().Before(deadline) {
				return errors.New("trusted command process group did not terminate")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
func activeCommandGroup(group int) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, errors.New("trusted command termination inventory unavailable")
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false, errors.New("trusted command termination proof unavailable")
		}
		split := strings.LastIndex(string(raw), ") ")
		if split < 0 {
			return false, errors.New("trusted command process state invalid")
		}
		fields := strings.Fields(string(raw)[split+2:])
		if len(fields) < 3 {
			return false, errors.New("trusted command process state incomplete")
		}
		pg, err := strconv.Atoi(fields[2])
		if err != nil {
			return false, errors.New("trusted command process group invalid")
		}
		if pg == group && fields[0] != "Z" && fields[0] != "X" {
			return true, nil
		}
	}
	return false, nil
}
