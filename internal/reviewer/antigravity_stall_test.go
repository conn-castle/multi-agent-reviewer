package reviewer

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAntigravityStallNeverContinuesOrPublishesPartialReview(t *testing.T) {
	p := successfulRecoveryProcess()
	p.hang = "spin"
	p.stallTimeout = time.Second
	adapter, req, _, ref := recoveryAdapter(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	err := adapter.Review(ctx, req)
	if ctx.Err() != nil || Classify(err) != NativeFailed || !strings.Contains(err.Error(), "stalled") || len(p.specs) != 1 {
		t.Fatalf("stall was not isolated: %v invocations=%d", err, len(p.specs))
	}
	if _, e := os.Stat(req.OutputPath); !os.IsNotExist(e) {
		t.Fatal("partial review published")
	}
	if !ref.Complete {
		t.Fatal("missing retained failure evidence")
	}
}

func TestAntigravityStallRequiresContinuousNativeCPUAndSilence(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		recent, child, missing, intermittent bool
		want                                 bool
	}{
		{name: "native spin", want: true}, {name: "output progressing", recent: true}, {name: "busy child only", child: true}, {name: "missing counter", missing: true}, {name: "intermittent CPU", intermittent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			s := antigravityStall{timeout: 2 * time.Minute}
			detected := false
			var cpu int64
			for i := 0; i <= 25; i++ {
				now := start.Add(time.Duration(i) * 5 * time.Second)
				if !tc.intermittent || i%2 == 0 {
					cpu += 500
				}
				pid := 42
				if tc.child {
					pid = 43
				}
				p := map[string]any{"pid": pid, "user_cpu_ticks": cpu}
				if tc.missing {
					delete(p, "user_cpu_ticks")
				}
				last := start
				if tc.recent {
					last = now
				}
				fields := map[string]any{"processes": []map[string]any{p}, "stdout": map[string]any{"last_read": last, "pending_since": (*time.Time)(nil)}}
				detected = s.observe(now, 42, fields) || detected
			}
			if detected != tc.want {
				t.Fatalf("detected=%v want %v", detected, tc.want)
			}
		})
	}
}

func TestNativeAntigravityStallCapturesAndStopsProcess(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	// The child acknowledges QUIT but does not exit: bounded cleanup must still
	// terminate it. This exercises the real process boundary, not a fake runner.
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `trap 'echo diagnostic-stack >&2' QUIT; printf partial; while :; do :; done`}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}, antigravityStallTimeout: time.Second})
	defer result.Zero()
	if ctx.Err() != nil || err == nil || Classify(err) != NativeFailed || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("incorrect outcome: %v context=%v", err, ctx.Err())
	}
	if !strings.Contains(string(result.Stderr), "diagnostic-stack") {
		t.Fatalf("missing diagnostic output: %s", result.Stderr)
	}
	events := processEvents(t, dir)
	found := false
	for _, e := range events {
		if e["event"] == "antigravity_stall" {
			found = true
		}
	}
	if !found || !readEvidenceIndex(t, dir).Complete {
		t.Fatal("missing complete stall evidence")
	}
	if classified := classifyNativeFailure(Antigravity, "print", result, err); !strings.Contains(classified.Error(), "stalled") {
		t.Fatalf("stall cause lost at adapter boundary: %v", classified)
	}
	// The stopped process's exit is part of the failure, so review_completion
	// and the manifest record how the stalled renderer ended.
	var stall *Error
	if !errors.As(err, &stall) || stall.Reason != "renderer_stall" || (stall.Signal == "" && stall.ExitCode == nil) {
		t.Fatalf("stall failure lacks its reason or exit: %+v", stall)
	}
}

func TestAntigravityStallDoesNotStopQuietWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf ready; sleep 6; printf done"}, antigravityStallTimeout: time.Second})
	defer result.Zero()
	if err != nil || string(result.Stdout) != "readydone" {
		t.Fatalf("quiet process was not allowed to complete: %v", err)
	}
}
