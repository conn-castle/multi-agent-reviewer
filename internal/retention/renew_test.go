package retention

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type savedCheckpoint struct{ cp Checkpoint }

func (s *savedCheckpoint) Acquire(context.Context, time.Time) (Checkpoint, string, error) {
	return s.cp, "fixture-lease", nil
}
func (s *savedCheckpoint) Release(context.Context, string) error { return nil }
func (s *savedCheckpoint) Save(_ context.Context, cp Checkpoint, _ string) error {
	s.cp = cp
	return nil
}

func TestRenewalResumesByVersionAndSendsSignedChecksummedComplianceRequests(t *testing.T) {
	start := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	now := start
	cutoff := start.Add(-10 * 24 * time.Hour)
	wantUntil := start.Add(90 * 24 * time.Hour)
	nowString := func(t time.Time) string { return t.Format(time.RFC3339) }
	version := func(key, id string, when time.Time, latest bool) string {
		return fmt.Sprintf("<Version><Key>%s</Key><VersionId>%s</VersionId><LastModified>%s</LastModified><IsLatest>%t</IsLatest></Version>", key, id, nowString(when), latest)
	}
	empty := "<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>"
	var mu sync.Mutex
	listed := map[string]int{}
	put := map[string]int{}
	read := map[string]int{}
	fail := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		if r.Header.Get("X-Amz-Expected-Bucket-Owner") != "123456789012" {
			t.Error("request did not bind the bucket owner")
		}
		switch r.Method {
		case http.MethodGet:
			if q.Has("retention") {
				id := q.Get("versionId")
				read[id]++
				switch id {
				case "long-lock":
					fmt.Fprintf(w, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>%s</RetainUntilDate></Retention>", nowString(wantUntil.Add(time.Hour)))
				case "current":
					fmt.Fprintf(w, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>%s</RetainUntilDate></Retention>", nowString(wantUntil.Add(-time.Second)))
				default:
					t.Errorf("unexpected retention read %v", r.URL)
				}
				return
			}
			if !q.Has("versions") || r.URL.Path != "/test-artifacts" {
				t.Errorf("unexpected list request %v", r.URL)
			}
			marker := q.Get("key-marker") + ":" + q.Get("version-id-marker")
			prefix := q.Get("prefix")
			listed[prefix+marker]++
			switch prefix + marker {
			case "runs/:":
				fmt.Fprint(w, "<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>runs/a</NextKeyMarker><NextVersionIdMarker>marker</NextVersionIdMarker>"+
					version("runs/0/prepare/result.json.gz", "before-cutoff", cutoff.Add(-time.Second), true)+
					version("runs/a", "noncurrent", cutoff, false)+
					"<DeleteMarker><Key>runs/a</Key><VersionId>marker</VersionId><LastModified>"+nowString(cutoff)+"</LastModified><IsLatest>true</IsLatest></DeleteMarker></ListVersionsResult>")
			case "runs/runs/a:marker":
				fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>"+
					version("runs/b", "current", cutoff.Add(time.Second), true)+
					version("runs/lock", "long-lock", cutoff, true)+
					version("runs/new", "fresh", start.Add(time.Second), true)+"</ListVersionsResult>")
			case "ecs-stop-reports/:":
				fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>"+version("ecs-stop-reports/one.json", "stop", cutoff, true)+"</ListVersionsResult>")
			case "deployments/:":
				fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>"+version("deployments/one.json", "deployment", cutoff, true)+"</ListVersionsResult>")
			default:
				t.Errorf("unexpected version listing %v", r.URL)
				fmt.Fprint(w, empty)
			}
		case http.MethodPut:
			id := q.Get("versionId")
			put[id]++
			if !q.Has("retention") || id == "" {
				t.Errorf("unexpected PUT %v", r.URL)
			}
			if id == "current" && fail {
				http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
				return
			}
			if id == "long-lock" {
				http.Error(w, "<Error><Code>InvalidRequest</Code></Error>", http.StatusBadRequest)
				return
			}
			var body struct {
				Mode            string
				RetainUntilDate time.Time
			}
			raw, err := io.ReadAll(r.Body)
			if err != nil || xml.Unmarshal(raw, &body) != nil || body.Mode != "COMPLIANCE" || !body.RetainUntilDate.Equal(wantUntil) {
				t.Errorf("unexpected retention body %q, err %v", raw, err)
			}
			wantChecksum := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(raw)))
			if got := r.Header.Get("x-amz-checksum-crc32"); got != wantChecksum {
				t.Errorf("CRC32 header %q, wanted %q", got, wantChecksum)
			}
			for name, value := range map[string]string{"x-amz-sdk-checksum-algorithm": "CRC32", "x-amz-checksum-crc32": wantChecksum} {
				if r.Header.Get(name) != value || !strings.Contains(r.Header.Get("Authorization"), name) {
					t.Errorf("%s missing or unsigned: %q", name, r.Header.Get(name))
				}
			}
		default:
			t.Errorf("unexpected request %s %v", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cp := &savedCheckpoint{}
	worker := Worker{
		Objects: s3.New(s3.Options{
			Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			BaseEndpoint: aws.String(server.URL), UsePathStyle: true, Retryer: aws.NopRetryer{},
		}),
		Checkpoints: cp, Bucket: "test-artifacts", Owner: "123456789012", Cutoff: cutoff, Now: func() time.Time { return now },
	}
	if err := worker.Run(t.Context()); err == nil || cp.cp.Failures != 1 || cp.cp.KeyMarker != "runs/a" || cp.cp.VersionMarker != "marker" || !cp.cp.CycleStarted.Equal(start) {
		t.Fatalf("failed page advanced checkpoint: %+v, error %v", cp.cp, err)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	now = start.Add(31 * 24 * time.Hour)
	if err := worker.Run(t.Context()); err != nil || !cp.cp.LastCompleted.Equal(now) || !cp.cp.ProtectedUntil.Equal(wantUntil) || !cp.cp.CycleStarted.IsZero() || cp.cp.Failures != 0 {
		t.Fatalf("resumed cycle did not complete: %+v, error %v", cp.cp, err)
	}
	now = start.Add(59*24*time.Hour - time.Second)
	if err := worker.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(put) != 5 || put["noncurrent"] != 1 || put["current"] != 2 || put["stop"] != 1 || put["deployment"] != 1 ||
		read["current"] != 1 || read["long-lock"] < 1 || len(read) != 2 {
		t.Errorf("retention writes %v and fallback reads %v", put, read)
	}
	if listed["runs/:"] != 1 || listed["runs/runs/a:marker"] != 2 {
		t.Errorf("version listings: %v", listed)
	}
	now = start.Add(59 * 24 * time.Hour)
	wantUntil = now.Add(90 * 24 * time.Hour)
	mu.Unlock()
	if err := worker.Run(t.Context()); err != nil || !cp.cp.LastCompleted.Equal(now) || !cp.cp.ProtectedUntil.Equal(wantUntil) {
		t.Fatalf("completed expiry did not schedule the second cycle: %+v, %v", cp.cp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if put["noncurrent"] != 2 || put["fresh"] != 1 || listed["runs/:"] != 2 {
		t.Fatalf("new cycle did not visit history and the previously fresh version: lists %v, writes %v", listed, put)
	}
}

func TestRenewalResumesOldDeploymentCheckpoint(t *testing.T) {
	const saved = `{"cycleStarted":"2026-11-25T12:00:00Z","prefix":2,"keyMarker":"deployments/one.json","versionMarker":"v1"}`
	cp, err := decodeCheckpoint(map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: saved}})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		requests = append(requests, q.Get("prefix")+":"+q.Get("key-marker")+":"+q.Get("version-id-marker"))
		mu.Unlock()
		fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>")
	}))
	defer server.Close()
	checkpoints := &savedCheckpoint{cp: cp}
	now := cp.CycleStarted.Add(time.Hour)
	worker := Worker{
		Objects: s3.New(s3.Options{
			Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			BaseEndpoint: aws.String(server.URL), UsePathStyle: true, Retryer: aws.NopRetryer{},
		}),
		Checkpoints: checkpoints, Bucket: "test-artifacts", Owner: "123456789012",
		Cutoff: cp.CycleStarted.Add(-time.Hour), Now: func() time.Time { return now },
	}
	if err := worker.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(requests, ","); got != "deployments/:deployments/one.json:v1" ||
		!checkpoints.cp.LastCompleted.Equal(now) {
		t.Fatalf("old checkpoint resumed at %s, final state %+v", got, checkpoints.cp)
	}
}

