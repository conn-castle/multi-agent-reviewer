package reviewindex

import (
	"bytes"
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type attempt struct {
	kind, rel, reason                               string
	raw                                             map[string]json.RawMessage
	provider                                        *manifests.ProviderAttempt
	review                                          *manifests.ReviewResult
	normalizeResult                                 *manifests.NormalizeResult
	consolidateResult                               *manifests.ConsolidateResult
	normalization                                   *manifests.NormalizationAttempt
	consolidate                                     *manifests.ConsolidationAttempt
	sources                                         []string
	launchKey, executionARN, taskARN, workflowError string
	resultTaskARN                                   string
	ordinal                                         *int
	captureAgent                                    bool
}

func (p *projection) loadAttempts(candidates map[string]string) map[string]*attempt {
	result := map[string]*attempt{}
	for _, kind := range []string{"review", "normalize", "consolidate"} {
		for _, rel := range slices.Sorted(maps.Keys(candidates)) {
			if candidates[rel] != kind {
				continue
			}
			a := &attempt{kind: kind, rel: rel, sources: []string{p.key(rel)}}
			a.reason = p.readAttempt(a, result)
			if a.provider != nil {
				old := manifests.ProviderAttemptPath(a.provider.Provider, a.provider.ProviderAttemptID)
				next := manifests.ReviewResultPath(a.provider.Provider, a.provider.ReviewerKey(), a.provider.ProviderAttemptID)
				if candidates[old] != "" && candidates[next] != "" {
					a.reason = ambiguous
				}
			}
			parts := strings.Split(rel, "/")
			switch kind {
			case "normalize":
				if candidates[manifests.NormalizeResultPath(parts[1], parts[2])] != "" &&
					candidates[manifests.NormalizationAttemptPath(parts[1], parts[2])] != "" {
					a.reason = ambiguous
				}
			case "consolidate":
				if candidates[manifests.ConsolidateResultPath(parts[1])] != "" &&
					candidates[manifests.ConsolidationAttemptPath(parts[1])] != "" {
					a.reason = ambiguous
				}
			}
			if a.reason != "" {
				p.issue(p.key(rel), a.reason)
			}
			result[rel] = a
		}
	}
	return result
}

func (p *projection) readAttempt(a *attempt, all map[string]*attempt) string {
	key := p.key(a.rel)
	var body []byte
	var reason string
	sealed := path.Base(a.rel) == manifests.ReviewResultFile
	if sealed && a.kind != "review" {
		body, reason = p.read(key, manifests.MaxFindingsResultBytes)
	} else if sealed {
		body, reason = p.read(key, manifests.MaxReviewResultBytes)
	} else {
		body, reason = p.record(key, artifacts.MaxManifestBytes)
	}
	if reason != "" {
		return reason
	}
	if !sealed {
		a.raw = fields(body)
	}
	switch a.kind {
	case "review":
		var m manifests.ProviderAttempt
		if sealed {
			result, err := manifests.DecodeReviewResult(body)
			if err != nil {
				return p.reject(key, invalid)
			}
			a.review = &result
			a.resultTaskARN = resultTask(result.Measurements, result.Capture)
			m = result.Manifest
			manifestBody, _ := json.Marshal(m)
			a.raw = fields(manifestBody)
		} else {
			m, reason = decodeProviderAttempt(body, a.raw)
		}
		if reason != "" {
			return reason
		}
		id, ok := manifests.ReviewAttemptID(a.rel, m.Provider, m.ReviewerKey())
		if m.RunID != p.run || !ok || id != m.ProviderAttemptID ||
			containsNUL(m.Model, m.Reasoning, m.ReviewIntensity, m.NativeSignal) {
			return invalid
		}
		if !p.inRoster(m.ReviewerKey(), m.Provider) {
			return invalid
		}
		if !m.UnverifiedInput() {
			if reason = p.manifestLink(a, m.Input.RunManifestPath, m.Input.RunManifestSizeBytes, m.Input.RunManifestSHA256); reason != "" {
				return reason
			}
		}
		if m.LaunchEvidence != nil {
			a.launchKey = p.key(m.LaunchEvidence.Path)
			raw, reason := p.linkedRecord(a.launchKey, m.LaunchEvidence.SizeBytes, m.LaunchEvidence.SHA256, artifacts.MaxManifestBytes)
			if reason != "" {
				return reason
			}
			if reason = version(raw, "schema_version", manifests.LaunchEvidenceSchema); reason != "" {
				return p.reject(a.launchKey, reason)
			}
			if manifests.VerifyProviderLaunchEvidence(raw, m) != nil {
				return p.reject(a.launchKey, invalid)
			}
			var e manifests.ProviderLaunchEvidence
			if manifests.DecodeJSON(raw, &e) != nil {
				return p.reject(a.launchKey, invalid)
			}
			a.executionARN, a.ordinal, a.workflowError = e.ExecutionARN, &e.LaunchAttempt, e.Error
			if e.Task != nil {
				if !taskBelongs(e.Task.TaskARN, e.ExecutionARN) || taskCluster(e.Task.TaskARN) != e.Task.ClusterARN ||
					e.Task.ClusterARN != e.ExpectedCluster || e.Task.TaskDefinitionARN != e.ExpectedTaskDefinition {
					return p.reject(a.launchKey, invalid)
				}
				a.taskARN = e.Task.TaskARN
			}
			a.sources = append(a.sources, a.launchKey)
		}
		a.provider = &m
	case "normalize":
		var m manifests.NormalizationAttempt
		var captureAgent bool
		if sealed {
			result, err := manifests.ReadNormalizeResult(bytes.NewReader(body))
			if err != nil {
				return p.reject(key, invalid)
			}
			a.normalizeResult = &manifests.NormalizeResult{Findings: result.Findings, Capture: result.Capture}
			a.resultTaskARN = resultTask(result.Measurements, result.Capture)
			m = result.Manifest
			manifestBody, _ := json.Marshal(m)
			a.raw = fields(manifestBody)
		} else {
			m, captureAgent, reason = decodeNormalizationAttempt(body, a.raw)
		}
		if reason != "" {
			return reason
		}
		if m.RunID != p.run || !manifests.IsNormalizeCommit(a.rel, m.ReviewerKey(), m.ConsolidationAttemptID) ||
			containsNUL(m.Model, m.Reasoning, m.NativeSignal) {
			return invalid
		}
		if !p.inRoster(m.ReviewerKey(), m.Provider) {
			return invalid
		}
		if m.Input != nil {
			in := m.Input
			if reason = p.manifestLink(a, in.RunManifest.Path, in.RunManifest.SizeBytes, in.RunManifest.SHA256); reason != "" {
				return reason
			}
			provider, reason := p.providerLink(a, in.ProviderAttempt, all)
			if reason != "" {
				return reason
			}
			if provider.ReviewerID != m.ReviewerID || provider.Provider != m.Provider || provider.ProviderAttemptID != m.ProviderAttemptID ||
				!nativeLink(provider, in.ProviderAttempt.Path, in.Source) {
				return invalid
			}
		}
		if m.LaunchEvidence != nil {
			a.launchKey = p.key(m.LaunchEvidence.Path)
			raw, reason := p.linkedRecord(a.launchKey, m.LaunchEvidence.SizeBytes, m.LaunchEvidence.SHA256, artifacts.MaxManifestBytes)
			if reason != "" {
				return reason
			}
			if reason = version(raw, "schema_version", manifests.NormalizationLaunchEvidenceSchema); reason != "" {
				return p.reject(a.launchKey, reason)
			}
			if manifests.VerifyNormalizationLaunchEvidence(raw, m) != nil {
				return p.reject(a.launchKey, invalid)
			}
			var e manifests.NormalizationLaunchEvidence
			if manifests.DecodeJSON(raw, &e) != nil {
				return p.reject(a.launchKey, invalid)
			}
			if !executionARNPattern.MatchString(e.ExecutionARN) || (e.TaskARN != "" && !taskBelongs(e.TaskARN, e.ExecutionARN)) {
				return p.reject(a.launchKey, invalid)
			}
			a.executionARN, a.taskARN, a.workflowError = e.ExecutionARN, e.TaskARN, e.Error
			a.sources = append(a.sources, a.launchKey)
		}
		a.normalization, a.captureAgent = &m, captureAgent
	case "consolidate":
		var m manifests.ConsolidationAttempt
		var aggregate *aggregateConsolidation
		if sealed {
			result, err := manifests.ReadConsolidateResult(bytes.NewReader(body), nil)
			if err != nil {
				return p.reject(key, invalid)
			}
			a.consolidateResult = &manifests.ConsolidateResult{Warnings: result.Warnings, Capture: result.Capture}
			a.resultTaskARN = resultTask(result.Measurements, result.Capture)
			m = result.Manifest
			manifestBody, _ := json.Marshal(m)
			a.raw = fields(manifestBody)
		} else {
			m, aggregate, reason = decodeConsolidationAttempt(body, a.raw)
		}
		if reason != "" {
			return reason
		}
		if m.RunID != p.run || !manifests.IsConsolidateCommit(a.rel, m.ConsolidationAttemptID) ||
			containsNUL(m.Model, m.Reasoning, m.NativeSignal) {
			return invalid
		}
		if m.Input != nil {
			in := m.Input
			if reason = p.manifestLink(a, in.RunManifest.Path, in.RunManifest.SizeBytes, in.RunManifest.SHA256); reason != "" {
				return reason
			}
			found := false
			for _, art := range p.manifest.Manifest.Artifacts {
				if art.Path == in.Diff.Path && art.SizeBytes == in.Diff.SizeBytes && art.SHA256 == in.Diff.SHA256 {
					found = true
				}
			}
			if !found {
				return mismatch
			}
			// Decoding the Prepare result already verified its embedded diff.
			if p.manifestKey == p.key(stage.LegacyManifestPath) {
				if _, reason = p.linked(p.key(in.Diff.Path), in.Diff.SizeBytes, in.Diff.SHA256, findings.DiffLimitBytes); reason != "" {
					return reason
				}
				a.sources = append(a.sources, p.key(in.Diff.Path))
			}
			for _, item := range in.Providers {
				provider, reason := p.providerLink(a, item.AttemptManifest, all)
				if reason != "" {
					return reason
				}
				if provider.Provider != item.Provider || provider.ReviewerID != item.ReviewerID || provider.ProviderAttemptID != item.ProviderAttemptID ||
					(item.NativeOutput == nil) != (provider.NativeOutput == nil) || item.NativeOutput != nil && !nativeLink(provider, item.AttemptManifest.Path, *item.NativeOutput) {
					return invalid
				}
				if item.Normalization == nil {
					continue
				}
				if reason = p.attemptLink(a, *item.Normalization, all); reason != "" {
					return reason
				}
				e := all[item.Normalization.Path].normalization
				if e == nil || e.ReviewerID != item.ReviewerID || e.Provider != item.Provider || e.ProviderAttemptID != item.ProviderAttemptID ||
					e.ConsolidationAttemptID != m.ConsolidationAttemptID {
					return invalid
				}
			}
		}
		if aggregate != nil {
			if reason := p.verifyAggregateInput(a, aggregate); reason != "" {
				return reason
			}
		}
		a.consolidate = &m
	}
	return ""
}

func resultTask(measurements telemetry.Measurements, capture *reviewer.SealedEvidence) string {
	if measurements.Task != nil {
		return measurements.Task.TaskARN
	}
	if capture != nil {
		return capture.Identity.ECS
	}
	return ""
}

func (p *projection) verifyAggregateInput(a *attempt, aggregate *aggregateConsolidation) string {
	folder := strings.TrimSuffix(a.rel, "/manifest.json") + "/"
	// Failure can precede the model-input write, even after the writer
	// constructed its consumed-input descriptor.
	if pin := aggregate.ModelInput; pin != nil {
		key := p.key(folder + findings.ModelInputFileName)
		if aggregate.Input != nil && (aggregate.Input.ModelInput.SHA256 != pin.SHA256 || aggregate.Input.ModelInput.SizeBytes != pin.SizeBytes) {
			return p.reject(key, mismatch)
		}
		if _, reason := p.linked(key, pin.SizeBytes, pin.SHA256, findings.ModelInputLimitBytes); reason != "" {
			return reason
		}
		a.sources = append(a.sources, key)
	}
	if pin := aggregate.DraftOutput; pin != nil {
		key := p.key(folder + pin.Path)
		// The writer stored the draft re-encoded, so it can exceed the raw
		// model-output limit; it shares the model input's bound.
		if _, reason := p.linked(key, pin.SizeBytes, pin.SHA256, findings.ModelInputLimitBytes); reason != "" {
			return reason
		}
		a.sources = append(a.sources, key)
	}
	return ""
}

// inRoster requires an attempt's reviewer to be in the verified run
// manifest's roster with this provider, whenever that manifest is available.
// What model ran is recorded as stored; whether it matches the run's settings
// is the Publish task's publish gate.
func (p *projection) inRoster(reviewer, provider string) bool {
	if p.manifestReason != "" {
		return true
	}
	if p.manifestRoster != nil {
		listed, ok := p.manifestRoster[reviewer]
		return ok && listed == provider
	}
	_, err := cloudstage.RunSelection(p.manifest.Manifest, reviewer, provider)
	return err == nil
}

func (p *projection) manifestLink(a *attempt, rel string, size int64, sum string) string {
	if p.manifestReason != "" {
		return p.manifestReason
	}
	key := p.manifestKey
	if reason := p.checkManifestLink(rel, size, sum); reason != "" {
		return p.reject(key, reason)
	}
	a.sources = append(a.sources, key)
	return ""
}

func (p *projection) attemptLink(a *attempt, ref manifests.LinkedObject, all map[string]*attempt) string {
	if reason := p.checkLink(p.key(ref.Path), ref.SizeBytes, ref.SHA256); reason != "" {
		return p.reject(p.key(ref.Path), reason)
	}
	link := all[ref.Path]
	if link == nil {
		return p.reject(p.key(ref.Path), invalid)
	}
	if link.reason != "" {
		return link.reason
	}
	a.sources = append(a.sources, link.sources...)
	return ""
}

func (p *projection) providerLink(a *attempt, ref manifests.LinkedObject, all map[string]*attempt) (*manifests.ProviderAttempt, string) {
	if reason := p.attemptLink(a, ref, all); reason != "" {
		return nil, reason
	}
	m := all[ref.Path].provider
	if m == nil {
		return nil, invalid
	}
	return m, ""
}

func nativeLink(m *manifests.ProviderAttempt, commitPath string, ref manifests.LinkedObject) bool {
	return m.NativeOutput != nil && ref.Path == manifests.NativeSourcePath(commitPath, m.Provider, m.ProviderAttemptID) &&
		ref.SizeBytes == m.NativeOutput.SizeBytes && ref.SHA256 == m.NativeOutput.SHA256
}

func (a *attempt) matches(x *execution, l *launch) bool {
	if x.input == nil {
		return false
	}
	if a.provider != nil {
		m := a.provider
		return m.Provider == l.work.Provider && m.ReviewerKey() == l.work.ReviewerKey() && m.ProviderAttemptID == l.work.ProviderAttemptID
	}
	if a.normalization != nil {
		m := a.normalization
		return m.Provider == l.work.Provider && m.ReviewerKey() == l.work.ReviewerKey() && m.ProviderAttemptID == l.work.ProviderAttemptID &&
			m.ConsolidationAttemptID == x.input.ConsolidationAttemptID
	}
	if a.consolidate != nil {
		m := a.consolidate
		if m.ConsolidationAttemptID != x.input.ConsolidationAttemptID {
			return false
		}
		if m.Input == nil {
			return true
		}
		if len(m.Input.Providers) != len(x.input.Providers) {
			return false
		}
		for _, expected := range x.input.Providers {
			if !slices.ContainsFunc(m.Input.Providers, func(item manifests.ConsolidationProviderInput) bool {
				return item.Provider == expected.Provider && item.ReviewerKey() == expected.ReviewerKey() && item.ProviderAttemptID == expected.ProviderAttemptID
			}) {
				return false
			}
		}
		return true
	}
	return false
}

func reviewAttempt(all map[string]*attempt, work cloudstage.ProviderWork) *attempt {
	if a := all[manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID)]; a != nil {
		return a
	}
	return all[manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID)]
}

