package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestDelayedReplayCannotAcknowledgeRequestCreatedAfterAnotherReplay(t *testing.T) {
	store, _ := localStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	first := Intent{RepositoryID: 10, Repository: "owner/repo", Pull: 4, InstallationID: 3, Delivery: "first", Kind: "automatic"}
	if err := store.Accept(ctx, first); err != nil {
		t.Fatal(err)
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	go func() {
		defer close(finished)
		result <- store.Replay(ctx, func(context.Context, Intent) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() {
		unblock()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
			t.Error("delayed replay did not finish")
		}
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := store.Replay(ctx, func(context.Context, Intent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	newer := first
	newer.Delivery = "new-delivery-after-ack"
	if err := store.Accept(ctx, newer); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	pending, err := store.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Delivery != newer.Delivery {
		t.Fatalf("delayed acknowledgement lost new request: %+v", pending)
	}
}
