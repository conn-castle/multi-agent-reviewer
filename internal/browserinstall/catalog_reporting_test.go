package browserinstall

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
)

type catalogReportHTTP func(*http.Request) (*http.Response, error)

func (f catalogReportHTTP) Do(r *http.Request) (*http.Response, error)        { return f(r) }
func (f catalogReportHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSetupReportingReadsInstalledLifecycleCatalog(t *testing.T) {
	const installed = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const source = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const appStack = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1"
	const controlStack = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewerLifecycle/1"
	const custom = "https://fixture.example/releases"
	for _, tc := range []struct {
		name                                            string
		missing, duplicate, empty, appBusy, appMismatch bool
	}{
		{name: "control catalog"}, {name: "application busy", appBusy: true}, {name: "application release differs", appMismatch: true},
		{name: "missing catalog parameter", missing: true}, {name: "duplicate native catalog", duplicate: true}, {name: "empty native catalog", empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, _ := json.Marshal(lifecycle.State{Binding: lifecycle.Binding{Account: "123456789012", AppStack: appStack, Installed: installed, Version: "v1.0.0"}, AdmissionOpen: true})
			controls := `{"url":"https://controls.example","table":"lifecycle","cache":"cache","key":"key"}`
			catalogRead := ""
			appReads, inventoryReads := 0, 0
			cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1}
			cfg.HTTPClient = catalogReportHTTP(func(r *http.Request) (*http.Response, error) {
				body, status, contentType := "{}", 200, "application/x-amz-json-1.0"
				switch r.Header.Get("X-Amz-Target") {
				case "AmazonSSM.GetParameter":
					raw, _ := json.Marshal(map[string]any{"Parameter": map[string]string{"Value": controls}})
					body = string(raw)
				case "DynamoDB_20120810.GetItem":
					raw, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(raw), "availability") {
						encoded, _ := json.Marshal(map[string]any{"Item": map[string]any{"data": map[string]string{"S": string(state)}}})
						body = string(encoded)
					}
				case "DynamoDB_20120810.Query":
					body = `{"Count":0}`
				case "DynamoDB_20120810.TransactWriteItems":
					status = 400
					body = `{"__type":"ValidationException","message":"test stops availability persistence"}`
				default:
					_ = r.ParseForm()
					switch r.Form.Get("Action") {
					case "DescribeStacks":
						name, id, release, stackStatus, catalog := "MultiAgentReviewerLifecycle", controlStack, source, "CREATE_COMPLETE", custom
						outputs := `<member><OutputKey>LifecycleTable</OutputKey><OutputValue>lifecycle</OutputValue></member><member><OutputKey>LifecycleCache</OutputKey><OutputValue>cache</OutputValue></member><member><OutputKey>LifecycleKey</OutputKey><OutputValue>key</OutputValue></member>`
						if r.Form.Get("StackName") == appStack {
							appReads++
							name, id, release, catalog = "MultiAgentReviewer", appStack, installed, "https://different-app.example/releases"
							outputs = ""
							if tc.appBusy {
								stackStatus = "UPDATE_IN_PROGRESS"
							}
							if tc.appMismatch {
								release = source
							}
						}
						parameter := fmt.Sprintf(`<member><ParameterKey>CatalogURL</ParameterKey><ParameterValue>%s</ParameterValue></member>`, catalog)
						if tc.missing {
							parameter = ""
						}
						if tc.empty {
							parameter = `<member><ParameterKey>CatalogURL</ParameterKey><ParameterValue></ParameterValue></member>`
						}
						if tc.duplicate {
							parameter += parameter
						}
						contentType = "text/xml"
						body = fmt.Sprintf(`<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>%s</StackId><StackStatus>%s</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member>%s</Parameters><Outputs><member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member>%s</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, name, id, stackStatus, release, parameter, release, outputs)
					case "ListStackResources":
						inventoryReads++
						contentType = "text/xml"
						body = `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`
					default:
						if r.Method != http.MethodGet {
							return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
						}
						catalogRead = r.URL.String()
						status = 503
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			// This is a serial test. Cleanup restores the transport before parallel
			// tests can run; both AWS and catalog transports are intercepted.
			previous := http.DefaultTransport
			http.DefaultTransport = cfg.HTTPClient.(catalogReportHTTP)
			t.Cleanup(func() { http.DefaultTransport = previous })
			err := reportLifecycle(context.Background(), cfg, ssm.NewFromConfig(cfg), nil)
			if err == nil {
				t.Fatal("test must stop before GitHub/license interaction")
			}
			if tc.missing && err.Error() != "setup reporting lifecycle CatalogURL is missing" {
				t.Fatalf("missing catalog: %v", err)
			}
			want := custom
			if tc.missing || tc.empty || tc.duplicate {
				want = ""
			}
			if catalogRead != want {
				t.Fatalf("setup reporting fetched %q, want lifecycle catalog %q", catalogRead, want)
			}
			if appReads != 0 || inventoryReads != 0 {
				t.Fatalf("reporting depended on application state/inventory: app=%d inventory=%d", appReads, inventoryReads)
			}
		})
	}
}

func TestReadAndReportLifecycleAllowsZeroKMSFreshInstall(t *testing.T) {
	const installed = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const appStack = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1"
	const controlStack = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewerLifecycle/1"
	for _, tc := range []struct {
		name           string
		controlsKey    string
		lifecycleKeyOp string
		wantInvalid    bool
		wantMismatch   bool
	}{
		{name: "none sentinel with absent output", controlsKey: "none"},
		{name: "empty key fails closed", controlsKey: "", wantInvalid: true},
		{name: "none sentinel rejects unexpected output", controlsKey: "none", lifecycleKeyOp: `<member><OutputKey>LifecycleKey</OutputKey><OutputValue>arn:aws:kms:us-east-1:123456789012:key/stray</OutputValue></member>`, wantMismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, _ := json.Marshal(lifecycle.State{Binding: lifecycle.Binding{Account: "123456789012", AppStack: appStack, Installed: installed, Version: "v1.0.0"}, AdmissionOpen: true})
			controls, _ := json.Marshal(lifecycleOutput{URL: "https://controls.example", Table: "lifecycle", Cache: "cache", Key: tc.controlsKey})
			cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1}
			cfg.HTTPClient = catalogReportHTTP(func(r *http.Request) (*http.Response, error) {
				body, status, contentType := "{}", 200, "application/x-amz-json-1.0"
				switch r.Header.Get("X-Amz-Target") {
				case "AmazonSSM.GetParameter":
					raw, _ := json.Marshal(map[string]any{"Parameter": map[string]string{"Value": string(controls)}})
					body = string(raw)
				case "DynamoDB_20120810.GetItem":
					raw, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(raw), "availability") {
						encoded, _ := json.Marshal(map[string]any{"Item": map[string]any{"data": map[string]string{"S": string(state)}}})
						body = string(encoded)
					}
				case "DynamoDB_20120810.Query":
					body = `{"Count":0}`
				case "DynamoDB_20120810.TransactWriteItems":
					status = 400
					body = `{"__type":"ValidationException","message":"stop"}`
				default:
					_ = r.ParseForm()
					if r.Form.Get("Action") == "DescribeStacks" {
						contentType = "text/xml"
						outputs := `<member><OutputKey>LifecycleTable</OutputKey><OutputValue>lifecycle</OutputValue></member><member><OutputKey>LifecycleCache</OutputKey><OutputValue>cache</OutputValue></member>` + tc.lifecycleKeyOp
						body = fmt.Sprintf(`<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MultiAgentReviewerLifecycle</StackName><StackId>%s</StackId><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><OutputValue/><ParameterValue>%s</ParameterValue></member><member><ParameterKey>CatalogURL</ParameterKey><ParameterValue>https://fixture.example/releases</ParameterValue></member></Parameters><Outputs><member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member>%s</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, controlStack, installed, installed, outputs)
					} else {
						status = 503
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			previous := http.DefaultTransport
			http.DefaultTransport = cfg.HTTPClient.(catalogReportHTTP)
			t.Cleanup(func() { http.DefaultTransport = previous })
			out, err := readLifecycle(context.Background(), ssm.NewFromConfig(cfg))
			if tc.wantInvalid {
				if err == nil {
					t.Fatalf("expected readLifecycle to reject invalid empty key, got out=%+v", out)
				}
				return
			}
			if err != nil || out.Key != tc.controlsKey {
				t.Fatalf("readLifecycle: out=%+v err=%v", out, err)
			}
			err = reportLifecycle(context.Background(), cfg, ssm.NewFromConfig(cfg), nil)
			if tc.wantMismatch {
				if err == nil || !strings.Contains(err.Error(), "differs from the retained controls") {
					t.Fatalf("expected identity mismatch error, got %v", err)
				}
			} else if err == nil || strings.Contains(err.Error(), "differs from the retained controls") || strings.Contains(err.Error(), "outputs are invalid") {
				t.Fatalf("unexpected lifecycle identity/outputs failure: %v", err)
			}
		})
	}
}