func launchAttempt(all map[string]*attempt, l *launch) *attempt {
	if l.kind == "review" {
		return reviewAttempt(all, l.work)
	}
	if current := all[l.folder+"/"+manifests.FindingsResultFile]; current != nil {
		return current
	}
	switch l.kind {
	case "normalize":
		return all[manifests.NormalizationAttemptPath(l.work.ReviewerKey(), path.Base(l.folder))]
	case "consolidate":
		return all[manifests.ConsolidationAttemptPath(path.Base(l.folder))]
	}
	return nil
}

func (p *projection) callback(x *execution, l *launch, a *attempt, all map[string]*attempt) (bool, []string) {
	if l.terminal.ResultSHA256 == "" {
		return false, nil
	}
	if l.terminal.TaskARN == "" || l.task != l.terminal.TaskARN || p.manifestReason != "" {
		return false, nil
	}
	refs := []manifests.ObjectIdentity{{Path: "run-manifest.json", SizeBytes: p.manifest.Size, SHA256: p.manifest.SHA256}}
	sources := []string{p.manifestKey}
	addProvider := func(work cloudstage.ProviderWork) (*manifests.ProviderAttempt, bool) {
		stored := reviewAttempt(all, work)
		if stored == nil || stored.reason != "" || stored.provider == nil || stored.provider.ReviewerKey() != work.ReviewerKey() {
			return nil, false
		}
		refs = append(refs, p.identity(stored.rel))
		sources = append(sources, stored.sources...)
		return stored.provider, true
	}
	switch l.kind {
	case "review", "normalize":
		m, ok := addProvider(l.work)
		if !ok || m.RecordedBy == "orchestration" || m.UnverifiedInput() {
			return false, nil
		}
		if l.kind == "normalize" {
			// A failed native review commits a skipped normalization: its result
			// has no normalization manifest (cloudstage.Normalize).
			if a == nil {
				if m.Outcome != "failed" {
					return false, nil
				}
			} else if m.Outcome != "success" {
				return false, nil
			} else {
				refs = append(refs, p.identity(a.rel))
			}
		}
	case "consolidate":
		anySuccess := false
		for _, work := range x.input.Providers {
			m, ok := addProvider(work)
			if !ok {
				return false, nil
			}
			anySuccess = anySuccess || m.Outcome == "success"
		}
		if anySuccess {
			refs = append(refs, p.identity(a.rel))
		} else {
			return false, nil // The committed result did not contain this manifest.
		}
	}
	digest, err := cloudstage.CompletionResultDigest(refs)
	return err == nil && digest == l.terminal.ResultSHA256, sources
}

