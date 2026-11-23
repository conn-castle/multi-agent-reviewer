# Review evidence and diagnostics

Inspect retained evidence before rerunning a paid review. MAR captures accessible
native output and scoped diagnostics; it cannot retrieve provider internals that
the native tools do not expose. This guide separates execution outcome, evidence
integrity, and user-visible publication.

## First-failure operator report

1. Obtain the Check's run ID and Step Functions execution ARN. Keep reviewer,
   attempt, task, and request identifiers from the affected failure.
2. Download the private evidence into `.agent-layer/tmp/<download>/` using your
   authorized AWS tooling. Preserve the bucket paths for the complete
   `runs/<run-id>/` tree and the affected tasks' stop objects, when present, at
   `ecs-stopped/<sha256(task ARN)>.json` and
   `ecs-stop-reports/<sha256(task ARN)>.json`.
3. Run the read-only collector from the repository root:

```bash
node scripts/review-diagnostics.mjs .agent-layer/tmp/<download>/runs/<run-id>
```

The report inventories reviewer/extraction/grouping attempts, native outcomes,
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
rooted above `runs/`, `deployments/`, `ecs-stop-reports/` and `ecs-stopped/`.
The loader preserves the mirror's paths and indexes stored evidence in
`mar_index` with file provenance. It reads the record formats written by past
releases as well as the current ones; a fact an older format did not record is
blank with the reason `not_recorded_in_layout`. The loader refuses symlinks,
including symlinked components of `--source-dir`. It reports
unrecognized file keys as `unknown_version` and leaves their contents unread.
The source directory must contain a `runs/` directory, or the sweep stops, and
must not change during a load. Three outcomes are facts about stored data. A
file or directory that does not exist at any lookup is `missing_object`, or is
simply not listed. An entry of the wrong type (a symlink, a special file, or a
directory where the layout places a file) is `invalid_record` for its key,
before any `unknown_version`, and is never read; its type comes from file
system metadata before and after opening. Content that fails its size, hash or
decoding costs its dependent facts. Any other operating system error while
listing, inspecting, opening or reading a file or directory, including
permission denied, stops the sweep with exit 1. The error names the operation
and the mirror-relative key of the file or directory that failed (for a listing,
the directory being listed), and nothing is recorded about any run because of
it.

An unavailable fact carries its producer's reason as stored or one of the
loader's: `missing_object`, `invalid_record`, `hash_mismatch`,
`unknown_version`, `ambiguous_attempt` or `not_recorded_in_layout`. Whenever the
verified run manifest is available, an attempt's reviewer and provider must be
in its roster; an attempt that conflicts is `invalid_record`. Each step records
the agent, model, reasoning and intensity that the verified attempt manifest
says ran (for a native review, the agent is the provider); whether they match
the run's settings is the finalizer's publish gate, not a condition for
indexing.

Reporter traces (`status/timing/**`), step timing traces and prepared
`context/**` files are recognised and not indexed.

Reviews stored before the recorder existed have no end record, review
description or full stop report. For those the loader takes the execution's
start, end and status from the stored workflow history and builds one step per
stored attempt, with `launch_ordinal` -1 when no launch evidence recorded it. A
selected reviewer with no stored attempt has no step row. Such a run is closed
when nothing it expects is pending; a run that started under the recorder stays
open until its records arrive. Schema version 2 is required; use `--rebuild` on
an older index.

After a failed save the run's transaction is rolled back. The sweep stops with
exit 1 when the load's context is cancelled or expired, the rollback fails, the
connection is closed or not idle after the rollback, or PostgreSQL returns an
SQLSTATE outside class 22 (data exception), class 23 (integrity constraint
violation) and 57014. The error names the condition and keeps the save error.
Otherwise the failure is that run's and is reported as `load_failed`. This
includes SQLSTATE 57014 for a statement timeout or a statement cancelled, for
example by `pg_cancel_backend`, while the load's own context is still live, and
a client-side error such as encoding a value. The detail names the PostgreSQL
SQLSTATE and the quoted schema, table and constraint names when present. The
run's earlier rows stay committed but are not counted in coverage, and later
runs still load.

An unchanged run keeps its existing row versions. The loader refuses a
concurrent load and requires `--rebuild` to replace a missing or incompatible
schema version; a version it cannot read is reported as a database error.
`mar_index` is the loader's own schema. Rebuild replaces it in one transaction
and refuses when `mar_index` holds a relation or function the embedded schema
does not create, or when something outside it depends on it, including an
object outside `mar_index` that PostgreSQL would drop automatically with the
loader's tables, such as extended statistics in another schema. Rebuild never
drops anything outside `mar_index`. It does not compare definitions: anything
inside `mar_index` attached to the loader's own tables is dropped with them.
PostgreSQL 16 is the supported version. The index is
derived data, and `--rebuild` does not guarantee that the previous index
survives a failed rebuild. The loader enumerates the mirror before replacing
the schema, only as a cheap precheck. A rebuild that stops part-way leaves a
partial index and exits 1; running the load again completes it.

The coverage report lists missing or unreadable evidence, recorded capture gaps
with their producer's reason, unsupported layouts, and open runs. Use
`--report-json FILE` for the same coverage in JSON; the command resolves FILE's
directory once, as the kernel would, through symlinks and parent components,
refuses it inside the source directory, since the loader never writes into its
source, and writes the report into that resolved directory.
Exit 0 means the sweep
completed without coverage issues, exit 2 means it completed with gaps or open
runs, and exit 1 means it failed to complete or write the report. A sweep with
a `load_failed` run writes its report and exits 1. A run stays open while its
latest generation lacks an expected end record, an earlier redrive segment
lacks its expected end, or a known task lacks an expected valid full stop
report. A recorder record that arrives later replaces the corresponding
historical evidence on the next load, which can change a step's key. A recorded
admission-only end explains an absent manifest and review description.

## Interpret the failure

| Observation                                        | Meaning / next evidence                                                                                 |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| Missing completion manifest                        | Uncommitted or unavailable work; distinguish absence from denied/failed storage reads.                  |
| Native nonzero exit, signal, auth or usage failure | Provider execution outcome; inspect its safe failure and native index.                                  |
| Pre-start launch failure                           | ECS task/probe evidence; an image/task failure is not a model review.                                   |
| Successful review, failed extraction               | Native text exists but aggregation cannot safely include it; inspect extraction call/tool validation.   |
| Grouping validation/correction failure             | Verified findings were not assembled into a valid publication; inspect call log and validator feedback. |
| S3 handoff/integrity error                         | Inspect path/kind, hash/size and service metadata; do not fabricate an empty result.                    |
| GitHub creation/readback error                     | Publication is failed/ambiguous until reconciled, even if model work completed.                         |
| `diagnostics_incomplete`                           | Committed product work may exist despite telemetry-storage loss; keep the distinction visible.          |
| Workflow `SUCCEEDED`                               | Workflow ended successfully; committed outcomes/readback still determine product success.               |

