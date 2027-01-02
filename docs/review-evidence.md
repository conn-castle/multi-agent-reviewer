# Review evidence and diagnostics

Inspect retained evidence before rerunning a paid review. MAR captures accessible
native output and scoped diagnostics; it cannot retrieve provider internals that
the native tools do not expose. This guide separates execution outcome, evidence
integrity, and user-visible publication.

## First-failure operator report

1. Obtain the Check's run ID and Step Functions execution ARN. Keep reviewer,
   attempt, task, and request identifiers from the affected failure.
2. Download the private evidence into a private local directory (for example
   `<scratch>/<download>/`) using your authorized AWS tooling. Preserve the
   bucket paths for the complete `runs/<run-id>/` tree and the affected tasks'
   stop objects, when present, at `ecs-stop-reports/<sha256(task ARN)>.json`.
3. Run the read-only collector from the repository root:

```bash
node scripts/review-diagnostics.mjs <scratch>/<download>/runs/<run-id>
```

The report inventories Review, Normalize, and Consolidate attempts, native outcomes,
pre-start launch evidence, integrity gaps, advisory warning identities, and
workflow/task/call timings. It verifies referenced sizes/hashes and refuses
symlinks. It does not print native text, prompts, or protected warning reasons.
Exit 0 means no reported evidence gaps; exit 1 means gaps, and exit 2 means the
directory could not be inspected. A clean report is not proof of correct findings.

Keep private text/credentials out of public issues. Inspect safe failure records
and retained invocation bytes locally. Use CloudWatch/workflow history for bytes
or outcomes that were never committed; the collector cannot reconstruct them.

## Index a local mirror

Build `cmd/review-index` and run `review-index load --source-dir DIR` with
`MAR_DATABASE_URL` set to a local PostgreSQL 16 database. Use a working copy
rooted above `runs/`, `deployments/` and `ecs-stop-reports/`;
it must contain `runs/`. The loader only reads the mirror, which must not
change during a load, and refuses symlinks, including in the path of
`--source-dir`. It indexes stored evidence in its own `mar_index` schema with
file provenance from the current review layout. `mar_index.executions.gate_join` includes the verdict, expected
and received counts, and ordered branch results when available.
The index uses `prepare`, `review`, `normalize`, `consolidate`, and
`publish` in `mar_index.steps.kind`. Admission remains a separate
`admission` step. Offline diagnostics reports the artifact paths as stored.

When a redrive repeats a launch at the same retry ordinal, the index uses
the committed result's task identity or a verified workflow result binding
to select the launch. Without a unique binding, the slot is ambiguous.

For a task-written result, the index filters a retryable ECS failure with no
submission or task ARN only when the complete redrive segment has exactly
one succeeded schedule and every other schedule in the slot failed before
start. The result must name the surviving schedule's recorded submission
task ARN, and that ARN must be unique to the schedule. A callback binding
marked invalid keeps the original schedule group. Each excluded schedule
stays in timing as `workflow/<schedule event ID>` with the ECS error as its kind.

A fact the loader cannot supply is blank with a reason: the producer's own, or
`missing_object`, `invalid_record`, `hash_mismatch`, `unknown_version`,
`ambiguous_attempt` or `not_recorded_in_layout` (the stored format does not
record it for this kind of run). The coverage report lists these gaps and the open
runs. `--report-json FILE` writes the same coverage as JSON; FILE must be
outside the source directory. A run is open while an execution end record or
a task's stop report that it expects has not arrived in valid form.

Exit 0 means the sweep completed without coverage issues, exit 2 means it
completed with gaps or open runs, and exit 1 means it failed to complete or
write the report. A missing or wrong-type file is a gap, not an error. A run
whose save fails for a reason confined to that run, such as a value PostgreSQL
rejects, is reported as `load_failed`: later runs still load, and the sweep
writes its report and exits 1. An error that is not confined to one run, such
as permission denied on a file, a lost connection or a cancelled load, stops
the sweep with exit 1 and no report.

The index is derived data. The loader refreshes a run's rows when its
evidence or the projection version changes, and refuses a concurrent load.
The first load creates `mar_index`. When the
loader reports that an existing `mar_index` is not the version it needs, run
it with `--rebuild`, which drops `mar_index` and builds it again from the
mirror. Rebuild never drops anything outside `mar_index`, and refuses when
`mar_index` holds a separate object the loader did not create, such as a
table, view or function, or when something outside depends on it. Anything
attached to the loader's own tables, such as an added column or trigger, is
dropped with them. A rebuild that stops part-way leaves a partial index and
exits 1; running the load again completes it.

## Interpret the failure

| Observation                                        | Meaning / next evidence                                                                                 |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| Missing completion manifest                        | Uncommitted or unavailable work; distinguish absence from denied/failed storage reads.                  |
| Native nonzero exit, signal, auth or usage failure | Inspect the safe failure and capture in the Review result.                                               |
| Pre-start launch failure                           | ECS task/probe evidence; an image/task failure is not a model review.                                   |
| Successful review, failed normalization               | Native text exists but aggregation cannot safely include it; inspect normalization call/tool validation.   |
| Consolidation validation/correction failure             | Verified findings were not assembled into a valid publication; inspect call log and validator feedback. |
| S3 handoff/integrity error                         | Inspect path/kind, hash/size and service metadata; do not fabricate an empty result.                    |
| GitHub creation/readback error                     | Publication is failed/ambiguous until reconciled, even if model work completed.                         |
| `diagnostics_incomplete`                           | Committed product work may exist despite telemetry-storage loss; keep the distinction visible.          |
| Workflow `SUCCEEDED`                               | Workflow ended successfully; committed outcomes/readback still determine product success.               |

