package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type connectRecord struct {
	Level      string   `json:"level"`
	Msg        string   `json:"msg"`
	Operation  string   `json:"operation"`
	RunID      string   `json:"run_id"`
	Attempt    int      `json:"attempt"`
	Retry      bool     `json:"retry"`
	ElapsedMS  *int64   `json:"elapsed_ms"`
	ResumeMS   *int64   `json:"resume_elapsed_ms"`
	Reason     string   `json:"reason"`
	Detail     string   `json:"detail"`
	SQLState   string   `json:"sqlstate"`
	ErrorTypes []string `json:"error_types"`
}

func connectRecords(t *testing.T, logs *bytes.Buffer) []connectRecord {
	t.Helper()
	var out []connectRecord
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record connectRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("invalid structured log %q: %v", line, err)
		}
		if record.Msg == "database_connect_attempt_failed" || record.Msg == "operation_failed" {
			out = append(out, record)
		}
	}
	return out
}

func closedPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// resumeTimeOnly reports whether a connection record carries the time since
// the resume began under its own field: resume_elapsed_ms on operation_failed
// (where elapsed_ms means one attempt) and elapsed_ms on the terminal line.
func resumeTimeOnly(r connectRecord) bool {
	if r.Msg == "operation_failed" {
		return r.ElapsedMS == nil && r.ResumeMS != nil && *r.ResumeMS >= 0
	}
	return r.ResumeMS == nil && r.ElapsedMS != nil && *r.ElapsedMS >= 0
}

// rejectingServer answers every connection like an Aurora cluster that is
// still resuming (FATAL 57P03).
func rejectingServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			var size [4]byte
			if _, err := io.ReadFull(conn, size[:]); err == nil {
				if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4); err == nil {
					fields := []byte("SFATAL\x00VFATAL\x00C57P03\x00Mstarting up\x00\x00")
					msg := []byte{'E', 0, 0, 0, 0}
					binary.BigEndian.PutUint32(msg[1:], uint32(4+len(fields)))
					_, _ = conn.Write(append(msg, fields...))
				}
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String()
}

// retryAnnouncedWriter runs announced once, after the first operation_failed
// line is written.
type retryAnnouncedWriter struct {
	bytes.Buffer
	announced func()
}

func (w *retryAnnouncedWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if w.announced != nil && bytes.Contains(p, []byte(`"msg":"operation_failed"`)) {
		w.announced()
		w.announced = nil
	}
	return n, err
}

// A resume whose announced retry never runs still ends with one terminal line
// for its last attempt, whether the caller cancels the wait or the wait
// reaches the resume deadline.
func TestOpenWithResumeEndsAnnouncedRetryWithTerminalLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry time.Duration
		setup func(*retryAnnouncedWriter) (context.Context, error)
	}{
		{"cancelled during wait", 10 * time.Second, func(w *retryAnnouncedWriter) (context.Context, error) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			w.announced = cancel
			return ctx, context.Canceled
		}},
		{"wait reaches deadline", 100 * time.Millisecond, func(w *retryAnnouncedWriter) (context.Context, error) {
			// The first attempt must end 100 ms before the deadline for its
			// retry to be announced; three seconds leaves a slow runner room.
			ctx := delayedDeadlineContext{Context: context.Background(), deadline: time.Now().Add(3 * time.Second)}
			w.announced = func() { time.Sleep(time.Until(ctx.deadline)) }
			return ctx, context.DeadlineExceeded
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := resumeRetry
			resumeRetry = tc.retry
			t.Cleanup(func() { resumeRetry = previous })
			logs := &retryAnnouncedWriter{}
			ctx, ended := tc.setup(logs)
			_, err := OpenWithResume(ctx, fmt.Sprintf("postgres://mar:mar@%s/db?sslmode=disable", rejectingServer(t)), slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("run_id", "abcdefghijklmnop"))
			if !errors.Is(err, ended) {
				t.Fatalf("resume end was not classified: %v", err)
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "57P03" {
				t.Fatalf("last connection cause was dropped: %v", err)
			}
			assertAuthored(t, err, "database connection failed (server_unavailable, SQLSTATE 57P03) after 1 attempt")
			records := connectRecords(t, &logs.Buffer)
			if len(records) != 2 {
				t.Fatalf("want an announced retry and one terminal line, got %+v", records)
			}
			for i, want := range []string{"operation_failed", "database_connect_attempt_failed"} {
				r := records[i]
				if r.Msg != want || r.Level != map[bool]string{true: "DEBUG", false: "WARN"}[i == 0] || r.Attempt != 1 || r.Retry != (i == 0) || r.Reason != "server_unavailable" ||
					r.SQLState != "57P03" || r.RunID != "abcdefghijklmnop" || len(r.ErrorTypes) == 0 || !resumeTimeOnly(r) {
					t.Fatalf("record %d: %+v", i, r)
				}
			}
		})
	}
}

