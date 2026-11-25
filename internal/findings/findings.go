package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// These operation values are retained in call logs and accepted by the CLI.
const (
	OpNormalize   Operation = "extract"
	OpConsolidate Operation = "group"
)

// Durable document versions. Instruction versions change independently when
// prompt bytes change; see InstructionFor.
const (
	NormalizationSchemaVersion      = "source-extraction.v5"
	NormalizationInstructionVersion = "source-extraction.v9"
	ConsolidationSchemaVersion      = "duplicate-selection.v2"
	ConsolidationInstructionVersion = "duplicate-selection.v8"
)

const normalizationSchema = `{"type":"object","additionalProperties":false,"required":["version","source_sha256","next_id","complete","selections"],"properties":{"version":{"const":"source-extraction.v5"},"source_sha256":{"type":"string"},"next_id":{"type":"integer","minimum":1},"complete":{"const":true},"selections":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["id","kind","start_index","end_index"],"properties":{"id":{"type":"string"},"kind":{"enum":["finding","context"]},"start_index":{"type":"integer","minimum":0},"end_index":{"type":"integer","minimum":1},"comment":{"type":"string"},"reason":{"type":"string"},"path":{"type":"string"},"line":{"type":"integer","minimum":1},"side":{"enum":["LEFT","RIGHT"]},"quote":{"type":"string"},"code_sources":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["start_index","end_index"],"properties":{"start_index":{"type":"integer","minimum":0},"end_index":{"type":"integer","minimum":1}}}}}}}}`
const consolidationSchema = `{"type":"object","additionalProperties":false,"required":["groups","warnings"],"properties":{"groups":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["members","representative","rationale"],"properties":{"members":{"type":"array","minItems":1,"items":{"type":"string"}},"representative":{"type":"string"},"rationale":{"type":"string"}}}},"warnings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["finding_id","reason"],"properties":{"finding_id":{"type":"string"},"reason":{"type":"string"}}}}}}`

// SourceFinding is one tool-validated finding. Text is materialized from the
// immutable native source bytes [Start, End); Comment is the single normalized
// rewrite that publication may select. Consolidation never authors either.
type SourceFinding struct {
	ReviewerID      string         `json:"reviewer_id,omitempty"`
	ReviewerDisplay string         `json:"reviewer_display,omitempty"`
	ID              string         `json:"id"`
	Provider        string         `json:"provider"`
	Model           string         `json:"model"`
	Attempt         string         `json:"attempt"`
	SourceSHA256    string         `json:"source_sha256"`
	Start           int            `json:"start_byte"`
	End             int            `json:"end_byte"`
	Text            string         `json:"text"`
	Comment         string         `json:"comment"`
	Path            string         `json:"path"`
	Line            int            `json:"line"`
	Side            Side           `json:"side"`
	Quote           string         `json:"quote"`
	Resolved        *InlineComment `json:"resolved,omitempty"`
	Placement       string         `json:"placement"`
}

type FindingGroup struct {
	Members        []string `json:"members"`
	Representative string   `json:"representative"`
	Rationale      string   `json:"rationale"`
}

// FidelityWarning is an advisory model judgment that a normalized comment may
// change its source meaning. It never blocks publication and is not proof of a
// defect; an empty list is not proof of fidelity either.
type FidelityWarning struct {
	FindingID string `json:"finding_id"`
	Reason    string `json:"reason"`
}

// Consolidation is the selection-only duplicate-selection.v2 model result.
type Consolidation struct {
	Groups   []FindingGroup    `json:"groups"`
	Warnings []FidelityWarning `json:"warnings"`
}

// decodeGrouping is the single consolidation contract check used by the host and
// by in-session correction.
func decodeConsolidation(findings []SourceFinding, raw []byte) (Consolidation, error) {
	ids := make([]string, len(findings))
	for i, f := range findings {
		ids[i] = f.ID
	}
	return decodeConsolidationIDs(ids, raw)
}

