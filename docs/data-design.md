# Data design

MAR uses the result layout, capture, logging and offline index described here.
The [open work](#open-design-work) lists follow-ups. See
[Architecture](architecture.md) and [Review evidence and diagnostics](review-evidence.md)
for operational details.

## Baseline

The 2026-11-20 baseline used the same retention and capture mechanism for
agent output and service measurements. One four-reviewer run wrote 1,472 objects
totalling 30.7 MB. Agent output was split every five seconds or 64 KiB, generating
655 objects. Timing alone accounted for another 750 objects. The review pipeline,
Check reporting and dashboard read 41 of the objects. Retrospectives assembled
their own tables from the files.

Current stage results carry measurements with their outcomes. MAR retains agent
capture separately from its service logs, and the loader builds queryable rows
from the retained files.

## Decisions

These are the owner's decisions. Do not reopen them without the owner.

1. Data is data and logs are logs. They are stored, kept and paid for
   differently.
2. Retain accessible output from Review, Normalize and Consolidate as review
   data, including tool calls and model responses, subject to screening and the
   per-step safety ceiling.
3. Files hold content. The database holds facts and can be rebuilt from the
   files.
4. Old reviews may have blanks. New reviews may not: every fact is present or
   marked unavailable with a reason.
5. Author response observations, when implemented, describe the author's
   response (fixed, disagreed, deferred, or none yet) without rating the finding.
6. Code snapshots are working files. Snapshots of new reviews are deleted 14
   days after the review; GitHub keeps the code.
7. MAR ships its service logs to CloudWatch. The cost target, including
   retention, is under $1 per 10,000 reviews.
8. A hard kill from outside may lose that step's agent output. It should
   practically never happen, and its cause is found from AWS's stop report and
   the logs. Any stop MAR itself causes must save the agent output first.
9. Every stored review is loaded into the index, including the corpus
   described in [Protected historical review data](historical-review-data.md).
   Format conversions preserve the review data. The loader reads the recovered
   corpus from a working copy and preserves the authoritative corpus.
10. The work ships as multiple coherent pull requests. A release reaches the
    owner's installation only after it is proven on the development
    installation.
11. The index lives in its own `mar_index` database schema, separate from
    `public` (`internal/postgres/schema.sql`) and forward-only
    `public.mar_schema_migrations` transitions applied by `LifecycleSQL` during
    updates.
12. If file storage is unavailable for the whole time a stop MAR causes has
    reserved, the output cannot be saved. That is a failure: logged as an error
    and recorded in the step record or end record with its reason.
13. One step's agent output has a safety ceiling against a runaway agent, set
    far above anything a real review produces, with an alarm when it is
    reached. Output past the ceiling is cut off and recorded as cut off, with
    the amounts kept and dropped.

## Three classes

| Class | What | Where | Retention |
| --- | --- | --- | --- |
| Data | Admission, review inputs and results, screened agent capture, outcome records and stop reports | Artifact bucket, with projected facts in the index | Review-file protection |
| Log | MAR milestones, heartbeat and errors | CloudWatch | Per log group |
| Temporary | Code snapshots, duplicate guards, status queue entries and live progress | Dedicated prefixes or tables | Until expiry or completion |

Timing of each part of a step, and CPU and memory measurements (peaks, totals,
sample counts), are **data**: fields of the step record. They are not written
as separate objects and not logged, with one exception: the heartbeat (logging
rule 7) carries the current memory and CPU reading and the amount of agent
output so far as last-known state for diagnosing a stall or kill. Analysis
never reads heartbeat values.

Launch receipts and retained ECS stop notices are **not** temporary. Resume
reads stop notices after AWS has forgotten the task, and launch receipts
prevent a second launch after native idempotency expires
(`internal/recovery`, `internal/maintenance`).

## Rules

1. **Index facts come from retained files.** Each projected row records its
   source and coverage gaps. The loader can rebuild the index from a working
   mirror without querying GitHub, CloudWatch or the live history tables.
2. **Publication and indexing have separate entry points.** Publish commits the
   history transaction and writes its result. The local loader builds index
   rows from retained files.
3. **Facts worth keeping are data.** Steps retain their outcomes and measured
   timings. The loader projects available usage and resource measurements with
   coverage information.
4. **Accepted requests are durable.** The webhook saves a waiting intent and
   delivery receipt before acknowledging an eligible request. Workflow admission
   records whether the request proceeded. Each execution generation has its own
   end record, including Resume generations.
5. **No silent blanks in new reviews.** A fact is present or marked unavailable
   with a reason, including each fact a killed step could not report. A blank
   is never read as zero.
6. **Everything has a real identity.** Request, review, execution generation,
   each attempt of each step, launch attempt, finding, published comment and
   GitHub thread. Records join on identities, never by matching text.
7. **Convert stored data to the current shapes before a release that changes
   them runs.** Readers accept only the shapes produced by the current writers.

## Data files

The [review evidence reference](review-evidence.md) describes exact paths and
schemas. The main retained records are:

- **Admission and Prepare.** Admission records the decision. The Prepare result
  embeds the run manifest and diff. The manifest records the pinned commits,
  reviewers and settings. The temporary code snapshot has a separate key.
- **Review, Normalize and Consolidate results.** Each gzip result contains its
  manifest, measurements and output. Results retain the capture metadata and
  applicable diagnostics. Normalize and Consolidate embed their call logs.
  Consolidate embeds its output schema and any fidelity warnings.
- **Publish result.** Records the outcome, including skips and failures. A
  finalized result records the history row and finalization time. When present,
  the GitHub review ID, URL and publisher identify the publication, including
  reuse and synthetic fixture reviews.
- **Review description, execution end records and ECS stop reports.** The
  description captures pull request facts at review time when available. A
  terminal execution record preserves workflow history, task bindings and
  redrive information. ECS stop reports retain the task and container reasons,
  exit codes and available lifecycle timestamps.

### Capturing agent output

The capture code screens output before writing it to durable storage. Owned
capture files contain screened records. Native runtime scratch can contain
unredacted files, which MAR screens before retention. A credential found in a
reviewer's submitted review discards that review.

Capture seals parts at 4 MiB of screened content and retains up to 128 MiB per
step. Standalone parts use the attempt's `output/` prefix and identify their
invocation and sequence. The terminal part and inventory normally travel in the
result. The loader can identify standalone parts even if a result never
commits. Capture upload runs separately from the native output pipe.

The capture drain is bounded to 45 seconds. If storage fails, capture marks
the incomplete stream and records its gap and discarded bytes. Files that were
already committed remain available. The ECS completion wrapper gives native
work an earlier deadline so shutdown, capture drain and result commit have
time within the original execution deadline. The completion reserve is 211
seconds.

## The index

`review-index load` reads a stable working mirror of the current file layout.
It creates and versions `mar_index` in the provided PostgreSQL database.
A schema mismatch calls for an explicit `--rebuild`, which replaces only that
schema. The loader records a separate projection version and skips a run if its
files and projection version match the previous load. The coverage report
identifies unavailable facts, invalid evidence and open runs.

| Table or view | Scope |
| --- | --- |
| `pull_requests` | Repository and pull request identity |
| `reviews` | One row per run, with fixture and available description facts |
| `executions` | Each execution generation and its recorded outcome |
| `steps` | Step attempts and launch slots |
| `timing` | Recorded step, workflow, task and capture spans |
| `token_use` | Recorded accounting by step and model, with coverage |
| `findings` | Verified Normalize finding and context entries |
| `warnings` | Fidelity warning identities and links |
| `publish_results` | Publish results by generation and redrive |

Query loaded results with ordinary SQL. The loader's database identity needs
permission to create `mar_index` on a fresh load. The production history reader
remains scoped to the application tables in `public`. Any future hosted index
query or separate reader role needs its own grant design.

The update records the applied source hash of `internal/postgres/schema.sql` in
`public.mar_schema_migrations`, checks schema compatibility, and runs
`LifecycleSQL` (`MAR_SQL_MODE=migrate`) during **Check** when a stepping-stone
release advances the forward-only `public` schema. Index setup uses a separate
`mar_index` schema without changing those privileges. PostgreSQL tests exercise
both schema compatibility and forward-migration tolerance. Publish continues to
write `public.review_runs` and `public.stage_attempts` for history and
publication idempotency. Updates use the history run count in their
preservation check.

## Logging standard

Application and lifecycle Lambda functions use JSON logs. They receive the
stack's application log level through `MAR_LOG_LEVEL`. Lambda allows
application records at DEBUG or higher through its platform filter, so MAR's
logger applies the configured level. Lambda system logs use WARN, and Step
Functions log delivery is off with execution data disabled.

1. **A log line answers a question someone will ask.** Each kind of line is
   listed in one reference: name, when it is written, fields, reader. A line
   with no reader is not written.
2. **Logs describe what MAR did and carry no data.** No agent output, prompts,
   code or secrets. Identifiers and sizes instead.
3. **Every line is structured and joinable.** One line per event with the same
   fields everywhere: time, level, component, request, review, execution
   generation, step attempt, launch attempt, reviewer, and the AWS task or
   request ID.
4. **Levels mean something.** Error: something failed and needs attention.
   Warning: unexpected and handled. Info: a review's milestones, a handful per
   step. Debug: off, and can be switched on for one review.
5. **A failure is logged once**, where it is handled, with its cause.
6. **Measurements are data.** Durations, token use, and CPU and memory
   measurements (peaks, totals, sample counts) go in the step record and are
   not logged. The heartbeat in rule 7 is the one exception.
7. **Long-running containers send a heartbeat**: current step, the current
   memory and CPU reading, amount of agent output so far, and a sequence
   number. It shows a stalled or killed container's last known state and is
   used only for diagnosing a stall or kill; analysis never reads heartbeat
   values. Its interval is set by the budget.
8. **The platform ships the logs, with every setting chosen on purpose.**
   Containers and functions write to standard output. MAR never uploads log
   files and runs no log collector. Set explicitly: the container log driver's
   delivery mode and buffer (the default drops lines silently when its buffer
   fills), which platform lines Lambda emits, and whether Step Functions logs.
9. **Retention is one decision** for every log group, including the update
   system's, chosen so that total log cost stays under the limit in rule 10.
10. **Volume has a budget, checked by tests.** The limit of $1 per 10,000
    reviews covers total log cost: ingestion plus storage for the retention
    period. At $0.50 per GB, an average of 200 KB per review for everything a
    review causes MAR to log is the ceiling for ingestion alone; the working
    target is lower so that storage fits too. The 2026-11-20 baseline was
    about 720 KB per review. Log-budget tests exercise normal, slow, retrying
    and failing paths with synthetic fixtures.
    Shared services not caused by a review are measured and reported
    separately.
11. **Errors raise an alarm.**

A hard kill is diagnosed from AWS's stop report first and the heartbeat second.
MAR records its own stop requests so a deliberate stop is distinguishable.
Where AWS reports too little, the cause is recorded as unknown.

## Temporary data

S3 lifecycle rules in `MarAssets/Artifacts` and `MultiAgentReviewerLifecycle`
expire temporary prefixes automatically (with no `COMPLIANCE` retention):

- **Code snapshots** (`snapshots/`): S3 lifecycle expires current versions after
  14 days, noncurrent versions after 1 day, and expired delete markers. If
  **Resume** confirms a pinned snapshot has expired, the Check asks the user to
  start a new review.
- **Status queue claims and receipts** (`status-queue/`): S3 lifecycle expires
  current versions after 14 days, noncurrent versions after 1 day, and expired
  delete markers.
- **Staged release templates** (`releases/`): S3 lifecycle expires current
  versions after 30 days, noncurrent versions after 7 days, and expired delete
  markers.
- **Update operation cache** (`operations/` in `RecoveryCache`): S3 lifecycle
  expires current versions after 30 days, noncurrent versions after 7 days, and
  expired delete markers (preserving `initialization/`).

## Review-file protection

The versioned `MarAssets/Artifacts` bucket enables S3 Object Lock
(`objectLockEnabled: true`) without any default `COMPLIANCE` retention, MAR
writes objects without per-object `COMPLIANCE` retention headers, and no
scheduled object-lock renewal exists. `ArtifactsPolicy`
(`DenyArtifactDeletion`) denies `s3:DeleteObject` and `s3:DeleteObjectVersion`
only to MAR's own IAM roles (`${stackName}-*`, `MultiAgentReviewer-*`,
`MultiAgentReviewerLifecycle-*`, and `MultiAgentReviewerLifecyc-*`), while
customer AWS account administrators retain delete authority and
`scripts/uninstall.mjs` provides clean teardown.

