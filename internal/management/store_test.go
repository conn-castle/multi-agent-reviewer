package management

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

type fakeDynamo struct {
	t          *testing.T
	item       map[string]dbtypes.AttributeValue
	queryCalls int
	conflict   bool
	fail       error
}

func (d *fakeDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.fail != nil {
		return nil, d.fail
	}
	if !aws.ToBool(in.ConsistentRead) {
		d.t.Error("revocation read is eventual")
	}
	return &dynamodb.GetItemOutput{Item: d.item}, nil
}
func (d *fakeDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if d.fail != nil {
		return nil, d.fail
	}
	switch aws.ToString(in.ConditionExpression) {
	case "attribute_not_exists(pk)":
		if d.item != nil {
			return nil, &dbtypes.ConditionalCheckFailedException{}
		}
	case "#data = :before":
		before, ok := in.ExpressionAttributeValues[":before"].(*dbtypes.AttributeValueMemberS)
		current, exists := d.item["data"].(*dbtypes.AttributeValueMemberS)
		if !ok || !exists || in.ExpressionAttributeNames["#data"] != "data" || before.Value != current.Value {
			return nil, &dbtypes.ConditionalCheckFailedException{}
		}
	default:
		d.t.Error("unconditional write")
	}
	if d.conflict {
		return nil, &dbtypes.ConditionalCheckFailedException{}
	}
	d.item = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func TestConnectionPointerCASUsesStoredBytesAndHasNoTTL(t *testing.T) {
	d := &fakeDynamo{t: t, item: map[string]dbtypes.AttributeValue{
		"pk":   &dbtypes.AttributeValueMemberS{Value: "connection:codex"},
		"sk":   &dbtypes.AttributeValueMemberS{Value: "current"},
		"data": &dbtypes.AttributeValueMemberS{Value: `{ "connection": { "id": "older" }, "extra": true }`},
	}}
	s := DynamoStore{API: d, Table: "auth"}
	ctx := context.Background()
	before, err := s.Get(ctx, "connection:codex", "current")
	if err != nil {
		t.Fatal(err)
	}
	after := Record{Connection: &ConnectionAttempt{ID: "newer"}}
	if err := s.Replace(ctx, "connection:codex", "current", before, after); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.item["expires"]; ok {
		t.Fatal("attempt pointer can expire while native login runs")
	}
	if err := s.Replace(ctx, "connection:codex", "current", before, after); !errors.Is(err, ErrExists) {
		t.Fatal("stale replacement accepted")
	}
}

// Builds saved by an earlier release must stay readable and replaceable.
func TestInstallationBuildsKeepTheirStoredForm(t *testing.T) {
	const saved = `{"installation_build":{"id":"arn:github-1","request":"r1","release":"rel","phase":"github","requested":1},"user":{"id":0,"login":"","type":""},"generation":"","grant":"","csrf":"","verifier":"","expires":0}`
	d := &fakeDynamo{t: t}
	s, ctx := DynamoStore{API: d, Table: "auth"}, context.Background()
	first := InstallationBuild{ID: "arn:github-1", Request: "r1", Release: "rel", Phase: "github", Requested: 1}
	if _, _, err := s.LoadBuild(ctx, "rel", "github"); !errors.Is(err, ErrMissing) {
		t.Fatalf("absent build: %v", err)
	}
	if err := s.SaveBuild(ctx, "", first); err != nil {
		t.Fatal(err)
	}
	want := key("installation-build:rel", "github")
	want["data"] = &dbtypes.AttributeValueMemberS{Value: saved}
	if !reflect.DeepEqual(d.item, want) {
		t.Fatalf("stored build changed: %v", d.item)
	}
	if err := s.SaveBuild(ctx, "", first); !errors.Is(err, githubonboarding.ErrBuildExists) {
		t.Fatalf("second create: %v", err)
	}
	d.item["data"] = &dbtypes.AttributeValueMemberS{Value: " " + saved}
	build, before, err := s.LoadBuild(ctx, "rel", "github")
	if err != nil || build == nil || *build != first || before != " "+saved {
		t.Fatalf("load: %+v %q %v", build, before, err)
	}
	next := first
	next.Request = "r2"
	if err := s.SaveBuild(ctx, before, next); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBuild(ctx, before, first); !errors.Is(err, githubonboarding.ErrBuildExists) {
		t.Fatalf("stale replacement: %v", err)
	}
}

func TestDynamoStoreReplacePersistsExpiresWhenSet(t *testing.T) {
	d := &fakeDynamo{t: t}
	s := DynamoStore{API: d, Table: "auth"}
	ctx := context.Background()
	initial := Record{Verifier: "v1", Expires: 100}
	if err := s.Create(ctx, "lifecycle-review:abc", "attempt", initial); err != nil {
		t.Fatal(err)
	}
	before, err := s.Get(ctx, "lifecycle-review:abc", "attempt")
	if err != nil {
		t.Fatal(err)
	}
	after := Record{Verifier: "v2", Expires: 200}
	if err := s.Replace(ctx, "lifecycle-review:abc", "attempt", before, after); err != nil {
		t.Fatal(err)
	}
	ttl, ok := d.item["expires"].(*dbtypes.AttributeValueMemberN)
	if !ok || ttl.Value != "200" {
		t.Fatalf("Replace did not persist expires attribute: %+v", d.item["expires"])
	}
}
func (d *fakeDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if d.fail != nil {
		return nil, d.fail
	}
	sk, _ := in.Key["sk"].(*dbtypes.AttributeValueMemberS)
	if (sk == nil || sk.Value != "cache") && in.ReturnValues != dbtypes.ReturnValueAllOld {
		d.t.Error("consume does not atomically return old value")
	}
	old := d.item
	d.item = nil
	return &dynamodb.DeleteItemOutput{Attributes: old}, nil
}
func (d *fakeDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if d.fail != nil {
		return nil, d.fail
	}
	if !aws.ToBool(in.ConsistentRead) || aws.ToString(in.KeyConditionExpression) != "pk = :pk" {
		d.t.Error("invalid grant query")
	}
	d.queryCalls++
	out := &dynamodb.QueryOutput{Items: []map[string]dbtypes.AttributeValue{d.item}}
	if d.queryCalls == 1 {
		out.LastEvaluatedKey = key("grants:test", "1")
	} else if len(in.ExclusiveStartKey) == 0 {
		d.t.Error("pagination omitted")
	}
	return out, nil
}

func TestDynamoConditionalWritesConsumeAndPagination(t *testing.T) {
	d := &fakeDynamo{t: t}
	s := DynamoStore{API: d, Table: "auth"}
	ctx := context.Background()
	r := Record{Verifier: "pkce", Expires: 123}
	if err := s.Create(ctx, "flow:hash", "value", r); err != nil {
		t.Fatal(err)
	}
	if ttl, ok := d.item["expires"].(*dbtypes.AttributeValueMemberN); !ok || ttl.Value != "123" {
		t.Fatal("TTL not numerical epoch seconds")
	}
	if got, err := s.Get(ctx, "flow:hash", "value"); err != nil || got.Verifier != "pkce" {
		t.Fatal("get failed")
	}
	if records, err := s.List(ctx, "grants:test"); err != nil || len(records) != 2 {
		t.Fatal("query pagination failed")
	}
	if got, err := s.Take(ctx, "flow:hash", "value"); err != nil || got.Verifier != "pkce" {
		t.Fatal("consume failed")
	}
	if _, err := s.Take(ctx, "flow:hash", "value"); !errors.Is(err, ErrMissing) {
		t.Fatal("consumed record replayed")
	}
	d.conflict = true
	if err := s.Create(ctx, "x", "y", r); !errors.Is(err, ErrExists) {
		t.Fatal("conflict lost")
	}
	d.item = map[string]dbtypes.AttributeValue{"data": &dbtypes.AttributeValueMemberS{Value: "not-json"}}
	if _, err := s.Get(ctx, "x", "y"); err == nil {
		t.Fatal("corrupt record accepted")
	}
	cause := errors.New("throttled")
	d.fail = cause
	if _, err := s.Get(ctx, "x", "y"); !errors.Is(err, cause) {
		t.Fatalf("read cause discarded: %v", err)
	}
	if err := s.Create(ctx, "x", "y", r); !errors.Is(err, cause) {
		t.Fatalf("write cause discarded: %v", err)
	}
	if _, err := s.Take(ctx, "x", "y"); !errors.Is(err, cause) {
		t.Fatalf("remove cause discarded: %v", err)
	}
	if _, err := s.List(ctx, "grants:test"); !errors.Is(err, cause) {
		t.Fatalf("list cause discarded: %v", err)
	}
}

type fakeParameters struct {
	value   string
	put     *ssm.PutParameterInput
	absent  bool
	gets    int
	batches int
}

func (p *fakeParameters) lookup(name string) (*ssmtypes.Parameter, error) {
	if name == managementconfig.OutputsParameter {
		return &ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(`{"url":"https://workspace.example/"}`)}, nil
	}
	if p.absent {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(p.value)}, nil
}
func (p *fakeParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	p.gets++
	param, err := p.lookup(aws.ToString(in.Name))
	if err != nil {
		return nil, err
	}
	return &ssm.GetParameterOutput{Parameter: param}, nil
}
func (p *fakeParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	p.batches++
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		param, err := p.lookup(name)
		if err != nil {
			out.InvalidParameters = append(out.InvalidParameters, name)
			continue
		}
		out.Parameters = append(out.Parameters, *param)
	}
	return out, nil
}
func (p *fakeParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.put = in
	if p.value != "" && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	p.value = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func TestConfigureGeneratedOwnerSecureStorageAndPreservesIdentity(t *testing.T) {
	p := &fakeParameters{}
	ctx := context.Background()
	err := managementconfig.ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(p.put.Name) != managementconfig.ConfigParameter || p.put.Type != ssmtypes.ParameterTypeSecureString || aws.ToBool(p.put.Overwrite) {
		t.Fatal("unsafe config write")
	}
	getsBefore, batchesBefore := p.gets, p.batches
	c, err := managementconfig.LoadConfig(ctx, p)
	if err != nil || c.Owner.ID != 10 || c.Owner.Login != "owner" || c.Origin != "https://workspace.example" {
		t.Fatal("owner not bound to stable ID")
	}
	if p.batches-batchesBefore != 1 || p.gets != getsBefore {
		t.Fatalf("config load was not one GetParameters call: batches=%d gets=%d", p.batches-batchesBefore, p.gets-getsBefore)
	}
	if err = managementconfig.ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret"); err != nil {
		t.Fatalf("same generated configuration did not resume: %v", err)
	}
	if err = managementconfig.ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "different"); err == nil {
		t.Fatal("generated configuration replaced a different secret")
	}
	if err = managementconfig.ConfigureGeneratedOwner(ctx, p, User{ID: 20, Login: "alice", Type: "User"}, "client", "secret"); err == nil {
		t.Fatal("owner silently replaced")
	}
	next, err := managementconfig.LoadConfig(ctx, p)
	if err != nil || next.Generation != c.Generation || next.Owner.ID != c.Owner.ID {
		t.Fatal("refused owner change modified the saved generation or owner")
	}
	for _, origin := range []string{"http://localhost", "https://host/path", "https://host?x=1", "https://user:pass@host"} {
		next.Origin = origin
		if next.Valid() {
			t.Fatalf("accepted unsafe origin %s", origin)
		}
	}
	var stored map[string]any
	if json.Unmarshal([]byte(p.value), &stored) != nil {
		t.Fatal("invalid stored config")
	}
	if _, exists := stored["origin"]; exists {
		t.Fatal("deployment origin duplicated in secret")
	}
	p.absent = true
	if _, err := managementconfig.LoadConfig(ctx, p); !errors.Is(err, ErrMissing) {
		t.Fatal("missing config not distinguished")
	}
}

