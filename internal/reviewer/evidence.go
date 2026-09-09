package reviewer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// EvidenceConfig belongs to the trusted host, never the native child. Prefix
// identifies one invocation; callers must not reuse it. No credential is stored
// in metadata. A nil Store retains the same immutable chunks locally.
type EvidenceConfig struct {
	Store                                 artifacts.Store
	Bucket, Prefix, Directory             string
	Provider, Model, Reasoning, Operation string
	Secrets                               []string
	Result                                *EvidenceReference
}

// EvidenceReference binds an immutable terminal index to its caller. Prefix
// is attempt-relative or an exact private object key, never a public URL.
type EvidenceReference struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Complete  bool   `json:"complete"`
	Gap       string `json:"gap,omitempty"`
}

type EvidenceChunk struct {
	Sequence  int       `json:"sequence"`
	Stream    string    `json:"stream"`
	Key       string    `json:"key"`
	Bytes     int       `json:"bytes"`
	SHA256    string    `json:"sha256"`
	Time      time.Time `json:"time"`
	ElapsedMS int64     `json:"elapsed_ms"`
	Redacted  bool      `json:"redacted"`
}

type EvidenceIndex struct {
	NativeVersion string          `json:"native_version,omitempty"`
	Unavailable   []string        `json:"unavailable"`
	Outcome       string          `json:"native_outcome"`
	Version       string          `json:"version"`
	Provider      string          `json:"provider"`
	Model         string          `json:"requested_model"`
	Reasoning     string          `json:"requested_reasoning"`
	Operation     string          `json:"operation"`
	Started       time.Time       `json:"started"`
	Finished      time.Time       `json:"finished"`
	ElapsedMS     int64           `json:"elapsed_ms"`
	ExitCode      int             `json:"exit_code"`
	Signal        string          `json:"signal,omitempty"`
	Complete      bool            `json:"complete"`
	Gap           string          `json:"gap,omitempty"`
	Chunks        []EvidenceChunk `json:"chunks"`
}

// A record is held until a newline, so unbounded credential forms cannot
// straddle writes. Oversize records fail closed explicitly. PEM uses block
// state rather than a finite lookbehind. Incomplete records remain unflushed
// until safe; a crash cannot preserve bytes that have not been committed.
type evidenceStream struct {
	c        *evidenceCapture
	name     string
	pending  []byte
	block    bool
	discard  bool
	safe     []byte
	redacted bool
}

type evidenceCapture struct {
	mu            sync.Mutex
	cfg           EvidenceConfig
	index         EvidenceIndex
	started       time.Time
	streams       []*evidenceStream
	stop          chan struct{}
	done          chan struct{}
	err           error
	storageFailed bool
}

const evidenceChunkBytes = 64 << 10

func startEvidence(cfg *EvidenceConfig) *evidenceCapture {
	if cfg == nil {
		return nil
	}
	now := time.Now()
	c := &evidenceCapture{cfg: *cfg, started: now, stop: make(chan struct{}), done: make(chan struct{})}
	c.index = EvidenceIndex{Version: "execution-evidence.v1", Provider: cfg.Provider, Model: cfg.Model, Reasoning: cfg.Reasoning, Operation: cfg.Operation, Started: now.UTC(), Chunks: []EvidenceChunk{}}
	c.index.NativeVersion = os.Getenv("MAR_NATIVE_VERSION")
	c.index.Unavailable = []string{"unemitted provider internals", "unflushed output after abrupt host loss"}
	switch cfg.Provider {
	case Claude:
		c.index.Unavailable = append(c.index.Unavailable, "native /review may omit tool/delta events and report zero API duration despite nonzero usage; scoped debug log is supplementary")
	case Codex:
		c.index.Unavailable = append(c.index.Unavailable, "only native JSONL events and final-message output exposed by the selected mode; hidden reasoning is unavailable")
	case Grok:
		c.index.Unavailable = append(c.index.Unavailable, "only native streaming-json events and scoped debug file exposed by the pinned CLI")
	case Antigravity:
		c.index.Unavailable = append(c.index.Unavailable, "only emitted native events and scoped log file; provider-side internal traces unavailable")
	}
	go func() {
		defer close(c.done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-c.stop:
				return
			case <-ticker.C:
				c.mu.Lock()
				// Flush completed safe records; silence does not fabricate progress.
				for _, s := range c.streams {
					s.commit()
				}
				c.mu.Unlock()
			}
		}
	}()
	return c
}

func (c *evidenceCapture) stream(name string) io.Writer {
	s := &evidenceStream{c: c, name: name}
	c.streams = append(c.streams, s)
	return s
}