// sameExecution reports whether a launch's execution agrees with the
// generation's end record or, without one, its verified join. A stored join
// that did not verify or agree leaves no execution a launch can agree with.
func (x *execution) sameExecution(arn string) bool {
	switch {
	case len(x.ends) > 0:
		return x.ends[0].record.ExecutionARN == arn
	case x.legacy.joinBlocked:
		return false
	case x.legacy.arn != "":
		return x.legacy.arn == arn
	}
	return true
}

func (p *projection) addLaunchEvidence(g int64, x *execution, slots map[slot][]*launch, all map[string]*attempt) {
	if x.input == nil {
		return
	}
	for _, work := range x.input.Providers {
		normalizeRel := manifests.NormalizeResultPath(work.ReviewerKey(), x.input.ConsolidationAttemptID)
		if a := launchAttempt(all, &launch{kind: "normalize", slot: slot{folder: path.Dir(normalizeRel)}, work: work}); a != nil && a.reason == "" && a.taskARN != "" && endName(a.executionARN, p.run, g) {
			if x.sameExecution(a.executionARN) && a.matches(x, &launch{work: work}) {
				p.stop(x, a.taskARN, a.executionARN, a.launchKey)
			} else {
				p.issue(a.launchKey, invalid)
			}
		}
		if work.ReuseNative {
			continue
		}
		rel := manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID)
		a := reviewAttempt(all, work)
		if a == nil || a.reason != "" || a.ordinal == nil || !endName(a.executionARN, p.run, g) {
			continue
		}
		if !executionARNPattern.MatchString(a.executionARN) || !x.sameExecution(a.executionARN) {
			p.issue(a.launchKey, invalid)
			continue
		}
		id := slot{path.Dir(rel), *a.ordinal}
		l := &launch{slot: id, kind: "review", work: work, execution: a.executionARN, launchKey: a.launchKey}
		if !a.matches(x, l) {
			p.issue(a.launchKey, invalid)
			continue
		}
		if a.taskARN != "" {
			if taskBelongs(a.taskARN, a.executionARN) {
				l.task = a.taskARN
				p.stop(x, l.task, l.execution, a.launchKey)
			} else {
				p.issue(a.launchKey, invalid)
			}
		}
		if len(slots[id]) == 0 {
			slots[id] = append(slots[id], l)
		} else if len(slots[id]) == 1 && l.task != "" {
			existing := slots[id][0]
			if existing.task == "" && existing.taskReason != invalid {
				existing.task, existing.taskReason = l.task, ""
				existing.launchKey = a.launchKey
			} else if existing.task != l.task {
				p.issue(a.launchKey, invalid)
				existing.task, existing.taskReason = "", invalid
			}
		}
	}
}