type generatedRaceParameters struct {
	stored      string
	configLoads int
}

func (p *generatedRaceParameters) outputs() ssmtypes.Parameter {
	return ssmtypes.Parameter{Name: aws.String(managementconfig.OutputsParameter), Value: aws.String(`{"url":"https://workspace.example/"}`)}
}

func (p *generatedRaceParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) != managementconfig.OutputsParameter {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	out := p.outputs()
	return &ssm.GetParameterOutput{Parameter: &out}, nil
}

func (p *generatedRaceParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	p.configLoads++
	out := &ssm.GetParametersOutput{Parameters: []ssmtypes.Parameter{p.outputs()}}
	if p.configLoads > 1 {
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(managementconfig.ConfigParameter), Value: aws.String(p.stored)})
		return out, nil
	}
	out.InvalidParameters = append(out.InvalidParameters, managementconfig.ConfigParameter)
	return out, nil
}

func (p *generatedRaceParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, &ssmtypes.ParameterAlreadyExists{}
}

func TestConfigureGeneratedResumesMatchingConcurrentWrite(t *testing.T) {
	f := newFixture(t)
	stored := Config{ClientID: "client", ClientSecret: "secret", Owner: f.user, Generation: secret()}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := &generatedRaceParameters{stored: string(raw)}
	err = managementconfig.ConfigureGeneratedOwner(ctx, p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	storedConfig, err := managementconfig.LoadConfig(ctx, p)
	if err != nil || storedConfig.Owner.ID != 10 || storedConfig.Origin != "https://workspace.example" {
		t.Fatalf("matching concurrent write: %+v %v", storedConfig, err)
	}
	if err = managementconfig.ConfigureGeneratedOwner(ctx, &generatedRaceParameters{stored: string(raw)}, User{ID: 10, Login: "owner", Type: "User"}, "client", "different"); err == nil {
		t.Fatal("mismatched concurrent write accepted")
	}
}

// outputsParameters fails the deployment-outputs read with err and records
// whether configuration was written.
type outputsParameters struct {
	err   error
	wrote bool
}

func (p *outputsParameters) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return nil, p.err
}
func (p *outputsParameters) GetParameters(context.Context, *ssm.GetParametersInput, ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	return &ssm.GetParametersOutput{}, nil
}
func (p *outputsParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.wrote = true
	return &ssm.PutParameterOutput{}, nil
}

