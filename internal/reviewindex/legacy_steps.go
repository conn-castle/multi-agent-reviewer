package reviewindex

import (
	"maps"
	"path"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
)

const unrecordedLaunch = -1

func (p *projection) projectLegacySteps(generations []int64, all map[string]*attempt, used map[string]bool) {
	for _, rel := range slices.Sorted(maps.Keys(all)) {
		a := all[rel]
		if used[rel] || a.reason != "" {
			continue
		}
		for _, g := range generations {
			x := p.generations[g]
			work, matches := p.legacyRosterMatch(g, x, a)
			if !matches {
				continue
			}
			if x.usesLegacyEvidence() {
				p.projectStoredAttempt(g, x, a, work, all)
				used[rel] = true
			}
			// The first matching generation owns the attempt, including
			// when a later Resume input reuses the same native review.
			break
		}
	}
}

func (p *projection) legacyRosterMatch(g int64, x *execution, a *attempt) (cloudstage.ProviderWork, bool) {
	if a.launchKey != "" && (!executionARNPattern.MatchString(a.executionARN) || !endName(a.executionARN, p.run, g) ||
		!x.sameExecution(a.executionARN)) {
		return cloudstage.ProviderWork{}, false
	}
	if x.input != nil {
		if a.consolidate != nil {
			return cloudstage.ProviderWork{}, a.matches(x, &launch{})
		}
		for _, work := range x.input.Providers {
			// A reused native review was launched by an earlier generation.
			if a.provider != nil && work.ReuseNative {
				continue
			}
			if a.matches(x, &launch{work: work}) {
				return work, true
			}
		}
		return cloudstage.ProviderWork{}, false
	}
	if g != 0 || !p.manifestV1() || x.inputReason != layout {
		return cloudstage.ProviderWork{}, false
	}

	// These manifests have already had their run and provider pins checked.
	// A v1 run without a stored input can only supply its manifest roster.
	switch {
	case a.provider != nil && !a.provider.UnverifiedInput():
		m := a.provider
		return cloudstage.ProviderWork{Provider: m.Provider, ReviewerID: m.ReviewerID}, p.inRoster(m.ReviewerKey(), m.Provider)
	case a.normalization != nil && a.normalization.Input != nil:
		m := a.normalization
		return cloudstage.ProviderWork{Provider: m.Provider, ReviewerID: m.ReviewerID}, p.inRoster(m.ReviewerKey(), m.Provider)
	case a.consolidate != nil && a.consolidate.Input != nil:
		items := a.consolidate.Input.Providers
		return cloudstage.ProviderWork{}, len(items) > 0 && !slices.ContainsFunc(items, func(item manifests.ConsolidationProviderInput) bool {
			return !p.inRoster(item.ReviewerKey(), item.Provider)
		})
	}
	return cloudstage.ProviderWork{}, false
}

func (p *projection) projectStoredAttempt(g int64, x *execution, a *attempt, work cloudstage.ProviderWork, all map[string]*attempt) {
	ordinal := unrecordedLaunch
	if a.ordinal != nil {
		ordinal = *a.ordinal // Verified launch evidence recorded it.
	}
	l := &launch{slot: slot{stepPath(path.Dir(a.rel)), ordinal}, kind: a.kind, work: work, launchKey: a.launchKey,
		task: a.taskARN, execution: a.executionARN}
	r := p.newStep(g, x, l)
	p.layoutSources(r, x)
	p.sourceFor(r, x.legacy.historyKeys...)
	r.text("task_arn", l.task)
	if recorder.SafeExecutionError(a.workflowError) {
		r.set("workflow_error", a.workflowError)
	}
	p.projectAttempt(r, g, l.slot, a, all)
	if l.task != "" {
		p.projectStop(r, g, l, p.stop(x, l.task, l.execution, l.launchKey), true)
	}
	p.add("steps", r)
}
