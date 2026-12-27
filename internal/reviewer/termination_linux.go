//go:build linux

package reviewer

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// terminateNative verifies that no live member of the selected Linux process
// scope remains. Zombies cannot mutate output. UID scopes are used only by the
// root image host; ordinary local invocations use their own process group.
func terminateNative(group int, uid *uint32) error {
	deadline := time.Now().Add(waitHangDelay)
	for {
		if uid == nil {
			// ESRCH is kernel proof that this process group has no members.
			// Most completed commands leave no descendants; avoid walking an
			// entire busy local host's /proc for that ordinary case.
			err := syscall.Kill(-group, 0)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return err
		}
		live := false
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid == os.Getpid() {
				continue
			}
			path := "/proc/" + entry.Name()
			raw, err := os.ReadFile(path + "/stat")
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			end := strings.LastIndexByte(string(raw), ')')
			if end < 0 {
				return errors.New("invalid process stat")
			}
			fields := strings.Fields(string(raw[end+1:]))
			if len(fields) < 3 {
				return errors.New("invalid process stat")
			}
			if fields[0] == "Z" || fields[0] == "X" {
				continue
			}
			if uid == nil {
				pg, err := strconv.Atoi(fields[2])
				if err != nil {
					return err
				}
				if pg != group {
					continue
				}
			} else {
				match, err := processHasUID(path, *uid)
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return err
				}
				if !match {
					continue
				}
			}
			live = true
			fd, err := unix.PidfdOpen(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return err
			}
			// Recheck identity after opening proc metadata to avoid a recycled PID.
			now, err := os.ReadFile(path + "/stat")
			if os.IsNotExist(err) {
				unix.Close(fd)
				continue
			}
			if err != nil {
				unix.Close(fd)
				return err
			}
			if string(now) != string(raw) {
				nend := strings.LastIndexByte(string(now), ')')
				if nend < 0 {
					unix.Close(fd)
					return errors.New("invalid process stat")
				}
				nf := strings.Fields(string(now[nend+1:]))
				if len(nf) < 20 || len(fields) < 20 || nf[19] != fields[19] {
					unix.Close(fd)
					continue
				}
			}
			err = unix.PidfdSendSignal(fd, syscall.SIGKILL, nil, 0)
			unix.Close(fd)
			if err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		}
		if !live {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("native processes did not terminate")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TerminateContainerNative includes descendants that escaped the process
// group with setsid. Never scan the local user's UID, even during root tests.
func TerminateContainerNative() error {
	return terminateContainerNative(false)
}

// VerifyContainerNativeTerminated requires a root-owned isolated container.
// Callback callers must never mistake a local no-op for termination proof.
func VerifyContainerNativeTerminated() error {
	return terminateContainerNative(true)
}

func terminateContainerNative(required bool) error {
	if os.Geteuid() != 0 {
		if required {
			return errors.New("completion requires the root container host")
		}
		return nil
	}
	marker, err := os.Stat("/opt/mar/native-container")
	if os.IsNotExist(err) {
		if required {
			return errors.New("completion requires the native container marker")
		}
		return nil
	} else if err != nil {
		return err
	}
	// A marker alone is insufficient when a container shares the host PID
	// namespace. Its namespace init (including Docker/Fargate's init shim)
	// must have the same image root before any UID-wide signal is permitted.
	initMarker, err := os.Stat("/proc/1/root/opt/mar/native-container")
	if err != nil || !os.SameFile(marker, initMarker) {
		return classified("", "termination", NativeFailed, "MAR could not confirm that the provider's tool was isolated in its own container, so MAR could not safely stop it")
	}
	uid := uint32(NativeUID)
	if err := terminateNative(0, &uid); err != nil {
		return classified("", "termination", NativeFailed, "MAR could not confirm that every provider process had stopped")
	}
	return nil
}

// Proc inode ownership is not the full process credential identity. The status
// Uid line includes real/effective/saved/filesystem identities so
// a credential transition cannot hide a process that can still write as native.
func processHasUID(path string, uid uint32) (bool, error) {
	raw, err := os.ReadFile(path + "/status")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(fields) != 4 {
			return false, errors.New("invalid process UID status")
		}
		match := false
		for _, field := range fields {
			value, err := strconv.ParseUint(field, 10, 32)
			if err != nil {
				return false, errors.New("invalid process UID status")
			}
			match = match || uint32(value) == uid
		}
		return match, nil
	}
	return false, errors.New("missing process UID status")
}
