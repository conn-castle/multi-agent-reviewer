package reviewer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

// ProcessSequence retains one immutable evidence index across related native
// processes. Call Finish after validation, before the invocation runtime closes.
type ProcessSequence struct {
	runner  Runner
	capture *evidenceCapture
	overall ProcessResult
	number  int
}

// NewProcessSequence starts one capture for the sequence. Its records and
// uploads carry ctx's correlation attributes (see internal/logctx) plus the
// evidence config's identities; ctx's cancellation does not end the capture.
func (c Config) NewProcessSequence(ctx context.Context) *ProcessSequence {
	return &ProcessSequence{runner: c.ProcessRunner(), capture: startEvidence(ctx, c.Evidence)}
}

func (s *ProcessSequence) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	s.number++
	if s.capture != nil {
		s.capture.mu.Lock()
		s.capture.invocation = s.number
		s.capture.mu.Unlock()
	}
	spec.capture = s.capture
	result, err := s.runner.Run(ctx, spec)
	if s.number == 1 {
		s.overall.StartedAt = result.StartedAt
	}
	s.overall.ExitedAt, s.overall.ExitCode, s.overall.Signal = result.ExitedAt, result.ExitCode, result.Signal
	return result, err
}

func (s *ProcessSequence) Record(result ProcessResult, session string, err error) {
	if s.capture == nil {
		return
	}
	inv := EvidenceInvocation{Number: s.number, ConversationID: session, Outcome: string(Classify(err)), ExitCode: result.ExitCode, Signal: result.Signal, Failure: FailureMessage(err)}
	if !result.StartedAt.IsZero() && !result.ExitedAt.IsZero() {
		start, end := result.StartedAt.UTC(), result.ExitedAt.UTC()
		elapsed := end.Sub(start).Milliseconds()
		inv.Started, inv.Finished, inv.ElapsedMS = &start, &end, &elapsed
	}
	s.capture.mu.Lock()
	s.capture.index.Invocations = append(s.capture.index.Invocations, inv)
	s.capture.mu.Unlock()
}

func (s *ProcessSequence) Finish(err error) error {
	evidenceErr := s.capture.finish(s.overall, err)
	// Supplementary evidence completeness is reported independently of a
	// validated result, as in NativeRunner. Errors returned by validation,
	// persistence, auth or dispatch/stop-proof checks still remain primary.
	if err == nil {
		return nil
	}
	return WithSecondary(err, evidenceErr)
}

// Snapshot captures one complete, possibly replaced artifact after a process
// exits. It is not an append-only file follower. Redaction/chunking and errors
// use the same evidence pipeline as native streams.
func (s *ProcessSequence) Snapshot(name string, body []byte) {
	_ = s.SnapshotReader(name, bytes.NewReader(body))
}

// SnapshotReader keeps one redaction stream for the entire artifact, including
// credentials or PEM markers split across reader boundaries.
func (s *ProcessSequence) SnapshotReader(name string, source io.Reader) error {
	if s.capture == nil {
		return nil
	}
	s.capture.mu.Lock()
	writer := s.capture.stream(name)
	s.capture.mu.Unlock()
	_, err := io.Copy(writer, source)
	return err
}

// FollowOptionalFiles streams detached-child artifacts that may not exist if
// launch fails. Root is the existing invocation scope; paths are relative, so
// child-created artifact directories can be pinned lazily. The caller checks
// required artifacts using launch evidence.
func (s *ProcessSequence) FollowOptionalFiles(root string, paths []string) func() {
	return s.followOptionalFiles(root, paths, false, nil)
}

// FollowDispatchCaptures follows Agent Layer's three optional provider captures.
// Empty unlinked files can be safely recreated before the provider starts.
func (s *ProcessSequence) FollowDispatchCaptures(root, runRelative string) func() {
	var paths []string
	for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
		paths = append(paths, filepath.Join(runRelative, name))
	}
	var progress *stageprogress.Progress
	if s.capture != nil {
		progress = stageprogress.From(s.capture.ctx)
	}
	return s.followOptionalFiles(root, paths, true, progress)
}

func (s *ProcessSequence) followOptionalFiles(root string, paths []string, allowEmptyRecreation bool, progress *stageprogress.Progress) func() {
	sources := make([]DiagnosticSource, len(paths))
	for i, path := range paths {
		sources[i] = DiagnosticSource{Root: root, Path: path}
		sources[i].Stream = fmt.Sprintf("diagnostic-%d", i+1)
		sources[i].Optional = true
		sources[i].AllowEmptyRecreation = allowEmptyRecreation
		if progress != nil && (filepath.Base(path) == "provider.stdout" || filepath.Base(path) == "provider.stderr") {
			sources[i].dispatchOutput = progress
		}
	}
	return s.capture.followDiagnostics(sources)
}

// EvidenceGap records a caller-detected gap using an authored, secret-safe message.
func (s *ProcessSequence) EvidenceGap(message string) {
	if s.capture == nil {
		return
	}
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	s.capture.gap(message)
}