func TestOpenWithResumeLogsEachAttemptAndKeepsLastCause(t *testing.T) {
	previous := resumeRetry
	resumeRetry = 20 * time.Millisecond
	t.Cleanup(func() { resumeRetry = previous })
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("run_id", "abcdefghijklmnop")
	// Two retryable startup rejections followed by an authentication failure
	// make the final attempt deterministic, regardless of scheduling speed.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, code := range []string{"57P03", "57P03", "28P01"} {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			var size [4]byte
			if _, err := io.ReadFull(conn, size[:]); err == nil {
				if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4); err == nil {
					fields := []byte("SFATAL\x00VFATAL\x00C" + code + "\x00MPRIVATE_SERVER_DETAIL\x00\x00")
					msg := []byte{'E', 0, 0, 0, 0}
					binary.BigEndian.PutUint32(msg[1:], uint32(4+len(fields)))
					_, _ = conn.Write(append(msg, fields...))
				}
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err = OpenWithResume(ctx, fmt.Sprintf("postgres://mar:PRIVATE_PASSWORD@%s/db?sslmode=disable", listener.Addr()), log)
	if err == nil {
		t.Fatal("rejected startup connected")
	}
	var last *pgconn.PgError
	if !errors.As(err, &last) || last.Code != "28P01" {
		t.Fatalf("last connection cause was dropped: %v", err)
	}
	records := connectRecords(t, &logs)
	if len(records) != 3 {
		t.Fatalf("want three logged attempts, got %+v", records)
	}
	assertAuthored(t, err, "database connection failed (authentication_failed, SQLSTATE 28P01) after 3 attempts")
	for i, record := range records {
		reason, code := "server_unavailable", "57P03"
		message, operation := "operation_failed", "database_connect"
		if i == 2 {
			reason, code = "authentication_failed", "28P01"
			message, operation = "database_connect_attempt_failed", ""
		}
		if record.Level != map[bool]string{true: "DEBUG", false: "WARN"}[i < 2] || record.Attempt != i+1 || record.Reason != reason || record.SQLState != code || record.Retry != (i < 2) ||
			record.Msg != message || record.Operation != operation || !resumeTimeOnly(record) ||
			record.RunID != "abcdefghijklmnop" || len(record.ErrorTypes) == 0 || record.Detail != "database connection failed ("+reason+", SQLSTATE "+code+")" {
			t.Fatalf("attempt record %d: %+v", i, record)
		}
	}
	if strings.Contains(logs.String()+err.Error(), "PRIVATE_") {
		t.Fatal("connection credentials leaked")
	}
}

func TestOpenWithResumeDeadlineKeepsAttemptCause(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			held = append(held, conn) // accept the socket but never answer the startup message
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		for _, conn := range held {
			_ = conn.Close()
		}
	})
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err = OpenWithResume(ctx, fmt.Sprintf("postgres://mar:mar@%s/db?sslmode=disable", listener.Addr()), slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline classification lost: %v", err)
	}
	assertAuthored(t, err, "database connection failed (timeout) after 1 attempt")
	records := connectRecords(t, &logs)
	if len(records) != 1 || records[0].Msg != "database_connect_attempt_failed" || records[0].Reason != "timeout" || records[0].Retry || !resumeTimeOnly(records[0]) {
		t.Fatalf("records=%+v", records)
	}
}

// Model the interval after a deadline but before its cancellation is delivered.
type delayedDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c delayedDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

type deadlineLogWriter struct {
	bytes.Buffer
	deadline time.Time
}

func (w *deadlineLogWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	time.Sleep(time.Until(w.deadline))
	return n, err
}

func TestOpenWithResumeDeadlineBeforeCancellationPreservesBothCauses(t *testing.T) {
	ctx := delayedDeadlineContext{Context: context.Background(), deadline: time.Now().Add(100 * time.Millisecond)}
	logs := &deadlineLogWriter{deadline: ctx.deadline}
	_, err := OpenWithResume(ctx, fmt.Sprintf("postgres://mar:mar@%s/db?sslmode=disable", closedPort(t)), slog.New(slog.NewJSONHandler(logs, nil)))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("deadline and last connection cause must both survive: %v", err)
	}
	records := connectRecords(t, &logs.Buffer)
	if len(records) != 1 || records[0].Reason != "connection_refused" {
		t.Fatalf("attempt records=%+v", records)
	}
	assertAuthored(t, err, "database connection failed (connection_refused) after 1 attempt")
}

func TestConfigurationFailuresAreAuthored(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func() error
		want string
	}{
		{"missing url", func() error { _, err := Open(context.Background(), ""); return err }, "database URL is not configured"},
		{"invalid url", func() error { _, err := Open(context.Background(), "postgres://%invalid"); return err }, "database URL is invalid"},
		{"missing secret", func() error { _, err := URLFromSecret(""); return err }, "database secret is not configured"},
		{"invalid secret", func() error { _, err := URLFromSecret(`{"username":"u"}`); return err }, "database secret is invalid"},
		{"malformed secret", func() error { _, err := URLFromSecret("not json"); return err }, "database secret is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertAuthored(t, tc.err(), tc.want)
		})
	}
}

