package browserinstall

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestGitHubPhaseResumesSameReleaseBeforeAndAfterCompletion(t *testing.T) {
	testGitHubPhase(t, false)
}

func TestGitHubPhaseExitsAtAppApprovalWithLifecycleConfigured(t *testing.T) {
	testGitHubPhase(t, true)
}

func testGitHubPhase(t *testing.T, appApproval bool) {
	t.Helper()
	bundle, archives := testBundle(t)
	raw, _ := json.Marshal(bundle)
	release := bundle.ID()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	cache, _ := json.Marshal(Cache{InstallerInterface: 5, Bucket: "control-cache", Release: release, WorkerKey: "worker", ManifestKey: "release.json", WorkerSHA: bundle.NativeWorkerSHA, ReleaseSHA: fmt.Sprintf("%x", sha256.Sum256(raw))})
	values := map[string]string{
		"/multi-agent-reviewer/setup/identity":  `{"account":"123456789012","region":"us-east-1","admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`,
		"/multi-agent-reviewer/setup/cache":     string(cache),
		"/multi-agent-reviewer/setup/selection": `{"id":9,"login":"approved-org","type":"Organization"}`,
		githubonboarding.PrivateKeyParameter:    privateKey,
		githubonboarding.WebhookSecretParameter: "synthetic-webhook-secret",
		managementconfig.ConfigParameter:        `{"synthetic":"existing-connected-configuration"}`,
	}

	var store lifecycle.Store
	var dynamoEndpoint string
	table := "configured-lifecycle"
	if !appApproval {
		dynamoEndpoint = os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
		table = fmt.Sprintf("mar-browser-test-%d", time.Now().UnixNano())

		if dynamoEndpoint == "" {
			t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
		}
		if !strings.HasPrefix(dynamoEndpoint, "http://127.0.0.1:") {
			t.Fatal("DynamoDB test endpoint must be loopback")
		}
		api := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(dynamoEndpoint) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err = api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dt.BillingModePayPerRequest, KeySchema: []dt.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dt.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dt.KeyTypeRange}}, AttributeDefinitions: []dt.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dt.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dt.ScalarAttributeTypeS}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := api.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(table)}); err != nil {
				t.Errorf("retire exact owned fixture: %v", err)
			}
		})
		store = lifecycle.Store{API: api, Table: table}
	}
	controls, _ := json.Marshal(lifecycleOutput{URL: "https://lifecycle.example", Table: table, Cache: "cache", Key: "key", ControllerDigest: strings.Repeat("c", 64), Replay: "replay"})
	values["/multi-agent-reviewer/lifecycle/outputs"] = string(controls)
	values[managementconfig.ConfigParameter] = `{"client_id":"client","client_secret":"synthetic","owner":{"id":77,"login":"approved-admin","type":"User"},"generation":"` + strings.Repeat("g", 43) + `"}`
	values[managementconfig.OutputsParameter] = `{"url":"https://dashboard.example"}`
	if appApproval {
		for _, name := range []string{githubonboarding.PrivateKeyParameter, githubonboarding.WebhookSecretParameter, managementconfig.ConfigParameter} {
			delete(values, name)
		}
	}

	phase := "bootstrap"
	sourceDrift := false
	completionMode := ""
	completionReads := 0
	awsServer := fakeAWS{values: values, role: "fixture", manifest: raw, release: release, allowBulkReads: true,
		other: func(w http.ResponseWriter, r *http.Request) {
			target := r.Header.Get("X-Amz-Target")
			if appApproval && strings.HasPrefix(target, "DynamoDB") {
				t.Error("App approval reached lifecycle binding")
				w.WriteHeader(400)
				return
			}
			switch r.Form.Get("Action") {
			case "DescribeChangeSet":
				fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><ChangeSetId>native-completion</ChangeSetId><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/fixture</StackId><Status>CREATE_COMPLETE</Status><ExecutionStatus>EXECUTE_IN_PROGRESS</ExecutionStatus><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags></DescribeChangeSetResult></DescribeChangeSetResponse>`, release)
			case "DescribeStacks":
				response := applicationStack(release, phase, "https://dashboard.example/")
				if appApproval {
					response = strings.ReplaceAll(response, "<ParameterValue>123</ParameterValue>", "<ParameterValue>0</ParameterValue>")
					response = strings.ReplaceAll(response, "<ParameterValue>456</ParameterValue>", "<ParameterValue>0</ParameterValue>")
				}
				if completionMode != "" {
					completionReads++
					if completionReads < 4 {
						response = strings.ReplaceAll(response, "UPDATE_COMPLETE", "UPDATE_IN_PROGRESS")
						response = strings.Replace(response, "</StackStatus>", "</StackStatus><ChangeSetId>native-completion</ChangeSetId>", 1)
						a, z := strings.Index(response, "<Outputs>"), strings.Index(response, "</Outputs>")
						response = response[:a] + "<Outputs>" + response[z:]
					} else {
						response = strings.ReplaceAll(response, "<OutputValue>bootstrap</OutputValue>", "<OutputValue>complete</OutputValue>")
						switch completionMode {
						case "ManagementUrl":
							response = strings.ReplaceAll(response, "https://dashboard.example/", "https://changed.example/")
						case "WebhookUrl":
							response = strings.ReplaceAll(response, "https://webhook.example/", "https://changed.example/")
						case "ready-drift":
							if completionReads >= 5 {
								response = strings.ReplaceAll(response, "auth-table", "changed-table")
							}
						case "ManagementAuthTable":
							response = strings.ReplaceAll(response, "auth-table", "changed-table")
						}
					}
				}
				if sourceDrift {
					response = strings.ReplaceAll(response, "https://webhook.example/", "https://foreign.example/")
				}
				fmt.Fprint(w, response)
			default:
				t.Errorf("unexpected AWS mutation/request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(400)
			}
		},
	}
	t.Setenv("AWS_ENDPOINT_URL_DYNAMODB", dynamoEndpoint)
	t.Setenv("CODEBUILD_BUILD_ID", "")
	endpoint, _ := url.Parse(awsServer.start(t))
	original := http.DefaultTransport
	http.DefaultTransport = testevidence.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		dynamoURL, _ := url.Parse(dynamoEndpoint)
		if r.URL.Host != endpoint.Host && (appApproval || r.URL.Host != dynamoURL.Host) {
			return nil, fmt.Errorf("fixture refuses external request to %s", r.URL.Host)
		}
		return original.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	if appApproval {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := Run(ctx, Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "github", CacheBucket: "control-cache"})
		awsServer.mu.Lock()
		defer awsServer.mu.Unlock()
		var progress githubonboarding.BrowserProgress
		decodeErr := json.Unmarshal([]byte(values[githubonboarding.SetupPrefix+"progress"]), &progress)
		if err != nil || decodeErr != nil || progress.Phase != string(githubonboarding.AwaitingAppApproval) ||
			progress.Release != release || values[githubonboarding.SetupPrefix+"onboarding"] == "" ||
			values[githubonboarding.SetupPrefix+"github-connected"] != "" {
			t.Fatalf("wrong App approval checkpoint: phase=%s errors=%v / %v", progress.Phase, err, decodeErr)
		}
		return
	}
	phases := []string{"bootstrap", "join-stable", "join-ManagementUrl", "join-WebhookUrl", "join-ManagementAuthTable", "join-ready-drift", "complete", "history", "held", "drift"}
	var retained lifecycle.State
	for _, nextPhase := range phases {
		if strings.HasPrefix(nextPhase, "join-") {
			before, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			awsServer.mu.Lock()
			completionMode = strings.TrimPrefix(nextPhase, "join-")
			completionReads = 0
			values["/multi-agent-reviewer/setup/complete"] = `"` + release + `"`
			awsServer.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			e = Run(ctx, Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "complete", CacheBucket: "control-cache"})
			cancel()
			want := "bootstrap_endpoint_changed"
			if nextPhase == "join-ready-drift" {
				want = "lifecycle initial binding changed before setup completion"
			}
			if nextPhase == "join-stable" {
				want = "fresh installation has no confirmed schema receipt"
			}
			var native *install.Error
			if nextPhase == "join-stable" || nextPhase == "join-ready-drift" {
				if e == nil || !strings.Contains(e.Error(), want) {
					t.Fatalf("stable join did not reach schema verification: %v", e)
				}
			} else if !errors.As(e, &native) || native.Reason != want {
				t.Fatalf("changed permanent binding accepted at Run: %v", e)
			}
			after, e := store.Read(context.Background())
			if e != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("completion changed durable setup record: %v", e)
			}
			awsServer.mu.Lock()
			completionMode = ""
			awsServer.mu.Unlock()
			continue
		}
		if nextPhase == "complete" {
			prior, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			if !prior.Binding.Setup || prior.Binding.Schema != "" {
				t.Fatal("initial GitHub binding must be setup")
			}
			next := prior
			next.Binding.Setup = false
			next.Binding.Schema = "verified-schema"
			next.AdmissionOpen = true
			next.AdmissionEpoch = 1
			if e = store.Save(context.Background(), prior, next); e != nil {
				t.Fatal(e)
			}
		}
		if nextPhase == "history" || nextPhase == "held" {
			prior, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			next := prior
			next.Operation = &lifecycle.Operation{ID: "retained-operation", Phase: "complete", Step: "resume"}
			if nextPhase == "held" {
				next.Operation.ID = "active-operation"
				next.Operation.Phase = "checks_failed"
				next.Operation.Step = "check"
				next.AdmissionOpen = false
				next.WritersOpen = false
				next.AdmissionEpoch = 7
			}
			if e = store.Save(context.Background(), prior, next); e != nil {
				t.Fatal(e)
			}
		}
		if nextPhase != "bootstrap" {
			var e error
			retained, e = store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
		}
		awsServer.mu.Lock()
		phase = nextPhase
		if nextPhase != "bootstrap" {
			phase = ""
			sourceDrift = nextPhase == "drift"
			var controls lifecycleOutput
			json.Unmarshal([]byte(values["/multi-agent-reviewer/lifecycle/outputs"]), &controls)
			controls.ControllerDigest = strings.Repeat("d", 64)
			raw, _ := json.Marshal(controls)
			values["/multi-agent-reviewer/lifecycle/outputs"] = string(raw)
		}
		awsServer.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := Run(ctx, Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "github", CacheBucket: "control-cache"})
		cancel()
		if nextPhase == "drift" {
			if err == nil {
				t.Fatal("changed endpoint accepted")
			}
		} else if err != nil {
			t.Fatalf("github phase with InstallPhase=%q: %v", nextPhase, err)
		}
		if nextPhase != "bootstrap" {
			after, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			if !reflect.DeepEqual(after, retained) {
				t.Fatalf("retry changed retained source/controller/schema/gates/operation: before=%+v after=%+v", retained, after)
			}
			if nextPhase == "history" || nextPhase == "held" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				readyErr := Run(ctx, Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "complete", CacheBucket: "control-cache"})
				cancel()
				if readyErr == nil || !strings.Contains(readyErr.Error(), "private initial account-link authorization is unavailable") {
					t.Fatalf("completed retry failed before account-link gate: %v", readyErr)
				}
				afterReady, e := store.Read(context.Background())
				if e != nil || !reflect.DeepEqual(afterReady, retained) {
					t.Fatalf("ready retry changed retained lifecycle state: %v", e)
				}
			}
			if nextPhase == "history" || nextPhase == "held" || nextPhase == "drift" {
				history, e := store.API.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("operation/retained-operation"), ConsistentRead: aws.Bool(true)})
				if e != nil || len(history.Item) == 0 {
					t.Fatalf("operation history lost: %v", e)
				}
			}
		}
		if nextPhase == "drift" || nextPhase == "history" || nextPhase == "held" {
			continue
		}
		awsServer.mu.Lock()
		connected := values["/multi-agent-reviewer/setup/github-connected"]
		var progress githubonboarding.BrowserProgress
		json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress)
		awsServer.mu.Unlock()
		if connected != `"`+release+`"` || progress.Phase != "confirm_installation" {
			t.Fatalf("GitHub checkpoint not bound to native release: connected=%s phase=%s", connected, progress.Phase)
		}
	}
	awsServer.mu.Lock()
	defer awsServer.mu.Unlock()
	if values[githubonboarding.PrivateKeyParameter] != privateKey {
		t.Fatal("retry overwrote existing GitHub credentials")
	}
}
