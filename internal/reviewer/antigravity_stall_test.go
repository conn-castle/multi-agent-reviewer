package reviewer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

func TestAntigravityStallNeverContinuesOrPublishesPartialReview(t *testing.T) {
	p := successfulRecoveryProcess()
	p.hang = "spin"
	p.stallTimeout = time.Second
	adapter, req, _, ref := recoveryAdapter(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	err := adapter.Review(ctx, req)
	if ctx.Err() != nil || Classify(err) != NativeFailed || !strings.Contains(err.Error(), "without producing output") || len(p.specs) != 1 {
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
	marker := filepath.Join(dir, "log.ready")
	logs := &stopMarkerStream{marker: marker}
	previous := slog.Default()
	slog.SetDefault(logctx.New(logs, "review"))
	defer slog.SetDefault(previous)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	ctx, _ = stageprogress.With(ctx, true)
	// The child acknowledges QUIT but does not exit: bounded cleanup must still
	// terminate it. This exercises the real process boundary, not a fake runner.
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `trap 'if [ -s "$1" ]; then echo diagnostic-stack >&2; fi' QUIT; printf partial; while :; do :; done`, "sh", marker}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}, antigravityStallTimeout: time.Second})
	defer result.Zero()
	if ctx.Err() != nil || err == nil || Classify(err) != NativeFailed || !strings.Contains(err.Error(), "without producing output") {
		t.Fatalf("incorrect outcome: %v context=%v", err, ctx.Err())
	}
	if !strings.Contains(string(result.Stderr), "diagnostic-stack") {
		t.Fatalf("missing diagnostic output: %s", result.Stderr)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 1 || lines[0]["msg"] != "stop_requested" || lines[0]["level"] != "WARN" || lines[0]["reason"] != "renderer_stall" ||
		lines[0]["target"] != "native_process" || lines[0]["output_saved"] != false || strings.Contains(logs.String(), "diagnostic-stack") {
		t.Fatalf("renderer stop diagnostics: %s", logs.String())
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
	if classified := classifyNativeFailure(Antigravity, "print", result, err); !strings.Contains(classified.Error(), "without producing output") {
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
