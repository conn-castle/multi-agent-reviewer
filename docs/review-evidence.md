# Review evidence and diagnostics

Native reviewers retain their own review behavior. MAR captures accessible
stdout, stderr, and explicitly scoped native diagnostic files, then normalizes
the native prose afterward. It cannot retrieve unexposed provider internals.

## Retention and security

Hosted execution writes immutable private S3 chunks below each provider's
`evidence/native/` prefix or below each extraction's or grouping's `evidence/`
prefix.
Local Docker execution writes the same chunks into its mounted output directory;
the trusted driver mirrors them to S3 while the container runs. Cloud credentials
never enter the local native container. Standalone `review`/`normalize` commands
retain evidence locally next to their output.

The terminal `index.json` records requested model/effort, pinned native version,
operation, start/end/elapsed time, exit/signal, native outcome, chunk ordering,
hashes, sizes, redactions, and capture completeness. A missing index means an
incomplete capture, not an empty successful run. Verify every referenced chunk's
size/hash when reading; a completed local index alone does not prove its S3
mirror finished.

Current provider-attempt v3 manifests bind the evidence index with its
run-relative path, size/hash (when committed), and capture status, and they
record orchestration `launch_failed` attempts with a linked
`provider-launch-evidence.v1` object. Released v1 and v2 manifests remain
readable; v1 has evidence unavailable. Extraction v1 manifests bind their
call log and execution index; normalization v7 (and released v6) manifests bind
the grouping call log. Each call in an integrity-linked log binds its own
execution index. These
references distinguish native outcome from capture completeness. A capture
failure still prevents falsely reporting a fully successful review attempt.

A review attempt that fails before it consumes the run snapshot and resolves
its settings records model and reasoning `unresolved`, with no review
intensity and an empty run-manifest digest and size; it never records a
guessed default model. Consumers take that attempt's configured selection and
reviewer label from the verified run manifest
(`prepare.Manifest.AttemptSelection` and `AttemptLabel`): extraction
provenance, the published availability line, and the finalizer's
`stage_attempts` history rows. The availability line therefore names the
configured label, not the raw instance ID. When the run froze no selection for
that reviewer, they report `unresolved`.

Claude review indexes also retain `requested_review_intensity` separately from
`requested_reasoning`. The run settings snapshot retains the configured
`review_intensity`; older snapshots without it use medium. The native invocation
records `/review <intensity>` and `--effort <reasoning>` independently.

Safe completed records flush at a five-second timer or size threshold. Local
mirroring adds up to its one-second polling interval. Stdin objects may reach
the 32 MiB transport limit; the host mirror scales that object's S3 upload
deadline with size (5s plus 1s per MiB, capped at 45s) so a large prompt does
not time out an otherwise successful capture. A partial record is held
until its credential boundaries can be checked; records over 4 MiB fail closed
with a capture gap. The invocation record stores executable, arguments, stdin
size, and stdin digest instead of embedding raw stdin in JSON. Safe stdin is
retained separately as one bounded `stdin` object (up to the transport limit),
with integrity and redaction status in the index, so large normalization prompts
do not create oversized escaped invocation records. Abrupt task/host loss can lose bytes since the last successful
flush. Already committed chunks survive without a terminal index. Parsing has
a separate 32 MiB transport limit: parser overflow does not truncate evidence.

Before durable writes, MAR redacts known invocation credentials, high-confidence
token forms, credential fields, bearer/JWT forms, and private-key blocks. The
credential registry reads only this provider's permitted credential files and
injected token, remains in memory, and is never serialized. Split writes and
multiline private keys are handled across record boundaries. No detector can
guarantee discovery of every unknown or encoded secret; artifacts remain private.
Unprocessable records and storage failures are explicit capture failures.

Diagnostic redaction preserves safe surrounding text. Publishable findings use
fail-closed credential screening instead: a detected credential withholds the
unsafe output and records its digest/classification, rather than silently
rewriting a finding. Secret-bearing raw text is never put into GitHub comments.
No new expiration or deletion policy is introduced.

Evidence uploads run outside the native pipe mutex through a bounded staging queue
(64 MiB of pending sanitized content, at most 1,024 chunks), so multi-megabyte debug
log bursts do not immediately exhaust a handful of network requests.
Queue exhaustion, upload failure and a bounded final drain timeout remain explicit
capture failures; they do not change the original native failure classification.
The index includes bounded gap records with stream/byte position and optional
invocation number when known. The same reason and stream on a later invocation
is a distinct gap; its `offset_bytes` is that process's stream-local offset.
Local mirroring polls new chunks and rechecks every retained chunk at completion;
unchanged size/mtime is never accepted as proof of unchanged content. Complete JSON
records isolate PEM-looking source literals from subsequent unrelated events, while
PEM base64 continuations in the same streamed JSON value remain withheld. An
unterminated JSON begin marker still starts that block when ordinary text precedes
it. Same-named continuation streams flush any pending record, then inherit that
block state so a key split across Antigravity invocations is not uploaded. A terminal index write
has its own bounded context even after upload-drain cancellation.

Provider v2/v3, extraction v1, and normalization v6/v7 manifests may include a
bounded credential-screened `failure` detail. Older manifests without it remain
readable. Native execution and host output validation are separate facts: call
logs retain validation failures separately from native call classification.
Extraction runs in its own task, so there is no aggregate extraction queue time.

## What timings mean

