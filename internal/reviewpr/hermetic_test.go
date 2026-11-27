package reviewpr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"github.com/jackc/pgx/v5"
)

// Connected hermetic pipeline: actual preparation/git, native adapters and
// subprocess capture, S3 HTTP handoffs, consolidation, GitHub publisher and SQL.
// The external gh protocol and native executables are controlled fixtures.
// Adapters run on the host; Docker isolation and vendor behavior are NOT proved.
func TestHermeticReviewPipeline(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("run scripts/qualify.mjs local to enable local services")
	}
	toolDir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(toolDir, "reviewer"), "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build finding CLI: %v %s", err, output)
	}
	t.Setenv("PATH", toolDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "MAR_CLAUDE_SETUP_TOKEN_FILE"} {
		t.Setenv(key, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dsn, endpoint := postgres.URLFromEnv(), os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	for _, raw := range []string{dsn, endpoint} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() != "127.0.0.1" {
			t.Fatal("hermetic services must explicitly use 127.0.0.1")
		}
	}
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})
	store := &artifacts.S3{Client: client}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	corpus := filepath.Join(repoRoot(t), "internal/findings/testdata")
	prose, err := os.ReadFile(filepath.Join(corpus, "pr24-grok.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"success", "malformed-provider", "credential-payload", "malformed-normalizer", "github-rejection", "after-publication-crash"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := os.MkdirTemp(filepath.Join(repoRoot(t), ".agent-layer/tmp"), "hermetic-review-")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("retained evidence: %s", root)
			setupRepo(t, root, reviewer.Grok)
			origin := filepath.Join(root, "origin")
			base := initGit(t, origin)
			writeHermeticFile(t, filepath.Join(origin, "README"), []byte("changed\n"), 0600)
			git := func(args ...string) string {
				out, err := githubcli.Run(ctx, "git", args, githubcli.RunOpts{Dir: origin, Env: []string{
					"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
					"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
				}})
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(out))
			}
			git("add", "README")
			git("commit", "--no-gpg-sign", "-m", "fixture head")
			head := git("rev-parse", "HEAD")
			git("update-ref", "refs/pull/3/head", head)
			id, err := artifacts.NewID()
			if err != nil {
				t.Fatal(err)
			}
			bucket := "mar-hermetic-" + id
			if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
				t.Fatal(err)
			}
			hub := &hermeticGitHub{base: base, head: head, id: time.Now().UnixNano(), reject: scenario == "github-rejection", reviews: []map[string]any{}}
			publisher := publish.NewGitHubPublisher(hub.run)
			body := prose
			if scenario == "credential-payload" {
				body = []byte("-----BEGIN PRIVATE KEY-----\nABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\n-----END PRIVATE KEY-----")
			}
			event, _ := json.Marshal(map[string]any{"type": "text", "data": string(body)})
			stream := append(event, []byte("\n{\"stopReason\":\"end_turn\"}\n")...)
			if scenario == "malformed-provider" {
				stream = []byte("{broken-native-json\n")
			}
			streamPath := filepath.Join(root, "grok-stream")
			writeHermeticFile(t, streamPath, stream, 0600)
			binary := filepath.Join(root, "grok-fixture")
			writeHermeticFile(t, binary, []byte("#!/bin/sh\nset -eu\nwhile [ \"$#\" -gt 0 ]; do\n if [ \"$1\" = --debug-file ]; then shift; printf '%s\\n' 'fixture native diagnostic' >\"$1\"; fi\n shift\ndone\nexec /bin/cat "+shellFixtureQuote(streamPath)+"\n"), 0700)
			env := Env{Store: store, Region: "us-east-1", Database: db, Publisher: publisher, Printer: func(string) {},
				GitHubAuth:  func(ctx context.Context) error { _, err := publisher.Identity(ctx); return err },
				BuildImages: func(context.Context, string, string, []string) error { return nil },
				Prepare: func(ctx context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
					return prepare.Prepare(ctx, req, prepare.Deps{Run: hub.run, RemoteURL: func(string, string) string { return origin }})
				},
				RunContainer: func(ctx context.Context, job containerrun.Job) ([]int, error) {
					cfg := reviewer.Config{Binary: binary, AuthSource: job.Auth, Runtime: filepath.Join(job.OutputDir, "runtime")}
					if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: filepath.Join(job.OutputDir, "evidence"), Provider: job.Provider, Model: job.Model, Reasoning: job.Reasoning, Operation: "review",
						Sealed: &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: job.CaptureInvocation}}}); err != nil {
						return nil, err
					}
					return nil, (reviewer.GrokReviewer{Config: cfg}).Review(ctx, reviewer.ReviewRequest{CheckoutPath: job.Checkout, BaseCommit: job.Base, HeadCommit: job.Head, OutputPath: filepath.Join(job.OutputDir, job.OutputFile), Model: job.Model, Reasoning: job.Reasoning})
				},
				RunFindingsAgent: func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
					response := []byte("Findings submitted through the tool.")
					switch {
					case scenario == "malformed-normalizer":
						response = []byte(`{"segments":`)
					case job.Operation == string(findings.OpConsolidate):
						var err error
						response, err = os.ReadFile(filepath.Join(corpus, "pr24-group.json"))
						if err != nil {
							return nil, err
						}
					}
					responsePath := filepath.Join(job.OutputDir, "fixture-response")
					writeHermeticFile(t, responsePath, response, 0600)
					binary := filepath.Join(job.OutputDir, "codex")
					t.Setenv("PATH", job.OutputDir+string(os.PathListSeparator)+os.Getenv("PATH"))
					resumeFailure := ""
					toolCommands := ""
					if job.Operation == string(findings.OpNormalize) && scenario != "malformed-normalizer" {
						toolCommands = "/bin/sh " + shellFixtureQuote(filepath.Join(corpus, "pr24-findings.sh")) + " >&2\n"
					}
					if job.Operation == string(findings.OpConsolidate) && scenario != "malformed-normalizer" {
						// The controlled agent submits the retained selection via
						// the actual CLI; its final chat is only diagnostic.
						var consolidation findings.Consolidation
						if err := json.Unmarshal(response, &consolidation); err != nil {
							return nil, err
						}
						for _, group := range consolidation.Groups {
							payload, err := json.Marshal(group)
							if err != nil {
								return nil, err
							}
							toolCommands += "printf '%s\\n' " + shellFixtureQuote(string(payload)) + " | reviewer groups add >&2\n"
						}
						for _, warning := range consolidation.Warnings {
							payload, err := json.Marshal(warning)
							if err != nil {
								return nil, err
							}
							toolCommands += "printf '%s\\n' " + shellFixtureQuote(string(payload)) + " | reviewer groups warn >&2\n"
						}
						toolCommands += "reviewer groups finish >&2\n"
					}
					if scenario == "malformed-normalizer" {
						// Exercise invalid output followed by a terminal native
						// continuation failure without consuming the suite deadline.
						resumeFailure = " if [ \"$1\" = resume ]; then exit 9; fi\n"
					}
					writeHermeticFile(t, binary, []byte("#!/bin/sh\nset -eu\nif [ \"$1\" = --version ]; then echo 'codex-cli 0.153.0'; exit; fi\nsource="+shellFixtureQuote(responsePath)+"\nwhile [ \"$#\" -gt 0 ]; do\n"+resumeFailure+" shift\ndone\n/bin/cat >/dev/null\n"+toolCommands+"printf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"11111111-1111-4111-8111-111111111111\"}'\nnode -e 'console.log(JSON.stringify({type:\"item.completed\",item:{type:\"agent_message\",text:require(\"fs\").readFileSync(process.argv[1],\"utf8\")}}))' \"$source\"\nprintf '%s\\n' '{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}'\n"), 0700)
					cfg := reviewer.Config{AuthSource: job.Auth, Runtime: filepath.Join(job.OutputDir, "runtime")}
					if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: filepath.Join(job.OutputDir, "evidence"), Provider: reviewer.Codex, Model: job.Model, Reasoning: job.Reasoning, Operation: job.Operation, Prefix: "output", Sealed: &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: job.CaptureInvocation}}}); err != nil {
						return nil, err
					}
					return nil, findings.NewDispatch(cfg).Run(ctx, findings.Request{Agent: "codex", Operation: findings.Operation(job.Operation), InputPath: filepath.Join(job.InputDir, job.InputFile), SchemaPath: filepath.Join(job.SchemaDir, job.SchemaFile), OutputPath: filepath.Join(job.OutputDir, job.OutputFile), Model: job.Model, Reasoning: job.Reasoning})
				},
			}
			if scenario == "after-publication-crash" {
				env.AfterGitHub = func() error { return errors.New("injected process loss after GitHub accepted review") }
			}
			result, runErr := Run(ctx, Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: bucket, Providers: []string{reviewer.Grok}, Timeout: time.Minute}, env)
			if result.Prepared.HeadCommit != head || result.Prepared.MergeBase != base {
				t.Fatalf("incorrect pinned checkout: %v", runErr)
			}
			if len(result.Attempts) != 1 {
				t.Fatalf("missing terminal provider manifest: %v", runErr)
			}
			a := result.Attempts[0]
			if a.Manifest.ExecutionEvidence == nil || !a.Manifest.ExecutionEvidence.Complete {
				t.Fatalf("missing provider diagnostic evidence: %+v", a.Manifest.ExecutionEvidence)
			}
			path := manifests.ReviewResultPath(a.Provider, a.Provider, a.AttemptID)
			key, err := artifacts.RunKey(result.RunID, path)
			if err != nil {
				t.Fatal(err)
			}
			var zipped bytes.Buffer
			if err := store.GetVerified(ctx, bucket, key, &zipped, a.ManifestSize, a.ManifestSHA256); err != nil {
				t.Fatal(err)
			}
			stored, err := manifests.DecodeReviewResult(zipped.Bytes())
			if err != nil || stored.Capture == nil {
				t.Fatalf("could not verify Review result: %v", err)
			}
			index := stored.Capture.Metadata
			final, _, err := agentoutput.DecodeSealedPart(stored.Capture.FinalPart)
			if err != nil || !index.Complete || index.NativeStarted == nil || index.NativeFinished == nil || index.NativeElapsedMS == nil || len(final.Records) == 0 {
				t.Fatalf("missing retained timing or native evidence: %v", err)
			}
			for _, record := range final.Records {
				if !reviewer.SafeDiagnostic(record.Data) || bytes.Contains(record.Data, []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")) {
					t.Fatal("unsafe evidence reached S3")
				}
			}
			keys, err := testevidence.ListKeys(ctx, client, bucket, artifacts.RunPrefix(result.RunID)+"/review/")
			if err != nil || !slices.Equal(keys, []string{key}) {
				t.Fatalf("unexpected Review objects: %q %v", keys, err)
			}
			t.Logf("one-reviewer local pipeline retained %q", keys)
			providerFailed := scenario == "malformed-provider" || scenario == "credential-payload"
			if providerFailed {
				want := "invalid_output"
				if scenario == "credential-payload" {
					want = "credential_detected"
				}
				if a.Manifest.Classification != want || a.Manifest.NativeOutput != nil || result.Publish == nil || result.Publish.Outcome != "failed" || hub.posts != 0 {
					t.Fatalf("unsafe/false-success provider outcome: class=%s failed=%v posts=%d err=%v", a.Manifest.Classification, result.Failed, hub.posts, runErr)
				}
			} else {
				if a.Manifest.Outcome != "success" || a.Manifest.NativeOutput == nil {
					t.Fatalf("provider failed: %v / %v", runErr, a.Err)
				}
				if !bytes.Equal(stored.NativeOutput, prose) {
					t.Fatal("native prose not retained exactly inside Review result")
				}
			}
			if scenario == "malformed-normalizer" {
				if result.Publish == nil || result.Publish.Outcome != "failed" || result.Consolidation == nil || result.Consolidation.Manifest.Outcome != "failed" || hub.posts != 0 {
					t.Fatalf("malformed normalization published or passed: %v", runErr)
				}
			}
			if !providerFailed && scenario != "malformed-normalizer" && (result.Consolidation == nil || result.Consolidation.Err != nil) {
				t.Fatalf("unexpected consolidation failure: %+v", result.Consolidation)
			}
			switch {
			case providerFailed:
				if a.NormalizationStatus != manifests.NormalizationSkippedNativeFailure {
					t.Fatalf("failed native review was normalized: %s", a.NormalizationStatus)
				}
			case scenario == "malformed-normalizer":
				if a.NormalizationStatus != manifests.NormalizationFailed || a.Normalization.ManifestSHA256 == "" {
					t.Fatalf("malformed Normalize was not an explicit committed failure: %s %v", a.NormalizationStatus, a.Normalization.Err)
				}
			default:
				e := a.Normalization.Manifest.ExecutionEvidence
				if a.NormalizationStatus != manifests.NormalizationRecorded || e == nil || !e.Complete {
					t.Fatalf("Normalize was not recorded with complete evidence: %s %+v %v", a.NormalizationStatus, e, a.Normalization.Err)
				}
				resultKey, err := artifacts.RunKey(result.RunID, a.Normalization.ManifestPath)
				if err != nil {
					t.Fatal(err)
				}
				var resultBody bytes.Buffer
				if err := store.GetVerified(ctx, bucket, resultKey, &resultBody, a.Normalization.ManifestSize, a.Normalization.ManifestSHA256); err != nil {
					t.Fatalf("Normalize result was not retained: %v", err)
				}
				captured, err := manifests.DecodeNormalizeResult(resultBody.Bytes())
				if err != nil || captured.Capture == nil || !captured.Capture.Metadata.Complete || len(captured.Capture.FinalPart) == 0 {
					t.Fatalf("Normalize capture was not retained in the result: %v", err)
				}
			}
			if scenario == "github-rejection" || scenario == "after-publication-crash" {
				if !result.Failed || result.PublishStageErr == nil {
					t.Fatal("publication failure was hidden")
				}
				hub.reject = false
			}
			if !providerFailed && scenario != "malformed-normalizer" {
				req, err := requestFromRun(bucket, result)
				if err != nil {
					t.Fatal(err)
				}
				// Retry from retained artifacts, with a fresh publisher (no identity cache).
				recovered, err := publish.Run(ctx, req, publish.Deps{Store: store, DB: db, Publisher: publish.NewGitHubPublisher(hub.run)})
				if err != nil || recovered.Publication == nil {
					t.Fatalf("publication recovery failed: %v", err)
				}
				wantPosts := 1
				if scenario == "github-rejection" {
					wantPosts = 2
				}
				if hub.posts != wantPosts || len(hub.reviews) != 1 {
					t.Fatal("retry duplicated or lost the review")
				}
				if scenario == "success" && (runErr != nil || result.Failed) {
					t.Fatalf("success failed: %v", runErr)
				}
				// Independent PR24 oracle: six distinct defects, exact wording and attribution,
				// no duplicated merge bar; every finding is off this README-only diff.
				if hub.request.CommitID != head || len(hub.request.Comments) != 0 || strings.Count(hub.request.Body, "Grok · grok-4.6 (primary)") != 6 || strings.Contains(hub.request.Body, "## Suggested merge bar") {
					t.Fatal("publication lost identity, attribution or scope")
				}
				for i := 1; i <= 6; i++ {
					if !strings.Contains(hub.request.Body, fmt.Sprintf("### %d.", i)) {
						t.Fatalf("lost defect %d", i)
					}
				}
				stored, err := db.ExistingPublication(ctx, result.RunID)
				if err != nil || stored == nil || stored.ReviewID != hub.id {
					t.Fatalf("publication history lost: %v", err)
				}
			}
			var count int
			if err := conn.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id=$1", result.RunID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 2
			if providerFailed {
				want = 1
			}
			if count != want {
				t.Fatalf("terminal history: got %d want %d", count, want)
			}
		})
	}
}

