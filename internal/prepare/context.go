package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func writeContext(ctx context.Context, deps Deps, hub githubCLI, req Request, resolved *resolvedPR, checkout, contextDir string, observed time.Time) error {
	if err := writeEnvelope(filepath.Join(contextDir, "repository.json"), observed, true, resolved.RepoJSON, ""); err != nil {
		return err
	}
	if err := writeEnvelope(filepath.Join(contextDir, "pull-request.json"), observed, true, resolved.PullJSON, ""); err != nil {
		return err
	}
	if err := writeCountedCollection(ctx, hub, filepath.Join(contextDir, "commits.json"), observed, fmt.Sprintf("repos/%s/%s/pulls/%d/commits?per_page=100", req.Owner, req.Name, req.PullNumber), resolved.CommitCount); err != nil {
		return err
	}
	if err := writeCoreCollection(ctx, hub, filepath.Join(contextDir, "reviews.json"), observed, fmt.Sprintf("repos/%s/%s/pulls/%d/reviews?per_page=100", req.Owner, req.Name, req.PullNumber), true); err != nil {
		return err
	}
	if err := writeCoreCollection(ctx, hub, filepath.Join(contextDir, "review-comments.json"), observed, fmt.Sprintf("repos/%s/%s/pulls/%d/comments?per_page=100", req.Owner, req.Name, req.PullNumber), true); err != nil {
		return err
	}
	if err := writeCoreCollection(ctx, hub, filepath.Join(contextDir, "conversation.json"), observed, fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=100", req.Owner, req.Name, req.PullNumber), true); err != nil {
		return err
	}
	if err := writeCoreCollection(ctx, hub, filepath.Join(contextDir, "timeline.json"), observed, fmt.Sprintf("repos/%s/%s/issues/%d/timeline?per_page=100", req.Owner, req.Name, req.PullNumber), true); err != nil {
		return err
	}
	checkRuns, err := writeChecks(ctx, hub, filepath.Join(contextDir, "checks.json"), observed, req.Owner, req.Name, resolved.HeadCommit)
	if err != nil {
		return err
	}
	if err := writeStatuses(ctx, hub, filepath.Join(contextDir, "statuses.json"), observed, req.Owner, req.Name, resolved.HeadCommit); err != nil {
		return err
	}
	if err := writeChangedFiles(ctx, deps, checkout, resolved, filepath.Join(contextDir, "changed-files.json"), observed); err != nil {
		return err
	}
	if err := writeReviewThreads(ctx, hub, filepath.Join(contextDir, "review-threads.json"), observed, req.Owner, req.Name, req.PullNumber); err != nil {
		return err
	}
	if err := writeCheckAnnotations(ctx, hub, filepath.Join(contextDir, "check-annotations.json"), observed, req.Owner, req.Name, resolved.HeadCommit, checkRuns); err != nil {
		return err
	}
	if err := writeLinkedIssues(ctx, hub, filepath.Join(contextDir, "linked-issues.json"), observed, req.Owner, req.Name, req.PullNumber, resolved.PullJSON); err != nil {
		return err
	}
	return writeREADME(contextDir, req, resolved, observed)
}

func writeDiff(ctx context.Context, deps Deps, checkout, mergeBase, head, dest string) error {
	out, err := deps.git(ctx, checkout, "diff", "--binary", "--find-renames", "--full-index", "--no-color", "--no-ext-diff", "--end-of-options", mergeBase, head)
	if err != nil {
		return fmt.Errorf("mechanical diff could not be produced")
	}
	if !strings.HasSuffix(out, "\n") && out != "" {
		out += "\n"
	}
	if err := os.WriteFile(dest, []byte(out), 0o600); err != nil {
		return fmt.Errorf("mechanical diff could not be written")
	}
	return nil
}

