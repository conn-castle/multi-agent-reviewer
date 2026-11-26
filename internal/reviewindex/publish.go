package reviewindex

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const legacyPublish = "finalization/timing/"

func publishSource(rel string) bool {
	return strings.HasPrefix(rel, "publish/") || strings.HasPrefix(rel, legacyPublish)
}

type publishAttempt struct {
	generation int64
	redrive    int32
}

type legacyPublishTrace struct {
	task   *telemetry.TaskTiming
	events []telemetry.Event
	keys   []string
}

func (p *projection) projectPublish(keys []string, slots map[int64]map[slot][]*launch) {
	tasks := map[string]publishAttempt{}
	launches := map[publishAttempt]*launch{}
	for generation, groups := range slots {
		for _, group := range groups {
			for _, l := range group {
				if l.kind != "publish" {
					continue
				}
				id := publishAttempt{generation, l.redrive}
				if l.task != "" {
					tasks[l.task] = id
				}
				if prior := launches[id]; prior == nil || l.event.ID > prior.event.ID {
					launches[id] = l
				}
			}
		}
	}

	legacy := map[string]*legacyPublishTrace{}
	unattributedLegacy := false
	var results []string
	for _, key := range keys {
		rel := strings.TrimPrefix(key, p.prefix)
		switch {
		case strings.HasPrefix(rel, legacyPublish):
			invocation, name, hasRecordPath := strings.Cut(strings.TrimPrefix(rel, legacyPublish), "/")
			if !artifacts.ValidID(invocation) || !hasRecordPath {
				p.issue(key, invalid)
				unattributedLegacy = true
				continue
			}
			prefix := legacyPublish + invocation
			trace := legacy[prefix]
			if trace == nil {
				trace = &legacyPublishTrace{events: []telemetry.Event{}}
				legacy[prefix] = trace
			}
			p.readLegacyPublish(trace, key, name)
		case strings.HasPrefix(rel, "publish/"):
			results = append(results, key)
		}
	}
	legacyTasks := map[string]bool{}
	legacyGenerations := map[int64]bool{}
	for _, prefix := range slices.Sorted(maps.Keys(legacy)) {
		trace := legacy[prefix]
		if len(trace.keys) == 0 {
			unattributedLegacy = true
			continue
		}
		r := newRow(map[string]any{"run_id": p.run, "result_key": prefix, "events": trace.events})
		var id publishAttempt
		var attributed bool
		if trace.task != nil {
			r.set("task", trace.task)
			legacyTasks[trace.task.TaskARN] = true
			id, attributed = tasks[trace.task.TaskARN]
		}
		if attributed {
			legacyGenerations[id.generation] = true
			r.set("generation", id.generation)
			r.set("redrive_count", id.redrive)
		} else {
			unattributedLegacy = true
			r.mark("unattributed", "generation redrive_count")
		}
		p.sourceFor(r, trace.keys...)
		p.add("publish_results", r)
	}

	resultGenerations := map[int64]bool{}
	for _, key := range results {
		rel := strings.TrimPrefix(key, p.prefix)
		g, count, ok := attemptNumbers(strings.TrimSuffix(strings.TrimPrefix(rel, "publish/"), "/result.json"))
		if !ok || publish.TaskResultKey(p.run, g, count) != key {
			p.issue(key, invalid)
			continue
		}
		id := publishAttempt{g, count}
		delete(launches, id)
		body, reason := p.readPublishRecord(key)
		if reason != "" {
			p.issue(key, reason)
			continue
		}
		result, err := publish.DecodeTaskResult(body, p.run, g, count)
		if err != nil {
			p.issue(key, invalid)
			continue
		}
		r := newRow(map[string]any{"run_id": p.run, "result_key": rel, "generation": g, "redrive_count": count,
			"outcome": result.Outcome, "classification": result.Classification, "fixture": result.Fixture,
			"events": result.Measurements.Events})
		r.text("failure_phase", result.FailurePhase)
		r.text("marker", result.Marker)
		r.text("history_run_id", result.HistoryRunID)
		fact(r, "finalized_at", result.FinalizedAt, "")
		if result.GitHubReviewID != 0 {
			if result.Fixture {
				r.set("fixture_review_id", result.GitHubReviewID)
				r.text("fixture_review_url", result.GitHubReviewURL)
				r.text("fixture_publisher_login", result.PublisherLogin)
			} else {
				r.set("github_review_id", result.GitHubReviewID)
				r.text("github_review_url", result.GitHubReviewURL)
				r.text("publisher_login", result.PublisherLogin)
			}
		}
		fact(r, "source_findings", result.SourceFindings, "")
		fact(r, "inline_comments", result.InlineComments, "")
		fact(r, "fidelity_warnings", result.FidelityWarnings, "")
		if result.Resources != nil {
			r.set("resources", result.Resources)
		}
		if task := result.Measurements.Task; task != nil {
			if attempt, known := tasks[task.TaskARN]; known && attempt != id {
				p.issue(key, mismatch)
				continue
			}
			if legacyTasks[task.TaskARN] {
				p.issue(key, ambiguous)
				continue
			}
			r.set("task", task)
		}
		p.sourceFor(r, key)
		p.add("publish_results", r)
		resultGenerations[g] = true
	}
	// A valid result establishes the layout for this generation. Only legacy
	// timing without a history match makes absence inconclusive across the run.
	if !unattributedLegacy {
		for id, launch := range launches {
			if launch.terminal.Type == "TaskSucceeded" && resultGenerations[id.generation] && !legacyGenerations[id.generation] {
				p.issue(publish.TaskResultKey(p.run, id.generation, id.redrive), missing)
			}
		}
	}
}

func (p *projection) readLegacyPublish(trace *legacyPublishTrace, key, name string) {
	sequence, err := strconv.Atoi(strings.TrimSuffix(name, ".json"))
	if name != "task.json" && (err != nil || sequence < 1 || !strings.HasSuffix(name, ".json")) {
		p.issue(key, invalid)
		return
	}
	body, reason := p.readPublishRecord(key)
	if reason != "" {
		p.issue(key, reason)
		return
	}
	if name == "task.json" {
		var task telemetry.TaskTiming
		if manifests.DecodeJSON(body, &task) != nil || task.Version != "task-timing.v1" || logctx.ECSTaskARN(task.TaskARN) == "" {
			p.issue(key, invalid)
			return
		}
		trace.task = &task
	} else {
		var event telemetry.Event
		if manifests.DecodeJSON(body, &event) != nil || event.Version != "stage-timing.v1" ||
			event.RunID != p.run || event.Stage != "finalize" || event.Time.IsZero() ||
			(event.Phase != "started" && event.Phase != "completed") {
			p.issue(key, invalid)
			return
		}
		trace.events = append(trace.events, event)
	}
	trace.keys = append(trace.keys, key)
}

func (p *projection) readPublishRecord(key string) ([]byte, string) {
	body, reason := p.read(key, artifacts.MaxManifestBytes)
	if reason == "" && !recordWithNames(body, func(name string) bool {
		// ECS startup measurements retain the metadata endpoint's field names.
		switch name {
		case "TaskARN", "Family", "Revision", "PullStartedAt", "PullStoppedAt", "Containers",
			"Image", "ImageID", "KnownStatus", "ExitCode", "CreatedAt", "StartedAt", "FinishedAt":
			return true
		}
		return plainName.MatchString(name)
	}) {
		reason = invalid
	}
	return body, reason
}
