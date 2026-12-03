package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

func TestSchemaWindowAllowsApplyCheckSetupAndIdleStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   State
		allowed bool
	}{
		{name: "setup", state: State{Binding: Binding{Setup: true}}, allowed: true},
		{name: "no operation", state: State{}, allowed: true},
		{name: "terminal operation", state: State{Operation: &Operation{Phase: "failed", Step: "prepare"}}, allowed: true},
		{name: "running apply", state: State{Operation: &Operation{Phase: "running", Step: "apply"}}, allowed: true},
		{name: "running check", state: State{Operation: &Operation{Phase: "running", Step: "check"}}, allowed: true},
		{name: "running prepare", state: State{Operation: &Operation{Phase: "running", Step: "prepare"}}, allowed: false},
		{name: "running pause", state: State{Operation: &Operation{Phase: "running", Step: "pause"}}, allowed: false},
		{name: "running backup", state: State{Operation: &Operation{Phase: "running", Step: "backup"}}, allowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := schemaWindow(tc.state)
			if tc.allowed && err != nil {
				t.Fatalf("expected allowed, got %v", err)
			}
			if !tc.allowed && (err == nil || !strings.Contains(err.Error(), "schema initialization is not allowed")) {
				t.Fatalf("expected refusal, got %v", err)
			}
		})
	}
}

type memCacheS3 struct {
	objects map[string][]byte
	hashes  map[string]string
}

func (m *memCacheS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
		m.hashes = map[string]string{}
	}
	m.objects[aws.ToString(in.Key)] = body
	m.hashes[aws.ToString(in.Key)] = in.Metadata["sha256"]
	return &s3.PutObjectOutput{VersionId: aws.String("v1")}, nil
}

func (m *memCacheS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	body, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("missing key %s", key)
	}
	return &s3.GetObjectOutput{
		Body:                 io.NopCloser(bytes.NewReader(body)),
		ServerSideEncryption: stypes.ServerSideEncryptionAwsKms,
		SSEKMSKeyId:          aws.String("arn:aws:kms:us-east-1:111122223333:key/k"),
		Metadata:             map[string]string{"sha256": m.hashes[key]},
		VersionId:            aws.String("v1"),
	}, nil
}

func TestAWSMigrateLaunchesTaskVerifiesReceiptAndHandlesFailure(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	cacheS3 := &memCacheS3{}
	cache := Cache{API: cacheS3, Bucket: "cache", Account: "111122223333", KeyARN: "arn:aws:kms:us-east-1:111122223333:key/k"}

	var taskStatus atomic.Value
	taskStatus.Store("RUNNING")
	var exitCode atomic.Int32
	var runCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		switch {
		case strings.HasSuffix(target, ".GetParameter"):
			fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleSQL\":{\"Cluster\":\"arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-c\",\"Definition\":\"arn:aws:ecs:us-east-1:111122223333:task-definition/multi-agent-reviewer-lifecycle-sql:1\",\"Subnets\":[\"subnet-1\"],\"SecurityGroups\":[\"sg-1\"]}}"}}`)
		case strings.HasSuffix(target, ".RunTask"):
			n := runCount.Add(1)
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if n == 1 {
				// Verify MAR_SQL_MODE=migrate and MAR_SQL_RECEIPT are passed in container overrides.
				raw, _ := json.Marshal(in)
				if !strings.Contains(string(raw), "MAR_SQL_MODE") || !strings.Contains(string(raw), "migrate") {
					t.Errorf("missing MAR_SQL_MODE=migrate in RunTask: %s", string(raw))
				}
			}
			fmt.Fprintf(w, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-c/t-%d"}]}`, n)
		case strings.HasSuffix(target, ".DescribeTasks"):
			status := taskStatus.Load().(string)
			code := exitCode.Load()
			fmt.Fprintf(w, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-c/t-1","lastStatus":%q,"containers":[{"exitCode":%d}]}]}`, status, code)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: store, Cache: cache, SSM: ssm.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg)}
	b := Binding{AppStack: "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/1"}
	o := &Operation{ID: strings.Repeat("a", 64), Attempt: 1}
	saves := 0
	save := func() error { saves++; return nil }

	// Poll 1: launches task and observes RUNNING.
	done, err := a.migrate(ctx, b, o, save)
	if err != nil || done || o.MigrationTask == "" || o.MigrationToken == "" {
		t.Fatalf("poll 1: done=%v err=%v token=%q task=%q", done, err, o.MigrationToken, o.MigrationTask)
	}

	// Failure: task stops with exitCode 1 -> clears token & task for RetryChecks.
	taskStatus.Store("STOPPED")
	exitCode.Store(1)
	if done, err = a.migrate(ctx, b, o, save); err == nil || done || o.MigrationToken != "" || o.MigrationTask != "" {
		t.Fatalf("failed task should clear token/task: done=%v err=%v token=%q task=%q", done, err, o.MigrationToken, o.MigrationTask)
	}

	// Retry (attempt 2): succeeds with valid receipt.
	o.Attempt = 2
	exitCode.Store(0)
	taskStatus.Store("RUNNING")
	done, err = a.migrate(ctx, b, o, save)
	if err != nil || done || runCount.Load() != 2 {
		t.Fatalf("retry launch: done=%v err=%v runCount=%d", done, err, runCount.Load())
	}
	taskStatus.Store("STOPPED")
	sum := sha256.Sum256([]byte("catalog"))
	_, _ = cache.Write(ctx, "initialization/migration-"+o.MigrationToken+".json", SQLReceipt{
		Operation: o.MigrationToken,
		Baseline:  postgres.InstalledSchema{Schema: postgres.SchemaSourceID(), Catalog: hex.EncodeToString(sum[:])},
	})
	done, err = a.migrate(ctx, b, o, save)
	if err != nil || !done || !o.Migrated {
		t.Fatalf("completed migration failed: done=%v migrated=%v err=%v", done, o.Migrated, err)
	}
}