func decodeConsolidationIDs(ids []string, raw []byte) (Consolidation, error) {
	var consolidation Consolidation
	if err := strictFindingJSON(raw, &consolidation); err != nil {
		return Consolidation{}, err
	}
	if consolidation.Groups == nil || consolidation.Warnings == nil {
		return Consolidation{}, classified(reviewer.InvalidOutput, "consolidate", "Consolidate requires groups and warnings arrays")
	}
	if err := validateGroups(ids, consolidation); err != nil {
		return Consolidation{}, err
	}
	return consolidation, nil
}

func validateGroups(ids []string, consolidation Consolidation) error {
	return validateGroupsPartial(ids, consolidation, true)
}

func validateGroupsPartial(ids []string, consolidation Consolidation, requireCoverage bool) error {
	known := map[string]bool{}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || known[id] {
			return classified(reviewer.InvalidOutput, "consolidate", "missing or duplicate source finding identity")
		}
		known[id] = true
	}
	for _, g := range consolidation.Groups {
		found := false
		if len(g.Members) == 0 || strings.TrimSpace(g.Rationale) == "" {
			return classified(reviewer.InvalidOutput, "consolidate", "empty finding group or selection rationale")
		}
		for _, id := range g.Members {
			if !known[id] || seen[id] {
				return classified(reviewer.InvalidOutput, "consolidate", fmt.Sprintf("unknown or repeated finding %q in Consolidate", id))
			}
			seen[id] = true
			found = found || id == g.Representative
		}
		if !found {
			return classified(reviewer.InvalidOutput, "consolidate", fmt.Sprintf("representative %q is not a member of its group", g.Representative))
		}
	}
	if requireCoverage && len(seen) != len(known) {
		return classified(reviewer.InvalidOutput, "consolidate", "Consolidate omitted a source finding")
	}
	for _, w := range consolidation.Warnings {
		if !known[w.FindingID] {
			return classified(reviewer.InvalidOutput, "consolidate", fmt.Sprintf("warning refers to unknown finding %q", w.FindingID))
		}
		if strings.TrimSpace(w.Reason) == "" {
			return classified(reviewer.InvalidOutput, "consolidate", "warning requires a reason")
		}
	}
	return nil
}

// RunNormalize normalizes one successful native review in one
// private agent session. The complete verified normalization document and all
// call evidence are returned, including on failure.
func RunNormalize(ctx context.Context, n Agent, work PipelineWork, source ProviderSource) (result PipelineResult, retErr error) {
	if n == nil || work.WorkDir == "" || work.Model == "" || work.Reasoning == "" {
		return result, classified(reviewer.InvalidRequest, "request", "findings agent, work directory and model settings are required")
	}
	if len(source.Body) == 0 {
		return result, classified(reviewer.InvalidRequest, "input", "native review is empty; a missing review is not a review without findings")
	}
	if err := validateSources([]ProviderSource{source}); err != nil {
		return result, err
	}
	finish := telemetry.StartRequest(ctx, telemetry.Event{Name: "verify_normalize_source", Resource: "normalize", Provider: source.Provider, ReviewerID: source.ReviewerKey(), AttemptID: source.Attempt})
	defer func() {
		if len(result.Log) > 0 {
			record := &result.Log[len(result.Log)-1]
			record.ReviewerID, record.Provider, record.Attempt = source.ReviewerKey(), source.Provider, source.Attempt
			if retErr != nil {
				record.Classification = string(reviewer.Classify(retErr))
				record.ValidationFailure = reviewer.FailureMessage(retErr)
			}
		}
		encoded, err := encodeCallLog(result.Log)
		if err == nil {
			result.LogBytes = encoded
		} else if len(result.Log) > 0 {
			retErr = errors.Join(retErr, err)
		}
		finish(telemetry.Event{}, retErr)
	}()
	if err := validateSource(source.Body); err != nil {
		return result, err
	}
	raw, err := callModel(ctx, n, work, OpNormalize, source.Body, &result)
	result.Inspected = &raw
	if err != nil {
		return result, err
	}
	findings, err := ValidateNormalization(source, raw.Body)
	if err != nil {
		return result, err
	}
	result.Findings = findings
	result.Normalization = append([]byte(nil), raw.Body...)
	return result, nil
}

