package reviewindex

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"

	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
)

func publishSource(rel string) bool {
	return strings.HasPrefix(rel, "publish/")
}

type publishAttempt struct {
	generation int64
	redrive    int32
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

	for _, key := range keys {
		rel := strings.TrimPrefix(key, p.prefix)
		if !publishSource(rel) {
			continue
		}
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
			r.set("task", task)
		}
		p.sourceFor(r, key)
		p.add("publish_results", r)
	}
	for id, launch := range launches {
		if launch.terminal.Type == "TaskSucceeded" {
			p.issue(publish.TaskResultKey(p.run, id.generation, id.redrive), missing)
		}
	}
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