func writeChangedFiles(ctx context.Context, deps Deps, checkout string, resolved *resolvedPR, dest string, observed time.Time) error {
	raw, err := deps.Run(ctx, "git", []string{"diff", "--name-status", "--find-renames", "-z", "--end-of-options", resolved.MergeBase, resolved.HeadCommit}, RunOpts{Dir: checkout, Env: gitEnv()})
	if err != nil {
		return fmt.Errorf("changed files could not be produced from the verified checkout")
	}
	numstat, err := deps.Run(ctx, "git", []string{"diff", "--numstat", "--find-renames", "-z", "--end-of-options", resolved.MergeBase, resolved.HeadCommit}, RunOpts{Dir: checkout, Env: gitEnv()})
	if err != nil {
		return fmt.Errorf("changed files could not be produced from the verified checkout")
	}
	files := parseNameStatus(raw)
	binaries := parseBinaryNumstat(numstat)
	for i := range files {
		if binaries[files[i].Path] || binaries[files[i].PreviousPath] {
			files[i].Binary = true
		}
	}
	body := map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   true,
		"complete":    true,
		"source":      "verified-checkout",
		"merge_base":  resolved.MergeBase,
		"head":        resolved.HeadCommit,
		"item_count":  len(files),
		"items":       files,
	}
	return writeJSON(dest, body)
}

type changedFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Status       string `json:"status"`
	Binary       bool   `json:"binary"`
}

func parseNameStatus(raw []byte) []changedFile {
	parts := bytes.Split(bytes.TrimRight(raw, "\x00"), []byte{0})
	var files []changedFile
	for i := 0; i < len(parts); {
		token := string(parts[i])
		if token == "" {
			i++
			continue
		}
		status := token
		switch {
		case strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C"):
			if i+2 >= len(parts) {
				return files
			}
			kind := "renamed"
			if strings.HasPrefix(status, "C") {
				kind = "copied"
			}
			files = append(files, changedFile{PreviousPath: string(parts[i+1]), Path: string(parts[i+2]), Status: kind})
			i += 3
		default:
			if i+1 >= len(parts) {
				return files
			}
			files = append(files, changedFile{Path: string(parts[i+1]), Status: nameStatus(status)})
			i += 2
		}
	}
	return files
}

func nameStatus(code string) string {
	switch {
	case strings.HasPrefix(code, "A"):
		return "added"
	case strings.HasPrefix(code, "M"):
		return "modified"
	case strings.HasPrefix(code, "D"):
		return "deleted"
	case strings.HasPrefix(code, "T"):
		return "typechange"
	default:
		return strings.ToLower(code)
	}
}

func parseBinaryNumstat(raw []byte) map[string]bool {
	out := map[string]bool{}
	parts := bytes.Split(bytes.TrimRight(raw, "\x00"), []byte{0})
	for i := 0; i < len(parts); i++ {
		line := string(parts[i])
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) < 3 {
			continue
		}
		binary := fields[0] == "-" && fields[1] == "-"
		if fields[2] != "" {
			if binary {
				out[fields[2]] = true
			}
			continue
		}
		if i+2 >= len(parts) {
			continue
		}
		if binary {
			out[string(parts[i+1])] = true
			out[string(parts[i+2])] = true
		}
		i += 2
	}
	return out
}

func writeCoreCollection(ctx context.Context, hub githubCLI, dest string, observed time.Time, path string, required bool) error {
	status, body, err := hub.slurp(ctx, path)
	if err != nil {
		if !required && (status == 403 || status == 404) {
			return writeUnavailable(dest, observed, statusReason(status, path))
		}
		if required && (status == 401 || status == 403) {
			return fmt.Errorf("GitHub authentication is required: %w", err)
		}
		if required && status == 404 {
			return fmt.Errorf("GitHub collection for %s was unavailable: %w", safeAPIPath(path), err)
		}
		return err
	}
	items, err := collectionItems(body)
	if err != nil {
		return githubcli.InvalidResponse("GET/paginate", path, body, "GitHub collection was not a complete JSON document")
	}
	return writeCollection(dest, observed, items)
}

