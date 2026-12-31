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
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// EvidenceConfig selects local capture or sealed storage for the trusted host.
// Prefix identifies one invocation. Credential values are screened from capture
// and omitted from metadata. Secrets holds only values supplied by the caller;
// ConfigureEvidence adds the provider's stored tokens to credentials.
type EvidenceConfig struct {
	Store                                 artifacts.Store
	Bucket, Prefix, Directory             string
	Provider, Model, Reasoning, Operation string
	ReviewIntensity                       string
	Secrets                               []string
	credentials                           *credentialRegistry
	Result                                *EvidenceReference
	Sealed                                *SealedCaptureConfig
	// Correlation identities, MAR-validated by the stage host, that name the
	// run and branch on evidence records. Empty identities are omitted.
	RunID, ReviewerID, AttemptID, ConsolidationAttemptID string
}

// correlation returns the set identities as slog key/value pairs.
func (c EvidenceConfig) correlation() []any {
	var attrs []any
	for _, id := range [][2]string{{"run_id", c.RunID}, {"reviewer_id", c.ReviewerID}, {logctx.ProviderAttemptID, c.AttemptID}, {"normalization_attempt_id", c.ConsolidationAttemptID}} {
		if id[1] != "" {
			attrs = append(attrs, id[0], id[1])
		}
	}
	return attrs
}

// EvidenceReference identifies captured evidence by the step's result key or
// the path to a local terminal index.json.
type EvidenceReference struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Complete  bool   `json:"complete"`
	Gap       string `json:"gap,omitempty"`
}

type EvidenceChunk struct {
	Invocation  int       `json:"invocation,omitempty"`
	UploadMS    int64     `json:"upload_ms"`
	CommittedAt time.Time `json:"committed_at"`
	Sequence    int       `json:"sequence"`
	Stream      string    `json:"stream"`
	Key         string    `json:"key"`
	Bytes       int       `json:"bytes"`
	SHA256      string    `json:"sha256"`
	Time        time.Time `json:"time"`
	ElapsedMS   int64     `json:"elapsed_ms"`
	Redacted    bool      `json:"redacted"`
}

type EvidenceIndex struct {
	MuseReviewUsage  *MuseReviewUsage     `json:"muse_review_usage,omitempty"`
	CodexReviewUsage *CodexReviewUsage    `json:"codex_review_usage,omitempty"`
	Invocations      []EvidenceInvocation `json:"invocations,omitempty"`
	FirstOutput      *time.Time           `json:"first_output_observed,omitempty"`
	LastOutput       *time.Time           `json:"last_output_observed,omitempty"`
	NativeStarted    *time.Time           `json:"native_started,omitempty"`
	NativeFinished   *time.Time           `json:"native_finished,omitempty"`
	NativeElapsedMS  *int64               `json:"native_elapsed_ms,omitempty"`
	CaptureFinished  time.Time            `json:"capture_finished"`
	Gaps             []EvidenceGap        `json:"gaps,omitempty"`
	NativeVersion    string               `json:"native_version,omitempty"`
	Unavailable      []string             `json:"unavailable"`
	Outcome          string               `json:"native_outcome"`
	Version          string               `json:"version"`
	Provider         string               `json:"provider"`
	Model            string               `json:"requested_model"`
	Reasoning        string               `json:"requested_reasoning"`
	ReviewIntensity  string               `json:"requested_review_intensity,omitempty"`
	Operation        string               `json:"operation"`
	Started          time.Time            `json:"started"`
	Finished         time.Time            `json:"finished"`
	ElapsedMS        int64                `json:"elapsed_ms"`
	ExitCode         int                  `json:"exit_code"`
	Signal           string               `json:"signal,omitempty"`
	Complete         bool                 `json:"complete"`
	Gap              string               `json:"gap,omitempty"`
	Chunks           []EvidenceChunk      `json:"chunks"`
}

