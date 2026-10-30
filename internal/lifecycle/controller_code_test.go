package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestControllerRolloutReconcilesLostPublicationAndAliasResponses(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	st, e := store.Read(ctx)
	if e != nil {
		t.Fatal(e)
	}
	sourceDigest := "sha256:" + strings.Repeat("c", 64)
	targetDigest := "sha256:" + strings.Repeat("a", 64)
	repository := "111122223333.dkr.ecr.us-east-1.amazonaws.com/marimages"
	st.Binding.ControllerDigest = sourceDigest
	operation := &Operation{ID: strings.Repeat("e", 64), Execution: "owned-execution", Phase: "apply", Attempt: 1, ApplyStarted: true, Hold: true, Source: st.Binding, Target: fixtureCandidate().Pinned(), Native: map[string]string{}}
	next := st
	next.Operation = operation
	next.AdmissionOpen = false
	next.WritersOpen = false
	if e = store.Save(ctx, st, next); e != nil {
		t.Fatal(e)
	}
	type nativeFunction struct {
		active, recovery, latest string
		published                bool
		publications, probes     int
	}
	functions := map[string]*nativeFunction{}
	controllers := map[string]string{}
	for _, name := range []string{"ControlHTTP", "PhaseWorker", "Failure", "Expiry", "Replay", "ConfigurationCopy"} {
		controllers[name] = name
		functions[name] = &nativeFunction{active: "1", recovery: "0", latest: repository + "@" + sourceDigest}
	}
	lostPublish, lostAlias := true, true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		send := func(value any) {
			if e := json.NewEncoder(w).Encode(value); e != nil {
				t.Error(e)
			}
		}
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			raw, _ := json.Marshal(controllerOutputs{Controllers: controllers})
			send(map[string]any{"Parameter": map[string]string{"Value": string(raw)}})
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 3 {
			t.Error(r.URL.Path)
			http.Error(w, "unknown route", 404)
			return
		}
		name := parts[2]
		f := functions[name]
		if f == nil {
			t.Error("unknown function " + name)
			http.Error(w, "missing", 404)
			return
		}
		cfg := func(version string) map[string]any {
			sha := "source-code"
			if version == "2" || (version == "$LATEST" && f.latest == repository+"@"+targetDigest) {
				sha = "target-code"
			}
			return map[string]any{"FunctionName": name, "Version": version, "CodeSha256": sha, "RevisionId": "native-revision", "LastUpdateStatus": "Successful", "Environment": map[string]any{"Variables": map[string]string{"MAR_HANDLER_MODE": controllerModes[name]}}}
		}
		if len(parts) == 5 && parts[3] == "aliases" {
			alias := parts[4]
			version := f.active
			if alias == "recovery" {
				version = f.recovery
			}
			if r.Method == "PUT" {
				var body struct{ FunctionVersion string }
				_ = json.NewDecoder(r.Body).Decode(&body)
				version = body.FunctionVersion
				if alias == "active" {
					f.active = version
				} else {
					f.recovery = version
				}
				if alias == "active" && lostAlias {
					lostAlias = false
					w.WriteHeader(500)
					send(map[string]string{"message": "synthetic lost native alias response"})
					return
				}
			}
			send(map[string]string{"FunctionVersion": version, "RevisionId": "alias-revision"})
			return
		}
		if len(parts) == 4 && parts[3] == "code" {
			var body struct{ ImageUri string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.latest = body.ImageUri
			send(cfg("$LATEST"))
			return
		}
		if len(parts) == 4 && parts[3] == "versions" {
			if r.Method == "POST" {
				f.published = true
				f.publications++
				if lostPublish {
					lostPublish = false
					w.WriteHeader(500)
					send(map[string]string{"message": "synthetic lost publication response"})
					return
				}
				send(cfg("2"))
				return
			}
			versions := []any{cfg("1")}
			if f.published {
				versions = append(versions, cfg("2"))
			}
			send(map[string]any{"Versions": versions})
			return
		}
		if len(parts) == 4 && parts[3] == "invocations" {
			f.probes++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			send(map[string]string{"protocol": Protocol, "operation": body["id"], "mode": controllerModes[name]})
			return
		}
		if len(parts) == 3 {
			version := r.URL.Query().Get("Qualifier")
			image := repository + "@" + sourceDigest
			switch version {
			case "active":
				version = f.active
			case "recovery":
				version = f.recovery
			case "":
				version = "$LATEST"
			}
			if version == "2" {
				image = repository + "@" + targetDigest
			}
			if version == "$LATEST" {
				image = f.latest
			}
			send(map[string]any{"Configuration": cfg(version), "Code": map[string]string{"ResolvedImageUri": image}})
			return
		}
		t.Errorf("unexpected Lambda route %s %s", r.Method, r.URL)
		http.Error(w, "unexpected route", 404)
	}))
	defer server.Close()
	a := NewAWS(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(server.URL), RetryMaxAttempts: 1}, func(string) string { return "" })
	a.Store = store
	completed := false
	failures := 0
	for i := 0; i < 70; i++ {
		done, e := a.UpgradeController(ctx, operation, repository)
		if e != nil {
			failures++
			if failures > 2 {
				t.Fatal(e)
			}
		}
		if done {
			completed = true
			break
		}
	}
	if !completed || failures != 2 {
		t.Fatalf("rollout completion=%v unknown-response reconciliations=%d", completed, failures)
	}
	if e = a.VerifyController(ctx, operation); e != nil {
		t.Fatal(e)
	}
	for name, f := range functions {
		if f.active != "2" || f.recovery != "1" || f.publications != 1 || f.probes != 1 {
			t.Fatalf("%s lost immutable versions/recovery or repeated work: %+v", name, f)
		}
	}
	saved, e := store.Read(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if saved.Binding.ControllerDigest == targetDigest {
		t.Fatal("controller advertised installed target before whole-operation acceptance")
	}
	if len(operation.Native) < 6*3 {
		t.Fatal(fmt.Sprint("native rollout receipts missing"))
	}
}