A pre-start retry is safe only when trusted evidence proves no native work
started. Recovery of a usage-limit run is different: it preserves verified
successful native text and requires predecessor termination proof. See
[Resume review](installation.md#recover-an-eligible-usage-limit-failure).

## Retention and security

Each Review attempt conditionally creates one immutable
`runs/<run_id>/review/<provider>/<reviewer>/<attempt>/result.json.gz`.
The gzip JSON fields are ordered `schema_version`, `manifest`, `measurements`,
`native_output`, and `capture`. Status readers decode through the manifest
and hash the compressed object. The manifest binds the inline native text
by byte count and SHA-256. A failed attempt records its classification
and any applicable discard identity. The launch reconciler can create the
same failed result after proving the task never started. Its launch and
reconciliation-failure records stay under the attempt’s `evidence/` folder.

Normalize and Consolidate source links name the Review result key. The
source link size and SHA-256 identify its embedded native bytes.

Normalize commits `normalize/<reviewer>/<attempt>/result.json.gz` with its
manifest, frozen instruction, findings verified against the native review,
capture and measurements, and ordered call log. After a caught launch
failure, status can commit the failed result and retain `launch-evidence`
in the same attempt folder.

Consolidate commits `consolidate/<attempt>/result.json.gz` with its manifest,
fidelity warnings, frozen instruction and output schema, validated review,
capture and measurements, and ordered call log. The schema and manifest lead
each gzip document. Progress readers stop at the manifest. The completion
broker verifies all members and their linked inputs before signalling.
In `consolidate-result.v1`, the writer places `warnings` immediately after
`manifest` and flushes the gzip stream after each member. The Check reporter
relies on this order to read and verify warnings from a bounded prefix
without downloading the remaining payload or call log.
The artifacts within these results retain byte lengths and SHA-256 pins.

Normalize and Consolidate capture covers the entire attempt. Its inventory
is ordered across calls, and its completeness and gaps account for every
call and any loss that occurs while storing parts. Each call retains its own
capture metadata.
Phase and request timings are retained in the result's measurements.

The instructions and schema are fixed before the call and stored with the
result. An abrupt kill can leave only sealed parts and CloudWatch diagnostics.

MAR redacts known invocation credentials, high-confidence credential fields/
token forms, and private-key blocks before durable writes, including split
records. For Codex Normalize and Consolidate, MAR masks streamed message
deltas in live diagnostics and snapshots because a credential can span several
deltas. MAR screens the completed message as a whole.
It does not collect auth codes, whole credential stores, environment
dumps, or unrelated sessions. No detector guarantees discovery of every encoded
or unknown secret; evidence remains private. Publication independently screens
findings fail-closed rather than rewriting a secret-bearing finding.

MAR rereads shared and private credentials at call start, after each native
process exits, and before artifact capture and publication checks. Refreshed
tokens stay registered for later turns and calls in the step. MAR briefly
rereads a file that is unreadable, empty or incomplete. If that fails, the call
cannot publish, and its uncommitted evidence is withheld and recorded as a gap.
Later calls are unaffected unless the shared file itself is unreadable.

MAR can still miss an opaque refreshed token in two cases: live records already
committed during the same invocation, and a token in a shared Codex, Grok or
Muse file that another task replaces before MAR's next read.

Review evidence (`runs/`, `ecs-stop-reports/`, `deployments/`) has no automatic S3
expiration policy; temporary prefixes (`snapshots/`, `status-queue/`,
`releases/`) expire via S3 lifecycle rules.

## Agent output parts

All three steps commit screened records to memory every five seconds. Review
seals a gzip part at 4 MiB. Normalize and Consolidate keep captures up to and
including 4 MiB in the result and seal full parts after that threshold. Full
parts live at `output/<sequence>.gz` under each attempt folder, starting at
`000001.gz`. Each result carries the
ordered part sizes and hashes, capture metadata, and the final gzip member.
The final member contains the remaining records and can be empty. Each
`agent-output-part.v2` document identifies its ECS task or local invocation
and carries ordered records with stream, sequence, call and invocation,
screened bytes in Base64, and redaction flags. Parts that split a record mark
the adjoining fragments with `continues` and `continued`. The local host
checks the joined record before uploading parts that contain it. Join
screened bytes for the same stream and invocation in order. The 128 MiB ceiling counts screened
bytes and the result records the bytes discarded beyond it. If part storage
fails, capture releases the queued bytes and records subsequent screened
bytes separately as `storage_discarded_bytes`.

Orderly stop drains capture before committing the result. After an abrupt
kill, sealed parts remain discoverable under `output/` even when the result
is missing. Consult the INFO heartbeat and ECS stop report for the last known
phase, resource readings and bytes observed.

### Capture references and readers

The attempt manifest's `execution_evidence` points to its result and describes
capture completeness. Normalize and Consolidate call logs retain each call's
capture facts. Full parts are verified against the inventory in the result.
The offline collector also verifies orphaned full parts and reports their
missing inventory.


## Codex native reviewer usage

Codex review retains only the invocation-local parent and its direct review-child
rollouts as protected `diagnostic-N` chunks. Discovery walks actual dated
`sessions/YYYY/MM/DD/rollout-*.jsonl` paths beneath the fresh private runtime.
A bounded fresh first-line metadata check excludes unexpected session bodies
and blocks complete accounting. Unfinished or overlong final headers are capture
gaps. Probes are transient; admitted bytes use the existing diagnostic budgets,
safe file openers, screening, immutable upload, private access and retention.
Credential stores and unrelated home files are excluded. Full selected records
can include instructions, tool results and opaque encrypted reasoning; MAR does
not decrypt those items.

Native rollout files remain unredacted in the private invocation runtime until
normal runtime reset or task scratch disposal. The mode-0700 auth projection
links only the credential file to the shared credential store; session files
are not copied there. There is no additional cleanup or expiration policy.

The Review capture metadata’s `codex_review_usage` is derived from screened retained
records. It contains a request count and validated unique-response sums.
Every counter must be explicit, non-negative, internally consistent and fit
within the integer range; missing counters never mean zero. Response identity
is checked and duplicate response IDs are counted once; conflicting duplicates
are invalid. Each session's sum must match its final native aggregate, emitted
after all counted responses, with matched task completion. Capture gaps,
unaccounted sessions, native failure/retry notices or incomplete tasks withhold
`total`. Accounting never uses the outer exec turn's default zeros.

Screening changes in known non-accounting tool/message records do not affect
accounting. Changed accounting records, unknown types or redacted type metadata
are skipped and withhold complete accounting. Classification uses screened bytes
only; it never restores protocol fields. Unaffected valid responses remain useful
partial evidence. Requested model/effort remain in the index; raw `turn_context`
records retain native context under ordinary screening, without a second indexed
per-response model/effort table or running cumulative ledger.

- `complete`: `total` equals `observed`, with full session/native completion and
  capture. Explicit emitted zero counters can yield a genuine zero total.
- `partial`: `observed` contains validated usage but certification is incomplete;
  `total` is absent. A snapshot preceding a later zero response is still stale.
- `unavailable`: no usable response accounting was captured; `total` is absent.
- `invalid`: malformed/conflicting counters, identity failures, overflow or a
  final aggregate mismatch; `total` is absent. Useful observed sums remain when
  representable.

Accounting failures are logged and do not change native review output or outcome.
The offline inspector checks chunk integrity before exposing safe counters.
Persistence removes `--ephemeral` while retaining the native `exec review --base`
harness, prompts, model/effort, tools and final output. Normalization and
consolidation usage are separate. These are emitted token counters.

## Muse native reviewer usage

Muse retains invocation-local `session.jsonl` records from the dated session
store and its native subagent directories as protected `muse-session-N` chunks.
Session logging is enabled; headless `--json` output alone omits model usage.
Discovery never follows paths supplied by native output. It uses the existing
confined descriptors, symlink rejection, shared diagnostic byte/file/entry
budgets, credential screening, immutable uploads and final drain. Settings,
credentials, session databases, cached views, owner journals and generated
workflow script files are excluded; session records can still contain workflow
tool arguments and child lifecycle events. Retained session records can contain
native instructions and tool text, under the same private access and retention
policy as other execution evidence.

The index's `muse_review_usage` records validated observed input, cache-read,
cache-write, output, reasoning and total tokens, grouped by effective model.
Meta's input includes cached input and output includes reasoning; neither is
added twice. Native per-call usage must agree with its explicit provider-reported
usage attribution. At MAR's native-record boundary, a missing or null usage
record or counter never becomes a zero; explicit native zeros are retained.
Muse can default sub-counters, such as cache or reasoning tokens the provider
omitted, to zero before logging, so a retained zero does not prove that value
appeared on the provider wire. Stable source record IDs deduplicate mirrored
events; conflicts and invalid counters are reported. Complete totals also
require matched call creation/completion, finished runs, a retained session
for every linked reminder child and every workflow child bound by
`subagent.control.child_session_bound` or named by a `workflow_child_lifecycle`
session stream, clean root shutdown and complete capture. Workflow-child usage
is counted only from the child's own call records, never also from the parent's
lifecycle usage summaries; redacted linkage withholds the total and invalid
child identities make accounting invalid. `request_count` counts retained, validated usage records, not unseen
requests. Statuses are `complete`, `partial`, `unavailable` and `invalid`, with
`total` absent unless accounting is complete. Accounting warnings do not alter
the native review's prose or outcome. The offline reader verifies evidence
before exposing counters and per-model sums.

**Pinned upstream limitation:** The 2026-12-26 offline qualification of Muse
1.5.5-R11585.1 observed five controlled headless transport calls with native
reminders (four reminder evaluations) and one retained per-call usage record. Its
completed workflow observed eight transport calls, including four main calls,
two workflow-child calls and two reminder evaluations. Muse made a fourth main
call when the background workflow completed. All six main and workflow-child
calls have retained per-call records. The 2026-12-10 qualification of
1.4.28-R10562.1 observed five headless calls and six workflow calls.
The 2026-11-21 qualification of
1.4.25-R9361.1 (468,724,056 bytes, SHA-256
`c1b728fb9732503c5e1869e3ad2f2c9bdb5b2638fb4cf398d6e2c46aa6d8f94a`) and the
2026-11-19 qualification of
1.4.24-R9131.1 (471,370,072 bytes, SHA-256
`d752c45dce079ee29e118804b091d81ac2b1b89b67f317b4a162fa1af1206465`) observed the
same counts as 1.4.28. The 2026-11-17 qualification of
1.4.23-R8977.1 observed 13 headless and ten workflow transport calls, and the
earlier local 1.4.18 qualification also observed ten workflow transport calls;
its hosted qualification observed nine; native reminder evaluations are scheduled
independently. MAR reports partial
usage with `child_session_usage_missing`, withholding a full total.
Reminder-free fixtures reconcile one of one and six of six calls. Native
reminder defaults remain unchanged; these counts are observations, not guarantees.

The 2026-11-13 investigation of Muse 1.4.18 captured the native session log
byte-for-byte, with unchanged snapshots through five seconds after a clean parent exit. Three linked
reminder children have no per-call logs, but their owner-scoped provider token
aggregates survive the supported offline `export`. Together with the main call,
they reconcile all synthetic transport tokens. They lack child per-call counts
and model attribution. The per-call reader recognizes their child ownership
without counting them as parent calls; genuinely unmatched parent calls still report `session_incomplete`.
Aggregate reconciliation remains tracked in `muse-native-usage-unavailable`.

The raw Linux x86-64 binary is 469,608,824 bytes, within the download
and extracted-size caps of 536,870,912 bytes. The download and installed
executable match the SHA-256 in Meta's release manifest for this version,
`987080744b3928c3dd9b6ad1165632991b089c044609af7daec1efcd303d4202`. The manifest
is the `manifest_url` that the stable channel
(`https://api.meta.ai/muse-code/channels/muse-stable`) names: the download
address with `file=manifest.json`.
Reproduce the loopback qualification from the repository root with the verified
native binary (no real account or model requests):

```sh
sha256sum /absolute/path/to/muse
MAR_MUSE_BINARY=/absolute/path/to/muse go test ./internal/reviewer \
  -run '^TestMuseNative(HeadlessReview|WorkflowDiagnostics)$' -count=1 -v -timeout=3m
```

The tests bind to this pin. With native reminders, the headless fixture requires
exactly one non-reminder transport call, at least one reminder evaluation and
one retained call. The completed workflow checks exactly three main and two
workflow-child calls, five retained records and exact observed per-call tokens.
Transport requests are partitioned by fixture semantics into main,
workflow-child and reminder evaluations; reminder counts are observed, not
fixed. With native reminders, the headless and completed-workflow fixtures
require only `child_session_usage_missing` and no full total. Reminder-free
cases with provider usage reconcile every call with complete usage and a full
total; the reminder-free headless case without provider usage reports
`unavailable` with no counters; the hung-child case preserves failure, has no
full total and publishes no review. Required
`native-reviewer` CI extracts the verified binary from its assembled candidate
runtime and retains qualification reports/logs. The offline parser regressions
(`go test ./internal/reviewer -run '^TestMuseUsageEvidence$' -count=1`) cover child
summaries before/after completion, duplicate summaries, retained child calls,
invalid owners and genuinely unfinished parent calls.

Historical 1.4.13, PR100 1.4.14 and the 2026-11-10 1.4.15-R8339.1 qualifications
observed 13 calls/nine records and workflow ten/seven. Those observations do not
describe the current pin. Historical PR73 counters remain unrecoverable from its
headless events/bootstrap traces. These counters carry no prices or charges.

## What timings mean

Use one column per review run and rows for the same stages when comparing runs.
Within a run, report each reviewer separately and distinguish native execution
from normalization, startup, consolidation, history, publication, and Check reporting.

- Parallel intervals overlap; adding provider durations is not total wall time.
- Workflow/ECS timing covers admission/task startup/image pull and stage completion.
  A running container cannot report its future stop time.
- Invocation/call indexes cover native process start/end and available model/tool
  events. Capturing a diagnostic file is not measuring inference time.
- Requested and resolved model identifiers can differ. Reasoning effort and
  Claude review intensity are independent measurements.
- Cgroup CPU/memory counters cover the container. Native PID diagnostics identify
  process activity; they do not make all container/tool CPU model inference.
- Absent measurements are **unknown**, never zero. Provider-emitted API durations
  can omit native review work; compare them with wall time and usage.

Exact safe Normalize and Consolidate instructions, inputs, schemas, outputs, and
validation results are retained in call logs. Normalization also binds the finding
CLI help text. Finding source bytes/code quotations are checked mechanically;
complete coverage does not prove correct interpretation or finding quality.
Consolidate's protected warning list can be empty; reasons stay private while
warning identities are visible. Advisory fidelity warnings do not block otherwise
valid publication.

Prepare retains phase measurements, screened request timings, and ECS startup
metadata in `runs/<run_id>/prepare/result.json.gz`. The same result
contains the original manifest and unified diff bytes. The manifest comes before
the measurements and diff so readers such as the dashboard can stop after it.
The manifest pins the diff and `snapshots/<run_id>/<sha256>.tar.gz` by size and
SHA-256. A retry can reuse an identical snapshot or write a different one before
committing the result. For a failed Prepare, look for `stage_failure` and
`prepare_failed_measurements` in the stage logs for the failing phase, measured
durations, and available ECS task identity.

Publish stores its outcome, timings, ECS task identity, resource summary,
marker and finding counts in `runs/<run-id>/publish/<generation>-<redrive>/result.json`.
After a confirmed history commit, `publish-result.v2` records the
`history_run_id` and the row's UTC `finalized_at` at microsecond precision. When the
row has a review, it also records `github_review_id` as a decimal string,
`github_review_url` and `publisher_login`. This includes reused publications
and synthetic fixture reviews. The review commit is the Prepare manifest's
`head_commit` whenever the row has a review ID.

The result describes the first orderly invocation that saved the file for its
generation and redrive. A retry checks the existing file and retains it. A retry
without a saved review can update the database timestamp, so the result's
`finalized_at` can be older than the current row's.
Search for `publish_result_storage_failed` in CloudWatch when the result is
missing. The index stores committed facts in `mar_index.publish_results`.
Both the index and the `review-diagnostics.v3` report keep synthetic publication
facts in `fixture_review_id`, `fixture_review_url`, and `fixture_publisher_login`.
The report represents all review IDs as decimal strings.

`published` means a GitHub review was created or verified and history was
recorded. `skipped` retains the review classification when available, or
`no_publishable_review`. Fixture success is `skipped` with `fixture: true`.
`failed` has classification `finalizer_failed` and a `failure_phase`. It keeps
the GitHub review ID and marker when GitHub accepted the review before
history failed. Failures decoding the request or opening the store appear in
logs because they occur before Publish can save a result.

For a hung or killed Publish task, look for INFO `publish_phase` records in
CloudWatch. Filter by run ID and follow the ECS task's log stream. The last
start without a completion identifies the in-flight phase, including lock
release, database or sampler cleanup, and the result write. A hard kill can
leave the result and its in-memory measurements unwritten.

Review, Normalize, and Consolidate results embed timings and ECS task metadata, including available
image-pull and container startup timestamps. They record the MAR process peak
memory and CPU, sampled task-resource summary, and reasons for unavailable
measurements.

Authentication has its own scoped timing. Device and browser approval remain
a separate human interval.
Canonical timing and capture sources are
[telemetry](../internal/telemetry/), [process diagnostics](../internal/reviewer/process_diagnostics.go),
and the [collector](../scripts/review-diagnostics.mjs).

Status worker timing appears as `stage_timing` logs at Debug.

ECS stage startup requires task metadata. Its read has a three-second limit
and ends before the host's completion reserve starts. A stage that starts inside
the reserve fails initialization with "stage started inside the host completion
reserve". A read that reaches the reserve fails with "host completion reserve
began during startup". Successful reads contribute task metadata to the stage
result.

## Operational logs

Each MAR stack's CloudFormation `LogLevel` accepts `DEBUG`, `INFO`, `WARN` and
`ERROR` and defaults to `INFO`. `DEBUG` covers MAR's own lines only; the
setup functions and the downloader keep dependency records, such as the AWS
SDK's, at Warning and above. Change it only after setup has completed and
while no review or update is running. Use one CloudFormation update per stack
whose logging should change, keeping its current template and every other
parameter's previous value. A review that is running or is admitted during an
application-stack change can fail, and that change also reruns database schema
provisioning.

Every CloudWatch log group managed by the application and update stacks
keeps 30 days.

Lambda creates the setup log groups and CodeBuild creates its build log groups
on demand. Those groups follow the account's CloudWatch retention settings,
while `ApplyBuildLogs` (`MultiAgentReviewerLifecycle`) retains build logs for
30 days.
[CloudWatch log retention](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/Working-with-log-groups-and-streams.html).

Go services and stage containers write one JSON object per log line. Lambda
functions and the CodeBuild worker log to stdout. Stage containers log to
stderr and reserve stdout for the stage outcome.

At `INFO`, search for `work_phase` in the task or Lambda log stream. Its
`operation` names the work MAR was about to begin. If the process died, the
last phase locates the operation it had reached. Use the task ARN or Lambda
request ID to find the stream. Use the run ID, generation and attempt fields
to match it to the review. A phase omits the execution ARN when its run ID
and generation name the review workflow execution.

`task_memory_pressure` warns when an ECS sample reaches 90% of the task
memory limit after subtracting reclaimable file cache. A sample without the
cache counter is not evaluated. The line includes usage, limit and current
phase. A spike between samples can go unobserved. After a warning, the next
one needs usage to fall below 80% and return to 90%, at least a minute later.
`task_kill_unexplained` comes from the ECS STOPPED observer and includes the
task ARN, exit code and reason category. It reports an unexplained exit 137
when existing stop diagnostics are silent. A redelivered STOPPED event can
repeat it.

| Field                      | Meaning                                                              |
| -------------------------- | -------------------------------------------------------------------- |
| `time`, `level`, `msg`     | UTC time, severity and event name                                    |
| `component`                | Program role or stage that wrote the line                            |
| `task_arn`                 | ECS task ARN, read at container startup or later (see below)         |
| `lambda_request_id`        | Lambda invocation ID on records with invocation context              |
| `codebuild_build_id`       | CodeBuild build ID for the install or update worker                  |
| `http_request_id`          | Function URL request ID shown as the Support reference               |
| `github_request_id`        | GitHub request ID                                                    |
| `service_request_id`       | Upstream service request ID                                          |
| `run_id`, `execution_arn`  | Review run and Step Functions execution                              |
| `generation`               | Recovery generation when available to the stage                      |
| `provider`, `reviewer_id`  | Review provider and reviewer instance                                |
| `provider_attempt_id`      | Provider review attempt                                              |
| `normalization_attempt_id` | Consolidate attempt that links the per-reviewer Normalize results                                      |
| `launch_attempt`           | Launch attempt a valid reconciliation request states; the first is 0 |
| `attempt_id`               | Provider sign-in attempt                                             |

If ECS metadata is configured and the startup read fails, the container warns
once with `task_identity_unavailable`, and its lines carry no `task_arn` until a
later read succeeds. When the lifecycle gate is configured
(`MAR_LIFECYCLE_TABLE`), that failure ends the stage at the gate
(`stage_maintenance_registration_failed`), so nothing reads again. Otherwise
the sign-in stage and ECS completion read the ARN again while no read has
succeeded; sign-in warns with `auth_task_identity_unavailable` if its read also
fails. Once a read succeeds, the container keeps the ARN. Later lines carry
it when it has the canonical cluster-qualified ECS task ARN shape. The
heartbeat can also use the ARN from the sampler's own metadata read. Lambda
startup records and messages bridged from the Lambda runtime library may carry
only the common fields.

Review, Normalize, and Consolidate emit an INFO `heartbeat` at startup and
every 60 seconds while the command is alive. It includes elapsed time and the
active phase. Other stages emit their heartbeat at DEBUG.
This includes time spent in cleanup and trusted completion. `sequence` starts
at 1 for each task and advances per scheduled attempt. Join with other task
records by `task_arn`, or find the run's heartbeats by `run_id` when available.
An agent heartbeat also carries the screened `provider`, `reviewer_id` and
`provider_attempt_id` available from its request. When the request omits
`reviewer_id`, it defaults to the provider. Sequence 1 marks command startup.
A stage attaches `generation` after checking stored recovery input. A missing
sequence or final heartbeat does not identify the cause of an exit.

Task containers send their lines to CloudWatch Logs through the `awslogs` driver
without blocking: lines wait in a 10 MiB buffer, so a slow CloudWatch Logs never
stalls a review. If CloudWatch Logs cannot accept lines for long enough to fill
the buffer, further lines are dropped without notice. A gap in a task's
heartbeat `sequence` shows that a heartbeat was dropped, because the task
advances the sequence with every heartbeat it writes. Other lines can be
dropped with no such sign, between two delivered heartbeats or after the last
one, including the lines about how the task ended. How often either happens
awaits measurement on an installation.

`part` names the active top-level stage timing span. Publication uses a `finalize` marker for its main work. `part` is absent between
spans and for sign-in and catalog tasks.
`agent_output_bytes` is the number of bytes of agent output MAR has read so
far in this step, and it only grows. Review counts the stdout and stderr MAR
reads from the native process, including continuation output. Normalization and
consolidation count the provider stdout and stderr that the existing follower
reads from each turn's detached worker. Review, Normalize, and Consolidate emit
INFO heartbeats and start the counter at zero. For detached workers it is a
lower bound: output MAR could not read is not in it, such as a file removed
before it was opened, a capture gap, output past an evidence limit, or a worker
still writing after a failed turn. A count that has stopped growing means
either the agent is quiet or MAR cannot see its output.

Search by run ID for Info `work_phase` operations such as `checkout_snapshot`
and `commit_snapshot`. Verify Prepare and its review range in
`prepare/result.json.gz`. Check writes and consequential skips
emit Info `github_check_receipt`. The Check shows the current status, and the
attempt manifests and workflow history hold the underlying outcomes.

In task log groups, use the task ARN to find the last phase, failures, memory
pressure and stop evidence. Include `heartbeat` for Review, Normalize, and Consolidate tasks at the default log level.

```sql
fields @timestamp, level, msg, operation, reason, part, memory_bytes, cpu_percent
| filter task_arn = "<task-arn>"
| filter msg in ["work_phase", "stage_failure", "task_memory_pressure", "stop_requested", "task_killed", "task_kill_unexplained", "heartbeat"]
| sort @timestamp desc
```

The top-level `request_id` name is reserved for a future review request ID.

Search for Error `stage_failure` when a stage could not finish, and Error
`consolidate_completion` when consolidation could not produce a review.
A committed reviewer or normalization failure can appear at Warning in
`review_completion` or `normalize_completion`. These messages retain Error
when required work or evidence could not be retained, and `review_completion`
is Error when shared credential storage failed (`phase=auth-source`,
`classification=launch_failed`), as the primary or a secondary failure. Error
`provider_reconciliation_failure` identifies a launch that could not be
reconciled. The Warning `provider_launch_reconciliation` identifies a failure
recorded for one branch. Search for Error `service_failure` for an unhandled
AWS operation and for Debug `service_failure` when tracing expected absence or
retryable attempts.

A Normalize task that finds its branch's native review failed writes an Info
`normalize_completion` with `status=skipped` and
`skip_reason=skipped_native_failure`. It has no `committed` field, so
`committed=false` still means only a failed commit. It writes no Normalize result. A branch for which no Normalize task ran has no
`normalize_completion`; the reporter's `review_normalize_branch` carries the
branch's `extraction` status, which can also be `skipped_native_failure`.

On the 64th distinct `execution_evidence_gap`, the Error includes
`gap_count=64` and `limit_reached=true`. This count describes the retained
gaps.

Search for Error `review_status_update_failed` for the cause of a failed status
update. When the report made after the execution ends finds a stored record that
exists but fails verification, and that failure is not already returned as
`review_status_update_failed`, Error `review_evidence_unavailable` names the
`evidence` (`review`, `extraction`, `normalization` or `fidelity_warnings`),
the `reviewer_id` where it applies and `classification=invalid_manifest`. The
same Error, with `evidence=fidelity_warnings` and
`classification=missing_outcome`, names a fidelity-warnings record that
successful consolidation referenced but that is missing. The workflow's own report
step, which runs before the execution ends, does not write it; a retry of the
later report writes it again. No other missing record is logged: the Check shows
it, and a step that an interrupted, failed or timed-out execution cut short has
that execution's own failure records. When a Normalize branch's status cannot be derived, or its launch
failure cannot be recorded, Error `review_normalize_branch` names the
reviewer, provider attempt and ECS `task_arn` when available, and states with
`failure_recorded` and `record_failure` whether the branch's failure evidence
was saved. Search the Info Check receipt for the observed write or a superseded skip. A skipped
automatic review's resolved head, policy decision and checkpoint are in
`admission.json`.

The Debug `read_status_artifact` timing event records the run, object key as
`resource`, outcome and digest of present objects, including empty objects.
Fidelity warning counts come from the verified warnings artifact.

The recorder retains join facts in the execution-end record. The Status worker
logs `review_join` at Info for a normal join, Warning for degraded inputs on a
passed join, or Error for a blocked join. The log includes the run, execution,
invocation when available, decision, and expected and received counts. The
Debug `review_join_instances` log includes Review and Normalize result paths.
The worker reads both result manifests and marks invalid evidence on the
affected branch. When reporting stops early or a read failure prevents
verification of either result, the worker logs `review_join_unretained` with
the decision, received count and reason. An out-of-scope request or a rejected
resume-canary target is Info.

| Cause field                        | Meaning                                                                                       |
| ---------------------------------- | --------------------------------------------------------------------------------------------- |
| `error_types`                      | Up to eight error types in depth-first order, including joined causes                         |
| `detail`                           | MAR-authored explanations, joined with `; ` and limited to 2,048 bytes (see below)            |
| `aws_service`, `aws_operation`     | AWS client and operation that failed, when they match the expected name shape                 |
| `error_code`, `service_request_id` | Upstream code and request ID when they are identifier-shaped and not credential-shaped        |
| `service_http_status`              | HTTP status returned by the upstream service                                                  |
| `transport`                        | Dependency or transport category, such as `service`, `dns`, `timeout` or `connection_refused` |
| `sqlstate`                         | PostgreSQL's five-character error code                                                        |
| `errno`                            | Fixed operating-system description, such as `permission denied`                               |

The shared writer renders an error passed as an attribute using its Go type.
When a Lambda handler returns an error and no Error record was written with
the invocation context during the invocation, MAR writes `invocation_failed` at
Error with the invocation ID and available cause fields. Any Error record
counts: a handler that logs one failure at Error and then returns a different
error leaves the returned error to the runtime's own payload record. A panic
always writes that event with `panic=true`, `panic_type` and up to 4,096 bytes
of the current goroutine's stack. The AWS Lambda runtime still receives the
original handler error or panic and writes its own failure record, which
contains the returned error's text; MAR does not screen that record.

A cause field is absent when the dependency did not supply that value; for
example, a transport failure has no `error_code` or `service_request_id`. A
stored service diagnosis keeps its `unavailable` placeholders, but they are
never written as cause fields.

AWS metadata is flat on failure records. A value is written only once it
passes its screen. If a value is rejected,
the next error that supplies the field is used. Service and operation names are
written only when they are identifier-shaped; a name may contain single spaces
between up to four capitalized words, such as `Secrets Manager` or `ECR Public`.
A dependency failure's identity (`aws_service`, `aws_operation`, `error_code`,
`service_request_id` and `service_http_status`) is taken together from one
failure: when failures are joined, from the first joined failure, in depth-first
order, that has at least one of those values, and never combined across joined
failures. A join of a single failure is the same failure. A wrapper above the
join, such as the SDK's operation error, supplies those fields only when no
joined failure has any. A context expiry or cancellation has no identity, so it
never displaces a joined dependency failure. `transport` is `timeout` or
`cancelled` whenever any error in the failure reports a context deadline or
cancellation. That includes MAR's own context expiry or cancellation, and also
any dependency error that reports the same condition, so a dependency's own
deadline error is also reported as `timeout`. Otherwise `transport` is the
first category that any error in the same failure reports.
`sqlstate` and `errno` come from that failure when it has them, and otherwise
from the first joined failure that does.