func writeCountedCollection(ctx context.Context, hub githubCLI, dest string, observed time.Time, path string, expected int) error {
	status, body, err := hub.slurp(ctx, path)
	if err != nil {
		if status == 401 || status == 403 {
			return fmt.Errorf("GitHub authentication is required: %w", err)
		}
		return err
	}
	items, err := collectionItems(body)
	if err != nil {
		return githubcli.InvalidResponse("GET/paginate", path, body, "GitHub collection was not a complete JSON document")
	}
	if len(items) != expected {
		return githubcli.InvalidResponse("GET/paginate", path, body, "GitHub collection was truncated")
	}
	return writeCollection(dest, observed, items)
}

func writeChecks(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name, head string) ([]json.RawMessage, error) {
	path := fmt.Sprintf("repos/%s/%s/commits/%s/check-runs?filter=all&per_page=100", owner, name, head)
	status, body, err := hub.slurp(ctx, path)
	if err != nil {
		if status == 401 || status == 403 {
			return nil, fmt.Errorf("GitHub authentication is required: %w", err)
		}
		return nil, fmt.Errorf("GitHub check runs were unavailable: %w", err)
	}
	pages, err := githubcli.FlattenSlurp(body)
	if err != nil {
		return nil, githubcli.InvalidResponse("GET/paginate", path, body, "GitHub check runs were not a complete JSON document")
	}
	var runs []json.RawMessage
	total := 0
	for _, page := range pages {
		var obj struct {
			TotalCount int               `json:"total_count"`
			CheckRuns  []json.RawMessage `json:"check_runs"`
		}
		if err := json.Unmarshal(page, &obj); err != nil {
			return nil, githubcli.InvalidResponse("GET/paginate", path, body, "GitHub check runs were not a complete JSON document")
		}
		if obj.TotalCount > total {
			total = obj.TotalCount
		}
		runs = append(runs, obj.CheckRuns...)
	}
	if total != len(runs) || len(runs) >= 1000 {
		return nil, githubcli.InvalidResponse("GET/paginate", path, body, "GitHub check runs were truncated")
	}
	if err := writeCollection(dest, observed, runs); err != nil {
		return nil, err
	}
	return runs, nil
}

func writeStatuses(ctx context.Context, hub githubCLI, dest string, observed time.Time, owner, name, head string) error {
	path := fmt.Sprintf("repos/%s/%s/commits/%s/status", owner, name, head)
	status, combined, err := hub.get(ctx, path)
	if err != nil {
		if status == 401 || status == 403 {
			return fmt.Errorf("GitHub GET %s returned HTTP %d; verify token validity, repository access, Commit statuses read permission, and API rate limits: %w", safeAPIPath(path), status, err)
		}
		return fmt.Errorf("GitHub commit statuses were unavailable: %w", err)
	}
	path = fmt.Sprintf("repos/%s/%s/commits/%s/statuses?per_page=100", owner, name, head)
	listStatus, listBody, err := hub.slurp(ctx, path)
	if err != nil {
		if listStatus == 401 || listStatus == 403 {
			return fmt.Errorf("GitHub GET %s returned HTTP %d; verify token validity, repository access, Commit statuses read permission, and API rate limits: %w", safeAPIPath(path), listStatus, err)
		}
		return fmt.Errorf("GitHub commit statuses were unavailable: %w", err)
	}
	items, err := collectionItems(listBody)
	if err != nil {
		return githubcli.InvalidResponse("GET/paginate", path, listBody, "GitHub commit statuses were not a complete JSON document")
	}
	body := map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   true,
		"complete":    true,
		"item_count":  len(items),
		"combined":    json.RawMessage(combined),
		"items":       rawArray(items),
	}
	return writeJSON(dest, body)
}

