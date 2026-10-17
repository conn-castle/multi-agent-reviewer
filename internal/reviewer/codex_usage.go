package reviewer

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
)

// CodexReviewUsage describes accounting from retained native review sessions,
// never the outer exec turn's default zero counters. Total is present only when
// completed-response records reconcile with completed sessions and capture.
// Observed remains useful partial evidence when full accounting is unavailable.
// Reasoning tokens are already included in output tokens. No prices are applied.
type CodexReviewUsage struct {
	Status         string           `json:"status"`
	Reasons        []string         `json:"reasons,omitempty"`
	ParentThreadID string           `json:"parent_thread_id,omitempty"`
	RequestCount   int              `json:"request_count"`
	Observed       *CodexTokenUsage `json:"observed,omitempty"`
	Total          *CodexTokenUsage `json:"total,omitempty"`
}

type CodexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type codexSessionMeta struct {
	ID     string          `json:"id"`
	Parent string          `json:"parent_thread_id"`
	Source json.RawMessage `json:"source"`
}

type codexUsageSession struct {
	meta                             codexSessionMeta
	seenMeta                         bool
	turn, root                       string
	complete                         bool
	count, turnStartCount, lastCount int
	sum                              CodexTokenUsage
	last                             *CodexTokenUsage
}

type codexResponseUsage struct {
	ThreadID, TurnID, RootTurnID string
	Usage                        CodexTokenUsage
}

type codexReviewCapture struct {
	parent                                   string
	outerComplete, failed, invalid, overflow bool
	reasons                                  map[string]bool
	sessions                                 map[string]*codexUsageSession // immutable diagnostic stream -> session
	responses                                map[string]codexResponseUsage
}

var codexThreadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var codexResponseID = regexp.MustCompile(`^resp_[A-Za-z0-9_-]{1,192}$`)

