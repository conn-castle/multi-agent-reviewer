package reviewindex

import (
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func (p *projection) projectAttempt(r *row, g int64, id slot, a *attempt, all map[string]*attempt) {
	p.sourceFor(r, a.sources...)
	var agent, model, reasoning, intensity, outcome, classification, start, end, signal string
	var elapsed int64
	var nativeExit, containerExit *int
	switch {
	case a.provider != nil:
		m := a.provider
		agent, model, reasoning, intensity, outcome, classification = m.Provider, m.Model, m.Reasoning, m.ReviewIntensity, m.Outcome, m.Classification
		start, end, elapsed, signal = m.StartedAt, m.CompletedAt, m.ElapsedMS, m.NativeSignal
		nativeExit, containerExit = m.NativeExitCode, m.ContainerExitCode
	case a.normalization != nil:
		m := a.normalization
		agent, model, reasoning, outcome, classification = m.Agent, m.Model, m.Reasoning, m.Outcome, m.Classification
		start, end, elapsed, signal = m.StartedAt, m.CompletedAt, m.ElapsedMS, m.NativeSignal
		nativeExit, containerExit = m.NativeExitCode, m.ContainerExitCode
	case a.consolidate != nil:
		m := a.consolidate
		agent, model, reasoning, outcome, classification = m.Agent, m.Model, m.Reasoning, m.Outcome, m.Classification
		start, end, elapsed, signal = m.StartedAt, m.CompletedAt, m.ElapsedMS, m.NativeSignal
		nativeExit, containerExit = m.NativeExitCode, m.ContainerExitCode
	}
	for column, value := range map[string]string{"agent": agent, "requested_model": model, "reasoning": reasoning, "review_intensity": intensity,
		"outcome": outcome, "classification": classification, "native_signal": signal} {
		if value != manifests.UnresolvedSelection {
			r.text(column, value)
		}
	}
	fact(r, "native_exit_code", nativeExit, "")
	fact(r, "container_exit_code", containerExit, "")
	sources := rowKeys(r)
	p.timing(g, &id, spanKey("manifest", id), "manifest", timestamp(start), timestamp(end), &elapsed, "", "", p.key(a.rel), sources...)
	if a.normalization != nil && a.normalization.NormalizationOutput != nil {
		p.findings(r, g, id, a, all)
	}
	if a.consolidate != nil {
		p.warnings(r, g, id, a, all)

	}
	p.capture(r, g, id, a)
}

func rowKeys(r *row) []string {
	return slices.Sorted(maps.Keys(r.sources))
}

func (a *attempt) sealedCapture() *reviewer.SealedEvidence {
	switch {
	case a.review != nil:
		return a.review.Capture
	case a.normalizeResult != nil:
		return a.normalizeResult.Capture
	case a.consolidateResult != nil:
		return a.consolidateResult.Capture
	default:
		return nil
	}
}

func (p *projection) capture(r *row, g int64, id slot, a *attempt) {
	ref, provider, operation := evidenceFor(a)
	capture := a.sealedCapture()
	if ref == nil {
		return
	}
	r.set("capture_complete", ref.Complete)
	var gaps []reviewer.EvidenceGap
	// Each recorded gap is a coverage issue with the producer's reason, named
	// against the verified index when it is used and the manifest otherwise.
	gapKey := p.key(a.rel)
	defer func() {
		for _, gap := range gaps {
			p.issue(gapKey, gap.Reason)
		}
	}()
	if containsNUL(ref.Gap) {
		p.issue(p.key(a.rel), invalid)
		r.mark(invalid, "capture_gaps")
	} else if ref.Gap != "" {
		gaps = append(gaps, reviewer.EvidenceGap{Reason: ref.Gap})
	}
	if len(gaps) > 0 {
		r.set("capture_gaps", gaps)
	}
	key := p.key(ref.Path)
	var partsReason string
	var lastRecord int
	if capture == nil {
		return
	}
	body, _ := json.Marshal(capture.Metadata)
	for _, part := range capture.Parts {
		partKey := p.key(path.Dir(a.rel) + "/output/" + agentoutput.PartName(part.Sequence))
		decoded, reason := p.checkLinkedSealedPart(partKey, part, capture.Identity)
		if reason == "" {
			if partsReason == "" && decoded.Records[0].Sequence != lastRecord+1 {
				reason = p.reject(partKey, invalid)
			} else {
				lastRecord = decoded.Records[len(decoded.Records)-1].Sequence
			}
		}
		if reason != "" {
			partsReason = firstText(partsReason, reason)
		} else {
			p.sourceFor(r, partKey)
		}
	}
	if final := capture.FinalPart; partsReason == "" && capture.Metadata.Complete && len(final) != 0 {
		decoded, _, err := agentoutput.DecodeSealedPart(final)
		if err != nil || len(decoded.Records) > 0 && decoded.Records[0].Sequence != lastRecord+1 {
			partsReason = invalid
			p.issue(key, invalid)
		}
	}
	c, err := reviewer.DecodeEvidenceIndex(body)
	if err != nil || c.Provider != provider || c.Operation != operation ||
		containsNUL(c.Model, c.Reasoning, c.ReviewIntensity, c.NativeVersion, c.Gap) ||
		conflictingText(r, "requested_model", c.Model) || conflictingText(r, "reasoning", c.Reasoning) ||
		conflictingText(r, "review_intensity", c.ReviewIntensity) {
		p.issue(key, invalid)
		r.mark(invalid, "native_version")
		return
	}
	gapKey = key
	if value, known := r.values["capture_complete"]; known && value != c.Complete {
		p.issue(key, invalid)
		r.mark(invalid, "capture_complete")
	} else {
		r.set("capture_complete", c.Complete)
	}
	rejected := false
	for _, gap := range c.Gaps {
		if gap.Reason == "" || containsNUL(gap.Reason, gap.Stream) || gap.Offset < 0 || gap.Invocation < 0 {
			p.issue(key, invalid)
			rejected = true
			continue
		}
		gaps = appendGap(gaps, gap)
	}
	if c.Gap != "" {
		gaps = appendGap(gaps, reviewer.EvidenceGap{Reason: c.Gap})
	}
	// A rejected entry leaves the list unknown, not shorter, and the capture's
	// completeness unknown with it.
	if partsReason != "" {
		r.mark(partsReason, "capture_complete")
	}
	if rejected {
		r.mark(invalid, "capture_complete capture_gaps")
	} else if len(gaps) > 0 {
		r.set("capture_gaps", gaps)
	} else if c.Complete {
		r.set("capture_gaps", []reviewer.EvidenceGap{})
	}
	r.text("native_version", c.NativeVersion)
	r.text("requested_model", c.Model)
	r.text("reasoning", c.Reasoning)
	r.text("review_intensity", c.ReviewIntensity)
	p.sourceFor(r, key)
	if c.NativeStarted != nil || c.NativeFinished != nil || c.NativeElapsedMS != nil {
		p.timing(g, &id, spanKey("native", id), "native", c.NativeStarted, c.NativeFinished, c.NativeElapsedMS, "", "", key, rowKeys(r)...)
	}
	if operation == "review" && (provider == reviewer.Codex || provider == reviewer.Muse) {
		p.usage(r, g, id, key, provider, c)
	}
}

func appendGap(gaps []reviewer.EvidenceGap, gap reviewer.EvidenceGap) []reviewer.EvidenceGap {
	for _, old := range gaps {
		if old == gap {
			return gaps
		}
	}
	return append(gaps, gap)
}

func conflictingText(r *row, column, value string) bool {
	known, ok := r.values[column]
	return ok && value != "" && known != value
}

func counters(value *reviewer.CodexTokenUsage) bool {
	if value == nil {
		return true
	}
	return min(value.InputTokens, value.CachedInputTokens, value.CacheWriteInputTokens,
		value.OutputTokens, value.ReasoningOutputTokens, value.TotalTokens) >= 0
}

func newChild(p *projection, g int64, id slot, step *row, keys map[string]any) *row {
	keys["run_id"], keys["generation"], keys["step_folder"], keys["launch_ordinal"] = p.run, g, id.folder, id.ordinal
	r := newRow(keys)
	p.sourceFor(r, rowKeys(step)...)
	return r
}

func (p *projection) usage(step *row, g int64, id slot, key, provider string, c reviewer.EvidenceIndex) {
	var status string
	var reasons []string
	var count int
	var observed, total *reviewer.CodexTokenUsage
	if provider == reviewer.Codex && c.CodexReviewUsage != nil && c.MuseReviewUsage == nil {
		u := c.CodexReviewUsage
		status, reasons, count, observed, total = u.Status, u.Reasons, u.RequestCount, u.Observed, u.Total
	} else if provider == reviewer.Muse && c.MuseReviewUsage != nil && c.CodexReviewUsage == nil {
		u := c.MuseReviewUsage
		status, reasons, count, observed, total = u.Status, u.Reasons, u.RequestCount, u.Observed, u.Total
	} else {
		reason := layout
		if c.CodexReviewUsage != nil || c.MuseReviewUsage != nil {
			reason = invalid
		}
		p.issue(key, reason)
		return
	}
	switch status {
	case "complete", "partial", "invalid", "unavailable":
	default:
		p.issue(key, invalid)
		return
	}
	if count < 0 || !counters(observed) || !counters(total) ||
		(status == "complete") != (total != nil) || total != nil && observed == nil {
		p.issue(key, invalid)
		return
	}
	for _, reason := range reasons {
		if reason == "" || logctx.Token(reason) != reason {
			p.issue(key, invalid)
			return
		}
		p.issue(key, reason)
	}
	var modelRows []*row
	if provider == reviewer.Muse {
		seen := map[string]bool{}
		for _, m := range c.MuseReviewUsage.Models {
			if m.Model == "" || containsNUL(m.Model) || seen[m.Model] || m.RequestCount < 0 ||
				!counters(&m.Observed) {
				p.issue(key, invalid)
				return
			}
			seen[m.Model] = true
			r := newChild(p, g, id, step, map[string]any{"model_key": "model/" + m.Model, "model": m.Model, "observed": m.Observed, "request_count": m.RequestCount})
			r.mark(layout, "total status")
			modelRows = append(modelRows, r)
		}
	}
	r := newChild(p, g, id, step, map[string]any{"model_key": "aggregate", "status": status})
	r.mark(layout, "model")
	reason := layout
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	r.mark(reason, "request_count observed total")
	r.set("request_count", count)
	fact(r, "observed", observed, "")
	fact(r, "total", total, "")
	p.add("token_use", r)
	for _, item := range modelRows {
		p.add("token_use", item)
	}
}

func containsNUL(values ...string) bool {
	for _, value := range values {
		if strings.ContainsRune(value, 0) {
			return true
		}
	}
	return false
}

func (p *projection) findingDocument(a *attempt, all map[string]*attempt) (findings.FindingDocument, []string, bool) {
	m := a.normalization
	key := p.key(m.Input.Source.Path)
	provider := all[m.Input.ProviderAttempt.Path]
	native := provider.review.NativeOutput
	outputKey := p.key(a.rel)
	body := a.normalizeResult.Findings
	if reason := version(body, "version", findings.NormalizationSchemaVersion); reason != "" {
		p.issue(outputKey, reason)
		return findings.FindingDocument{}, nil, false
	}
	matched := provider.provider
	source := findings.ProviderSource{Body: native, Provider: matched.Provider, ReviewerID: matched.ReviewerID, Model: matched.Model, Attempt: matched.ProviderAttemptID}
	doc, err := findings.ValidateNormalizationDocumentForInstruction(source, body, m.Instruction.Version)
	if err != nil {
		p.issue(outputKey, invalid)
		return findings.FindingDocument{}, nil, false
	}
	return doc, []string{key, outputKey}, true
}

func (p *projection) findings(step *row, g int64, id slot, a *attempt, all map[string]*attempt) {
	doc, refs, ok := p.findingDocument(a, all)
	if !ok {
		return
	}
	for _, item := range doc.Selections {
		r := newChild(p, g, id, step, map[string]any{"selection_id": item.ID, "kind": item.Kind, "native_key": a.normalization.Input.Source.Path,
			"start_byte": item.Start, "end_byte": item.End})
		r.mark(layout, "path line side")
		r.text("path", item.Path)
		r.text("side", string(item.Side))
		if item.Line > 0 {
			r.set("line", item.Line)
		}
		p.sourceFor(r, refs...)
		p.add("findings", r)
	}
}

func (p *projection) warnings(step *row, g int64, id slot, a *attempt, all map[string]*attempt) {
	m := a.consolidate
	if m.Warnings == nil {
		return
	}
	key, raw := p.key(a.rel), a.consolidateResult.Warnings
	if reason := version(raw, "schema_version", manifests.FidelityWarningsSchema); reason != "" {
		p.issue(key, reason)
		return
	}
	w, err := manifests.DecodeFidelityWarnings(raw)
	if err != nil || w.RunID != p.run || w.ConsolidationAttemptID != m.ConsolidationAttemptID || m.Input == nil {
		p.issue(key, invalid)
		return
	}
	foundBy := map[string]string{}
	var sources []string
	if len(w.Warnings) > 0 {
		for _, item := range m.Input.Providers {
			if item.Normalization == nil {
				continue
			}
			e := all[item.Normalization.Path]
			if e == nil || e.reason != "" || e.normalization == nil || e.normalization.NormalizationOutput == nil {
				continue
			}
			doc, refs, ok := p.findingDocument(e, all)
			if !ok {
				continue
			}
			sources = append(sources, refs...)
			for _, selection := range doc.Selections {
				if selection.Kind == "finding" {
					foundBy[e.normalization.ReviewerKey()+"-"+selection.ID] = e.normalization.ReviewerKey()
				}
			}
		}
	}
	normalizations := map[string]manifests.ConsolidationProviderInput{}
	for _, item := range m.Input.Providers {
		if item.Normalization != nil {
			normalizations[item.ReviewerKey()] = item
		}
	}
	for i, item := range w.Warnings {
		if publish.ValidateWarningLinks(item, normalizations, foundBy) != nil {
			p.issue(key, invalid)
			continue
		}
		r := newChild(p, g, id, step, map[string]any{"warning_ordinal": i, "finding_id": item.FindingID, "group_representative": item.GroupRepresentative})
		r.set("selected", item.Selected)
		p.sourceFor(r, key)
		p.sourceFor(r, sources...)
		p.add("warnings", r)
	}
}
