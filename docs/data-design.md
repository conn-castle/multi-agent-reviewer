# Data design

**Status: agreed target, not current behavior.** The owner agreed this design on
2026-11-20 after four independent reviews. Nothing here is implemented yet. Current behavior is described in [Architecture](architecture.md) and
[Review evidence and diagnostics](review-evidence.md); update those documents
as each part of this design ships, and remove the matching text from this one.

## The defect this design fixes

MAR saves data and logs the same way. What the agents emit is data. What MAR
writes about its own running is logging. Today both are captured by the same
mechanism, written as small files into the same review folder, and kept forever
under the same rules.

Measured on one four-reviewer review on 2026-11-20 (1,472 objects, 30.7 MB):

- **Data treated like a log.** Agent output is cut into pieces every 5 seconds
  or 64 KiB: 655 objects. MAR's own CPU and memory samples are mixed into the
  same stream, and about 2 MB is stored twice. No hosted code reads any of it
  back.
- **Logs treated like data.** Each timing event is written as its own object as
  well as logged: 750 objects, kept forever, protected as history.
- The review pipeline, GitHub status and dashboard read 41 of the 1,472 objects.
- Facts that should be data exist only as log lines or tiny files: where the
  time went, CPU and memory, why a container stopped.
- The database holds two tables, written once at the end of a review, and has
  never been used by an investigation. Every retrospective rebuilt its tables
  by hand from files.

Everything below follows from separating data from logs where they are written.

## Decisions

These are the owner's decisions. Do not reopen them without the owner.

1. Data is data and logs are logs. They are stored, kept and paid for
   differently.
2. Everything an agent emits is data and is retained: each reviewer, the
   extraction agents and the combining agent, including output, tool calls and
   model responses. It is not logging.
3. Files hold content. The database holds facts and can be rebuilt from the
   files.
4. Old reviews may have blanks. New reviews may not: every fact is present or
   marked unavailable with a reason.
5. No ratings. MAR records the author's response to each comment (fixed,
   disagreed, deferred, or none yet). It does not judge whether a finding was
   good.
6. Code snapshots are working files. Snapshots of new reviews are deleted 14
   days after the review; GitHub keeps the code.
7. MAR's own logs go to CloudWatch, expire, and cost under $1 per 10,000
   reviews. Logging is designed fresh to this document's standard, not trimmed
   from what exists.
8. A hard kill from outside may lose that step's agent output. It should
   practically never happen, and its cause is found from AWS's stop report and
   the logs. Any stop MAR itself causes must save the agent output first.
9. Every past review stored on both installations is loaded into the index.
   Nothing already stored is deleted, rewritten or altered. The recovered
   corpus described in [Protected historical review data](historical-review-data.md)
   is loaded too. The loader reads it from a working copy; the authoritative
   corpus is never modified.
10. The work ships as multiple coherent pull requests. A release reaches the
    owner's installation only after it is proven on the development
    installation.
11. The index lives in its own database schema, created outside the update's
    schema rule. This narrows the `simple-update` tradeoff to what `schema.sql`
    and the catalog fingerprint cover. Teaching updates to change tables was
    rejected because it reopens the update system.
12. If file storage is unavailable for the whole time a stop MAR causes has
    reserved, the output cannot be saved. That is a failure: logged as an error
    and recorded in the step record or end record with its reason.
13. One step's agent output has a safety ceiling against a runaway agent, set
    far above anything a real review produces, with an alarm when it is
    reached. Output past the ceiling is cut off and recorded as cut off, with
    the amounts kept and dropped.

## Three classes

