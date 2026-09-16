# Review evidence and diagnostics

Native reviewers retain their own review behavior. MAR captures accessible
stdout, stderr, and explicitly scoped native diagnostic files, then normalizes
the native prose afterward. It cannot retrieve unexposed provider internals.

## Retention and security

Hosted execution writes immutable private S3 chunks below each provider's
`evidence/native/` prefix or each normalization call's `evidence/` prefix.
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
readable; v1 has evidence unavailable. Normalization v6 binds its call log;
each call in that integrity-linked log binds its own execution index. These
references distinguish native outcome from capture completeness. A capture
failure still prevents falsely reporting a fully successful review attempt.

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

Provider v2/v3 and normalization v6 manifests may include a bounded credential-screened
`failure` detail. Older manifests without it remain readable. Native execution and
host output validation are separate facts: extraction call logs retain queue time
(including a measured 0ms) and validation failures separately from native call
classification.

## What timings mean

Each normalization call retains exact safe instruction/schema/input/output,
start/end time, elapsed duration, operation, and native outcome. The grouping
input also retains host-assigned source IDs/spans, original wording, requested
provider/model/attempt, original and resolved locations, and placement reasons.
The grouping output retains all duplicate members and representative-selection
rationales. Partial successful call records remain when a sibling call fails.

Extraction uses the local finding CLI on retained Markdown. The CLI returns
immediate errors for invalid submissions and saves accepted selections separately
from the agent's final response. Source-extraction v3 artifacts contain host-resolved
ranges, source digest, explicit dispositions, and completion. The host revalidates
these against the original bytes before publication. Unaccounted non-whitespace
text blocks completion. Repeated text can be identified using the unaccounted
passage IDs returned by `findings list`, without model-computed offsets.

If a turn ends without a valid result, normalization resumes its exact session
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
review input download/checkout verification/native work, normalization downloads,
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

This read-only report inventories attempts, native outcomes, capture integrity,
pre-start launch failures and ECR probe metadata, per-call timings and trusted
stage/task timings without printing native text or prompts. It verifies referenced artifact sizes/hashes and reports missing indexes,
unrecognized terminal indexes, missing or incomplete `execution_evidence` indexes
(including a declared capture gap when the terminal index was unavailable),
corrupt chunks and refused symlinks. Traversal stops after 128 directory levels
or 100000 entries and records that bound as a gap.
Exit 1 means evidence gaps, not a successful clean report; exit 2 means the
directory could not be inspected. Private output and scratch artifacts should not
be attached to public issues indiscriminately.

GitHub errors retain safe request/status/rate-limit metadata through preparation,
publication, Check reporting, GraphQL identity, and token minting. S3 failures log operation, service
code, HTTP status and request ID at the storage boundary without service-message
payloads. Trusted stage failure logs include stage/run identity and distinguish
committed work from later diagnostic failure. When S3 is unavailable, those bounded
CloudWatch messages remain the fallback; the offline report cannot recover missing
CloudWatch logs or bytes never flushed. Use the recorded run/task identity to find
the fallback, not another paid review.

Pre-start launch evidence is stored separately under the provider attempt's
`evidence/launch/<attempt>.json` path. It retains only canonical run/provider,
execution/task/task-definition/cluster/image identities, allowlisted lifecycle
and stop fields, and bounded `DescribeImages` status, latency, digest, request ID
or error metadata. It never retains task overrides, environment, registry
tokens, image manifests, signed layer URLs, or arbitrary SDK payloads. A later
successful ECR probe describes only probe time and does not prove the original
pull succeeded.

The language-neutral contracts are
[`provider-launch-evidence.v1`](../schemas/provider-launch-evidence.v1.schema.json)
and [`provider-reconciliation-failure.v1`](../schemas/provider-reconciliation-failure.v1.schema.json).
Reconciliation errors are structured-logged and, when storage permits, retained at
`evidence/reconciliation-failures/<attempt>-<correlation-id>.json`. The offline
report exposes their phase, code and safe service/request metadata. An error with
no subsequent completion manifest is an explicit gap; a recovered invocation stays
visible without falsely reporting its provider completion as missing.

Checks show workflow admission time and link other PR commits/Checks. Admitted runs
finish and attempt otherwise-valid publication against their original head even
after updates or merge. GitHub rejection is an explicit failure, not a silent skip.
Workflow success output separates orchestration completion from the artifact-derived
Check status/conclusion. If terminal reporting is unavailable (including the fixture
workflow without a reporter), review status is explicitly unknown and points to retained
artifacts; successful orchestration never proves publication by itself.

## Known configuration failure

Antigravity's model IDs can fix an effort variant. For example,
`gemini-3.8-flash-low` conflicts with `high` effort. New settings submissions
reject this conflict at the affected field, and the native adapter rejects it
before launching a process. Existing documents/history remain readable and
other reviewers can still run. MAR never silently changes either setting.

See [architecture](architecture.md#normalizer) for finding accounting and
[all instruction sources](agent-instructions.md) for the prompt-review inventory.