type attemptBinding struct {
	launch  *launch
	attempt *attempt
}

func (a *attempt) matchesLaunchEvidence(l *launch) bool {
	return a.launchKey != "" && a.executionARN == l.execution && (a.ordinal == nil || *a.ordinal == l.ordinal) &&
		!conflictText(a.taskARN, l.task) && (l.terminal.Error == "" || l.terminal.Error == a.workflowError) && l.terminal.Type != "TaskSucceeded"
}

// Redrive can repeat a state without consuming a retry ordinal. Only a
// verified binding can select a launch from such a slot. Multiple launches
// in any one segment still leave that slot ambiguous.
func distinctRedrives(group []*launch) bool {
	seen := make(map[int32]bool, len(group))
	for _, l := range group {
		if seen[l.redrive] {
			return false
		}
		seen[l.redrive] = true
	}
	return true
}

// retrySchedules narrows attribution for task-written results in segments
// with exactly one succeeded launch and otherwise only pre-start failures.
func retrySchedules(x *execution, slots map[slot][]*launch, group []*launch, all map[string]*attempt) (remaining, failed []*launch) {
	if len(group) < 2 {
		return nil, nil
	}
	a := launchAttempt(all, group[0])
	if a == nil || a.reason != "" || a.launchKey != "" || (a.taskARN == "" && a.resultTaskARN == "") || !a.matches(x, group[0]) {
		return nil, nil
	}
	onlySuccess := map[int32]*launch{}
	for _, l := range group {
		if !l.preStartFailed(x) {
			if _, seen := onlySuccess[l.redrive]; seen || l.terminal.Type != "TaskSucceeded" {
				onlySuccess[l.redrive] = nil
			} else {
				onlySuccess[l.redrive] = l
			}
		}
	}
	for _, l := range group {
		if survivor := onlySuccess[l.redrive]; survivor != nil && l.preStartFailed(x) {
			if a.taskARN != "" && survivor.task != a.taskARN || a.resultTaskARN != "" && survivor.task != a.resultTaskARN ||
				!survivor.hasUniqueSubmittedTask(x, slots, all) {
				return nil, nil
			}
			failed = append(failed, l)
		} else {
			remaining = append(remaining, l)
		}
	}
	return remaining, failed
}