Each extraction and grouping call retains exact safe instruction/schema/input/output,
start/end time, elapsed duration, operation, and native outcome. Extraction
calls also retain the content hash of the `reviewer findings --help` text the
agent reads as instructions. The grouping input retains host-assigned finding
IDs, byte ranges, original text, normalized comments, reviewer instance and
provider/model/attempt, original and resolved locations, and placement reasons.
The grouping output retains all duplicate members, representative-selection
rationales, and advisory fidelity warnings. A failed extraction keeps its own
evidence and does not remove a sibling's.

Extraction uses the local finding CLI on the retained native Markdown. The CLI
returns immediate errors for invalid submissions and saves accepted entries
separately from the agent's final response. `source-extraction.v5` documents
contain the source digest, opaque entry IDs, exact byte ranges, each finding's
normalized comment and optional reported location, source byte ranges for
every Markdown code quote, context reasons, and completion. They do not copy
the source: the host revalidates them against the
immutable native bytes, when committing, when grouping, and when finalizing.
Unaccounted non-whitespace text blocks completion. The CLI and host reject
unlinked or changed Markdown code quotations in a new extraction, including
source ranges that cut bytes from native Markdown code. They cannot prove
that a model chose the right passage or included every meaningful source
fragment. Historical v4 evidence stays unchanged and is revalidated under
its original contract when the verified extraction manifest names the v6
instruction; v7 and v8 instructions require a v5 document. The current v8
extraction and v5 grouping instructions name Python 3 as the supported JSON
and byte-slicing helper; retained instruction bytes stay unchanged.

Grouping writes a protected `warnings` artifact (`fidelity-warnings.v1`) for
every successful attempt, possibly empty. Each warning links the flagged finding,
its reviewer instance, provider attempt, committed extraction manifest, and the
representative of its published group, plus the model's reason. Reasons stay in
this artifact; operational logs carry identifiers and counts only. A warning is
an advisory model judgment; an empty list is not proof that rewrites are faithful.

If a turn ends without a valid result, extraction or grouping resumes its exact session
under the original deadline and bounded history budget. Turn history retains
assistant output, finding-artifact snapshots and hashes, validation feedback,
timings, Agent Layer conversation handles, and immutable dispatch invocation IDs.
Agent Layer owns the native session; its `dispatch.json` and raw provider streams
are retained as execution evidence. MAR streams append-only provider artifacts
while waiting, then collects the complete retained files, including on failure or
cancellation. It does not use the bounded `dispatch output` display excerpt.
Snapshots use an evidence stream; the mutable CLI state
file is not treated as an append-only log. Large call logs can reference complete
execution evidence instead of repeating artifact bytes. Partial source is not
published, and failed recovery remains explicit.

Trusted stage timing events cover preparation queries/git work and upload,
review input download/checkout verification/native work, extraction and
grouping downloads,
configuration/result uploads, GitHub Check updates, and finalization artifact
verification, database resume/connect/lookups/writes, GitHub marker lookup and
publication. These events contain fixed operation labels and outcomes, never
opaque error payloads. Finalizer timing permission is restricted to its own
run timing prefix, not provider or normalized artifacts.

Native stream/diagnostic events expose tool activity, usage, model identity,
progress, or retries only where the CLI actually emits them. Chunk timestamps
are capture/flush observations, not precise provider inference timestamps.
Reported zero and absent fields are not interchangeable: for example a native
review mode may report `duration_api_ms: 0` while aggregate usage is nonzero.
Do not infer that it made no model calls. Requested models and provider-reported
resolved models are different identities.

ECS/Step Functions describe scheduling, image pulls, container start/stop, and
workflow completion. The status reporter retains payload-free workflow event
timestamps and ancestry in each run's `status/history/` prefix. Their intervals and native process intervals must be
reported separately; do not sum parallel reviewers or call CLI wall time
“inference time.” Detailed native evidence is retained in S3, not dependent on
CloudWatch log retention. Trusted Fargate stages retain task identity, image-pull
start/end, and available container create/start/finish timestamps from the
[AWS task metadata endpoint](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate-response.html)
in `timing/<attempt>/task.json`, without copying other metadata. A running
container cannot yet report its own stop time; workflow completion remains a
separate measurement. Absent measurements are unknown, never zero.

Authentication keeps its existing scoped lifecycle timing. Review diagnostics
do not collect browser/device approval codes, credential stores, unrelated
native sessions, or environment dumps.

## First-failure operator report

For an already downloaded `runs/<run-id>/` artifact tree:

```bash
node scripts/review-diagnostics.mjs .agent-layer/tmp/<downloaded-run-directory>
```

The `review-diagnostics.v2` report includes per-reviewer extraction attempts,
typed branch outcomes, and reviewer-linked workflow timings. Advisory fidelity
warnings identify the finding, reviewer, and selected representative; their
reasons remain in the protected warning artifact. The GitHub Check likewise
shows extraction outcomes separately from native-review outcomes, with
nonblocking fidelity-warning identities. Missing extraction or warning evidence
is an explicit error or capture gap, not an empty successful result.

This read-only report inventories attempts, native outcomes, capture integrity,
pre-start launch failures and ECR probe metadata, per-call timings and trusted
stage/task timings without printing native text or prompts. It verifies referenced artifact sizes/hashes and reports missing indexes,
unrecognized terminal indexes, missing or incomplete `execution_evidence` indexes
(including a declared capture gap when the terminal index was unavailable),
corrupt chunks and refused symlinks. Traversal stops after 128 directory levels
or 100000 entries and records that bound as a gap.
Unreadable evidence is reported as `evidence missing` (not found),
`evidence JSON invalid`, or `evidence inspection failed: <error name>`.
Exit 1 means evidence gaps, not a successful clean report; exit 2 means the
directory could not be inspected. Private output and scratch artifacts should not
be attached to public issues indiscriminately.

