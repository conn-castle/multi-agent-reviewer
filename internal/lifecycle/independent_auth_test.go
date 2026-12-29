package lifecycle_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycleruntime"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

// Exercise the real registered Lambda adapter, independent OAuth config and
// durable session store. No dashboard, GitHub token exchange or customer AWS.
func TestIndependentRuntimeSignInUsesRetainedOriginWithSameApp(t *testing.T) {
	store, _ := LocalStore(t)
	ctx := context.Background()
	st, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	current := managementconfig.Config{ClientID: "same-app-client", ClientSecret: "rotated-synthetic-only", Owner: managementconfig.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("b", 43)}
	oauth := lifecycleruntime.OAuth{ConfigParameter: managementconfig.ConfigParameter, Origin: st.Binding.Origin, Generation: strings.Repeat("a", 43), Config: managementconfig.Config{Owner: current.Owner}}
	endpoint, _ := url.Parse(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			var input struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			value := any(oauth)
			if input.Name == managementconfig.ConfigParameter {
				value = current
			}
			raw, _ := json.Marshal(value)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(raw)}})
			return
		}
		req := r.Clone(r.Context())
		req.RequestURI = ""
		req.URL.Scheme = endpoint.Scheme
		req.URL.Host = endpoint.Host
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture forwarding failed", 502)
			return
		}
		defer response.Body.Close()
		for k, values := range response.Header {
			for _, value := range values {
				w.Header().Add(k, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	defer server.Close()
	h, err := lifecycleruntime.Handler("lifecycle-http", aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(server.URL)}, func(k string) string {
		if k == "MAR_LIFECYCLE_TABLE" {
			return store.Table
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	native := lambda.NewHandler(h)
	origin := st.Binding.Origin
	event := events.LambdaFunctionURLRequest{RawPath: "/auth/login", Headers: map[string]string{"origin": origin, "host": "spoofed.example", "content-type": "application/x-www-form-urlencoded"}, RequestContext: events.LambdaFunctionURLRequestContext{DomainName: strings.TrimPrefix(origin, "https://"), HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST", SourceIP: "192.0.2.1"}}}
	raw, _ := json.Marshal(event)
	result, err := native.Invoke(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	var response events.LambdaFunctionURLResponse
	if err := json.Unmarshal(result, &response); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 303 {
		t.Fatalf("independent sign-in %s returned %d: %s", origin, response.StatusCode, response.Body)
	}
	location := response.Headers["Location"]
	if location == "" {
		location = response.Headers["location"]
	}
	redirect, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	if redirect.Query().Get("redirect_uri") != origin+"/auth/callback" || redirect.Query().Get("client_id") != "same-app-client" || redirect.Query().Get("code_challenge") == "" {
		t.Fatalf("wrong independent App callback: %s", location)
	}
}
