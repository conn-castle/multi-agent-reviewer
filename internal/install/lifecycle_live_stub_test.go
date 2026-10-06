//go:build !live

package install

import (
	"os"
	"testing"
)

// TestLiveReleaseLifecycle fails a live request made without the live build
// tag; otherwise go test would report "no tests to run" as a pass.
func TestLiveReleaseLifecycle(t *testing.T) {
	if os.Getenv("MAR_LIFECYCLE_MODE") != "" {
		t.Fatal("live lifecycle qualification requires go test -tags live")
	}
	t.Skip("live lifecycle qualification requires -tags live and MAR_LIFECYCLE_MODE")
}