GitHub errors retain safe request/status/rate-limit metadata through preparation,
publication, Check reporting, GraphQL identity, and token minting. GitHub's own
error text is never retained: an error keeps only its HTTP status, request ID,
rate-limit headers, the allowlisted `resource`/`field`/`code` tokens, and, for
a few recognized actionable messages, a stable `github_reason` slug with a
MAR-authored message (`review_line_unresolved`, `secondary_rate_limited`,
`rate_limited`, `integration_permission_missing`, `resource_not_accessible`,
`bad_credentials`, `authentication_required`, `not_found`,
`validation_failed`). `github_query`
timing events cover the review `POST` and the GraphQL identity (`POST/viewer`)
as well as reads. REST success statuses come from the captured `--include`
frame (falling back to 200 for reads and 201 for `POST`). A 2xx response that
fails validation is a `response_validation` error with request ID, HTTP status,
and response digest, logged as WARN `github_invalid_response` with the caller's
`run_id` and `stage`. Verified-artifact
integrity failures in finalization name the artifact kind and run-relative
path; S3 service failures keep the allowlisted service diagnosis. S3 failures
log operation, service code, HTTP status and request ID at the storage boundary
without service-message payloads. Trusted stage failure logs include stage/run
identity and distinguish committed work from a later loss of diagnostics
(`diagnostics_incomplete`), which does not fail the stage. When S3 is unavailable, those bounded
CloudWatch messages remain the fallback; the offline report cannot recover missing
CloudWatch logs or bytes never flushed. Use the recorded run/task identity to find
the fallback, not another paid review.
For extraction branch reporting, inspect the `ExtractionStatusLogs` Lambda log
group for `review_extraction_branch`, `review_extraction_request_rejected`,
`review_status_update_failed`, and `service_failure`. Check publication and
other serialized reporting remain in `ReviewStatusLogs`. Workflow history
identifies invocation throttles that happen before either handler can log.

Pre-start launch evidence is stored separately under the provider attempt's
`evidence/launch/<attempt>.json` path. It retains only canonical run/provider,
execution/task/task-definition/cluster/image identities, allowlisted lifecycle
and stop fields, and bounded `DescribeImages` status, latency, digest, request ID
or error metadata. It never retains task overrides, environment, registry
tokens, image manifests, signed layer URLs, or arbitrary SDK payloads. A later
successful ECR probe describes only probe time and does not prove the original
pull succeeded.

A caught extraction task failure has no container manifest. The trusted
reporting path verifies the extraction identity against the run and provider
manifests, then writes `launch-evidence`
([`extraction-launch-evidence.v1`](../schemas/extraction-launch-evidence.v1.schema.json):
execution/task identities, error name, and a credential-screened cause or an
explicit withheld flag) followed by a failed extraction manifest with
`recorded_by: orchestration`. It is never recorded as a native provider outcome.

The language-neutral contracts are
[`provider-launch-evidence.v1`](../schemas/provider-launch-evidence.v1.schema.json)
and [`provider-reconciliation-failure.v2`](../schemas/provider-reconciliation-failure.v2.schema.json),
which adds an optional `reviewer_id` and a required MAR-authored `detail` (1 to
2048 characters) to
[`provider-reconciliation-failure.v1`](../schemas/provider-reconciliation-failure.v1.schema.json);
v1 remains valid for records already written.
Reconciliation errors are structured-logged and, when storage permits, retained at
`evidence/reconciliation-failures/<attempt>-<correlation-id>.json`. The offline
report exposes their phase, code, safe service/request metadata and, for v2
records, the reviewer instance and detail. A v2 record whose `detail` is
missing, empty, longer than 2048 characters, multi-line, or not a string is
withheld and reported as the gap "reconciliation failure detail missing or
invalid" (exit 1); the withheld text is never printed. An error with no subsequent
completion manifest is an explicit gap; a recovered invocation stays visible
without falsely reporting its provider completion as missing.

Each reconciler failure logs `provider_reconciliation_failure` with
`run_id`, `reviewer_id`, `provider`, `provider_attempt_id`, `launch_attempt`,
`execution_arn`, `correlation_id`, `lambda_request_id`, `workflow_error`,
`phase`, `code`, `detail`, `retryable`, `path`, and `service`, plus `reason`
(`retryable_storage_failure` or `handler_deadline`) when retryable and
`retries_remaining` when the request carries it. It is WARN only when the
failure is retryable and `retries_remaining` is above 0; a deterministic
failure, the final attempt, or a request without `retries_remaining` logs
ERROR. If the failure
object cannot be retained, `provider_reconciliation_diagnostic_persistence_failed`
adds `original_phase`, `original_code`, and `error_type`. Codes by phase:

| Phase | Codes |
| --- | --- |
| `request` | `invalid_request`, `invalid_identity` (including a missing or unsafe `execution_arn`), `invalid_launch_configuration` (missing or unsafe expected cluster, task definition, or execution role), `invalid_image_evidence` |
| `launch_evidence` | `non_launch_error`, `malformed_cause`, `malformed_failures`, `task_started`, `cause_identity_mismatch`, `cause_request_missing`, `cause_request_ambiguous`, `cause_request_invalid`, `launch_api_retries_exhausted` |
| `launch_evidence_verification` | `verify_failed` |
| `canonical_run` | `run_manifest_read_failed` (storage failure or deadline only), `run_manifest_invalid` (the stored run manifest is invalid; `detail` names why), `unselected_provider`, `provider_mismatch`, `selection_failed` |
| `provider_manifest_encoding` | `encoding_failed` |

