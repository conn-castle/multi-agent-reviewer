package browserinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

// All service requests terminate in this transport; no socket or live AWS call.
func bindingTestConfig(t *testing.T, b install.Bundle, ids map[string]string, describe func(string) (string, error)) (aws.Config, *ssm.Client, *[]string) {
	t.Helper()
	calls := []string{}
	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", ""), RetryMaxAttempts: 1}
	cfg.HTTPClient = &http.Client{Transport: testevidence.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		contentType, body := "text/xml", ""
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonSSM.GetParameter":
			contentType = "application/x-amz-json-1.1"
			body = `{"Parameter":{"Value":"{\"url\":\"https://controls.example\",\"table\":\"lifecycle\",\"cache\":\"cache\",\"key\":\"key\"}"}}`
		case "AmazonSSM.GetParameters":
			contentType = "application/x-amz-json-1.1"
			body = `{"Parameters":[{"Name":"` + managementconfig.ConfigParameter + `","Value":"{\"client_id\":\"synthetic\",\"client_secret\":\"synthetic\",\"owner\":{\"id\":77,\"login\":\"owner\",\"type\":\"User\"},\"generation\":\"` + strings.Repeat("g", 43) + `\"}"},{"Name":"` + managementconfig.OutputsParameter + `","Value":"{\"url\":\"https://dashboard.example\"}"}]}`
		default:
			if strings.HasPrefix(r.Header.Get("X-Amz-Target"), "DynamoDB_") {
				calls = append(calls, "unexpected-state-request")
				return nil, errors.New("test refuses lifecycle state access")
			}
			if e := r.ParseForm(); e != nil {
				return nil, e
			}
			action, name := r.Form.Get("Action"), r.Form.Get("StackName")
			calls = append(calls, action+":"+name)
			switch action {
			case "DescribeStacks":
				if describe != nil {
					var e error
					body, e = describe(name)
					if e != nil {
						return nil, e
					}
				}
				if body == "" {
					stackName := "MultiAgentReviewer"
					if strings.Contains(name, "MarAssets") {
						stackName = "MarAssets"
					}
					parameters := ""
					for _, key := range []string{"GitHubAppId", "GitHubInstallationId"} {
						if v, ok := ids[key]; ok {
							parameters += fmt.Sprintf("<member><ParameterKey>%s</ParameterKey><ParameterValue>%s</ParameterValue></member>", key, v)
						}
					}
					body = fmt.Sprintf(`<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/fixture</StackId><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member>%s</Parameters></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, stackName, stackName, b.ID(), parameters)
				}
			case "ListStackResources":
				body = `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`
			default:
				return nil, fmt.Errorf("unexpected native operation %s", action)
			}
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	return cfg, ssm.NewFromConfig(cfg), &calls
}

func TestBindLifecycleRejectsInvalidIDParametersBeforeStateAccess(t *testing.T) {
	for _, parameter := range []string{"GitHubAppId", "GitHubInstallationId"} {
		for _, value := range []string{"invalid-private-value", "9223372036854775808"} {
			for _, ready := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/ready=%t", parameter, value, ready), func(t *testing.T) {
					b := install.Bundle{Version: "v1.2.3"}
					ids := map[string]string{"GitHubAppId": "123", "GitHubInstallationId": "456"}
					ids[parameter] = value
					cfg, p, calls := bindingTestConfig(t, b, ids, nil)
					err := BindLifecycle(context.Background(), cfg, p, b, ready)
					if err == nil || !strings.Contains(err.Error(), parameter) {
						t.Fatalf("missing parameter-name context: %v", err)
					}
					if strings.Contains(err.Error(), value) {
						t.Fatalf("parameter value disclosed: %v", err)
					}
					for _, call := range *calls {
						if call == "unexpected-state-request" {
							t.Fatal("invalid ID reached lifecycle state")
						}
					}
				})
			}
		}
	}
}

func TestBindLifecyclePreservesFirstStackLookupFailure(t *testing.T) {
	for _, stack := range []string{"MultiAgentReviewer", "MarAssets"} {
		for _, mode := range []string{"transport", "empty", "multiple"} {
			t.Run(stack+"/"+mode, func(t *testing.T) {
				cause := errors.New("synthetic first DescribeStacks failure")
				b := install.Bundle{Version: "v1.2.3"}
				cfg, p, calls := bindingTestConfig(t, b, map[string]string{"GitHubAppId": "123", "GitHubInstallationId": "456"}, func(name string) (string, error) {
					if name != stack {
						return "", nil
					}
					if mode == "transport" {
						return "", cause
					}
					members := ""
					if mode == "multiple" {
						members = "<member/><member/>"
					}
					return "<DescribeStacksResponse><DescribeStacksResult><Stacks>" + members + "</Stacks></DescribeStacksResult></DescribeStacksResponse>", nil
				})
				err := BindLifecycle(context.Background(), cfg, p, b, false)
				if err == nil || !strings.Contains(err.Error(), stack) {
					t.Fatalf("stack context lost: %v", err)
				}
				if mode == "transport" && !errors.Is(err, cause) {
					t.Fatalf("first native cause lost: %v", err)
				}
				if mode == "transport" && strings.Contains(err.Error(), cause.Error()) {
					t.Fatalf("raw provider error exposed: %v", err)
				}
				if len(*calls) == 0 || (*calls)[len(*calls)-1] != "DescribeStacks:"+stack {
					t.Fatalf("continued after failed initial lookup: %v", *calls)
				}
			})
		}
	}
}
