package reviewer

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strings"
)

// CodexReviewUsage describes accounting from retained native review sessions,
// never the outer exec turn's default zero counters. Total is present only when
// completed-response records reconcile with completed sessions and capture.
// Observed remains useful partial evidence when full accounting is unavailable.
// Reasoning tokens are already included in output tokens. No prices are applied.
type CodexReviewUsage struct {
	Status         string              `json:"status"`
	Reasons        []string            `json:"reasons,omitempty"`
	ParentThreadID string              `json:"parent_thread_id,omitempty"`
	Requests       []CodexRequestUsage `json:"requests,omitempty"`
	Observed       *CodexTokenUsage    `json:"observed,omitempty"`
	Total          *CodexTokenUsage    `json:"total,omitempty"`
}

type CodexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type CodexRequestUsage struct {
	ResponseID string          `json:"response_id"`
	ThreadID   string          `json:"thread_id"`
	TurnID     string          `json:"turn_id"`
	RootTurnID string          `json:"root_turn_id"`
	Model      string          `json:"model,omitempty"`
	Reasoning  string          `json:"reasoning,omitempty"`
	Usage      CodexTokenUsage `json:"usage"`
}

type codexSessionMeta struct {
	ID     string          `json:"id"`
	Parent string          `json:"parent_thread_id"`
	Source json.RawMessage `json:"source"`
}

type codexUsageSession struct {
	meta            codexSessionMeta
	contexts        map[string]struct{ Model, Effort string }
	roots           map[string]bool
	started         map[string]bool
	completed       map[string]bool
	cumulatives     map[string]CodexTokenUsage
	requests        map[string]CodexRequestUsage
	sum             CodexTokenUsage
	last            *CodexTokenUsage
	lastRequests    int
	seenMeta        bool
	usageIncomplete bool
}

const codexRequestLimit = 4096

type codexReviewCapture struct {
	requestCount  int
	parent        string
	outerComplete bool
	failed        bool
	invalid       bool
	reasons       map[string]bool
	sessions      map[string]*codexUsageSession // immutable diagnostic stream -> session
}

var codexThreadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var codexResponseID = regexp.MustCompile(`^resp_[A-Za-z0-9_-]{1,192}$`)
var codexModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func newCodexReviewCapture() *codexReviewCapture {
	return &codexReviewCapture{sessions: map[string]*codexUsageSession{}, reasons: map[string]bool{}}
}
func (c *codexReviewCapture) problem(reason string, invalid bool) {
	c.reasons[reason] = true
	c.invalid = c.invalid || invalid
}

func (m codexSessionMeta) matches(parent string) bool {
	if parent == "" || !codexThreadID.MatchString(m.ID) {
		return false
	}
	if m.ID == parent {
		return m.Parent == "" && string(m.Source) == `"exec"`
	}
	var source struct {
		Subagent string `json:"subagent"`
	}
	return m.Parent == parent && json.Unmarshal(m.Source, &source) == nil && source.Subagent == "review"
}

func parseCodexTokens(raw json.RawMessage) (*CodexTokenUsage, bool) {
	// Every counter must be emitted explicitly. Missing/null is not genuine zero.
	var values map[string]*int64
	if json.Unmarshal(raw, &values) != nil {
		return nil, false
	}
	names := []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"}
	v := make([]int64, len(names))
	for i, k := range names {
		if values[k] == nil || *values[k] < 0 {
			return nil, false
		}
		v[i] = *values[k]
	}
	if v[0] > math.MaxInt64-v[3] || v[5] != v[0]+v[3] || v[1] > v[0] || v[2] > v[0]-v[1] || v[4] > v[3] {
		return nil, false
	}
	return &CodexTokenUsage{v[0], v[1], v[2], v[3], v[4], v[5]}, true
}
func addCodexTokens(a, b CodexTokenUsage) (CodexTokenUsage, bool) {
	av := []int64{a.InputTokens, a.CachedInputTokens, a.CacheWriteInputTokens, a.OutputTokens, a.ReasoningOutputTokens, a.TotalTokens}
	bv := []int64{b.InputTokens, b.CachedInputTokens, b.CacheWriteInputTokens, b.OutputTokens, b.ReasoningOutputTokens, b.TotalTokens}
	for i := range av {
		if bv[i] > math.MaxInt64-av[i] {
			return CodexTokenUsage{}, false
		}
		av[i] += bv[i]
	}
	return CodexTokenUsage{av[0], av[1], av[2], av[3], av[4], av[5]}, true
}

