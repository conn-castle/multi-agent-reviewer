package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const OpExtract Operation = "extract"
const OpGroup Operation = "group"

const extractionSchema = `{"type":"object","additionalProperties":false,"required":["version","source_sha256","complete","selections"],"properties":{"version":{"const":"source-extraction.v3"},"source_sha256":{"type":"string"},"complete":{"const":true},"selections":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["id","start","end","kind"],"properties":{"id":{"type":"string"},"start":{"type":"integer","minimum":0},"end":{"type":"integer","minimum":1},"kind":{"enum":["finding","context"]},"reason":{"type":"string"},"path":{"type":"string"},"line":{"type":"integer"},"side":{"enum":["LEFT","RIGHT",""]},"quote":{"type":"string"}}}}}}`
const groupingSchema = `{"type":"object","additionalProperties":false,"required":["groups","event","overall_markdown"],"properties":{"groups":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["members","representative","rationale"],"properties":{"members":{"type":"array","items":{"type":"string"}},"representative":{"type":"string"},"rationale":{"type":"string"}}}},"event":{"type":"string","enum":["COMMENT"]},"overall_markdown":{"type":"string"}}}`

type SourceSegment struct {
	Text   string `json:"text"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Side   Side   `json:"side"`
	Quote  string `json:"quote"`
}

type SourceFinding struct {
	ReviewerID      string `json:"reviewer_id,omitempty"`
	ReviewerDisplay string `json:"reviewer_display,omitempty"`
	ID              string `json:"id"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	Attempt         string `json:"attempt"`
	SourceSHA256    string `json:"source_sha256"`
	Start           int    `json:"start_byte"`
	End             int    `json:"end_byte"`
	SourceSegment
	Resolved  *InlineComment `json:"resolved,omitempty"`
	Placement string         `json:"placement"`
}

type FindingGroup struct {
	Members        []string `json:"members"`
	Representative string   `json:"representative"`
	Rationale      string   `json:"rationale"`
}
type Grouping struct {
	Groups          []FindingGroup `json:"groups"`
	Event           Event          `json:"event"`
	OverallMarkdown string         `json:"overall_markdown"`
}

// Source segments partition bytes, not meaning. A model can still mistake a
// finding for context: preserve that decision and reason for inspection, and
// test extraction on real omissions rather than claiming semantic proof.
func sourceFindings(source ProviderSource, segments []SourceSegment) ([]SourceFinding, error) {
	offset := 0
	var findings []SourceFinding
	for i, s := range segments {
		if len(s.Text) == 0 || offset+len(s.Text) > len(source.Body) || !bytes.Equal([]byte(s.Text), source.Body[offset:offset+len(s.Text)]) {
			return nil, classified(reviewer.InvalidOutput, "extract", "source segments do not exactly cover original native review")
		}
		start := offset
		offset += len(s.Text)
		if s.Kind == "uncertain" {
			return nil, classified(reviewer.InvalidOutput, "extract", "source segmentation is uncertain; native evidence retained")
		}
		if s.Kind == "context" {
			if strings.TrimSpace(s.Reason) == "" {
				return nil, classified(reviewer.InvalidOutput, "extract", "non-finding source segment requires an explanation")
			}
			continue
		}
		if s.Kind != "finding" || strings.TrimSpace(s.Text) == "" {
			return nil, classified(reviewer.InvalidOutput, "extract", fmt.Sprintf("source item %d: invalid finding kind or body; findings must contain review text", i+1))
		}
		// Location metadata is optional and untrusted. Preserve it separately;
		// inability to anchor it must not erase a source-verified comment.
		findings = append(findings, SourceFinding{ID: fmt.Sprintf("%s-%d-%d", source.ReviewerKey(), start, offset), ReviewerID: source.ReviewerID, ReviewerDisplay: source.DisplayName(), Provider: source.Provider, Model: source.Model, Attempt: source.Attempt, SourceSHA256: sha256Hex(source.Body), Start: start, End: offset, SourceSegment: s})
	}
	if offset != len(source.Body) {
		return nil, classified(reviewer.InvalidOutput, "extract", "native review contains unaccounted source text")
	}
	return findings, nil
}

func validateGroups(findings []SourceFinding, grouping Grouping) error {
	known := map[string]bool{}
	seen := map[string]bool{}
	for _, f := range findings {
		if known[f.ID] {
			return classified(reviewer.InvalidOutput, "group", "duplicate source finding identity")
		}
		known[f.ID] = true
	}
	for _, g := range grouping.Groups {
		found := false
		if len(g.Members) == 0 || strings.TrimSpace(g.Rationale) == "" {
			return classified(reviewer.InvalidOutput, "group", "empty finding group or selection rationale")
		}
		for _, id := range g.Members {
			if !known[id] || seen[id] {
				return classified(reviewer.InvalidOutput, "group", "unknown or repeated finding in grouping")
			}
			seen[id] = true
			found = found || id == g.Representative
		}
		if !found {
			return classified(reviewer.InvalidOutput, "group", "representative is not a member of its group")
		}
	}
	if len(seen) != len(known) {
		return classified(reviewer.InvalidOutput, "group", "grouping omitted a source finding")
	}
	return nil
}