// RunConsolidate selects one existing normalized comment per duplicate group and
// renders the host-owned COMMENT review. Findings must come from verified
// normalization results of the supplied sources. Zero findings make no model call; a
// single finding still receives the advisory fidelity check.
func RunConsolidate(ctx context.Context, n Agent, work PipelineWork, sources []ProviderSource, findings []SourceFinding) (result PipelineResult, retErr error) {
	if n == nil || work.WorkDir == "" || work.Model == "" || work.Reasoning == "" {
		return result, classified(reviewer.InvalidRequest, "request", "findings agent, work directory and model settings are required")
	}
	if err := validateSources(sources); err != nil {
		return result, err
	}
	if int64(len(work.Diff)) > DiffLimitBytes {
		return result, classified(reviewer.InvalidRequest, "diff", "reviewed diff exceeds the size limit")
	}
	if err := validateSourceFindings(sources, findings); err != nil {
		return result, err
	}
	membership, err := ParseMembership(work.Diff)
	if err != nil {
		return result, err
	}
	result.Findings = append([]SourceFinding(nil), findings...)
	for i := range result.Findings {
		resolveFinding(&result.Findings[i], work.Diff, membership)
	}
	finish := telemetry.Start(ctx, "select_consolidated_findings")
	defer func() {
		// Native exit success is not success of host validation/rendering.
		if retErr != nil && len(result.Log) > 0 {
			record := &result.Log[len(result.Log)-1]
			record.Classification = string(reviewer.Classify(retErr))
			record.ValidationFailure = reviewer.FailureMessage(retErr)
		}
		encoded, err := encodeCallLog(result.Log)
		if err == nil {
			result.LogBytes = encoded
		} else {
			retErr = errors.Join(retErr, err)
		}
		finish(retErr)
	}()
	consolidation := Consolidation{Groups: []FindingGroup{}, Warnings: []FidelityWarning{}}
	if len(result.Findings) > 0 {
		input, err := consolidationModelInput(sources, result.Findings)
		if err != nil {
			return result, err
		}
		logctx.Phase(ctx, "launch_consolidator", logctx.Provider, work.Agent)
		raw, err := callModel(ctx, n, work, OpConsolidate, input, &result)
		result.Inspected = &raw
		if err != nil {
			return result, err
		}
		if consolidation, err = decodeConsolidation(result.Findings, raw.Body); err != nil {
			return result, err
		}
	}
	result.Groups, result.Warnings = consolidation.Groups, consolidation.Warnings
	logFidelityWarnings(ctx, work, result.Findings, consolidation)
	review, err := renderGroups(result.Findings, consolidation.Groups, sources, work.attribution(result.Findings))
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

// validateSourceFindings rechecks linkage from each finding to exactly one
// available source rather than trusting an earlier success flag.
func validateSourceFindings(sources []ProviderSource, findings []SourceFinding) error {
	available := map[string]ProviderSource{}
	for _, s := range sources {
		if len(s.Body) > 0 {
			available[s.ReviewerKey()] = s
		}
	}
	seen := map[string]bool{}
	for _, f := range findings {
		invalid := func(message string) error {
			return classified(reviewer.InvalidRequest, "consolidate", fmt.Sprintf("finding %q %s", f.ID, message))
		}
		if f.ID == "" || seen[f.ID] {
			return invalid("has a missing or duplicate identity")
		}
		seen[f.ID] = true
		s, ok := available[findingReviewerKey(f)]
		if !ok || f.ReviewerID != s.ReviewerID || f.Provider != s.Provider || f.Model != s.Model || f.Attempt != s.Attempt || f.ReviewerDisplay != s.DisplayName() {
			return invalid("does not identify an available reviewer source")
		}
		if f.SourceSHA256 != sha256Hex(s.Body) || f.Start < 0 || f.End <= f.Start || f.End > len(s.Body) || f.Text != string(s.Body[f.Start:f.End]) {
			return invalid("does not match its immutable source bytes")
		}
		if strings.TrimSpace(f.Comment) == "" {
			return invalid("has no normalized comment")
		}
	}
	return nil
}

// Operational logs carry identities and classification only; source,
// comment and warning prose stay in protected artifacts.
func logFidelityWarnings(ctx context.Context, work PipelineWork, findings []SourceFinding, consolidation Consolidation) {
	byID := map[string]SourceFinding{}
	for _, f := range findings {
		byID[f.ID] = f
	}
	representative := map[string]string{}
	for _, g := range consolidation.Groups {
		for _, id := range g.Members {
			representative[id] = g.Representative
		}
	}
	for _, w := range consolidation.Warnings {
		f := byID[w.FindingID]
		slog.WarnContext(ctx, "consolidation_fidelity_warning", append(work.correlation(), "work_dir", work.WorkDir, "classification", "suspected_rewrite_infidelity",
			"finding_id", w.FindingID, "reviewer_id", findingReviewerKey(f), "provider", f.Provider, "attempt", f.Attempt,
			"group_representative", representative[w.FindingID], "selected", representative[w.FindingID] == w.FindingID)...)
	}
}

// consolidationFinding is the model view, independent of immutable host records.
// Source deliberately repeats the complete original review for each finding.
type consolidationFinding struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Comment string `json:"comment"`
}

