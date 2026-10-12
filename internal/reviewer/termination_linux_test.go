//go:build linux

package reviewer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestNonDumpableUIDHelper(t *testing.T) {
	if os.Getenv("MAR_NON_DUMPABLE_HELPER") != "1" {
		return
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		os.Exit(2)
	}
	fmt.Println("ready")
	time.Sleep(10 * time.Second)
	os.Exit(0)
}

func TestNativeUIDComesFromStatusForNonDumpableProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNonDumpableUIDHelper$")
	cmd.Env = []string{"MAR_NON_DUMPABLE_HELPER=1"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("helper readiness=%q error=%v", line, err)
	}
	path := "/proc/" + strconv.Itoa(cmd.Process.Pid)
	if os.Geteuid() != 0 {
		info, err := os.Stat(path + "/status")
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != 0 {
			t.Fatalf("non-dumpable status-file ownership did not change: %v", err)
		}
	}
	if match, err := processHasUID(path, uint32(os.Getuid())); err != nil || !match {
		t.Fatalf("non-dumpable process UID was hidden: match=%t error=%v", match, err)
	}
	if match, err := processHasUID(path, uint32(os.Getuid()+1)); err != nil || match {
		t.Fatalf("unrelated UID matched: match=%t error=%v", match, err)
	}
}

func TestNativeUIDStatusFailsClosedOnMissingOrMalformedIdentity(t *testing.T) {
	for _, status := range []string{"Name:\tnative\n", "Uid:\t65532\n", "Uid:\t65532\t0\tbad\t0\n", "Uid:\t4294967296\t0\t0\t0\n"} {
		path := t.TempDir()
		if err := os.WriteFile(filepath.Join(path, "status"), []byte(status), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := processHasUID(path, NativeUID); err == nil {
			t.Fatal("unverified UID accepted")
		}
	}
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "status"), []byte("Uid:\t0\t65532\t65532\t0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if match, err := processHasUID(path, NativeUID); err != nil || !match {
		t.Fatal("native effective/saved UID was hidden")
	}
}

func TestContainerTerminationIncludesSetsidAndPreservesManagedSession(t *testing.T) {
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") != "1" {
		t.Skip("requires isolated Linux root container, no host UID scan")
	}
	if os.Geteuid() != 0 {
		t.Fatal("requires root")
	}
	if err := os.WriteFile("/opt/mar/native-container", nil, 0444); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "mar-termination-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "escaped.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Agent Layer deliberately detaches between commands. A managed command
	// must survive this intermediate return, even with a new session/group.
	r, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `setsid /bin/sh -c 'echo $$ > "$ESCAPED_PID"; exec sleep 60' </dev/null >/dev/null 2>&1 &`}, ManagedSession: true, Credential: &syscall.Credential{Uid: 65532, Gid: 65532}, ExtraEnv: []EnvAssignment{{Name: "ESCAPED_PID", Value: pidFile}}})
	defer r.Zero()
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
		body, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(body)))
		if pid > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid == 0 || syscall.Kill(pid, 0) != nil {
		t.Fatal("setsid descendant did not survive intermediate managed command")
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if err := VerifyContainerNativeTerminated(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		end := strings.LastIndexByte(string(raw), ')')
		fields := strings.Fields(string(raw[end+1:]))
		if len(fields) == 0 || fields[0] != "Z" && fields[0] != "X" {
			t.Fatal("escaped native remained live before completion")
		}
	}
}

func TestLocalCallerCannotAttestContainerTermination(t *testing.T) {
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") == "1" {
		t.Skip("local boundary runs on host")
	}
	if err := VerifyContainerNativeTerminated(); err == nil {
		t.Fatal("local no-op accepted as container termination proof")
	}
}

func TestNativeEnvironmentDoesNotInheritCompletionSecrets(t *testing.T) {
	t.Setenv("MAR_ECS_COMPLETION_TOKEN", "PRIVATE_SYNTHETIC_TOKEN")
	t.Setenv("MAR_ECS_COMPLETION_CAPABILITY", "PRIVATE_SYNTHETIC_CAPABILITY")
	t.Setenv("MAR_ECS_COMPLETION_BROKER", "private-broker")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	spec := ProcessSpec{Path: "/usr/bin/env"}
	if os.Getenv("MAR_NATIVE_TERMINATION_TEST") == "1" {
		spec.Credential = &syscall.Credential{Uid: 65532, Gid: 65532}
	}
	r, err := (NativeRunner{}).Run(ctx, spec)
	defer r.Zero()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(r.Stdout), "PRIVATE_SYNTHETIC") || strings.Contains(string(r.Stdout), "MAR_ECS_COMPLETION") {
		t.Fatal("native child inherited root completion authority")
	}
	if spec.Credential != nil {
		read, readErr := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/cat", Args: []string{"/proc/" + strconv.Itoa(os.Getpid()) + "/environ"}, Credential: spec.Credential})
		defer read.Zero()
		if readErr == nil || strings.Contains(string(read.Stdout), "PRIVATE_SYNTHETIC") {
			t.Fatal("native child could read root's process environment")
		}
	}
}