// RunPipeline extracts native prose independently, validates exact source
// bodies, then performs one duplicate-selection/verdict call. Finding wording
// is never accepted from the grouping model.
func RunPipeline(ctx context.Context, n Normalizer, work PipelineWork) (result PipelineResult, retErr error) {
	if n == nil || work.WorkDir == "" || work.Model == "" || work.Reasoning == "" {
		return result, classified(reviewer.InvalidRequest, "request", "normalizer, work directory and model settings are required")
	}
	var inputEnvelope struct {
		Version string           `json:"version"`
		Sources []ProviderSource `json:"sources"`
	}
	if err := json.Unmarshal(work.ModelInput, &inputEnvelope); err != nil || inputEnvelope.Version != "normalization-sources.v1" || len(inputEnvelope.Sources) == 0 {
		return result, classified(reviewer.InvalidRequest, "input", "versioned native sources are missing")
	}
	sources := inputEnvelope.Sources
	if _, err := ComposeModelInput(sources, work.Diff); err != nil {
		return result, err
	}
	membership, err := ParseMembership(work.Diff)
	if err != nil {
		return result, err
	}
	type extracted struct {
		result   PipelineResult
		findings []SourceFinding
		err      error
	}
	items := make([]extracted, len(sources))
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	for i, source := range sources {
		if len(source.Body) == 0 {
			continue
		}
		wg.Add(1)
		go func(i int, source ProviderSource) {
			defer wg.Done()
			queued := time.Now()
			finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "extract_source", Resource: fmt.Sprintf("extract-%d", i), Provider: source.Provider, ReviewerID: source.ReviewerKey(), AttemptID: source.Attempt})
			defer func() {
				finish(telemetry.Event{}, items[i].err)
				level := slog.LevelInfo
				if items[i].err != nil {
					level = slog.LevelError
				}
				slog.Log(ctx, level, "normalization_extract_completed", "work_dir", work.WorkDir, "source_index", i,
					"reviewer_id", source.ReviewerKey(), "provider", source.Provider, "attempt", source.Attempt,
					"source_sha256", sha256Hex(source.Body), "source_bytes", len(source.Body),
					"classification", reviewer.Classify(items[i].err), "duration_ms", time.Since(queued).Milliseconds(),
					"failure", reviewer.FailureMessage(items[i].err),
					"call_count", len(items[i].result.Log), "finding_count", len(items[i].findings))
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				items[i].err = ctx.Err()
				return
			}
			queueMS := time.Since(queued).Milliseconds()
			if reviewer.ContainsCredential(source.Body) {
				items[i].err = classified(reviewer.CredentialDetected, "extract", "source finding withheld for credential safety")
				return
			}
			input := source.Body
			if len(input) > ModelInputLimitBytes {
				items[i].err = classified(reviewer.InvalidOutput, "extract", "native review exceeds model input limit")
				return
			}
			local := work
			local.WorkDir = fmt.Sprintf("%s/extract-%d", work.WorkDir, i)
			raw, _, err := callModel(ctx, n, local, OpExtract, input, "", &items[i].result)
			items[i].result.Inspected = &raw
			if err == nil {
				items[i].findings, err = toolFindings(source, raw.Body)
			}
			if len(items[i].result.Log) > 0 {
				items[i].result.Log[0].ReviewerID = source.ReviewerKey()
				items[i].result.Log[0].Provider = source.Provider
				items[i].result.Log[0].Attempt = source.Attempt
				items[i].result.Log[0].QueueMS = &queueMS
				if err != nil {
					items[i].result.Log[0].Classification = string(reviewer.Classify(err))
					items[i].result.Log[0].ValidationFailure = reviewer.FailureMessage(err)
				}
			}
			items[i].err = err
		}(i, source)
	}
	wg.Wait()
	var firstErr error
	for _, item := range items {
		for _, record := range item.result.Log {
			record.Sequence = len(result.Log) + 1
			result.Log = append(result.Log, record)
		}
		result.Findings = append(result.Findings, item.findings...)
		if firstErr == nil {
			firstErr = item.err
			if item.err != nil {
				result.Inspected = item.result.Inspected
			}
		}
	}
	var logErr error
	result.LogBytes, logErr = encodeCallLog(result.Log)
	if firstErr != nil || logErr != nil {
		return result, errors.Join(firstErr, logErr)
	}
	for i := range result.Findings {
		resolveFinding(&result.Findings[i], work.Diff, membership)
	}
	groupStarted := time.Now()
	finishGroup := telemetry.Start(ctx, "group_findings")
	defer func() {
		// Native exit success is not success of host validation/rendering.
		if retErr != nil && len(result.Log) > 0 && result.Log[len(result.Log)-1].Operation == string(OpGroup) {
			record := &result.Log[len(result.Log)-1]
			record.Classification = string(reviewer.Classify(retErr))
			record.ValidationFailure = reviewer.FailureMessage(retErr)
			encoded, err := encodeCallLog(result.Log)
			if err == nil {
				result.LogBytes = encoded
			} else {
				retErr = errors.Join(retErr, err)
			}
		}
		finishGroup(retErr)
		level := slog.LevelInfo
		if retErr != nil {
			level = slog.LevelError
		}
		slog.Log(ctx, level, "normalization_group_completed", "work_dir", work.WorkDir,
			"finding_count", len(result.Findings), "group_count", len(result.Groups), "rendered", result.Final != nil,
			"classification", reviewer.Classify(retErr), "failure", reviewer.FailureMessage(retErr), "duration_ms", time.Since(groupStarted).Milliseconds())
	}()
	input, err := findingModelInput(map[string]any{"findings": result.Findings, "providers": providerAvailability(sources)})
	if err != nil {
		return result, err
	}
	raw, _, err := callModel(ctx, n, work, OpGroup, input, "", &result)
	result.Inspected = &raw
	if err != nil {
		return result, err
	}
	var grouping Grouping
	if err := strictFindingJSON(raw.Body, &grouping); err != nil {
		return result, err
	}
	if err := validateGroups(result.Findings, grouping); err != nil {
		return result, err
	}
	result.Groups = grouping.Groups
	review, err := renderGroups(result.Findings, grouping, sources)
	if err != nil {
		return result, err
	}
	body, err := encodeReview(review)
	if err != nil {
		return result, err
	}
	if reviewer.ContainsCredential(body) {
		return result, classified(reviewer.CredentialDetected, "output", "published review withheld for credential safety")
	}
	result.Final = &CanonicalResult{Review: review, Canonical: body}
	return result, nil
}