A pre-start retry is safe only when trusted evidence proves no native work
started. Recovery of a usage-limit run is different: it preserves verified
successful native text and requires predecessor termination proof. See
[Resume review](installation.md#recover-an-eligible-usage-limit-failure).

## Retention and security

Hosted immutable chunks live below each provider attempt's `evidence/native/`
or each extraction/grouping attempt's `evidence/`. Local Docker writes them to
a mounted output directory and the trusted host mirrors accepted chunks to S3;
cloud credentials never enter that native container. Standalone review/
normalization commands retain evidence beside their output.

The local host mirror admits Muse `muse-trace-N` and `muse-session-N` chunks,
as well as extraction `finding-artifact` and grouping `group-artifact` chunks.
It verifies immutable bytes and screening before upload; the offline reader
accepts the same surfaces and verifies index references and hashes.

The terminal `index.json` records requested model/effort, pinned CLI version,
operation/timestamps, exit/signal, native outcome, ordered chunk hashes/sizes,
redactions, and completeness. Missing indexes are incomplete captures. Model
selection may remain `unresolved` when failure happened before settings were
consumed; use the verified run manifest for the intended reviewer label/selection,
not a guessed default. Claude review intensity is separate from reasoning.

Completion manifests bind the index/call log and native output. Every referenced
object must be verified, including local-to-S3 mirrors. Historical formats remain
readable under their original contracts. See [schemas](../schemas/) and
[evidence capture](../internal/reviewer/evidence.go).

Safe records flush periodically or by size. Abrupt task/host loss can lose bytes
since the last flush; already committed chunks survive without a terminal index.
Queue exhaustion, oversize/unprocessable records, redaction failure, upload/drain
failure, and final-index loss are explicit gaps. Capture loss does not replace
the underlying provider failure classification. Collector bounds are in source,
not assumptions that missing data equals zero activity.

MAR redacts known invocation credentials, high-confidence credential fields/
token forms, and private-key blocks before durable writes, including split
records. It does not collect auth codes, whole credential stores, environment
dumps, or unrelated sessions. No detector guarantees discovery of every encoded
or unknown secret; evidence remains private. Publication independently screens
findings fail-closed rather than rewriting a secret-bearing finding. There is
no automatic artifact expiration/deletion policy.

## Agent output parts

Readers accept the legacy capture and the part layout per attempt. A rollout
can keep a legacy reviewer result and use parts for its resumed extraction
and combining attempts. The current capture writer still writes the legacy
layout. The later writer will use the same screened stream bytes and store
one ordered sequence per launched task.

The key is
`<step>/evidence/agent-output/<ordinal>/<task>/<number>-<sha256>.gz`. Here
`<step>` is the existing provider, extraction or normalization attempt folder
under `runs/<run-id>/`. The ordinal is the zero-based launch attempt (0 to 2).
The task component is the full ECS task ARN encoded as unpadded Base64URL.
Part numbers start at 1 and are six zero-padded decimal digits. SHA-256 is the
lowercase hexadecimal digest of the compressed object bytes.

Each gzip object contains up to 4 MiB of LF-terminated JSON lines. The compressed
read limit is 4 MiB plus 64 KiB. Ordinary lines describe the screened bytes and
their source.

- `stream` is the existing capture stream name.
- `data` is the exact screened bytes in standard padded Base64. The old capture
  stores those bytes directly in stream-specific chunks. Base64 preserves them
  when the bytes are binary or aren't valid UTF-8. Join data for the same
  stream, call and invocation in part and line order, including when a screened
  record is larger than the space left in a part.
- `call` and `invocation` are the existing one-based numbers when applicable.
  Omission or zero means the line has no such identity.
- `redacted` is true when screening changed these bytes. Omission and false
  both indicate no redaction.

An example line is `{"stream":"stdout","data":"dGVzdAo=","invocation":1}`.
The last part ends with exactly one terminal line. Its fields are
`schema_version` (`agent-output.v1`), `parts` (an array of
`{"number":1,"sha256":"…","size_bytes":123}` entries), `kept_bytes` and
`dropped_bytes`. Kept bytes are the sum of decoded `data` lengths. Dropped
bytes count measured screened stream bytes discarded by capture. Bytes from
a source the task could never read are outside these counts. The terminal
lists every part in number order. Entries before the last describe
the entire compressed object. The last entry describes its uncompressed
record lines, including their LFs, before the terminal line. This lets the
terminal describe the last part without hashing itself. The last key still
attests its full compressed object. A terminal-only part uses the SHA-256 and
length of the empty byte string for that last entry.

The Go reader lists the part prefix with only the step folder. It orders each
task's parts, verifies the bytes named by each key, and checks the terminal
table and kept byte count. It returns verified records and the missing part
ranges, missing terminal or integrity failures for each launch. A denied or
failed read, corrupt object or unknown terminal schema is an error. A key
belongs to a sequence when its ordinal and task components are valid. A key
in a sequence whose remainder is not a part name, such as a folder marker or
a name with a control character, is an `invalid_part_key` gap of that
sequence. A key outside any sequence is an error for the step. In both cases
the other sequences are still read and reported. The declared kept
total can't be less than the bytes of the listed parts that verified. Each
listed part that didn't verify can add at most 4 MiB. With every part
verified, the total must match exactly. A sequence is complete when its
terminal is present and every listed part was found and verified with no
other gap. A verified terminal with a nonzero dropped count still describes a
complete sequence, with capture loss. The Go reader and the diagnostics
command list sequences by launch ordinal and then task ARN. Each sequence
lists its whole-sequence gaps first, then the others by part number. The
diagnostics command then adds a `capture dropped bytes` gap for a terminal
with dropped bytes, without exposing output.
An empty listing provides no captured sequence to assess.

The later capture writer will use this format for the reviewer, extraction and
combining tasks. It will seal each part at 4 MiB or after 10 minutes, cap retained
stream data at 128 MiB and close the sequence on completion or a drained stop. The writer
logs an error when its bounded attempts to save fail. A missing terminal
leaves the sequence incomplete and the reader can still inspect verified
parts. The step's product classification remains visible alongside the capture
gap. This release only reads these objects.

### Capture references and readers

Provider and extraction manifests keep `execution_evidence` and their existing
schema versions. A legacy reference continues to name its index. A parts
reference with a terminal names the last compressed object with its full
`sha256` and `size_bytes`. A reference without a terminal names the exact
launch folder with a trailing slash and a `gap`, sets `complete:false`, and
omits the digest and size. A terminal that reports dropped bytes also requires
`complete:false` and a gap. A reference check reads only the referenced
terminal part, as the legacy check reads only the index. Discovery verifies
the earlier parts. Manifest references are run-relative. References
in the existing extraction and combining call logs can also use a full key
within the same run. Parts references always stay within their own step.

| Consumer                                      | Capture checks                                                                                                                                                                                                                                           |
| --------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Provider and extraction manifest readers      | Strict decoding keeps the existing fields and versions. Reference validation accepts either the legacy index path or a part reference within the exact owning attempt.                                                                                   |
| Extraction and grouping                       | Extraction preparation reads the reviewer manifest and verified native result. Grouping's shared extraction loader keeps its exact index check for legacy complete captures and verifies a referenced terminal part's digest, size and schema for parts. |
| Finalization                                  | Verifies the extraction reference and the existing product artifacts and call-log linkage. A compressed reference is verified and decoded as a terminal part. Full prefix discovery stays outside publication.                                           |
| Status reporter and extraction status handler | Read provider capture completeness from the manifest and derive extraction status through the shared loader. The Check points to the evidence index or agent output parts when a recorded capture is incomplete.                                         |
| Management                                    | Progress reads the provider manifest. Published finding attribution reads the verified combining call log, including its existing inline input/output, and has no capture-body dependency.                                                               |
| Resume and recovery                           | Reuse verified native results independently of the capture format. Extraction outcomes use the shared loader and retained ECS stop proof accepts either stop report.                                                                                     |
| Launch reconciler                             | Reads the existing attempt manifest and launch evidence where applicable. A capture reference does not replace launch or completion proof.                                                                                                               |
| Completion broker                             | Uses the shared loaders and finalization artifact verification. The committed result digest continues to depend on the manifest identities.                                                                                                              |
| Hosted CLI verification                       | Decodes the committed provider manifests. Fixture verification also uses the shared extraction loader to check an injected extraction outcome.                                                                                                           |
| Offline diagnostics and local mirror          | Diagnostics checks each legacy index and its chunks or discovers and verifies all parts even when no attempt manifest was committed. The local mirror continues to transfer the legacy capture made by its local writer.                                 |

Extraction and combining AI call logs keep their existing body, lookup and
integrity checks. The offline diagnostics reader understands a part reference
when one appears in a call log.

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

The terminal index's `codex_review_usage` is derived from screened retained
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
The offline inspector checks chunk integrity before exposing safe counters; old
indexes without the field remain unavailable. Persistence removes `--ephemeral`
while retaining the native `exec review --base` harness, prompts, model/effort,
tools and final output. Historical zero-only captures cannot recover missing
child accounting. Extraction and combination usage are separate. These are
emitted token counters, with no prices, charges or historical estimates.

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
before exposing counters and per-model sums. Older indexes remain unavailable.

**Pinned upstream limitation:** The 2026-11-21 offline qualification of Muse
1.4.25-R9361.1 observed five controlled headless transport calls with native
reminders (four reminder evaluations) and one retained per-call usage record. Its
completed workflow observed six transport calls: three main calls, two
workflow-child calls and one reminder evaluation. The five main/workflow-child
calls have retained per-call records. The 2026-11-19 qualification of
1.4.24-R9131.1 (471,370,072 bytes, SHA-256
`d752c45dce079ee29e118804b091d81ac2b1b89b67f317b4a162fa1af1206465`) observed the
same counts. The 2026-11-17 qualification of
1.4.23-R8977.1 observed 13 headless and ten workflow transport calls, and the
earlier local 1.4.18 qualification also observed ten workflow transport calls;
its hosted qualification observed nine; native reminder evaluations are scheduled
independently. MAR reports partial
usage with `child_session_usage_missing`, withholding a full total.
Reminder-free fixtures reconcile one of one and five of five calls. Native
reminder defaults remain unchanged; these counts are observations, not guarantees.

The 2026-11-13 investigation of Muse 1.4.18 captured the native session log
byte-for-byte, with unchanged snapshots through five seconds after a clean parent exit. Three linked
reminder children have no per-call logs, but their owner-scoped provider token
aggregates survive the supported offline `export`. Together with the main call,
they reconcile all synthetic transport tokens. They lack child per-call counts
and model attribution. The per-call reader recognizes their child ownership
without counting them as parent calls; genuinely unmatched parent calls still report `session_incomplete`.
Aggregate reconciliation remains tracked in `muse-native-usage-unavailable`.

The raw Linux x86-64 binary is 468,724,056 bytes, within the download
and extracted-size caps of 536,870,912 bytes. The download and installed
executable match the SHA-256 in Meta's release manifest for this version,
`c1b728fb9732503c5e1869e3ad2f2c9bdb5b2638fb4cf398d6e2c46aa6d8f94a`. The manifest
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
from extraction, startup, grouping, history, publication, and Check reporting.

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

Exact safe extraction/grouping instructions, inputs, schemas, outputs, and
validation results are retained in call logs. Extraction also binds the finding
CLI help text. Finding source bytes/code quotations are checked mechanically;
complete coverage does not prove correct interpretation or finding quality.
Grouping's protected warning artifact can be empty; reasons stay private while
warning identities are visible. Advisory fidelity warnings do not block otherwise
valid publication.

S3 holds numbered stage timing events and separate task metadata with available
image-pull and container lifecycle timestamps. Authentication has its own
scoped timing. Device and browser approval remain a separate human interval.
Canonical timing and capture sources are
[telemetry](../internal/telemetry/), [process diagnostics](../internal/reviewer/process_diagnostics.go),
and the [collector](../scripts/review-diagnostics.mjs).

Look under the stage attempt's timing prefix or the report invocation's timing
prefix for stored events. A sibling `task.json`, when present, identifies the
container task for those events. Local events write INFO `stage_timing` lines,
including both boundaries of a span started before the durable trace opens.
For each event on a durable trace, MAR writes a fallback `stage_timing` line
only if it cannot confirm the numbered object. If the upload fails, MAR first
logs ERROR `stage_timing_storage_failed` and then the fallback. Later events on
that trace go straight to the log. An event for failed work still goes to S3
alone if the upload succeeds. A start and its completion can end up in
different sources.

A fallback line on a durable trace carries `prefix` and `sequence`, the event's
number on that trace. The numbered object for that event is
`<prefix>/<sequence>.json`, with the sequence padded to four digits
(`0003.json` for sequence 3). At most one object on a trace can match a
fallback line: the one for the first fallback line, whose storage Error names
the same `sequence`. That object exists only if an upload reached S3 before it
failed, so the event can appear in both sources; match the line to the object
by this key and count it once. `reason=diagnostic_budget_exhausted` on the
storage Error confirms that MAR skipped the upload and no object exists. Later
fallback lines on that trace were never uploaded, so they have no storage
Error and no object. Local lines carry no `sequence`.

Order timing events by `event.time`, not by the log record's timestamp. The
fallback line for an event whose upload was attempted is written after the
attempt ends, which can be up to the 20-second upload budget after
`event.time`, so it can sort after records written later.

If a task or Lambda invocation is killed during an upload, the event being
uploaded can be missing from both S3 and the log. The process can die before
S3 receives the object and before MAR can log the fallback. MAR accepts this
loss rather than logging every event before its upload, which would repeat
most stored events in the log. A kill is diagnosed from other lines. In
container stages, the heartbeat's `part` names the work in progress when the
heartbeat was sent, which is a top-level span except for the parts listed
under the heartbeat's description below; heartbeats come from a timer that
does not wait for that work. A span's completion upload can still be in
progress after its part has cleared.
See [stop requests and killed tasks](#stop-requests-and-killed-tasks) for
`task_killed` coverage and severity.

Timing uploads use immutable conditional writes with verified recovery: at most
three attempts, five seconds per PUT or reconciliation, and a shared 20-second
budget including backoff, listing and readback. Started-event and startup uploads
inherit the stage's earlier deadline/cancellation. Completion events have a
bounded 20-second diagnostic tail that ends no more than five seconds after the
stage's work deadline; events recorded after cancellation retain the existing
five-second tail. Host-provided diagnostic deadlines preserve mandatory
post-stage work: preparation's final liveness check, the ECS completion callback
and process-exit time. Reporting leaves one second before its hard stage deadline
to return the typed result. These caps apply to all timing uploads, including
both tails, without shortening native work deadlines. An event reached after
the host's diagnostic deadline goes straight to the log. MAR skips its PUT,
sets `reason=diagnostic_budget_exhausted` on the storage Error if it is the
first timing write failure, and reports `diagnostics_incomplete` for the
stage. A normal upload makes one PUT. Recovery probes the exact
key and verifies size and SHA-256 before accepting an ambiguous upload. Denied
access or different bytes fail explicitly; ownership/claim writes do not use
this replay policy. Startup task metadata remains mandatory, so a stage that
starts inside its host's completion reserve fails durable-timing initialization
with "stage started inside the host completion reserve" rather than spending
that reserve; the metadata read also stops when the reserve begins, failing
with "host completion reserve began during startup". The diagnostic budget
has its own deadline and failure reason. Exhausted event storage failures retain the existing
`diagnostics_incomplete` contract.

## Operational logs

Go services and stage containers write one JSON object per log line. Lambda
functions and the CodeBuild worker log to stdout. Stage containers log to
stderr and reserve stdout for the stage outcome.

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
| `normalization_attempt_id` | Extraction and grouping attempt                                      |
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
it when it has the canonical cluster-qualified ECS task ARN shape. The resource
sampler's lines (`task_resource_usage` and
`task_resource_usage_unavailable`) use the logger captured at startup and
carry the ARN when the startup read supplies one that passes screening.
`task_resource_usage` and `heartbeat` can also use a screened ARN from the
sampler's own metadata read. An ARN that fails screening is omitted. Lambda
startup records and messages bridged from the Lambda runtime library may carry
only the common fields.

Recognized container stages write an INFO `heartbeat` at startup, after the task
identity and request reads, then every 60 seconds while the command is alive.
This includes time spent in cleanup and trusted completion. `sequence` starts
at 1 for each task and advances per scheduled attempt. Join with other task
records by `task_arn`, or find the run's heartbeats by `run_id` when available.
A review heartbeat also carries the screened `provider`, `reviewer_id` and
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

`part` names the active top-level stage timing span. Finalization's main work
and normalization's durable-timing setup have no such span, so heartbeats name
them `finalize` and `initialize_durable_timing` without adding timing records
or lines. `part` is absent between these and for sign-in and catalog tasks.
`agent_output_bytes` is the number of bytes of agent output MAR has read so
far in this step, and it only grows. Review counts the stdout and stderr MAR
reads from the native process, including continuation output. Extraction and
normalization count the provider stdout and stderr that the existing follower
reads from each turn's detached worker. The count is absent before any output
has been read and for steps without an agent. For detached workers it is a
lower bound: output MAR could not read is not in it, such as a file removed
before it was opened, a capture gap, output past an evidence limit, or a worker
still writing after a failed turn. A count that has stopped growing means
either the agent is quiet or MAR cannot see its output.

Preparation writes INFO `preparation_completion` with `status=recorded` after
its verified result-marker write succeeds in Lambda or in the ECS fallback.
It adds `review_range=full` or `incremental` when that scope is present in the
manifest. Fixture preparation writes the event after its run snapshot is
committed and omits the range. The event marks that preparation committed its
result. A later liveness check in Lambda or completion delivery in ECS can
still fail the invocation; that failure writes its own `invocation_failed` or
`stage_completion_failed` line. Failed commits and replays emit no completion
line. A replay can repair a missing marker, but the verified write can also
succeed by reconciling an existing identical marker. Join the event by `run_id`
and use `lambda_request_id` or `task_arn` to locate the invocation.

In the task log groups, use the task ARN to find the last heartbeat and any
resource summaries or stage failure for an interrupted task.

```sql
fields @timestamp, msg, sequence, part, memory_bytes, cpu_percent, agent_output_bytes, reason
| filter task_arn = "<task-arn>"
| filter msg in ["heartbeat", "task_resource_usage", "stage_failure"]
| sort @timestamp desc
```

Older records use top-level `stage` and provider `attempt_id` until they
expire. Older request records use `request_id` where current records use
`http_request_id`, `github_request_id`, or `service_request_id`. The
top-level `request_id` name is reserved for a future review request ID.
On `review_report_outcome`, `label` names the part of the review being
reported. Older records called it `component`. Local and fallback
`stage_timing` lines use the stored timing schema's field names in `event`.

Key event families include `stage_failure`, `review_completion`,
`extraction_completion`, `normalization_completion`,
`provider_reconciliation_failure`, `review_status_update_failed`, and
`service_failure`. These records can include MAR-authored context, allowlisted
AWS or GitHub service codes, HTTP status, and upstream request IDs.

An extraction task that finds its branch's native review failed writes an INFO
`extraction_completion` with `status=skipped` and
`skip_reason=skipped_native_failure`. It has no `committed` field, so
`committed=false` still means only a failed commit. It writes no extraction
manifest. A branch for which no extraction task ran has no
`extraction_completion`; the reporter's `review_extraction_branch` carries the
branch's `extraction` status, which can also be `skipped_native_failure`.

On the 64th distinct `execution_evidence_gap`, the Error includes
`gap_count=64` and `limit_reached=true`. This count describes the retained
gaps.

`review_report_completed` carries the observed execution ARN, execution
status, and whether the invocation was a failure notification when the report
reaches normal reporting. A superseded report records the superseded and
observed latest execution ARNs. A report that successfully settles an automatic
review limit records `status=completed`, `conclusion=skipped`, and
`reason=review_limit_reached`. The resolved head is in `head.json`, and the
admission checkpoint snapshot is in `preparation.json`.

The completed `read_status_artifact` timing event, stored under the report
invocation's timing prefix or written as a fallback `stage_timing` line, records
the run, object key as `resource`, and read outcome (`failed` when the read
fails). A successful read of a present object includes
`response_sha256`, including for an empty object. Fidelity warning counts
come from the verified warnings artifact.

Each join that reaches retention writes one `review_join`, at Error when the
join is degraded. A join whose report stops earlier, for example because the
execution could not be described, writes `review_join_unretained` at Error
instead, with the decision, received count and `reason`. Before a join
observation is uploaded, the line records its run, execution, invocation
when available, decision, expected and received counts, and `key`, the object
the document is being written to. A confirmed write adds nothing. If the write
fails, `review_join_storage_failed` at Error names the same `key` and carries
the full observation in `event`, so the key holds the document unless that line
follows. If the reporter ends during the upload, only `review_join` remains and
the document may not exist. Without an evidence store, or when no document key
can be made, `review_join` has no `key` and carries the full observation in
`event` itself.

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

AWS metadata is flat on failure records. Older records can use `service` and
`operation`, a nested `service` object with `request_id`, or `cause_types`. A
value is written only once it passes its screen; a rejected value is absent, and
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

No log record covered here writes `http_status` as its own field. A stored
record embedded in a log record keeps its stored names: the `event` field of a
local or fallback `stage_timing` record uses the `stage-timing.v1` schema,
so it can still carry `http_status`, and a stored service diagnosis
also names its status `http_status`. The embedded event is screened by the
stored record's own rule (a GitHub request ID is kept when it has no whitespace
or credential and is at most 128 bytes), not by the stricter screen applied to
log fields. An authored explanation in `detail` can contain the text
`http_status=`. This reference does not cover the website's
logs. Older records use these names for the same facts:

