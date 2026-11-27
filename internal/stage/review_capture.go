package stage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// MirrorReviewCapture transfers sealed parts as the container publishes them.
// The private terminal handoff is read once and goes into the attempt result.
func MirrorReviewCapture(ctx context.Context, store artifacts.Store, bucket, prefix, dir, id string) func() (*reviewer.SealedEvidence, error) {
	return mirrorReviewCapture(ctx, store, bucket, prefix, dir, id, reviewer.SealedCaptureDrainTimeout)
}

func mirrorReviewCapture(ctx context.Context, store artifacts.Store, bucket, prefix, dir, id string, drainTimeout time.Duration) func() (*reviewer.SealedEvidence, error) {
	return mirrorLocalCapture(ctx, dir, id, drainTimeout, func(ctx context.Context, name string, body []byte, info agentoutput.PartInfo) error {
		put, cancel := context.WithTimeout(ctx, mirrorPutTimeout(info.Size))
		defer cancel()
		return store.PutImmutable(put, bucket, prefix+"/"+name, bytes.NewReader(body), info.Size, info.SHA256, "application/gzip")
	})
}

func mirrorPutTimeout(size int64) time.Duration {
	timeout := 5 * time.Second
	if size > 0 {
		timeout += time.Duration(size/(1<<20)) * time.Second
	}
	if timeout > reviewer.CapturePartPutMax {
		return reviewer.CapturePartPutMax
	}
	return timeout
}

func MirrorFindingsCall(ctx context.Context, capture *reviewer.StepCapture, cfg reviewer.EvidenceConfig, dir string, call int) func() (reviewer.EvidenceReference, error) {
	// The verified handoff's private part boundaries can differ from the
	// shared spool's boundaries. Pass whole screened records to the spool.
	var pending agentoutput.ScreenedRecord
	var lastPart int
	var discarded int64
	dropPending := func() {
		discarded += int64(len(pending.Data))
		pending = agentoutput.ScreenedRecord{}
	}
	add := func(ctx context.Context, part agentoutput.SealedPart) {
		records := part.Records[:0]
		for _, record := range part.Records {
			if len(pending.Data) > 0 && (!record.Continued || part.Sequence != lastPart+1) {
				dropPending()
			}
			if record.Continued {
				if len(pending.Data) == 0 {
					discarded += int64(len(record.Data))
					continue
				}
				pending.Data = append(pending.Data, record.Data...)
				pending.Continues = record.Continues
				record = pending
			}
			if record.Continues {
				pending = record
				continue
			}
			pending = agentoutput.ScreenedRecord{}
			record.Call = call
			records = append(records, record)
		}
		lastPart = part.Sequence
		part.Records = records
		capture.AddLocalPart(ctx, cfg, part)
	}
	finish := mirrorLocalCapture(ctx, dir, capture.Identity.Local, reviewer.SealedCaptureDrainTimeout, func(ctx context.Context, _ string, body []byte, _ agentoutput.PartInfo) error {
		part, _, err := agentoutput.DecodeSealedPart(body)
		if err != nil {
			return err
		}
		add(ctx, part)
		return nil
	})
	return func() (reviewer.EvidenceReference, error) {
		result, err := finish()
		if len(result.FinalPart) > 0 {
			part, _, decodeErr := agentoutput.DecodeSealedPart(result.FinalPart)
			if decodeErr == nil {
				add(ctx, part)
			}
			err = errors.Join(err, decodeErr)
		}
		dropPending()
		if discarded > 0 {
			err = errors.Join(err, errors.New("local findings capture continuation could not be retained"))
		}
		m := result.Metadata
		if m.Operation != cfg.Operation || m.Provider != cfg.Provider || m.Model != cfg.Model || m.Reasoning != cfg.Reasoning {
			if m.Operation != "review" || m.Gap == "" {
				err = errors.Join(err, fmt.Errorf("local capture belongs to another model call"))
			}
			m = reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: cfg.Operation, Provider: cfg.Provider, Model: cfg.Model, Reasoning: cfg.Reasoning,
				Gap: "local findings capture could not be verified"}
		}
		if m.Complete && err != nil {
			m.Complete, m.Gap = false, "local findings capture could not be verified"
		}
		// Retained bytes come from the shared spool, which never received
		// these fragments. The private mirror only accounts for its losses.
		capture.AddLocalDiscarded(result.DiscardedBytes, result.StorageDiscardedBytes+discarded)
		return capture.RecordLocalCall(ctx, cfg, call, m), err
	}
}

