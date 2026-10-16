package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// The task initializer and event recorder both use automatic verified recovery;
// this regression would fail with the old one-shot timing upload even though
// the generic artifact recovery tests passed.
func TestTimingWritersRecoverHTTPTimeout(t *testing.T) {
	for _, task := range []bool{true, false} {
		t.Run(map[bool]string{true: "task_reply_lost", false: "event_not_stored"}[task], func(t *testing.T) {
			var mu sync.Mutex
			objects := map[string][]byte{}
			var puts, gets int
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task" {
					io.WriteString(w, `{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`)
					return
				}
				mu.Lock()
				if r.Method == http.MethodPut {
					puts++
					n := puts
					mu.Unlock()
					body, _ := io.ReadAll(r.Body)
					if r.Header.Get("If-None-Match") != "*" {
						t.Error("unprotected write")
					}
					mu.Lock()
					if task || n > 1 {
						objects[r.URL.Path] = body
					}
					mu.Unlock()
					if n == 1 {
						select {
						case <-r.Context().Done():
						case <-release:
						}
						return
					}
					return
				}
				if r.URL.Query().Get("list-type") == "2" {
					key := r.URL.Query().Get("prefix")
					_, found := objects["/mar-test/"+key]
					mu.Unlock()
					io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
					if found {
						io.WriteString(w, "<Contents><Key>"+key+"</Key></Contents>")
					}
					io.WriteString(w, "</ListBucketResult>")
					return
				}
				gets++
				body := append([]byte(nil), objects[r.URL.Path]...)
				mu.Unlock()
				w.Write(body)
			}))
			transport := &http.Transport{Proxy: nil}
			defer func() { close(release); transport.CloseIdleConnections(); server.Close() }()
			client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), HTTPClient: &http.Client{Transport: transport}})
			store := &artifacts.S3{Client: client}
			trace := &Trace{store: store, bucket: "mar-test", prefix: "runs/abcdefghijklmnop/timing/test", start: time.Now()}
			if task {
				if err := trace.captureTaskTiming(context.Background(), server.Client(), server.URL+"/task"); err != nil {
					t.Fatal(err)
				}
			} else {
				trace.record(context.Background(), Event{Name: "model_call", Phase: "started"})
				if trace.err != nil {
					t.Fatal(trace.err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if task && (puts != 1 || gets != 1) || !task && (puts != 2 || gets != 0) {
				t.Fatalf("puts=%d gets=%d", puts, gets)
			}
			for key, body := range objects {
				if task && (!strings.HasSuffix(key, "/task.json") || !bytes.Contains(body, []byte("task-timing.v1"))) {
					t.Fatalf("wrong task record: %s", key)
				}
				if !task && (!strings.HasSuffix(key, "/0001.json") || !bytes.Contains(body, []byte("model_call"))) {
					t.Fatalf("event identity changed: %s", key)
				}
			}
		})
	}
}