| Older name             | Records                                                                                                                        | Current name          |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------ | --------------------- |
| `http_status`          | `webhook_decision`, for the webhook's own response                                                                             | `response_status`     |
| `http_status`          | `github_invalid_response` and GitHub onboarding failures, for GitHub's status                                                  | `github_status`       |
| `http_status`          | GitHub onboarding failures without a GitHub status, for AWS's status                                                           | `service_http_status` |
| `http_status`          | Service failure records, such as `service_failure`, for the dependency's status                                                | `service_http_status` |
| `http_status`          | `browser_worker_download_failed` and `installation_status_delivery_failed` (now part of `installation_status_reporter_failed`) | `service_http_status` |
| `service_status`       | `management_operation_failed` with `license_service_failed`                                                                    | `service_http_status` |
| `license_status`       | `management_operation_failed` for a MAR account service request                                                                | `service_http_status` |
| `registry_http_status` | `browser_install_stopped`, for the container registry's status                                                                 | `service_http_status` |
| `status`               | `browser_setup_public_profile_failed`, which now also covers the former `browser_setup_public_profile_unavailable`             | `service_http_status` |

The three current names held the same facts in older records, so a query on
one of them never mixes meanings. A query on an older name must also select the
record, because older `http_status` meant a different status on different
records.

