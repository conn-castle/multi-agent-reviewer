package reviewer

import (
	"encoding/json"
	"math"
	"sort"
)

// MuseReviewUsage accounts for completed model calls across the invocation's
// native sessions, including reminder and workflow children. Totals are only
// certified when all observed calls reconcile and capture and native shutdown
// completed. Counters are evidence, never a subscription charge or a price.
type MuseReviewUsage struct {
	Status       string           `json:"status"`
	Reasons      []string         `json:"reasons,omitempty"`
	RequestCount int              `json:"request_count"`
	Observed     *CodexTokenUsage `json:"observed,omitempty"`
	Total        *CodexTokenUsage `json:"total,omitempty"`
	Models       []MuseModelUsage `json:"models,omitempty"`
}

type MuseModelUsage struct {
	Model        string          `json:"model"`
	RequestCount int             `json:"request_count"`
	Observed     CodexTokenUsage `json:"observed"`
}

type museAccountingRecord struct {
	Schema   int                       `json:"schema_version"`
	ID       string                    `json:"id"`
	Stream   struct{ ID, Kind string } `json:"stream"`
	Type     string                    `json:"payload_type"`
	Frame    string                    `json:"retained_frame"`
	Children []struct {
		Record string `json:"record_json"`
	} `json:"children"`
	Payload struct {
		Kind     string          `json:"kind"`
		RunID    string          `json:"run_id"`
		SourceID string          `json:"source_run_record_id"`
		Event    json.RawMessage `json:"event"`
		Record   struct {
			ExitReason     string `json:"exit_reason"`
			Kind           string `json:"kind"`
			ChildSessionID string `json:"child_session_id"`
		} `json:"record"`
	} `json:"payload"`
}

type museUsageRun struct {
	started, terminal  bool
	created, completed int
	reported           *CodexTokenUsage
}

type museReviewCapture struct {
	reasons                          map[string]bool
	invalid, overflow, outerComplete bool
	runs                             map[string]*museUsageRun
	seen                             map[string]string
	models                           map[string]*MuseModelUsage
	children                         map[string]bool
	workflowOwners                   map[string]bool
	sessions                         map[string]bool
	parent                           string
	cleanEnds                        map[string]bool
}

func newMuseReviewCapture() *museReviewCapture {
	return &museReviewCapture{reasons: map[string]bool{}, runs: map[string]*museUsageRun{}, seen: map[string]string{}, models: map[string]*MuseModelUsage{}, children: map[string]bool{}, workflowOwners: map[string]bool{}, sessions: map[string]bool{}, cleanEnds: map[string]bool{}}
}
func (c *museReviewCapture) problem(reason string, invalid bool) {
	c.reasons[reason] = true
	c.invalid = c.invalid || invalid
}

// Every linked child session must retain its own started run before totals.
func (c *museReviewCapture) child(id string) {
	if !codexThreadID.MatchString(id) {
		c.problem("invalid_child_identity", true)
		return
	}
	c.children[id] = true
}

func museTokens(raw json.RawMessage) (*CodexTokenUsage, bool) {
	var m map[string]*int64
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	keys := []string{"input_tokens", "cached_tokens", "cache_read_tokens", "cache_write_tokens", "output_tokens", "reasoning_tokens"}
	for _, k := range keys {
		if m[k] == nil || *m[k] < 0 {
			return nil, false
		}
	}
	// The adapter selects Meta. Its Responses input includes cache hits; the
	// native split must reconcile before treating any counter as billable.
	i, cached, read, write, out, reasoning := *m[keys[0]], *m[keys[1]], *m[keys[2]], *m[keys[3]], *m[keys[4]], *m[keys[5]]
	if cached > i || read > cached || write != cached-read || reasoning > out {
		return nil, false
	}
	u, ok := addCodexTokens(CodexTokenUsage{InputTokens: i, CachedInputTokens: read, CacheWriteInputTokens: write}, CodexTokenUsage{OutputTokens: out, ReasoningOutputTokens: reasoning})
	if !ok || i > math.MaxInt64-out {
		return nil, false
	}
	u.TotalTokens = i + out
	return &u, true
}

