package publish

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

func TestPublishLeavesTimeToRecoverAndRecordAnAcceptedPOST(t *testing.T) {
	for _, tc := range []struct {
		name        string
		acceptOn    int
		waitForStop bool
		missing     bool
	}{
		{name: "timed out on retry", acceptOn: 2, waitForStop: true},
		{name: "retry cutoff with no marker", acceptOn: 2, waitForStop: true, missing: true},
		{name: "final 502 near cutoff", acceptOn: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fx := newFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
				defer cancel()
				gh := newPublicationGitHub(t)
				var acceptedAt time.Time
				finalLookups := 0
				publisher := NewGitHubPublisher(func(postCtx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
					if methodOf(args) != "POST" {
						if !acceptedAt.IsZero() {
							finalLookups++
							since := time.Since(acceptedAt)
							if finalLookups == 1 && since >= time.Second {
								t.Fatal("final lookup waited behind POST backoff")
							}
							if since < 5*time.Second {
								return []byte(`[[]]`), nil
							}
						}
						return gh.run(postCtx, name, args, opts)
					}
					if gh.creates+1 != tc.acceptOn {
						gh.postStatus = 502
						return gh.run(postCtx, name, args, opts)
					}
					gh.postStatus = 0
					if tc.missing {
						gh.postStatus = 502
					}
					if _, err := gh.run(postCtx, name, args, opts); err != nil && !tc.missing {
						t.Fatal(err)
					}
					if tc.waitForStop {
						<-postCtx.Done()
						return nil, &githubcli.CommandError{Name: "gh", Cause: postCtx.Err()}
					}
					deadline, _ := postCtx.Deadline()
					time.Sleep(time.Until(deadline.Add(-time.Second)))
					acceptedAt = time.Now()
					return httpFailure(502, `{"message":"Bad Gateway"}`)
				})
				db := NewMemoryDB()
				result, err := Run(ctx, fx.request(true), Deps{
					Store: fx.store, DB: db, Publisher: publisher,
					AfterGitHub: func() error {
						// Spend time on the history path after the readback.
						time.Sleep(3 * time.Second)
						return ctx.Err()
					},
				})
				stored, dbErr := db.ExistingPublication(ctx, fx.runID)
				if tc.missing {
					var request *githubcli.RequestError
					if !errors.As(err, &request) || request.Transport != "timeout" ||
						ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) ||
						stored != nil || gh.creates != tc.acceptOn {
						t.Fatalf("result=%+v posts=%d stored=%+v err=%v", result, gh.creates, stored, err)
					}
					return
				}
				if err != nil || dbErr != nil || stored == nil || stored.ReviewID != 1 ||
					!result.Reused || result.Created || result.HistoryRunID != fx.runID || gh.creates != tc.acceptOn {
					t.Fatalf("result=%+v posts=%d stored=%+v err=%v db error=%v", result, gh.creates, stored, err, dbErr)
				}
			})
		})
	}
}

func TestPublishKeepsPOSTErrorWhenCanceledAfterEmptyLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := newFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gh := newPublicationGitHub(t)
		gh.postStatus = 502
		publisher := NewGitHubPublisher(func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			body, err := gh.run(ctx, name, args, opts)
			if contains(args, "--paginate") && gh.creates == 1 {
				time.AfterFunc(time.Second, cancel)
			}
			return body, err
		})
		result, err := Run(ctx, fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: publisher})
		var request *githubcli.RequestError
		var failure *Error
		if !errors.As(err, &request) || request.Diagnostic.Status != 502 || request.RequestID != "req-502" ||
			!errors.As(err, &failure) || !errors.Is(failure.LookupErr, context.Canceled) || errors.Is(err, context.Canceled) ||
			!strings.Contains(err.Error(), "visibility recheck did not complete") || gh.creates != 1 || result.Publication != nil {
			t.Fatalf("result=%+v posts=%d err=%v", result, gh.creates, err)
		}
	})
}

func TestPublishAttemptsFirstPOSTWithShortCallerDeadline(t *testing.T) {
	for _, status := range []int{201, 502, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fx := newFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				gh := newPublicationGitHub(t)
				if status != 201 {
					gh.postStatus = status
				}
				db := NewMemoryDB()
				result, err := Run(ctx, fx.request(true), Deps{Store: fx.store, DB: db, Publisher: gh.publisher()})
				if gh.creates != 1 || ctx.Err() != nil {
					t.Fatalf("want one POST within the caller deadline, got %d, err=%v", gh.creates, err)
				}
				if status == 201 {
					if err != nil || !result.Created || result.HistoryRunID != fx.runID {
						t.Fatalf("result=%+v err=%v", result, err)
					}
					return
				}
				var request *githubcli.RequestError
				if publishError(t, err).Message == "" || !errors.As(err, &request) ||
					request.Diagnostic.Status != status || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("want GitHub HTTP %d failure, got %v", status, err)
				}
			})
		})
	}
}

func TestPublishClassifiesCallerDeadlineBeforePOST(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := newFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		gh := newPublicationGitHub(t)
		publisher := NewGitHubPublisher(func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			if contains(args, "--paginate") {
				<-ctx.Done()
			}
			return gh.run(ctx, name, args, opts)
		})
		_, err := Run(ctx, fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: publisher})
		if publishError(t, err).Message != "GitHub review creation failed" ||
			!errors.Is(err, context.DeadlineExceeded) || ctx.Err() != context.DeadlineExceeded || gh.creates != 0 {
			t.Fatalf("expected the caller's deadline after the lookup, got %v with %d POSTs", err, gh.creates)
		}
	})
}

func TestPublishRejectsMarkerWithDifferentAcceptedReviewID(t *testing.T) {
	fx := newFixture(t)
	gh := newPublicationGitHub(t)
	publisher := NewGitHubPublisher(func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		body, err := gh.run(ctx, name, args, opts)
		if methodOf(args) != "POST" || err != nil {
			return body, err
		}
		body = []byte("HTTP/1.1 201 Created\r\nX-GitHub-Request-Id: req-201\r\n\r\n{\"id\":42}")
		return body, &githubcli.CommandError{Name: "gh", Cause: io.ErrUnexpectedEOF, Stdout: body}
	})
	db := NewMemoryDB()
	result, err := Run(t.Context(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: publisher})
	var request *githubcli.RequestError
	if !errors.As(err, &request) || request.Diagnostic.Status != 201 ||
		!strings.Contains(err.Error(), "marker review ID does not match") ||
		!result.Created || result.Reused || result.Publication == nil || result.Publication.ReviewID != 42 ||
		len(db.Runs) != 0 || gh.creates != 1 {
		t.Fatalf("result=%+v posts=%d err=%v", result, gh.creates, err)
	}
}

func TestReviewReconciliationPreservesPOSTWrapper(t *testing.T) {
	post := fmt.Errorf("publication attempt: %w", fail("github", "GitHub review creation failed"))
	lookup := fail("github", "GitHub review listing failed")
	err := reviewReconciliationFailure(post, lookup)
	if !errors.Is(err, post) {
		t.Fatalf("lost the POST wrapper: %v", err)
	}
}

func TestWaitBeforeReviewWithoutDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if !waitBeforeReview(context.Background(), time.Second) || time.Since(start) < time.Second {
			t.Fatal("visibility wait did not run")
		}
	})
}