`detail` lists authored explanations in depth-first order. On each branch of a
joined failure it takes only the first authored error's explanation, which
speaks for that error's own causes; an authored error below it is not listed.
An explanation already contained in an earlier one is skipped. An explanation that
contains a credential form is left out. The first
explanation is cut at 2,048 bytes, and a later one that would exceed that
limit is left out.

Each HTTP status a record carries is named for whose status it is:

| Status field          | Meaning                                                              |
| --------------------- | -------------------------------------------------------------------- |
| `response_status`     | Status MAR returned for the request it handled                       |
| `service_http_status` | Status a dependency returned, such as AWS or the MAR account service |
| `github_status`       | Status GitHub returned                                               |

No log record covered here writes `http_status` as its own field. Stored
timing events and stored service diagnoses use `http_status`. An authored
explanation can also include HTTP status in `detail`.

The Debug retry record `operation_failed` uses the cause fields alongside the
operation and attempt; for an S3 object operation, it and `operation_recovered`
also carry the object `key`. A database connection attempt that schedules a
retry uses `operation_failed` with `operation=database_connect` and `retry=true`.
A resume that fails for good ends with one `database_connect_attempt_failed`
with `retry=false` for its last attempt, also when that attempt's announced
retry never ran because the wait was cancelled or reached the resume deadline;
that attempt then has both lines. Both carry the attempt, stable connection
reason and available SQLSTATE, OS and transport facts. Their time is the time
since the resume began: `resume_elapsed_ms` on `operation_failed`, which has no
`elapsed_ms` because that field means one attempt on other `operation_failed`
records, and `elapsed_ms` on `database_connect_attempt_failed`.
The `stage_completion_failed` record carries its authored explanation in `detail`.
`status_queue_delivery_incomplete` carries the queue message ID and its cause. When a fresh queued report writes
`review_status_update_failed`, that Error includes the screened `message_id`
and callback-facing `report_error_type`. Queue failures such as an uncertain
claim or an expired deadline before reporting use `status_queue_report_failed`.
`lifecycle_wake_failed`, `lifecycle_wait_unparked`
and `lifecycle_wait_unreleased` keep their explanation in `reason` and include
any available dependency fields. `preparation_workspace_cleanup_failed` adds
`errno` and the error type chain to the existing workspace and operation.
`github_invalid_response` carries the request diagnosis in `detail`, with
each GitHub value in it (request ID, rate-limit headers and validation
resource, field and code) passed through the log field screen; the error's own
text and stored evidence keep the stored projection.

