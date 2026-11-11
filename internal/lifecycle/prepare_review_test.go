package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// These fixtures model native service responses, not controller completion
// flags. Completion and retry state are produced by the real Worker/AWS path.
type preparationCloud struct {
	mu                                          sync.Mutex
	cache                                       Cache
	jobs                                        map[string]map[string]string
	tokens                                      map[string]string
	starts                                      int
	reject, ambiguous, lost, failed, diagnostic bool
	permanent, tokenServer                      bool
	batchFailure                                string
	listed                                      bool
	stop                                        bool
	complete                                    bool
	startRequests                               [][]byte
}

func (f *preparationCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	raw, _ := io.ReadAll(r.Body)
	switch {
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StartBuild"):
		f.startRequests = append(f.startRequests, raw)
		f.starts++
		if f.reject || f.ambiguous {
			if f.reject {
				if f.permanent {
					w.WriteHeader(403)
					fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"denied"}`)
				} else {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"AccountLimitExceededException","message":"capacity"}`)
				}
			} else {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"__type":"InternalFailure","message":"unconfirmed"}`)
			}
			return
		}
		var in struct {
			Environment []struct{ Name, Value string } `json:"environmentVariablesOverride"`
			Token       string                         `json:"idempotencyToken"`
		}
		json.Unmarshal(raw, &in)
		vars := map[string]string{}
		for _, v := range in.Environment {
			vars[v.Name] = v.Value
		}
		id := "owned:" + strconv.Itoa(f.starts)
		if previous := f.tokens[in.Token]; previous != "" {
			id = previous
		} else {
			f.tokens[in.Token] = id
			f.jobs[id] = vars
		}
		if f.lost {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"__type":"InternalFailure"}`)
			return
		}
		fmt.Fprintf(w, `{"build":{"id":%q}}`, id)
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "ListBuildsForProject"):
		ids := []string{}
		if f.listed {
			for id := range f.jobs {
				ids = append(ids, id)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"ids": ids})
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "BatchGetBuilds"):
		if f.batchFailure != "" {
			if f.batchFailure == "missing" {
				fmt.Fprint(w, `{"builds":[]}`)
				return
			}
			w.WriteHeader(400)
			code := "ThrottlingException"
			if f.batchFailure == "permanent" {
				code = "AccessDeniedException"
			}
			fmt.Fprintf(w, `{"__type":%q,"message":"untrusted batch response"}`, code)
			return
		}
		var in struct {
			Ids []string `json:"ids"`
		}
		json.Unmarshal(raw, &in)
		builds := []any{}
		for _, id := range in.Ids {
			vars, exists := f.jobs[id]
			if !exists {
				continue
			}
			env := []any{}
			for n, v := range vars {
				env = append(env, map[string]string{"name": n, "value": v})
			}
			status := "IN_PROGRESS"
			if f.complete {
				status = "SUCCEEDED"
				if f.failed {
					status = "FAILED"
				}
				key := "operations/" + vars["MAR_OPERATION_ID"] + "/build/" + vars["MAR_BUILD_KEY"]
				if status == "SUCCEEDED" {
					_, _ = f.cache.Write(r.Context(), key+".json", map[string]string{"operation": vars["MAR_OPERATION_ID"], "image": vars["MAR_BUILD_MODE"]})
				} else if f.diagnostic {
					_, _ = f.cache.Write(r.Context(), key+"/failure.json", prepareDiagnostic{Operation: vars["MAR_OPERATION_ID"], Execution: vars["MAR_EXECUTION"], Key: vars["MAR_BUILD_KEY"], Target: vars["MAR_BUILD_MODE"], Transient: false, Code: "checksum_mismatch"})
				}
			}
			builds = append(builds, map[string]any{"id": id, "projectName": "owned-project", "buildComplete": f.complete, "buildStatus": status, "environment": map[string]any{"environmentVariables": env}})
		}
		json.NewEncoder(w).Encode(map[string]any{"builds": builds})
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StopBuild"):
		f.stop = true
		fmt.Fprint(w, `{}`)
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetAuthorizationToken"):
		if f.tokenServer {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"__type":"ServiceUnavailable","message":"untrusted"}`)
			return
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"ThrottlingException","message":"untrusted diagnostic must not reach the page"}`)
	default:
		http.Error(w, "unexpected native request", 400)
	}
}