| Class         | What                                                                                                                                                                                                                                                                                    | Where                                             | Kept                          |
| ------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------- | ----------------------------- |
| **Data**      | What was reviewed (request, review description, diff). What was produced (each reviewer's review text, extracted findings, combined comments, publication receipt). Everything each agent emitted. AI call logs. Step records, end records, AWS stop reports. Author responses as read. | Files in the artifacts bucket; facts in the index | Forever                       |
| **Log**       | MAR's own lines: milestones, heartbeat, errors.                                                                                                                                                                                                                                         | CloudWatch only                                   | One stated retention period   |
| **Temporary** | Code snapshot. Duplicate guards, status queue entries, live progress.                                                                                                                                                                                                                   | A prefix or table of their own                    | Until their purpose has ended |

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

1. **Every index fact has a file as its source.** Facts that come from GitHub
   (comment IDs, author responses, pull request title for past reviews) are
   saved as files when read, with the source and read time. The proof is a
   test: build an empty index from the files alone, with GitHub, CloudWatch
   and the existing tables unavailable.
2. **Index rows are written only from files.** The finalizer writes the
   publication receipt and then loads that review; nothing writes index rows
   from memory.
3. **Facts worth keeping are data, not logs.** When a step ends it writes its
   step record: outcome, timing breakdown, token use, exact model and tool
   version, CPU and memory, and whether its agent output is complete. Analysis
   never depends on a log.
4. **Every accepted request leaves a record, however it ended.** A request
   receipt is written when MAR accepts a request to review, before any run
   exists. Each execution of a run, including each Resume generation, gets its
   own end record from AWS's own facts; the latest one is the review's ending.
   A reconciler closes any request or execution that never reported. Traffic
   MAR rejects as not a review request is outside the count.
5. **No silent blanks in new reviews.** A fact is present or marked unavailable
   with a reason, including each fact a killed step could not report. A blank
   is never read as zero.
6. **Everything has a real identity.** Request, review, execution generation,
   each attempt of each step, launch attempt, finding, published comment and
   GitHub thread. Records join on identities, never by matching text.
7. **Nothing already stored is touched.** New layouts apply to new writes.
   Readers handle the old and new layouts per step attempt, because a review
   started before an update and resumed after it has both.

## Data files

One review normally keeps roughly 50 objects instead of about 1,470. Exact
names and schemas are set when each part is built.

- **Request receipt, review description and diff.** The description freezes the
  pull request's title, author and branch as they were, the commits, reviewers,
  settings, release and deployment identity, and whether the request was
  automatic or manual.
- **Step results.** Each reviewer's review text, each reviewer's extracted
  findings, the combined comments.
- **Publication receipt.** Written in the same step as the successful publish.
  After posting, MAR reads the review's comments back from GitHub and binds
  each to its finding by an identity carried in the comment. A finding shown
  in the summary has no thread of its own and is recorded against the review
  ID. A failed read-back is recorded and completed by a later pass.
- **Step record**, one per step attempt, written when the step ends.
- **AI call logs.** The exact input and output of each extraction and
  combining call. These are the record of those calls.
- **Agent output**, one or more compressed objects per step attempt, in order.
  For extraction and combining it adds tool calls, retries and everything else
  emitted beyond the call log.
- **End record per execution, and AWS's stop report per container**: task and
  container reason, exit code, and created, pull, start and stop times.
- **Author response observations**, one object per read: a successful read,
  including one that found no response, or a failed read with its reason.

### Capturing agent output

These are the requirements the stage 2 capture design must meet. The mechanism
is open design work (see [Open design work](#open-design-work)).

- **Nothing an agent emits is discarded by choice.** Today's capture has
  safety limits: a per-record redaction buffer and bounded upload staging
  (`internal/reviewer/evidence.go`), and byte, file and directory-entry limits
  on followed native files (`internal/reviewer/diagnostics.go`). Hitting one
  marks the capture incomplete and records a gap; gap details are deduplicated
  by reason, stream and invocation and capped at 64 entries (`addGap`). The
  new layout keeps a safety ceiling on one step's output (decision 13).
- **Screened before disk.** Redact each record as it arrives, as today. MAR's
  own capture never writes unscreened bytes to disk. Native tools write their
  own unredacted files in private runtime scratch (see the passage on Codex
  rollout files in [Review evidence and diagnostics](review-evidence.md));
  anything taken from native scratch is screened before it is retained as
  data.
- **Bounded memory and scratch disk.** Memory and scratch disk stay bounded
  however long a step runs, so a long step's output may be saved as more than
  one object.
- **Never blocks the agent's output pipe.** This is the existing hardening
  requirement (H12 in
  [Review hardening implementation](review-hardening-implementation-2026-09-09.md)).
- **Found without the step record.** Whatever has been saved can be found, put
  in order and verified without the step record, so a kill does not orphan it.
  The loader reports such output for a step with no step record.
- **No silent failed save, and no loss from a failed save during a step.** A
  save that fails while a step is running keeps the unsaved output for a later
  attempt, within the memory and disk bounds, and for the save a stop
  performs. Every failed save is retried a bounded number of times and
  reported. If the stage 2 design finds a case in which output would be lost,
  that case goes to the owner before it ships.
- **A stop MAR causes saves first.** Any stop MAR causes (native timeout,
  workflow deadline, cancellation, update interruption, the completion
  wrapper's own deadline) reserves time for whatever is not yet saved,
  including a save already in progress. The completion wrapper's deadline
  currently exits the process without saving (`internal/ecscompletion`); that
  changes before the new layout ships.
- A credential found in a reviewer's review text still discards that review,
  as today.

## The index

The index lives in its own PostgreSQL schema, separate from `public`
(decision 11).

- The existing `review_runs` and `stage_attempts` tables stay exactly as they
  are. The finalizer uses them to make sure a review is never published twice,
  and the update system counts `review_runs` as a preservation check. They
  remain a second, smaller record of some of the same facts until a later
  cleanup.
- The index's DDL lives outside `internal/postgres/schema.sql`. An update
  refuses any release whose schema hash (`SchemaSourceID`, the SHA-256 of
  `schema.sql`) differs from the installed one (`Candidate.Compatible` in
  `internal/lifecycle`). When an update's apply step changes the
  `HistoryReader` custom resource (its properties include the management image
  digest), CloudFormation invokes it, and it runs a task that executes
  `lifecycle.RunSQL`. That calls `postgres.ProvisionLifecycleReader`, which
  re-executes the same `schema.sql` through `InitializeLifecycleSchema` only
  after checking that the installed ledger and catalog match it, then
  provisions the history reader and re-records the catalog fingerprint. The
  index code, not this step, creates and versions the index schema. How
  and when is open design work for stage 3, bound by the limits below.
- This narrows the `simple-update` tradeoff "releases that change the database schema cannot be
  installed by an update" to what `schema.sql` and the catalog fingerprint
  cover.
- `catalogSQL` in `internal/postgres/lifecycle.go` is the authoritative list
  of what the catalog fingerprint covers. Today it is: the column definitions
  (name, type, not-null, default) of `public`'s tables; their constraints;
  `public`'s indexes; each `public` table's owner, privileges and row-security
  settings; the `public` schema's owner and privileges; the database's owner
  and privileges; default privileges that are global or set
  `IN SCHEMA public`; and row policies on `public` tables. Index setup must
  change none of these and must not change the embedded schema source. A
  separate schema alone does not establish rollback safety; that is proven on
  the development installation: update, forced rollback, then a real review on
  the older release.
- The index can be dropped and rebuilt from files at any time. The loader is
  idempotent and never runs inside an update's pause-to-check window.
- Lists such as reviewers and failure types are data in the index, not
  constraints.

| Table              | One row per                                                                                                        |
| ------------------ | ------------------------------------------------------------------------------------------------------------------ |
| Pull requests      | Pull request, by repository and number only                                                                        |
| Requests           | Accepted request, with its disposition                                                                             |
| Reviews            | Run, with the pull request's title, author and branch frozen as of that review, or observed later for past reviews |
| Executions         | Execution generation of a run, including each Resume generation                                                    |
| Steps              | Each attempt of each step, including retries and failed launches                                                   |
| Timing             | Each measured part of a step, each launch attempt and each wait                                                    |
| Token use          | Step attempt and model                                                                                             |
| Prices             | Vendor, model, kind of token and date                                                                              |
| Findings           | Each finding or context selection extracted from a reviewer                                                        |
| Published comments | Each comment MAR posted                                                                                            |
| Comment sources    | Comment and each finding behind it                                                                                 |
| Response reads     | Each read of a comment's responses, successful or failed                                                           |
| Warnings           | Each warning that a rewrite may have changed a reviewer's meaning                                                  |

- A request's disposition is one of: led to a run, skipped with its reason,
  failed to start, or closed by the reconciler as never reported.
- For runs that started, Executions record three separate facts about the
  ending: whether it ran, whether the record is complete, and whether it was
  published. Reviews mark test-fixture reviews.
- For past reviews, the title, author and branch are as read from GitHub
  later, saved with the read time and marked as observed later, not frozen at
  review time.
- Timing rows carry their own start and end. Parallel work is never summed.
  Detail inside a reviewer's own run stays in the agent output.
- Token counts state whether they are complete, partial or unavailable, with
  the reason. A cost the vendor reported is kept apart from MAR's estimates.
- Prices come from a dated price list file shipped with MAR. An estimated cost
  names the price list it used.
- Every read of a comment's responses is saved as an observation file and a
  Response reads row. A successful read carries the class of the response
  (fixed, disagreed, deferred or none found); a failed read carries its
  reason. "None yet" is the latest successful read finding none. A comment
  with no successful read is "not checked", with the reason from its latest
  failed read if there was one. "Not checked" is an unavailable fact under
  rule 5, not a response class.

## Logging standard

MAR's logging was never designed. This standard replaces it.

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
    target is lower so that storage fits too. The measured figure today is
    about 720 KB. The tests measure ingested bytes for a normal, a slow, a
    retrying and a failing review, including one that runs the full hour.
    Shared services not caused by a review are measured and reported
    separately.
11. **Errors raise an alarm.**

A hard kill is diagnosed from AWS's stop report first and the heartbeat second.
MAR records its own stop requests so a deliberate stop is distinguishable.
Where AWS reports too little, the cause is recorded as unknown.

## Temporary data

- **Code snapshots** use `snapshots/` and one day of explicit COMPLIANCE
  retention. S3 lifecycle expires current versions after 14 days, noncurrent
  versions after one day, and expired delete markers. The rule covers existing
  versions under that prefix. If Resume confirms the pinned bundle is missing,
  the original Check asks the user to start a new review.
- **Status queue claims and receipts** specify one day of COMPLIANCE retention.

## Review-file protection

The artifacts bucket uses a 90-day COMPLIANCE default. A scheduled worker
renews current and noncurrent versions under `runs/`, `ecs-stop-reports/`,
`deployments/` and `review-archive/` written at or after the installation's
cutoff. The archive holds new-layout copies of historical reviews, written
once by an operator-run conversion outside the product, and has its own
renewal cycle. The copy's upload time determines its eligibility
for renewal. The index and dashboard read review history from its original
locations.
The cutoff uses the retained record of the installation's first alpha.52
transition when it records a quiesced completion. If that transition is
ambiguous, renewal uses the first alpha.52 deployment boundary so operator
updates and interrupted upgrades cannot leave newer history outside renewal.
The dashboard warns if renewal is overdue or repeatedly fails. The former AWS Backup vault remains available for
any existing recovery points.

## Delivery rules

- **Protection first.** Verify retention and recovery on the development installation before changing how reviews write durable files.
- **Never remove the only copy of a fact.** A fact is written to its new home
  before the object or log line that carries it goes away.
- **Readers ship with writers.** Every reader learns a new layout in the same
  release that writes it. Older releases cannot read the newer layout, so a
  release that fails after reviews have run is fixed by a newer release rather
  than by going back. Stored data stays readable throughout: objects are never
  overwritten, and the index and collector read every layout permanently.
- **Proof on the development installation** before the owner's installation:
  real reviews, a skipped request, an update, an update that fails and rolls
  back before any review runs on it, a review stored before the update and
  resumed after it, a review resumed after its snapshot
  expired, a publish that fails before its receipt is saved, a deliberate
  container kill, a load of past reviews, and a rebuild of the index from
  nothing.

## Stages

| Stage                        | Delivers                                                                                                                                                                                                                                                                                         |
| ---------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| 0. Design and protection     | This document. Backup of the data files.                                                                                                                                                                                                                                                         |
| 1. Logging                   | The log line reference, a shared writer, budget tests, heartbeat, alarms; then each component moved to the standard.                                                                                                                                                                             |
| 2. Data at the source        | Request receipt. Complete step records. End records, full stop reports, reconciler. Publication receipt with GitHub IDs. Token readers for every tool. Then, readers released with writers: agent output in one or more objects per step, timing objects no longer written, temporary snapshots. |
| 3. The index                 | The index schema, the loader for new and past reviews with its coverage report, a read-only query path.                                                                                                                                                                                          |
| 4. Cost and author responses | Dated price list and cost per review. Author responses read from GitHub and classified.                                                                                                                                                                                                          |

The order may change where one piece turns out to depend on another.

### Loading past reviews

Start from a census of what is stored on both installations, including
prefixes without a run manifest. Handle the three historical publication
regimes, Resume generations, test-fixture reviews and partial captures. Load in
resumable batches, verify hashes, mint identities deterministically, and record
how each old comment was linked to its finding (by identity, by text, or
ambiguous). Produce a report of what loaded and what is blank and why, for the
owner to see before the loader runs on the owner's installation. The loader
never writes to GitHub and never rewrites a stored object.

## Cost per 10,000 reviews

Prices used: S3 PUT $5 per million, S3 storage $0.023 per GB-month, CloudWatch
ingestion $0.50 per GB.

| Item                                 | Today                      | Target         |
| ------------------------------------ | -------------------------- | -------------- |
| Logs in CloudWatch                   | about $3.60                | under $1       |
| Timing events as objects             | about $37                  | $0             |
| Agent output, writes                 | about $33                  | about $0.50    |
| Agent output, storage per month kept | about $2.10                | about $0.25    |
| Code snapshots                       | about $4.60 per month kept | about $2, once |

The logs target is total log cost. The figure for today is ingestion only;
log storage is priced when the retention period is chosen and counts toward
the limit.

The agent output rows assume output of the size measured; the measured
worst case for one step is open design work.

Not yet priced: backup of the data files, loader reads, and database time used
by the loader.

## Open design work

Each is settled in the stage that builds it.

- Stage 2 agent output capture: the object layout and naming; when output is
  split and how large each object is; how saving stays off the output pipe;
  behavior when a save fails mid-step; the size of the stop reserve; and the
  measured worst-case output of a step.
- How Lambda's platform lines and Step Functions logging are configured.
- How a free-text author response is classified. Normalization must stay
  mechanical (see the `cheap-mechanical-normalization` decision).
- The read-only query entry point.
- How and when the index schema is created and versioned, within the limits in
  [The index](#the-index).
- Reader grants for the index schema and their verification. The history
  reader role is provisioned and verified only against `public`
  (`readerProvisionSQL` and `readerVerifySQL` in `internal/postgres/reader.go`),
  so it has no access to the index schema until stage 3 adds schema-scoped
  grants and checks them.
- Creating the index schema without changing database privileges. Creating a
  schema needs a privilege on the database, and granting one changes the
  database-privileges row `catalogSQL` covers. Stage 3 must create the index
  schema without changing database privileges, and verify that the catalog
  fingerprint is unchanged.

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
Agent output is kept indefinitely. Renewal excludes versions predating the
cutoff, and updates still never change the `public` schema.

[Protected historical review data](historical-review-data.md) says loading the
recovered corpus into AWS is not authorized. The owner authorized loading it
into the index on 2026-11-20 (decision 9); that document is the owner's to
update.
