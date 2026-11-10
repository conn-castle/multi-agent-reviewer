package awsbody

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func testConfig() aws.Config {
	return aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", "")}
}

// The final socket write reaches the peer, but cannot return until Smithy's
// client handler has returned and closed the real request body. This is a
// synthetic interleaving, not a recording of hosted scheduling.
type gatedConn struct {
	net.Conn
	release   <-chan struct{}
	closed    chan struct{}
	once      sync.Once
	header    []byte
	remaining int
}

func (c *gatedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.header != nil {
		c.header = append(c.header, p[:n]...)
		if i := bytes.Index(c.header, []byte("\r\n\r\n")); i >= 0 {
			req, parseErr := http.ReadRequest(bufio.NewReader(bytes.NewReader(c.header)))
			if parseErr != nil {
				return n, parseErr
			}
			c.remaining = int(req.ContentLength) - (len(c.header) - i - 4)
			c.header = nil
		}
	} else {
		c.remaining -= n
	}
	if err == nil && c.header == nil && c.remaining == 0 {
		select {
		case <-c.release:
		case <-time.After(5 * time.Second):
			return n, context.DeadlineExceeded
		}
	}
	return n, err
}
func (c *gatedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}

func TestDynamoResponseSurvivesRequestClose(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		name := "baseline"
		if fixed {
			name = "fixed"
		}
		t.Run(name, func(t *testing.T) {
			release, finish := make(chan struct{}), make(chan struct{})
			var releaseOnce, finishOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }); finishOnce.Do(func() { close(finish) }) }
			defer unblock()
			payload := `{"Item":{"value":{"S":"` + strings.Repeat("x", 65536-27) + `"}}}`
			received := make(chan int, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				if err != nil {
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.Header().Set("X-Amz-Crc32", strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(payload))), 10))
				w.WriteHeader(200)
				_, _ = io.WriteString(w, payload[:1024])
				w.(http.Flusher).Flush()
				select {
				case <-finish:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, payload[1024:])
			}))
			defer srv.Close()
			writes := make(chan error, 1)
			conns := make(chan *gatedConn, 1)
			tr := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				c, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				g := &gatedConn{Conn: c, release: release, closed: make(chan struct{}), header: make([]byte, 0)}
				conns <- g
				return g, nil
			}}
			defer tr.CloseIdleConnections()
			cfg := testConfig()
			cfg.HTTPClient = &http.Client{Transport: tr, Timeout: 8 * time.Second}
			cfg.RetryMaxAttempts = 1
			if fixed {
				cfg.APIOptions = append(cfg.APIOptions, HideWriterTo)
			}
			// Last Deserialize middleware is adjacent to the native ClientHandler;
			// next returns only after that handler has closed the actual request body.
			cfg.APIOptions = append(cfg.APIOptions, func(s *middleware.Stack) error {
				return s.Deserialize.Add(middleware.DeserializeMiddlewareFunc("ForcedSchedule", func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
					out, meta, err := next.HandleDeserialize(ctx, in)
					if err != nil {
						unblock()
						return out, meta, err
					}
					resp := out.RawResponse.(*smithyhttp.Response)
					resp.Body = &countedBody{ReadCloser: resp.Body, done: received}
					releaseOnce.Do(func() { close(release) })
					select {
					case we := <-writes:
						if fixed && we != nil {
							t.Error("fixed request write failed")
						}
						if !fixed && we != io.EOF {
							t.Error("baseline did not reproduce exact request-write EOF")
						}
					case <-ctx.Done():
						t.Error("request-write event timed out")
					}
					if !fixed {
						select {
						case c := <-conns:
							select {
							case <-c.closed:
							case <-ctx.Done():
								t.Error("connection did not close")
							}
						case <-ctx.Done():
							t.Error("missing connection")
						}
					}
					finishOnce.Do(func() { close(finish) })
					return out, meta, err
				}), middleware.After)
			})
			client := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(srv.URL) })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) { writes <- i.Err }})
			out, err := client.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("synthetic"), Key: map[string]dtypes.AttributeValue{"pk": &dtypes.AttributeValueMemberS{Value: strings.Repeat("k", 32768)}}})
			var n int
			select {
			case n = <-received:
			case <-ctx.Done():
				t.Fatalf("response body was not counted: context=%v request=%v", ctx.Err(), err)
			}
			if fixed {
				if err != nil || out == nil || n != len(payload) {
					t.Fatalf("fixed response: full=%t decoded=%t", n == len(payload), err == nil)
				}
			} else {
				if err == nil || n >= len(payload) {
					t.Fatal("baseline did not truncate HTTP 200")
				}
			}
			t.Logf("forced schedule: request_write_eof=%t response_bytes=%d/%d decoded=%t", !fixed, n, len(payload), err == nil)
		})
	}
}