func (p *projection) attribute(x *execution, slots, filtered map[slot][]*launch, all map[string]*attempt, used map[string]bool) map[slot]attemptBinding {
	type candidate struct {
		l       *launch
		bound   bool
		sources []string
	}
	choices := map[string][]candidate{}
	unverified := map[string]bool{}
	for id, group := range slots {
		remaining := filtered[id]
		if remaining != nil {
			group = remaining
		}
		repeated := len(group) > 1
		redriven := repeated && distinctRedrives(group)
		for _, l := range group {
			a := launchAttempt(all, l)
			if a == nil || a.reason != "" || !a.matches(x, l) {
				continue
			}
			rel := a.rel
			if repeated || remaining != nil {
				used[rel] = true
				if repeated && !redriven {
					continue
				}
			}
			if a.launchKey != "" {
				if !a.matchesLaunchEvidence(l) {
					continue
				}
				if a.taskARN != "" && a.taskARN == l.task || !repeated && a.ordinal != nil {
					choices[rel] = append(choices[rel], candidate{l, true, nil})
				} else if !repeated && l.terminal.ID != 0 && taskTerminal(l.terminal.Type) {
					choices[rel] = append(choices[rel], candidate{l, false, nil})
				}
				continue
			}
			if l.terminal.ResultSHA256 != "" {
				if ok, sources := p.callback(x, l, a, all); ok && (!repeated || a.resultTaskARN == "" || a.resultTaskARN == l.task) {
					choices[rel] = append(choices[rel], candidate{l, true, sources})
				} else {
					unverified[rel] = true
					p.issue(p.key(rel), mismatch)
					used[rel] = true
				}
				continue
			}
			if repeated {
				if l.task != "" && l.task == a.resultTaskARN {
					choices[rel] = append(choices[rel], candidate{l, true, nil})
				}
			} else if l.taskReason != invalid && (l.terminal.Type == "TaskSucceeded" || l.submitted.ID != 0 && l.task != "") {
				choices[rel] = append(choices[rel], candidate{l, false, nil})
			}
		}
	}
	bindings := map[slot]attemptBinding{}
	for rel, group := range choices {
		proved := slices.DeleteFunc(slices.Clone(group), func(c candidate) bool { return !c.bound })
		if len(proved) == 0 {
			if unverified[rel] {
				continue
			}
			proved = group
		}
		if len(proved) != 1 {
			p.issue(p.key(rel), ambiguous)
			used[rel] = true
			continue
		}
		c := proved[0]
		a := *all[rel]
		a.sources = append(slices.Clone(a.sources), c.sources...)
		if a.taskARN != "" && c.l.task == "" && c.l.taskReason != invalid && taskBelongs(a.taskARN, c.l.execution) {
			c.l.task, c.l.taskReason, c.l.launchKey = a.taskARN, "", a.launchKey
			p.stop(x, a.taskARN, c.l.execution, a.launchKey)
		}
		bindings[c.l.slot] = attemptBinding{c.l, &a}
		used[rel] = true
	}
	return bindings
}