func newCodexReviewCapture() *codexReviewCapture {
	return &codexReviewCapture{sessions: map[string]*codexUsageSession{}, reasons: map[string]bool{}, responses: map[string]codexResponseUsage{}}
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

// observe receives only complete, screened records queued for immutable evidence.
// Ignore screening changes only in positively identified non-accounting records;
// never recover protocol fields from original bytes. Caller holds evidenceCapture.mu.
func (c *codexReviewCapture) observe(stream string, raw []byte, redacted bool) {
	var record codexAccountingRecord
	if json.Unmarshal(raw, &record) != nil {
		c.problem("invalid_session_record", true)
		return
	}
	if redacted {
		if stream == "stdout" && (record.Type == "item.started" || record.Type == "item.completed" || record.Type == "turn.started") ||
			stream != "stdout" && (record.Type == "response_item" || record.Type == "world_state") {
			return
		}
		var event codexEventRecord
		if stream != "stdout" && record.Type == "event_msg" && json.Unmarshal(record.Payload, &event) == nil && event.Type == "item_completed" {
			return
		}
		c.problem("accounting_redacted", false)
		return
	}
	if stream == "stdout" {
		switch record.Type {
		case "thread.started":
			if !codexThreadID.MatchString(record.ThreadID) || (c.parent != "" && c.parent != record.ThreadID) {
				c.problem("invalid_parent_identity", true)
			} else {
				c.parent = record.ThreadID
			}
		case "turn.completed":
			c.outerComplete = true
		case "turn.failed", "error":
			c.failed = true
		}
		return
	}
	s := c.sessions[stream]
	if s == nil {
		return
	}
	switch record.Type {
	case "session_meta":
		var m codexSessionMeta
		if s.seenMeta || json.Unmarshal(record.Payload, &m) != nil || m.ID != s.meta.ID || !m.matches(c.parent) {
			c.problem("session_identity_mismatch", true)
		} else {
			s.seenMeta = true
		}
	case "token_usage_record":
		var r codexResponseRecord
		if json.Unmarshal(record.Payload, &r) != nil || !codexResponseID.MatchString(r.ResponseID) || r.ThreadID != s.meta.ID || r.SessionID != c.parent || !codexThreadID.MatchString(r.TurnID) || !codexThreadID.MatchString(r.RootTurnID) {
			c.problem("request_identity_mismatch", true)
			return
		}
		usage, ok := parseCodexTokens(r.Usage)
		if !ok {
			c.problem("invalid_usage", true)
			return
		}
		response := codexResponseUsage{r.ThreadID, r.TurnID, r.RootTurnID, *usage}
		if previous, exists := c.responses[r.ResponseID]; exists {
			if previous != response {
				c.problem("conflicting_response_id", true)
			}
			return
		}
		c.responses[r.ResponseID] = response
		if r.TurnID != s.turn || r.RootTurnID != s.root || s.complete {
			c.problem("session_incomplete", false)
		}
		sum, ok := addCodexTokens(s.sum, *usage)
		if !ok {
			c.problem("usage_overflow", true)
			c.overflow = true
		} else {
			s.sum = sum
		}
		s.count++
	case "event_msg":
		var e codexEventRecord
		if json.Unmarshal(record.Payload, &e) != nil {
			c.problem("invalid_session_record", true)
			return
		}
		switch e.Type {
		case "task_started":
			if !codexThreadID.MatchString(e.TurnID) || !codexThreadID.MatchString(e.RootTurnID) || (s.turn != "" && !s.complete) {
				c.problem("session_incomplete", false)
			}
			s.turn, s.root, s.complete, s.turnStartCount, s.last = e.TurnID, e.RootTurnID, false, s.count, nil
		case "task_complete":
			completedTurn := s.turn
			if s.meta.ID == c.parent {
				completedTurn = s.root
			}
			if s.turn == "" || e.TurnID != completedTurn || s.complete || (s.meta.ID != c.parent && s.count == s.turnStartCount) {
				c.problem("session_incomplete", false)
			}
			s.complete = true
		case "token_count":
			if len(e.Info.Total) == 0 {
				return
			} // rate limits alone are not accounting
			total, ok := parseCodexTokens(e.Info.Total)
			if !ok {
				c.problem("invalid_usage", true)
				return
			}
			s.last, s.lastCount = total, s.count
		case "error", "stream_error", "turn_aborted":
			c.failed = true
		}
	}
}

func (c *codexReviewCapture) report(captureComplete bool, result ProcessResult, runErr error) *CodexReviewUsage {
	r := &CodexReviewUsage{Status: "unavailable", ParentThreadID: c.parent, RequestCount: len(c.responses)}
	parentSeen, childSeen := false, false
	sum := CodexTokenUsage{}
	for _, s := range c.sessions {
		if !s.seenMeta || !s.complete {
			c.problem("session_incomplete", false)
		}
		if s.meta.ID == c.parent {
			parentSeen = s.seenMeta
		} else {
			childSeen = true
			if s.count == 0 {
				c.problem("session_usage_missing", false)
			}
		}
		if s.count > 0 {
			if s.last == nil || s.lastCount != s.count {
				// Equality alone cannot certify a snapshot preceding a later zero response.
				c.problem("session_usage_incomplete", false)
			} else if *s.last != s.sum {
				c.problem("session_usage_mismatch", !c.reasons["accounting_redacted"])
			}
		}
		added, ok := addCodexTokens(sum, s.sum)
		if !ok {
			c.problem("usage_overflow", true)
			c.overflow = true
		} else {
			sum = added
		}
	}
	if !parentSeen || !childSeen || c.parent == "" {
		c.problem("session_missing", false)
	}
	if len(c.responses) > 0 && !c.overflow {
		r.Observed, r.Status = &sum, "partial"
	}
	if !captureComplete {
		c.problem("capture_incomplete", false)
	}
	if !c.outerComplete || result.ExitCode != 0 || result.Signal != "" || runErr != nil || c.failed {
		c.problem("native_review_incomplete", false)
	}
	if c.invalid {
		r.Status = "invalid"
	} else if r.Observed != nil && len(c.reasons) == 0 {
		r.Status, r.Total = "complete", &sum
	}
	for reason := range c.reasons {
		r.Reasons = append(r.Reasons, reason)
	}
	sort.Strings(r.Reasons)
	return r
}

type codexAccountingRecord struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Payload  json.RawMessage `json:"payload"`
}
type codexResponseRecord struct {
	ResponseID string          `json:"response_id"`
	ThreadID   string          `json:"thread_id"`
	TurnID     string          `json:"turn_id"`
	SessionID  string          `json:"session_id"`
	RootTurnID string          `json:"root_turn_id"`
	Usage      json.RawMessage `json:"usage"`
}
type codexEventRecord struct {
	Type       string `json:"type"`
	TurnID     string `json:"turn_id"`
	RootTurnID string `json:"root_turn_id"`
	Info       struct {
		Total json.RawMessage `json:"total_token_usage"`
	} `json:"info"`
}
