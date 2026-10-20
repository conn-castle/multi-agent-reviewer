package browserinstall

import (
	"os/exec"
	"testing"
)

func TestWorkflowCloudFormationCallbacks(t *testing.T) {
	command := exec.Command("python3", "-B", "assets/start_test.py")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("actual Lambda callback behavior: %v\n%s", err, out)
	}
}

func TestWorkerDownloadBoundaries(t *testing.T) {
	command := exec.Command("python3", "-B", "assets/download_worker_test.py")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("actual worker download behavior: %v\n%s", err, out)
	}
}

func TestInstallationStatusDelivery(t *testing.T) {
	command := exec.Command("python3", "-B", "assets/status_test.py")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("actual status delivery: %v\n%s", err, out)
	}
}