// followFiles observes only explicitly named invocation-local diagnostic logs.
// It never scans a native home or copies credentials/session directories.
func (c *evidenceCapture) followFiles(paths []string) func() {
	if c == nil || len(paths) == 0 {
		return func() {}
	}
	type followed struct {
		path   string
		offset int64
		writer io.Writer
		seen   bool
	}
	files := make([]followed, len(paths))
	c.mu.Lock()
	for i, path := range paths {
		files[i] = followed{path: path, writer: c.stream(fmt.Sprintf("diagnostic-%d", i+1))}
	}
	c.mu.Unlock()
	stop := make(chan struct{})
	done := make(chan struct{})
	scan := func(final bool) {
		for i := range files {
			file := &files[i]
			f, err := os.OpenFile(file.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if os.IsNotExist(err) {
				if final && !file.seen {
					c.mu.Lock()
					c.gap("native diagnostic file was not emitted")
					c.mu.Unlock()
				}
				continue
			}
			if err != nil {
				c.mu.Lock()
				c.gap("native diagnostic file could not be read safely")
				c.mu.Unlock()
				continue
			}
			info, err := f.Stat()
			if err != nil || !info.Mode().IsRegular() || info.Size() < file.offset {
				f.Close()
				c.mu.Lock()
				c.gap("native diagnostic file changed or is not regular")
				c.mu.Unlock()
				continue
			}
			file.seen = true
			_, err = f.Seek(file.offset, io.SeekStart)
			if err == nil {
				var n int64
				n, err = io.Copy(file.writer, io.LimitReader(f, info.Size()-file.offset))
				file.offset += n
			}
			f.Close()
			if err != nil {
				c.mu.Lock()
				c.gap("native diagnostic file read failed")
				c.mu.Unlock()
			}
		}
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				scan(true)
				return
			case <-ticker.C:
				scan(false)
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (s *evidenceStream) Write(p []byte) (int, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	n := len(p)
	for _, b := range p {
		if s.discard {
			if b == '\n' {
				s.discard = false
			}
			continue
		}
		s.pending = append(s.pending, b)
		if b == '\n' {
			s.flush()
		}
		if len(s.pending) > 4<<20 {
			zero(s.pending)
			s.pending = nil
			s.discard = true
			s.c.gap("native record exceeds safe redaction buffer")
		}
	}
	return n, nil
}

func (s *evidenceStream) flush() {
	if len(s.pending) == 0 {
		return
	}
	raw := s.pending
	s.pending = nil
	defer zero(raw)
	// Match literal and JSON-escaped newlines in PEM data. Do not retain any
	// bytes of a key block, including the private payload on subsequent lines.
	if s.block {
		if bytes.Contains(raw, []byte("-----END ")) {
			s.block = false
		}
		return
	}
	pemRedacted := false
	if at := bytes.Index(raw, []byte("-----BEGIN ")); at >= 0 && bytes.Contains(raw[at:], []byte("PRIVATE KEY-----")) {
		pemRedacted = true
		s.block = !bytes.Contains(raw[at:], []byte("-----END "))
		raw = append(append([]byte{}, raw[:at]...), []byte("[REDACTED PRIVATE KEY]\n")...)
	}
	safe, changed := redactEvidence(raw, s.c.cfg.Secrets)
	s.safe = append(s.safe, safe...)
	s.redacted = s.redacted || changed || pemRedacted
	if len(s.safe) >= evidenceChunkBytes {
		s.commit()
	}
	zero(safe)
}

func (s *evidenceStream) commit() {
	s.c.put(s.name, s.safe, s.redacted)
	zero(s.safe)
	s.safe = nil
	s.redacted = false
}

func redactEvidence(raw []byte, secrets []string) ([]byte, bool) {
	var parsed any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&parsed) == nil {
		changed := redactJSONValue(&parsed, secrets)
		if changed {
			safe, err := json.Marshal(parsed)
			if err == nil {
				return append(safe, '\n'), true
			}
		}
	}
	return redactEvidenceText(raw, secrets)
}

// SafeDiagnostic rechecks already-redacted data at a container handoff. It is
// not a claim that arbitrary unknown or encoded credentials are detectable.
func SafeDiagnostic(body []byte) bool {
	safe, changed := redactEvidence(body, nil)
	zero(safe)
	return !changed
}

// LocalEvidenceReference reads only the host-owned terminal index. A missing
// index is explicit incomplete capture, including after abrupt container loss.
func LocalEvidenceReference(dir, key string) *EvidenceReference {
	ref := &EvidenceReference{Path: key, Gap: "terminal evidence index unavailable"}
	f, err := os.OpenFile(filepath.Join(dir, "index.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ref
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return ref
	}
	body, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if err != nil || len(body) > 8<<20 || !SafeDiagnostic(body) {
		return ref
	}
	var index EvidenceIndex
	if json.Unmarshal(body, &index) != nil || index.Version != "execution-evidence.v1" {
		return ref
	}
	ref.SHA256 = sha256Hex(body)
	ref.SizeBytes = int64(len(body))
	ref.Complete = index.Complete
	ref.Gap = index.Gap
	if !ref.Complete && ref.Gap == "" {
		ref.Gap = "capture incomplete"
	}
	return ref
}

// CheckOutput prevents known invocation credentials from reaching source
// findings/publication even if their format is not in the generic detectors.
func (c Config) CheckOutput(body []byte) error {
	var secrets []string
	if c.Evidence != nil {
		secrets = c.Evidence.Secrets
	}
	// Diagnostic redaction deliberately also masks ambiguous prose (for
	// example, "Bearer tokens"). Publication rejects actual known credentials
	// and high-confidence forms, not every conservative diagnostic mask.
	if publicationCredential(body, secrets) {
		return &Error{Provider: "", Phase: "output", Classification: CredentialDetected, Message: "credential-bearing output withheld; safe execution evidence retained", DiscardedSHA256: sha256Hex(body)}
	}
	return nil
}

func publicationCredential(body []byte, secrets []string) bool {
	if ContainsCredential(body) {
		return true
	}
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(body, []byte(secret)) {
			return true
		}
	}
	var value any
	if json.Unmarshal(body, &value) != nil {
		return false
	}
	var inspect func(any) bool
	inspect = func(value any) bool {
		switch v := value.(type) {
		case string:
			return publicationCredential([]byte(v), secrets)
		case map[string]any:
			for key, item := range v {
				if publicationCredential([]byte(key), secrets) || inspect(item) {
					return true
				}
			}
		case []any:
			for _, item := range v {
				if inspect(item) {
					return true
				}
			}
		}
		return false
	}
	return inspect(value)
}

func (c Config) writeOutput(provider, path string, body []byte) (OutputMeta, error) {
	if err := c.CheckOutput(body); err != nil {
		zero(body)
		return OutputMeta{}, err
	}
	return writeAcceptedOutput(provider, path, body)
}

var evidencePEM = regexp.MustCompile(`(?s)-----BEGIN (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----.*?(?:-----END (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----|$)`)
var diagnosticSecrets = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]+=*`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`),
	regexp.MustCompile(`(?i)["']?(?:access_token|refresh_token|id_token|client_secret)["']?\s*[:=]\s*["']?[^\s,"'}]+`),
}