Review records under `runs/`, `ecs-stop-reports/`, and `deployments/` have no
automatic S3 expiration rule. Existing recovery points remain available in the
retained review-file backup vault (`ReviewBackupVaultName`).

## Delivery rules

- **Protection first.** Verify retention and recovery on the development installation before changing how reviews write durable files.
- **Never remove the only copy of a fact.** A fact is written to its new home
  before the object or log line that carries it goes away.
- **Readers ship with writers.** Every reader learns a new layout in the same
  release that writes it. Stored review data is converted to the current shapes.
  Readers accept only the shapes produced by the current writers.
- **Proof on the development installation** before the owner's installation:
  real reviews, a skipped request, an update, an update that fails and rolls
  back before any review runs on it, a review stored before the update and
  resumed after it, a review resumed after its snapshot
  expired, a publish that fails before its receipt is saved, a deliberate
  container kill, a load of past reviews, and a rebuild of the index from
  nothing.

## Cost targets

The 2026-11-20 estimates used $5 per million S3 PUTs, $0.023 per GB-month
for S3 storage and $0.50 per GB of CloudWatch ingestion. The figures describe
the source run and design targets. Current billing has not been measured here.

| Item per 10,000 reviews | 2026-11-20 estimate | Target |
| --- | ---: | ---: |
| CloudWatch ingestion | about $3.60 | under $1 including retention |
| Standalone timing object writes | about $37 | $0 |
| Agent output writes | about $33 | about $0.50 |
| Agent output monthly storage | about $2.10 | about $0.25 |
| Code snapshot storage | about $4.60 per month kept | about $2 for one expiry period |

