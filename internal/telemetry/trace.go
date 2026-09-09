// Package telemetry retains trusted orchestration timings without logging
// payloads, command arguments, credentials, or provider-controlled error text.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

type key struct{}
type Trace struct {
	mu             sync.Mutex
	store          artifacts.Store
	bucket, prefix string
	start          time.Time
	seq            int
	err            error
}
type Event struct {
	Version    string    `json:"version"`
	Name       string    `json:"name"`
	Phase      string    `json:"phase"`
	Time       time.Time `json:"time"`
	ElapsedMS  int64     `json:"elapsed_ms"`
	DurationMS *int64    `json:"duration_ms,omitempty"`
	Outcome    string    `json:"outcome,omitempty"`
}

// With creates a unique stage attempt so finalization retries cannot overwrite
// previous timing evidence. The prefix carries run/provider/attempt identity.
func With(ctx context.Context, store artifacts.Store, bucket, prefix string) (context.Context, *Trace, error) {
	id, err := artifacts.NewID()
	if err != nil {
		return ctx, nil, err
	}
	t := &Trace{store: store, bucket: bucket, prefix: prefix + "/" + id, start: time.Now()}
	if err := t.captureTask(ctx); err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, key{}, t), t, nil
}

func Start(ctx context.Context, name string) func(error) {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return func(error) {}
	}
	start := time.Now()
	t.record(Event{Name: name, Phase: "started"})
	return func(err error) {
		duration := time.Since(start).Milliseconds()
		outcome := "success"
		if err != nil {
			outcome = "failed"
		}
		t.record(Event{Name: name, Phase: "completed", DurationMS: &duration, Outcome: outcome})
	}
}

func (t *Trace) record(event Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil {
		return
	}
	t.seq++
	event.Version = "stage-timing.v1"
	event.Time = time.Now().UTC()
	event.ElapsedMS = time.Since(t.start).Milliseconds()
	body, err := json.Marshal(event)
	if err != nil {
		t.err = err
		return
	}
	size, sum := artifacts.HashBytes(body)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := t.store.PutImmutable(ctx, t.bucket, fmt.Sprintf("%s/%04d.json", t.prefix, t.seq), bytes.NewReader(body), size, sum, "application/json"); err != nil {
		t.err = errors.New("stage timing evidence could not be retained")
	}
}

func (t *Trace) Finish() error {
	t.record(Event{Name: "stage", Phase: "completed"})
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}
