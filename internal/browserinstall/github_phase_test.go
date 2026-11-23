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
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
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
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestGitHubPhaseResumesSameReleaseBeforeAndAfterCompletion(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("lifecycle=%t", enabled), func(t *testing.T) { testGitHubPhaseRetry(t, enabled) })
	}
}

func testGitHubPhaseRetry(t *testing.T, lifecycleEnabled bool) {
	parameters := map[string]any{"ReleaseID": map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"} {
		parameters[key] = map[string]string{"Type": "String"}
	}
	bundle := install.Bundle{Version: "v1.2.3", Images: map[string]string{}, PreparedImages: map[string]string{}, NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID()}
	for _, target := range install.Targets {
		bundle.Images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
		parts := strings.Split(target, "-")
		for i, part := range parts {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
		parameters[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
	}
	for _, target := range install.NativeTargets {
		bundle.PreparedImages[target] = "sha256:" + strings.Repeat("a", 64)
	}
	template, _ := json.Marshal(map[string]any{"Parameters": parameters, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Resources": map[string]any{"Endpoint": map[string]string{"Type": "AWS::Lambda::Function"}}})
	bundle.AssetsTemplate, bundle.ApplicationTemplate, bundle.BootstrapTemplate = template, template, template
	if lifecycleEnabled {
		bundle.LifecycleTemplate = template
	}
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
		management.ConfigParameter:              `{"synthetic":"existing-connected-configuration"}`,
	}

	var store lifecycle.Store
	var api *dynamodb.Client
	dynamoEndpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if lifecycleEnabled {
		if dynamoEndpoint == "" {
			t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
		}
		if !strings.HasPrefix(dynamoEndpoint, "http://127.0.0.1:") {
			t.Fatal("DynamoDB test endpoint must be loopback")
		}
		api = dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(dynamoEndpoint) })
		table := fmt.Sprintf("mar-pr137-browser-test-%d", time.Now().UnixNano())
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
		controls, _ := json.Marshal(lifecycleOutput{URL: "https://lifecycle.example", Table: table, Cache: "cache", Key: "key", ControllerDigest: strings.Repeat("c", 64), Replay: "replay"})
		values["/multi-agent-reviewer/lifecycle/outputs"] = string(controls)
		values[management.ConfigParameter] = `{"client_id":"client","client_secret":"synthetic","owner":{"id":77,"login":"approved-admin","type":"User"},"generation":"` + strings.Repeat("g", 43) + `"}`
		values[management.OutputsParameter] = `{"url":"https://dashboard.example"}`
	}
	var mu sync.Mutex
	phase := "bootstrap"
	appConfigured := true
	stackReads := 0
	sourceDrift := false
	completionMode := ""
	completionReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		target := r.Header.Get("X-Amz-Target")
		if strings.HasPrefix(target, "AmazonSSM.") {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			var request struct {
				Name, Value string
				Names       []string
				Overwrite   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			switch {
			case strings.HasSuffix(target, ".GetParameter"):
				value, ok := values[request.Name]
				if !ok {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Name": request.Name, "Value": value}})
			case strings.HasSuffix(target, ".GetParameters"):
				params := []map[string]string{}
				for _, name := range request.Names {
					if value, ok := values[name]; ok {
						params = append(params, map[string]string{"Name": name, "Value": value})
					}
				}
				json.NewEncoder(w).Encode(map[string]any{"Parameters": params})
			case strings.HasSuffix(target, ".GetParametersByPath"):
				fmt.Fprint(w, `{"Parameters":[]}`)
			case strings.HasSuffix(target, ".PutParameter"):
				if _, exists := values[request.Name]; exists && !request.Overwrite {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterAlreadyExists"}`)
					return
				}
				values[request.Name] = request.Value
				fmt.Fprint(w, `{"Version":1}`)
			default:
				t.Errorf("unexpected SSM operation: %s", target)
				w.WriteHeader(400)
			}
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/release.json") {
			w.Write(raw)
			return
		}
		r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		switch r.Form.Get("Action") {
		case "GetCallerIdentity":
			fmt.Fprint(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:role/fixture</Arn><UserId>fixture</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
		case "DescribeChangeSet":
			fmt.Fprintf(w, `<DescribeChangeSetResponse><DescribeChangeSetResult><ChangeSetId>native-completion</ChangeSetId><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/fixture</StackId><Status>CREATE_COMPLETE</Status><ExecutionStatus>EXECUTE_IN_PROGRESS</ExecutionStatus><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member><member><Key>mar:release-id</Key><Value>%s</Value></member></Tags></DescribeChangeSetResult></DescribeChangeSetResponse>`, release, release)
		case "GetTemplate":
			fmt.Fprint(w, `<GetTemplateResponse><GetTemplateResult><TemplateBody>{"Resources":{"Endpoint":{"Type":"AWS::Lambda::Function"}}}</TemplateBody></GetTemplateResult></GetTemplateResponse>`)
		case "ListStackResources":
			fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><LogicalResourceId>Endpoint</LogicalResourceId><ResourceType>AWS::Lambda::Function</ResourceType><PhysicalResourceId>retained-function</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`)
		case "DescribeStacks":
			stackReads++
			if lifecycleEnabled && strings.Contains(r.Form.Get("StackName"), "MarAssets") {
				fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MarAssets</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/fixture</StackId><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Outputs><member><OutputKey>Bucket</OutputKey><OutputValue>bucket</OutputValue></member><member><OutputKey>RepositoryName</OutputKey><OutputValue>images</OutputValue></member></Outputs><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, release)
				return
			}
			output := "<member><OutputKey>ManagementAuthTable</OutputKey><OutputValue>auth-table</OutputValue></member>"
			if phase == "" {
				output += `<member><OutputKey>FixtureStateMachineArn</OutputKey><OutputValue>fixture-workflow</OutputValue></member>`
			}
			if phase != "" {
				output += `<member><OutputKey>InstallPhase</OutputKey><OutputValue>` + phase + `</OutputValue></member>`
			}
			response := fmt.Sprintf(`<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MultiAgentReviewer</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/fixture</StackId><StackStatus>UPDATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member><member><Key>mar:release-id</Key><Value>%s</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member><member><ParameterKey>GitHubAppId</ParameterKey><ParameterValue>123</ParameterValue></member><member><ParameterKey>GitHubInstallationId</ParameterKey><ParameterValue>456</ParameterValue></member></Parameters><Outputs>%s<member><OutputKey>ManagementUrl</OutputKey><OutputValue>https://dashboard.example/</OutputValue></member><member><OutputKey>WebhookUrl</OutputKey><OutputValue>https://webhook.example/</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, release, release, output)
			if !appConfigured {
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
					response = strings.Replace(response, "</Outputs>", "<member><OutputKey>FixtureStateMachineArn</OutputKey><OutputValue>fixture-workflow</OutputValue></member></Outputs>", 1)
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
	}))
	defer server.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	if lifecycleEnabled {
		t.Setenv("AWS_ENDPOINT_URL_DYNAMODB", dynamoEndpoint)
	}
	t.Setenv("MAR_INSTALL_EXECUTION", "")
	t.Setenv("CODEBUILD_BUILD_ID", "")
	endpoint, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		dynamoURL, _ := url.Parse(dynamoEndpoint)
		if r.URL.Host != endpoint.Host && (!lifecycleEnabled || r.URL.Host != dynamoURL.Host) {
			return nil, fmt.Errorf("fixture refuses external request to %s", r.URL.Host)
		}
		return original.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	if !lifecycleEnabled {
		mu.Lock()
		appConfigured = false
		credentials := make(map[string]string)
		for _, name := range []string{githubonboarding.PrivateKeyParameter, githubonboarding.WebhookSecretParameter, management.ConfigParameter} {
			credentials[name] = values[name]
			delete(values, name)
		}
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := Run(ctx, Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "github", CacheBucket: "control-cache"})
		cancel()
		mu.Lock()
		var progress githubonboarding.BrowserProgress
		decodeErr := json.Unmarshal([]byte(values[githubonboarding.SetupPrefix+"progress"]), &progress)
		connected := values[githubonboarding.SetupPrefix+"github-connected"]
		appConfigured = true
		for name, value := range credentials {
			values[name] = value
		}
		mu.Unlock()
		if err != nil || decodeErr != nil || progress.Phase != string(githubonboarding.AwaitingAppApproval) || connected != "" {
			t.Fatalf("worker must exit successfully at App approval: phase=%s connected=%t errors=%v/%v", progress.Phase, connected != "", err, decodeErr)
		}
	}
	phases := []string{"bootstrap", ""}
	if lifecycleEnabled {
		phases = []string{"bootstrap", "join-stable", "join-ManagementUrl", "join-WebhookUrl", "join-ManagementAuthTable", "join-ready-drift", "complete", "history", "held", "drift"}
	}
	var retained lifecycle.State
	for _, nextPhase := range phases {
		if strings.HasPrefix(nextPhase, "join-") {
			before, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			mu.Lock()
			completionMode = strings.TrimPrefix(nextPhase, "join-")
			completionReads = 0
			values["/multi-agent-reviewer/setup/complete"] = `"` + release + `"`
			mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			e = Run(ctx, Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "complete", CacheBucket: "control-cache"})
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
			mu.Lock()
			completionMode = ""
			mu.Unlock()
			continue
		}
		if lifecycleEnabled && nextPhase == "complete" {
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
		if lifecycleEnabled && (nextPhase == "history" || nextPhase == "held") {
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
		if lifecycleEnabled && nextPhase != "bootstrap" {
			var e error
			retained, e = store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
		}
		mu.Lock()
		phase = nextPhase
		if lifecycleEnabled && nextPhase != "bootstrap" {
			phase = ""
			sourceDrift = nextPhase == "drift"
			var controls lifecycleOutput
			json.Unmarshal([]byte(values["/multi-agent-reviewer/lifecycle/outputs"]), &controls)
			controls.ControllerDigest = strings.Repeat("d", 64)
			raw, _ := json.Marshal(controls)
			values["/multi-agent-reviewer/lifecycle/outputs"] = string(raw)
		}
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := Run(ctx, Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "github", CacheBucket: "control-cache"})
		cancel()
		if nextPhase == "drift" {
			if err == nil {
				t.Fatal("changed endpoint accepted")
			}
		} else if err != nil {
			t.Fatalf("github phase with InstallPhase=%q: %v", nextPhase, err)
		}
		if lifecycleEnabled && nextPhase != "bootstrap" {
			after, e := store.Read(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			if !reflect.DeepEqual(after, retained) {
				t.Fatalf("retry changed retained source/controller/schema/gates/operation: before=%+v after=%+v", retained, after)
			}
			if nextPhase == "history" || nextPhase == "held" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				readyErr := Run(ctx, Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Phase: "complete", CacheBucket: "control-cache"})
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
				history, e := api.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("operation/retained-operation"), ConsistentRead: aws.Bool(true)})
				if e != nil || len(history.Item) == 0 {
					t.Fatalf("operation history lost: %v", e)
				}
			}
		}
		if nextPhase == "drift" || nextPhase == "history" || nextPhase == "held" {
			continue
		}
		mu.Lock()
		connected := values["/multi-agent-reviewer/setup/github-connected"]
		var progress githubonboarding.BrowserProgress
		json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress)
		mu.Unlock()
		if connected != `"`+release+`"` || progress.Phase != "confirm_installation" {
			t.Fatalf("GitHub checkpoint not bound to native release: connected=%s phase=%s", connected, progress.Phase)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !lifecycleEnabled && stackReads != 3 {
		t.Fatalf("expected App preparation, native bootstrap and completed retry reads, got %d", stackReads)
	}
	if values[githubonboarding.PrivateKeyParameter] != privateKey {
		t.Fatal("retry overwrote existing GitHub credentials")
	}
}