Current stage timing is embedded in results. Code snapshots use the expiry rule
above. The output estimates depend on observed output sizes and do not price
loader reads, database time or backup storage.

## Open design work

- Measure end-to-end log and storage cost on representative current reviews,
  including the largest observed step captures and loader and backup costs.
  Add dated provider prices and cost estimates to the index when that work ships.
- Read back published comment IDs and author responses with provenance. Define
  how to classify free-text responses and record failed observations.
- Decide whether to provide a hosted read-only index query path. If added,
  provision and verify schema-scoped access independently from the production
  history reader.

## Owner-held rules this design touches

Agents do not edit the owner's protection rules. The "Protected MAR
installations" rule in `.agent-layer/instructions/04_conventions.md` says
"Installation, testing, deployment, upgrade, PR and merge requests do not
authorize deleting, resetting, truncating or replacing historical data." and
"Treat new data in both accounts as protected." On 2026-11-25 the owner decided
that expiry designed into the application is outside that rule and needs no
separate approval. The 14-day snapshot rule is such expiry: snapshots are
reproducible from Git, and the rule covers snapshots already stored under
`snapshots/` as well as future snapshots. It never covers review history.
Agent output under `runs/` has no automatic S3 expiration rule, and updates
apply only backward-compatible, forward-only migrations to `public` via
`LifecycleSQL` (`public.mar_schema_migrations`).

[Protected historical review data](historical-review-data.md) says loading the
recovered corpus into AWS is not authorized. The owner authorized loading it
into the index on 2026-11-20 (decision 9); that document is the owner's to
update.