Storage, existence, validation, and persistence phases keep their own codes;
for example, a provider manifest conflict whose readback fails is
`provider_manifest_persistence`/`conflict_verification_failed`, and one whose
existing content differs is
`provider_manifest_validation`/`conflicting_existing_manifest`. A
bare ECS API error on the final launch attempt is
`launch_api_retries_exhausted` and leaves the branch unreconciled. A rejected
request keeps whatever identity it carried and is retained when that identity
is bindable; its `detail` names the class: unknown field, wrong field type, not
one JSON object, or oversized. Only a retryable S3 failure (including a 409
`ConditionalRequestConflict`) or work cut off by the handler's own deadline is
returned as `ReconciliationTransient`, which Step Functions retries (see
[architecture](architecture.md#local-first-boundary)).

A successful invocation logs `provider_launch_reconciliation` with `status`
(`retry` or `recorded`) and `reason`: `existing_completion`,
`bare_ecs_api_error`, `pull_failure_retryable`, `placement_failure_retryable`,
`not_retryable`, or `final_attempt`. A newly recorded `launch_failed` outcome
logs ERROR; every other outcome logs INFO.

The reporting Lambda retains each live or fixture reconciliation gate decision as a
`review-join.v2` record under `status/join/` and logs it as `review_join`.
Each instance records its reconciliation and extraction status, its
`extraction_report_error` (`ReportFailed.<classification>` when the reporter
itself failed) and `unreconciled_error` (Step Functions error names only), and
`invalid_reason` when the branch value was rejected: `undecodable`
or `identity_mismatch` (workflow wiring), or `invalid_report_error`,
`invalid_unreconciled_error`, or `invalid_status_combination` (status
contract). `review_join` is ERROR when the decision is not `passed` or any
instance is missing or invalid. When reporting stops before the record can be
retained, `review_join_unretained` keeps the decision visible with `reason`
`outside_workflow`, `describe_failed`, `canary_target_rejected`,
`invalid_input`, or `combined_with_extraction`; a failed write logs
`review_join_storage_failed` with the structured `service` diagnosis and
`lambda_request_id`. A canary execution whose Step Functions error is
`resume_canary_target_rejected` never reaches admission and opens no Check.
The reporter logs INFO `review_report_canary_target_rejected` with
`execution_arn` and returns status `ignored` without naming a run, because
the rejection is not an admitted review. `review_join_unretained` is emitted
on that path only when the request also carried a join observation.

Checks show workflow admission time and link other PR commits/Checks. Admitted runs
finish and attempt otherwise-valid publication against their original head even
after updates or merge. GitHub rejection is an explicit failure, not a silent skip.
Automatic no-change triggers are decided during admission against the shared
review checkpoint on the same PR base. They retain a `no_changes` policy result
without starting reviewer tasks or creating a Check, review, or reaction; they do
not consume a follow-up slot. A missing prior commit gets the existing full
review fallback; other GitHub comparison failures stop admission explicitly
instead of assuming there are no changes.
Workflow success output separates orchestration completion from the artifact-derived
Check status/conclusion. If terminal reporting is unavailable (including the fixture
workflow without a reporter), review status is explicitly unknown and points to retained
artifacts; successful orchestration never proves publication by itself.

## Operational logs

Every Go entrypoint writes JSON `slog` records: Lambdas to stdout, and the
`mar` CLI, `reviewer` CLI, and stage containers to stderr, which keeps stdout
for human output and the one-line stage outcome. The `reviewer findings` tool
is the exception: its stderr is read by the extraction agent and stays plain.
Each record's `msg` is a stable snake_case event name. ERROR marks failures
that need operator action; WARN marks client, security, or degraded outcomes;
INFO marks normal lifecycle.

Failure records carry a stable category so different problems are
distinguishable: the component's existing `operation`, `phase`, `code`, or
`classification` field, or otherwise `reason`. They also carry the specific
MAR-authored message as `detail`, `message`, or `diagnostic`. Errors without a
MAR-authored message are identified by `error_types` (the Go type chain), not
by their text. Records include the correlation IDs the component has, such as
`run_id`, `execution_arn`, `lambda_request_id`, `provider`, `reviewer_id`,
attempt IDs, `launch_attempt`, and `request_id`. They never contain raw
external text: SDK error strings, subprocess or git output, HTTP response
bodies, tokens, codes, state, or cookies. AWS failures log only `error_code`,
`service_request_id`, `http_status`, and `transport`.

Correlation IDs travel in the request context (`internal/logctx`): every
entrypoint installs `logctx.NewJSONLogger`, callers attach IDs once with
`logctx.With`, and stage traces attach `run_id`, `stage`, `lambda_request_id`,
`provider`, `reviewer_id`, and `attempt_id`. The extract and normalize stages
also attach `normalization_attempt_id`. Records that shared code logs with
that context (`service_failure`, `operation_failed`, `operation_recovered`)
therefore carry the caller's IDs; a field the record sets itself wins. The
reporter, reconciler, and webhook attach their execution, Lambda request, and
delivery IDs the same way.

When a Lambda handler returns an error, aws-lambda-go prints the returned
Lambda error (`errorMessage` and `errorType`) with Go's standard `log` package.
The installed JSON logger routes that library line at ERROR; it remains
uncorrelated, so use the handler's preceding correlated record, such as
`review_status_update_failed`. The reporter and reconciler return only
MAR-authored messages and types (`ReportFailed.<class>`,
`ReconciliationTransient`, or `ReconciliationFailed.<code>`).

Common records:

| Event | Level | Key fields |
| --- | --- | --- |
| `stage_failure` | ERROR | `run_id`, `stage`, `status`, `committed_status`, `classification`, `provider`, `phase`, `reason`, `message`, `exit_code`, `signal`, `diagnostics_incomplete`, `publication`, `history`, `error_types`, plus `reviewer_id`, `attempt_id`, and `normalization_attempt_id` when the request carries them; allowlisted `service` and GitHub failure fields when available |
| `stage_timing_storage_failed` | ERROR | `run_id`, `stage`, `prefix`, `sequence`, `error_type`, `service_failure` |
| `admission_decision` | ERROR when admission failed, otherwise INFO | `run_id`, `repository`, `repository_id`, `pull_number`, `automatic`, `decision`, `operation`, resolved and admitted heads/bases, `ordinal`, `followups`, `duration_ms`, `lambda_request_id`; a failure adds `detail`, `error_type`, `error_types`, `deadline_exceeded`, `cancelled`, `service_failure`, `github_failure`, and `deadline=stage_deadline` when admission's own deadline ended the work |
| `workflow_stage_failure` | ERROR | `run_id`, `execution_arn`, `failed_stage` (`admission` or `prepare`), `reason=caught_task_failure`, and `error_code` from the caught Step Functions error name (or `unclassified` when it is not a safe code). This reporter record also covers a process crash or outer task timeout before the stage can log; the free-form task Cause is never forwarded. |
| `review_completion` | ERROR when uncommitted, failed, or with incomplete capture, otherwise INFO | `run_id`, `provider`, `reviewer_id`, `attempt_id`, `committed`, `classification`, `phase`, `diagnostic`, `exit_code`, `signal`, `evidence_status`, `evidence_gap`, `reason`, `invocation`, `secondary_failures`; snapshot failures add `snapshot_cause` and allowlisted `service` details |
| `extraction_completion` / `extraction_skipped` | ERROR on a failed extraction, otherwise INFO | `run_id`, `provider`, `reviewer_id`, `attempt_id`, `normalization_attempt_id`, `status`, `classification`, `phase`, `diagnostic`; completion also states whether its manifest was committed |
| `service_failure` | ERROR (WARN for a 404, or when a retrying caller marked the failure as expected with `artifacts.WithExpectedFailure`; then `expected_failure=true`. The S3 store's own in-process retries (`s3_upload`, `s3_download`, `s3_read_exact`) mark every attempt but the last this way, for a transient failure while the context is live) | `service`, `operation`, `key`, `error_code`, `http_status`, `service_request_id`, `transport`, `cause_types`, plus the caller's context correlation IDs |
| `stage_deadline_ended_work` | ERROR | `stage`, `deadline` (`stage_deadline` or `task_canceled`), `run_id`, `phase` |
| `normalization_completion` | ERROR unless the committed aggregate succeeded or was skipped | `run_id`, `normalization_attempt_id`, `committed`, `outcome`, `classification`, `phase`, `diagnostic`, `provider_count`, `warning_count` |
| `normalization_extract_completed` / `normalization_group_completed` | ERROR on failure, otherwise INFO | `run_id`, `normalization_attempt_id`, `classification`, `failure`, `duration_ms`, counts; extraction adds `reviewer_id`, `provider`, `attempt`, and the source digest and size |
| `normalization_fidelity_warning` | WARN | `run_id`, `normalization_attempt_id`, `finding_id`, `reviewer_id`, `provider`, `attempt`, `group_representative`, `selected` |
| `execution_evidence_gap` / `execution_evidence_gap_limit` | ERROR | `run_id`, `reviewer_id`, `attempt_id`, `normalization_attempt_id` (each when known), `provider`, `prefix`, `operation`; a gap adds `reason`, `stream`, `invocation`, `offset_bytes`, the limit record `limit` |
| `review_status_head_write_failed` | ERROR | `run_id`, `key`, `reason` (`write_failed`, `existing_head_unreadable`, or `head_conflict`), `detail`, and for a storage failure `error_code`, `http_status`, `service_request_id`, `transport` |
| `finalization_completed` | ERROR on failure | `run_id`, `review_classification`, `failed`, `phase`, `failure`, `publication_created`, `publication_reused`, `review_id`, `fidelity_warnings`, `history_recorded`, `duration_ms`, plus `reason`, `sqlstate`, and `github_reason`, each only when known |
| `database_connect_attempt_failed` / `database_connect_recovered` | WARN / INFO | `attempt`, `retry`, `reason`, `sqlstate`, `elapsed_ms` |
| `review_report_completed` | ERROR when reporting failed, WARN when the failure will be retried (in process, or by the workflow while `retries_remaining` is above 0), otherwise INFO | `run_id`, `status`, `conclusion`, `reporting_failed`, `failure` (the primary failure's message), `diagnostics_incomplete`, `duration_ms` |
| `review_report_canary_target_rejected` | INFO | `execution_arn`. A `resume_canary_target_rejected` execution is an intentional no-Check skip: `review_report_completed` then has empty `run_id`, `status=ignored`, and `reporting_failed=false` |
| `review_control_history_retention_failed` | ERROR | `run_id`, `execution_arn`, `reason` (`control_history_retention_failed`), `detail`, `error_type`, `service` (for a storage failure) |
| `review_status_update_failed` | WARN while retrying in process or while the workflow will rerun the report, ERROR otherwise | `run_id`, `execution_arn`, `event_execution_arn`, `lambda_request_id`, `attempt`, `max_attempts`, `will_retry`, `workflow_will_retry` (the request's `retries_remaining` is above 0 and the failure is `artifact_transfer_failed` or `service`), `retries_remaining` (when the request carries it), `reason` (`report_failed` or `deadline_exceeded`), `retry_skipped` (`attempts_exhausted`, `not_transient`, or `deadline_reserve`, when a failed attempt is not retried), `classification` (the primary failure's classification, `service` for an unclassified AWS service failure, `github` for a GitHub request or App token failure, `unclassified` otherwise, or `timed_out` with message "GitHub reporting deadline exceeded during retry backoff"), `phase`, `failure`, `error_type`, and `service` of the primary failure, and `secondary_failures` (the MAR-authored messages of up to 8 other failures of the same attempt) |
| `review_extraction_request_rejected` | ERROR | `handler_mode=extraction`, `classification=invalid_request`, `reason=mixed_or_missing_extraction`, `lambda_request_id` when Lambda supplies it. This boundary rejects mixed or missing extraction requests before execution/artifact I/O; no request body or cause is logged. |
| `review_status_startup_failed` | ERROR | `reason`, `handler_mode`, `error_type` |

`stage_failure` accompanies the unchanged stdout outcome. A MAR-authored
failure keeps its specific message in both; any other error reports `stage
failed` and is identified by `error_types`. Preparation, fixture preparation,
and finalize outcomes name the failing phase; finalize's are `decode_request`,
`open_store`, `hydrate_input`, `initialize_durable_timing`,
`resolve_finalization_artifacts`, `database_credentials`,
`database_connect_resume`, `read_run_manifest`, `prepare_publisher`,
`finalize`, or the finalizer's own phase (a stored-publication lookup failure
is `database`). A finalizer failure reads "finalizer <phase>: <message>" and
appends its cause only when the cause is MAR-authored or an allowlisted S3
service message; a driver, subprocess, or SDK cause (for example PostgreSQL
server text) never reaches the message and is identified by `error_types`.
An absent completion manifest is reported as
"provider completion manifest was not committed" or "normalization completion
manifest was not committed", never as a read failure.

If a prepare, review, extract, normalize, or finalize stage completes but its
timing evidence cannot be stored, the stage stays successful and exits 0 with
`diagnostics_incomplete=true`, and ERROR `stage_timing_storage_failed` names
the missing evidence; the committed result is real and only telemetry is
missing. Only a stage that had already failed exits nonzero, keeping its primary
failure. A finalize timing loss after history commits therefore leaves the
stage recorded. A stage's timing loss is reported only in that stage's stdout
outcome and its ERROR records; by design it does not reach the GitHub Check,
which marks diagnostics incomplete only for the reporter's own losses below.
The reporter behaves the same way: losing its own timing
evidence after its work sets `diagnostics_incomplete` on
`review_report_completed` and keeps a failed report's primary failure; only a
failure to start report timing is reported as "report timing evidence could not
be retained" (`artifact_transfer_failed`, phase `evidence`). Losing the
workflow's control history (the retained Step Functions timing evidence) is
also diagnostics only: it never fails or replaces the report's result. The
reporter logs ERROR `review_control_history_retention_failed`, sets
`diagnostics_incomplete`, and the Check says diagnostics are incomplete and
points the operator to that record.

`review_completion` names a failed native run with a stable `reason`:
`renderer_stall`, `native_exit_nonzero`, `native_error_result`,
`native_stream_error_event`, `native_stream_interrupted`,
`native_process_failed`, `review_deadline_exceeded`, `review_cancelled`,
`native_authentication_required`, `native_sandbox_start_failed`, or
`native_usage_limit`, or `native_api_error`. An Antigravity result that declares
`ERROR` with a recognized model API status, such as
`API error (attempt 1): UNAVAILABLE (code 503): …`, is described in phase
`native_result` from allowlisted fields only (for example "upstream model
service unavailable (UNAVAILABLE, code 503); request deadline expired"), with
the exit code when the CLI exited nonzero. It stays `native_failed`, so it is
never offered usage-limit recovery; unrecognized native error text stays in
private evidence and gets the generic `native_error_result` description.
Claude, Grok and Antigravity native-result parsing failures use phase `native_result`,
not the later extraction stage. Codex runs with `--json` report a usage limit only as a
stdout `error` or `turn.failed` event, so those events (not review text) are
recognized; the failure appends the vendor's "try again at …" time when it has
the known form. `invocation` names the Antigravity invocation that
failed. A failure joined behind the primary one (for example a replaced shared
credential link after a native failure) is listed in `secondary_failures`
(`classification`, `phase`, `message`, `reason`), and the provider manifest's
`failure` appends each distinct secondary message after the primary, separated
by `; `.

Extraction and grouping run on the Codex subscription through Agent Layer. When
Agent Layer reports that Codex failed with its usage-limit notice, the call is
`usage_limit` ("Codex subscription usage limit was reached", with the vendor
retry time when known), not a generic `native_failed`, and the Check asks for
operator action. The failed aggregate names every failed extraction.

A failed extraction manifest names a missing input as "provider completion
manifest is missing" or "native source is missing". A credential-bearing
source records `credential_detected`, with `discarded_extraction.sha256`
identifying the withheld source. When the workflow records an extraction that
ended without a completion manifest (`recorded_by: orchestration`,
`launch_failed`), the Check says it "ended without a completion record" and
points to the retained launch evidence, because the task may have started
before it failed.

The reporter makes up to 3 attempts in one invocation, 1 s and then 2 s
apart, and retries only a transient primary failure: `artifact_transfer_failed`,
an AWS service failure (`service`, including a denial), a GitHub request that
failed in transport or with HTTP 500, 502, 503, or 504, or an App token request
that failed in transport. An invalid request, invalid evidence (including a run
with no matching admission), and an unclassified failure fail at once with
`retry_skipped=not_transient`. Its work ends 5 s before the Lambda deadline,
and it skips a retry (`retry_skipped=deadline_reserve`) when the failed
attempt's duration plus the backoff would not fit before then, so the final
ERROR record and the typed Lambda error are returned instead of a sandbox
timeout. The Lambda error type `ReportFailed.<classification>` and its message
both name the primary failure (a GitHub failure is `ReportFailed.github`); the
other failures of the same attempt are listed in `secondary_failures`. A
reporting attempt that the reporter will retry logs its `service_failure`
records at WARN with `expected_failure=true`. The final attempt logs them at
their own level unless the request's `retries_remaining` is above 0 (the
extraction-report state passes it); then Step Functions will rerun an
`artifact_transfer_failed` or `service` failure, so that attempt's records are
WARN too, and only the last workflow attempt is ERROR.
Control-history retention is not retried, so its storage failures stay ERROR
during a retried attempt. The launch reconciler lowers only the S3 failures it would
retry (see `ReconciliationTransient`), and only while `retries_remaining` is
above 0; a denial or the final attempt stays ERROR.

When an extraction record exists but cannot be read (an S3 service failure,
throttling, a denied read, or an expired deadline), the failure is a storage
failure, not a verdict on the record: `stage.LoadExtraction` reports reason
`transfer` with the detail "<object> could not be read from storage". The
extraction-status handler then fails the report as a transient reporting error
("extraction record could not be read from storage", `artifact_transfer_failed`, phase
`evidence`, Lambda error `ReportFailed.artifact_transfer_failed`; the Check
shows "artifact transfer failed") instead of recording a failed extraction.
The extraction-status handler retries it in process (see above), and the
extraction-report state reruns it, like a `ReportFailed.service` failure such as a
DescribeExecution throttle, twice more (10 s, then 20 s, with full jitter;
both classes share that budget) before the branch is recorded with
`extraction_report_error`. Normalization names
"reviewer <key> extraction could not be read from storage". An authoritatively absent manifest stays `missing`, and a missing or
mismatched linked object stays `invalid`. In the reporter, evidence proven
missing (by an exact-key listing or a 404) or failing its integrity check is
`invalid_output`, never a transfer failure, even when its read was denied; the
message appends the MAR-authored cause.

Review-progress (DynamoDB) failures keep a specific MAR-authored message naming
the operation, such as "review progress could not be read", "review admission could
not be saved", "review admission remained busy; retry preparation", "review
checkpoint could not be saved", "review checkpoint remained busy; retry
finalization", or "review completion has no matching admission". A DynamoDB
service failure (outage, throttling, or denial) also logs `service_failure`
with `service` `DynamoDB`. In the reporter, a checkpoint failure (phase `checkpoint`) does not suppress
the Check and is classified by its cause: a DynamoDB storage failure is
`artifact_transfer_failed` with "reviewed commit checkpoint could not be
recorded: " and the progress store's message; a write that stayed busy is
`artifact_transfer_failed` with "reviewed commit checkpoint stayed busy under
concurrent review progress updates"; a run without a matching accepted
admission is `invalid_request` with "reviewed commit checkpoint has no matching
accepted admission for this run"; any other failure (for example a missing
progress record) is `invalid_output` with the progress store's message. When GitHub accepted the review
`POST` but its response could not be verified, `finalization_completed` logs
`publication_created=true` and the stage outcome reports publication
`published` with history `not_recorded`; a retry recovers the review by its
marker without a second `POST`. A storage failure logged by a wrapper with its
own event (for example `review_status_head_write_failed`) also produces a
correlated `service_failure` record; so does a review-settings DynamoDB load or
save failure in the webhook, management, or `hosted-start`. A
`head_conflict` (the retained head names a different commit) is not a storage
failure and logs no `service_failure`.

The local `reviewer` CLI logs its own events, including
`review_pr_provider_completed`, `review_pr_completed`, `review_pr_failed`,
`demo_native_provider_completed`, `demo_native_completed`,
`demo_native_failed`, `finalize_failed`, `review_failed`, `normalize_failed`,
`reviewer_status_unwritten`, `command_invalid`, `evidence_mirror_failed`
(WARN), `preview_render_failed`, `container_launch_failed`,
`container_wait_failed`, `container_exited_without_status`,
`container_log_unavailable`, `container_cleanup_unconfirmed`,
`image_build_failed`, and `antigravity_secret_not_projected`, each with a
`reason` where the problem has several causes. `review_pr_failed` and
`demo_native_failed` (both with `run_id` once minted) are logged only when a
run ends before completion, with a stable `reason` naming the step that
failed. For `review-pr` it is `options_invalid`,
`working_directory_unavailable`, `github_auth_unavailable`,
`aws_config_unavailable`, `aws_region_missing`, `bucket_unavailable`,
`codex_auth_missing`, `schemas_unavailable`, `database_unavailable`,
`publisher_identity_unavailable`, `id_unavailable`,
`run_directory_unavailable`, `prepare_failed`, `upload_failed`,
`image_build_failed`, or `interrupted`; for `demo-native` it is
`working_directory_unavailable`, `options_invalid`,
`run_directory_unavailable`, `interrupted`, `image_build_failed`,
`fixture_unavailable`, `checkout_failed`, or `fixture_identity_mismatch`
(`unclassified` would mark an early exit with no reason); a completed failed run records its failure once, in ERROR
`review_pr_completed` or `demo_native_completed`. `review_pr_completed` names
the first failure's `reason` (`provider_uncommitted`, `extraction_uncommitted`,
`normalization_uncommitted`, or `finalization_failed`), `phase`, and `detail`,
and carries `classification` only for a classified reviewer failure.
`demo_native_provider_completed` is INFO on success and WARN on failure, with
the provider's `classification`, `phase`, `detail`, and `exit_code` or
`signal`. The `--short-timeout-provider` provider's record carries
`expected_timeout=true` and is INFO when it timed out or was cancelled as
intended; a failed cancellation proof is still reported at ERROR in
`demo_native_completed`. `demo_native_completed` carries `failed`,
`failed_providers`, and `comparison_written`; when the comparison cannot be
written after a provider failed, the first provider failure stays the reported
`detail` and `classification`. `review_failed` and `normalize_failed` replace plain stderr for the
standalone `review` and `normalize` commands; `reviewer_status_unwritten`
(`encode_failed` or `write_failed`) reports a `status.json` that could not be
written. Container records carry the run's context correlation.
`antigravity_secret_not_projected` carries `run_id` and `attempt_id` for
`review-pr`, or `run_id` and `container` for `demo-native`.

A command-line error logs one ERROR `command_invalid` with `command`, `reason`
(`missing_command`, `unknown_command`, `flag_parse_failed`,
`missing_required_flag`, or `invalid_flags`), and `detail`, and exits 2; the
operator's input is never echoed. `hosted-start --repo/--pr` and
`hosted-auth --provider` are required-flag checks made before any AWS call; an
unknown `hosted-auth --provider` is `invalid_flags`.
`reviewer help` and `reviewer <command> -h` print usage on stdout and exit 0.

The hosted commands log INFO `hosted_fixture_started`, `hosted_review_started`,
and `hosted_auth_started` (with `execution_arn` and `run_id`, or `provider`,
`attempt_id`, and `task_arn`). A setup, start, wait, or authentication failure
logs ERROR `hosted_command_failed` with `command`, `reason`
(`aws_config_unavailable`, `hosted_outputs_unavailable`,
`settings_unavailable`, `setup_token_unreadable`,
`setup_token_invalid`, `too_many_reviewers` (with `max_enabled_reviewers`;
settings that enable more than 10 reviewers are refused before anything is
retained or started, even with `--providers`), `start_failed`,
`execution_failed`, `execution_unobserved`, or `authentication_failed`),
`detail`, `error_types`, and allowlisted AWS metadata (`aws_service`, `aws_operation`, `error_code`,
`service_request_id`, `http_status`, `transport`); a `start_failed` after the
run ID was minted also carries `run_id`. A fixture verdict failure logs
`hosted_fixture_failed` with `reason`, `execution_arn`, `run_id`, `status`, and
`error`; `execution_unobserved` and `verification_failed` add `detail`,
`error_types`, and the same metadata. Webhook, management,
reconciliation, and `mar` records are described with those components.

## Known configuration failure

Antigravity's model IDs can fix an effort variant. For example,
`gemini-3.8-flash-low` conflicts with `high` effort. New settings submissions
reject this conflict at the affected field, and the native adapter rejects it
before launching a process. Existing documents/history remain readable and
other reviewers can still run. MAR never silently changes either setting.

See [architecture](architecture.md#normalizer) for finding accounting and
[all instruction sources](agent-instructions.md) for the prompt-review inventory.

## Recovery evidence

A manual usage-limit recovery retains the original run manifest, checkout/diff,
settings and publication marker. Each generation stores an immutable input at
`runs/<root>/recovery/<generation>/execution-input.json`, linked by size and SHA-256
from the conditional progress record and linked to its predecessor and original
input. It records the selected native attempt per reviewer, a fresh normalization
attempt, requester ID and deployed snapshot. Missing or corrupt claimed successes
stop recovery; they are never silently replaced with a full rerun.

Native successes keep their attempt IDs and provenance. Failed native reviewers
get new attempt IDs. All selected successful native outputs receive new extraction
manifests under the generation's normalization attempt, including outputs reused
from earlier generations. The finalizer verifies this same-generation relationship.
The deployment snapshot describes the release used for recovery; it does not
rewrite the original run's deployment or claim that old native output used it.

The progress record retains both the original Check ID and latest attempt Check ID. Check external IDs distinguish
attempts without changing the root publication marker. Late Check assignments
cannot overwrite a newer generation. Permanent receipts include ignored stale
clicks and clicks that joined active work. A claim
without an observed execution or recorded successor Check can be retried from its
immediate predecessor with its exact frozen input; a changed release or uncertain prior task termination blocks it. Publication remains bound
to the root marker and pinned commit, with PostgreSQL locking and submitted-review
readback. A pending draft or arbitrary marker substring is insufficient evidence
that publication finished.
