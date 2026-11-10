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
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

// Exercise the real registered Lambda adapter, independent OAuth config and
// durable session store. No dashboard, GitHub token exchange or customer AWS.
func TestIndependentRuntimeSignInUsesEachRetainedOriginWithSameApp(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Binding.RecoveryOrigin = "https://recovery.test"
	if err := store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	current := management.Config{ClientID: "same-app-client", ClientSecret: "rotated-synthetic-only", Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("b", 43)}
	oauth := lifecycleruntime.OAuth{ConfigParameter: management.ConfigParameter, Origin: after.Binding.Origin + "/", Generation: strings.Repeat("a", 43), Config: management.Config{Owner: current.Owner}}
	endpoint, _ := url.Parse(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			var input struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			value := any(oauth)
			if input.Name == management.ConfigParameter {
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
	native := h.(lambda.Handler)
	// Legacy native URLs may retain a trailing slash. HTTP sign-in below and
	// private held-controller verification must use the same origin boundary.
	state, _ := store.Read(ctx)
	held := state
	held.AdmissionOpen, held.WritersOpen = false, false
	held.Operation = &Operation{ID: strings.Repeat("e", 64), Phase: "apply", Hold: true, ApplyStarted: true}
	if err := store.Save(ctx, state, held); err != nil {
		t.Fatal(err)
	}
	probe, _ := json.Marshal(map[string]string{"operation": "controller-probe", "id": held.Operation.ID})
	if _, err := native.Invoke(ctx, probe); err != nil {
		t.Fatalf("trailing-slash sign-in config rejected by private probe: %v", err)
	}
	oauth.Origin = "https://foreign.test/"
	if _, err := native.Invoke(ctx, probe); err == nil {
		t.Fatal("foreign OAuth origin passed private probe")
	}
	oauth.Origin = after.Binding.Origin + "/"
	for index, origin := range []string{after.Binding.Origin, after.Binding.RecoveryOrigin} {
		event := events.LambdaFunctionURLRequest{RawPath: "/auth/login", Headers: map[string]string{"origin": origin, "host": "spoofed.example", "content-type": "application/x-www-form-urlencoded"}, RequestContext: events.LambdaFunctionURLRequestContext{DomainName: strings.TrimPrefix(origin, "https://"), HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST", SourceIP: []string{"192.0.2.1", "192.0.2.2"}[index]}}}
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
}