// observe receives complete, credential-screened records on the same stream
// that is queued for immutable evidence. Caller holds evidenceCapture.mu.
func (c *codexReviewCapture) observe(stream string, raw []byte, sanitized bool) {
	if sanitized {
		c.problem("accounting_metadata_redacted", false)
	}
	var record codexAccountingRecord
	if json.Unmarshal(raw, &record) != nil {
		if sanitized && c.sessions[stream] != nil {
			c.sessions[stream].usageIncomplete = true
		}
		c.problem("invalid_session_record", !sanitized)
		return
	}
	if stream == "stdout" {
		switch record.Type {
		case "thread.started":
			if !codexThreadID.MatchString(record.ThreadID) || (c.parent != "" && c.parent != record.ThreadID) {
				c.problem("invalid_parent_identity", !sanitized)
			} else {
				c.parent = record.ThreadID
			}
		case "turn.completed":
			c.outerComplete = true
		case "turn.failed", "error":
			c.failed = true
			c.problem("native_request_failure", false)
		}
		return
	}
	s := c.sessions[stream]
	if s == nil {
		return
	}
	if sanitized && strings.Contains(record.Type, "[REDACTED") {
		s.usageIncomplete = true
	}
	switch record.Type {
	case "session_meta":
		var m codexSessionMeta
		if s.seenMeta || json.Unmarshal(record.Payload, &m) != nil || m.ID != s.meta.ID || !m.matches(c.parent) {
			c.problem("session_identity_mismatch", !sanitized)
			return
		}
		s.seenMeta = true
	case "turn_context":
		var ctx codexContextRecord
		if json.Unmarshal(record.Payload, &ctx) != nil || !codexThreadID.MatchString(ctx.TurnID) || !codexModelID.MatchString(ctx.Model) || !codexModelID.MatchString(ctx.Effort) {
			if !sanitized {
				c.problem("invalid_model_context", true)
				return
			}
			// Keep safely linked response counters even when their model or
			// effort cannot be retained. Empty metadata cannot yield Total.
			if !codexThreadID.MatchString(ctx.TurnID) {
				s.usageIncomplete = true
				return
			}
			if !codexModelID.MatchString(ctx.Model) {
				ctx.Model = ""
			}
			if !codexModelID.MatchString(ctx.Effort) {
				ctx.Effort = ""
			}
		}
		s.contexts[ctx.TurnID] = struct{ Model, Effort string }{ctx.Model, ctx.Effort}
	case "token_usage_record":
		var r codexResponseRecord
		if json.Unmarshal(record.Payload, &r) != nil {
			c.problem("request_identity_mismatch", true)
			return
		}
		usage, ok := parseCodexTokens(r.Usage)
		total, cumulativeOK := parseCodexTokens(r.ThreadUsage)
		if !ok {
			c.problem("invalid_request_usage", true)
			return
		}
		if !cumulativeOK {
			// Bad reconciliation data is invalid, but cannot erase otherwise
			// valid, safely identified per-response counters below.
			c.problem("request_cumulative_mismatch", true)
		}
		if !codexResponseID.MatchString(r.ResponseID) || r.ThreadID != s.meta.ID || r.SessionID != c.parent || !codexThreadID.MatchString(r.TurnID) || !codexThreadID.MatchString(r.RootTurnID) {
			c.problem("request_identity_mismatch", !sanitized)
			if sanitized {
				s.usageIncomplete = true
			}
			return
		}
		ctx, ok := s.contexts[r.TurnID]
		if !ok {
			c.problem("request_context_missing", !s.usageIncomplete)
			return
		}
		request := CodexRequestUsage{r.ResponseID, r.ThreadID, r.TurnID, r.RootTurnID, ctx.Model, ctx.Effort, *usage}
		if prev, exists := s.requests[r.ResponseID]; exists {
			if prev != request || !cumulativeOK || total == nil || s.cumulatives[r.ResponseID] != *total {
				c.problem("conflicting_response_id", true)
			}
			return
		}
		if c.requestCount >= codexRequestLimit {
			c.problem("request_limit_exceeded", true)
			return
		}
		c.requestCount++
		s.requests[r.ResponseID] = request
		// Reconcile the independent native cumulative record without summing
		// cumulative updates or charging duplicate responses again.
		if cumulativeOK {
			s.cumulatives[r.ResponseID] = *total
		}
		var added bool
		s.sum, added = addCodexTokens(s.sum, request.Usage)
		if !added {
			c.problem("usage_overflow", true)
		} else if cumulativeOK && *total != s.sum {
			c.problem("request_cumulative_mismatch", !s.usageIncomplete)
		}
	case "event_msg":
		var e codexEventRecord
		if json.Unmarshal(record.Payload, &e) != nil {
			c.problem("invalid_session_event", true)
			return
		}
		switch e.Type {
		case "task_started":
			if codexThreadID.MatchString(e.TurnID) {
				s.started[e.TurnID] = true
			}
			if codexThreadID.MatchString(e.RootTurnID) {
				s.roots[e.RootTurnID] = true
			}
		case "task_complete":
			if codexThreadID.MatchString(e.TurnID) {
				s.completed[e.TurnID] = true
			}
			if codexThreadID.MatchString(e.RootTurnID) {
				s.roots[e.RootTurnID] = true
			}
		case "token_count":
			if len(e.Info.Total) == 0 {
				return
			} // rate limits alone are not accounting
			total, ok := parseCodexTokens(e.Info.Total)
			if !ok {
				c.problem("invalid_session_usage", true)
				return
			}
			s.last = total
			s.lastRequests = len(s.requests)
		case "error", "stream_error", "turn_aborted":
			c.failed = true
			c.problem("native_request_failure", false)
		}
	}
}

