#!/bin/sh
# Audited PR24 passages, submitted through the real local CLI.
set -eu
reviewer findings add --kind 'context' --reason 'Review introduction, scope, positive checks, and summary context; no distinct new issue is raised.' <<'MAR_ORIGINAL_PASSAGE'
I'll start by reading the pull-request context and inspecting the specified git range, without changing files or publishing a review.I'll load the PR metadata, existing reviews, and the mechanical diff next so the review stays grounded in that range.I'll inspect the follow-up commit and the remaining open review threads, then read the current code around those issues.I’ll read the remaining high-risk files and verify whether the follow-up commit actually closed the earlier findings.I have enough to review the range independently: the follow-up commit closed several earlier comments, but several reliability and safety issues are still present at `d381d88`. Checking one last location contract so the remaining findings stay precise.**Changes requested.** The follow-up commit (`d381d88`) does fix subprocess cause unwrapping, measured `queue_ms: 0`, overlapping start-anchor rejection, stream-gap cap attribution, `StartedAt` placement, GitHub finalizer phase, and diagnostics traversal/index-version gaps. The rest of the hardening still has correctness, safety, and diagnostic regressions that should be fixed before merge.

This review covers `1cb2805fb0bbb7df1a75abae20741ef093329e83...d381d880748e427fcbb876f3f314b2ae5c8bada1` (PR 24). It is not published.

## What landed well

Extraction v2 is the right contract: the host slices retained source bytes, overlapping anchors are rejected, and original finding wording is not rewritten. Error envelopes now carry allowlisted GitHub/S3 metadata, classified failures survive secondary capture errors, and `status.json` is written even when evidence config fails. Those are real improvements over the PR 23 incident.

The remaining issues are in the new async evidence path, redaction fail-closed behavior, and diagnostics that still report success when evidence is incomplete.

## Findings

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive high-severity finding about a panic caused by closing the upload channel while late writers may still send.' --path 'internal/reviewer/evidence.go' --line 777 <<'MAR_ORIGINAL_PASSAGE'
### 1. `finish()` can panic on a closed upload channel after `WaitDelay`

**Severity: high** — `internal/reviewer/evidence.go:777` and `internal/reviewer/process.go:175`

`put` now sends on `c.uploads` instead of writing under the mutex. `finish()` unlocks, then `close(c.uploads)`:

```776:778:internal/reviewer/evidence.go
	c.mu.Unlock()
	close(c.uploads)
	drain := time.AfterFunc(30*time.Second, c.uploadCancel)
```

`NativeRunner` sets `WaitDelay = 4s` and treats `exec.ErrWaitDelay` with exit 0 as success. In that path, `os/exec` copy goroutines can still be in `Write` → `flush` → `commit` → `put` after `Wait` returns. A later send at `evidence.go:698` is `panic: send on closed channel`, which kills the reviewer task instead of recording a timeout or incomplete capture.

Before this PR, `put` wrote synchronously under the mutex, so the same late write could not panic.

Fix: stop sending once finish has begun. Set a closed/finishing flag under `c.mu` (or make `put` no-op with an explicit gap) before unlocking, and only close `c.uploads` after no writer can still call `put`. Add a regression that writes after `finish` starts, including an `ErrWaitDelay` process.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive high-severity finding that JSON redaction fails open for non-string credential values.' --path 'internal/reviewer/evidence.go' --line 396 <<'MAR_ORIGINAL_PASSAGE'
### 2. JSON redaction now fails open for non-string credential shapes

**Severity: high** — `internal/reviewer/evidence.go:396-404`

Previously, an unchanged JSON parse still fell through to `redactEvidenceText`. Now a complete JSON document returns the raw bytes:

```396:406:internal/reviewer/evidence.go
	if decoder.Decode(&parsed) == nil && decoder.Decode(new(any)) == io.EOF {
		changed := redactJSONValue(&parsed, secrets)
		if changed {
			safe, err := json.Marshal(parsed)
			if err == nil {
				return append(safe, '\n'), true
			}
		}
		return append([]byte(nil), raw...), false
	}
	return redactEvidenceText(raw, secrets)
```

`redactJSONValue` only redacts `access_token` / `client_secret` / similar keys when the value is a non-empty string. These no longer change, so `SafeDiagnostic` now accepts them:

- `{"access_token": 1234567890}`
- `{"client_secret":{"value":"..."}}`

The old text regex was the fail-closed path for those shapes. `stage.MirrorEvidence` uses `SafeDiagnostic` at the container→host handoff, so this is a real leak path, not just a weaker diagnostic mask.

Keep the JSON-key walk, then still run `redactEvidenceText` (or fail closed) when the structured pass makes no change. Add those two fixtures to the redaction tests.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive medium-severity finding that parsed HTTP status overwrites the output-limit transport classification.' --path 'internal/githubcli/failure.go' --line 120 <<'MAR_ORIGINAL_PASSAGE'
### 3. Capture-limit transport is overwritten to `http`