func (p *projection) projectSteps(g int64, x *execution, slots map[slot][]*launch, all map[string]*attempt, used map[string]bool) {
	ids := slices.SortedFunc(maps.Keys(slots), func(a, b slot) int {
		if a.folder != b.folder {
			return strings.Compare(a.folder, b.folder)
		}
		return a.ordinal - b.ordinal
	})
	filtered := map[slot][]*launch{}
	for _, id := range ids {
		remaining, failed := retrySchedules(x, slots, slots[id], all)
		if len(failed) != 0 {
			filtered[id] = remaining
			for _, l := range failed {
				p.workflowTiming(g, x, l, l.terminal.Error)
			}
		}
	}
	bindings := p.attribute(x, slots, filtered, all, used)
	for _, id := range ids {
		group := slots[id]
		binding := bindings[id]
		l := group[0]
		if binding.launch != nil {
			l = binding.launch
		}
		r := p.newStep(g, x, l)
		for _, candidate := range group {
			p.sourceFor(r, candidate.endKeys...)
		}
		if len(group) > 1 && binding.launch == nil {
			p.ambiguousStep(r, group)
			if task, ok := r.values["task_arn"].(string); ok {
				p.projectStop(r, g, l, p.stop(x, task, l.execution, firstEnd(l.endKeys)), false)
			}
			p.add("steps", r)
			continue
		}
		p.sourceFor(r, l.launchKey)
		if l.event.ID != 0 {
			r.set("schedule_event_id", l.event.ID)
			p.workflowTiming(g, x, l, "workflow")
		}
		fact(r, "task_arn", nilString(l.task), l.taskReason)
		fact(r, "workflow_error", nilString(l.terminal.Error), l.terminal.Unavailable["error"])
		if a := binding.attempt; a != nil {
			p.projectAttempt(r, g, id, a, all)
			if l.terminal.Error == "" && recorder.SafeExecutionError(a.workflowError) {
				r.set("workflow_error", a.workflowError)
			}
		} else if l.kind == "review" || l.kind == "normalize" || l.kind == "consolidate" {
			rel := id.folder + "/manifest.json"
			if l.kind != "review" {
				rel = id.folder + "/" + manifests.FindingsResultFile
			}
			known := launchAttempt(all, l)
			if known != nil {
				rel = known.rel
			}
			reason := layout
			if known != nil {
				reason = firstText(known.reason, ambiguous)
				if l.terminal.ResultSHA256 != "" && known.reason == "" {
					reason = mismatch
				}
			} else if p.skippedNormalize(r, x, l, all) {
				// A designed skip leaves no attempt facts to record.
			} else if l.terminal.Type == "TaskSucceeded" && !(l.kind == "consolidate" && l.terminal.ResultSHA256 != "") {
				_, reason = p.read(p.key(rel), artifacts.MaxManifestBytes)
				reason = firstText(reason, invalid)
				p.issue(p.key(rel), reason)
			}
			r.mark(reason, "agent outcome classification requested_model reasoning native_version review_intensity native_exit_code container_exit_code native_signal capture_complete capture_gaps")
			if l.taskReason == invalid {
				r.mark(invalid, "task_definition_arn stop_code stop_reason container_reason")
			}
		}
		if l.task != "" {
			p.projectStop(r, g, l, p.stop(x, l.task, l.execution, firstText(l.launchKey, firstEnd(l.endKeys))), true)
		} else if l.taskReason == missing {
			r.mark(missing, "task_definition_arn stop_code stop_reason container_reason")
			if _, known := r.values["container_exit_code"]; !known {
				r.mark(missing, "container_exit_code")
			}
		}
		p.add("steps", r)
	}
}

