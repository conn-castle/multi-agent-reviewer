package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func preparationTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func admittedPreparation(t *testing.T, store *memoryStore, run, base, head string) preparationInput {
	t.Helper()
	input := inputFor(run)
	req, err := cloudstage.DecodeExecutionInput([]byte(input.Request))
	if err != nil {
		t.Fatal(err)
	}
	_, sum := artifacts.HashBytes(preparationTestJSON(t, req))
	body := preparationTestJSON(t, cloudstage.AdmissionHandoff{
		Schema: "admission.v1", InputSHA256: sum, RepositoryID: 42,
		Admission: reviewprogress.Admission{RunID: run, Ordinal: 1, Base: base, Head: head},
	})
	store.objects["runs/"+run+"/admission.json"] = body
	size, hash := artifacts.HashBytes(body)
	req.Admission = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: hash}
	input.Request = string(preparationTestJSON(t, req))
	return input
}

func invokePreparation(t *testing.T, handler lambda.Handler, input preparationInput) ([]byte, error) {
	t.Helper()
	return handler.Invoke(runtimeContext(t), preparationTestJSON(t, input))
}

func TestLivePreparationDescriptionResponse(t *testing.T) {
	t.Setenv("MAR_PREPARATION_DEADLINE", "")
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		raw, err := githubcli.Run(runtimeContext(t), "git", args, githubcli.RunOpts{Dir: repo})
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(raw))
	}
	git("init")
	for _, content := range []string{"base\n", "head\n"} {
		if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "file.txt")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false", "commit", "-m", strings.TrimSpace(content))
	}
	base, head := git("rev-parse", "HEAD^"), git("rev-parse", "HEAD")
	git("update-ref", "refs/pull/3/head", head)
	observed := time.Date(2026, 11, 22, 12, 3, 4, 123, time.UTC)
	bare := func() map[string]any {
		// GitHub's head has moved since admission. The manifest must still
		// name the admitted head, with the facts observed during preparation.
		return map[string]any{"head": map[string]any{"sha": strings.Repeat("a", 40)}, "base": map[string]any{"sha": base}}
	}
	store := &memoryStore{objects: map[string][]byte{}}
	scratch := t.TempDir()
	var pull map[string]any
	var calls []string
	var gitFailure bool
	var stopAfterPreparation bool
	makeHost := func(root string) cloudstage.Host {
		return cloudstage.Host{
			PrepareRoot: root,
			Mint: func(context.Context, string, string, bool) (string, error) {
				calls = append(calls, "mint")
				return "test-token", nil
			},
			Prepare: func(ctx context.Context, req prepare.Request, deps prepare.Deps) (prepare.Result, error) {
				deps.Now = func() time.Time { return observed }
				deps.RemoteURL = func(string, string) string { return repo }
				return prepare.Prepare(ctx, req, deps)
			},
			TokenRunner: func(token string) prepare.Runner {
				if token != "test-token" {
					t.Fatal("GitHub token did not reach runner")
				}
				return func(ctx context.Context, name string, args []string, opts prepare.RunOpts) ([]byte, error) {
					const headers = "HTTP/2.0 200 OK\r\nX-GitHub-Request-Id: test\r\n\r\n"
					switch name {
					case "gh":
						endpoint := args[len(args)-1]
						calls = append(calls, endpoint)
						switch endpoint {
						case "repos/acme/widget":
							return []byte(headers + `{"id":42,"full_name":"acme/widget"}`), nil
						case "repos/acme/widget/pulls/3":
							return append([]byte(headers), preparationTestJSON(t, pull)...), nil
						default:
							t.Fatalf("unexpected GitHub request %v", args)
						}
					case "git":
						calls = append(calls, "git "+strings.Join(args, " "))
						if gitFailure {
							return nil, errors.New("controlled Git failure")
						}
						return githubcli.Run(ctx, name, args, opts)
					}
					t.Fatalf("unexpected command %s %v", name, args)
					return nil, nil
				}
			},
		}
	}
	check := func(ctx context.Context) error {
		if stopAfterPreparation {
			store.mu.Lock()
			committed := len(store.objects["runs/ffffffffffffffff/"+artifacts.PrepareResultPath]) > 0
			store.mu.Unlock()
			if committed {
				return errors.New("controlled final liveness failure")
			}
		}
		return ctx.Err()
	}
	handler := logctx.Lambda(maintenance.Wrap(func(ctx context.Context, in preparationInput) (preparationResponse, error) {
		return preparationInvocation(ctx, in, "prepare", scratch, store, check, makeHost)
	}, aws.Config{}, ""))
	baseline := logctx.Lambda(maintenance.Wrap(func(ctx context.Context, in preparationInput) (cloudstage.Outcome, error) {
		return handlePreparation(ctx, in, "prepare", scratch, store, check, makeHost)
	}, aws.Config{}, ""))
	run := func(input preparationInput) ([]byte, map[string]json.RawMessage) {
		t.Helper()
		raw, err := invokePreparation(t, handler, input)
		if err != nil {
			t.Fatal(err)
		}
		var response map[string]json.RawMessage
		if err := json.Unmarshal(raw, &response); err != nil {
			t.Fatal(err)
		}
		return raw, response
	}

	full := bare()
	full["title"] = "  Fork <change> ü  "
	full["user"] = map[string]any{"id": int64(1 << 53), "login": "octocat"}
	full["head"].(map[string]any)["ref"] = "topic/fork"
	full["head"].(map[string]any)["repo"] = map[string]any{"full_name": "other/fork"}
	full["base"].(map[string]any)["ref"] = "main"
	full["base"].(map[string]any)["repo"] = map[string]any{"full_name": "acme/widget"}
	full["body"] = strings.Repeat("大", 110000) // A large existing payload must still project the leaves.
	pull = full
	input := admittedPreparation(t, store, "aaaaaaaaaaaaaaaa", base, head)
	_, fields := run(input)
	d, err := reviewrecord.DecodeDescription(fields["review_description"])
	if err != nil || d.Title == nil || *d.Title != full["title"] || d.AuthorID == nil || *d.AuthorID != 1<<53 ||
		d.AuthorLogin == nil || *d.AuthorLogin != "octocat" || d.HeadRef == nil || *d.HeadRef != "topic/fork" ||
		d.HeadRepository == nil || *d.HeadRepository != "other/fork" || d.BaseRef == nil || *d.BaseRef != "main" ||
		d.BaseRepository == nil || *d.BaseRepository != "acme/widget" || len(d.Unavailable) != 0 {
		t.Fatalf("full description = %s (%v)", fields["review_description"], err)
	}
	firstCalls := append([]string(nil), calls...)
	loaded, _, err := stage.DecodePrepareResult(store.objects["runs/aaaaaaaaaaaaaaaa/"+artifacts.PrepareResultPath], "aaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	manifest := loaded.Raw
	var snapshot prepare.Manifest
	if err := json.Unmarshal(manifest, &snapshot); err != nil {
		t.Fatal(err)
	}
	n, sum := artifacts.HashBytes(manifest)
	if d.ObservedAt != observed || d.RunManifest != (manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: n, SHA256: sum}) ||
		snapshot.HeadCommit != head || snapshot.BaseCommit != base ||
		string(fields["run_id"]) != `"aaaaaaaaaaaaaaaa"` || string(fields["stage"]) != `"prepare"` ||
		string(fields["status"]) != `"recorded"` || string(fields["classification"]) != `"success"` {
		t.Fatalf("wrong manifest binding or response: %s / %s", fields["review_description"], manifest)
	}
	wantPrefix := []string{"mint", "repos/acme/widget", "repos/acme/widget/pulls/3"}
	if len(firstCalls) <= len(wantPrefix) || !reflect.DeepEqual(firstCalls[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("unexpected GitHub or Git calls: %v", firstCalls)
	}
	for _, call := range firstCalls[len(wantPrefix):] {
		if !strings.HasPrefix(call, "git ") {
			t.Fatalf("added non-Git operation after GitHub fetch: %v", firstCalls)
		}
	}
	firstWrites := store.writes
	for key := range store.objects {
		if strings.HasSuffix(key, "review-description.json") {
			t.Fatal("preparation wrote the description to S3")
		}
	}

	pull = bare()
	pull["user"] = nil // Ghost author.
	pull["head"].(map[string]any)["repo"] = nil
	pull["head"].(map[string]any)["ref"] = "  deleted-fork "
	pull["base"].(map[string]any)["repo"] = map[string]any{"full_name": true}
	pull["base"].(map[string]any)["ref"] = "invalid\u0085"
	pull["title"] = "ghp_" + strings.Repeat("A", 36)
	inputB := admittedPreparation(t, store, "bbbbbbbbbbbbbbbb", base, head)
	raw, fields := run(inputB)
	d, err = reviewrecord.DecodeDescription(fields["review_description"])
	wantUnavailable := map[string]string{"title": "withheld", "head_repository": "not_reported", "author_id": "not_reported",
		"author_login": "not_reported", "base_repository": "invalid", "base_ref": "invalid"}
	if err != nil || !reflect.DeepEqual(d.Unavailable, wantUnavailable) || d.HeadRef == nil || *d.HeadRef != "  deleted-fork " ||
		bytes.Contains(raw, []byte(pull["title"].(string))) || bytes.Contains(raw, []byte("other/fork")) {
		t.Fatalf("second invocation leaked or misclassified facts: %s (%v)", raw, err)
	}
	if !reflect.DeepEqual(firstCalls, calls[len(firstCalls):]) || store.writes != 2*firstWrites {
		t.Fatalf("capture changed preparation I/O, calls %d, writes %d", len(calls), store.writes)
	}
	beforeCalls, beforeWrites := len(calls), store.writes
	raw, _ = run(inputB)
	if string(raw) != `{"status":"recorded","classification":"success"}` ||
		len(calls) != beforeCalls || store.writes != beforeWrites {
		t.Fatalf("replay response or I/O changed: %q", raw)
	}

	pull = bare()
	raw, _ = run(admittedPreparation(t, store, "cccccccccccccccc", base, head))
	if string(raw) != `{"run_id":"cccccccccccccccc","stage":"prepare","status":"recorded","classification":"success"}` {
		t.Fatalf("fresh bare response changed: %q", raw)
	}
	pull = full
	gitFailure = true
	in := admittedPreparation(t, store, "dddddddddddddddd", base, head)
	raw, err = invokePreparation(t, handler, in)
	oldRaw, oldErr := invokePreparation(t, baseline, in)
	var failure, oldFailure messages.InvokeResponse_Error
	if !errors.As(err, &failure) || !errors.As(oldErr, &oldFailure) ||
		failure.Type != "PreparationFailed" || !bytes.Equal(raw, oldRaw) ||
		!bytes.Equal(preparationTestJSON(t, failure), preparationTestJSON(t, oldFailure)) || len(raw) != 0 {
		t.Fatalf("fresh failure changed: %q %v, baseline %q %v", raw, err, oldRaw, oldErr)
	}

	gitFailure = false
	pull = bare()
	pull["title"] = strings.Repeat("<", 1024)
	pull["user"] = map[string]any{"id": float64(1 << 53), "login": strings.Repeat("&", 100)}
	for _, side := range []string{"head", "base"} {
		pull[side].(map[string]any)["ref"] = strings.Repeat(">", 1024)
		pull[side].(map[string]any)["repo"] = map[string]any{"full_name": strings.Repeat("<", 250)}
	}
	raw, fields = run(admittedPreparation(t, store, "eeeeeeeeeeeeeeee", base, head))
	member := fields["review_description"]
	if len(member) < 22032 || len(member) > 32<<10 || len(raw) >= 256<<10 ||
		bytes.Count(member, []byte(`\u003c`)) != 1524 || bytes.Count(member, []byte(`\u003e`)) != 2048 ||
		bytes.Count(member, []byte(`\u0026`)) != 100 {
		t.Fatalf("escaped maximum: member=%d response=%d", len(member), len(raw))
	}
	t.Logf("escaped maximum is %d bytes for the member and %d for the Lambda response", len(member), len(raw))

	stopAfterPreparation = true
	raw, err = invokePreparation(t, handler, admittedPreparation(t, store, "ffffffffffffffff", base, head))
	if len(store.objects["runs/ffffffffffffffff/"+artifacts.PrepareResultPath]) == 0 ||
		!errors.As(err, &failure) || failure.Type != "PreparationFailed" || len(raw) != 0 {
		t.Fatalf("final liveness failure after commit returned a response: %q (%v)", raw, err)
	}
}

func TestFixturePreparationDescriptionResponseIsBare(t *testing.T) {
	store := &memoryStore{objects: map[string][]byte{}}
	scratch := t.TempDir()
	handler := logctx.Lambda(maintenance.Wrap(func(ctx context.Context, input preparationInput) (preparationResponse, error) {
		return preparationInvocation(ctx, input, "fixture-prepare", scratch, store,
			func(ctx context.Context) error { return ctx.Err() },
			func(root string) cloudstage.Host { return cloudstage.Host{PrepareRoot: root} })
	}, aws.Config{}, ""))
	input := inputFor("abcdefghijklmnop")
	raw, err := invokePreparation(t, handler, input)
	want := `{"run_id":"abcdefghijklmnop","stage":"fixture-prepare","status":"recorded","classification":"success"}`
	if err != nil || string(raw) != want {
		t.Fatalf("fixture response %q, want %q (%v)", raw, want, err)
	}
}