type consolidationInput struct {
	Findings []consolidationFinding `json:"findings"`
}

// The caller has already validated every finding's identity and exact passage.
// Encode incrementally to enforce the composed-input bound before accumulating
// potentially many repeated source bodies. Never dispatch a partial input.
func consolidationModelInput(sources []ProviderSource, findings []SourceFinding) ([]byte, error) {
	bodies := map[string]string{}
	for _, s := range sources {
		bodies[s.ReviewerKey()] = string(s.Body)
	}
	checked := map[string]bool{}
	var input bytes.Buffer
	input.WriteString(`{"findings":[`)
	for i, f := range findings {
		body := bodies[findingReviewerKey(f)]
		if key := findingReviewerKey(f); !checked[key] {
			if err := validateSourceForOperation([]byte(body), OpConsolidate); err != nil {
				return nil, err
			}
			checked[key] = true
		}
		var entry bytes.Buffer
		encoder := json.NewEncoder(&entry)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(consolidationFinding{ID: f.ID, Source: body, Comment: f.Comment}); err != nil {
			return nil, err
		}
		if input.Len()+entry.Len()+3 > ModelInputLimitBytes {
			return nil, classified(reviewer.InvalidRequest, "consolidate", "composed model input exceeds the 13 MiB size limit; complete native reviews cannot be truncated")
		}
		if i > 0 {
			input.WriteByte(',')
		}
		input.Write(bytes.TrimSuffix(entry.Bytes(), []byte("\n")))
	}
	input.WriteString("]}\n")
	return input.Bytes(), nil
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

// renderGroups publishes each group's selected normalized comment with its
// own resolved location, plus deterministic host attribution and summary.
func renderGroups(findings []SourceFinding, groups []FindingGroup, sources []ProviderSource, attribution Attribution) (Review, error) {
	byID := map[string]SourceFinding{}
	for _, f := range findings {
		byID[f.ID] = f
	}
	review := Review{Event: EventComment, InlineComments: []InlineComment{}}
	var general []string
	for _, group := range groups {
		f := byID[group.Representative]
		body := "**" + findingReviewerName(f) + " (primary)**"
		seen := map[string]bool{findingReviewerKey(f): true}
		var others []string
		for _, id := range group.Members {
			member := byID[id]
			if !seen[findingReviewerKey(member)] {
				others = append(others, findingReviewerName(member))
				seen[findingReviewerKey(member)] = true
			}
		}
		if len(others) > 0 {
			body += " — Also found by " + strings.Join(others, ", ")
		}
		body += "\n\n" + f.Comment
		if f.Resolved != nil {
			comment := *f.Resolved
			if comment.Line != f.Line || comment.Path != f.Path || comment.Side != f.Side {
				body += fmt.Sprintf("\n\nMAR location correction: `%s:%d` (%s), verified against the reviewed diff. %s.", comment.Path, comment.Line, comment.Side, f.Placement)
			}
			comment.Body = body
			review.InlineComments = append(review.InlineComments, comment)
		} else {
			general = append(general, body+"\n\nMAR placement: "+f.Placement)
		}
	}
	overall := func(hidden map[int]bool, note bool) string {
		text := reviewSummary(sources, len(findings), len(review.InlineComments), len(general), hidden, note)
		for _, body := range general {
			text += "\n\n" + body
		}
		return text
	}
	// Diagnostics are supplementary and also shown in the Check; they must
	// never make otherwise publishable findings unpostable. Withhold the
	// longest first, keeping the first body that fits while at least one
	// diagnostic remains, first with the note and then without it. If no
	// diagnostic fits either way, withhold all of them, keeping the note when
	// it fits.
	var diagnosed []int
	for i, s := range sources {
		if len(s.Body) == 0 && LiteralMarkdown(s.Failure) != "" {
			diagnosed = append(diagnosed, i)
		}
	}
	slices.SortStableFunc(diagnosed, func(a, b int) int {
		return len(LiteralMarkdown(sources[b].Failure)) - len(LiteralMarkdown(sources[a].Failure))
	})
	render := func(withheld int, note bool) bool {
		hidden := map[int]bool{}
		for _, i := range diagnosed[:withheld] {
			hidden[i] = true
		}
		review.OverallMarkdown = overall(hidden, note)
		return len(review.OverallMarkdown) <= MaxOverallMarkdownBytes
	}
	fits := render(0, false)
	for _, note := range []bool{true, false} {
		for withheld := 1; !fits && withheld < len(diagnosed); withheld++ {
			fits = render(withheld, note)
		}
	}
	if !fits && len(diagnosed) > 0 && !render(len(diagnosed), true) {
		render(len(diagnosed), false)
	}
	if err := validateReview(review, MaxInlineComments, MaxOverallMarkdownBytes); err != nil {
		return Review{}, err
	}
	if ContainsReservedText(review, attribution) {
		return Review{}, classified(reviewer.InvalidOutput, "output", "source includes reserved publication marker")
	}
	return review, nil
}

// DiagnosticsOmittedNote tells readers where withheld diagnostics remain.
const DiagnosticsOmittedNote = "Some diagnostics were omitted to fit the review size limit; see the Multi-Agent Review Check."

// reviewSummary is the factual host-generated lead: reviewer availability and
// counts, with action guidance and host diagnostics for unavailable reviewers,
// except for hidden source indexes.
func reviewSummary(sources []ProviderSource, findings, inline, general int, hidden map[int]bool, note bool) string {
	completed := 0
	var unavailable strings.Builder
	for i, s := range sources {
		if len(s.Body) > 0 {
			completed++
			continue
		}
		if hidden[i] {
			fmt.Fprintf(&unavailable, "\n\n%s", s.UnavailableSentence())
		} else {
			fmt.Fprintf(&unavailable, "\n\n%s", s.UnavailableSummary())
		}
	}
	if note {
		unavailable.WriteString("\n\n" + DiagnosticsOmittedNote)
	}
	summary := fmt.Sprintf("%d of %d %s completed.", completed, len(sources), plural(len(sources), "reviewer"))
	switch {
	case completed == 0:
	case findings == 0:
		summary += " No findings were reported."
	default:
		summary += fmt.Sprintf(" %d %s consolidated into %d %s (%d inline, %d general).", findings, plural(findings, "finding"), inline+general, plural(inline+general, "comment"), inline, general)
	}
	return summary + unavailable.String()
}

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}

func findingReviewerName(f SourceFinding) string {
	if f.ReviewerDisplay != "" {
		return f.ReviewerDisplay
	}
	return ProviderHeading(f.Provider) + " · " + f.Model
}

func findingReviewerKey(f SourceFinding) string {
	if f.ReviewerID != "" {
		return f.ReviewerID
	}
	return f.Provider
}