func (p *projection) workflowTiming(g int64, x *execution, l *launch, kind string) {
	keys := append(slices.Clone(l.endKeys), x.inputSources...)
	p.timing(g, &l.slot, "workflow/"+strconv.FormatInt(l.event.ID, 10), kind, l.event.Time, l.terminal.Time, nil,
		l.event.Unavailable["time"], l.terminal.Unavailable["time"], firstEnd(l.endKeys), keys...)
}

func (p *projection) newStep(g int64, x *execution, l *launch) *row {
	id := l.slot
	r := newRow(map[string]any{"run_id": p.run, "generation": g, "step_folder": id.folder, "launch_ordinal": id.ordinal, "kind": l.kind})
	r.mark(layout, "reviewer_id provider agent fixture schedule_event_id task_arn task_definition_arn workflow_error outcome classification requested_model reasoning native_version review_intensity native_exit_code container_exit_code native_signal stop_code stop_reason container_reason capture_complete capture_gaps")
	if l.work.Provider != "" {
		r.set("reviewer_id", l.work.ReviewerKey())
		r.set("provider", l.work.Provider)
	}
	p.sourceFor(r, x.inputSources...)
	p.stepFixture(r, x, l.kind)
	return r
}

// skippedNormalize reports whether the callback committed a normalization
// skipped after its native review failed.
func (p *projection) skippedNormalize(r *row, x *execution, l *launch, all map[string]*attempt) bool {
	if l.kind != "normalize" {
		return false
	}
	skipped, sources := p.callback(x, l, nil, all)
	if skipped {
		p.sourceFor(r, sources...)
	}
	return skipped
}