func writeHermeticFile(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func shellFixtureQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\"'\"'") + "'"
}

// Strict external CLI fixture. Unexpected operations fail; none fall through
// to real gh or a network endpoint. Git commands execute against local objects.
type hermeticGitHub struct {
	base, head string
	id         int64
	posts      int
	reject     bool
	request    publish.ReviewRequest
	reviews    []map[string]any
}

func (h *hermeticGitHub) run(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
	if name == "git" {
		opts.Env = append(opts.Env, "GIT_ALLOW_PROTOCOL=file")
		return githubcli.Run(ctx, name, args, opts)
	}
	if name != "gh" {
		return nil, fmt.Errorf("unexpected executable %s", name)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "graphql") {
		if strings.Contains(joined, "viewer") {
			return []byte(`{"data":{"viewer":{"login":"qualification-bot"}}}`), nil
		}
		return nil, errors.New("unexpected GraphQL query")
	}
	path, _, _ := strings.Cut(args[len(args)-1], "?")
	encode := func(v any) ([]byte, error) { return json.Marshal(v) }
	switch path {
	case "repos/acme/widget":
		return []byte(`{"id":1,"full_name":"acme/widget","default_branch":"main"}`), nil
	case "repos/acme/widget/pulls/3":
		return encode(map[string]any{"number": 3, "commits": 1, "title": "fixture", "body": "", "base": map[string]string{"sha": h.base, "ref": "main"}, "head": map[string]string{"sha": h.head, "ref": "feature"}})
	case "repos/acme/widget/pulls/3/reviews":
		if !slices.Contains(args, "POST") {
			return encode([][]map[string]any{h.reviews})
		}
		h.posts++
		if h.reject {
			return nil, &githubcli.CommandError{Name: "gh", Stderr: []byte(`HTTP 422 {"message":"Validation Failed","errors":[{"resource":"PullRequestReviewComment","field":"line","code":"invalid"}]}`)}
		}
		if err := json.Unmarshal(opts.Stdin, &h.request); err != nil {
			return nil, err
		}
		if h.request.CommitID != h.head || h.request.Body == "" {
			return nil, errors.New("invalid submitted review")
		}
		review := map[string]any{"id": h.id, "html_url": fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", h.id), "commit_id": h.head, "user": map[string]string{"login": "qualification-bot"}, "state": "CHANGES_REQUESTED", "submitted_at": "2026-09-09T00:00:00Z", "body": h.request.Body}
		h.reviews = append(h.reviews, review)
		return encode(review)
	default:
		return nil, fmt.Errorf("unexpected GitHub request %s", path)
	}
}