func mirrorLocalCapture(ctx context.Context, dir, id string, drainTimeout time.Duration, retain func(context.Context, string, []byte, agentoutput.PartInfo) error) func() (*reviewer.SealedEvidence, error) {
	identity := agentoutput.Invocation{Local: id}
	parent := context.WithoutCancel(ctx)
	scanCtx, cancel := context.WithCancel(parent)
	stop, done := make(chan struct{}), make(chan struct{})
	uploaded := []agentoutput.PartInfo{}
	var scanned []agentoutput.PartInfo
	var screen reviewer.LocalCaptureScreen
	var screenFailed bool
	var mirrorErr error
	var storageDiscarded int64
	uploadThrough := func(ctx context.Context, sequence int) error {
		for len(uploaded) < sequence {
			info := scanned[len(uploaded)]
			name := agentoutput.PartName(info.Sequence)
			body, err := reviewer.ReadLocalCaptureFile(dir, name, agentoutput.MaxPartBytes)
			size, sum := artifacts.HashBytes(body)
			if err == nil && (size != info.Size || sum != info.SHA256) {
				err = fmt.Errorf("screened local capture part changed before upload")
			}
			if err == nil {
				err = retain(ctx, name, body, info)
			}
			if err != nil {
				// Only screened parts cleared for upload count as storage loss.
				storageDiscarded = int64(sequence-len(uploaded)) * agentoutput.SealBytes
				return fmt.Errorf("sealed local capture part could not be uploaded: %w", err)
			}
			uploaded = append(uploaded, info)
		}
		return nil
	}
	scan := func() error {
		for n := len(scanned) + 1; n <= agentoutput.RetainedBytes/agentoutput.SealBytes; n++ {
			body, err := reviewer.ReadLocalCaptureFile(dir, agentoutput.PartName(n), agentoutput.MaxPartBytes)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("sealed local capture part could not be read")
			}
			part, info, err := agentoutput.DecodeSealedPart(body)
			if err != nil || part.Identity != identity || info.Sequence != n || info.Bytes != agentoutput.SealBytes {
				return fmt.Errorf("sealed local capture part is invalid")
			}
			ready, err := screen.Check(part)
			if err != nil {
				screenFailed = true
				return err
			}
			scanned = append(scanned, info)
			if err := uploadThrough(scanCtx, ready); err != nil {
				return err
			}
		}
		return nil
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				mirrorErr = scan()
				return
			case <-tick.C:
				if mirrorErr = scan(); mirrorErr != nil {
					return
				}
			}
		}
	}()
	return func() (*reviewer.SealedEvidence, error) {
		close(stop)
		drain := time.AfterFunc(drainTimeout, cancel)
		<-done
		drain.Stop()
		cancel()
		capture, err := reviewer.ReadLocalCapture(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			mirrorErr = errors.Join(mirrorErr, err)
		}
		if err == nil && capture.Identity != identity {
			err = fmt.Errorf("local capture handoff belongs to another invocation")
			mirrorErr = errors.Join(mirrorErr, err)
		}
		if err != nil {
			gap := "local capture handoff is missing"
			if mirrorErr != nil {
				gap = "local sealed capture could not be verified"
			}
			return &reviewer.SealedEvidence{Identity: identity, Parts: uploaded, RetainedBytes: int64(len(uploaded) * agentoutput.SealBytes),
					StorageDiscardedBytes: storageDiscarded, Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review", Gap: gap, Gaps: []reviewer.EvidenceGap{{Reason: gap}}}},
				mirrorErr
		}
		if mirrorErr == nil && !slices.Equal(scanned, capture.Parts) {
			mirrorErr = fmt.Errorf("local capture inventory does not match screened parts")
		}
		finalBytes := 0
		if len(capture.FinalPart) > 0 {
			final, info, err := agentoutput.DecodeSealedPart(capture.FinalPart)
			contiguous := !screenFailed && final.Sequence == len(scanned)+1
			if err == nil && !contiguous && len(final.Records) > 0 && final.Records[0].Continued {
				fragment := final.Records[0]
				const gap = "local capture continuation could not be verified"
				mirrorErr = errors.Join(mirrorErr, errors.New(gap))
				capture.Metadata.Gaps = append(capture.Metadata.Gaps, reviewer.EvidenceGap{Reason: gap, Stream: fragment.Stream, Invocation: fragment.Invocation})
				final.Records = final.Records[1:]
				capture.FinalPart, info, err = agentoutput.EncodeSealedPart(final)
			}
			if err == nil {
				finalScreen := &screen
				if !contiguous {
					finalScreen = &reviewer.LocalCaptureScreen{}
				}
				var ready int
				ready, err = finalScreen.Check(final)
				if err == nil && ready != final.Sequence {
					err = fmt.Errorf("final local capture record has an unfinished continuation")
				}
			}
			if err != nil {
				mirrorErr = errors.Join(mirrorErr, err)
				capture.FinalPart = nil
			} else {
				finalBytes = info.Bytes
				if mirrorErr == nil && contiguous && len(uploaded) < len(scanned) {
					// A validated terminal continuation can release earlier parts.
					// Give those uploads a fresh bounded window after the scan.
					putCtx, cancelPut := context.WithTimeout(parent, drainTimeout)
					mirrorErr = uploadThrough(putCtx, len(scanned))
					cancelPut()
				}
			}
		}
		if mirrorErr == nil && len(uploaded) != len(scanned) {
			mirrorErr = fmt.Errorf("local capture record is missing its final continuation")
		}
		if mirrorErr != nil {
			retained := int64(len(uploaded)*agentoutput.SealBytes + finalBytes)
			capture.StorageDiscardedBytes += storageDiscarded
			capture.RetainedBytes = retained
			capture.Parts = uploaded
			capture.Metadata.Complete = false
			capture.Metadata.Gap = "local sealed capture could not be verified"
			capture.Metadata.Gaps = append(capture.Metadata.Gaps, reviewer.EvidenceGap{Reason: capture.Metadata.Gap})
		}
		return &capture, mirrorErr
	}
}