func TestAWSMigrateOverridesLifecycleKeyAcrossCrossStackEncryptionTransition(t *testing.T) {
	for _, tc := range []struct {
		name           string
		workerKeyARN   string
		taskDefKeyARN  string
		wantSSE        stypes.ServerSideEncryption
		wantKMSKeyID   string
	}{
		{
			name:          "none sentinel PhaseWorker overrides stale KMS task definition key",
			workerKeyARN:  "none",
			taskDefKeyARN: "arn:aws:kms:us-east-1:111122223333:key/legacy-recovery-key",
			wantSSE:       stypes.ServerSideEncryptionAes256,
			wantKMSKeyID:  "",
		},
		{
			name:          "KMS PhaseWorker overrides none task definition key",
			workerKeyARN:  "arn:aws:kms:us-east-1:111122223333:key/active-recovery-key",
			taskDefKeyARN: "none",
			wantSSE:       stypes.ServerSideEncryptionAwsKms,
			wantKMSKeyID:  "arn:aws:kms:us-east-1:111122223333:key/active-recovery-key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cacheS3 := &memoryCacheObjects{}
			cache := Cache{API: cacheS3, Bucket: "cache", Account: "111122223333", KeyARN: tc.workerKeyARN}

			var sawOverrideKey bool
			var receiptKey string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := r.Header.Get("X-Amz-Target")
				switch {
				case strings.HasSuffix(target, ".GetParameter"):
					fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleSQL\":{\"Cluster\":\"arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-c\",\"Definition\":\"arn:aws:ecs:us-east-1:111122223333:task-definition/multi-agent-reviewer-lifecycle-sql:1\",\"Subnets\":[\"subnet-1\"],\"SecurityGroups\":[\"sg-1\"]}}"}}`)
				case strings.HasSuffix(target, ".GetItem"):
					fmt.Fprint(w, `{}`)
				case strings.HasSuffix(target, ".RunTask"):
					var in struct {
						Overrides struct {
							ContainerOverrides []struct {
								Name        string `json:"name"`
								Environment []struct {
									Name  string `json:"name"`
									Value string `json:"value"`
								} `json:"environment"`
							} `json:"containerOverrides"`
						} `json:"overrides"`
					}
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						t.Fatalf("decode RunTask: %v", err)
					}
					// Start from the LifecycleSQL task definition's stale environment and apply ECS ContainerOverrides.
					env := map[string]string{
						"MAR_LIFECYCLE_CACHE": "cache",
						"MAR_AWS_ACCOUNT":     "111122223333",
						"MAR_LIFECYCLE_KEY":   tc.taskDefKeyARN,
					}
					for _, co := range in.Overrides.ContainerOverrides {
						if co.Name == "host" {
							for _, kv := range co.Environment {
								env[kv.Name] = kv.Value
								if kv.Name == "MAR_LIFECYCLE_KEY" {
									sawOverrideKey = true
								}
							}
						}
					}
					sqlCache := Cache{
						API:     cacheS3,
						Bucket:  env["MAR_LIFECYCLE_CACHE"],
						Account: env["MAR_AWS_ACCOUNT"],
						KeyARN:  env["MAR_LIFECYCLE_KEY"],
					}
					sum := sha256.Sum256([]byte("catalog"))
					receiptKey = env["MAR_SQL_RECEIPT"]
					if _, err := sqlCache.Write(ctx, receiptKey, SQLReceipt{
						Operation: env["MAR_LIFECYCLE_OPERATION"],
						Baseline:  postgres.InstalledSchema{Schema: postgres.SchemaSourceID(), Catalog: hex.EncodeToString(sum[:])},
					}); err != nil {
						t.Fatalf("simulated LifecycleSQL Cache.Write failed: %v", err)
					}
					fmt.Fprint(w, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-c/t-override"}]}`)
				case strings.HasSuffix(target, ".DescribeTasks"):
					fmt.Fprint(w, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-c/t-override","lastStatus":"STOPPED","containers":[{"exitCode":0}]}]}`)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			cfg := syntheticConfig(server.URL)
			store := Store{API: dynamodb.NewFromConfig(cfg), Table: "lifecycle"}
			a := &AWS{Store: store, Cache: cache, SSM: ssm.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg)}
			b := Binding{AppStack: "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/1"}
			o := &Operation{ID: strings.Repeat("b", 64), Attempt: 1}
			save := func() error { return nil }

			done, err := a.migrate(ctx, b, o, save)
			if err != nil || !done || !o.Migrated {
				t.Fatalf("a.migrate failed: done=%v migrated=%v err=%v", done, o.Migrated, err)
			}
			if !sawOverrideKey {
				t.Fatal("RunTask ContainerOverrides omitted MAR_LIFECYCLE_KEY")
			}
			if cacheS3.sse[receiptKey] != tc.wantSSE || cacheS3.kmsID[receiptKey] != tc.wantKMSKeyID {
				t.Fatalf("receipt encryption got sse=%q kms=%q, want sse=%q kms=%q", cacheS3.sse[receiptKey], cacheS3.kmsID[receiptKey], tc.wantSSE, tc.wantKMSKeyID)
			}
		})
	}
}