// EvidenceInvocation identifies each process in a related native sequence.
// Invocation numbers link the command, output and diagnostics to the terminal state.
type EvidenceInvocation struct {
	Number         int        `json:"number"`
	Started        *time.Time `json:"started,omitempty"`
	Finished       *time.Time `json:"finished,omitempty"`
	ElapsedMS      *int64     `json:"elapsed_ms,omitempty"`
	ExitCode       int        `json:"exit_code"`
	Signal         string     `json:"signal,omitempty"`
	Outcome        string     `json:"outcome"`
	NativeStatus   string     `json:"native_status,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	Failure        string     `json:"failure,omitempty"`
}

type EvidenceGap struct {
	Reason     string `json:"reason"`
	Stream     string `json:"stream,omitempty"`
	Offset     int64  `json:"offset_bytes,omitempty"`
	Invocation int    `json:"invocation,omitempty"`
}

// A record is held until a newline, so unbounded credential forms cannot
// straddle writes. Oversize records fail closed explicitly. PEM uses block
// state rather than a finite lookbehind. Incomplete records remain unflushed
// until safe; a crash cannot preserve bytes that have not been committed.
type evidenceStream struct {
	invocation int
	c          *evidenceCapture
	name       string
	pending    []byte
	block      bool
	jsonPEM    map[string]bool
	discard    bool
	safe       []byte
	lastSafe   []byte
	screened   int // Number of secrets applied to safe and lastSafe.
	redacted   bool
	offset     int64
}

type evidenceCapture struct {
	sealed            *sealedCapture
	codex             *codexReviewCapture
	muse              *museReviewCapture
	diagnosticBytes   int64
	diagnosticFiles   int
	diagnosticEntries int
	invocation        int
	mu                sync.Mutex
	cfg               EvidenceConfig
	index             EvidenceIndex
	started           time.Time
	streams           []*evidenceStream
	stop              chan struct{}
	done              chan struct{}
	err               error
	storageFailed     bool
	closed            bool
	sequence          int
	pendingBytes      int
	uploads           chan evidenceUpload
	uploadDone        chan struct{}
	// ctx carries the caller's values without its cancellation, so records
	// and uploads outlive the native process but keep its correlation.
	ctx          context.Context
	uploadCtx    context.Context
	uploadCancel context.CancelFunc
}

type evidenceUpload struct {
	chunk EvidenceChunk
	body  []byte
}

const evidenceChunkBytes = 64 << 10
const evidenceStagingBytes = 64 << 20

// startEvidence begins capture for one native invocation. Its uploads and
// records use ctx's values (see internal/logctx) plus cfg's correlation
// identities, so their service_failure and gap records name the run and
// branch, but not ctx's cancellation: evidence is still retained after the
// native deadline ends the process.
func startEvidence(ctx context.Context, cfg *EvidenceConfig) *evidenceCapture {
	if cfg == nil {
		return nil
	}
	now := time.Now()
	c := &evidenceCapture{cfg: *cfg, started: now, stop: make(chan struct{}), done: make(chan struct{})}
	c.ctx = logctx.With(context.WithoutCancel(ctx), append(cfg.correlation(), "provider", cfg.Provider)...)
	c.uploadCtx, c.uploadCancel = context.WithCancel(c.ctx)
	c.uploadDone = make(chan struct{})
	if cfg.Sealed != nil && cfg.Sealed.Step != nil {
		c.sealed = cfg.Sealed.Step.begin(ctx, *cfg).sealed
	} else if cfg.Sealed != nil {
		c.startSealed()
	} else {
		c.uploads = make(chan evidenceUpload, 1024)
		go c.upload()
	}
	c.index = EvidenceIndex{Version: "execution-evidence.v1", Provider: cfg.Provider, Model: cfg.Model, Reasoning: cfg.Reasoning, Operation: cfg.Operation, Started: now.UTC(), Chunks: []EvidenceChunk{}}
	if cfg.Provider == Claude && cfg.Operation == "review" {
		c.index.ReviewIntensity = cfg.ReviewIntensity
		if c.index.ReviewIntensity == "" {
			c.index.ReviewIntensity = "medium"
		}
	}
	c.index.NativeVersion = os.Getenv("MAR_NATIVE_VERSION")
	c.index.Unavailable = []string{"unemitted provider internals", "unflushed output after abrupt host loss"}
	switch cfg.Provider {
	case Claude:
		c.index.Unavailable = append(c.index.Unavailable, "native /review may omit tool/delta events and report zero API duration despite nonzero usage; scoped debug log is supplementary")
	case Codex:
		c.index.Unavailable = append(c.index.Unavailable, "provider internals not emitted by the native CLI are unavailable; review session accounting is available only when scoped rollouts were captured")
	case Grok:
		c.index.Unavailable = append(c.index.Unavailable, "only native streaming-json events and scoped debug file exposed by the pinned CLI")
	case Muse:
		c.index.Unavailable = append(c.index.Unavailable, "emitted headless JSONL, bounded invocation-local session logs and bootstrap trace only; generated workflow script files, owner journals and provider-side internal traces unavailable")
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
	s := &evidenceStream{c: c, name: name, invocation: c.invocation}
	// Continuation reuses this capture with new writers. Flush any unterminated
	// record first: a BEGIN line still in pending has not set block yet.
	// The successor then takes over the previous same-named stream's PEM state.
	for i := len(c.streams) - 1; i >= 0; i-- {
		if c.streams[i].name != name {
			continue
		}
		prev := c.streams[i]
		prev.flush()
		s.block, prev.block = prev.block, false
		s.jsonPEM, prev.jsonPEM = prev.jsonPEM, nil
		break
	}
	c.streams = append(c.streams, s)
	return s
}

func (s *evidenceStream) Write(p []byte) (int, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	n := len(p)
	if s.c.closed {
		return n, nil
	}
	if n > 0 && (s.name == "stdout" || s.name == "stderr") {
		now := time.Now().UTC()
		if s.c.index.FirstOutput == nil {
			s.c.index.FirstOutput = &now
		}
		s.c.index.LastOutput = &now
	}
	for len(p) > 0 {
		next := bytes.IndexByte(p, '\n')
		complete := next >= 0
		if !complete {
			next = len(p) - 1
		}
		part := p[:next+1]
		p = p[next+1:]
		s.offset += int64(len(part))
		if s.discard {
			if complete {
				s.discard = false
			}
			continue
		}
		if len(s.pending)+len(part) > 4<<20 {
			zero(s.pending)
			s.pending = nil
			s.discard = !complete
			s.c.streamGap("native record exceeds safe redaction buffer", s)
			continue
		}
		s.pending = append(s.pending, part...)
		if complete {
			s.flush()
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
	if json.Valid(raw) {
		var parsed any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&parsed) == nil && s.redactJSONPEM(&parsed, "") {
			raw, _ = json.Marshal(parsed)
			raw = append(raw, '\n')
			pemRedacted = true
		}
	}
	// Complete JSON records delimit escaped strings. A PEM-looking source literal
	// inside one event must not consume subsequent unrelated JSON events.
	if at := privateKeyBegin.FindIndex(raw); !json.Valid(raw) && at != nil {
		pemRedacted = true
		s.block = !bytes.Contains(raw[at[0]:], []byte("-----END "))
		raw = append(append([]byte{}, raw[:at[0]]...), []byte("[REDACTED PRIVATE KEY]\n")...)
	}
	// A native stream can repeat progress records many thousands of times.
	// Reuse only an identical, already screened record, after the stateful
	// PEM checks above. Never cache raw bytes that needed redaction.
	secrets := s.rescreen()
	safe, changed := raw, false
	if !bytes.Equal(raw, s.lastSafe) {
		safe, changed = redactEvidence(raw, secrets)
		if !changed && !pemRedacted && len(safe) <= evidenceChunkBytes {
			s.lastSafe = append(s.lastSafe[:0], safe...)
		}
	}
	if s.c.codex != nil && (s.name == "stdout" || strings.HasPrefix(s.name, "diagnostic-")) {
		s.c.codex.observe(s.name, safe, changed || pemRedacted)
	}
	if s.c.muse != nil && (s.name == "stdout" || strings.HasPrefix(s.name, "muse-session-")) {
		s.c.muse.observe(s.name, safe, changed || pemRedacted)
	}
	if s.c.sealed != nil && s.c.sealed.discardAfterFailure(s.c.cfg.Sealed.Call, len(safe)) {
		zero(safe)
		return
	}
	s.safe = append(s.safe, safe...)
	if s.c.sealed != nil {
		s.c.sealed.trackPending(len(safe))
	}
	s.redacted = s.redacted || changed || pemRedacted
	if len(s.safe) >= evidenceChunkBytes {
		s.commit()
	}
	s.c.sealPending()
	zero(safe)
}

// rescreen applies secrets registered since the uncommitted records were
// screened, and returns the current set. It also drops lastSafe, which would
// otherwise let a repeated record skip the new secrets.
func (s *evidenceStream) rescreen() []string {
	secrets := s.c.cfg.secrets()
	if len(secrets) == s.screened {
		return secrets
	}
	zero(s.lastSafe)
	s.screened, s.lastSafe = len(secrets), nil
	safe, changed := redactRecords(s.safe, secrets)
	if s.c.sealed != nil {
		s.c.sealed.trackPending(len(safe) - len(s.safe))
	}
	zero(s.safe)
	s.safe, s.redacted = safe, s.redacted || changed
	return secrets
}

func (s *evidenceStream) commit() {
	if len(s.safe) == 0 {
		s.redacted = false
		return
	}
	s.rescreen()
	if s.c.sealed != nil {
		s.c.sealed.trackPending(-len(s.safe))
	}
	s.c.putInvocation(s.name, s.safe, s.redacted, s.invocation)
	zero(s.safe)
	s.safe = nil
	s.redacted = false
}

// Track PEM continuation in the same JSON value across streamed records. A
// literal marker must not swallow unrelated events; only base64/END continuation
// is withheld. Paths keep transport metadata independent of text deltas.
func (s *evidenceStream) redactJSONPEM(value *any, path string) bool {
	changed := false
	switch v := (*value).(type) {
	case string:
		if s.jsonPEM == nil {
			s.jsonPEM = map[string]bool{}
		}
		if len(s.jsonPEM) > 0 {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return false // Empty deltas do not terminate a streamed key.
			}
			if strings.Contains(v, "-----END ") || pemContinuation.MatchString(trimmed) || pemShortPayload.MatchString(trimmed) || pemHeader.MatchString(trimmed) {
				*value = "[REDACTED PRIVATE KEY]"
				if strings.Contains(v, "-----END ") {
					clear(s.jsonPEM)
				} else {
					s.jsonPEM[path] = true
				}
				return true
			}
		}
		if at := privateKeyBegin.FindStringIndex(v); at != nil {
			after := strings.TrimSpace(v[at[1]:])
			complete := strings.Contains(v[at[0]:], "-----END ")
			header := ""
			if i := strings.IndexAny(after, "\r\n"); i >= 0 {
				header = after[:i]
			} else {
				header = after
			}
			hasPayload := complete || pemContinuation.MatchString(after) || pemShortPayload.MatchString(after) || pemBase64Line.MatchString(after) || pemHeader.MatchString(header)
			// Unterminated begin at end of string is an active block even with preceding text.
			start := hasPayload || after == ""
			if start {
				*value = v[:at[0]] + "[REDACTED PRIVATE KEY]"
				if !complete {
					s.jsonPEM[path] = true
				} else {
					delete(s.jsonPEM, path)
				}
				return true
			}
		}
	case map[string]any:
		for k, item := range v {
			key, _ := json.Marshal(k)
			if s.redactJSONPEM(&item, path+"/"+string(key)) {
				v[k] = item
				changed = true
			}
		}
	case []any:
		for i := range v {
			if s.redactJSONPEM(&v[i], fmt.Sprintf("%s/%d", path, i)) {
				changed = true
			}
		}
	}
	return changed
}

var pemContinuation = regexp.MustCompile(`^[A-Za-z0-9+/=\r\n]{16,}$`)
var pemShortPayload = regexp.MustCompile(`^[A-Za-z0-9+/=]{4,}$`)
var pemBase64Line = regexp.MustCompile(`^[A-Za-z0-9+/=]+$`)
var pemHeader = regexp.MustCompile(`^[A-Za-z0-9-]+:[^\r\n]*$`)
var privateKeyBegin = regexp.MustCompile(`-----BEGIN ` + credential.PrivateKeyLabel + `-----`)

func redactEvidence(raw []byte, secrets []string) ([]byte, bool) {
	var parsed any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&parsed) == nil && decoder.Decode(new(any)) == io.EOF {
		if redactJSONValue(&parsed, secrets) {
			if safe, err := json.Marshal(parsed); err == nil {
				return append(safe, '\n'), true
			}
		}
	}
	return redactEvidenceText(raw, secrets)
}

// redactRecords screens each line as its own record. A whole-document pass
// cannot see credential fields escaped inside embedded JSON records.
func redactRecords(body []byte, secrets []string) ([]byte, bool) {
	var safe []byte
	changed := false
	for _, line := range bytes.SplitAfter(body, []byte("\n")) {
		redacted, recordChanged := redactEvidence(line, secrets)
		safe = append(safe, redacted...)
		changed = changed || recordChanged
		zero(redacted)
	}
	return safe, changed
}

// SafeDiagnostic rechecks already-redacted data at a container handoff. It is
// not a claim that arbitrary unknown or encoded credentials are detectable.
func SafeDiagnostic(body []byte) bool {
	safe, changed := redactEvidence(body, nil)
	zero(safe)
	if changed {
		return false
	}
	if bytes.IndexByte(body, '\n') >= 0 && !json.Valid(body) {
		var previous []byte
		for _, line := range bytes.Split(body, []byte("\n")) {
			if bytes.Equal(line, previous) {
				continue
			}
			safe, changed := redactEvidence(line, nil)
			zero(safe)
			if changed {
				return false
			}
			previous = line
		}
		return true
	}
	return true
}

// DecodeEvidenceIndex reads the host-owned terminal evidence summary.
func DecodeEvidenceIndex(body []byte) (EvidenceIndex, error) {
	var index EvidenceIndex
	if len(body) > 8<<20 || !SafeDiagnostic(body) ||
		json.Unmarshal(body, &index) != nil || index.Version != "execution-evidence.v1" {
		return EvidenceIndex{}, errors.New("terminal evidence index invalid")
	}
	return index, nil
}

// CheckOutput prevents known invocation credentials, including tokens refreshed
// during the run, from reaching source findings/publication even if their format
// is not in the generic detectors. It fails if those tokens cannot be read.
func (c Config) CheckOutput(body []byte) error {
	var secrets []string
	if c.Evidence != nil {
		if err := c.Evidence.credentials.refresh(); err != nil {
			return err
		}
		secrets = c.Evidence.secrets()
	}
	// Diagnostic redaction deliberately also masks ambiguous prose (for
	// example, "Bearer tokens"). Publication rejects actual known credentials
	// and high-confidence forms, not every conservative diagnostic mask.
	if publicationCredential(body, secrets) {
		return &Error{Provider: "", Phase: "output", Classification: CredentialDetected, Message: "the provider's output appeared to contain a credential, so MAR withheld it", DiscardedSHA256: sha256Hex(body)}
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
		return OutputMeta{}, classifyRunError(provider, "output", err)
	}
	return writeAcceptedOutput(provider, path, body)
}

var evidencePEM = regexp.MustCompile(`(?s)` + credential.PrivateKeyPayload + `.*?(?:-----END ` + credential.PrivateKeyLabel + `-----|$)`)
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
				if value, ok := item.(string); ok && (value == "" || value == "[REDACTED]") {
					continue
				}
				if item != nil {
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
		// Values are screened first because a field's name can mark it sensitive.
		changed = redactJSONKeys(v, secrets) || changed
	case []any:
		for i := range v {
			if redactJSONValue(&v[i], secrets) {
				changed = true
			}
		}
	}
	return changed
}

// redactJSONKeys renames keys that contain a credential. It screens decoded keys
// because escapes can hide a credential in the raw text. Names that collide get
// a number, so every entry is kept; each number is tried once per object.
func redactJSONKeys(object map[string]any, secrets []string) bool {
	var unsafe []string
	for key := range object {
		if _, changed := redactEvidenceText([]byte(key), secrets); changed {
			unsafe = append(unsafe, key)
		}
	}
	slices.Sort(unsafe)
	number := 1
	for _, key := range unsafe {
		safe, _ := redactEvidenceText([]byte(key), secrets)
		name := string(safe)
		for _, taken := object[name]; taken; _, taken = object[name] {
			number++
			name = fmt.Sprintf("%s#%d", safe, number)
		}
		object[name] = object[key]
		delete(object, key)
	}
	return len(unsafe) > 0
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
	out = credential.Redact(out)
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
// The registry is read again after each native process and before output checks.
func (cfg *Config) ConfigureEvidence(e EvidenceConfig) error {
	if e.Store != nil && e.Sealed == nil {
		return errors.New("remote evidence storage requires sealed capture")
	}
	durable := cfg.AuthSource
	if durable == "" {
		durable = os.Getenv("REVIEWER_AUTH_SOURCE")
	}
	e.credentials = &credentialRegistry{provider: e.Provider, durable: durable}
	e.credentials.register(append([]string{cfg.ClaudeOAuthToken}, e.Secrets...))
	if err := e.credentials.refresh(); err != nil {
		return err
	}
	cfg.Evidence = &e
	return nil
}

// secrets returns every value to withhold. Evidence assembled without
// ConfigureEvidence has no registry and withholds only the caller's values.
func (c *EvidenceConfig) secrets() []string {
	if c.credentials == nil {
		return c.Secrets
	}
	return c.credentials.snapshot()
}

// credentialRegistry holds the exact values to withhold and the places a
// provider can store a refreshed token. Copies of a configured EvidenceConfig
// share it, so a refreshed token also protects the active capture and later calls.
type credentialRegistry struct {
	provider, durable string
	mu                sync.Mutex
	private           []projectedRuntime
	values            []string // Append-only, so a snapshot stays valid.
}

// trackCredentials adds an invocation's private credential copy and registers
// the values it was given, which can be newer than the last ones read.
func (c Config) trackCredentials(runtime projectedRuntime) error {
	if c.Evidence == nil || c.Evidence.credentials == nil {
		return nil
	}
	r := c.Evidence.credentials
	r.mu.Lock()
	r.private = append(r.private, runtime)
	r.mu.Unlock()
	return r.refresh()
}

// refresh registers the tokens now in the durable store and in every private
// copy. It reads files without its lock, so other captures can keep streaming.
func (r *credentialRegistry) refresh() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	private := r.private
	r.mu.Unlock()
	var found []string
	var failures []error
	read := func(root, path string) {
		values, err := readCredentialValues(r.provider, root, path)
		found, failures = append(found, values...), append(failures, err)
	}
	for _, rel := range CredentialRelPaths(r.provider) {
		shared := filepath.Join(r.durable, rel)
		if r.durable != "" {
			read(r.durable, shared)
		}
		for _, runtime := range private {
			path := filepath.Join(runtime.Auth, rel)
			// MAR's own link leads to the shared file read above.
			if target, err := os.Readlink(path); err != nil || target != shared {
				read(runtime.Root, path)
			}
		}
	}
	r.register(found)
	if err := errors.Join(failures...); err != nil {
		return &Error{Provider: r.provider, Phase: "evidence", Classification: LaunchFailed, Message: "credential redaction registry could not be read", Cause: err}
	}
	return nil
}

// readCredentialValues returns the tokens in one credential file. The native
// CLI can control every directory between root and path. A missing or empty
// file holds no token; a CLI that writes in place can briefly leave one empty.
func readCredentialValues(provider, root, path string) ([]string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	body, err := readConfinedCredential(root, rel)
	if errors.Is(err, errCredentialMissing) || errors.Is(err, errCredentialEmpty) || os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer zero(body)
	var value any
	var found []string
	if json.Unmarshal(body, &value) == nil {
		collectCredentialValues(value, &found)
	} else if provider == Antigravity {
		found = append(found, strings.TrimSpace(string(body)))
	}
	return found, nil
}

func (r *credentialRegistry) register(values []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, value := range values {
		if value != "" && !slices.Contains(r.values, value) {
			r.values = append(r.values, value)
		}
	}
}

func (r *credentialRegistry) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.values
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

// refreshCredentials registers tokens refreshed by a native process before more
// evidence is written. If they cannot be read, nothing more can be screened for
// them, so it closes the capture: buffered and later records are withheld.
// Evidence already committed keeps its earlier screening. The lock prevents a
// periodic commit while the files are read.
func (c *evidenceCapture) refreshCredentials() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.cfg.credentials.refresh()
	if err != nil {
		c.gap("refreshed credentials could not be read for redaction")
		c.closed = true
	}
	return err
}

func (c *evidenceCapture) gap(message string) {
	c.addGap(EvidenceGap{Reason: message, Invocation: c.invocation})
}

func (c *evidenceCapture) streamGap(message string, s *evidenceStream) {
	c.addGap(EvidenceGap{Reason: message, Stream: s.name, Offset: s.offset, Invocation: s.invocation})
}

func (c *evidenceCapture) addGap(g EvidenceGap) {
	for _, existing := range c.index.Gaps {
		if existing.Reason == g.Reason && existing.Stream == g.Stream && existing.Invocation == g.Invocation {
			if c.err == nil {
				c.err = errors.New(g.Reason)
				c.index.Gap = g.Reason
			}
			return
		}
	}
	const gapLimit = 64
	if len(c.index.Gaps) < gapLimit {
		c.index.Gaps = append(c.index.Gaps, g)
		attrs := append(c.cfg.correlation(), "provider", c.cfg.Provider, "prefix", c.cfg.Prefix, "operation", c.cfg.Operation, "reason", g.Reason, "stream", g.Stream, "invocation", g.Invocation, "offset_bytes", g.Offset)
		if len(c.index.Gaps) == gapLimit {
			attrs = append(attrs, "gap_count", gapLimit, "limit_reached", true)
		}
		slog.ErrorContext(c.ctx, "execution_evidence_gap", attrs...)
	}
	if c.err == nil {
		c.err = errors.New(g.Reason)
		c.index.Gap = g.Reason
	}
}

// Input is retained separately from the invocation JSON so a large prompt does
// not become one oversized escaped record. Only sanitized bytes enter chunks.
func (c *evidenceCapture) input(raw []byte) {
	if len(raw) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(raw) > TransportLimitBytes {
		c.gap("invocation stdin exceeds safe capture limit")
		return
	}
	secrets := c.cfg.secrets()
	safe, changed := redactEvidence(raw, secrets)
	// Prompts mix instructions with embedded JSON/JSONL. A whole-document text
	// pass cannot see escaped credential fields inside those records. Apply the
	// same record interpretation used by SafeDiagnostic before publishing. Keep
	// the whole-document pass first so multiline PEM payloads remain protected.
	// Unchanged input without LF would repeat the same scan on identical bytes.
	// Changed input still needs rechecking: masking can form a registered secret.
	if !json.Valid(safe) && (changed || bytes.ContainsRune(safe, '\n')) {
		records, recordsChanged := redactRecords(safe, secrets)
		zero(safe)
		safe, changed = records, changed || recordsChanged
	}
	defer zero(safe)
	if len(safe) > TransportLimitBytes {
		c.gap("sanitized invocation stdin exceeds safe capture limit")
		return
	}
	// Keep the sanitized input as one bounded object: splitting JSON or a
	// redaction placeholder would make the trusted handoff recheck ambiguous.
	c.put("stdin", safe, changed)
}

func (c *evidenceCapture) put(stream string, body []byte, redacted bool) {
	c.putInvocation(stream, body, redacted, c.invocation)
	c.sealPending()
}

func (c *evidenceCapture) putInvocation(stream string, body []byte, redacted bool, invocation int) {
	if c.closed || len(body) == 0 {
		return
	}
	if c.sealed != nil {
		c.sealed.add(agentoutput.ScreenedRecord{Stream: stream, Call: c.cfg.Sealed.Call, Invocation: invocation,
			Redacted: redacted, Time: time.Now().UTC(), ElapsedMS: time.Since(c.started).Milliseconds(), Data: body})
		return
	}
	if c.storageFailed {
		return
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	c.sequence++
	key := fmt.Sprintf("%s/%06d-%s", strings.TrimSuffix(c.cfg.Prefix, "/"), c.sequence, stream)
	chunk := EvidenceChunk{Invocation: invocation, Sequence: c.sequence, Stream: stream, Key: key, Bytes: len(body), SHA256: hash, Time: time.Now().UTC(), ElapsedMS: time.Since(c.started).Milliseconds(), Redacted: redacted}
	copyBody := append([]byte(nil), body...)
	if len(body) > evidenceStagingBytes-c.pendingBytes {
		zero(copyBody)
		c.storageFailed = true
		c.gap("bounded evidence upload staging exhausted")
		return
	}
	select {
	case c.uploads <- evidenceUpload{chunk, copyBody}:
		c.pendingBytes += len(body)
	default:
		zero(copyBody)
		c.storageFailed = true
		c.gap("bounded evidence upload queue exhausted")
	}
}

func (c *evidenceCapture) upload() {
	defer close(c.uploadDone)
	failed := false
	for item := range c.uploads {
		if !failed {
			started := time.Now()
			err := c.writeLocal(item.chunk.Key, item.body)
			c.mu.Lock()
			if err != nil {
				failed, c.storageFailed = true, true
				c.gap("execution evidence storage failed")
			} else {
				item.chunk.UploadMS = time.Since(started).Milliseconds()
				item.chunk.CommittedAt = time.Now().UTC()
				c.index.Chunks = append(c.index.Chunks, item.chunk)
			}
			c.mu.Unlock()
		}
		zero(item.body)
		c.mu.Lock()
		c.pendingBytes -= len(item.body)
		c.mu.Unlock()
	}
}

func evidencePutTimeout(size int) time.Duration {
	timeout := 10 * time.Second
	if size > 0 {
		timeout += time.Duration(size/(1<<20)) * time.Second
	}
	if timeout > 45*time.Second {
		return 45 * time.Second
	}
	return timeout
}

func (c *evidenceCapture) writeLocal(key string, body []byte) error {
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
	nativeFinished := time.Now()
	close(c.stop)
	<-c.done
	c.mu.Lock()
	for _, s := range c.streams {
		s.flush()
		s.commit()
		zero(s.lastSafe)
		s.lastSafe = nil
		if s.block {
			c.streamGap("unterminated private-key block withheld", s)
		}
	}
	c.closed = true
	c.mu.Unlock()
	shared := c.cfg.Sealed != nil && c.cfg.Sealed.Step != nil
	if shared {
		c.uploadCancel()
	} else if c.sealed == nil {
		close(c.uploads)
	} else {
		close(c.sealed.parts)
	}
	if !shared {
		drain := time.AfterFunc(SealedCaptureDrainTimeout, c.uploadCancel)
		<-c.uploadDone
		drain.Stop()
		defer c.uploadCancel()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.index.Finished = nativeFinished.UTC()
	c.index.ElapsedMS = nativeFinished.Sub(c.started).Milliseconds()
	c.index.CaptureFinished = time.Now().UTC()
	if !result.StartedAt.IsZero() && !result.ExitedAt.IsZero() {
		start, end := result.StartedAt.UTC(), result.ExitedAt.UTC()
		elapsed := end.Sub(start).Milliseconds()
		c.index.NativeStarted, c.index.NativeFinished, c.index.NativeElapsedMS = &start, &end, &elapsed
	}
	c.index.ExitCode = result.ExitCode
	c.index.Signal = result.Signal
	if c.sealed != nil && !shared {
		c.finishSealed()
	}
	c.index.Complete = c.err == nil
	if c.muse != nil {
		c.index.MuseReviewUsage = c.muse.report(c.index.Complete, result, runErr)
	}
	if c.codex != nil {
		c.index.CodexReviewUsage = c.codex.report(c.index.Complete, result, runErr)
	}
	c.index.Outcome = string(Classify(runErr))
	if shared {
		ref := c.cfg.Sealed.Step.recordCall(c.cfg.Sealed.Call, c.index)
		if c.cfg.Result != nil {
			*c.cfg.Result = ref
		}
	} else if c.sealed != nil {
		c.retainSealed()
	} else {
		body, _ := json.MarshalIndent(c.index, "", "  ")
		sum := sha256.Sum256(body)
		err := c.writeLocal(strings.TrimSuffix(c.cfg.Prefix, "/")+"/index.json", body)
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
	}
	if c.err != nil {
		class := InvalidOutput
		if c.storageFailed {
			class = ArtifactTransfer
		}
		return classified(c.cfg.Provider, "evidence", class, c.index.Gap)
	}
	return nil
}
