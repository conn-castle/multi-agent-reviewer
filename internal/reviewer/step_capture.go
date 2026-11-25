package reviewer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
)

// StepCapture retains consecutive calls in one size-sealed sequence. Each call
// has its own screening streams and metadata. The step owns the spool and drain.
type StepCapture struct {
	Identity    agentoutput.Invocation
	Path        string
	capture     *evidenceCapture
	calls       []CallCaptureMetadata
	lost        int64
	storageLost int64
}

type CallCaptureMetadata struct {
	Call     int           `json:"call"`
	Metadata EvidenceIndex `json:"metadata"`
}

func (s *StepCapture) begin(ctx context.Context, cfg EvidenceConfig) *evidenceCapture {
	if s.capture == nil {
		cfg.Sealed = &SealedCaptureConfig{Identity: s.Identity, embedFirstFullPart: true}
		cfg.Result = nil
		s.capture = startEvidence(ctx, &cfg)
	}
	return s.capture
}

func (s *StepCapture) recordCall(call int, index EvidenceIndex) EvidenceReference {
	sealed := s.capture.sealed
	sealed.mu.Lock()
	switch {
	case sealed.lostCalls[call]:
		markCallCaptureGap(&index, sealed.failure)
	case index.Complete && sealed.spool.DiscardedBytes() > 0:
		markCallCaptureGap(&index, "capture retained byte ceiling exceeded")
	}
	sealed.mu.Unlock()
	s.calls = append(s.calls, CallCaptureMetadata{Call: call, Metadata: index})
	if !index.Complete {
		s.Gap(index.Gap)
	}
	return s.calls[len(s.calls)-1].Reference(s.Path)
}

func markCallCaptureGap(index *EvidenceIndex, reason string) {
	if index.Complete {
		index.Complete, index.Gap = false, reason
	}
	gap := EvidenceGap{Reason: reason}
	if !slices.Contains(index.Gaps, gap) {
		index.Gaps = append(index.Gaps, gap)
	}
}

func (c CallCaptureMetadata) Reference(path string) EvidenceReference {
	return EvidenceReference{Path: path, Complete: c.Metadata.Complete, Gap: c.Metadata.Gap}
}

// AddLocalPart adds verified records from a container's private handoff to
// the same spool used by hosted calls, including across call boundaries.
func (s *StepCapture) AddLocalPart(ctx context.Context, cfg EvidenceConfig, part agentoutput.SealedPart) {
	c := s.begin(ctx, cfg)
	for _, record := range part.Records {
		c.sealed.add(record)
	}
}

func (s *StepCapture) RecordLocalCall(ctx context.Context, cfg EvidenceConfig, call int, index EvidenceIndex) EvidenceReference {
	s.begin(ctx, cfg)
	return s.recordCall(call, index)
}

func (s *StepCapture) AddLocalDiscarded(ceiling, storage int64) {
	s.lost += ceiling
	s.storageLost += storage
}

func (s *StepCapture) Gap(message string) {
	if s.capture != nil {
		s.capture.mu.Lock()
		defer s.capture.mu.Unlock()
		s.capture.gap(message)
	}
}

func (s *StepCapture) Finish(err error) *SealedEvidence {
	if s == nil || s.capture == nil {
		return nil
	}
	c := s.capture
	_ = c.finish(ProcessResult{}, err)
	sealed := c.sealed
	result := &sealed.result
	// Uploads can still fail after a call's streams have finished.
	for i := range s.calls {
		call := &s.calls[i]
		if sealed.lostCalls[call.Call] {
			markCallCaptureGap(&call.Metadata, sealed.failure)
		}
	}
	result.Calls = s.calls
	if len(s.calls) != 0 {
		last := s.calls[len(s.calls)-1].Metadata
		result.Metadata.NativeStarted, result.Metadata.NativeFinished, result.Metadata.NativeElapsedMS = last.NativeStarted, last.NativeFinished, last.NativeElapsedMS
		result.Metadata.NativeVersion = last.NativeVersion
		result.Metadata.ExitCode, result.Metadata.Signal = last.ExitCode, last.Signal
	}
	result.DiscardedBytes += s.lost
	result.StorageDiscardedBytes += s.storageLost
	return result
}

func (s SealedEvidence) ValidateCalls(agent, model, reasoning, operation string) error {
	last := 0
	for _, call := range s.Calls {
		m := call.Metadata
		if call.Call <= last || m.Provider != agent || m.Model != model || m.Reasoning != reasoning ||
			m.Operation != operation || m.Version != "execution-evidence.v1" || len(m.Chunks) != 0 ||
			m.Complete != (m.Gap == "") || (s.Metadata.Complete && !m.Complete) {
			return fmt.Errorf("capture call metadata is invalid")
		}
		last = call.Call
	}
	return nil
}

// StepCapturePath converts the canonical result path to its sealed part prefix.
func StepCapturePath(resultPath string) string {
	return strings.TrimSuffix(resultPath, "/result.json.gz") + "/output"
}