func redactJSONValue(value *any, secrets []string) bool {
	changed := false
	switch v := (*value).(type) {
	case string:
		safe, c := redactEvidenceText([]byte(v), secrets)
		if c {
			*value = string(safe)
			changed = true
		}
	case map[string]any:
		for k, item := range v {
			normalized := strings.ToLower(strings.ReplaceAll(k, "_", ""))
			if normalized == "accesstoken" || normalized == "refreshtoken" || normalized == "idtoken" || normalized == "clientsecret" {
				if value, ok := item.(string); ok && value != "" && value != "[REDACTED]" {
					v[k] = "[REDACTED]"
					changed = true
					continue
				}
			}
			if redactJSONValue(&item, secrets) {
				v[k] = item
				changed = true
			}
		}
	case []any:
		for i := range v {
			if redactJSONValue(&v[i], secrets) {
				changed = true
			}
		}
	}
	return changed
}

func redactEvidenceText(raw []byte, secrets []string) ([]byte, bool) {
	out := append([]byte(nil), raw...)
	out = evidencePEM.ReplaceAll(out, []byte("[REDACTED PRIVATE KEY]"))
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		out = bytes.ReplaceAll(out, []byte(secret), []byte("[REDACTED]"))
		escaped, _ := json.Marshal(secret)
		if len(escaped) > 2 {
			out = bytes.ReplaceAll(out, escaped[1:len(escaped)-1], []byte("[REDACTED]"))
		}
	}
	for _, pattern := range credentialPatterns {
		out = pattern.ReplaceAll(out, []byte("[REDACTED]"))
	}
	for _, pattern := range diagnosticSecrets {
		out = pattern.ReplaceAllFunc(out, func(match []byte) []byte {
			if bytes.Contains(match, []byte("[REDACTED]")) {
				return match
			}
			return []byte("[REDACTED]")
		})
	}
	return out, !bytes.Equal(out, raw)
}