func writeEnvelope(path string, observed time.Time, available bool, resource json.RawMessage, reason string) error {
	body := map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   available,
	}
	if available {
		body["resource"] = resource
	} else {
		body["reason"] = reason
	}
	return writeJSON(path, body)
}

func writeCollection(path string, observed time.Time, items []json.RawMessage) error {
	return writeCollectionStatus(path, observed, items, nil, true)
}

func writeCollectionStatus(path string, observed time.Time, items, unavailable []json.RawMessage, complete bool) error {
	if len(unavailable) > 0 {
		complete = false
	}
	body := map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   true,
		"complete":    complete,
		"item_count":  len(items),
		"items":       rawArray(items),
	}
	if len(unavailable) > 0 {
		body["unavailable"] = rawArray(unavailable)
	}
	return writeJSON(path, body)
}

func writeUnavailable(path string, observed time.Time, reason string) error {
	body := map[string]any{
		"observed_at": observed.UTC().Format(time.RFC3339),
		"available":   false,
		"complete":    false,
		"reason":      reason,
	}
	return writeJSON(path, body)
}

func rawArray(items []json.RawMessage) json.RawMessage {
	if items == nil {
		items = []json.RawMessage{}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return json.RawMessage("[]")
	}
	return raw
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("context file could not be encoded")
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("context file could not be written")
	}
	return nil
}

func statusReason(status int, path string) string {
	switch status {
	case 403:
		return "GitHub returned 403 for a permission-sensitive resource"
	case 404:
		return "GitHub returned 404 for " + safeAPIPath(path)
	default:
		return "GitHub resource was unavailable"
	}
}

func writeREADME(contextDir string, req Request, resolved *resolvedPR, observed time.Time) error {
	files := []string{
		"README.md",
		"repository.json",
		"pull-request.json",
		"commits.json",
		"changed-files.json",
		"reviews.json",
		"review-comments.json",
		"review-threads.json",
		"conversation.json",
		"timeline.json",
		"checks.json",
		"check-annotations.json",
		"statuses.json",
		"linked-issues.json",
	}
	sort.Strings(files[1:])
	var b strings.Builder
	b.WriteString("# Review input\n\n")
	fmt.Fprintf(&b, "This directory is the agent-readable GitHub context for `%s/%s#%d`.\n\n", req.Owner, req.Name, req.PullNumber)
	fmt.Fprintf(&b, "- Observed at: %s\n", observed.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- Base commit: `%s`\n", resolved.BaseCommit)
	if r := req.ReviewRange; r != nil {
		fmt.Fprintf(&b, "- Review: %s, `%s...%s` (%s)\n", r.Scope, r.BaseCommit, resolved.HeadCommit, r.Reason)
	}
	if req.ReviewRange != nil && req.ReviewRange.Scope == "incremental" {
		b.WriteString("\nIncremental ranges cover only changes since the last successful review. Earlier findings are not reassessed or resolved by a clean incremental review. The full PR diff and surrounding repository context remain available.\n")
	}
	fmt.Fprintf(&b, "- Head commit: `%s`\n", resolved.HeadCommit)
	fmt.Fprintf(&b, "- Merge-base commit: `%s`\n\n", resolved.MergeBase)
	b.WriteString("The reviewed code is pinned to those exact commits. The GitHub files below were fetched in separate calls and are **not** an atomic snapshot with the checkout. Every time-sensitive file records `observed_at`.\n\n")
	b.WriteString("The mechanical diff is `/input/diff.patch` (or `../diff.patch` next to this directory). Changed-file, rename, and binary information comes from the verified checkout, not from the GitHub files API.\n\n")
	b.WriteString("Start with this README, the diff, and `pull-request.json`. Use the other files as source material. Do not publish a review and do not reproduce credentials.\n\n")
	b.WriteString("## Files\n\n")
	for _, name := range files {
		fmt.Fprintf(&b, "- `%s`\n", name)
	}
	return os.WriteFile(filepath.Join(contextDir, "README.md"), []byte(b.String()), 0o600)
}