func TestConfigureDistinguishesMissingFromUnreadableOutputs(t *testing.T) {
	for _, tc := range []struct {
		name, reason, message, code string
		err                         error
	}{
		{"absent", "outputs_missing", "check the application stack and its Parameter Store outputs", "", &ssmtypes.ParameterNotFound{Message: aws.String("raw-ssm-message")}},
		{"throttled", "outputs_read_failed", "management deployment outputs could not be read (ThrottlingException); retry the saved browser setup", "ThrottlingException", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "raw-ssm-message"}},
		{"denied", "outputs_read_failed", "management deployment outputs could not be read (AccessDeniedException); retry the saved browser setup", "AccessDeniedException", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw-ssm-message"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outputsParameters{err: tc.err}
			err := managementconfig.ConfigureGeneratedOwner(context.Background(), p, User{ID: 10, Login: "owner", Type: "User"}, "client", "secret")
			if err == nil || !strings.Contains(err.Error(), tc.message) || strings.Contains(err.Error(), "raw-ssm-message") {
				t.Fatalf("configure error: %v", err)
			}
			if got := reasonOf(err, ""); got != tc.reason {
				t.Fatalf("reason=%s, want %s", got, tc.reason)
			}
			d, ok := artifacts.ServiceDetails(err)
			if tc.code != "" && (!ok || d.Code != tc.code || d.Service != "SSM" || d.Operation != "GetParameter") {
				t.Fatalf("service metadata: %+v %v", d, ok)
			}
			if tc.code != "" && strings.Contains(err.Error(), "install a release") {
				t.Fatal("retryable read told the operator to install a release")
			}
			if p.wrote {
				t.Fatal("configuration written without deployment outputs")
			}
		})
	}
}