A code or request identifier from a remote party, such as GitHub, AWS or the
MAR account service, is written to a log field only when it is
identifier-shaped (at most 128 letters, digits and `_.:/+-`) and not
credential-shaped; otherwise the field is absent. Container startup, resource
heartbeats, `target_task_arn`, and `task_killed` use the canonical
cluster-qualified ECS task ARN screen, whatever the ARN's length.

Where a service failure still supplies an explanation only as text, the
existing string can remain. This includes AWS Backup's
`lifecycle_backup_failed.status_message` and CloudFormation's
`lifecycle_change_set_failed.reason`. MAR's log records never write the MAR
account service's own message; a Lambda handler that returns the service's
error, such as the scheduled `lifecycle_metadata` report, leaves its text in
the Lambda runtime's own failure record. On `installation_details_report_failed`
and `browser_install_failed`, an account service code is explained in `detail`
by MAR's fixed explanation of that code, or by one fixed sentence for a code
MAR does not recognize; the code itself is never part of `detail`.
`installation_details_report_failed` also carries the screened `service_code`,
`service_http_status` and `service_request_id`, and `browser_install_stopped`
carries them as `service_error_code`, `service_http_status` and
`service_request_id`. The account service writes its own record of
a failure only on its installation connection route
(`POST /api/installation-downloads/connect`) and for an unexpected failure it
reports as `licensing_unavailable`; for any other failure the request ID finds
no service record, so MAR's explanation is the only description. Any other
`browser_install_failed` failure that MAR did not author is explained by the
lifecycle diagnostic shown on the update page: an AWS error code (`AWS error`
when the code fails the log field screen), the text of an unwrapped Go
`errors.New` value, or a fixed sentence naming the error's type, with a fixed
note when the data ended early. Its cause fields are beside it.