// Called with complete credential-screened records, under evidenceCapture.mu.
// Only source record IDs deduplicate calls; cumulative totals are never summed.
func (c *museReviewCapture) observe(stream string, raw []byte, redacted bool) {
	var r museAccountingRecord
	if json.Unmarshal(raw, &r) != nil {
		c.problem("invalid_session_record", true)
		return
	}
	if stream == "stdout" {
		if r.Type == "run.lifecycle.started" && c.parent == "" && !redacted {
			c.parent = r.Stream.ID
		}
		if r.Type == "run.terminal.completed" && r.Stream.ID == c.parent && !redacted {
			c.outerComplete = true
		}
		return
	}
	if r.Frame != "" {
		if len(r.Children) == 0 {
			c.problem("invalid_session_frame", true)
			return
		}
		for _, child := range r.Children {
			c.observe(stream, []byte(child.Record), redacted)
		}
		return
	}
	if r.Schema != 1 || r.Stream.Kind != "session" || !codexThreadID.MatchString(r.Stream.ID) {
		c.problem("invalid_session_identity", true)
		return
	}
	if r.Type == "session.end" {
		if !redacted && r.Payload.Record.ExitReason == "clean" {
			c.cleanEnds[r.Stream.ID] = true
		}
		return
	}
	// Native subagent binding names each workflow child's own session. Its
	// usage is counted only from that child's records, never from the parent.
	if r.Type == "subagent.control.child_session_bound" {
		if redacted {
			c.problem("accounting_redacted", false)
		} else if r.Payload.Kind != "subagent_control" || r.Payload.Record.Kind != "child_session_bound" {
			c.problem("invalid_child_identity", true)
		} else {
			c.child(r.Payload.Record.ChildSessionID)
		}
		return
	}
	if r.Type != "runtime.session" || r.Payload.Kind != "run" {
		return
	}
	var event struct {
		Kind           string          `json:"kind"`
		Model          string          `json:"model"`
		Usage          json.RawMessage `json:"usage"`
		Terminal       string          `json:"terminal"`
		ChildSessionID string          `json:"child_session_id"`
		SessionStream  *struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"session_stream"`
		Record struct {
			Family string `json:"usage_family"`
			Owner  *struct {
				Type      string `json:"owner_type"`
				ID        string `json:"owner_id"`
				Requester string `json:"requester_kind"`
				RunID     string `json:"run_id"`
				SessionID string `json:"session_id"`
			} `json:"owner"`
			Quantity struct {
				Reported  *bool  `json:"reported"`
				Unit      string `json:"unit"`
				Input     *int64 `json:"input_tokens"`
				Cached    *int64 `json:"cached_tokens"`
				Output    *int64 `json:"output_tokens"`
				Reasoning *int64 `json:"reasoning_tokens"`
			} `json:"quantity"`
		} `json:"record"`
	}
	if json.Unmarshal(r.Payload.Event, &event) != nil {
		c.problem("invalid_run_record", true)
		return
	}
	switch event.Kind {
	case "started", "terminal", "model_response_created", "model_completed", "goal_usage_attribution", "memory_reminder_child_session_linked", "workflow_child_lifecycle":
	default:
		return
	}
	if redacted {
		c.problem("accounting_redacted", false)
		return
	}
	if !codexThreadID.MatchString(r.Payload.RunID) || !codexThreadID.MatchString(r.Payload.SourceID) {
		c.problem("invalid_run_identity", true)
		return
	}
	key := r.Payload.SourceID
	value := r.Payload.RunID + string(r.Payload.Event)
	if old, exists := c.seen[key]; exists {
		if old != value {
			c.problem("conflicting_record_id", true)
		}
		return
	}
	c.seen[key] = value
	run := c.runs[r.Payload.RunID]
	if run == nil {
		run = &museUsageRun{}
		c.runs[r.Payload.RunID] = run
	}
	switch event.Kind {
	case "started":
		run.started = true
		c.sessions[r.Stream.ID] = true
	case "terminal":
		run.terminal = true
		if event.Terminal != "completed" {
			c.problem("session_incomplete", false)
		}
	case "model_response_created":
		run.created++
	case "memory_reminder_child_session_linked":
		c.child(event.ChildSessionID)
	case "workflow_child_lifecycle":
		// Lifecycle usage summaries duplicate the child's own model records.
		if s := event.SessionStream; s != nil {
			if s.Kind != "session" {
				c.problem("invalid_child_identity", true)
			} else {
				c.child(s.ID)
			}
		}
	case "goal_usage_attribution":
		if event.Record.Family != "provider" {
			return
		}
		// Native reminder summaries are carried by the parent run, but their
		// owner is the linked child session. They cannot satisfy or replace a
		// pending parent call. Count only the child's own per-call records.
		if owner := event.Record.Owner; owner != nil {
			switch owner.Type {
			case "reminder_child":
				if owner.Requester != "reminder" || owner.SessionID != r.Payload.RunID || owner.RunID != r.Payload.RunID || !codexThreadID.MatchString(owner.ID) || owner.ID == r.Stream.ID || owner.ID == r.Payload.RunID {
					c.problem("invalid_usage_owner", true)
					return
				}
				c.child(owner.ID)
				return
			case "workflow_child":
				// Validate record-local identity now; registration and parent
				// identity may arrive later from other capture streams.
				if owner.Requester != "workflow" || !codexThreadID.MatchString(owner.ID) || owner.RunID != r.Payload.RunID || owner.SessionID != r.Stream.ID {
					c.problem("invalid_usage_owner", true)
					return
				}
				c.workflowOwners[r.Stream.ID] = true
			case "main_root":
				if owner.ID != "main-root" || owner.Requester != "main" || owner.RunID != r.Payload.RunID || owner.SessionID != r.Stream.ID {
					c.problem("invalid_usage_owner", true)
					return
				}
			default:
				c.problem("invalid_usage_owner", true)
				return
			}
		}
		q := event.Record.Quantity
		if q.Reported == nil || !*q.Reported || q.Unit != "tokens" || q.Input == nil || q.Cached == nil || q.Output == nil || q.Reasoning == nil {
			c.problem("provider_usage_missing", false)
			run.reported = nil
			return
		}
		run.reported = &CodexTokenUsage{InputTokens: *q.Input, CachedInputTokens: *q.Cached, OutputTokens: *q.Output, ReasoningOutputTokens: *q.Reasoning}
	case "model_completed":
		run.completed++
		if len(event.Usage) == 0 || string(event.Usage) == "null" {
			c.problem("provider_usage_missing", false)
			run.reported = nil
			return
		}
		u, ok := museTokens(event.Usage)
		if !ok || event.Model == "" {
			c.problem("invalid_usage", true)
			return
		}
		q := run.reported
		run.reported = nil
		if q == nil || q.InputTokens != u.InputTokens || q.CachedInputTokens != u.CachedInputTokens+u.CacheWriteInputTokens || q.OutputTokens != u.OutputTokens || q.ReasoningOutputTokens != u.ReasoningOutputTokens {
			c.problem("provider_usage_unreconciled", false)
			return
		}
		model := c.models[event.Model]
		if model == nil {
			model = &MuseModelUsage{Model: event.Model}
			c.models[event.Model] = model
		}
		sum, ok := addCodexTokens(model.Observed, *u)
		if !ok {
			c.problem("usage_overflow", true)
			c.overflow = true
			return
		}
		model.Observed = sum
		model.RequestCount++
	}
}

func (c *museReviewCapture) report(complete bool, result ProcessResult, err error) *MuseReviewUsage {
	r := &MuseReviewUsage{Status: "unavailable"}
	if !complete {
		c.problem("capture_incomplete", false)
	}
	if err != nil || result.ExitCode != 0 || result.Signal != "" || !c.outerComplete || !c.cleanEnds[c.parent] {
		c.problem("native_execution_incomplete", false)
	}
	// Cross-stream registration order is not guaranteed. Certify workflow
	// owners only against the final linked sessions and parent identity.
	for session := range c.workflowOwners {
		if !c.children[session] || session == c.parent {
			c.problem("invalid_usage_owner", true)
		}
	}
	for child := range c.children {
		if !c.sessions[child] {
			c.problem("child_session_usage_missing", false)
		}
	}
	for _, run := range c.runs {
		if !run.started || !run.terminal || run.created != run.completed || run.reported != nil {
			c.problem("session_incomplete", false)
		}
	}
	var sum CodexTokenUsage
	for _, model := range c.models {
		r.Models = append(r.Models, *model)
		r.RequestCount += model.RequestCount
		var ok bool
		sum, ok = addCodexTokens(sum, model.Observed)
		if !ok {
			c.problem("usage_overflow", true)
			c.overflow = true
		}
	}
	sort.Slice(r.Models, func(i, j int) bool { return r.Models[i].Model < r.Models[j].Model })
	if r.RequestCount == 0 {
		c.problem("session_usage_missing", false)
	} else if !c.overflow {
		r.Observed = &sum
		r.Status = "partial"
	}
	for reason := range c.reasons {
		r.Reasons = append(r.Reasons, reason)
	}
	sort.Strings(r.Reasons)
	if c.invalid {
		r.Status = "invalid"
	} else if len(r.Reasons) == 0 {
		r.Status = "complete"
		r.Total = r.Observed
	}
	return r
}