func findingModelInput(value any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func strictFindingJSON(raw []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return classified(reviewer.InvalidOutput, "output", "finding contract is invalid")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return classified(reviewer.InvalidOutput, "output", "trailing finding contract data")
	}
	return nil
}

func providerAvailability(sources []ProviderSource) []map[string]string {
	out := []map[string]string{}
	for _, s := range sources {
		out = append(out, map[string]string{"provider": s.Provider, "model": s.Model, "classification": s.Classification, "reviewer_id": s.ReviewerKey(), "reviewer_display": s.DisplayName()})
	}
	return out
}

func renderGroups(findings []SourceFinding, g Grouping, sources []ProviderSource) (Review, error) {
	byID := map[string]SourceFinding{}
	for _, f := range findings {
		byID[f.ID] = f
	}
	review := Review{OverallMarkdown: g.OverallMarkdown, Event: EventComment, InlineComments: []InlineComment{}}
	for _, source := range sources {
		if len(source.Body) == 0 {
			review.OverallMarkdown += fmt.Sprintf("\n\n%s unavailable (%s).", source.DisplayName(), source.Classification)
		}
	}
	for _, group := range g.Groups {
		f := byID[group.Representative]
		label := providerHeading(f.Provider) + " · " + f.Model
		if f.ReviewerDisplay != "" {
			label = f.ReviewerDisplay
		}
		body := "**" + label + " (primary)**"
		seen := map[string]bool{findingReviewerKey(f): true}
		var others []string
		for _, id := range group.Members {
			member := byID[id]
			if !seen[findingReviewerKey(member)] {
				name := member.ReviewerDisplay
				if name == "" {
					name = providerHeading(member.Provider) + " · " + member.Model
				}
				others = append(others, name)
				seen[findingReviewerKey(member)] = true
			}
		}
		if len(others) > 0 {
			body += " — Also found by " + strings.Join(others, ", ")
		}
		body += "\n\n" + f.Text
		if f.Resolved != nil {
			comment := *f.Resolved
			if comment.Line != f.Line || comment.Path != f.Path || comment.Side != f.Side {
				body += fmt.Sprintf("\n\nMAR location correction: `%s:%d` (%s), verified against the reviewed diff. %s.", comment.Path, comment.Line, comment.Side, f.Placement)
			}
			comment.Body = body
			review.InlineComments = append(review.InlineComments, comment)
		} else {
			review.OverallMarkdown += "\n\n" + body + "\n\nMAR placement: " + f.Placement
		}
	}
	if err := validateReview(review, MaxInlineComments, MaxOverallMarkdownBytes); err != nil {
		return Review{}, err
	}
	if ContainsMarkerSentinel(review) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "source includes reserved publication marker")
	}
	return review, nil
}

func findingReviewerKey(f SourceFinding) string {
	if f.ReviewerID != "" {
		return f.ReviewerID
	}
	return f.Provider
}