S3 `service_failure` records also include `s3_phases`, `s3_last_phase`, elapsed
time, requests written, connection reuse, deadline cause, and the verified-upload
attempt number when present. SDK spans cover credential, authentication scheme,
endpoint and signing work; HTTP milestones cover connection acquisition, DNS,
connect, TLS, request write and first response byte. Counts and durations are
local observations, not AWS server timings. An absent milestone means it was
not observed (for example DNS/TLS can be skipped on a reused connection).
These fields never contain request headers, URLs, network addresses, credentials
or response bodies. `artifact_upload_reconciled` and `operation_recovered` show
successful recovery; exhausted/permanent failures stay explicit.

### Lambda platform logs

The application and update Lambda functions use JSON logs with AWS system level
`WARN`. New installations also use these settings for the browser setup
functions. A MAR update leaves the original setup stack in place, so its
functions keep their existing log format and settings. MAR's `LogLevel`
controls which application lines are written.

At system level `WARN`, a routine successful invocation writes no AWS system lines.
When a handler returns or raises an error, the invocation writes only the
application or runtime error line. On a timeout or an out-of-memory kill,
Lambda writes `platform.runtimeDone` and `platform.report` with the failure
status. Both were observed on a Python function and are not yet confirmed on a
Go function.
Look up the invocation by `record.requestId` in the AWS events and by
`lambda_request_id` in MAR's Go logs. AWS system events display their
timestamp in `time`.
[Lambda system log levels](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-log-level.html),
[platform event schema](https://docs.aws.amazon.com/lambda/latest/dg/telemetry-schema-reference.html).

### Reporting and recovery

Normalization branch reporting is in **ExtractionStatusLogs**; serialized Check
publication and other reporting are in **ReviewStatusLogs**. Pre-handler invocation
throttles appear in Step Functions history because the handler could not log.
Browser setup and update workers emit structured records with authored failure
categories, stack/change-set identities and service metadata. CloudFormation
also retains its reasons in the owning account's private stack events.

Search for Warning `webhook_decision` with a failed signature check
(`code=signature_missing`, `signature_prefix_missing`, `signature_not_hex` or
`signature_mismatch`) or `code=installation_not_configured` when deliveries are
being refused. Ordinary
4xx refusals appear on the same record at Info. For a suspended GitHub App
installation or invalid installed permissions, search for Error
`github_readiness_failed`. The management page's corresponding
`management_readiness_not_ready` record appears at Info. A review-list request
that times out verifying findings counts returns 503 and writes Error
`management_operation_failed` with `reason=review_findings_count_timed_out`.

Search for Debug `model_catalog_discovery_failed` with
`reason=connection_changed` for a catalog refresh made obsolete by a changed
connection. A failure to retire that refresh is an Error on the same record
with `operation=retire_obsolete_refresh`. When any other refresh result cannot
be saved, Error `model_catalog_commit_failed` carries
`operation=commit_catalog_result` and the cause.

HTTP response lines are Debug. When the update page answers 503 because it
cannot read its installation binding or sign-in configuration, Error
`lifecycle_http_unavailable` names the `operation` and `reason`, with the cause
and `http_request_id`. A binding that installation has not written yet also
answers 503; that refusal is Info `lifecycle_http_unavailable` with
`reason=binding_missing`. The same record appears if the binding is lost after
installation.

Status reporting runs separately from the review. Failed reporting can leave a
stale/missing Check while the underlying work succeeds. Inspect reporting logs
and committed review/publication state before repeating model work. Update verification can fail after resources were applied; use the independent
[browser update controls](browser-upgrades.md) to retry verification or resume
the same target as appropriate.

For publication, retain safe request/status/rate-limit metadata, artifact
identity, and response digest. Never treat an unreadable review or storage object
as confirmed absence. The Publish task's marker/readback verifies a pinned-head
publication; repeated publication must reconcile it rather than post another.
Detailed event/field contracts are maintained in the boundary implementations,
[Publish task](../internal/publish/), and [status sources](../infrastructure/lib/stack.ts).

### Hidden attribution lines

An inline comment's body may begin with one hidden line that identifies the
Consolidate attempt and the findings behind the comment:

```text
<!-- mar-review-comment n="<consolidation attempt id>" f="<finding id>[ <finding id>...]" -->
```

The line is followed by a newline and the comment's visible content, which
must not be blank. The attempt is the attempt whose output holds the body. The
finding IDs (`<reviewer key>-entry-<n>`, at most 90 bytes each) are the
findings the comment stands for: at least one, distinct, separated by one
space. The line is at most 8,192 bytes including its newline, and it counts
toward the body's existing size limit like any other content. It is a Markdown
HTML block of its own, so no content after it can make it render. GitHub does
not display HTML comments, but anyone who reads the raw Markdown (for example
by quoting or editing the comment, or through the API) sees the line. It
carries identities only. The summary carries no such line.

This release only accepts the line; nothing writes it yet. Consolidation,
which decides the groups and renders the bodies, will write it in a later
release, after this one is installed, so that a release rolled back to this
one can still read that output. Until then the Publish task posts byte for byte
what the previous release posts. Every reader of consolidated output accepts
exactly one well-formed line as the first line of an inline body and rejects
any other use of the reserved `<!-- mar-review` prefix exactly as before: a
malformed, misplaced, repeated or over-long line, a line naming another
attempt, a line with nothing after it, and, where the reader already holds the
attempt's findings, a line naming any other finding.

These readers hold the attempt's findings and check that every finding the
line names is one of them:

- verification at Publish of the stored output, against the findings of
  the normalization results it verified, after which the body is posted unchanged;
- the Consolidate step's own check of the review it renders, against the findings it
  grouped (today every body it renders begins with the visible attribution
  header, so none begins with the line);
- the review detail page, against its verified consolidation evidence; it then
  locates findings in the body after the line and shows a body without it;
- the local review preview, against the verified findings of the run's
  normalization results; it prints a body without the line.

These readers check only the line's attempt and the form of its finding IDs,
because they hold no findings without a new read:

- verification at Publish of output whose consolidation manifest records
  no input, so no normalization is verified;
- the review detail page when the consolidation evidence cannot be read, where it
  falls back to listing each inline comment, shown without the line.

`findings.RevalidateAttempt` with an empty `findings.Attribution` and
`publish.Render` both reject attribution lines. The offline diagnostics script
verifies the consolidated output's size and digest and never displays its content.
The finding tool still rejects the prefix in a reviewer's comment because
only MAR writes the line.

The receipt that joins GitHub comment IDs to these findings belongs to the
later response stage; this release writes no receipt.

### Stop requests and killed tasks

`stop_requested` is a Warning for a recognized stop reason. MAR starts its
write immediately before it sends the first signal to a subprocess, requests
cancellation of a detached model worker, calls ECS `StopTask`, or makes the
completion wrapper's hard exit. A timer ending a context, a cooperative return,
and ordinary post-completion cleanup produce no stop line by themselves. Every
stop waits at most 200 milliseconds for its log write, so a blocked log stream
cannot hold a stop. A line still blocked then can be written after the stop or
not at all. The line's timestamp therefore does not prove that it preceded the
stop, and a missing line does not prove that no stop was requested. A detached
worker cancelled while cleaning up a failed turn gets a line only when the
reason is known at that point. If the reason becomes known later and the cancel
is retried, the line's write starts before that retry, after the first cancel.

- `reason` identifies the observed bound or action. Child processes can report
  `native_timeout`, `deadline_reserve`, `stage_deadline`, `execution_deadline`,
  `local_execution_ceiling`, `completion_deadline`, or `task_canceled`. A
  catalog refresh reports
  `job_expired` for its job's expiry. Sign-in stops report `sign_in_ended`, update cleanup reports
  `workflow_ended`, and Antigravity's first stall signal reports
  `renderer_stall`. The ECS completion
  wrapper reports `completion_deadline` for its hard exit, with `target`
  `own_process`.
- `target` is `native_process`, `own_process`, or `task`. An ECS stop request
  includes `target_task_arn` when it is a canonical ECS task ARN.
- `output_saved` is false when the stage's heartbeat counter has observed
  agent output and the complete output is still uncommitted at the stop. This
  applies to native review and detached normalization and consolidation workers.
  Other stop sites and invocations without the counter omit the field. Output
  can still be retained after the stop request.

Hosted review, normalization, and consolidation cut off native work 221 seconds before
the first of the execution deadline, the ECS completion deadline and the local
execution ceiling, or at the native timeout if it comes first. The cutoff stops
native processes through the native timeout's path, with the stop reason
`deadline_reserve`. Once the cutoff has fired the stage is out of time, so no
other classification matters: when hosted review or a model call of normalization
or consolidation fails after it, or would start after it, the stage records a
timeout in phase `native_work`, whatever the agent returned. The timeout
replaces only the primary failure; secondary failures stay attached and are
recorded as before. Native work that succeeds after the cutoff records its
success. An adapter's own deadline checks see the native-work bound, so near the
cutoff they can end work slightly before it with their own classification, such
as Antigravity declining a continuation with
`continuation_deadline_insufficient` or a startup retry with
`startup_retry_deadline_insufficient`. A native process's retained `started`
event records that bound as its deadline. Review records the reason
`deadline_reserve` in `review_completion`; normalization and consolidation record only
the phase, which nothing else produces, in `normalize_completion` and
`consolidate_completion`. Work that runs no agent, such as fixture normalization
and consolidation, or consolidation with no findings, completes as usual. A detached
dispatch launch in flight runs to its existing 30-second bound, which the
reserve counts, and its agent is then stopped. The reserve covers one successful
pass through the steps that retain agent output, commit the timeout result, and
send the completion callback; `internal/reviewer/deadline.go` gives its
arithmetic. It excludes launch recovery, a second detached close, and credential
release. Diagnostic follower joins, detached dispatch file copies
to EOF, and the capture drain's wait for its uploader after the drain timer
cancels it have no deadline of their own and are expected to take well under a
second on local disk. If shutdown overruns the reserve, the existing hard exit
ends the process. Saving on a signal follows the existing path.

The `ecs-stopped` Lambda logs `task_killed` when an ECS STOPPED event
establishes that the workload started and was stopped externally or ran out of
memory. It evaluates every accepted delivery. Count kills by distinct
`task_arn` because a redelivery can write another line for the same task.

The writer covers all 28 default MAR task-definition families in the
application cluster (plus 3 opt-in canary families when synthesized with
`-c resumeCanaryRepository=<owner>/<name>`):

| Families                                                                  | Count | Launch groups                                               |
| ------------------------------------------------------------------------- | ----: | ----------------------------------------------------------- |
| Review, normalization and consolidation                                   |    15 | Review and configured resume-canary workflows               |
| Preparation and publication                                               |     2 | Review and configured resume-canary workflows               |
| Provider sign-in                                                          |     5 | The provider's connection workflow or direct hosted sign-in |
| Provider model catalog                                                    |     5 | Model catalog workflow                                      |
| Lifecycle SQL                                                             |     1 | Application stack provisioning and updates (`Check`)        |
| Opt-in canary review, normalization and consolidation (`-c resumeCanaryRepository`) | 3 (opt-in) | Configured resume-canary workflow                 |

The observer logs independently of the durable stop report. For preparation,
publication and other stop-only task families, the line includes the
configured `task_definition_family`. For a task without a review run, use
the family and `task_arn` to identify it. The line also carries the
observer component, timestamp, level, `lambda_request_id`, screened `stop_code`
and numeric `exit_code` when available. Review identifiers, raw groups,
overrides and AWS's original reason text are omitted. Use `task_arn` to join
the line to container logs and to `target_task_arn` on a stop request.

A stop carrying MAR's exact workflow cleanup reason is a Warning with
`stopped_reason=workflow_ended`. Direct hosted sign-in cleanup is a Warning with
`stopped_reason=sign_in_ended`. Other qualifying stops are Error.
An abandoned browser sign-in normally ends inside its task: the sign-in stage
stops itself after 15 minutes, before its connection workflow's 20-minute
limit, and that ordinary exit writes no kill line. A catalog task likewise ends
its discovery when its job's 10-minute window, which starts before the
workflow, expires. If a sign-in or catalog workflow times out or is stopped
while its task still runs, the task can be stopped by MAR's lifecycle cleanup,
which is a Warning with `stopped_reason=workflow_ended`, or by Step Functions.
A Step Functions stop carries text MAR does not set and is an Error. On an
installation, stopping a review's execution gave its running task the stop code
`UserInitiated` and the reason `The Task state in AWS Step Functions execution
[<execution ARN>] which was managing this resource was aborted`. The kill line
carries no `stopped_reason` for it. For a review workflow's task,
`ecs-stop-reports/<sha256(task ARN)>.json` records `stopped_reason` as
`task_state_aborted`; sign-in and catalog tasks have no such file. A stop
caused by a workflow time limit has not been observed.
`stopped_reason` and `container_reason` can identify `out_of_memory` when the
event establishes that cause. An external stop with no recognized reason
carries the stop code alone for its cause. An ordinary exit, a generic exit code
of 137 or a failure before the workload starts produces no kill line. Use the
container and workflow evidence in those cases. A delivery failure can leave
a stop report without a corresponding log line.

Select the container, STOPPED observer and relevant lifecycle log groups in
CloudWatch Logs Insights. Where heartbeat logging is available, the first
heartbeat in this descending timeline is the last one received for the task.

```text
fields @timestamp, component, msg, level, task_arn, target_task_arn, reason,
       task_definition_family, output_saved, stop_code, exit_code,
       stopped_reason, container_reason
| filter task_arn = "TASK_ARN" or target_task_arn = "TASK_ARN"
| filter msg in ["stop_requested", "task_killed", "heartbeat"]
| sort @timestamp desc
```

### Retained ECS stop reports

Resume uses `ecs-stop-reports/<sha256(task ARN)>.json` with a valid stop code
as durable stop proof. History or live ECS can still supply independent proof.
Resume checks successful workflow termination and the active task inventory
for every attempt.

## Fargate CPU and memory usage

At Info, search for `task_resource_usage` with `summary_type="final"` by
`task_arn` or `run_id`. Tasks with a valid ECS metadata endpoint write one
summary when the sampler shuts down. The summary reports sample and error
counts, CPU average, p95 and peak as fractions of allocated CPU, and peak
memory usage. The working-set peak excludes reclaimable file cache when that
counter is available. A missing measurement indicates insufficient usable
samples. An abrupt kill can prevent the final line.

Search for `heartbeat` by `task_arn` at the default INFO level for Review, Normalize, and Consolidate. Its
`memory_bytes` is the latest accepted raw container memory sample, including
file cache. Its `cpu_percent` is the latest measured interval's percentage of
allocated CPU. A start, stale sample or CPU counter reset may leave fields
absent. `task_resource_usage_unavailable` at Debug gives the reason when a
metadata endpoint or sample is unavailable. The stage can continue.

At the default level, search for Warning `task_memory_pressure` by task ARN or
run ID. The line names the phase, working-set usage and task limit. A short
spike can occur between samples. Use the retained ECS stop report and
`task_killed` or `task_kill_unexplained` to investigate termination.

## Antigravity stalls

The native stall detector requires two minutes without stdout progress plus
sustained 80% user CPU in the **native PID**. Child-tool CPU alone does not qualify.
It captures scoped diagnostics, sends SIGQUIT for native stacks, and performs
bounded process-group cleanup.
The native failure remains explicit; successful siblings can still publish.
Detected stalls never automatically continue. Only the narrowly recognized
terminal interrupted-stream ERROR, with no native run error, can receive
exact-session continuation; that remains the same review attempt. Inspect retained diagnostics before attributing the stall
to MAR or repeatedly spending provider allowance.

### Antigravity startup failure recovery

The direct Antigravity reviewer (`agy --print --output-format stream-json`) may
perform at most one fresh-start retry inside the same review attempt and
original deadline when positive, complete structured evidence proves no review
work began:

- **Structured zero-work stdout:** strictly one valid JSON `result` line (no
  `init`, `step_update`, or `error` events, no extra or blank lines, and no
  duplicate keys) with explicit `conversation_id: ""`, `status: "ERROR"`,
  `response: ""`, a non-empty `error` string that is not an already-recognized
  upstream model API error or stream interruption, `finished_reason: "error"`,
  `num_turns: 0`, `duration_seconds: 0`, and a `usage` object whose five token
  counters (`input_tokens`, `output_tokens`, `thinking_tokens`,
  `cache_read_tokens`, `total_tokens`) and any additional present counters are
  all `0`.
- **Clean terminated process and intact state:** confirmed Linux process-group
  and whole native-UID container lifetime termination (so only hosted
  `NativeUID` container runs with verified container-wide termination can
  retry; local uncredentialed CLI invocations and non-Linux hosts never retry),
  independent EOF confirmation on both stdout and stderr without
  overflow or pipe-drain wait delay (including on nonzero exits), clean
  non-signal exit without stall or secondary failure, active context, no
  recognized authentication, usage-limit, or sandbox failure, usable shared
  credentials with any refresh saved, intact checkout (`clean`), and sufficient remaining original
  deadline. Only fresh starts and fresh retries (`conversation == ""`) can
  receive the attempt-level startup classification; a same-session continuation
  after prior work never does.

The retry waits one second, projects a fresh private home/app-data directory
with credentials from the same shared store, writes its own diagnostic log
(`native-debug-retry.log`), preserves both invocations in the evidence index,
and is mutually exclusive with stream continuation (at most two native
invocations total). This preserves MAR's recovery guarantees—no duplicate paid
review, confirmed predecessor termination, intact checkout, and no fabricated
result.

When a proven zero-work startup failure cannot be recovered (the retry also
fails before starting work, or insufficient original deadline remains while the
checkout stays clean), MAR records `classification: native_failed` in the
MAR-authored `startup` phase (`native_startup_failed` or
`startup_retry_deadline_insufficient`) with no schema or `Resume review`
eligibility change. Only that exact MAR-authored reviewer failure receives the
Check and partial-review explanation stating that this reviewer never began work
and that an authorized user can start a fresh manual review in the MAR workspace
(which can repeat completed work and consume usage). Every other failure keeps
its existing explanation.

## Recovery evidence

A recovery generation retains its own execution input and attempt identities,
links reused native successes, commits fresh Normalize and Consolidate results, and publishes
against the original pinned commit. Corrupt/missing predecessor evidence or
unproven termination blocks admission. A new Check represents each attempt; the
failed predecessor remains truthful. See the
[hosted resume canary](review-qualification.md#hosted-resume-canary) for a repeatable
qualification of that lifecycle and its synthetic-provider limitations.

### Normalize and Consolidate startup failure recovery

Normalize and Consolidate each allow one startup retry per stage. MAR waits
one second, then continues the same Agent Layer 1.15.0 handle with the same
prompt when enough stage deadline remains for the 30-second launch publication
bound and at least three seconds of work, and when the retry fits in the call
log budget. Launch publication keeps its existing uncancellable 30-second bound
so MAR retains the detached worker's invocation ID and can stop it if the stage
is cancelled while launch is in flight; invocation recovery and worker cleanup
keep separate limits.

Both `dispatch wait --condition termination_confirmed` and `dispatch.json` must
identify the same failed invocation and confirm termination with
`prompt_delivery: "not_delivered"`. The record may report `interrupted` and
must show exit code 70, a fenced `intent-before-start` launch, and no output
timestamp. Only a failure before launch with no process identity or an
Antigravity or Grok ACP failure before `session/prompt` qualifies. A fresh
attempt must have no provider session. A correction must resume the confirmed
session from the preceding turn.

MAR declines retries for incomplete evidence, truncated provider stderr,
changed tool state, unusable credentials, or authentication, quota or
sandbox failures. This includes pre-launch login checks, ACP authentication
failures and ACP setup error `-32000`. Both attempts remain in the call log
and execution evidence. An exhausted transient failure stays `native_failed`
and does not change eligibility for `Resume review`.

## Event-driven review recorder

The recorder consumes raw ECS STOPPED and Step Functions terminal events from
two EventBridge rules through a private, encrypted SQS queue. Coverage starts
when the new rules receive events, including events for already running work.
Queue bodies can contain execution inputs, outputs and ECS overrides. The
recorder never logs or stores a queue body as evidence.

The recorder creates each of its two record types once per key. The first
valid body wins.

- `ecs-stop-reports/<sha256(task ARN)>.json` (`ecs-stop-report.v1`) for each
  stopped task of a review workflow: the task's identity, stop code, host
  container exit code, AWS task times and stop-reason categories. The full
  ECS reason text is not stored.
- `runs/<run-id>/execution-end/<generation>-<redrive count>.json`
  (`execution-end.v1`) for each terminal attempt of a Review or configured
  ResumeCanary execution (plus historical Fixture records): terminal status, start and stop times,
  admission outcome, control-state intervals, history event ancestry and
  times, and ECS launch identities. A redriven execution keeps one record per
  terminal attempt. A history event keeps a failure's error name when it
  passes screening, and the task ARN and committed result digest of an ECS
  success reported through the completion broker. The gate report state
  carries screened join results, including callback failures and branch
  attribution. The state name identifies the verdict. Raw history payloads and
  event causes are omitted.
- The first saved generation-zero end record that found the description Prepare
  stored carries `review_description`. The screened `review-description.v1`
  observation, `runs/<run-id>/prepare/description.json`, is bound to the
  manifest bytes stored in the Prepare result and captures the pull request's title, author, head and base refs and
  repositories as GitHub reported them to Prepare. A later redrive can
  recover the observation when no earlier cut saved it. Readers collapse
  repeated identical observations across retained files.

The diagnostics collector reports the longest cut per execution in `workflows`,
with one row per execution ARN and generation. `workflow` shows the original
execution when available.

A fact a record cannot state is named in its `unavailable` member with a
reason.

No review description is produced for synthetic fixtures, when preparation
failed, stopped or was skipped before it stored one, or when the stored
description is invalid. Resume generations use the original run's description.
Executions of releases whose preparation ran in Lambda carry it in the
preparation response in Step Functions execution history instead.

The recorder bounds what it reads and writes, for example 25,000 history
events for an execution and 32 MiB for an end record. An execution or record
over a size bound is refused and leaves a gap for that record.

### Delivery, recovery and operations

A successful delivery produces zero application and platform log bytes.
Conflicting or invalid stored records produce an Error and are acknowledged.
The recorder retries a failed write within the five-second record I/O bound; a
write that stalls for the whole bound is redelivered by the queue. A delivery
returned to the queue after a failure logs `review_recorder_failed` with
bounded, screened cause fields and, for a failed S3 write, a summary of its
request phases. It is an Error on the final receive, when the receive count is
unknown, or when S3 answered with a 4xx refusal that is not a timeout, throttle
or conflict (such as access denied); every other failure, including one with no
response, is a Warning. The recorder quietly retries a closed maintenance
writer gate, a throttled, timed-out or unavailable AWS read, a missing
execution, and a history that may still be lagging behind its terminal event,
and logs these at Error only on the final receive. A delivery that keeps
retrying eventually reaches the dead-letter queue after the receive limit. The
recorder uses the same 30-day log retention as the application's review
status function.

During an update, a leftover recorder registration can hold the drain for at
most about four minutes after the gate closes. If a lost registration
response or failed cleanup leaves a writer registered late in a slow drain,
the update can exhaust its 15-minute drain limit and abort before Apply,
after which it can be restarted.

The 15-minute SQS visibility timeout and 40 receives give roughly 9 hours
45 minutes between the first and fortieth ordinary receives. The intake
retains messages for seven days and the dead-letter queue retains them for
up to fourteen days. The two EventBridge targets use the default retry
policy and share that dead-letter queue with SQS. After resolving a failure,
redrive to the intake queue as a **custom destination** using controlled SQS
access. Both kinds of dead letter carry the raw event as the message body.
[SQS redrive](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/troubleshooting-dlq-redrive.html)

For operations monitoring, the application stack exposes the physical name of
the dead-letter queue as `ReviewRecorderDLQName` and both rules as
`ReviewRecorderECSRuleName` and `ReviewRecorderExecutionRuleName`. Use
`AWS/SQS ApproximateNumberOfMessagesVisible` dimensioned by `QueueName` and
`AWS/Events InvocationsFailedToBeSentToDlq` dimensioned by `RuleName`.
[EventBridge CloudWatch metrics](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-monitoring.html)

An event AWS never delivers leaves an evidence gap. A permanently refused
event, exhausted or expired message, or lost history can also leave a gap.
Rollback removes the recorder's rules and consumer and retains both queues
and previously committed objects. Pending events can expire without a
consumer, and events generated while there is no matching rule may be lost.
During installation or rollback, a rule can briefly exist without its queue
policies, so an event can miss both queues.

Once a new recorder intake queue is available, recover pending events from
the old intake queue within its retention period. Allow any in-flight messages
to become visible again, then use `ReceiveMessage` on the old queue and
`SendMessage` to copy each unchanged body to the new queue. After a successful
send, use `DeleteMessage` on the old queue with the latest receipt handle.
A retry between send and delete may deliver a duplicate, which the recorder's
immutable writes handle.
[SQS ReceiveMessage](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_ReceiveMessage.html) ·
[SQS SendMessage](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_SendMessage.html) ·
[SQS DeleteMessage](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_DeleteMessage.html)

### Recorder cost

A typical four-reviewer review produces eleven ECS stop reports and one execution end. At 512 MiB and estimated runtimes of 0.25
seconds per stop and 2.5 seconds per end, the US East estimate per 10,000
reviews is about **$1.55** for Lambda, S3 PUTs, SQS requests and DynamoDB
maintenance activity. Successful deliveries add no CloudWatch log volume.
The estimate assumes small SQS messages and no redelivery, idle polls or
free-tier credits. S3 object retention is additional. Additional
launches and retries increase request and compute costs. Failure
logs incur ingestion and 30-day storage charges.
[Lambda pricing](https://aws.amazon.com/lambda/pricing/) ·
[S3 pricing](https://aws.amazon.com/s3/pricing/) ·
[SQS pricing](https://aws.amazon.com/sqs/pricing/) ·
[DynamoDB pricing](https://aws.amazon.com/dynamodb/pricing/on-demand/)