type countedBody struct {
	io.ReadCloser
	n    int
	done chan<- int
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, e := b.ReadCloser.Read(p)
	b.n += n
	return n, e
}
func (b *countedBody) Close() error { b.done <- b.n; return b.ReadCloser.Close() }

func TestDynamoRetryPreservesSignedBody(t *testing.T) {
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || int64(len(body)) != r.ContentLength || len(body) == 0 {
			t.Error("incomplete request body or content length")
		}
		sum := sha256.Sum256(body)
		hash := hex.EncodeToString(sum[:])
		if h := r.Header.Get("X-Amz-Content-Sha256"); h != "" && h != hash {
			t.Error("payload hash mismatch")
		}
		auth := r.Header.Get("Authorization")
		if auth == "" {
			t.Error("missing signature")
		}
		when, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		if err != nil {
			t.Error("invalid signing time")
		}
		clone := r.Clone(r.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = r.Host
		clone.Header.Del("Authorization")
		creds, _ := testConfig().Credentials.Retrieve(r.Context())
		if err := v4.NewSigner().SignHTTP(r.Context(), creds, clone, hash, "dynamodb", "us-east-1", when); err != nil || clone.Header.Get("Authorization") != auth {
			t.Error("signature does not cover received payload hash")
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if len(bodies) == 1 {
			body := `{"__type":"InternalServerError","message":"synthetic"}`
			w.Header().Set("X-Amz-Crc32", strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(body))), 10))
			w.WriteHeader(500)
			_, _ = io.WriteString(w, body)
			return
		}
		bodyText := `{"Item":{"pk":{"S":"synthetic"}}}`
		w.Header().Set("X-Amz-Crc32", strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(bodyText))), 10))
		_, _ = io.WriteString(w, bodyText)
	}))
	defer srv.Close()
	cfg, err := LoadConfig(context.Background(), config.WithRegion("us-east-1"), config.WithCredentialsProvider(testConfig().Credentials), config.WithHTTPClient(srv.Client()), config.WithAPIOptions([]func(*middleware.Stack) error{func(s *middleware.Stack) error { return nil }}))
	if err != nil {
		t.Fatal("synthetic config load failed")
	}
	if cfg.HTTPClient != srv.Client() || len(cfg.APIOptions) != 2 {
		t.Fatal("caller configuration changed")
	}
	client := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(srv.URL) })
	_, err = client.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String("synthetic"), Key: map[string]dtypes.AttributeValue{"pk": &dtypes.AttributeValueMemberS{Value: "synthetic"}}})
	if err != nil || len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("retry bodies preserved=%t native_attempts=%d success=%t", len(bodies) == 2 && bytes.Equal(bodies[0], bodies[1]), len(bodies), err == nil)
	}
}

func TestStreamSemantics(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "body")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("skip-payload"); err != nil {
		t.Fatal(err)
	}
	pipe, writer := io.Pipe()
	defer pipe.Close()
	defer writer.Close()
	for _, stream := range []io.Reader{bytes.NewReader([]byte("skip-payload")), strings.NewReader("skip-payload"), file, pipe, bytes.NewBufferString("nonseekable")} {
		seek, seekable := stream.(io.Seeker)
		if seekable {
			_, _ = seek.Seek(5, io.SeekStart)
		}
		req := smithyhttp.NewStackRequest().(*smithyhttp.Request)
		req, err := req.SetStream(stream)
		if err != nil {
			t.Fatal(err)
		}
		stack := middleware.NewStack("edge", smithyhttp.NewStackRequest)
		if err = HideWriterTo(stack); err != nil {
			t.Fatal(err)
		}
		_, _, err = stack.Finalize.HandleMiddleware(context.Background(), req, middleware.HandlerFunc(func(ctx context.Context, v interface{}) (interface{}, middleware.Metadata, error) {
			got := v.(*smithyhttp.Request)
			if !seekable {
				if got.GetStream() != stream {
					t.Error("nonseekable stream changed")
				}
				return nil, middleware.Metadata{}, nil
			}
			if !got.IsStreamSeekable() || got.ContentLength != 7 {
				t.Error("seekability or length changed")
			}
			body := got.Build(ctx).Body
			if _, ok := body.(io.WriterTo); ok {
				t.Error("WriterTo exposed")
			}
			data, e := io.ReadAll(body)
			if e != nil || string(data) != "payload" {
				t.Error("offset payload changed")
			}
			_ = body.Close()
			if e = got.RewindStream(); e != nil {
				t.Error(e)
			}
			data, e = io.ReadAll(got.GetStream())
			if e != nil || string(data) != "payload" {
				t.Error("rewind changed")
			}
			return nil, middleware.Metadata{}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
	}
}