func (c *codexReviewCapture) report(captureComplete bool, result ProcessResult, runErr error) *CodexReviewUsage {
	r := &CodexReviewUsage{Status: "unavailable", ParentThreadID: c.parent}
	requests := map[string]CodexRequestUsage{}
	var parentSession *codexUsageSession
	parentSeen := false
	childSeen := false
	roots := map[string]bool{}
	for _, s := range c.sessions {
		if s.meta.ID == c.parent {
			parentSeen = s.seenMeta
			parentSession = s
			roots = s.roots
		}
	}
	for _, s := range c.sessions {
		if !s.seenMeta {
			c.problem("session_metadata_missing", false)
		}
		if s.meta.ID != c.parent {
			for turn := range s.started {
				if !s.completed[turn] {
					c.problem("session_incomplete", false)
				}
			}
			childSeen = true
			if len(s.requests) == 0 {
				c.problem("request_usage_missing", false)
			}
		}
		sum := CodexTokenUsage{}
		for id, request := range s.requests {
			if old, ok := requests[id]; ok && old != request {
				c.problem("conflicting_response_id", true)
			} else {
				requests[id] = request
			}
			if parentSession == nil || !parentSession.completed[request.RootTurnID] {
				c.problem("parent_session_incomplete", false)
			}
			for _, known := range []map[string]bool{roots, s.roots} {
				if !known[request.RootTurnID] {
					if len(known) == 0 {
						c.problem("request_root_missing", false)
					} else {
						c.problem("request_root_mismatch", true)
					}
				}
			}
			if !s.completed[request.TurnID] {
				c.problem("session_incomplete", false)
			}
			var ok bool
			sum, ok = addCodexTokens(sum, request.Usage)
			if !ok {
				c.problem("usage_overflow", true)
			}
		}
		if len(s.requests) > 0 {
			if s.last == nil {
				c.problem("session_usage_missing", false)
			} else if s.usageIncomplete || s.lastRequests < len(s.requests) {
				// An earlier snapshot cannot reconcile later responses, even
				// if a task completion record survived without a final counter.
				c.problem("session_usage_incomplete", false)
			} else if *s.last != sum {
				c.problem("session_usage_mismatch", true)
			}
		}
		if len(s.completed) == 0 {
			c.problem("session_incomplete", false)
		}
	}
	if !parentSeen {
		c.problem("parent_session_missing", false)
	}
	if !childSeen {
		c.problem("review_session_missing", false)
	}
	sum := CodexTokenUsage{}
	sumValid := true
	for _, request := range requests {
		r.Requests = append(r.Requests, request)
		var ok bool
		sum, ok = addCodexTokens(sum, request.Usage)
		if !ok {
			c.problem("usage_overflow", true)
			sumValid = false
		}
	}
	sort.Slice(r.Requests, func(i, j int) bool { return r.Requests[i].ResponseID < r.Requests[j].ResponseID })
	if len(requests) > 0 && sumValid {
		r.Observed = &sum
		r.Status = "partial"
	}
	if !captureComplete {
		c.problem("capture_incomplete", false)
	}
	if !c.outerComplete || result.ExitCode != 0 || result.Signal != "" || runErr != nil || c.failed {
		c.problem("native_review_incomplete", false)
	}
	if c.parent == "" {
		c.problem("parent_identity_missing", false)
	}
	if c.invalid {
		r.Status = "invalid"
	} else if len(requests) > 0 && len(c.reasons) == 0 {
		r.Status = "complete"
		r.Total = &sum
	}
	for reason := range c.reasons {
		r.Reasons = append(r.Reasons, reason)
	}
	sort.Strings(r.Reasons)
	return r
}

