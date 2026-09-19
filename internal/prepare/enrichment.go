package prepare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const graphqlPageBudget = 50

func writeReviewThreads(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name string, number int) error {
	query := `query($owner:String!, $name:String!, $number:Int!, $cursor:String) {
  repository(owner:$owner, name:$name) {
    pullRequest(number:$number) {
      reviewThreads(first:100, after:$cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          isResolved
          isOutdated
          isCollapsed
          path
          comments(first:100) {
            pageInfo { hasNextPage }
            nodes {
              databaseId
              body
              createdAt
              updatedAt
              diffHunk
              originalPosition
              position
              outdated
              url
              author { login }
            }
          }
        }
      }
    }
  }
}`
	var nodes []json.RawMessage
	var cursor *string
	for page := 0; page < graphqlPageBudget; page++ {
		vars := map[string]any{"owner": owner, "name": name, "number": number}
		if cursor != nil {
			vars["cursor"] = *cursor
		}
		data, err := hub.graphql(ctx, query, vars)
		if err != nil {
			if _, ok := err.(errUnavailable); ok {
				return writeUnavailable(dest, observed, err.Error())
			}
			return fmt.Errorf("GitHub review threads were unavailable: %w", err)
		}
		var parsed struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						PageInfo pageInfo          `json:"pageInfo"`
						Nodes    []json.RawMessage `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			return fmt.Errorf("GitHub review threads were not valid JSON")
		}
		for _, node := range parsed.Repository.PullRequest.ReviewThreads.Nodes {
			var thread struct {
				Comments struct {
					PageInfo pageInfo `json:"pageInfo"`
				} `json:"comments"`
			}
			if json.Unmarshal(node, &thread) == nil && thread.Comments.PageInfo.HasNextPage {
				return fmt.Errorf("GitHub review threads were truncated")
			}
			nodes = append(nodes, node)
		}
		if !parsed.Repository.PullRequest.ReviewThreads.PageInfo.HasNextPage {
			return writeCollection(dest, observed, nodes)
		}
		next := parsed.Repository.PullRequest.ReviewThreads.PageInfo.EndCursor
		if next == "" {
			return fmt.Errorf("GitHub review threads were truncated")
		}
		cursor = &next
	}
	return fmt.Errorf("GitHub review threads were truncated")
}

type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

func writeCheckAnnotations(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name string, checkRuns []json.RawMessage) error {
	var annotations []json.RawMessage
	var unavailable []json.RawMessage
	for _, raw := range checkRuns {
		var run struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(raw, &run); err != nil || run.ID < 1 {
			return fmt.Errorf("GitHub check annotations were not valid JSON")
		}
		annStatus, annBody, annErr := hub.slurp(ctx, fmt.Sprintf("repos/%s/%s/check-runs/%d/annotations?per_page=100", owner, name, run.ID))
		if annErr != nil {
			if annStatus == 403 || annStatus == 404 {
				record, err := json.Marshal(map[string]any{
					"check_run_id": run.ID,
					"available":    false,
					"complete":     false,
					"reason":       statusReason(annStatus, "check-run annotations"),
				})
				if err != nil {
					return err
				}
				unavailable = append(unavailable, record)
				continue
			}
			return fmt.Errorf("GitHub check annotations were unavailable: %w", annErr)
		}
		items, err := collectionItems(annBody)
		if err != nil {
			return err
		}
		annotations = append(annotations, items...)
	}
	return writeCollectionStatus(dest, observed, annotations, unavailable, len(unavailable) == 0)
}

func writeMergeRequirements(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name, branch string) error {
	if branch == "" {
		return writeUnavailable(dest, observed, "pull request base branch was unavailable")
	}
	status, protection, err := hub.get(ctx, fmt.Sprintf("repos/%s/%s/branches/%s/protection", owner, name, url.PathEscape(branch)))
	if err != nil && status != 403 && status != 404 {
		return fmt.Errorf("GitHub branch protection was unavailable: %w", err)
	}
	rulesStatus, rules, rulesErr := hub.slurp(ctx, fmt.Sprintf("repos/%s/%s/rulesets?per_page=100", owner, name))
	if rulesErr != nil && rulesStatus != 403 && rulesStatus != 404 {
		return fmt.Errorf("GitHub repository rulesets were unavailable: %w", rulesErr)
	}

	branchSource := map[string]any{"available": false, "complete": false}
	if err == nil && status == 200 {
		branchSource["available"] = true
		branchSource["complete"] = true
		branchSource["resource"] = json.RawMessage(protection)
	} else if status == 404 {
		branchSource["complete"] = true
		branchSource["reason"] = "branch protection is not configured"
	} else {
		branchSource["reason"] = statusReason(status, "branch protection")
	}

	rulesSource := map[string]any{"available": false, "complete": false}
	if rulesErr == nil && rulesStatus == 200 {
		summaries, flattenErr := collectionItems(rules)
		if flattenErr != nil {
			return flattenErr
		}
		items := make([]json.RawMessage, 0, len(summaries))
		var unavailable []json.RawMessage
		complete := true
		for _, summary := range summaries {
			var identity struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(summary, &identity); err != nil || identity.ID < 1 {
				return fmt.Errorf("GitHub repository rulesets were not valid JSON")
			}
			detailStatus, detail, detailErr := hub.get(ctx, fmt.Sprintf("repos/%s/%s/rulesets/%d", owner, name, identity.ID))
			if detailErr != nil {
				if detailStatus != 403 && detailStatus != 404 {
					return fmt.Errorf("GitHub repository ruleset %d was unavailable: %w", identity.ID, detailErr)
				}
				complete = false
				record, marshalErr := json.Marshal(map[string]any{
					"ruleset_id": identity.ID,
					"available":  false,
					"complete":   false,
					"reason":     statusReason(detailStatus, "repository ruleset"),
				})
				if marshalErr != nil {
					return marshalErr
				}
				unavailable = append(unavailable, record)
				continue
			}
			items = append(items, json.RawMessage(detail))
		}
		rulesSource["available"] = true
		rulesSource["complete"] = complete
		rulesSource["items"] = rawArray(items)
		if len(unavailable) > 0 {
			rulesSource["unavailable"] = rawArray(unavailable)
		}
	} else {
		rulesSource["reason"] = statusReason(rulesStatus, "repository rulesets")
	}

	branchComplete, _ := branchSource["complete"].(bool)
	rulesComplete, _ := rulesSource["complete"].(bool)
	branchAvailable, _ := branchSource["available"].(bool)
	rulesAvailable, _ := rulesSource["available"].(bool)
	return writeJSON(dest, map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   branchAvailable || rulesAvailable,
		"complete":    branchComplete && rulesComplete,
		"sources": map[string]any{
			"branch_protection":   branchSource,
			"repository_rulesets": rulesSource,
		},
	})
}

func writeLinkedIssues(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name string, number int, pullJSON json.RawMessage) error {
	refs, err := closingIssueRefs(ctx, hub, owner, name, number)
	if err != nil {
		if _, ok := err.(errUnavailable); ok {
			return writeUnavailable(dest, observed, err.Error())
		}
		return err
	}
	seen := map[string]struct{}{}
	var issues []json.RawMessage
	var unavailable []json.RawMessage
	complete := true
	add := func(issueOwner, issueName string, issueNumber int) error {
		// PR-authored text and GitHub link metadata are untrusted. Hydrating a
		// cross-repository reference with the host credential could disclose a
		// private repository to the provider, so this increment only follows
		// issues in the repository already authorized for review.
		if !strings.EqualFold(issueOwner, owner) || !strings.EqualFold(issueName, name) {
			return nil
		}
		key := fmt.Sprintf("%s/%s#%d", issueOwner, issueName, issueNumber)
		if _, ok := seen[key]; ok {
			return nil
		}
		seen[key] = struct{}{}
		status, issueBody, err := hub.get(ctx, fmt.Sprintf("repos/%s/%s/issues/%d", issueOwner, issueName, issueNumber))
		if err != nil {
			if status == 403 || status == 404 {
				record, marshalErr := json.Marshal(map[string]any{
					"repository": issueOwner + "/" + issueName,
					"number":     issueNumber,
					"available":  false,
					"complete":   false,
					"reason":     statusReason(status, "linked issue"),
				})
				if marshalErr != nil {
					return marshalErr
				}
				unavailable = append(unavailable, record)
				return nil
			}
			return fmt.Errorf("GitHub linked issues were unavailable: %w", err)
		}
		commentStatus, commentsBody, commentErr := hub.slurp(ctx, fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=100", issueOwner, issueName, issueNumber))
		comments := json.RawMessage("[]")
		issueComplete := true
		if commentErr != nil {
			if commentStatus != 403 && commentStatus != 404 {
				return fmt.Errorf("GitHub linked issues were unavailable: %w", commentErr)
			}
			issueComplete = false
			complete = false
		} else {
			items, err := collectionItems(commentsBody)
			if err != nil {
				return err
			}
			comments = rawArray(items)
		}
		entry, err := json.Marshal(map[string]any{
			"repository": issueOwner + "/" + issueName,
			"number":     issueNumber,
			"available":  true,
			"issue":      json.RawMessage(issueBody),
			"comments":   comments,
			"complete":   issueComplete,
		})
		if err != nil {
			return err
		}
		issues = append(issues, entry)
		return nil
	}
	for _, ref := range refs {
		if err := add(ref.owner, ref.name, ref.number); err != nil {
			return err
		}
	}
	for _, ref := range issueRefsFromPull(owner, name, pullJSON) {
		if err := add(ref.owner, ref.name, ref.number); err != nil {
			return err
		}
	}
	return writeCollectionStatus(dest, observed, issues, unavailable, complete)
}

type issueRef struct {
	owner  string
	name   string
	number int
}

func closingIssueRefs(ctx context.Context, hub githubCLI, owner, name string, number int) ([]issueRef, error) {
	query := `query($owner:String!, $name:String!, $number:Int!, $cursor:String) {
  repository(owner:$owner, name:$name) {
    pullRequest(number:$number) {
      closingIssuesReferences(first:100, after:$cursor) {
        pageInfo { hasNextPage endCursor }
        nodes { number repository { owner { login } name } }
      }
    }
  }
}`
	var refs []issueRef
	var cursor *string
	for page := 0; page < graphqlPageBudget; page++ {
		vars := map[string]any{"owner": owner, "name": name, "number": number}
		if cursor != nil {
			vars["cursor"] = *cursor
		}
		data, err := hub.graphql(ctx, query, vars)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Repository struct {
				PullRequest struct {
					ClosingIssuesReferences struct {
						PageInfo pageInfo `json:"pageInfo"`
						Nodes    []struct {
							Number     int `json:"number"`
							Repository struct {
								Owner struct {
									Login string `json:"login"`
								} `json:"owner"`
								Name string `json:"name"`
							} `json:"repository"`
						} `json:"nodes"`
					} `json:"closingIssuesReferences"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			return nil, fmt.Errorf("GitHub linked issues were not valid JSON")
		}
		for _, node := range parsed.Repository.PullRequest.ClosingIssuesReferences.Nodes {
			if node.Number > 0 && node.Repository.Owner.Login != "" && node.Repository.Name != "" {
				refs = append(refs, issueRef{owner: node.Repository.Owner.Login, name: node.Repository.Name, number: node.Number})
			}
		}
		if !parsed.Repository.PullRequest.ClosingIssuesReferences.PageInfo.HasNextPage {
			return refs, nil
		}
		next := parsed.Repository.PullRequest.ClosingIssuesReferences.PageInfo.EndCursor
		if next == "" {
			return nil, fmt.Errorf("GitHub linked issues were truncated")
		}
		cursor = &next
	}
	return nil, fmt.Errorf("GitHub linked issues were truncated")
}

var issueURL = regexp.MustCompile(`https://github\.com/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)/issues/([0-9]+)`)
var issueHash = regexp.MustCompile(`(?:^|\s)#([0-9]+)\b`)

func issueRefsFromPull(owner, name string, pullJSON json.RawMessage) []issueRef {
	var pull map[string]any
	if json.Unmarshal(pullJSON, &pull) != nil {
		return nil
	}
	body := jsonString(pull["body"])
	var refs []issueRef
	for _, match := range issueURL.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(match[3])
		if n > 0 {
			refs = append(refs, issueRef{owner: match[1], name: match[2], number: n})
		}
	}
	for _, match := range issueHash.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(match[1])
		if n > 0 {
			refs = append(refs, issueRef{owner: owner, name: name, number: n})
		}
	}
	return refs
}