type preparationReviewFixture struct {
	t             *testing.T
	store         Store
	c             Controller
	a             *AWS
	w             Worker
	cloud         *preparationCloud
	native        *nativeExecutions
	catalogStatus atomic.Int32
	sourceStatus  atomic.Int32
	withdrawn     atomic.Bool
	catalogDoc    *CatalogDocument
}

func newPreparationReviewFixture(t *testing.T) *preparationReviewFixture {
	t.Helper()
	f := &preparationReviewFixture{t: t}
	f.store, _ = localStore(t)
	cache := memoryRecovery()
	f.cloud = &preparationCloud{cache: cache, jobs: map[string]map[string]string{}, tokens: map[string]string{}, listed: true, complete: true}
	nativeServer := httptest.NewServer(f.cloud)
	t.Cleanup(nativeServer.Close)
	sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := f.sourceStatus.Load(); status != 0 {
			w.WriteHeader(int(status))
			fmt.Fprint(w, `<ErrorResponse><Error><Type>Receiver</Type><Code>Throttling</Code></Error></ErrorResponse>`)
			return
		}
		r.ParseForm()
		id := r.Form.Get("StackName")
		if r.Form.Get("Action") == "ListStackResources" {
			fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries/></ListStackResourcesResult></ListStackResourcesResponse>`)
			return
		}
		fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>%s</StackId><StackName>%s</StackName><CreationTime>2026-10-01T00:00:00Z</CreationTime><StackStatus>UPDATE_COMPLETE</StackStatus><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters><Outputs><member><OutputKey>RepositoryUri</OutputKey><OutputValue>111122223333.dkr.ecr.us-east-1.amazonaws.com/images</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, id, id, strings.Repeat("c", 64))
	}))
	t.Cleanup(sourceServer.Close)
	target := fixtureCandidate()
	documents := map[string][]byte{}
	var doc CatalogDocument
	catalogServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := f.catalogStatus.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		if r.URL.Path == "/catalog" {
			copy := doc
			copy.Entries = append([]CatalogEntry(nil), doc.Entries...)
			copy.Entries[0].Withdrawn = f.withdrawn.Load()
			json.NewEncoder(w).Encode(copy)
			return
		}
		body, ok := documents[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(catalogServer.Close)
	object := func(path string, raw []byte) ObjectRef {
		documents[path] = raw
		return ObjectRef{URL: catalogServer.URL + path, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Bytes: int64(len(raw))}
	}
	worker := object("/worker", []byte("synthetic pinned worker"))
	target.Bundle.NativeWorkerSHA = worker.SHA256
	target.Compatibility.WorkerSHA = worker.SHA256
	target.Compatibility.BundleID = target.Bundle.ID()
	release := object("/release", mustJSON(target.Bundle))
	target.Compatibility.ReleaseSHA = release.SHA256
	for i := range target.Compatibility.Restore {
		q := &target.Compatibility.Restore[i]
		artifact := object("/fixture/"+q.Component, []byte("synthetic restore fixture"))
		proof := EvidenceManifest{Protocol: Protocol, Component: q.Component, BundleID: target.Bundle.ID(), ReleaseSHA: release.SHA256, WorkerSHA: worker.SHA256, SourceSchema: "schema1", RealAWS: true, AllVersions: true, FixtureReads: true, Completed: q.QualifiedAt, Artifacts: []ObjectRef{artifact}}
		ref := object("/proof/"+q.Component, mustJSON(proof))
		q.EvidenceURL, q.EvidenceSHA, q.EvidenceBytes = ref.URL, ref.SHA256, ref.Bytes
	}
	side := object("/sidecar", mustJSON(target.Compatibility))
	doc = CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{{Version: target.Bundle.Version, BundleID: target.Bundle.ID(), Release: release, Worker: worker, Sidecar: side}}}
	f.catalogDoc = &doc
	catalog := Catalog{HTTP: catalogServer.Client(), URL: catalogServer.URL + "/catalog", Cache: cache}
	st, err := f.store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	next := st
	next.Binding.AppRevision = "2026-10-01T00:00:00Z"
	next.Binding.AssetsRevision = next.Binding.AppRevision
	if err = f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.Read(context.Background())
	loaded, err := catalog.Load(context.Background(), doc.Entries[0], st.Binding)
	if err != nil {
		t.Fatal(err)
	}
	f.native = &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	f.c = Controller{Store: f.store, SFN: f.native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:lifecycle"}
	if err = f.c.Start(context.Background(), 1, Readiness(st, loaded), loaded, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	f.a = &AWS{Config: syntheticConfig(nativeServer.URL), Store: f.store, Cache: cache, Catalog: catalog, Project: "owned-project", Build: codebuild.NewFromConfig(syntheticConfig(nativeServer.URL)), CFN: cloudformation.NewFromConfig(syntheticConfig(sourceServer.URL))}
	f.c.CheckSource = f.a.CheckSource
	f.w = Worker{Controller: f.c, Tasks: f.a}
	return f
}

func (f *preparationReviewFixture) tick() State {
	f.t.Helper()
	st, err := f.store.Read(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err = f.w.Tick(context.Background(), Tick{Operation: st.Operation.ID, Execution: st.Operation.Execution}); err != nil {
		f.t.Fatal(err)
	}
	st, err = f.store.Read(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *preparationReviewFixture) until(phase string, limit int) State {
	f.t.Helper()
	var last State
	for range limit {
		st := f.tick()
		last = st
		if st.Operation.Phase == phase {
			return st
		}
	}
	if o := last.Operation; o != nil {
		f.t.Logf("last state: revision=%d phase=%q subphase=%q failure=%q prepare-index=%q", last.Revision, o.Phase, o.Subphase, o.Failure, o.Native["prepare-index"])
		for key, value := range o.Native {
			if strings.HasPrefix(key, "build-request/") || strings.HasPrefix(key, "build-id/") || strings.HasPrefix(key, "build-launch-tries/") || strings.HasPrefix(key, "build-ended/") || strings.HasPrefix(key, "build-status/") || strings.HasPrefix(key, "build-fenced/") {
				f.t.Logf("%s=%q", key, value)
			}
		}
	}
	f.t.Fatalf("did not reach %s within %d ticks", phase, limit)
	return State{}
}

func TestPreparationRejectedLaunchExhaustionOwnerRetryAndCancel(t *testing.T) {
	for _, action := range []string{"retry-prepare", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.reject = true
			failed := f.until("prepare_failed", 8)
			if f.cloud.starts != 3 || !failed.AdmissionOpen || !failed.WritersOpen || failed.Operation.Hold {
				t.Fatalf("unbounded or disruptive rejection: %+v starts=%d", failed, f.cloud.starts)
			}
			for key, value := range failed.Operation.Native {
				if strings.HasPrefix(key, "build-ended/") && value == "true" {
					t.Fatal("rejection fabricated native termination")
				}
			}
			f.native.executions[failed.Operation.Execution].Status = "FAILED"
			if err := f.c.Action(context.Background(), 1, failed.Revision, action); err != nil {
				t.Fatal(err)
			}
			f.cloud.mu.Lock()
			f.cloud.reject = false
			f.cloud.mu.Unlock()
			want := "drain"
			if action == "cancel" {
				want = "canceled"
			}
			final := f.until(want, 15)
			if action == "retry-prepare" && (final.AdmissionOpen || !final.WritersOpen || final.AdmissionEpoch != 1) {
				t.Fatal("retry did not hand off once")
			}
			if action == "cancel" && (!final.AdmissionOpen || !final.WritersOpen || final.AdmissionEpoch != 0) {
				t.Fatal("cancel changed running-service gates")
			}
		})
	}
}

func TestPreparationLostLaunchResponseRegistersOnceAndContinues(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(strconv.FormatBool(delayed), func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.lost = true
			f.cloud.listed = !delayed
			f.tick() // worker cache
			f.tick() // lost response, real job exists
			if delayed {
				f.tick()
			} // repeat identical token inside the SDK's five-minute window
			f.cloud.mu.Lock()
			f.cloud.lost = false
			f.cloud.listed = true
			f.cloud.mu.Unlock()
			st := f.until("drain", 14)
			wantCalls := len(install.Targets) + 1
			if delayed {
				wantCalls++
				if string(f.cloud.startRequests[0]) != string(f.cloud.startRequests[1]) {
					t.Fatal("resubmission changed immutable request")
				}
			}
			if len(f.cloud.jobs) != len(install.Targets)+1 || f.cloud.starts != wantCalls || st.Operation.ApplyStarted {
				t.Fatal("lost response duplicated launch or committed apply")
			}
		})
	}
}

func TestPreparationAmbiguousLaunchExhaustsWithoutFalseTermination(t *testing.T) {
	f := newPreparationReviewFixture(t)
	f.cloud.ambiguous = true
	st := f.until("prepare_failed", 20)
	if f.cloud.starts != 9 {
		t.Fatalf("launches=%d", f.cloud.starts)
	}
	for key, value := range st.Operation.Native {
		if strings.HasPrefix(key, "build-ended/") && value == "true" {
			t.Fatal("negative inventory fabricated BuildComplete")
		}
	}
	f.native.executions[st.Operation.Execution].Status = "FAILED"
	if err := f.c.Action(context.Background(), 1, st.Revision, "cancel"); err != nil {
		t.Fatal(err)
	}
	f.until("canceled", 2)
}

func TestPreparationNoDiagnosticFailureRetriesButIntegrityRefusalDoesNot(t *testing.T) {
	for _, integrity := range []bool{false, true} {
		t.Run(strconv.FormatBool(integrity), func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.failed = true
			f.cloud.diagnostic = integrity
			st := f.until("prepare_failed", 10)
			want := 3
			if integrity {
				want = 1
			}
			if f.cloud.starts != want || !st.AdmissionOpen {
				t.Fatalf("starts=%d state=%+v", f.cloud.starts, st)
			}
		})
	}
}

func TestPreparationDependencyFailuresRemainPendingAndWithdrawalStillRefuses(t *testing.T) {
	for _, where := range []string{"worker", "catalog", "source", "withdrawal"} {
		t.Run(where, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			if where == "worker" {
				f.catalogStatus.Store(503)
				st := f.tick()
				if st.Operation.Phase != "prepare" || f.cloud.starts != 0 {
					t.Fatal("worker fetch blip failed preparation")
				}
				f.catalogStatus.Store(0)
			}
			// Cache-worker plus ten poll/start ticks complete all builds. The last
			// verification remains in progress until the following observation.
			for range 11 {
				st := f.tick()
				if st.Operation.Phase != "prepare" {
					t.Fatal("early handoff")
				}
			}
			switch where {
			case "catalog":
				f.catalogStatus.Store(503)
			case "source":
				f.sourceStatus.Store(400)
			case "withdrawal":
				f.withdrawn.Store(true)
			}
			st := f.tick()
			if where == "withdrawal" {
				if st.Operation.Phase != "prepare_failed" || !st.AdmissionOpen {
					t.Fatal("withdrawal ignored")
				}
				return
			}
			if where != "worker" && (st.Operation.Phase != "prepare" || !st.AdmissionOpen || st.Operation.Hold) {
				t.Fatal("transient proof failure entered maintenance or failed")
			}
			if where == "worker" {
				if st.Operation.Phase != "drain" {
					t.Fatal("worker recovery did not finish")
				}
				return
			}
			starts := f.cloud.starts
			f.catalogStatus.Store(0)
			f.sourceStatus.Store(0)
			f.until("drain", 2)
			if f.cloud.starts != starts {
				t.Fatal("metadata retry repeated completed builds")
			}
		})
	}
}

func TestPreparationTransientClassificationKeepsPermanentErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&smithy.GenericAPIError{Code: "ThrottlingException", Fault: smithy.FaultClient}, true},
		{&smithy.GenericAPIError{Code: "AccessDeniedException", Fault: smithy.FaultClient}, false},
		{&install.Error{Reason: "ecr_tag_conflict", Message: "different pin"}, false},
		{errors.New("checksum mismatch"), false},
	} {
		if got := transientPreparation(tc.err); got != tc.want {
			t.Fatalf("%T retry=%v", tc.err, got)
		}
	}
}

func TestPreparationCrashBeforeSubmitAndExpiredTokenFenceLateHelpers(t *testing.T) {
	for _, stamp := range []string{"", time.Now().Add(-6 * time.Minute).UTC().Format(time.RFC3339Nano)} {
		t.Run(stamp, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			st := f.tick() // cache real SHA-checked worker
			key := "prepare-trusted/1/1"
			// A crash at either durable before-effect boundary. These requests have
			// no observed native identity; a list miss is not termination evidence.
			next := st
			next.Operation.Native["build-request/"+key] = key
			if stamp != "" {
				next.Operation.Native["build-started/"+key] = stamp
			}
			if err := f.store.Save(context.Background(), st, next); err != nil {
				t.Fatal(err)
			}
			original := *st.Operation
			st = f.tick()
			if f.cloud.starts != 0 || st.Operation.Native["build-fenced/"+key] != "UNREGISTERED_FENCED" || st.Operation.Native["build-ended/"+key] != "" {
				t.Fatal("expired or never-submitted request was resubmitted or declared stopped")
			}
			env := map[string]string{"MAR_OPERATION_ID": original.ID, "MAR_BUILD_MODE": "prepare-trusted", "MAR_BUILD_KEY": key, "MAR_EXECUTION": original.Execution, "MAR_ATTEMPT": "1", "MAR_WORKER_KEY": original.Target.Worker.Key, "MAR_WORKER_SHA256": original.Target.Compatibility.WorkerSHA, "CODEBUILD_BUILD_ID": "late-unregistered"}
			inert := func() {
				t.Helper()
				if err := RunBuild(context.Background(), &AWS{Store: f.store}, func(n string) string { return env[n] }); !errors.Is(err, ErrStale) {
					t.Fatalf("late helper reached dependencies: %v", err)
				}
			}
			inert() // same operation, revoked key
			if err := f.c.Action(context.Background(), 1, st.Revision, "cancel"); err != nil {
				t.Fatal(err)
			}
			f.until("canceled", 2)
			inert()
			live, _ := f.store.Read(context.Background())
			target, err := f.a.Catalog.Latest(context.Background(), live.Binding)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.c.Start(context.Background(), 1, Readiness(live, target), target, strings.Repeat("f", 64)); err != nil {
				t.Fatal(err)
			}
			inert() // a new operation can never revive the retained helper
		})
	}
}

func TestPreparationWorkerTokenThrottleProducesRetryableDiagnostic(t *testing.T) {
	for _, fault := range []string{"throttle", "transport", "server"} {
		t.Run(fault, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.tokenServer = fault == "server"
			if fault == "transport" {
				f.a.Config.HTTPClient = &http.Client{Transport: preparationRoundTrip(func(*http.Request) (*http.Response, error) {
					return nil, &net.OpError{Op: "read", Net: "tcp", Err: io.ErrUnexpectedEOF}
				})}
			}
			f.cloud.complete = false
			f.tick()
			st := f.tick()
			var env map[string]string
			var id string
			f.cloud.mu.Lock()
			for job, vars := range f.cloud.jobs {
				id = job
				env = vars
			}
			f.cloud.mu.Unlock()
			env["CODEBUILD_BUILD_ID"] = id
			err := RunBuild(context.Background(), f.a, func(n string) string { return env[n] })
			if err == nil {
				t.Fatal("token throttle became helper success")
			}
			key := env["MAR_BUILD_KEY"]
			raw, err := f.a.Cache.Read(context.Background(), "operations/"+st.Operation.ID+"/build/"+key+"/failure.json", 4096)
			var diagnostic prepareDiagnostic
			if err != nil || json.Unmarshal(raw, &diagnostic) != nil || !diagnostic.Transient || strings.Contains(string(raw), "untrusted") {
				t.Fatalf("unsafe or permanent token diagnostic: %s %v", raw, err)
			}
			f.cloud.mu.Lock()
			f.cloud.complete = true
			f.cloud.failed = true
			f.cloud.mu.Unlock()
			st = f.tick()
			if st.Operation.Phase != "prepare" || nativePrepareTry(st.Operation, "prepare-trusted") != 2 {
				t.Fatal("token throttle forced owner restart")
			}
		})
	}
}

func TestPreparationPermanentLaunchRejectionDoesNotRetryOrClaimTermination(t *testing.T) {
	f := newPreparationReviewFixture(t)
	f.cloud.reject = true
	f.cloud.permanent = true
	st := f.until("prepare_failed", 3)
	key := "prepare-trusted/1/1"
	if f.cloud.starts != 1 || st.Operation.Native["build-fenced/"+key] != "UNREGISTERED_FENCED" || st.Operation.Native["build-ended/"+key] != "" {
		t.Fatal("permanent client rejection retried or claimed native termination")
	}
}

type preparationRoundTrip func(*http.Request) (*http.Response, error)

func (f preparationRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type preparationCacheFailure struct {
	RecoveryObjects
	corrupt bool
	key     string
}

func (f preparationCacheFailure) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ServiceUnavailable", Fault: smithy.FaultServer}
}
func (f preparationCacheFailure) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if f.corrupt {
		return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader("tampered")), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: &f.key, Metadata: map[string]string{"sha256": "invalid"}}, nil
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(preparationBrokenReader{})}, nil
}

type preparationBrokenReader struct{}

func (preparationBrokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPreparationWorkerCacheTransportRetriesButIntegrityRefuses(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(strconv.FormatBool(corrupt), func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			original := f.a.Catalog.Cache.API
			f.a.Catalog.Cache.API = preparationCacheFailure{RecoveryObjects: original, corrupt: corrupt, key: f.a.Cache.KeyARN}
			st := f.tick()
			want := "prepare"
			if corrupt {
				want = "prepare_failed"
			}
			if st.Operation.Phase != want || f.cloud.starts != 0 || !st.AdmissionOpen || st.Operation.Target.Worker.Key != "" {
				t.Fatalf("cache error misclassified: %s", st.Operation.Phase)
			}
			if !corrupt {
				f.a.Catalog.Cache.API = original
				f.until("drain", 13)
			}
		})
	}
}

func TestPreparationEarlyHelperFailuresRetainTypedOutcome(t *testing.T) {
	for _, integrity := range []bool{false, true} {
		t.Run(strconv.FormatBool(integrity), func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.complete = false
			f.tick()
			st := f.tick()
			if integrity {
				f.a.Catalog.Cache.API = preparationCacheFailure{RecoveryObjects: f.a.Catalog.Cache.API, corrupt: true, key: f.a.Cache.KeyARN}
			} else {
				f.sourceStatus.Store(400)
			}
			var env map[string]string
			var id string
			f.cloud.mu.Lock()
			for job, vars := range f.cloud.jobs {
				id = job
				env = vars
			}
			f.cloud.mu.Unlock()
			env["CODEBUILD_BUILD_ID"] = id
			if err := RunBuild(context.Background(), f.a, func(n string) string { return env[n] }); err == nil {
				t.Fatal("early helper failure became success")
			}
			key := env["MAR_BUILD_KEY"]
			raw, err := f.a.Cache.Read(context.Background(), "operations/"+st.Operation.ID+"/build/"+key+"/failure.json", 4096)
			var d prepareDiagnostic
			if err != nil || json.Unmarshal(raw, &d) != nil || d.Transient == integrity {
				t.Fatalf("early failure lost classification: %s %v", raw, err)
			}
			f.cloud.mu.Lock()
			f.cloud.failed = true
			f.cloud.complete = true
			f.cloud.mu.Unlock()
			st = f.tick()
			want := "prepare"
			if integrity {
				want = "prepare_failed"
			}
			if st.Operation.Phase != want {
				t.Fatalf("early failure outcome became %s", st.Operation.Phase)
			}
		})
	}
}

func TestPreparationExhaustionClearsRetryDetailOnActualPage(t *testing.T) {
	for _, exhaustion := range []string{"build", "budget"} {
		t.Run(exhaustion, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			f.cloud.failed = true
			// Drive two actual failed native outcomes, then observe the third in flight.
			f.tick()
			f.tick()
			f.tick()
			f.tick()
			f.tick()
			f.cloud.mu.Lock()
			f.cloud.complete = false
			f.cloud.mu.Unlock()
			st := f.tick()
			mode := "prepare-trusted"
			key := fmt.Sprintf("%s/1/3", mode)
			_, err := f.a.Cache.Write(context.Background(), "operations/"+st.Operation.ID+"/build/"+key+"/retry-1.json", prepareDiagnostic{Operation: st.Operation.ID, Execution: st.Operation.Execution, Key: key, Target: mode, Message: "Download interrupted. Retrying automatically.", Transient: true})
			if err != nil {
				t.Fatal(err)
			}
			st = f.tick()
			if st.Operation.Subphase != "Download interrupted. Retrying automatically." {
				t.Fatal("progress fixture did not cross worker boundary")
			}
			if exhaustion == "budget" {
				next := st
				next.Operation.Native["prepare-start"] = time.Now().Add(-121 * time.Minute).UTC().Format(time.RFC3339Nano)
				if err = f.store.Save(context.Background(), st, next); err != nil {
					t.Fatal(err)
				}
			} else {
				f.cloud.mu.Lock()
				f.cloud.complete = true
				f.cloud.mu.Unlock()
			}
			st = f.until("prepare_failed", 2)
			if st.Operation.Subphase != "" {
				t.Fatalf("stale failure detail: %q", st.Operation.Subphase)
			}
			page := HTTP{Controller: f.c}
			w := httptest.NewRecorder()
			page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
			if w.Code != 200 || strings.Contains(w.Body.String(), "Retrying automatically") || !strings.Contains(w.Body.String(), "Couldn’t prepare review tools. Your current version is still running.") {
				t.Fatalf("untruthful exhausted page: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestPreparationRecoveredBuildAndNextTargetResetRetryProgress(t *testing.T) {
	f := newPreparationReviewFixture(t)
	f.cloud.complete = false
	f.tick()
	st := f.tick()
	key := "prepare-trusted/1/1"
	d := prepareDiagnostic{Operation: st.Operation.ID, Execution: st.Operation.Execution, Key: key, Target: "prepare-trusted", Transient: true}
	if _, err := f.a.Cache.Write(context.Background(), "operations/"+d.Operation+"/build/"+key+"/retry-1.json", d); err != nil {
		t.Fatal(err)
	}
	st = f.tick()
	if st.Operation.Subphase != "Download interrupted. Retrying automatically." {
		t.Fatal("retry diagnostic not observed")
	}
	d.Transient = false
	d.Message = "Preparing review tools"
	if _, err := f.a.Cache.Write(context.Background(), "operations/"+d.Operation+"/build/"+key+"/resumed.json", d); err != nil {
		t.Fatal(err)
	}
	st = f.tick()
	if st.Operation.Subphase != "Preparing review tools" {
		t.Fatal("recovered helper kept interrupted progress")
	}
	f.cloud.mu.Lock()
	f.cloud.complete = true
	f.cloud.mu.Unlock()
	st = f.tick()
	if st.Operation.Subphase != "Preparing review tools" || f.cloud.starts != 2 {
		t.Fatal("next target kept interrupted progress")
	}
}

func TestPreparationBudgetAllowsHealthyProgressAndCompletedVerification(t *testing.T) {
	f := newPreparationReviewFixture(t)
	st := f.tick()
	next := st
	next.Operation.Native["prepare-start"] = time.Now().Add(-90 * time.Minute).UTC().Format(time.RFC3339Nano)
	if err := f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	// Ten builds require ten start ticks and one final completion observation;
	// completed target -> next target no longer burns an idle 60-second tick.
	for range 10 {
		st = f.tick()
		if st.Operation.Phase != "prepare" {
			t.Fatal("healthy pass exhausted too early")
		}
	}
	f.catalogStatus.Store(503)
	st = f.tick() // verification finishes; metadata remains unavailable
	if st.Operation.Native["build-status/prepare-verify/1/1"] != "SUCCEEDED" {
		t.Fatal("verification not complete")
	}
	next = st
	next.Operation.Native["prepare-start"] = time.Now().Add(-121 * time.Minute).UTC().Format(time.RFC3339Nano)
	if err := f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	f.catalogStatus.Store(0)
	starts := f.cloud.starts
	f.until("drain", 1)
	if f.cloud.starts != starts {
		t.Fatal("completed verification discarded at budget edge")
	}
}

type preparationObservedRead struct {
	maintenance.API
	reads   atomic.Int32
	waiting chan struct{}
}

func (o *preparationObservedRead) GetItem(ctx context.Context, in *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := o.API.GetItem(ctx, in, options...)
	if o.reads.Add(1) == 2 {
		close(o.waiting)
	}
	return out, err
}

func TestPreparationLateRegistrationWaitsAndRevocationRemainsInert(t *testing.T) {
	for _, action := range []string{"register", "fence", "retry", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newPreparationReviewFixture(t)
			st := f.tick()
			key := "prepare-trusted/1/1"
			next := st
			next.Operation.Native["build-request/"+key] = key
			if err := f.store.Save(context.Background(), st, next); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"MAR_OPERATION_ID": st.Operation.ID, "MAR_BUILD_MODE": "prepare-trusted", "MAR_BUILD_KEY": key, "MAR_EXECUTION": st.Operation.Execution, "MAR_ATTEMPT": "1", "MAR_WORKER_KEY": st.Operation.Target.Worker.Key, "MAR_WORKER_SHA256": st.Operation.Target.Compatibility.WorkerSHA, "CODEBUILD_BUILD_ID": "late-build"}
			observer := &preparationObservedRead{API: f.store.API, waiting: make(chan struct{})}
			helper := *f.a
			helper.Store.API = observer
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() { finished <- RunBuild(ctx, &helper, func(n string) string { return env[n] }) }()
			// Join even if an assertion fails. The intercepted read proves this
			// helper reached registration wait before the owner changes live state.
			joined := false
			defer func() {
				if !joined {
					cancel()
					<-finished
				}
			}()
			select {
			case <-observer.waiting:
			case err := <-finished:
				joined = true
				t.Fatalf("unregistered helper accessed dependencies: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			live, err := f.store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch action {
			case "register":
				next = live
				next.Operation.Native["build-id/"+key] = "late-build"
				err = f.store.Save(ctx, live, next)
			case "fence":
				_, err = f.a.Reconcile(ctx, live.Operation)
			case "retry":
				if err = f.a.Failure(ctx, Tick{Operation: live.Operation.ID, Execution: live.Operation.Execution}); err == nil {
					live, _ = f.store.Read(ctx)
					f.native.executions[live.Operation.Execution].Status = "FAILED"
					err = f.c.Action(ctx, 1, live.Revision, "retry-prepare")
				}
			case "cancel":
				err = f.c.Action(ctx, 1, live.Revision, "cancel")
			}
			if err != nil {
				t.Fatal(err)
			}
			err = <-finished
			joined = true
			if action == "register" {
				// Only the registered build can reach our loopback ECR token failure.
				var api smithy.APIError
				if !errors.As(err, &api) || api.ErrorCode() != "ThrottlingException" {
					t.Fatalf("late registration failed: %v", err)
				}
			} else if !errors.Is(err, ErrStale) {
				t.Fatalf("late helper retained authority after %s: %v", action, err)
			}
		})
	}
}

func TestPreparationBudgetObservesNativeVerificationCompletedBeforePoll(t *testing.T) {
	f := newPreparationReviewFixture(t)
	for range 11 {
		f.tick()
	}
	st, err := f.store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	next := st
	next.Operation.Native["prepare-start"] = time.Now().Add(-121 * time.Minute).UTC().Format(time.RFC3339Nano)
	if err = f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	starts := f.cloud.starts
	f.until("drain", 1)
	if f.cloud.starts != starts {
		t.Fatal("budget expiry submitted another build")
	}
}

type preparationDelayedSave struct {
	maintenance.API
	delayed atomic.Bool
}

func (d *preparationDelayedSave) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if !d.delayed.Swap(true) {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return d.API.TransactWriteItems(ctx, in, options...)
}

func TestPreparationSlowRegistrationSaveCannotResubmitExpiredToken(t *testing.T) {
	f := newPreparationReviewFixture(t)
	st := f.tick()
	key := "prepare-trusted/1/1"
	next := st
	next.Operation.Native["build-request/"+key] = key
	next.Operation.Native["build-started/"+key] = time.Now().Add(-preparationLaunchWindow + 500*time.Millisecond).UTC().Format(time.RFC3339Nano)
	next.Operation.Native["build-launch-tries/"+key] = "1"
	if err := f.store.Save(context.Background(), st, next); err != nil {
		t.Fatal(err)
	}
	f.a.Store.API = &preparationDelayedSave{API: f.store.API}
	st = f.tick()
	if f.cloud.starts != 0 || st.Operation.Native["build-fenced/"+key] != "UNREGISTERED_FENCED" || nativePrepareTry(st.Operation, "prepare-trusted") != 2 {
		t.Fatal("slow save extended the idempotency resubmission window")
	}
}