// The same protocol shapes validate original metadata and parse retained
// accounting. Unknown fields remain ordinary screened native evidence.
type codexAccountingRecord struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Payload  json.RawMessage `json:"payload"`
}
type codexContextRecord struct {
	TurnID string `json:"turn_id"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}
type codexResponseRecord struct {
	ResponseID  string          `json:"response_id"`
	ThreadID    string          `json:"thread_id"`
	TurnID      string          `json:"turn_id"`
	SessionID   string          `json:"session_id"`
	RootTurnID  string          `json:"root_turn_id"`
	Usage       json.RawMessage `json:"usage"`
	ThreadUsage json.RawMessage `json:"thread_token_usage"`
}
type codexEventRecord struct {
	Type       string `json:"type"`
	TurnID     string `json:"turn_id"`
	RootTurnID string `json:"root_turn_id"`
	Info       struct {
		Total json.RawMessage `json:"total_token_usage"`
	} `json:"info"`
}

// Protocol literals are a finite public vocabulary, never arbitrary native
// strings. Restore them after free-text PEM screening but before the ordinary
// known-secret/credential redactor; observe still reads only retained bytes.
func preserveCodexProtocolLiterals(stream string, parsed any, original []byte) {
	var before codexAccountingRecord
	if json.Unmarshal(original, &before) != nil {
		return
	}
	after, ok := parsed.(map[string]any)
	if !ok {
		return
	}
	if stream == "stdout" && before.Type == "error" {
		after["type"] = "error"
		return
	}
	if !strings.HasPrefix(stream, "diagnostic-") {
		return
	}
	payload, ok := after["payload"].(map[string]any)
	if !ok {
		return
	}
	if before.Type == "turn_context" {
		var ctx codexContextRecord
		if json.Unmarshal(before.Payload, &ctx) == nil && validCodexContext(ctx) {
			switch ctx.Effort {
			case "none", "minimal", "low", "medium", "high", "xhigh":
				payload["effort"] = ctx.Effort
			}
		}
	}
	if before.Type == "event_msg" {
		var event codexEventRecord
		if json.Unmarshal(before.Payload, &event) == nil && event.Type == "error" {
			payload["type"] = "error"
		}
	}
}
func validCodexContext(p codexContextRecord) bool {
	return codexThreadID.MatchString(p.TurnID) && codexModelID.MatchString(p.Model) && codexModelID.MatchString(p.Effort)
}

// This flag contains no raw values. Only originally valid protocol metadata
// changed by screening is treated as unavailable; malformed native data stays
// invalid. Counters are validated independently by observe, never exempted.
func (c *codexReviewCapture) metadataSanitized(stream string, original, safe []byte) bool {
	var a, b codexAccountingRecord
	if json.Unmarshal(original, &a) != nil {
		return false
	}
	safeErr := json.Unmarshal(safe, &b)
	if stream == "stdout" {
		if a.Type == "thread.started" && codexThreadID.MatchString(a.ThreadID) && (c.parent == "" || c.parent == a.ThreadID) {
			return safeErr != nil || a.Type != b.Type || a.ThreadID != b.ThreadID
		}
		return a.Type == "error" && a.Type != b.Type
	}
	s := c.sessions[stream]
	if s == nil {
		return false
	}
	switch a.Type {
	case "session_meta":
		var p, q codexSessionMeta
		if json.Unmarshal(a.Payload, &p) != nil || s.seenMeta || p.ID != s.meta.ID || !p.matches(c.parent) {
			return false
		}
		return safeErr != nil || a.Type != b.Type || json.Unmarshal(b.Payload, &q) != nil || q.ID != p.ID || !q.matches(c.parent)
	case "turn_context":
		var p, q codexContextRecord
		if json.Unmarshal(a.Payload, &p) != nil || !validCodexContext(p) {
			return false
		}
		return safeErr != nil || a.Type != b.Type || json.Unmarshal(b.Payload, &q) != nil || p != q
	case "token_usage_record":
		var p, q codexResponseRecord
		if json.Unmarshal(a.Payload, &p) != nil || !codexResponseID.MatchString(p.ResponseID) || p.ThreadID != s.meta.ID || p.SessionID != c.parent || !codexThreadID.MatchString(p.TurnID) || !codexThreadID.MatchString(p.RootTurnID) {
			return false
		}
		return safeErr != nil || a.Type != b.Type || json.Unmarshal(b.Payload, &q) != nil || p.ResponseID != q.ResponseID || p.ThreadID != q.ThreadID || p.SessionID != q.SessionID || p.TurnID != q.TurnID || p.RootTurnID != q.RootTurnID
	case "event_msg":
		var p, q codexEventRecord
		if json.Unmarshal(a.Payload, &p) != nil {
			return false
		}
		switch p.Type {
		case "task_started", "task_complete", "token_count", "error", "stream_error", "turn_aborted":
			return safeErr != nil || a.Type != b.Type || json.Unmarshal(b.Payload, &q) != nil || p.Type != q.Type || p.TurnID != q.TurnID || p.RootTurnID != q.RootTurnID
		}
	}
	return false
}
