package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const LocalCaptureFile = "capture.json"
const SealedCaptureDrainTimeout = 45 * time.Second

// SealedCaptureConfig is shared by steps. Prefix ends in /output for a remote
// capture. Local capture atomically publishes full parts and a private handoff.
type SealedCaptureConfig struct {
	Identity           agentoutput.Invocation
	Call               int
	Result             *SealedEvidence
	Step               *StepCapture
	embedFirstFullPart bool
}

type SealedEvidence struct {
	Calls                 []CallCaptureMetadata  `json:"calls,omitempty"`
	Metadata              EvidenceIndex          `json:"metadata"`
	Identity              agentoutput.Invocation `json:"identity"`
	Parts                 []agentoutput.PartInfo `json:"parts"`
	RetainedBytes         int64                  `json:"retained_bytes"`
	DiscardedBytes        int64                  `json:"ceiling_discarded_bytes"`
	StorageDiscardedBytes int64                  `json:"storage_discarded_bytes,omitempty"`
	FinalPart             []byte                 `json:"final_part"`
}

type sealedCapture struct {
	// The same spool can receive records from successive calls while the
	// stage-owned uploader is active.
	mu        sync.Mutex
	failure   string
	lostCalls map[int]bool
	spool     *agentoutput.Spool
	pending   int
	parts     chan agentoutput.SealedPart
	result    SealedEvidence
}

func (c *evidenceCapture) startSealed() {
	s := &sealedCapture{parts: make(chan agentoutput.SealedPart, agentoutput.RetainedBytes/agentoutput.SealBytes)}
	s.result.Identity = c.cfg.Sealed.Identity
	s.result.Parts = []agentoutput.PartInfo{}
	s.spool = agentoutput.NewSpool(s.result.Identity, c.cfg.Sealed.embedFirstFullPart, func(part agentoutput.SealedPart) {
		s.parts <- part
	})
	c.sealed = s
	go func() {
		defer close(c.uploadDone)
		for part := range s.parts {
			if s.failure == "" {
				reason := c.uploadSealedPart(part)
				if reason == "" {
					continue
				}
				c.stopSealedStorage(reason)
			}
			s.mu.Lock()
			for _, record := range part.Records {
				s.discard(record.Call, len(record.Data))
				clear(record.Data)
			}
			s.mu.Unlock()
		}
	}()
}

func (c *evidenceCapture) uploadSealedPart(part agentoutput.SealedPart) string {
	if c.uploadCtx.Err() != nil {
		return "capture drain deadline exceeded"
	}
	body, info, err := agentoutput.EncodeSealedPart(part)
	if err == nil {
		err = c.writeSealed(c.uploadCtx, agentoutput.PartName(info.Sequence), body, info.SHA256)
	}
	if err != nil {
		return "sealed capture part storage failed"
	}
	c.sealed.result.Parts = append(c.sealed.result.Parts, info)
	return ""
}

func (c *evidenceCapture) stopSealedStorage(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storageFailed = true
	c.gap(reason)
	s := c.sealed
	s.mu.Lock()
	s.failure = reason
	s.spool.DiscardBuffered(func(record agentoutput.ScreenedRecord) {
		s.discard(record.Call, len(record.Data))
	})
	s.mu.Unlock()
	for _, stream := range c.streams {
		stream.commit()
	}
}

// sealPending flushes screened stream buffers as soon as their combined
// size reaches the seal threshold, even when no single stream filled a chunk.
func (c *evidenceCapture) sealPending() {
	if c.sealed != nil && c.sealed.readyToSeal() {
		for _, s := range c.streams {
			s.commit()
		}
	}
}

// discard accounts for screened bytes under the spool lock.
func (s *sealedCapture) discard(call, n int) {
	s.result.StorageDiscardedBytes += int64(n)
	if call > 0 && n > 0 {
		if s.lostCalls == nil {
			s.lostCalls = make(map[int]bool)
		}
		s.lostCalls[call] = true
	}
}

func (s *sealedCapture) discardAfterFailure(call, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure == "" {
		return false
	}
	s.discard(call, n)
	return true
}