// resumingProxy answers the first connection like an Aurora cluster that is
// still resuming (FATAL 57P03) and forwards every later connection to target.
func resumingProxy(t *testing.T, target string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for first := true; ; first = false {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if first {
				var size [4]byte
				if _, err := io.ReadFull(conn, size[:]); err == nil {
					_, _ = io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4)
					fields := "SFATAL\x00VFATAL\x00C57P03\x00Mthe database system is starting up\x00\x00"
					msg := []byte{'E', 0, 0, 0, 0}
					binary.BigEndian.PutUint32(msg[1:], uint32(4+len(fields)))
					_, _ = conn.Write(append(msg, fields...))
				}
				_ = conn.Close()
				continue
			}
			upstream, err := net.Dial("tcp", target)
			if err != nil {
				_ = conn.Close()
				continue
			}
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = io.Copy(upstream, conn); _ = upstream.Close() }()
			go func() { defer wg.Done(); _, _ = io.Copy(conn, upstream); _ = conn.Close() }()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return listener.Addr().String()
}

func TestOpenWithResumeLogsRecoveryAfterRetryableRejection(t *testing.T) {
	rawURL := URLFromEnv()
	if rawURL == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("invalid MAR_DATABASE_URL")
	}
	previous := resumeRetry
	resumeRetry = 20 * time.Millisecond
	t.Cleanup(func() { resumeRetry = previous })
	parsed.Host = resumingProxy(t, parsed.Host)
	query := parsed.Query()
	query.Set("sslmode", "disable")
	parsed.RawQuery = query.Encode()
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	db, err := OpenWithResume(ctx, parsed.String(), slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("run_id", "abcdefghijklmnop"))
	if err != nil {
		t.Fatalf("resume did not recover: %v", err)
	}
	db.Close()
	records := connectRecords(t, &logs)
	if len(records) != 1 || records[0].Level != "DEBUG" || records[0].Attempt != 1 || !records[0].Retry ||
		records[0].Msg != "operation_failed" || records[0].Operation != "database_connect" || !resumeTimeOnly(records[0]) ||
		records[0].Reason != "server_unavailable" || records[0].SQLState != "57P03" || records[0].RunID != "abcdefghijklmnop" {
		t.Fatalf("failed attempt records=%+v", records)
	}
	var recovered struct {
		Level   string `json:"level"`
		Msg     string `json:"msg"`
		RunID   string `json:"run_id"`
		Attempt int    `json:"attempt"`
	}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		if bytes.Contains(line, []byte(`"database_connect_recovered"`)) {
			if err := json.Unmarshal(line, &recovered); err != nil {
				t.Fatal(err)
			}
		}
	}
	if recovered.Level != "DEBUG" || recovered.Attempt != 2 || recovered.RunID != "abcdefghijklmnop" {
		t.Fatalf("recovery record=%+v logs=%s", recovered, logs.String())
	}
	if strings.Contains(logs.String(), "starting up") {
		t.Fatal("server text leaked into logs")
	}
}

// PR #180 review: a lifecycle runtime whose database has no known schema logs
// MAR's explanation in database_connect_attempt_failed's detail, as main logged
// it in the raw error text.
func TestLifecycleSchemaCheckFailureIsExplained(t *testing.T) {
	rawURL := URLFromEnv()
	if rawURL == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, rawURL)
	if err != nil {
		t.Fatal("qualification database is unavailable")
	}
	defer admin.Close(context.Background())
	schema := fmt.Sprintf("mar_empty_schema_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	// Deferred after the connection close, so it runs first, on its own bound.
	defer func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dropCancel()
		if _, err := admin.Exec(dropCtx, "DROP SCHEMA "+schema); err != nil {
			t.Errorf("test schema %s was not dropped: %v", schema, err)
		}
	}()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("invalid MAR_DATABASE_URL")
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	t.Setenv("MAR_LIFECYCLE_TABLE", "lifecycle")
	var logs bytes.Buffer
	if db, err := OpenWithResume(ctx, parsed.String(), logctx.New(&logs, "test")); err == nil {
		db.Close()
		t.Fatal("a database without the lifecycle schema was accepted")
	}
	records := connectRecords(t, &logs)
	if len(records) != 1 || records[0].Msg != "database_connect_attempt_failed" || records[0].Level != "WARN" ||
		records[0].Attempt != 1 || records[0].Retry || records[0].ElapsedMS == nil || records[0].Reason != "connection_failed" ||
		records[0].Detail != "known lifecycle schema is not initialized; no review migration was attempted" {
		t.Fatalf("records = %+v", records)
	}
}