**Severity: medium** — `internal/githubcli/failure.go:120-138`

Overflow is classified as `output_limit`, then any parsed HTTP status replaces it:

```120:138:internal/githubcli/failure.go
		case ce.StdoutOverflow || ce.StderrOverflow:
			e.Transport = "output_limit"
		// ...
	}
	if status >= 100 {
		e.Transport = "http"
	}
```

`gh api --include` puts `HTTP/2.0 200` at the start of stdout. A 32 MiB truncation therefore reports `http_status=200 transport=http` with no truncation signal. That is the opposite of this PR’s diagnostic goal.

Do not overwrite `output_limit` (or `dns` / `tls` / `timeout`) just because a status line was parsed from a truncated buffer. Cover truncated `--include` output in `failure_test.go`.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive medium-severity finding that expected S3 precondition failures are logged as errors.' --path 'internal/artifacts/s3.go' --line 87 <<'MAR_ORIGINAL_PASSAGE'
### 4. Expected S3 precondition failures are logged as errors

**Severity: medium** — `internal/artifacts/s3.go:87-98` and `internal/artifacts/diagnostics.go:56`

`storageFailure()` always `log.Print`s, and `PutImmutable` calls it before mapping 412 / `ConditionalRequestConflict` to `ErrAlreadyExists` / `ErrConditionalConflict`. Duplicate-head claims are normal control flow (`cloudstage/headclaim.go`, `prepare.go`). Every re-run of an already-reviewed commit now logs `S3 PutObject runs/<id>/head.json failed: code=PreconditionFailed http_status=412`.

Build the diagnostic without logging, and log only on the path that returns it.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive medium-severity finding that symbol-quote matching incorrectly treats pointer and decrement lines as comments.' --path 'internal/normalize/location.go' --line 149 <<'MAR_ORIGINAL_PASSAGE'
### 5. Symbol-quote matching treats pointer and decrement lines as comments

**Severity: medium** — `internal/normalize/location.go:149-152`

Exact full-line quotes still match. The function-name heuristic now rejects any trimmed line starting with `*`, `--`, or `#`:

```149:152:internal/normalize/location.go
	for _, prefix := range []string{"//", "#", "--", "/*", "*"} {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return false
		}
	}
```

That also drops ordinary code such as `*out = withFailureDetail(...)` and `--counter;`. If that is the only postable occurrence of the quoted symbol, the finding is demoted to a general comment.

Keep `//`, `/*`, and `#`. Treat `*` / `--` as comments only when the rest of the line looks like a comment (`* foo` without an identifier immediately after `*`, or SQL `-- ` with a space), not as a blanket prefix.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'finding' --reason 'Substantive medium-severity finding that offline diagnostics omit validation of execution_evidence references.' --path 'scripts/review-diagnostics.mjs' --line 61 <<'MAR_ORIGINAL_PASSAGE'
### 6. Offline diagnostics never validate `execution_evidence` references

**Severity: medium** — `scripts/review-diagnostics.mjs:61-63`

Manifest object refs are checked for `native_output`, `call_log`, and similar keys. `execution_evidence` is not:

```61:63:scripts/review-diagnostics.mjs
          for(const key of ['native_output','normalized_output','call_log','model_input','instruction','output_schema']) {
            const ref=obj[key]; if(ref) checked(join(dirname(file),ref.path),ref.size_bytes,ref.sha256);
          }
```

A downloaded run can contain a complete provider/normalization manifest whose `execution_evidence` index was omitted. No capture is visited, no gap is recorded, and the CLI exits 0. Call-log `execution_evidence` refs have the same hole.

Resolve those refs relative to the run root and record missing or mismatched indexes as gaps, including when `complete: true`.

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'context' --reason 'Follow-up commit verification summarizing previously fixed findings; it adds no new issue.' <<'MAR_ORIGINAL_PASSAGE'
## Follow-up commit check

These first-round comments look actually fixed in `d381d88` and do not need to be re-raised:

- `CommandError.Cause` unwraps `cmd.Run()` / context
- `CallRecord.QueueMS` is `*int64`
- overlapping `"aa"` in `"aaa"` is rejected
- `streamGap` does not rewrite a capped entry
- `StartedAt` is taken before `cmd.Start`
- diagnostics traversal is bounded; unknown `index.json` versions in a chunk directory are gaps
- GitHub publisher errors keep `finalize.Error` phase `github`

MAR_ORIGINAL_PASSAGE
reviewer findings add --kind 'context' --reason 'Merge-bar recommendation and publication status summary; it adds no new issue beyond the findings already stated.' <<'MAR_ORIGINAL_PASSAGE'
## Suggested merge bar

Do not merge until (1) and (2) are fixed. (3)–(6) are directly in scope for a diagnostics/hardening PR and should not wait for a follow-up unless there is a tracked exception.

I did not publish this review and did not change any files.
MAR_ORIGINAL_PASSAGE
reviewer findings finish