func nilString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func firstEnd(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

func (p *projection) stepFixture(r *row, x *execution, kind string) {
	if x.fixture == nil {
		return
	}
	switch kind {
	case "review", "normalize", "consolidate":
		r.set("fixture", *x.fixture)
	default:
		switch x.machine {
		case "FixtureMachine":
			r.set("fixture", true)
		case "ReviewMachine", "ResumeCanaryMachine":
			r.set("fixture", false)
		}
	}
}

func (p *projection) ambiguousStep(r *row, group []*launch) {
	r.mark(ambiguous, "schedule_event_id task_definition_arn agent outcome classification requested_model reasoning native_version review_intensity native_exit_code container_exit_code native_signal stop_code stop_reason container_reason capture_complete capture_gaps")
	for _, field := range []struct {
		column string
		pick   func(*launch) (string, string)
	}{
		{"task_arn", func(l *launch) (string, string) { return l.task, l.taskReason }},
		{"workflow_error", func(l *launch) (string, string) { return l.terminal.Error, l.terminal.Unavailable["error"] }},
	} {
		value, reason := field.pick(group[0])
		for _, l := range group[1:] {
			if v, s := field.pick(l); v != value || s != reason {
				value, reason = "", ambiguous
				break
			}
		}
		fact(r, field.column, nilString(value), orLayout(reason))
	}
	ids := make([]int64, 0, len(group))
	for _, c := range group {
		ids = append(ids, c.event.ID)
	}
	slices.Sort(ids)
	p.issues = append(p.issues, Issue{RunID: p.run, Key: p.key(group[0].folder), Reason: ambiguous, EventIDs: ids})
}

func evidenceFor(a *attempt) (*reviewer.EvidenceReference, string, string) {
	switch {
	case a.provider != nil:
		return a.provider.ExecutionEvidence, a.provider.Provider, "review"
	case a.normalization != nil:
		return a.normalization.ExecutionEvidence, a.normalization.Agent, string(findings.OpNormalize)
	case a.consolidate != nil:
		return a.consolidate.ExecutionEvidence, a.consolidate.Agent, string(findings.OpConsolidate)
	}
	return nil, "", ""
}
