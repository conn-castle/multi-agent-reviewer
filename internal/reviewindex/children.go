package reviewindex

import (
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
	var measured *int64
	if present(a.raw, "elapsed_ms") {
		measured = &elapsed
	}
	p.timing(g, &id, spanKey("manifest", id), "manifest", timestamp(start), timestamp(end), measured, "", "", p.key(a.rel), sources...)
	if a.normalization != nil && a.normalization.NormalizationOutput != nil {
		p.findings(r, g, id, a, all)
	}
	if a.consolidate != nil {
		p.warnings(r, g, id, a, all)
		// Only an attempt that produced output, kept or discarded, had
		// findings to record.
		switch a.consolidate.SchemaVersion {
		case normalizationV5, normalizationV6:
			if a.consolidate.ConsolidatedOutput == nil && a.consolidate.DiscardedConsolidatedOutput == nil {
				break
			}
			p.issues = append(p.issues, Issue{RunID: p.run, Key: p.key(a.rel), Reason: layout, Detail: "findings were not recorded"})
		}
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
	if a.consolidate != nil && a.consolidateResult == nil {
		ref = p.historicalConsolidateCapture(a)
	}
	// This layout records the agent only in the capture index, so the agent
	// carries the capture's reason on every path.
	agentReason := func(reason string) {
		if a.captureAgent {
			r.mark(reason, "agent")
		}
	}
	agentReason(layout)
	if ref == nil {
		if a.provider != nil && a.provider.RecordedBy == "" && (provider == reviewer.Codex || provider == reviewer.Muse) && r.values["fixture"] != true {
			p.issue(p.key(a.rel), layout)
		}
		return
	}
	if present(fields(a.raw["execution_evidence"]), "complete") {
		r.set("capture_complete", ref.Complete)
	}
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
	var body []byte
	var partsReason string
	var lastRecord int
	if capture := a.sealedCapture(); capture != nil {
		body, _ = json.Marshal(capture.Metadata)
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
	} else {
		if !strings.HasSuffix(ref.Path, "/index.json") {
			// The manifest's gap remains a recorded fact for an unindexed capture.
			p.issue(key, layout)
			return
		}
		if ref.SHA256 == "" || ref.SizeBytes < 1 {
			_, reason := p.read(key, 8<<20)
			reason = firstText(reason, layout)
			p.issue(key, reason)
			agentReason(reason)
			return
		}
		var reason string
		body, reason = p.linkedRecord(key, ref.SizeBytes, ref.SHA256, 8<<20)
		if reason == "" {
			reason = version(body, "version", "execution-evidence.v1")
			if reason != "" {
				p.issue(key, reason)
			}
		}
		if reason != "" {
			r.mark(reason, "native_version")
			agentReason(reason)
			for _, column := range []string{"capture_complete", "capture_gaps", "requested_model", "reasoning", "review_intensity"} {
				if _, known := r.values[column]; !known {
					r.mark(reason, column)
				}
			}
			return
		}
	}
	c, err := reviewer.DecodeEvidenceIndex(body)
	wire := fields(body)
	providerMatches := c.Provider == provider
	if a.captureAgent {
		providerMatches = reviewsettings.Known(c.Provider)
	}
	if err != nil || !providerMatches || c.Operation != operation || !present(wire, "complete") ||
		containsNUL(c.Model, c.Reasoning, c.ReviewIntensity, c.NativeVersion, c.Gap) ||
		conflictingText(r, "requested_model", c.Model) || conflictingText(r, "reasoning", c.Reasoning) ||
		conflictingText(r, "review_intensity", c.ReviewIntensity) {
		p.issue(key, invalid)
		r.mark(invalid, "native_version")
		agentReason(invalid)
		return
	}
	gapKey = key
	contradicted := false
	if value, known := r.values["capture_complete"]; known && value != c.Complete {
		p.issue(key, invalid)
		r.mark(invalid, "capture_complete")
		contradicted = true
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
	} else if c.Complete || present(wire, "gaps") {
		r.set("capture_gaps", []reviewer.EvidenceGap{})
	}
	// An index that contradicts its manifest cannot name the agent either.
	if a.captureAgent && contradicted {
		agentReason(invalid)
	} else if a.captureAgent {
		r.set("agent", c.Provider)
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
		p.usage(r, g, id, key, provider, c, wire)
	}
}

// Consolidate historically recorded capture in the ordered call log.
func (p *projection) historicalConsolidateCapture(a *attempt) *reviewer.EvidenceReference {
	m := a.consolidate
	if m.SchemaVersion != manifests.ConsolidationAttemptSchema || m.CallLog == nil {
		return nil
	}
	key := p.key(manifests.ConsolidationCallLogPath(m.ConsolidationAttemptID))
	body, reason := p.linkedRecord(key, m.CallLog.SizeBytes, m.CallLog.SHA256, findings.CallLogLimitBytes)
	if reason != "" {
		return nil
	}
	var calls []findings.CallRecord
	if err := json.Unmarshal(body, &calls); err != nil {
		p.issue(key, invalid)
		return nil
	}
	if len(calls) == 0 || calls[len(calls)-1].ExecutionEvidence == nil {
		return nil
	}
	last := calls[len(calls)-1]
	ref := *last.ExecutionEvidence
	ref.Path = strings.TrimPrefix(ref.Path, p.prefix)
	prefix := path.Dir(a.rel) + "/evidence/"
	if last.Operation != string(findings.OpConsolidate) || !strings.HasPrefix(ref.Path, prefix) ||
		artifacts.ValidRelativePath(strings.TrimSuffix(ref.Path, "/")) != nil {
		p.issue(key, invalid)
		return nil
	}
	if !strings.HasSuffix(ref.Path, "/index.json") {
		p.issue(p.key(ref.Path), layout)
		return nil
	}
	return &ref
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

func counters(raw json.RawMessage, value *reviewer.CodexTokenUsage) bool {
	if value == nil {
		return true
	}
	wire := fields(raw)
	for _, name := range []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"} {
		if !present(wire, name) {
			return false
		}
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

func (p *projection) usage(step *row, g int64, id slot, key, provider string, c reviewer.EvidenceIndex, wire map[string]json.RawMessage) {
	var modelField, status string
	var reasons []string
	var count int
	var observed, total *reviewer.CodexTokenUsage
	if provider == reviewer.Codex && c.CodexReviewUsage != nil && c.MuseReviewUsage == nil {
		u := c.CodexReviewUsage
		modelField, status, reasons, count, observed, total = "codex_review_usage", u.Status, u.Reasons, u.RequestCount, u.Observed, u.Total
	} else if provider == reviewer.Muse && c.MuseReviewUsage != nil && c.CodexReviewUsage == nil {
		u := c.MuseReviewUsage
		modelField, status, reasons, count, observed, total = "muse_review_usage", u.Status, u.Reasons, u.RequestCount, u.Observed, u.Total
	} else {
		reason := layout
		if c.CodexReviewUsage != nil || c.MuseReviewUsage != nil {
			reason = invalid
		}
		p.issue(key, reason)
		return
	}
	doc := fields(wire[modelField])
	switch status {
	case "complete", "partial", "invalid", "unavailable":
	default:
		p.issue(key, invalid)
		return
	}
	if count < 0 || !counters(doc["observed"], observed) || !counters(doc["total"], total) ||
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
		var items []map[string]json.RawMessage
		if json.Unmarshal(doc["models"], &items) != nil && present(doc, "models") {
			p.issue(key, invalid)
			return
		}
		seen := map[string]bool{}
		for i, m := range c.MuseReviewUsage.Models {
			if m.Model == "" || containsNUL(m.Model) || seen[m.Model] || m.RequestCount < 0 ||
				!present(items[i], "request_count") || !counters(items[i]["observed"], &m.Observed) {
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
	if present(doc, "request_count") {
		r.set("request_count", count)
	}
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
	folder := strings.TrimSuffix(a.rel, "/manifest.json")
	in := m.Input.Source
	key := p.key(in.Path)
	var native []byte
	var reason string
	provider := all[m.Input.ProviderAttempt.Path]
	if provider.review != nil {
		native = provider.review.NativeOutput
	} else {
		native, reason = p.linked(key, in.SizeBytes, in.SHA256, findings.NativeBodyLimitBytes)
		if reason != "" {
			return findings.FindingDocument{}, nil, false
		}
	}
	inst := m.Instruction
	instructionKey, outputKey := p.key(a.rel), p.key(a.rel)
	var body []byte
	if a.normalizeResult != nil {
		body = a.normalizeResult.Findings
	} else {
		instructionKey = p.key(folder + "/" + inst.Path)
		if _, reason = p.linked(instructionKey, inst.SizeBytes, inst.SHA256, findings.CallLogLimitBytes); reason != "" {
			return findings.FindingDocument{}, nil, false
		}
		out := m.NormalizationOutput
		outputKey = p.key(folder + "/" + out.Path)
		body, reason = p.linkedRecord(outputKey, out.SizeBytes, out.SHA256, findings.OutputLimitBytes)
	}
	if reason == "" {
		reason = version(body, "version", normalizationDocumentVersion(inst.Version))
		if reason != "" {
			p.issue(outputKey, reason)
		}
	}
	if reason != "" {
		return findings.FindingDocument{}, nil, false
	}
	matched := provider.provider
	source := findings.ProviderSource{Body: native, Provider: matched.Provider, ReviewerID: matched.ReviewerID, Model: matched.Model, Attempt: matched.ProviderAttemptID}
	doc, err := validateFindingDocument(source, body, inst.Version)
	if err != nil {
		p.issue(outputKey, invalid)
		return findings.FindingDocument{}, nil, false
	}
	return doc, []string{key, instructionKey, outputKey}, true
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
	key := p.key(manifests.ConsolidationWarningsPath(m.ConsolidationAttemptID))
	if m.Warnings == nil {
		return
	}
	var raw []byte
	var reason string
	if a.consolidateResult != nil {
		key, raw = p.key(a.rel), a.consolidateResult.Warnings
	} else {
		raw, reason = p.linkedRecord(key, m.Warnings.SizeBytes, m.Warnings.SHA256, manifests.MaxWarningsBytes)
	}
	if reason == "" {
		reason = version(raw, "schema_version", manifests.FidelityWarningsSchema)
		if reason != "" {
			p.issue(key, reason)
		}
	}
	if reason != "" {
		return
	}
	w, err := manifests.DecodeFidelityWarnings(raw)
	if err != nil || w.RunID != p.run || w.ConsolidationAttemptID != m.ConsolidationAttemptID || m.Input == nil {
		p.issue(key, invalid)
		return
	}
	foundBy := map[string]string{}
	var sources []string
	// A historical consolidation attempt's warnings follow its pinned instruction.
	if inst := oldConsolidateInstruction(m); inst != nil && a.consolidateResult == nil {
		instructionKey := p.key(strings.TrimSuffix(a.rel, "manifest.json") + inst.Path)
		if _, reason := p.linked(instructionKey, inst.SizeBytes, inst.SHA256, findings.CallLogLimitBytes); reason != "" {
			return
		}
		sources = append(sources, instructionKey)
	}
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
	var leaves struct {
		Warnings []map[string]json.RawMessage `json:"warnings"`
	}
	if json.Unmarshal(raw, &leaves) != nil {
		p.issue(key, invalid)
		return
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
		r.mark(layout, "selected")
		if present(leaves.Warnings[i], "selected") {
			r.set("selected", item.Selected)
		}
		p.sourceFor(r, key)
		p.sourceFor(r, sources...)
		p.add("warnings", r)
	}
}

// These exact links contribute to the source set even without a proved slot.
// Reading their bytes does not attribute a fact to a step.
func (p *projection) probeAttemptFiles(a *attempt) {
	probe := func(rel string, size int64, sum string, limit int64) {
		key := p.key(rel)
		if _, read := p.objects[key]; !read {
			_, _ = p.linked(key, size, sum, limit)
		}
	}
	folder := strings.TrimSuffix(a.rel, "/manifest.json") + "/"
	if a.review == nil && a.provider != nil && a.provider.NativeOutput != nil {
		file := a.provider.NativeOutput
		probe(folder+file.Path, file.SizeBytes, file.SHA256, findings.NativeBodyLimitBytes)
	}
	if a.normalization != nil && a.normalization.NormalizationOutput != nil && a.normalizeResult == nil {
		out, inst := a.normalization.NormalizationOutput, a.normalization.Instruction
		probe(folder+out.Path, out.SizeBytes, out.SHA256, findings.OutputLimitBytes)
		probe(folder+inst.Path, inst.SizeBytes, inst.SHA256, findings.CallLogLimitBytes)
	}
	if a.consolidate != nil && a.consolidate.Warnings != nil && a.consolidateResult == nil {
		file := a.consolidate.Warnings
		probe(folder+file.Path, file.SizeBytes, file.SHA256, manifests.MaxWarningsBytes)
		if inst := oldConsolidateInstruction(a.consolidate); inst != nil {
			probe(folder+inst.Path, inst.SizeBytes, inst.SHA256, findings.CallLogLimitBytes)
		}
	}
	if e, _, _ := evidenceFor(a); e != nil && strings.HasSuffix(e.Path, "/index.json") && e.SizeBytes > 0 {
		probe(e.Path, e.SizeBytes, e.SHA256, 8<<20)
	}
}
