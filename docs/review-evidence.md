# Review evidence and diagnostics

Inspect retained evidence before rerunning a paid review. MAR captures accessible
native output and scoped diagnostics; it cannot retrieve provider internals that
the native tools do not expose. This guide separates execution outcome, evidence
integrity, and user-visible publication.

## First-failure operator report

1. Obtain the Check's run ID and Step Functions execution ARN. Keep reviewer,
   attempt, task, and request identifiers from the affected failure.
2. Download the complete private `runs/<run-id>/` artifact tree into
   `.agent-layer/tmp/` using your authorized AWS tooling.
3. Run the read-only collector from the repository root:

```bash
node scripts/review-diagnostics.mjs .agent-layer/tmp/<downloaded-run-directory>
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

**Known local Muse limitation:** the host mirror's filename allowlist omits
`muse-trace-N`, although the native collector/index and offline reader support
those traces. A local terminal index can therefore reference missing mirrored
Muse chunks. Preserve local originals and treat missing S3 chunks as an integrity
gap. This is a code defect, not evidence that Muse emitted no trace; hosted and
standalone capture are distinct paths. The allowlist is in
[stage/evidence.go](../internal/stage/evidence.go).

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

## Codex native reviewer usage

Codex review retains invocation-local parent/review-child rollout files and
captures their native records as protected `diagnostic-N` chunks. Discovery is
limited to `sessions/YYYY/MM/DD/rollout-*.jsonl` beneath the fresh invocation
runtime. The stdout parent thread ID and native session metadata select only
that parent and its direct review children. Metadata admission reads share the
diagnostic byte budget. Completed metadata decisions are cached; unfinished
headers read newly appended bytes within the same bounds. Before admission, a
completed header verifies its cached prefix against the current file; in-place
rewrites produce an explicit gap. This one-time bounded verification does not
charge cached bytes again. Admitted headers are charged once. Unexpected session identities are excluded from raw capture
and record `unaccounted_session`, preventing complete accounting. Incomplete,
changed or budget-cut headers produce explicit capture gaps. Credential stores,
other home files and unrelated sessions are excluded. Raw selected records use the same
redaction, diagnostic bounds, immutable upload, private access and retention as
other native evidence; there is no separate expiration policy. Full session
records can include instructions, tool results and opaque encrypted reasoning
items; MAR does not decrypt those items.

The native rollout files themselves remain unredacted in the private invocation
runtime after the reviewer returns, until that runtime is reset or its task
scratch storage is disposed of. The auth projection is a fresh mode-0700
directory; only its credential file links into the shared credential store.
Session files are not copied into that store. Finishing evidence capture does
not scrub native scratch files; the screened immutable chunks have the separate
retention described above.

The terminal execution index optionally includes `codex_review_usage`, derived
from the credential-screened records queued for that capture. Per-response
records retain response/thread/turn/root identities, native context model and
reasoning effort, and token counts. Stateful PEM screening preserves only approved native protocol
literals in the same retained record before ordinary credential screening. It
never exempts arbitrary identifiers, model names or free text. Sanitized required
metadata makes accounting partial/unavailable with `accounting_metadata_redacted`;
safely linked response counters remain observed, while redacted model/effort
fields are omitted. A censored response identity is not counted, and cannot
establish a complete total. The observer reads only the screened retained record.
Response IDs are deduplicated; contradictory
records are invalid. Request sums must match native request cumulative counters
and the final child session counters, with matching parent/root identities and
completed turns. The request table is bounded to 4,096 entries; exceeding it is
explicit invalid accounting, while raw diagnostics retain their existing bounds.

- `complete`: `total` and `observed` contain reconciled emitted response usage;
  every required session and native completion is present and capture has no
  gaps. A recorded response with explicit zero counters can legitimately yield
  a zero total. This describes emitted accounting, not provider-side billing.
- `partial`: `observed` contains validated unique response usage, but native
  execution/session completion, parent/root metadata, final session counters or
  evidence capture is incomplete. An older counter preceding later responses
  is partial even if a completion event follows; a contradictory counter emitted
  after the observed responses is invalid.
  `total` is absent. Known failed/interrupted execution remains partial even if emitted
  request sums reconcile; requests that fail without usage cannot be invented.
  Recoverable retry/error notices followed by successful completion also leave
  usage partial: successful-response totals cannot establish usage for failed
  requests. This does not change the successful native review outcome.
- `unavailable`: no usable request accounting was captured; `total` is absent.
- `invalid`: malformed/conflicting accounting, identity failures or reconciliation
  mismatches prevent a trustworthy full total. Reasons and any observed records
  remain inspectable; `total` is absent.

Accounting status is separate from native review success and capture integrity;
accounting failures are logged and do not discard a valid native review or alter
its outcome. `scripts/review-diagnostics.mjs` reports the accounting status and
safe counters only after checking chunk integrity. It omits raw request details.
Old indexes without this field are unavailable for reviewer accounting, even if
outer `turn.completed` reports zero. Codex 0.163.0's review delegate suppresses
child token-count events and its outer serializer defaults to zeros. Removing
`--ephemeral` enables the alternate native session source without replacing the
native `exec review --base` harness, prompts, model/effort, tools or final output.

The historical 54 zero-only review captures have no recoverable child accounting
in the retained evidence and remain unknown. Extraction and combination usage
are separate. No prices, subscription charges or dollar estimates are supplied
by this contract.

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

Trusted stage/task timing is in S3, including available image-pull/container
lifecycle timestamps. Authentication has its own scoped timing; device/browser
approval remains a separate human interval. Canonical timing/capture sources are
[telemetry](../internal/telemetry/), [process diagnostics](../internal/reviewer/process_diagnostics.go),
and the [collector](../scripts/review-diagnostics.mjs).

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
both tails, without shortening native work deadlines. Work that runs into the
host's diagnostic deadline (for example an ECS stage that reaches its
completion bound) therefore retains its final events only in `stage_timing`
logs: no upload is attempted, `stage_timing_storage_failed` has
`reason=diagnostic_budget_exhausted`, and the stage reports
`diagnostics_incomplete`. A normal upload still makes one PUT. Recovery probes the exact
key and verifies size and SHA-256 before accepting an ambiguous upload. Denied
access or different bytes fail explicitly; ownership/claim writes do not use
this replay policy. Startup task metadata remains mandatory, so a stage that
starts inside its host's completion reserve fails durable-timing initialization
with "stage started inside the host completion reserve" rather than spending
that reserve; the metadata read also stops when the reserve begins, failing
with "host completion reserve began during startup". An exhausted diagnostic
budget is its own failure, not the stage or work deadline. Exhausted event storage failures retain the existing
`diagnostics_incomplete` contract.

## Operational logs

Correlate by `run_id`, `execution_arn`, reviewer/attempt ID, task identity, and
Lambda request ID. Key event families include `stage_failure`, `review_completion`,
`extraction_completion`, `normalization_completion`,
`provider_reconciliation_failure`, `review_status_update_failed`, and
`service_failure`. Records use MAR-authored context and allowlisted AWS/GitHub
service codes, HTTP status, and request IDs, not raw service/native text.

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

Extraction branch reporting is in **ExtractionStatusLogs**; serialized Check
publication and other reporting are in **ReviewStatusLogs**. Pre-handler invocation
throttles appear in Step Functions history because the handler could not log.
Installer records go to stderr; normal progress goes to stdout. A command's
reported identity/phase matters more than its last printed progress line.

Status reporting runs separately from the review. Failed reporting can leave a
stale/missing Check while the underlying work succeeds. Inspect reporting logs
and committed review/publication state before repeating model work. Deployment
interruption reporting can fail after a release installed; retry that exact
release as described in [updates](installation.md#updates).

For publication, retain safe request/status/rate-limit metadata, artifact
identity, and response digest. Never treat an unreadable review or storage object
as confirmed absence. The finalizer's marker/readback verifies a pinned-head
publication; repeated finalization must reconcile it rather than post another.
Detailed event/field contracts are maintained in the boundary implementations,
[finalizer](../internal/finalize/), and [status sources](../infrastructure/lib/stack.ts).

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
