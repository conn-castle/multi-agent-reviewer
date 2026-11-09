package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// This endpoint allows the HTTP role's lifecycle SFN calls and rejects every
// worker-only call. Catalog, source CFN inspection and local durable storage
// retain their existing SDK-facing fixtures. No native-read omission is hidden
// by leaving backup clients nil or omitting the backup's saved job identities.
func fixHTTPAuthority(t *testing.T, f *preparationReviewFixture, st State, expired bool) (Controller, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var denied, oldReads atomic.Int32
	var launched atomic.Bool
	newARN := executionARN(f.c.Machine, st.Operation.ID, st.Operation.Attempt+1)
	input := string(mustJSON(map[string]string{"operation": st.Operation.ID}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		switch {
		case r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter":
			var request struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.Name != "/multi-agent-reviewer/lifecycle/outputs" {
				denied.Add(1)
				w.WriteHeader(403)
				return
			}
			controls := controllerOutputs{Controllers: map[string]string{}}
			for name := range controllerModes {
				controls.Controllers[name] = "controller-" + name
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(mustJSON(controls))}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/2015-03-31/functions/controller-"):
			path := strings.TrimPrefix(r.URL.Path, "/2015-03-31/functions/controller-")
			name, suffix, _ := strings.Cut(path, "/")
			mode, known := controllerModes[name]
			if !known || (suffix != "aliases/active" && (suffix != "" || r.URL.Query().Get("Qualifier") != "1")) {
				denied.Add(1)
				w.WriteHeader(403)
				return
			}
			if suffix == "aliases/active" {
				fmt.Fprint(w, `{"FunctionVersion":"1"}`)
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"Code": map[string]string{"ResolvedImageUri": "111122223333.dkr.ecr.us-east-1.amazonaws.com/images@" + st.Operation.Source.ControllerDigest}, "Configuration": map[string]any{"Version": "1", "Environment": map[string]any{"Variables": map[string]string{"MAR_HANDLER_MODE": mode}}}})
			}
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".DescribeExecution"):
			var request struct{ ExecutionArn string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			if request.ExecutionArn == st.Operation.Execution {
				oldReads.Add(1)
			}
			if (request.ExecutionArn == st.Operation.Execution && !expired) || (request.ExecutionArn == newARN && launched.Load()) {
				status := "SUCCEEDED"
				if request.ExecutionArn == newARN {
					status = "RUNNING"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": request.ExecutionArn, "status": status, "input": input, "startDate": 1})
				return
			}
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist","message":"expired or not started"}`)
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".StartExecution"):
			launched.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": newARN, "startDate": 1})
		default:
			denied.Add(1)
			w.WriteHeader(403)
			fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"worker-only API is outside ControlHTTP authority"}`)
		}
	}))
	t.Cleanup(server.Close)
	cfg := syntheticConfig(server.URL)
	httpAWS := *f.a
	httpAWS.SFN = sfn.NewFromConfig(cfg)
	httpAWS.SSM = ssm.NewFromConfig(cfg)
	httpAWS.Lambda = lambda.NewFromConfig(cfg)
	httpAWS.Build = codebuild.NewFromConfig(cfg)
	httpAWS.ECS = ecs.NewFromConfig(cfg)
	httpAWS.Backups = Backups{AWS: backup.NewFromConfig(cfg), RDS: rds.NewFromConfig(cfg), Dynamo: dynamodb.NewFromConfig(cfg)}
	return httpAWS.Controller(f.c.Machine), &denied, &oldReads
}

func productionHeldJobs(t *testing.T, f *preparationReviewFixture, st State) State {
	t.Helper()
	for i := range st.Operation.Backup.Resources {
		r := &st.Operation.Backup.Resources[i]
		r.Requested = true
		switch r.Kind {
		case "aurora":
			r.Name, r.Job, r.Copy = "original-cluster", "mar-original-snapshot", "arn:aws:rds:us-east-1:111122223333:cluster-snapshot:mar-original-snapshot"
		case "dynamodb":
			r.Job = "arn:aws:dynamodb:us-east-1:111122223333:table/history/backup/001"
			r.Copy = r.Job
		case "efs", "s3":
			r.Job = "11111111-2222-3333-4444-55555555555" + strconv.Itoa(i)
			r.Copy = "arn:aws:backup:us-east-1:111122223333:recovery-point:" + r.Job
		}
	}
	if err := f.store.Save(context.Background(), st, st); err != nil {
		t.Fatal(err)
	}
	live, err := f.store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return live
}

func postReviewedFix(t *testing.T, c Controller, st State, fix Candidate) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"revision": {strconv.FormatInt(st.Revision, 10)}, "readiness": {Readiness(st, fix)}}
	r := httptest.NewRequest("POST", "https://lifecycle.test/actions/accept-fix", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := r.ParseForm(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	HTTP{Controller: c}.Serve(w, r, Actor{ID: st.Binding.OwnerID})
	return w
}

func TestForwardFixHTTPAuthorityUsesCompletedBackupEvidence(t *testing.T) {
	f, st, fix := heldFailure(t)
	st = productionHeldJobs(t, f, st)
	c, denied, _ := fixHTTPAuthority(t, f, st, false)
	before := preservedFixFacts(st)
	w := postReviewedFix(t, c, st, fix)
	if w.Code != 303 || denied.Load() != 0 {
		t.Fatalf("HTTP acceptance required worker authority: code=%d denied=%d body=%s", w.Code, denied.Load(), w.Body.String())
	}
	after, err := f.store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if after.Operation.Target.Compatibility.BundleID != fix.Bundle.ID() || after.Operation.Attempt != st.Operation.Attempt+1 || preservedFixFacts(after) != before {
		t.Fatal("acceptance replaced original native jobs or backup/gate authority")
	}
}

func TestForwardFixHTTPAuthorityRefusesUnknownEffectsWithoutMutation(t *testing.T) {
	for _, scenario := range []string{"registered build", "unknown build status", "unregistered preparation", "ordinary fenced build", "SQL launch", "SQL running", "provision", "fixture", "backup incomplete"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			st = productionHeldJobs(t, f, st)
			o := st.Operation
			switch scenario {
			case "registered build":
				delete(o.Native, "build-ended/prepare-trusted/1/1")
				o.Native["build-fenced/prepare-trusted/1/1"] = "UNREGISTERED_FENCED"
			case "unknown build status":
				o.Native["build-status/prepare-trusted/1/1"] = "UNKNOWN"
			case "unregistered preparation":
				o.Native["build-request/prepare-unregistered/1/1"] = "prepare-unregistered/1/1"
			case "ordinary fenced build":
				o.Native["build-request/inventory-0/1"] = "inventory-0/1"
				o.Native["build-fenced/inventory-0/1"] = "UNREGISTERED_FENCED"
			case "SQL launch", "SQL running":
				token := fingerprint("retained SQL launch")
				o.Native["sql-request/baseline/1"] = token
				o.Native["sql-input/baseline/1"] = string(mustJSON(ecs.RunTaskInput{ClientToken: aws.String(token), Cluster: aws.String("original-cluster"), TaskDefinition: aws.String("original-definition")}))
				if scenario == "SQL running" {
					o.Native["sql-arn/baseline/1"] = "arn:aws:ecs:us-east-1:111122223333:task/cluster/original"
				}
			case "provision":
				if err := f.store.Record(context.Background(), "provision/pending", provisionTask{Stack: o.Source.AppStack, Request: "original-schema-request"}, nil); err != nil {
					t.Fatal(err)
				}
			case "fixture":
				o.Native["fixture-execution"] = "arn:aws:states:us-east-1:111122223333:execution:review:unknown"
			case "backup incomplete":
				o.Backup.Resources[2].Status = "RUNNING"
			}
			if err := f.store.Save(context.Background(), st, st); err != nil {
				t.Fatal(err)
			}
			st, err := f.store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c, denied, _ := fixHTTPAuthority(t, f, st, false)
			w := postReviewedFix(t, c, st, fix)
			if w.Code != 409 || denied.Load() != 0 {
				t.Fatalf("unknown effect accepted or privileged poll attempted: %d denied=%d %s", w.Code, denied.Load(), w.Body.String())
			}
			if scenario != "backup incomplete" && (!strings.Contains(w.Body.String(), "retry this release") || !strings.Contains(w.Body.String(), "cancel safely")) {
				t.Fatalf("missing actionable worker reconciliation path: %s", w.Body.String())
			}
			after, _ := f.store.Read(context.Background())
			if fingerprint(after) != fingerprint(st) {
				t.Fatal("refusal changed target, native identities, gates or holds")
			}
			page := httptest.NewRecorder()
			HTTP{Controller: c}.Serve(page, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if !strings.Contains(page.Body.String(), "/actions/retry-plan") || !strings.Contains(page.Body.String(), "/actions/cancel") {
				t.Fatal("reconciliation actions disappeared")
			}
		})
	}
}

func TestForwardFixHTTPAuthorityAcceptsOnlyCanonicalNoLaunchAndTerminalEvidence(t *testing.T) {
	for _, scenario := range []string{"inert preparation", "SQL rejection", "SQL ended", "provision rejected", "provision ended", "failed build"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			st = productionHeldJobs(t, f, st)
			o := st.Operation
			switch scenario {
			case "inert preparation":
				o.Native["build-request/prepare-late/1/1"] = "prepare-late/1/1"
				o.Native["build-fenced/prepare-late/1/1"] = "UNREGISTERED_FENCED"
			case "SQL rejection", "SQL ended":
				token := fingerprint("retained SQL request")
				raw := string(mustJSON(ecs.RunTaskInput{ClientToken: aws.String(token), Cluster: aws.String("original-cluster"), TaskDefinition: aws.String("original-definition")}))
				o.Native["sql-request/baseline/1"], o.Native["sql-input/baseline/1"] = token, raw
				if scenario == "SQL rejection" {
					if err := f.a.retainTaskRejection(context.Background(), raw, "AccessDeniedException"); err != nil {
						t.Fatal(err)
					}
				} else {
					o.Native["sql-arn/baseline/1"], o.Native["sql-ended/baseline/1"] = "original-task", "true"
				}
			case "provision rejected", "provision ended":
				record := provisionTask{Stack: o.Source.AppStack, Request: "original-request"}
				if scenario == "provision rejected" {
					record.Rejection = "AccessDeniedException"
				} else {
					record.ARN, record.Terminated = "original-schema-task", true
				}
				if err := f.store.Record(context.Background(), "provision/original", record, nil); err != nil {
					t.Fatal(err)
				}
			case "failed build":
				o.Native["build-status/prepare-trusted/1/1"] = "FAILED"
			}
			if err := f.store.Save(context.Background(), st, st); err != nil {
				t.Fatal(err)
			}
			st, err := f.store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c, denied, _ := fixHTTPAuthority(t, f, st, false)
			w := postReviewedFix(t, c, st, fix)
			if w.Code != 303 || denied.Load() != 0 {
				t.Fatalf("canonical terminal/no-launch evidence refused: %d denied=%d %s", w.Code, denied.Load(), w.Body.String())
			}
			after, _ := f.store.Read(context.Background())
			for key, value := range o.Native {
				if strings.HasPrefix(key, "build-") || strings.HasPrefix(key, "sql-") {
					if after.Operation.Native[key] != value {
						t.Fatalf("accepted fix erased native evidence: %s", key)
					}
				}
			}
		})
	}
}

func TestForwardFixRetainedReceiptSurvivesExpiredExecutionWithIdentityAndTaskGuards(t *testing.T) {
	for _, scenario := range []string{"trusted terminal", "no receipt", "unknown status", "wrong operation", "pending task", "source changed"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			st = productionHeldJobs(t, f, st)
			if scenario != "no receipt" {
				r := NativeReceipt{ARN: st.Operation.Execution, Status: "SUCCEEDED", Input: string(mustJSON(map[string]string{"operation": st.Operation.ID})), CoverageVersion: 1}
				if scenario == "unknown status" {
					r.Status = "UNKNOWN"
				}
				if scenario == "wrong operation" {
					r.Input = `{"operation":"foreign"}`
				}
				if err := f.a.retainNative(context.Background(), r); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "pending task" {
				if err := f.store.Record(context.Background(), "task/pending", taskOwner{Execution: st.Operation.Execution, NotBefore: nowUnix() + 3600}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "source changed" {
				st.Operation.Source.AppRevision = "different-original"
				st.Binding.AppRevision = "different-original"
				if err := f.store.Save(context.Background(), st, st); err != nil {
					t.Fatal(err)
				}
				st, _ = f.store.Read(context.Background())
			}
			c, denied, oldReads := fixHTTPAuthority(t, f, st, true)
			w := postReviewedFix(t, c, st, fix)
			want := 409
			if scenario == "trusted terminal" {
				want = 303
			}
			if w.Code != want || denied.Load() != 0 {
				t.Fatalf("retained receipt %s: code=%d denied=%d body=%s", scenario, w.Code, denied.Load(), w.Body.String())
			}
			if scenario != "no receipt" && oldReads.Load() != 0 {
				t.Fatal("trusted receipt required expired native execution lookup")
			}
			after, _ := f.store.Read(context.Background())
			if want == 409 && fingerprint(after) != fingerprint(st) {
				t.Fatal("refused expired execution changed operation or holds")
			}
			if want == 303 && preservedFixFacts(after) != preservedFixFacts(st) {
				t.Fatal("retained receipt acceptance replaced original backup or gates")
			}
		})
	}
}

func TestForwardFixHTTPNativeEvidenceErrorsRetainSafeReconciliationGuidance(t *testing.T) {
	for _, scenario := range []string{"invalid SQL", "AWS error", "dependency error", "canceled", "opaque dependency", "authored error"} {
		t.Run(scenario, func(t *testing.T) {
			f, st, fix := heldFailure(t)
			st = productionHeldJobs(t, f, st)
			const secret = "synthetic-private-dependency-secret"
			if scenario == "invalid SQL" {
				st.Operation.Native["sql-request/baseline/1"] = fingerprint("retained SQL request")
				st.Operation.Native["sql-input/baseline/1"] = secret
				if err := f.store.Save(context.Background(), st, st); err != nil {
					t.Fatal(err)
				}
				var err error
				st, err = f.store.Read(context.Background())
				if err != nil {
					t.Fatal(err)
				}
			}
			c, denied, _ := fixHTTPAuthority(t, f, st, false)
			diagnostic := "helper reconciliation requires its exact retained launch binding"
			var cause error
			switch scenario {
			case "AWS error":
				diagnostic = "AWS AccessDeniedException"
				cause = fmt.Errorf("native lookup: %w", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: secret})
			case "dependency error":
				diagnostic = "native evidence check timed out"
				cause = fmt.Errorf("native lookup %s: %w", secret, context.DeadlineExceeded)
			case "canceled":
				diagnostic = "native evidence check was canceled"
				cause = fmt.Errorf("native lookup %s: %w", secret, context.Canceled)
			case "opaque dependency":
				diagnostic = "dependency failure"
				cause = fmt.Errorf("native lookup: %w", errors.New(secret))
			case "authored error":
				diagnostic = "authored native evidence refusal"
				cause = fmt.Errorf("native lookup: %w", &install.Error{Reason: "native_evidence", Message: diagnostic, StackID: secret, Registry: secret, Cause: errors.New(secret)})
			}
			if cause != nil {
				c.CheckFixNative = func(context.Context, *Operation) (bool, error) {
					return false, cause
				}
			}
			w := postReviewedFix(t, c, st, fix)
			body := w.Body.String()
			if w.Code != http.StatusConflict || denied.Load() != 0 {
				t.Fatalf("evidence failure accepted or privileged poll attempted: %d denied=%d %s", w.Code, denied.Load(), body)
			}
			for _, want := range []string{"native evidence cannot be confirmed", "retry this release's current stage to reconcile it", "cancel safely", diagnostic} {
				if strings.Count(body, want) != 1 {
					t.Fatalf("safe reconciliation detail must appear once %q: %s", want, body)
				}
			}
			if strings.Contains(body, secret) || strings.Contains(body, "*fmt.") {
				t.Fatal("raw retained input, dependency secret or Go type exposed in HTTP response")
			}
			if cause != nil {
				returned := c.AcceptFix(context.Background(), st.Binding.OwnerID, st.Revision, Readiness(st, fix))
				if !errors.Is(returned, cause) {
					t.Fatal("acceptance discarded the native failure chain")
				}
				if scenario == "AWS error" {
					var api smithy.APIError
					if !errors.As(returned, &api) || api.ErrorCode() != "AccessDeniedException" {
						t.Fatal("acceptance discarded the AWS API error")
					}
				}
			}
			after, err := f.store.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if fingerprint(after) != fingerprint(st) {
				t.Fatal("refusal changed target, native evidence, gates or holds")
			}
		})
	}
}