func TestGeneratedOwnerKeepsApprovedIDAfterUsernameReassignment(t *testing.T) {
	ctx := context.Background()
	p := &fakeParameters{}
	// No GitHub lookup client is passed: a later owner of this handle must
	// never become the installation's administrator.
	approved := User{ID: 77, Login: "reassigned-handle", Type: "User"}
	err := managementconfig.ConfigureGeneratedOwner(ctx, p, approved, "client", "secret")
	if err != nil {
		t.Fatal(err)
	}
	storedConfig, err := managementconfig.LoadConfig(ctx, p)
	if err != nil || storedConfig.Owner.ID != 77 {
		t.Fatalf("approved administrator not stored: %+v %v", storedConfig, err)
	}
	approved.Login = "renamed-owner"
	if err := managementconfig.ConfigureGeneratedOwner(ctx, p, approved, "client", "secret"); err != nil {
		t.Fatalf("rename prevented idempotent recovery: %v", err)
	}
	approved.ID = 999
	if err := managementconfig.ConfigureGeneratedOwner(ctx, p, approved, "client", "secret"); err == nil {
		t.Fatal("a different numeric identity replaced the administrator")
	}
	config, err := managementconfig.LoadConfig(ctx, p)
	if err != nil || config.Owner.ID != 77 {
		t.Fatalf("owner changed: %+v %v", config.Owner, err)
	}
}

func (s *memoryStore) GetLicenseCache(_ context.Context) (LicenseCache, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return LicenseCache{}, "", errors.New("store unavailable")
	}
	r, ok := s.records["licensing/cache"]
	if !ok {
		return LicenseCache{}, "", ErrMissing
	}
	var c LicenseCache
	if err := json.Unmarshal([]byte(r.stored), &c); err != nil {
		return LicenseCache{}, "", failure.New("invalid license cache record")
	}
	return c, r.stored, nil
}

func (s *memoryStore) PutLicenseCache(_ context.Context, beforeRaw string, after LicenseCache) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("store unavailable")
	}
	normalized, err := normalizeLicenseCache(after)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	current, exists := s.records["licensing/cache"]
	if beforeRaw == "" {
		if exists {
			return ErrExists
		}
	} else if !exists || current.stored != beforeRaw {
		return ErrExists
	}
	s.records["licensing/cache"] = Record{stored: string(raw)}
	return nil
}