func (s *sealedCapture) trackPending(n int) {
	s.mu.Lock()
	s.pending += n
	s.mu.Unlock()
}

func (s *sealedCapture) readyToSeal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spool.ReadyToSeal(s.pending)
}

func (s *sealedCapture) add(record agentoutput.ScreenedRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != "" {
		s.discard(record.Call, len(record.Data))
		return
	}
	s.spool.Add(record)
}

func (c *evidenceCapture) writeSealed(ctx context.Context, name string, body []byte, digest string) error {
	if c.cfg.Store == nil {
		return c.writeLocal(name, body)
	}
	ctx, cancel := context.WithTimeout(ctx, evidencePutTimeout(len(body)))
	defer cancel()
	return c.cfg.Store.PutImmutable(ctx, c.cfg.Bucket, c.cfg.Prefix+"/"+name, bytes.NewReader(body), int64(len(body)), digest, "application/gzip")
}

func (c *evidenceCapture) finishSealed() {
	final, kept, lost := c.sealed.spool.Finish()
	data, info, err := agentoutput.EncodeSealedPart(final)
	if err != nil {
		c.gap("final capture part encoding failed")
	}
	result := &c.sealed.result
	result.FinalPart, result.DiscardedBytes = data, lost
	result.RetainedBytes = int64(info.Bytes)
	for _, part := range result.Parts {
		result.RetainedBytes += int64(part.Bytes)
	}
	if lost > 0 {
		c.gap("capture retained byte ceiling exceeded")
	}
	// Storage loss is already diagnosed by the uploader. Its counter also
	// includes output received after the spool stopped, so only compare the
	// spool totals when storage did not fail.
	if !c.storageFailed && kept != result.RetainedBytes {
		c.gap("screened capture bytes could not be retained")
	}
}

func (c *evidenceCapture) retainSealed() {
	c.sealed.result.Metadata = c.index
	if c.cfg.Store == nil {
		body, err := json.Marshal(c.sealed.result)
		if err == nil {
			err = c.writeLocal(LocalCaptureFile, body)
		}
		if err != nil {
			c.storageFailed = true
			c.gap("local sealed capture handoff failed")
			c.index.Complete = false
			c.sealed.result.Metadata = c.index
		}
	}
	if c.cfg.Sealed.Result != nil {
		*c.cfg.Sealed.Result = c.sealed.result
	}
}

func (s SealedEvidence) Validate() error {
	index := s.Metadata
	if !s.Identity.Valid() || index.Version != "execution-evidence.v1" || len(index.Chunks) != 0 ||
		(index.Operation == "review" && len(s.Calls) != 0) ||
		len(s.Parts) > agentoutput.RetainedBytes/agentoutput.SealBytes ||
		index.Complete != (index.Gap == "") || s.DiscardedBytes < 0 ||
		s.StorageDiscardedBytes < 0 || ((s.DiscardedBytes > 0 || s.StorageDiscardedBytes > 0) && index.Complete) {
		return fmt.Errorf("capture metadata is invalid")
	}
	total := 0
	for i, part := range s.Parts {
		if part.Sequence != i+1 || part.Bytes != agentoutput.SealBytes || part.Size < 1 ||
			part.Size > agentoutput.MaxPartBytes || !artifacts.ValidSHA256(part.SHA256) {
			return fmt.Errorf("capture part inventory is invalid")
		}
		total += part.Bytes
	}
	if len(s.FinalPart) > 0 {
		final, info, err := agentoutput.DecodeSealedPart(s.FinalPart)
		firstFullPart := len(s.Calls) > 0 && len(s.Parts) == 0 && info.Sequence == 1
		if err != nil || final.Identity != s.Identity || (info.Bytes == agentoutput.SealBytes && !firstFullPart) ||
			info.Sequence < len(s.Parts)+1 || (index.Complete && info.Sequence != len(s.Parts)+1) {
			return fmt.Errorf("final capture part is invalid")
		}
		total += info.Bytes
	} else if index.Complete {
		return fmt.Errorf("final capture part is missing")
	}
	if total > agentoutput.RetainedBytes || int64(total) != s.RetainedBytes {
		return fmt.Errorf("capture retained size is invalid")
	}
	return nil
}