The retry warning `operation_failed` uses the cause fields alongside the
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
`stage_completion_failed` and `history_reader_provision_failed` carry their
authored explanation in `detail`; older `history_reader_provision_failed`
records use `reason`. `status_queue_delivery_incomplete` carries the queue
message ID and its cause. When a fresh queued report writes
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
summaries, heartbeats, `target_task_arn`, and `task_killed` use the canonical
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
`service_request_id`; older `installation_details_report_failed` records carry
the service's message in `error`. The account service writes its own record of
a failure only on its installation connection route
(`POST /api/installation-downloads/connect`) and for an unexpected failure it
reports as `licensing_unavailable`; for any other failure the request ID finds
no service record, so MAR's explanation is the only description. Any other
`browser_install_failed` failure that MAR did not author is explained by the
lifecycle diagnostic shown on the update page: an AWS error code (`AWS error`
when the code fails the log field screen), the text of an unwrapped Go
`errors.New` value, or a fixed sentence naming the error's type, with a fixed
note when the data ended early. Its cause fields are beside it. Older records
can carry raw error text in `message`.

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

The application and update templates configure JSON logs with application
level `DEBUG` for their Go Lambda functions. The shared system level is
`INFO`, with a `WARN` override for the review recorder. MAR's writer emits
`INFO` and above, and Lambda assigns `INFO` to
application output without a level, so the application level filters none of
MAR's lines. The writer's own level is what limits them: a line below `INFO`
would need the writer changed, not only this setting. The browser setup template's Python functions keep text logs with
no level setting, as before: on the Python runtime an application level also
sets the root logger's level, which would let the AWS SDK's debug records,
including response bodies, into the logs.

