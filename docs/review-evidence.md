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

New provider-attempt v2 manifests bind the evidence index with its run-relative
path, size/hash (when committed), and capture status. Released v1 manifests
remain readable with evidence unavailable. Normalization v6 binds its call log;
each call in that integrity-linked log binds its own execution index. These
references distinguish native outcome from capture completeness. A capture
failure still prevents falsely reporting a fully successful review attempt.

Safe completed records flush at a five-second timer or size threshold. Local
mirroring adds up to its one-second polling interval. A partial record is held
until its credential boundaries can be checked; records over 4 MiB fail closed
with a capture gap. The invocation record stores executable, arguments, stdin
size, and stdin digest instead of raw stdin, so large normalization prompts
cannot create that gap. Abrupt task/host loss can lose bytes since the last successful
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

## What timings mean

Each normalization call retains exact safe instruction/schema/input/output,
start/end time, elapsed duration, operation, and native outcome. The grouping
input also retains host-assigned source IDs/spans, original wording, requested
provider/model/attempt, original and resolved locations, and placement reasons.
The grouping output retains all duplicate members and representative-selection
rationales. Partial successful call records remain when a sibling call fails.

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

## Known configuration failure

Antigravity's model IDs can fix an effort variant. For example,
`gemini-3.8-flash-low` conflicts with `high` effort. New settings submissions
reject this conflict at the affected field, and the native adapter rejects it
before launching a process. Existing documents/history remain readable and
other reviewers can still run. MAR never silently changes either setting.

See [architecture](architecture.md#normalizer) for finding accounting and
[all instruction sources](agent-instructions.md) for the prompt-review inventory.