type deadlineListing struct {
	t     *testing.T
	lists int
}

func (d *deadlineListing) ListObjectVersions(ctx context.Context, in *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	d.lists++
	if d.lists == 1 {
		return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(true), NextKeyMarker: aws.String("runs/sample"), NextVersionIdMarker: aws.String("sample-id")}, nil
	}
	if aws.ToString(in.KeyMarker) != "runs/sample" || aws.ToString(in.VersionIdMarker) != "sample-id" {
		d.t.Errorf("page cursor was not used: %+v", in)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (d *deadlineListing) PutObjectRetention(context.Context, *s3.PutObjectRetentionInput, ...func(*s3.Options)) (*s3.PutObjectRetentionOutput, error) {
	d.t.Error("attempted a retention write on an empty page")
	return nil, nil
}

func (d *deadlineListing) GetObjectRetention(context.Context, *s3.GetObjectRetentionInput, ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error) {
	d.t.Error("attempted a retention read on an empty page")
	return nil, nil
}

func TestRenewalStopsBeforeLambdaDeadlineWithLastCompletedPageSaved(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	cp := &savedCheckpoint{}
	objects := &deadlineListing{t: t}
	worker := Worker{Objects: objects, Checkpoints: cp, Cutoff: now, Now: func() time.Time { return now }}
	ctx, cancel := context.WithTimeout(t.Context(), deadlineReserve+250*time.Millisecond)
	defer cancel()
	if err := worker.Run(ctx); err != nil || ctx.Err() != nil || objects.lists != 2 ||
		cp.cp.KeyMarker != "runs/sample" || cp.cp.VersionMarker != "sample-id" ||
		!cp.cp.CycleStarted.Equal(now) || cp.cp.Failures != 0 {
		t.Fatalf("retained progress after deadline = %+v, listings %d, run error %v, parent error %v", cp.cp, objects.lists, err, ctx.Err())
	}
}
