package publish

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/jackc/pgx/v5"
)

type qualificationServices struct {
	ctx                          context.Context
	endpoint, dsn, runID, bucket string
	client                       *s3.Client
	db                           *postgres.DB
}

func localServices(t *testing.T) qualificationServices {
	t.Helper()
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("explicit local service qualification required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	endpoint := os.Getenv("MAR_QUALIFICATION_S3_ENDPOINT")
	dsn := postgres.URLFromEnv()
	for name, raw := range map[string]string{"S3": endpoint, "PostgreSQL": dsn} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() != "127.0.0.1" {
			t.Fatalf("%s qualification endpoint must explicitly use 127.0.0.1", name)
		}
	}
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})

	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "mar-qualification-" + id
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	openCtx, cancelOpen := context.WithTimeout(ctx, 5*time.Second)
	db, err := postgres.OpenWithResume(openCtx, dsn, nil)
	cancelOpen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return qualificationServices{ctx, endpoint, dsn, id, bucket, client, db}
}

// Only GitHub is substituted here. The Publish task, AWS SDK, S3 HTTP service,
// immutable object verification, migrations and PostgreSQL transactions are real.
func TestLocalServicesPublication(t *testing.T) {
	q := localServices(t)
	ctx, db, bucket := q.ctx, q.db, q.bucket
	store := &artifacts.S3{Client: q.client}
	conn, err := pgx.Connect(ctx, q.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	for _, failure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success-and-recovery", true: "provider-failure"}[failure], func(t *testing.T) {
			fx := newFixture(t) // Constructs test input; never used as the running store.
			fx.runID, err = artifacts.NewID()
			if err != nil {
				t.Fatal(err)
			}
			fx.run.RunID, fx.provider.RunID, fx.norm.RunID = fx.runID, fx.runID, fx.runID
			fx.normalization.RunID, fx.warnings.RunID = fx.runID, fx.runID
			fx.store.Objects = map[string][]byte{}
			if failure {
				fx.provider.Outcome = "failed"
				fx.provider.Classification = "native_failed"
				fx.provider.NativeOutput = nil
			}
			fx.putAll()
			req := fx.request(!failure)
			req.Bucket = bucket
			for key, body := range fx.store.Objects {
				contentType := "application/octet-stream"
				if strings.HasSuffix(key, ".gz") {
					contentType = "application/gzip"
				}
				size, sum := artifacts.HashBytes(body)
				if err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
					t.Fatal(err)
				}
				var read bytes.Buffer
				if err := store.GetVerified(ctx, bucket, key, &read, size, sum); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(read.Bytes(), body) {
					t.Fatal("S3 changed artifact bytes")
				}
			}
			// Conditional writes must not overwrite the retained evidence.
			key := fx.key(artifacts.PrepareResultPath)
			body := fx.store.Objects[key]
			if len(body) == 0 {
				t.Fatal("Prepare result fixture is missing")
			}
			replacement := bytes.Clone(body)
			replacement[len(replacement)-1] ^= 1
			replacementSize, replacementSHA := artifacts.HashBytes(replacement)
			if err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(replacement), replacementSize, replacementSHA, "application/gzip"); !errors.Is(err, artifacts.ErrAlreadyExists) {
				t.Fatalf("immutable write not enforced: %v", err)
			}
			size, sum := artifacts.HashBytes(body)
			var original bytes.Buffer
			if err := store.GetVerified(ctx, bucket, key, &original, size, sum); err != nil || !bytes.Equal(original.Bytes(), body) {
				t.Fatalf("original Prepare result was not preserved: %v", err)
			}
			var bad bytes.Buffer
			if err := store.GetVerified(ctx, bucket, key, &bad, size, strings.Repeat("0", 64)); err == nil {
				t.Fatal("incorrect checksum accepted")
			}
			pub := &FakePublisher{Login: "qualification-bot", NextID: time.Now().UnixNano()}
			deps := Deps{Store: store, DB: db, Publisher: pub}
			first, err := Run(ctx, req, deps)
			if err != nil {
				t.Fatal(err)
			}
			second, err := Run(ctx, req, deps)
			if err != nil {
				t.Fatal(err)
			}
			if failure {
				if first.Outcome != "failed" || second.Outcome != "failed" || pub.Creates != 0 {
					t.Fatal("failed provider produced false success or publication")
				}
			} else if !first.Created || !second.Reused || pub.Creates != 1 {
				t.Fatal("Publish retry duplicated or lost publication")
			}
			var count int
			if err := conn.QueryRow(ctx, "SELECT count(*) FROM review_runs WHERE run_id=$1", fx.runID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("run persistence: count=%d err=%v", count, err)
			}
			if err := conn.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id=$1", fx.runID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 2
			if failure {
				want = 1
			}
			if count != want {
				t.Fatalf("attempt history: want %d got %d", want, count)
			}
		})
	}
}