func TestDynamoStoreLicenseCacheSchemaCASAndNoTTL(t *testing.T) {
	d := &fakeDynamo{t: t}
	s := DynamoStore{API: d, Table: "auth"}
	ctx := context.Background()

	if _, _, err := s.GetLicenseCache(ctx); !errors.Is(err, ErrMissing) {
		t.Fatalf("expected ErrMissing, got %v", err)
	}

	first := LicenseCache{
		InstallationID: "4b36e858-54bc-44a9-9221-e0b1a51cfe64",
		KeyAttempt:     "6df485c2-92b6-4e14-8964-bb1b0d3c7c11",
		Outcome:        "license",
		License: &licensing.License{
			AccountID:   "6a1fc394-df15-448f-b9d6-b78cdb0913ba",
			Use:         "commercial",
			Status:      "paid",
			PaidThrough: "2026-11-09T12:00:00Z",
			GitHubIDs:   []int64{583231},
		},
		PendingTrialStart: &PendingTrialStart{
			OperationID: "5920965c-2ff7-4b42-991f-bb7fb7aefea5",
			StartedAt:   "2026-10-09T17:03:00Z",
		},
		UpdatedAt:    "2026-10-09T17:03:00Z",
		LastOutageAt: "2026-10-09T17:05:00Z",
	}
	if err := s.PutLicenseCache(ctx, "", first); err != nil {
		t.Fatal(err)
	}
	if pk, ok := d.item["pk"].(*dbtypes.AttributeValueMemberS); !ok || pk.Value != "licensing" {
		t.Fatalf("unexpected pk: %+v", d.item["pk"])
	}
	if sk, ok := d.item["sk"].(*dbtypes.AttributeValueMemberS); !ok || sk.Value != "cache" {
		t.Fatalf("unexpected sk: %+v", d.item["sk"])
	}
	if _, hasExpires := d.item["expires"]; hasExpires {
		t.Fatal("sk=cache must omit DynamoDB expires TTL attribute")
	}

	dataAttr, ok := d.item["data"].(*dbtypes.AttributeValueMemberS)
	if !ok {
		t.Fatalf("missing data string attribute: %+v", d.item["data"])
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(dataAttr.Value), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"user", "generation", "grant", "csrf", "verifier", "expires", "denial"} {
		if _, exists := decoded[forbidden]; exists {
			t.Fatalf("unexpected key %q in sk=cache JSON: %s", forbidden, dataAttr.Value)
		}
	}
	for _, required := range []string{"installation_id", "key_attempt", "outcome", "license", "pending_trial_start", "updated_at", "last_outage_at"} {
		if _, exists := decoded[required]; !exists {
			t.Fatalf("missing key %q in sk=cache JSON: %s", required, dataAttr.Value)
		}
	}

	got, raw, err := s.GetLicenseCache(ctx)
	if err != nil || got.KeyAttempt != first.KeyAttempt || raw != dataAttr.Value {
		t.Fatalf("GetLicenseCache = %+v, %q, %v", got, raw, err)
	}

	// Duplicate create (empty beforeRaw) must fail with ErrExists.
	if err := s.PutLicenseCache(ctx, "", first); !errors.Is(err, ErrExists) {
		t.Fatalf("expected ErrExists on duplicate create, got %v", err)
	}

	// CAS update with stale raw must fail.
	denied := LicenseCache{
		InstallationID: first.InstallationID,
		KeyAttempt:     first.KeyAttempt,
		Outcome:        "denied",
		Denial: &LicenseDenial{
			HTTPStatus: 403,
			Code:       "installation_disconnected",
			RecordedAt: "2026-10-09T17:10:00Z",
		},
		UpdatedAt: "2026-10-09T17:10:00Z",
	}
	if err := s.PutLicenseCache(ctx, `{"stale":true}`, denied); !errors.Is(err, ErrExists) {
		t.Fatalf("expected ErrExists on stale CAS, got %v", err)
	}
	if err := s.PutLicenseCache(ctx, raw, denied); err != nil {
		t.Fatal(err)
	}
	if _, hasExpires := d.item["expires"]; hasExpires {
		t.Fatal("CAS update added expires TTL attribute")
	}
	deniedData := d.item["data"].(*dbtypes.AttributeValueMemberS).Value
	var deniedMap map[string]any
	if err := json.Unmarshal([]byte(deniedData), &deniedMap); err != nil {
		t.Fatal(err)
	}
	if _, hasLicense := deniedMap["license"]; hasLicense {
		t.Fatalf("denied sk=cache retained license field: %s", deniedData)
	}
}