After deployment, look for AWS system events by their `type` and use `time` for
the event timestamp. The AWS schema describes `platform.start` and
`platform.report` with the invocation ID at `record.requestId`. The report's
`record.metrics` can include `durationMs`, `billedDurationMs`,
`memorySizeMB`, `maxMemoryUsedMB` and `initDurationMs`. At system level
`INFO`, AWS assigns `platform.start` and a successful `platform.report` to
`INFO`, and an event with a non-success status, and `platform.logsDropped`, to
`WARN`, so they are written. A successful `platform.runtimeDone` is `DEBUG` and
is not written.
[Lambda system log format](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-logformat.html),
[system log levels](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-log-level.html),
[platform event schema](https://docs.aws.amazon.com/lambda/latest/dg/telemetry-schema-reference.html).

A log group can hold both formats. Entries written before the change keep
their text format, and output a function writes that is not JSON can stay
text after it. For an older invocation, look for `START` and
`REPORT RequestId: <id>` in text where JSON has `platform.start` and
`type = "platform.report"` with `record.requestId = "<id>"`. AWS documents no
JSON counterpart of the text `END` line. Within MAR's Go logs, use
`lambda_request_id` for the same invocation. Still awaiting verification on a
development installation: the exact CloudWatch events for invocation end and
failures, including timeouts; whether `platform.report` carries
`initDurationMs` where the text `REPORT` line showed an init duration; whether
`platform.initStart` for MAR's image functions carries a runtime version, which
AWS assigns to `INFO`, or none, which AWS assigns to `DEBUG` and is then not
written; the stored fields on MAR's Go logs; and the framing of Go runtime
text.

### Reporting and recovery

Extraction branch reporting is in **ExtractionStatusLogs**; serialized Check
publication and other reporting are in **ReviewStatusLogs**. Pre-handler invocation
throttles appear in Step Functions history because the handler could not log.
Browser setup and update workers emit structured records with authored failure
categories, stack/change-set identities and service metadata. CloudFormation
also retains its reasons in the owning account's private stack events.

Status reporting runs separately from the review. Failed reporting can leave a
stale/missing Check while the underlying work succeeds. Inspect reporting logs
and committed review/publication state before repeating model work. Update verification can fail after resources were applied; use the independent
[browser update controls](browser-upgrades.md) to retry verification or resume
the same target as appropriate.

For publication, retain safe request/status/rate-limit metadata, artifact
identity, and response digest. Never treat an unreadable review or storage object
as confirmed absence. The finalizer's marker/readback verifies a pinned-head
publication; repeated finalization must reconcile it rather than post another.
Detailed event/field contracts are maintained in the boundary implementations,
[finalizer](../internal/finalize/), and [status sources](../infrastructure/lib/stack.ts).

### Hidden attribution lines

An inline comment's body may begin with one hidden line that identifies the
normalization attempt and the findings behind the comment:

```text
<!-- mar-review-comment n="<normalization attempt id>" f="<finding id>[ <finding id>...]" -->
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

This release only accepts the line; nothing writes it yet. Normalization,
which decides the groups and renders the bodies, will write it in a later
release, after this one is installed, so that a release rolled back to this
one can still read that output. Until then the finalizer posts byte for byte
what the previous release posts. Every reader of normalized output accepts
exactly one well-formed line as the first line of an inline body and rejects
any other use of the reserved `<!-- mar-review` prefix exactly as before: a
malformed, misplaced, repeated or over-long line, a line naming another
attempt, a line with nothing after it, and, where the reader already holds the
attempt's findings, a line naming any other finding.

These readers hold the attempt's findings and check that every finding the
line names is one of them:

- finalization's verification of the stored output, against the findings of
  the extractions it verified, after which the body is posted unchanged;
- normalization's own check of the review it renders, against the findings it
  grouped (today every body it renders begins with the visible attribution
  header, so none begins with the line);
- the review detail page, against its verified grouping evidence; it then
  locates findings in the body after the line and shows a body without it;
- the local review preview, against the verified findings of the run's
  extractions; it prints a body without the line.

These readers check only the line's attempt and the form of its finding IDs,
because they hold no findings without a new read:

- finalization's verification of output whose normalization manifest records
  no input, so no extraction is verified;
- the review detail page when the grouping evidence cannot be read, where it
  falls back to listing each inline comment, shown without the line.

`normalize.Revalidate`, `normalize.Canonicalize` and `finalize.Render` know no
attempt and accept no line. The offline diagnostics script verifies the
normalized output's size and digest and never displays its content. The
finding tool still rejects the prefix in a reviewer's comment: the line is
written by MAR, never by a model.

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
  `job_expired` for its job's expiry, and preparation reports
  `runtime_deadline` when the function runtime's bound ends it before the
  stage limit. Sign-in stops report `sign_in_ended`, update cleanup reports
  `workflow_ended`, Antigravity's first stall signal reports `renderer_stall`,
  and the preparation guard reports `liveness_lost`. The ECS completion
  wrapper reports `completion_deadline` for its hard exit, with `target`
  `own_process`.
- `target` is `native_process`, `own_process`, or `task`. An ECS stop request
  includes `target_task_arn` when it is a canonical ECS task ARN.
- `output_saved` is false when the stage's heartbeat counter has observed
  agent output and the complete output is still uncommitted at the stop. This
  applies to native review and detached extraction and normalization workers.
  Other stop sites and invocations without the counter omit the field. Output
  can still be retained after the stop request.

Hosted review, extraction, and combining cut off native work 211 seconds before
the first of the execution deadline, the ECS completion deadline and the local
execution ceiling, or at the native timeout if it comes first. The cutoff stops
native processes through the native timeout's path, with the stop reason
`deadline_reserve`. Once the cutoff has fired the stage is out of time, so no
other classification matters: when hosted review or a model call of extraction
or combining fails after it, or would start after it, the stage records a
timeout in phase `native_work`, whatever the agent returned. The timeout
replaces only the primary failure; secondary failures stay attached and are
recorded as before. Native work that succeeds after the cutoff records its
success. An adapter's own deadline checks see the native-work bound, so near the
cutoff they can end work slightly before it with their own classification, such
as Antigravity declining a continuation with
`continuation_deadline_insufficient`. A native process's retained `started`
event records that bound as its deadline. Review records the reason
`deadline_reserve` in `review_completion`; extraction and combining record only
the phase, which nothing else produces, in `extraction_completion` and
`normalization_completion`. Work that runs no agent, such as fixture extraction
and combining, or combining with no findings, completes as usual. A detached
dispatch launch in flight runs to its existing 30-second bound, which the
reserve counts, and its agent is then stopped. The reserve covers one successful
pass through the steps that retain agent output, commit the timeout result, and
send the completion callback; `internal/reviewer/deadline.go` gives its
arithmetic. It excludes launch recovery, a second detached close, timing writes,
and credential release. Diagnostic follower joins, detached dispatch file copies
to EOF, and the capture drain's wait for its uploader after the drain timer
cancels it have no deadline of their own and are expected to take well under a
second on local disk. If shutdown overruns the reserve, the existing hard exit
ends the process. Saving on a signal follows the existing path.

The `ecs-stopped` Lambda writes `task_killed` when an ECS STOPPED event
establishes that the workload started and was stopped externally or ran out of
memory. It evaluates every accepted delivery. Count kills by distinct
`task_arn` because a redelivery can write another line for the same task.

The writer covers all 34 MAR task-definition families in the application
cluster:

| Families                                                                  | Count | Launch groups                                               |
| ------------------------------------------------------------------------- | ----: | ----------------------------------------------------------- |
| Review, extraction and normalization                                      |    18 | Review, fixture and configured resume-canary workflows      |
| Preparation and finalization                                              |     2 | Review and configured resume-canary workflows               |
| Fixture preparation, fixture finalization and fixture launch-failure task |     3 | Fixture workflow                                            |
| Provider sign-in                                                          |     5 | The provider's connection workflow or direct hosted sign-in |
| Provider model catalog                                                    |     5 | Model catalog workflow                                      |
| Lifecycle SQL                                                             |     1 | Application stack during provisioning, including updates    |

For review, extraction and normalization, the writer first stores or verifies
the immutable STOPPED receipt. The other families write the log line only and
include the configured `task_definition_family`. For a task without a review
run, use the family and `task_arn` to identify it. The line also carries the
writer component, timestamp, level, `lambda_request_id`, screened `stop_code`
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
A Step Functions stop carries text MAR does not set and is an Error. AWS
documentation does not state the stop code or reason that stop gives the task;
the real event awaits proof on an installation.
`stopped_reason` and `container_reason` can identify `out_of_memory` when the
event establishes that cause. An external stop with no recognized reason
carries the stop code alone for its cause. An ordinary exit, a generic exit code
of 137 or a failure before the workload starts produces no kill line. Use the
container and workflow evidence in those cases. A delivery failure can leave a
native STOPPED receipt without a corresponding line.

Select the container, STOPPED writer, and relevant lifecycle log groups in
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

Resume uses `ecs-stopped/<sha256-of-task-arn>.json` as durable stop proof when
Step Functions history lacks stop evidence and ECS no longer retains the task.
The trusted EventBridge writer currently stores `version:"ecs-stopped.v1"`
with the cluster ARN, task ARN, group, task definition ARN, stop time and stop
code. Resume still checks workflow termination and the active task inventory.

The reader also accepts `schema_version:"ecs-stopped.v2"` at the same key.
The required identity fields are `cluster_arn`, `task_arn`, `group` and
`task_definition_arn`. The following fields describe the stop.

- `exit_code` is the host container's integer exit code, including known zero.
- `stop_code` is the existing ECS stop code.
- `stopped_reason` and `container_reason` carry the recognized `task_killed`
  classifications. Task reasons can be `workflow_ended`, `sign_in_ended` or
  `out_of_memory`. The container reason can be `out_of_memory`.
- `created_at`, `pull_started_at`, `pull_stopped_at`, `started_at`,
  `stopping_at` and `stopped_at` carry ECS task timestamps in RFC 3339.

For every omitted fact, `unavailable` maps its name to `not_reported`,
`withheld` or `invalid`. Raw external reasons are withheld. The strict v2
decoder rejects unknown fields, nulls, duplicate members and facts that are
both present and unavailable. A v2 report proves a stop only with the facts
v1 proof requires. Its cluster ARN, task ARN and group must match the
expected task, and it must name a task definition ARN. It must also carry
`stopped_at` and a recognized `stop_code`. A valid report that names either
fact in `unavailable` is retained but cannot confirm a stop. An unsupported,
unreadable or mismatched report cannot confirm a stop. Resume can still use
independent trusted stop proof.

A later release will extend the trusted STOPPED-event writer to retain v2 for
review task families, using a task description only when the event was missed.
Failure to retain the report after bounded retries is logged at Error and
leaves Resume without that source of stop proof. This release continues to
write v1.

## Fargate CPU and memory usage

Select the stack's task log groups in CloudWatch Logs Insights (PrepareTask,
provider ReviewTask/ExtractTask/NormalizeTask, FinalizeTask, and optionally auth,
catalog and lifecycle helpers). Each workload container, including its native
child processes, samples ECS metadata v4 `/stats` every 10 seconds, starting
one second after sampler startup, plus a best-effort exit sample. MAR's task
definitions have one workload container; these measurements exclude Fargate's
internal infrastructure. Preparation normally runs in Lambda; the Fargate
preparation fallback is measured here. Lambda usage is outside this dataset.

`task_resource_usage` is a cumulative structured log record every five minutes
and at normal, failed or gracefully cancelled exit (`summary_type="final"`).
Startup reads run asynchronously, HTTP reads are capped at 500ms, and exit cancels an in-flight
read before allowing at most 100ms for the last read. The sampler cannot fail a
stage. `task_resource_usage_unavailable` is logged once (INFO for absent/local
metadata, WARN for read/format failures); unavailable measurements are omitted,
never replaced by zero. `sample_error_count` counts failed reads. Repeated cached
samples are ignored; CPU counter resets establish a new baseline.

A heartbeat's `memory_bytes` is raw `memory_stats.usage` from the latest
accepted sample, including cache. `cpu_percent` is the latest interval's
percentage of allocated CPU, rounded to one decimal. The heartbeat reads
cached observations without polling metadata. The startup line normally has
neither field. CPU needs a valid interval and is absent after a counter reset
until a new interval completes. Repeated timestamps and invalid reads do not
refresh the cached sample. Both fields are omitted when the task's clock shows
the sampler accepted the sample more than 20 seconds earlier. Measured zero
appears as zero.

CPU fractions use the difference in cumulative Linux `cpu_usage.total_usage`
(nanoseconds) divided by successive metadata `read` timestamps and allocated
vCPU from `/task` `Limits.CPU`. Thus 1.0 means all allocated CPU, including for
0.25/0.5-vCPU tasks. The average is weighted by elapsed time; p95 is the nearest
rank of observed interval fractions, and peak is the maximum interval fraction.
These are interval measurements, so sub-interval CPU bursts are smoothed. Memory
is the largest raw `memory_stats.usage` or `max_usage` observed, in bytes, including
cache (no Docker CLI cache subtraction); `memory_peak_fraction` divides this by
the task memory allocation. When `max_usage` is absent (cgroup v2), memory peak
covers sampled usage only. Raw usage includes reclaimable cache and can therefore
exaggerate the memory needed after downsizing. `memory_working_set_peak_bytes`
and `memory_working_set_peak_fraction` additionally record the sampled peak after
subtracting `total_inactive_file` (cgroup v1) or `inactive_file` (v2), as in the
[current Docker CLI](https://docs.docker.com/reference/cli/docker/container/stats/).
These working-set fields are absent when cache counters are unavailable;
`memory_working_set_sample_count` identifies their coverage. Assess both raw and
working-set peaks, allowing headroom for unsampled bursts. See [AWS's v4 endpoint contract](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate.html),
[task limits](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate-response.html),
[example stats](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate-examples.html)
and [Docker's CPU/time and memory definitions](https://docs.docker.com/reference/api/engine/version/v1.51.yaml).

Records carry `task_type`, `component`, `stage_agent` for extraction/grouping,
`run_id`, `provider`, `reviewer_id`, `provider_attempt_id`,
and `normalization_attempt_id` when applicable,
plus task ARN, definition family/revision, allocated vCPU/MiB, `sample_count`,
`cpu_sample_count`, `sampled_seconds` (valid CPU intervals), and
`duration_seconds` (sampler lifetime). `provider` on extraction identifies the
review being extracted; `stage_agent` identifies the executing agent.
Very short tasks may have no valid CPU interval; a missing field means unknown.
OOM/SIGKILL and the completion broker's hard-deadline `os.Exit` cannot run exit
hooks: inspect the latest non-final cumulative record for that task ARN separately, without mixing it into complete-task aggregates.
The first five minutes and the final sampling gap can be lost on a hard kill.

Across reviews, summarize complete tasks without double counting intermediate
records (CPU and memory outputs below are percentages):

```sql
filter msg = "task_resource_usage" and summary_type = "final"
| stats count(*) as tasks,
    count(cpu_average_fraction) as tasks_with_cpu,
    count(memory_peak_bytes) as tasks_with_memory,
    avg(cpu_average_fraction * 100) as mean_task_cpu_pct,
    pct(cpu_p95_fraction * 100, 95) as p95_task_cpu_p95_pct,
    max(cpu_peak_fraction * 100) as peak_cpu_pct,
    pct(memory_peak_fraction * 100, 95) as p95_task_memory_peak_pct,
    max(memory_peak_bytes / 1048576) as peak_memory_mib,
    max(memory_working_set_peak_bytes / 1048576) as peak_working_set_mib,
    sum(sample_count) as samples,
    sum(cpu_sample_count) as cpu_intervals,
    sum(sampled_seconds) as sampled_seconds,
    sum(sample_error_count) as sample_errors
  by task_type, allocated_vcpu, allocated_memory_mib
| sort task_type asc
```

Add `filter run_id = "<run-id>"` for one review, or inspect records with
`fields @timestamp, task_arn, run_id, component, provider, provider_attempt_id,
normalization_attempt_id, task_definition_family, task_definition_revision`.
The cross-task mean weights each task equally; the p95 column is the percentile
of task p95s, not a pooled percentile of all underlying samples. Task counts
include attempts with unavailable measurements; the `tasks_with_cpu`/
`tasks_with_memory` columns show measured coverage. Check sample
counts, durations and errors before deciding on sizing.

No S3 objects, custom metrics, Container Insights, new AWS resources or task size
changes are introduced. At 1,000 reviews/month × six tasks × seven records per
30-minute task × a conservative 2 KiB/record, ingestion is about 0.086 GB/month.
At the [current CloudWatch Logs example rate](https://aws.amazon.com/cloudwatch/pricing/)
of $0.50/GB (US East, checked 2026-11-16), this is about $0.043/month before free
tier, with negligible two-week retention storage. Even doubling this volume
stays well under $0.25/month. Metadata polling stays inside the task; there are
no metric API calls. Query scan costs depend on the selected groups/time range.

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

## Recovery evidence

A recovery generation retains its own execution input and attempt identities,
links reused native successes, commits fresh extractions/grouping, and publishes
against the original pinned commit. Corrupt/missing predecessor evidence or
unproven termination blocks admission. A new Check represents each attempt; the
failed predecessor remains truthful. See the
[hosted resume canary](review-qualification.md#hosted-resume-canary) for a repeatable
qualification of that lifecycle and its synthetic-provider limitations.

## Event-driven review recorder

The recorder consumes raw ECS STOPPED and Step Functions terminal events from
two EventBridge rules through a private, encrypted SQS queue. Coverage starts
when the new rules receive events, including events for already running work.
Queue bodies can contain execution inputs, outputs and ECS overrides. The
recorder never logs or stores a queue body as evidence. Bodies over 256 KiB
are refused and acknowledged.

### ECS stop report

The recorder writes `ecs-stop-report.v1` at
`ecs-stop-reports/<sha256(task ARN)>.json` from a trusted STOPPED event.
Report identity includes the cluster, task and task-definition ARNs, the
workflow execution Group and the required AWS stop time. The rule selects
the review cluster, both STOPPED statuses and review workflow Groups. The
recorder validates the account, Region, canonical task identity and task
family, accepting earlier revisions of the configured families. It covers
review, extraction, normalization, preparation fallback, finalization, the
fixture equivalents and the fixture launch-failure task.

The report records the enumerated stop code, the host container's exit code
and the AWS times for creation, image pull, start, stopping and stop.
`stopped_reason` and `container_reason` hold reason categories. Exact known
reasons map to fixed categories, including `workflow_ended` and
`out_of_memory`. Other reasons contribute their prefix before the first colon
only when it contains an alphanumeric character, uses ASCII letters, digits
and spaces, is at most 64 characters long, and contains no recognized
credential. The suffix is discarded.
`unavailable` distinguishes `not_reported`, `invalid` and `not_categorised`
facts. An unstarted task can legitimately lack optional host data. An
untrusted identity or missing stop time is refused and acknowledged.

### Execution end record

The recorder writes `execution-end.v1` at
`runs/<run-id>/execution-end/<generation>-<redrive count>.json` for each
terminal attempt of a Review, Fixture or configured ResumeCanary execution.
Generation is zero for the original execution and comes from the validated
Resume input for a resumed execution. The redrive count is zero for an
execution that was never redriven, so a redriven execution keeps one record
per terminal attempt.
The record identifies the run, execution and state machine, terminal status,
start and stop times, redrive count, admission outcome, control-state
intervals, history event ancestry and times, and ECS launch identities and
ordinals. The recorder stores screened failure facts. `unavailable` records
`not_reported`, `not_applicable`, `invalid`, `withheld` or
`execution_data_truncated` for missing optional facts. A value that fails
its screen is left out and named, never costing the record: a history event's
reviewer or state name, or a launch's state name, that fails its screen is
`withheld`.

Two history facts exist nowhere else once Step Functions history expires, so
each stored history event keeps them where it has them:

- `error`: the error name of a task, Lambda, evaluation or execution failure,
  timeout or abort event (`TaskFailed`, `TaskStartFailed`, `TaskSubmitFailed`,
  `TaskTimedOut`, `LambdaFunctionFailed`, `LambdaFunctionScheduleFailed`,
  `LambdaFunctionStartFailed`, `LambdaFunctionTimedOut`, `EvaluationFailed`,
  `ExecutionFailed`, `ExecutionTimedOut` and `ExecutionAborted`). The name is stored only when it passes the same
  screen as the execution's own error: a letter followed by at most 95
  letters, digits, `_` or `.`, and no recognized credential. Otherwise
  `unavailable.error` is `withheld`, or `not_reported` when the event has no
  name. A `Cause` is never stored.
- `task_arn` and `committed_result_sha256`: the completion broker's result on
  an ECS `TaskSucceeded` event. Its output is the broker's result when it is
  a JSON object with any of the result's fields (`task_arn`, `run_id`,
  `stage`, `committed_result_sha256`); native `runTask.sync` output uses
  AWS's capitalized names and stores nothing, as does JSON that is not an
  object (`null`, a string, an array or a number). The binding is stored only when the
  output parses strictly as the result, the task is a canonical task of the
  review cluster, the digest is a SHA-256 hex digest and `run_id` is the
  record's run. A result that fails those checks, including another run's,
  is `invalid`. An ECS `TaskSucceeded` whose output Step Functions truncated
  (`execution_data_truncated`), omitted (`not_reported`) or that is not JSON
  (`invalid`) cannot be told apart from a callback and names both fields
  unavailable.

These facts add no reads; they come from the history pages the recorder
already requests with execution data. The largest local history test, with
one of these facts on each of its 25,000 events, writes 5,678,105 bytes. With
the longest possible task ARN the facts add at most about 460 bytes per
event, about 11.5 MB for 25,000 events, which stays under the 32 MiB object
cap. A record over the cap is refused with an Error and acknowledged, leaving
a gap for that attempt.

Each terminal event's record comes from the execution history alone, cut at
that event's own terminal event. The history is append-only and keeps every
attempt's terminal event, so a delivery made after a later redrive still
records its own attempt. `DescribeExecution` confirms that the execution
exists and supplies only the facts a redrive does not change: the name,
state machine, input (bucket, run and generation) and start time. Its status,
stop time and redrive fields decide nothing. The recorder reads the
sequential history oldest first and stops at the first terminal event with
the event's status and millisecond stop time; later pages are not requested.
The 25,000-event cap counts the events through that terminal event. The
request and byte caps count every page read, including all of the page that
holds the terminal event, where a redrive can add later events, so a history
within one page of a cap is refused with one Error. The
attempt's redrive count is the number of `ExecutionRedriven` events before
it. The record holds the history from `ExecutionStarted` at event 1 through
that terminal event, with consecutive event IDs. A redrive may follow only a
failed, aborted or timed-out attempt, no second terminal event comes before
a redrive, and nothing follows a success. A control state's exit is the
first exit of the same kind and state name in its own entry's previous-event
chain. The derivation and the stored-record validator share these rules.

The facts a record states about its attempt come from that attempt's own
events after the last redrive in the cut: the error and cause recorded on its
terminal event, its admission outcome, control states and ECS launches. A fact
the attempt did not produce is marked unavailable, never taken from an earlier
attempt. An execution's whole story is its attempts' records in order.

A complete history without the event's terminal event is retried quietly while
it may still be lagging, that is, while it has no terminal execution event at
or after the event's stop time; the receive limit and dead-letter queue bound
the wait. If it has one, or holds a success, after which nothing can follow,
the event contradicts the history: an Error, acknowledged. A history whose
page chain is incomplete produces an Error and is retried. An invalid history,
invalid identity or exceeded cap is reported and acknowledged. The recorder
requests 50 events per page and bounds what it reads to 25,000 events, 1,024
HTTP attempts, 32 MiB per response, 512 MiB in aggregate and 95 seconds within
the invocation. The five-second bound on each record's store calls starts
after the record is encoded, validated and hashed. The end object is capped at
32 MiB and the stop report at 16 KiB.

### Review description

Fresh live Lambda preparation can include a screened `review_description`
in its successful response, using the GitHub pull request already fetched
by preparation. The workflow discards the response when producing its next
state input. Step Functions keeps the response in execution history for 90
days, where principals with `states:GetExecutionHistory` can read it.

After saving the execution end for generation 0, the recorder uses that
same history to attribute the Lambda success to the machine's Prepare state
and its run. It conditionally creates
`runs/<run-id>/review-description.json` (`review-description.v1`) with the
first valid body for the run. The record names `github_preparation` as its
source, the UTC start-of-read time as `observed_at` and the path, size and
SHA-256 of `run-manifest.json`. It carries the title, author ID and login,
head and base refs, and head and base repositories as observed. These facts
describe the pull request at `observed_at`, which can be later than the
commits the run reviewed; the run manifest names those commits. Missing
facts are named in `unavailable` as `not_reported`, `invalid` or `withheld`.
Text must be valid UTF-8 and pass the control-character and credential
screen. Byte limits are 1,024 for the title and each ref, 100 for the login
and 250 for each repository. Author IDs are decoded whole numbers from 1
through 2^53. The description is capped at 32 KiB.

The description write uses the recorder's five-second store window and the
writer registration of the end record's write, which always comes first in
the same invocation. A maintenance writer gate that is closed when the
delivery starts therefore stops it quietly before or at the end record's
write. A gate that closes after that write has registered the invocation
does not stop the description write in the same invocation; the update
waits for registered writers. A throttled or timed-out read-back of an existing
description retries quietly; if that never clears, the message reaches the
dead-letter queue without an Error, as for the end record. A failed or
stalled write, or any other read-back failure, emits one Error and retries
the delivery. An invalid or oversized stored description or an encoding
failure emits one Error and is acknowledged. Each of these Errors names the
description and the failed step in `operation`, for example
`save_review_description/put_record`. On redelivery, the recorder validates
the existing end record before retrying the description. The recorder
considers attributed Prepare successes oldest first and saves the first
valid description, so a valid success in a later redrive attempt is saved
after an earlier malformed one. If none is valid and at least one is
malformed, the delivery emits one `validate_review_description` Error and is
acknowledged after the end record is saved.

The ECS capacity fallback produces no description, which the loader derives
as `not_reported`. Synthetic fixtures have no description. Failed, stopped
or skipped preparation produces none. A Prepare retry that replays an
already committed preparation, for example after the first attempt's
response was lost, reads nothing from GitHub and returns no description. A
run prepared by an earlier release also has none. Missing, unreadable or
truncated Lambda output cannot establish a description. Resume generations
use the original run's description. Offline diagnostics reads the downloaded
description alongside the original manifest and reports a gap if their size
and digest binding fails.

### Delivery, recovery and operations

Recorder records use conditional S3 creates. The first valid body wins.
Redelivery accepts a stored record only after the strict reader validates
it. For an execution end, the reader establishes the schema, identity, stop
instant and attempt order, and the lineage and screening of every fact the
body supplies. It does not establish that the derived lists, `tasks` and
`control_states`, are complete: a body that leaves out a launch or interval
its history implies is accepted. Only the recorder writes these keys, with a
conditional create.
Conflicting or invalid stored records produce an Error and are
acknowledged. Failed or uncertain writes produce one
`review_recorder_failed` Error per attempt and keep the message retryable.
A failed writer cleanup can add a separate Error. Unexpected AWS errors
also produce an Error and keep the message retryable. The recorder quietly
retries a closed maintenance writer gate or a throttled, timed-out or
unavailable AWS read, including HTTP 503 and 504 responses. It also quietly
retries a missing execution description. A read that
keeps failing eventually sends the message to the dead-letter queue after
the receive limit. A successful delivery produces zero
application and platform log bytes. The recorder uses the same seven-day log
retention as the application's review status function.

At system level `WARN`, Lambda filters out ordinary startup, invocation start
and successful completion records. AWS maps failed initialization, restore,
runtime, report and extension events, as well as dropped-log notices, to
`WARN`. A handled item error returns a valid batch response and writes one
application Error. A failed writer cleanup writes its own Error. The budget
also reserves space for platform warnings on failed deliveries. [AWS Lambda
system log
levels](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-log-level.html#monitoring-cloudwatchlogs-log-level-mapping)
·
[AWS partial batch responses](https://docs.aws.amazon.com/lambda/latest/dg/services-sqs-errorhandling.html)

The recorder registers immediately before the conditional PUT and can create a
writer registration only while the gate is open. A leftover recorder
registration can hold the drain for at most about four minutes after the gate
closes (the two-minute Lambda timeout plus two minutes), compared with up to
16 minutes for existing Lambda writers. If a lost registration response or
failed cleanup leaves a writer registered late in a slow drain, the update can
exhaust its 15-minute drain limit and abort before Apply, after which it can
be restarted.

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

The older release uses its original evidence paths, including the
`ecs-stopped/` receipts that Resume uses. Offline diagnostics can read both
recorder records and the original receipts. For an execution end, the local
run identity must match the run manifest or the downloaded `runs/<run-id>`
path, and its execution must be the run's execution for its generation:
the run's own (or legacy webhook) execution for generation 0 and
`resume-<run-id>-<generation>` after it. Other records are reported as gaps.
Execution ends are listed by generation and then by attempt. When the run
identity is known, only stop reports whose workflow Group names one of the
run's executions are listed; `unrelated_stop_reports` counts the others.
Without a run identity, stop reports are listed with a gap that says they
were not matched to the run.

### Recorder cost

A typical four-reviewer review with Lambda preparation produces ten ECS stop
reports and one execution end. At 512 MiB and estimated runtimes of 0.25
seconds per stop and 2.5 seconds per end, the US East estimate per 10,000
reviews is about **$1.45** for Lambda, S3 PUTs, SQS requests and DynamoDB
maintenance activity. Successful deliveries add no CloudWatch log volume.
The estimate assumes small SQS messages and no redelivery, idle polls or
free-tier credits. S3 object retention is additional. Preparation fallback,
additional launches and retries increase request and compute costs. Failure
logs incur ingestion and seven-day storage charges.
An eligible review description adds one S3 PUT in the same recorder
invocation and writer registration.
[Lambda pricing](https://aws.amazon.com/lambda/pricing/) ·
[S3 pricing](https://aws.amazon.com/s3/pricing/) ·
[SQS pricing](https://aws.amazon.com/sqs/pricing/) ·
[DynamoDB pricing](https://aws.amazon.com/dynamodb/pricing/on-demand/)

The log budget adds zero bytes for successful recorder deliveries. It
allocates 1,536 bytes for the item and possible cleanup Errors and conservatively
reserves another 1,500 bytes for possible platform warnings on a failed delivery.
The retrying scenario totals 159,726 bytes against the 169,000-byte target. Actual billed
volume remains a development-installation measurement.