// ConfigureEvidence reads only this provider's existing credential files and
// registers known token fields in memory. It never serializes the registry.
func (cfg *Config) ConfigureEvidence(e EvidenceConfig) error {
	if cfg.ClaudeOAuthToken != "" {
		e.Secrets = append(e.Secrets, cfg.ClaudeOAuthToken)
	}
	root := cfg.AuthSource
	if root == "" {
		root = os.Getenv("REVIEWER_AUTH_SOURCE")
	}
	for _, rel := range CredentialRelPaths(e.Provider) {
		if root == "" {
			continue
		}
		body, err := readConfinedFile(filepath.Join(root, rel))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return classified(e.Provider, "evidence", LaunchFailed, "credential redaction registry could not be read")
		}
		var value any
		if json.Unmarshal(body, &value) == nil {
			collectCredentialValues(value, &e.Secrets)
		} else if e.Provider == Antigravity {
			e.Secrets = append(e.Secrets, strings.TrimSpace(string(body)))
		}
		zero(body)
	}
	cfg.Evidence = &e
	return nil
}

func collectCredentialValues(value any, out *[]string) {
	switch v := value.(type) {
	case map[string]any:
		for k, item := range v {
			key := strings.ToLower(strings.ReplaceAll(k, "_", ""))
			switch key {
			case "accesstoken", "refreshtoken", "idtoken", "apikey", "openaiapikey", "token":
				if s, ok := item.(string); ok && s != "" {
					*out = append(*out, s)
				}
			}
			collectCredentialValues(item, out)
		}
	case []any:
		for _, item := range v {
			collectCredentialValues(item, out)
		}
	}
}

func (c *evidenceCapture) gap(message string) {
	if c.err == nil {
		c.err = errors.New(message)
		c.index.Gap = message
	}
}

func (c *evidenceCapture) put(stream string, body []byte, redacted bool) {
	if c.storageFailed || len(body) == 0 {
		return
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	key := fmt.Sprintf("%s/%06d-%s", strings.TrimSuffix(c.cfg.Prefix, "/"), len(c.index.Chunks)+1, stream)
	if err := c.write(key, body, hash); err != nil {
		c.storageFailed = true
		c.gap("execution evidence storage failed")
		return
	}
	c.index.Chunks = append(c.index.Chunks, EvidenceChunk{Sequence: len(c.index.Chunks) + 1, Stream: stream, Key: key, Bytes: len(body), SHA256: hash, Time: time.Now().UTC(), ElapsedMS: time.Since(c.started).Milliseconds(), Redacted: redacted})
}

func (c *evidenceCapture) write(key string, body []byte, hash string) error {
	if c.cfg.Store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return c.cfg.Store.PutImmutable(ctx, c.cfg.Bucket, key, bytes.NewReader(body), int64(len(body)), hash, "application/octet-stream")
	}
	if c.cfg.Directory == "" {
		return errors.New("evidence destination absent")
	}
	if err := os.MkdirAll(c.cfg.Directory, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.cfg.Directory, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Link(f.Name(), filepath.Join(c.cfg.Directory, filepath.Base(key)))
}

func (c *evidenceCapture) finish(result ProcessResult, runErr error) error {
	if c == nil {
		return nil
	}
	close(c.stop)
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.streams {
		s.flush()
		s.commit()
		if s.block {
			c.gap("unterminated private-key block withheld")
		}
	}
	c.index.Finished = time.Now().UTC()
	c.index.ElapsedMS = time.Since(c.started).Milliseconds()
	c.index.ExitCode = result.ExitCode
	c.index.Signal = result.Signal
	c.index.Complete = c.err == nil
	c.index.Outcome = string(Classify(runErr))
	body, _ := json.MarshalIndent(c.index, "", "  ")
	sum := sha256.Sum256(body)
	err := c.write(strings.TrimSuffix(c.cfg.Prefix, "/")+"/index.json", body, hex.EncodeToString(sum[:]))
	if err != nil {
		c.gap("execution evidence index storage failed")
	}
	if c.cfg.Result != nil {
		*c.cfg.Result = EvidenceReference{Path: strings.TrimSuffix(c.cfg.Prefix, "/") + "/index.json", Complete: c.err == nil, Gap: c.index.Gap}
		if err == nil {
			c.cfg.Result.SHA256 = hex.EncodeToString(sum[:])
			c.cfg.Result.SizeBytes = int64(len(body))
		}
	}
	if c.err != nil {
		return classified(c.cfg.Provider, "evidence", InvalidOutput, c.index.Gap)
	}
	return nil
}
