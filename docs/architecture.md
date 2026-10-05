# Architecture

Status: Milestone 1 architecture agreed. The logical structure,
review context, artifact strategy, terminal state, local runtime, database,
normalization, GitHub publication, infrastructure definition, and likely AWS
compute target are selected. Deferred product behavior remains to be designed
when scheduled. Local implementation currently covers trusted preparation, S3
handoff, the native reviewers, per-reviewer Codex extraction, one
run-scoped Codex grouping, one trusted finalization, local Compose PostgreSQL, one GitHub review, and
explicit Docker stage entrypoints for prepare, review, extract, normalize
(grouping), finalize, and auth. The TypeScript CDK app defines the existing
MultiAgentReviewer deployment, including VPC, Fargate tasks, Standard Step
Functions, Aurora, EFS, and auth task definitions. Hosted fixture start,
native hosted authentication, live `hosted-start`, and signed GitHub-triggered
reviews are implemented. Deploying code and configuring the GitHub App webhook
are separate operational steps.

## Goals

- Run independent reviews from OpenAI, Anthropic, Google, and xAI agents.
- Use subscription-backed native agent tools rather than separate metered model
  API integrations.
- Use each provider's native agent harness and built-in review behavior where
  one exists, with only the minimal review instruction needed otherwise.
- Give every reviewer the same exact pull-request snapshot.
- Preserve both the exact native result and the normalized result for audit
  unless credential detection requires the native body to be discarded.
- Keep provider failures independent so one reviewer does not block another.
- Make the core workflow straightforward to run and develop locally.
- Keep cloud infrastructure out of the core application contracts.

## Logical Flow

```text
PR -> trusted preparer -> immutable checkout + diff in S3
                              |
                              +-> Codex runner -------> extract --+
                              +-> Claude runner ------> extract --+-> one Codex grouping -> one trusted finalizer -> one GitHub review
                              +-> Antigravity runner -> extract --+
                              +-> Grok runner --------> extract --+
                              +-> Muse runner --------> extract --+
```

Each reviewer instance is one bounded branch: native review, reconciliation of
its native outcome, then extraction of that review's findings. Extraction starts
as soon as its own review finishes; it never waits for other reviewers. After
every branch ends, one run-scoped Codex grouping selects among the extracted
findings and one trusted finalizer publishes. Waiting for all branches is
workflow control flow, not a separate processing stage. Local
development uses a small workflow driver against those stage contracts. A
Standard Step Functions execution is the AWS orchestrator. The credential-free
fixture machine is started with `hosted-fixture`. Live reviews are started
with `hosted-start` after native `hosted-auth` for each selected provider.

## Components

### Trusted input preparer

One trusted, model-free preparation task runs before the provider map. It uses
read-only GitHub authority to resolve the repository identity and PR commits,
fetches the pinned Git checkout, produces the mechanical diff, removes checkout
credentials, and uploads the archive and diff plus an immutable manifest to S3.
Every provider receives an independent checkout of the same prepared revision.

The workflow sends each reviewer a JSON request (`MAR_CLOUD_REQUEST`) containing
the bucket, run ID and reviewer/attempt identity, not repository bytes. The
consumer derives `runs/<run_id>/run-manifest.json`, validates it, and downloads
only `checkout.tar.gz`, verifying its size and SHA-256 before extraction.
Normalization separately consumes the mechanical diff for comment placement.
No supplemental PR context is collected or downloaded, including comments,
threads, timelines, checks, statuses, linked issues, or branch-policy configuration.

Preparation retries selected transient REST reads and Git fetches at
the operation boundary: at most three attempts with one- and two-second delays,
cancelled by the enclosing context. Invalid inputs, permission errors and
unknown failures are not blindly replayed. REST mutations do
not use read retries. Attempt logs retain safe diagnostics and recovery events.
SDK request retries remain with the SDK; interrupted S3 response bodies can be
retried into reset buffers or rewindable preparation-input files. Exhausted SDK
requests are not wrapped in another request retry loop.

Preparation artifact uploads and their completion marker use conditional writes
with checksum-verified reconciliation after uncertain responses. Matching stored
bytes are success; different bytes fail without overwriting. Claim/ownership
writes retain their original explicit conflict semantics. This does not restart
the whole preparation task or replay provider/model executions.

The checkout contains the complete working tree at the reviewed head and the
Git metadata required to compare it with the reviewed base. It does not imply
every remote branch, tag, submodule, or Git LFS object; unsupported repository
features must fail explicitly rather than produce an incomplete review.

Preparation keeps only repository identity and exact commits from its two GitHub
lookups. Request timing and safe diagnostic identities remain observable; raw
repository/PR snapshots and context-enrichment files are not retained.

The reviewer handoff is the pinned checkout and exact review range. There is no
generated context README or instruction to read supplemental GitHub files.

Provider tasks receive only short-lived, object-specific access needed to read
the prepared input and write their own attempt objects. They do not receive
a reusable GitHub credential, database authority, or general-purpose AWS
storage authority. The transport for these narrow object capabilities must keep
them out of the native agent's environment and logs.

The initial workflow prepares only the reviewed repository. Allowing users to
configure additional authorized repository checkouts is a backlog feature.

### Orchestrator

The orchestrator:

- creates a review run for an exact base and head commit;
- starts the selected reviewer branches (review, then extraction) independently
  and waits for all of them;
- tracks stage outcomes and actionable failures;
- passes immutable artifact references between stages; and
- invokes one run-scoped grouping normalization and one trusted finalization
  after the reviewer Map.

Stage-level application contracts must not contain execution infrastructure
identifiers such as ECS task ARNs, IAM role ARNs, or Step Functions envelopes.
S3 artifact locations are an intentional exception because S3 is the agreed
handoff in both development and production.

### Provider runners

Each provider invocation runs in its own isolated execution environment against
the same immutable pull-request snapshot. Provider credentials are isolated
from other providers, and a provider failure does not prevent completed
provider results from continuing.

The canonical provider identifiers used in persisted paths, manifests,
database rows, and publication markers are `codex`, `claude`, `antigravity`,
`grok`, and opt-in `muse`. Company names are display metadata, not provider identifiers.

The implementation uses one small product-level review interface and shared
host code, with small provider-specific adapters. Separate execution
environments do not require four separate applications. Provider-specific
images are justified only where installed tools or runtime requirements differ.
Each invocation receives its own materialized checkout. The reviewed checkout
is treated as read-only input; any incidental agent changes are discarded and
cannot affect another provider.

The review boundary is deliberately limited to performing one native review:

```go
type Reviewer interface {
	Review(context.Context, ReviewRequest) error
}

type ReviewRequest struct {
	CheckoutPath    string
	BaseCommit      string
	HeadCommit      string
	OutputPath      string
	Model           string
	Reasoning       string
	ReviewIntensity string // Claude-only; independent of reasoning
}
```

The host selects an adapter through an explicit provider-to-reviewer map; the
interface does not need an identity method. The context owns cancellation and
the deadline. A successful adapter call writes the exact native result to its
exclusive output path. The shared host performs common request checks,
post-execution output validation, credential detection, hashing, and local
completion-manifest creation. The environment-specific artifact-transfer
boundary persists the completed immutable objects to S3. Missing, empty,
non-UTF-8, or otherwise invalid native output is a terminal provider failure
and is not normalized. A detected credential prevents the output body from
being persisted and makes the provider attempt terminally failed.

Normalization receives only the selected final review text, never the execution
transcript. The adapters extract it as follows:

| Provider | Native review text written to `native-output` |
| --- | --- |
| Codex | Exact bytes from the validated `--output-last-message` file. Streamed assistant messages are not appended or used as a fallback. |
| Claude | The nonempty `result` string from the single `type: result`, `subtype: success` event, with `is_error` not true. Assistant and partial events are excluded. |
| Antigravity | The nonempty `result.response` string from the single successful result event (`result.status: SUCCESS`). Step updates are excluded. A permitted continuation uses only its successful result. |
| Grok | The terminal envelope's nonempty string `text`, when supplied; only when `text` is absent, concatenated `type: text` event `data` after the last `tool_call` or `tool_call_update`. A single terminal envelope with `stopReason: end_turn` is required. Earlier text is discarded at each tool event; thoughts, tool output, and usage events are excluded. |
| Muse | Nonempty `text` from the latest owned parent run's `run.terminal.completed` event, paired with its `run.lifecycle.started` identity. A workflow may resume that parent only through a same-session accepted background-terminal command and its matching linked/started run. Child results and progress text are excluded; a missing, duplicate, malformed, unfinished or unsuccessful parent terminal fails the review. |

Grok's streaming terminal event can omit `text`, so the final response is
reassembled from its text chunks without changing Markdown or literal escapes.
An explicitly empty, whitespace-only, null, or non-string terminal `text` fails
validation even when valid text chunks exist; only an absent field permits chunk
assembly. An empty assembled response also fails validation.
Execution stdout, stderr, and configured diagnostics remain independently
captured and redacted as evidence; excluding progress from normalization does
not remove it from that evidence. Native instructions, model and effort controls,
and provider failure/recovery checks are independent of this extraction.

Supplementary diagnostic files use one shared collector. Adapters declare an
invocation-owned root and relative fixed-file or rotating-file source. Every
directory component opens without following symlinks; directories and regular,
single-link files retain their identities across polls. Pinned files can still
drain after native cleanup unlinks them. Replacements, observed truncation,
unsafe opens, read failures, missing required sources and exceeded limits mark
the evidence index incomplete without changing an otherwise valid native result.
The entire capture, including continuations, permits 32 MiB of supplementary
raw bytes and 256 distinct enumerated directory entries. All concurrent followers
share a cap of 32 pinned file descriptors; closed source scopes release their
slots. Each rotating source also retains at most 32 segment identities. Renamed
aliases of a pinned inode are not copied again; a new inode at an allowed
rotating basename becomes another segment. A declared numbered-rotation family
shares one record/redaction stream across oldest-first segments, preserving
known-secret and private-key screening at file boundaries. Different families
remain separate; arbitrary filename relationships are not inferred.
Unexpected fixed-file replacement
remains a gap. Only detached Agent Layer provider captures admit recreation of
a genuinely empty, unlinked, unread file after a safe pre-start failure.
Files are polled each second and drained once before final evidence publication.
Files created and removed between polls, unflushed bytes after abrupt host loss,
and truncation followed by regrowth beyond the previous offset between polls
remain observability limits.

Claude, Grok and Antigravity's configured native debug files, Muse's already
emitted invocation-local bootstrap traces, and detached normalization dispatch
artifacts use this boundary. Codex's emitted exec diagnostics already enter
the stderr evidence stream. No provider-wide credential, settings or session
directory scan is performed. Muse's generated workflow scripts and owner
journals remain unavailable in the current headless mode; retaining bootstrap
traces does not establish the cause of historical workflow stalls.

Buffered, streaming, and PTY process execution are internal implementation
utilities, not optional capabilities on the product interface. Authentication
setup, health checks, and model catalogs are separate concerns and must not be
added to `Reviewer`. Provider-specific credential-state projection needed for
an invocation remains inside its adapter and execution environment.

Provider adapters own:

- native authentication and credential-state conventions;
- native command construction;
- model and reasoning selection;
- native process execution; and
- extraction of the exact native review result.

Adapters must use subscription-backed authentication and fail closed rather
than silently falling back to a usage-billed model API key. The native process
does not receive GitHub write authority and must not post reviews directly.

The adapters must pass the same contract tests through this boundary.
Provider-specific native command behavior, output extraction, preflight checks,
and secret-safe error classification remain behind it.

All adapters validate model-specific settings, absolute paths and the pinned Git
identity before launch. The shared host inspects the actual native bytes and
derives their size and digest instead of trusting caller-supplied metadata.
`reviewer.InspectedOutput` is the local typed result; the existing
`manifests.ProviderAttempt` is the common persisted completion envelope. Native
Markdown, spacing and Unicode are preserved, not normalized at this boundary.

Preparation emits safe phase timings from request decoding onward. Startup
events go to structured container logs before S3 is available; later phases
also write immutable S3 timing records. Logging continues after an evidence-store
failure, which is explicitly reported as incomplete diagnostics. GitHub reads
include operation/resource identity, duration, outcome, available HTTP/request
identity, and response byte count/hash. Invalid responses retain contextual
diagnostics, not raw payloads or credentials. Preparation performs no GraphQL
context-enrichment requests.

Reviewer orchestration uses the same startup/phase timing path. Correlated
`review_started` and `review_completion` logs identify the reviewer instance and
attempt, including failures that were successfully committed as product results.
Completion logs include classification, phase, native exit information and capture
completeness. Capture gaps also emit safe `execution_evidence_gap` logs independent
of S3 availability; usable native output with incomplete capture keeps its existing
product outcome. Vendor-unemitted internals and unflushed bytes after abrupt host
loss remain explicitly declared capture limitations.

Reviewers are not asked to produce the product's findings schema. Each adapter
uses the vendor's native review behavior with minimal instructions and retains
the resulting native output. Schema-constrained generation belongs only to the
later normalization stage.

Codex selects the review target with native `review --base` in the pinned
checkout, without supplemental developer instructions. Other reviewers receive
`Review the pull request changes in git diff BASE...HEAD.` directly in their
prompt. Claude retains its native `/review` entrypoint and independent intensity.
No reviewer requires a context README, context-path argument, or extra-directory
access flags.

### Normalizer

Native reviewers keep their vendor-owned behavior and prose. MAR never asks
them to emit its findings schema. Structured extraction happens afterward.

Normalization has two operations with separate instructions, deadlines, task
roles and durable artifacts. Hosted and local runs share the same stage
functions and contracts (`stage.PrepareExtraction`, `normalize.RunExtraction`,
`stage.CommitExtraction`, `stage.ExecuteGrouping`):

- **Extraction**, one per successful native review, runs in its reviewer's
  branch as soon as that review is reconciled. One agent conversation per source
  both locates each finding's exact source passage and writes one normalized
  comment for it. Extraction never receives the diff or other reviewers' output.
- **Grouping**, once per run after every branch ends, groups equivalent findings
  and selects one existing normalized comment per group. It cannot rewrite text.

The existing Synthesis model/effort settings control both operations. Each
extraction task has its own private runtime and session; hosted parallelism is
bounded only by the reviewer Map concurrency, with no aggregate extraction queue.
A failed native review is not extracted. An empty or missing native file is
invalid input, not a review without findings; nonempty prose with no concerns
extracts successfully with zero findings.

Before each normalization container closes, the adapter validates the response
against the retained Markdown or finding IDs. Invalid results receive
specific validation feedback through `al dispatch continue` with the original
conversation handle. Agent Layer owns the provider-native session ID and resume
command. MAR waits on each exact invocation UUID and requires confirmed worker
termination before accepting output or continuing. Each call retains its private
runtime across corrections; missing, invalid, or changed dispatch identities fail
without creating a replacement session. Corrections share the original timeout
and the bounded call-history budget. Exhaustion is a failed extraction or
grouping. Each turn's output, feedback, classification, and session identity are
retained in the call history, alongside one native evidence index covering all
processes. The host still validates source extraction, grouping, and final
publication.

Agent Layer is checksum-pinned in the runtime image (`docker/Dockerfile`). It runs under the
same restricted identity and filtered environment as native tools, in a generated
call-local project and empty Git repository (required by native Codex), with no
reviewed PR files, repository instructions, or external MCP servers.
Its built-in dispatch server remains present; `max_depth=1` prevents nested agent
work. MAR cancels detached work on deadline/error and checks termination evidence.
Provider stdout/stderr/events are streamed during execution and complete retained
artifacts are collected afterward; the 64 KB `dispatch output` excerpt is not used
as the normalization result. The configured normalizer remains Codex; native
reviewer adapters are unchanged. No Agent Layer source change or new service is
required.

Web search is disabled in the generated normalizer configuration. Grouping
receives paths to the input and JSON schema files; Agent Layer does not enforce
an output schema at the provider CLI. MAR validates the returned bytes and sends
format corrections through the same conversation. Live diagnostic streams and
final `dispatch-*` artifact snapshots intentionally overlap: final snapshots
retain bytes written during cancellation after live following stops.

Extraction reads the immutable native Markdown file named by
`$MAR_FINDINGS_SOURCE`; neither the source text nor a transformed copy is placed
in the prompt. The agent uses the local `reviewer findings` CLI in its isolated
container. `add` reads one JSON object on stdin: the exact source range as
zero-based UTF-8 byte offsets with exclusive end, the exact bytes of that range,
and either a normalized `comment` (findings, with optional reported code
location and required source ranges for each Markdown code quote) or a `reason`
(context). The extraction instructions tell the agent to preserve any priority
label, file and line stated in the native review;
location fields remain optional in the tool, so model behavior determines
whether that context is supplied. Nothing is trimmed, searched, or repaired;
exact byte equality is required. `list` shows saved entries and unaccounted
text; `remove --id` removes an entry for replacement; `finish` checks that the
union of saved ranges covers all non-whitespace text. Findings may share or
overlap source ranges, so one compound native comment can yield several
findings; context may not overlap a finding or other context. Entry IDs are
opaque host-generated counters, never derived from offsets or wording. Comments
are validated when added (UTF-8, control characters, the publication marker,
credentials, publication size, and exact source-linked Markdown code content).
Explanatory prose may be reorganized; quoted code, including backslashes, must
match the selected native source bytes after Markdown delimiter and indentation
parsing. For a code quotation nested in a list or blockquote, link its complete
content range; indentation or container markers between content lines are
interpreted in the original Markdown context. A source range inside native
Markdown code must cover its complete
parsed content; raw HTML code/pre quotations in comments are rejected with
Markdown guidance. The tool never repairs code. Rejected submissions return
actionable JSON errors and exit nonzero without changing
accepted entries. The complete contract is in `reviewer findings --help`, whose
content hash is retained with the instruction hashes.

The tool saves a `source-extraction.v5` document; the agent's final response is
retained evidence, not the extraction handoff. Missing completion is fed back to
the exact session with saved entries intact. The host revalidates the document
against its original source, materializes each finding's original text from the
verified immutable bytes and range, attaches reviewer-instance and
provider/model/attempt identity, and commits the extraction manifest last. The
model neither counts source lines nor supplies attribution. Byte validation
checks linked Markdown code bytes, but cannot prove that a model selected the
right similarly worded passage, included all meaningful native code, preserved
the meaning of prose, or classified every concern correctly. All decisions and
source text remain inspectable. Historical v4 artifacts stay unchanged and are
revalidated under their original contract only when a verified retained
extraction manifest names the v6 instruction; newly created extractions and
end-of-turn acceptance require v5 with the current v8 instruction. Retained
v7/v5 extractions remain readable under their original instruction contract.

Grouping receives only `{"findings":[{"id":"existing-finding-id","source":"complete original native review text","comment":"existing normalized comment"}]}`.
Each `source` is the complete exact immutable reviewer body, including its
introduction, caveats and conclusion. Multiple findings from one review repeat
that complete body by design. The host first validates reviewer/attempt identity,
source hash and exact selected passage against canonical records, then builds a
small typed model view. Checksums, offsets, provider/model metadata and resolved
placement remain in those host records. Full sources are screened for credentials
before any model call. The native-body 1 MiB, composed-input 13 MiB and call-log
32 MiB bounds remain unchanged; overflow fails explicitly without truncation.
Grouping's instruction bytes and `duplicate-selection.v5` version are unchanged.
Correction reads finding IDs from this view and still accepts older retained
metadata-rich grouping inputs. It returns `duplicate-selection.v2` JSON: groups with
member IDs, one existing representative, and a rationale, plus advisory
fidelity warnings. Every finding ID appears exactly once; ambiguous overlaps
stay separate. The model supplies no review event or summary prose. A warning
names a finding whose normalized comment may change the source's meaning; it is
a model judgment, not a verified defect, and it never blocks or changes
publication. Warnings are retained with run, reviewer-instance, finding, and
published-group identities in a protected artifact; operational logs contain
identifiers and classification only. An empty warning list is not proof of
fidelity. Unknown warning IDs or invalid groups remain invalid output. With zero
findings, no grouping model call is made; a single finding still gets the call
so the same advisory check applies.

Agent-facing surfaces are task-specific. Native Codex receives its base commit;
Claude's review skill receives intensity and the base/head range; Grok, Muse and
Antigravity receive a one-sentence diff review request. Antigravity's recovery
turn asks to continue the same task. Extraction reads the raw native body from a
file; its CLI help, byte ranges, code-source links, accepted entry IDs and
coverage/conflict diagnostics are needed to extract and correct findings.
Extraction and grouping correction feedback contains only the actionable
validation failure and same-task instructions. Finding-tool `add` returns the
accepted ID, plus `unchanged` or `same_range` only when applicable; it does not
echo the submitted kind/ranges. `list` retains accepted entries, source offsets,
comments, code-source links and uncovered prose while omitting empty optional
same-range diagnostics. `finish` acknowledges completion without analytic
counts. Durable extraction versions, source checksums, ID counters and full
validated selections remain in the saved artifact. Provider configuration,
runtime control, authentication messages and human status/evidence records are
separate from model content; native CLI internal prompts are outside MAR control.

The host renders the published review deterministically. The overall body
starts with a factual lead from verified reviewer outcomes, for example
`4 of 5 reviewers completed. 7 findings consolidated into 5 comments (3 inline,
2 general).` or `4 of 4 reviewers completed. No findings were reported.`,
followed by `<reviewer> unavailable: <shared outcome guidance>.` and, when
present, a single-line literal `Diagnostic:` paragraph (line breaks collapsed,
all ASCII punctuation escaped) from the verified completion record for each
unavailable reviewer; Check diagnostics use the same rendering. When the
diagnostics would push the body past its size limit, the longest are withheld
first with a note pointing to the Check. If no diagnostic fits with the note,
rendering repeats without it, retaining any shorter diagnostics that still fit;
only when no diagnostic fits either way are all withheld, keeping the note if it
fits. Finalization always verifies only the guidance sentence, whether or not a
diagnostic follows it.
Diagnostics stay in host presentation and are excluded from agent inputs.
Finalization also accepts the exact old
`<reviewer> unavailable (<classification>).` sentence in previously committed
v7 output without rewriting that immutable review. Released v5/v6 reviews keep
the compact sentence when finalization adds an omitted availability annotation,
so new diagnostics cannot consume those reviews' publication reserve.
Each group publishes its representative's normalized
comment unchanged, with the representative reviewer first and other
contributing reviewers as also-found-by attribution. The representative's
comment and its resolved location are selected as one unit. The immutable
reviewed diff determines postable locations. A unique exact quoted code line or
quoted function call can establish a correction on the same file/side; the
original location and a visible correction note remain. Unverified or unchanged
locations stay general with a placement explanation. Known container checkout
prefixes (`/work/checkout/` and `/checkout/`) are removed only for verified
location lookup; original metadata remains in the inventory. Invalid location
metadata does not discard an otherwise valid finding.

One GitHub review contains the complete result. MAR's conservative limits
(65,535 UTF-8 bytes for the overall body, independently for each inline body,
and 100 inline comments) are local guardrails, not claimed GitHub API limits.
Overflow fails explicitly with retained evidence; there is no truncation or
continuation publisher.

The published JSON stays `normalized-review.v3`. New extraction attempts use
`extraction-attempt-manifest.v1`; new grouping attempts use
`normalization-attempt-manifest.v7`, which links each successful reviewer's
committed extraction manifest and a `fidelity-warnings.v1` artifact and has no
composed model input or draft. Released v5/v6 aggregate attempts, which
extracted and grouped in one task from a composed model input, remain readable
without rewriting old artifacts or fabricating missing telemetry. Legacy
schemas are retained for history.

Exact safe inputs, instructions, schemas, outputs, call timings, source
provenance, and grouping decisions are retained in the call logs. Native
execution streams are captured separately while each process runs; see
[review evidence](review-evidence.md) for security, completeness, and timing
boundaries and the [instruction inventory](agent-instructions.md).

The Codex normalizer has no reviewed checkout, other-provider credentials,
database secret, or GitHub write authority. Extraction reads only its run
manifest, provider manifest, and native source and writes only its own
extraction prefix; grouping reads committed extractions and the diff and writes
only its normalization prefix. Native source bodies are bounded at 1 MiB, the
diff at 8 MiB, extraction documents at 1 MiB, and each retained call log at
32 MiB. Exceeding a limit fails explicitly.

A failed extraction of a successful native review is terminal and retained with
its diagnosis; sibling branches still finish, and grouping then commits a failed
aggregate rather than silently dropping that review's findings. If every
provider fails, normalization is skipped; a missing completion manifest is an
explicit handoff failure. Missing extraction output is never interpreted as zero
findings.

### Finalizer and publisher

The finalizer/publisher is trusted, deterministic application code invoked once
per run after the reviewer Map and the one grouping task. Locally it runs
in the review-pr driver. The selected AWS shape is a short-lived Fargate task.
It:

- records the run, every provider attempt, and the optional normalization
  attempt in one PostgreSQL transaction;
- revalidates every consumed manifest and object identity before any GitHub
  write: run, provider attempts, grouping, each linked extraction (run manifest,
  provider attempt, native source, reviewer instance, normalization attempt,
  model selection, instruction, call log, execution evidence and extraction
  document revalidated against the native bytes), and the fidelity warnings,
  each linked to a verified finding and extraction;
- revalidates the stored canonical schema and scans for credentials;
- creates at most one `COMMENT` GitHub review against the exact reviewed head
  commit containing the host-rendered overall body and inline comments, with
  sequential retry deduplication, even if the pull request has since advanced;
  and
- records returned GitHub identities and publication outcomes.

A branch whose native outcome cannot be reconciled, such as a missing
completion manifest, is an infrastructure failure rather than a failed
provider: the reconciliation gate after the Map fails the workflow as
`provider_reconciliation_failed` before grouping. A missing manifest found by
the finalizer fails the workflow as `finalizer_failed`. A committed
normalization failure is a recorded run outcome with no GitHub publication.
These two errors are the only workflow-level failures after the provider Map.

The normalizer host validates the JSON contract. The finalizer verifies the
stored result without rewriting it or changing comment locations. For v7 it
requires a `COMMENT` review whose body names every verified unavailable
reviewer; a mismatch fails verification instead of being repaired. Released
v5/v6 results had a model-authored summary, so the finalizer still appends any
missing verified availability line to those. Fidelity warnings are counted in
the finalization log and never change the outcome or the publication. A
missing, mismatched, or corrupt mandatory identity fails finalization; it is
never reinterpreted as an empty extraction. Preview and
publication use the same rendered inline/general contract. Publication is one
REST create of the overall body, inline comments, and review event. Submitted
reviews are recovered by publisher identity, exact-commit, and the run marker.
All reviews publish as `COMMENT`, including replay of older normalized verdicts.
MAR supplies advisory findings without approving or requesting changes. Humans
own the merge decision; a future approval job based on review discussions is
tracked in the backlog.

Comment-count limits are defensive ceilings, not target review sizes. An
expired deadline fails explicitly; it never drops comments or submits an
incomplete draft.

Native provider posting is not part of the provider runner contract. GitHub
write authority belongs to the product's publication path so publication can be
validated, correlated, and retried consistently.

The one published review is posted by one configured product identity under
the heading `# Multi-agent review` with a run-scoped recovery marker. Native
provider outputs remain independently retained. This avoids four separate
installations, credentials, and permission
models; provider diversity is preserved as raw history, not misrepresented as
four independent GitHub approval identities.

It connects directly to PostgreSQL using the same database protocol as local
development and reaches GitHub using temporary outbound task networking. It is
not an always-running service. Combining durable ingestion and publication in
this trusted step avoids a Data API adapter and keeps database and GitHub
credentials out of model-controlled provider and normalizer tasks.

### State and artifact layer

Permanent history uses two complementary stores:

- S3 is canonical for immutable safe native results, normalization metadata,
  normalized results, and the versioned configuration needed to interpret them.
- A relational database is canonical for immutable run identity, terminal
  provider outcomes, attempt and artifact indexes, and GitHub publication
  identities.

Step Functions execution history is the source of truth for live AWS workflow
state. The local driver owns only its current process state. PostgreSQL does not
mirror queued, running, or normalizing transitions.

The reviewer writes its attempt-scoped native result once. Every attempt,
including failed, interrupted, cancelled, and credential-rejected attempts,
retains safe execution and failure metadata. Captured native output is retained
only after credential detection accepts it. When detection rejects a body, the
system retains its digest and safe detection metadata but never persists or
publishes the body, and normalization does not run. The database stores
references and queryable facts rather than a second copy of complete artifact
bodies.

Safe retained native and normalized artifacts do not expire because database
ingestion or GitHub publication succeeds.

Stack teardown or resource replacement must not delete permanent history or
provider authentication state. CloudFormation retains the Aurora cluster, its
database secret, and the EFS file system; Aurora also has deletion protection.
The external S3 artifact bucket remains outside stack teardown. Retained
storage continues to incur storage charges. Intentional deletion requires a
separate explicit decision, not an ordinary deployment or cleanup.

The prepared checkout and diff are retained with the run
as its reproducible input history. A future user-directed deletion or retention
policy may remove a run as a whole; successful publication does not do so.

This split is not an archive tier added after execution. The permanent S3
objects are also the handoff between stages, which avoids a temporary-to-
canonical migration. A future global reconciliation path will need to detect an
object without its expected database record and a database record whose object
is missing or has a different checksum. Finalization still validates every
artifact it consumes; automated global reconciliation is not part of the first
milestone.

### Minimal review state machine

One Standard Step Functions `Map` state runs one branch per reviewer instance:
native review, native-outcome reconciliation, then extraction.
The schedule contains one item per stable reviewer instance, not one item per
provider. An ordered `reviewer_instances` settings list permits repeated providers
and identical selections. Provider identity selects credentials and image; reviewer
ID selects configuration, attribution, and status; attempt ID selects immutable
output paths. Incremental coverage belongs to the PR as a whole: changing or
adding a reviewer does not create a separate catch-up range.
The full settings/schedule descriptor is stored immutably at
`runs/<run-id>/execution-input.json`; stages verify its size and checksum before
using it. Step Functions retains the compact schedule and typed branch results
(reviewer identity, native reconciliation, and extraction status `recorded`,
`failed`, or `skipped_native_failure`), with bounded concurrency 40.
At most 10 reviewer instances can be enabled per repository
(`reviewsettings.MaxEnabledReviewers`); more is an invalid configuration.
Saving settings enforces it for the installation defaults and every
repository's effective settings that resolve; an override that no longer
resolves against the defaults is skipped on save and refused by the webhook
(503) when that repository is reviewed. Stored documents are read without the limit,
so settings saved before it existed still load and can be fixed, and review
execution enforces it before any work: the webhook checks the resolved
settings before retaining the deployment snapshot or storing input, and
`hosted.NewExecutionInput`, `EncodeExecution`, and `ReuseStoredExecution`
refuse an over-limit roster (including a previously stored input) with an
error matching `reviewsettings.ErrTooManyReviewers`. The deployment snapshot
rejects a `provider_concurrency` below the limit, so the Map (concurrency 40)
always runs every reviewer in one wave.
The 256 KiB workflow-state check remains a guard: it reserves, for each
reviewer, its worst-case typed branch result (identity, `unreconciled`,
`skipped_native_failure`, and 128-byte `extraction_report_error` and
`unreconciled_error` names), plus 1 KiB for `admission_result`, `admission`,
and `review_result`. Ten reviewers with the longest (64-character) IDs and
worst-case results fit; an input over the quota is rejected before it is
stored, rather than overflowing workflow state after every review has run.

The review workflow deadline is 5 h (18,000 s). It must exceed the
worst sequential stage path so the reconciliation gate and reporting run
before Step Functions ends the execution as `TIMED_OUT`. The template test sums,
on the success path, every task timeout, the maximum backoff of every retrier,
and a full rerun for each retry that can follow work: the finalizer's reruns,
one full review, one reconciler budget with its reruns for each of the three
launch attempts, and the report states' reruns. Only Lambda invocation
throttling (possible for the Check reporter at reserved concurrency 1) and
the ECS RunTask API errors count as pre-start retries that add only their
backoff. `Lambda.ServiceException`, `Lambda.AWSLambdaException`, and
`Lambda.SdkClientException` count as full reruns, because Lambda can raise
them after the function ran (for example when the invoke response is lost).
The extraction-report state also retries `ReportFailed.artifact_transfer_failed`
and `ReportFailed.service` twice in total (10 s, then 20 s, with full jitter),
so an S3 outage or Step Functions throttling that outlasts the reporter's
in-process retries gets spaced reruns before the branch is recorded with
`extraction_report_error`; no other `ReportFailed.*` class is retried. The
state passes `retries_remaining` (2 minus the state's retry count) so the
reporter logs a failure that will be rerun at WARN.
Relaunch follows only a proven pre-start failure, so it adds a reconciler
budget and the failed launch, not another review deadline. ECS decides how long
a failed launch takes, so the test assumes 300 s for each of the two. The bound
assumes one Map wave, which the 10-reviewer limit and the Map concurrency of 40
guarantee.

The state machine does not contain four copied provider branches, and it does not group or
finalize inside the Map. The Map retains the run envelope and compact branch
results, not repeated copies of each branch's input:

```text
prepare once
Map selected reviewer instances
  consume prepared input
  run provider task
    task error -> catch and continue so siblings finish
  reconcile the native outcome
  unreconciled -> extraction skipped_native_failure
  report the provider Check; it returns this branch's verified native outcome
  verified committed native failure -> report extraction skipped_native_failure
    without launching a task
  otherwise run extraction task (its own guard still skips a failed native
    review, which commits no extraction)
    task error -> record extraction launch failure with task ARN and cause
  derive extraction status from verified artifacts
after every branch ends
  any branch unreconciled -> report, then fail the execution as
    provider_reconciliation_failed
  one run-scoped Codex grouping
    task error -> finalizer
  one trusted finalizer
    exhausted retries -> fail the execution as finalizer_failed
  otherwise -> succeed
```

Extraction failures are recorded by the reporting path, never by the native
provider reconciler, which keeps its own result. Orchestration success does not
mask a failed extraction: grouping commits a failed aggregate when a successful
native review lacks a recorded extraction.

Provider, extraction, and normalizer failures are product outcomes when the trusted
finalizer records them successfully. They do not fail sibling providers. An
unreconciled branch fails the workflow as `provider_reconciliation_failed`
after every sibling finishes; a finalizer that exhausts its retries fails it as
`finalizer_failed`. Both are infrastructure failures.

Preparation failure is separately labeled `prepare_failed`. The success output
identifies orchestration completion, not a successful review; inspect the retained
attempts and Check for the review outcome. An admitted run continues and publishes
otherwise-valid findings against its pinned head even after PR updates or merge.
There is no stale-run cancellation or current-head publication gate.

All provider attempt IDs and one normalization attempt ID are minted before
the state machine starts; extraction attempts are addressed by reviewer and
normalization attempt. Provider, extraction, and grouping task states do not use
automatic Step Functions retries initially: repeating a model invocation can
charge or produce output twice, and an immutable attempt prefix cannot be
reused safely. The deterministic finalizer may retry with the same input.

### S3 handoff contract

The initial object layout is:

```text
runs/{run_id}/
  checkout.tar.gz
  diff.patch
  run-manifest.json
  providers/{provider}/
    review/{provider_attempt_id}/
      native-output
      manifest.json
  extraction/{reviewer}/{normalization_attempt_id}/
    instruction
    extraction-output
    call-log
    launch-evidence          (orchestration launch failure only)
    evidence/{call}/index.json
    manifest.json
  normalization/{normalization_attempt_id}/
    instruction
    output-schema
    normalized-output
    call-log
    warnings
    evidence/...
    manifest.json
```

`{reviewer}` is the reviewer instance ID, or the provider for provider-keyed
runs. Each extraction manifest links the run manifest, provider attempt
manifest, and native source it consumed, and the versioned instruction,
extraction document, call log, and execution evidence it produced. Native prose
stays canonical in its provider prefix; extraction never copies it. Each
grouping manifest links the run, reviewed diff, and every provider attempt.
Successful provider entries also link their retained native output and
committed extraction manifest; failed entries have neither. Released v5/v6
grouping attempts instead retained a composed `model-input`.

The run manifest binds repository identity, pull request, exact base and head
commits, selected reviewer instances, versioned configuration, and the size and SHA-256
digest of the prepared checkout and diff. The preparer writes this
manifest last so it is also the completion marker for run input.

Every attempt prefix is immutable. Producers use conditional object creation,
have no delete permission, and write `manifest.json` last. The externally
retained development bucket has versioning, S3-managed encryption, and all four
Block Public Access settings enabled. Object and object-version deletion must
remain denied. The manifest is the completion marker and contains the attempt
outcome, safe tool and execution metadata, and the size and SHA-256 digest of
each produced object. Exit status zero without a valid manifest is a failed
attempt. Conversely, a finalizer can retain and classify a complete, verified
artifact even if a later surrounding task reports failure.

Preparation is granted exact object keys, not the whole run prefix. It may
write and read back only `checkout.tar.gz`, `diff.patch`, `run-manifest.json`,
and `preparation.json` under its run, plus write-only phase timing under
`preparation/timing/`; it also reads `execution-input.json`, `admission.json`,
and `deployments/*.json`. Fixture preparation has the same written keys without
`preparation.json` or timing, and reads only `execution-input.json`.
`head.json` is written by the admission Lambda, not preparation. Both roles'
`s3:ListBucket` is conditioned to their written keys, for the exact-key probe
below.

Under a conditioned `s3:ListBucket`, S3 answers a read of an absent readable
key with 403, not 404. MAR treats a 404 as absent and resolves a 403 with a
`ListObjectsV2` probe using the exact key as prefix. A denied or failed probe is
a failure, never absence. This applies to verified-write recovery after a lost
`PutObject` response, provider and extraction manifest loads, extraction
launch-failure recording, and every reporting read. Reporting and extraction
launch-failure recording probe before reading, because absence is normal there.
Elsewhere absence is itself a failure, so the first 403 read is logged as a
`service_failure` before the probe resolves it; the resulting error names the
missing object.

The artifact-transfer boundary attempts to upload available output and a
failure manifest after normal failure or termination. Locally, this is the
driver; the hosted mechanism remains an explicit AWS research gate. Forced
termination can prevent completion of local artifacts, so the architecture does
not promise recoverable partial output after an uncatchable kill. Missing
output remains an explicit recorded outcome.

### Minimal relational model

The initial schema has two tables:

- `review_runs` stores immutable run identity, reviewed commits, the ordered
  reviewer roster (`selected_reviewers`), the
  run-manifest identity, the run-scoped normalization outcome, optional GitHub
  publication identity, and the finalized timestamp. Provider types belong to
  attempt records and frozen configuration, not a second roster.
- `stage_attempts` append-only indexes every provider attempt plus the one
  aggregate normalization attempt, including its `scope` (the provider or
  `aggregate`), optional `reviewer_id` (the stable instance identity for a
  provider attempt), outcome, S3 object identities, sizes, checksums, and safe
  metadata. The primary key is `(run_id, stage, attempt_id)`. Historical
  provider rows may omit `reviewer_id`; `scope` is then the instance identity.

Complete artifact bodies remain only in S3. Separate `artifacts`, `findings`,
and `publications` tables are deferred until a demonstrated query or one-to-many
relationship requires them. This keeps retry history queryable without copying
live Step Functions state into PostgreSQL.

### Publication consistency

S3 already holds the durable publication input, and Step Functions owns live
retry state. The finalizer does not add a transactional outbox or a
`publication_pending` database state. An outbox would ensure at-least-once
delivery of an intent, but would not make GitHub's create-review operation
idempotent.

Only one finalizer may publish a given run at a time. Step Functions invokes
it with the synchronous ECS integration and retries the same input only after
the preceding task has stopped. The initial local driver must enforce the same
rule. Recovery is a concurrent redrive of that run, started only after the
predecessor has stopped. Every finalizer, including that redrive, holds the
per-run PostgreSQL transaction advisory lock through marker reconciliation,
GitHub publication, and history recording
([Manual recovery after a usage limit](#manual-recovery-after-a-usage-limit)).
Retry verification compares only immutable run identity. The guarded terminal
update accepts an absent or identical GitHub identity and preserves the
original successful publication identity.

On every publishable invocation, the finalizer:

1. validates the immutable S3 manifests, objects, sizes, checksums, and schema;
2. returns successfully without a GitHub write when PostgreSQL already records a
   GitHub review ID for the run;
3. paginates GitHub's raw review bodies for a deterministic hidden run marker,
   reusing only a submitted review from the configured publisher and failing
   explicitly if another publisher submitted the same marker;
4. reuses the matching review or creates one review against the reviewed commit
   when no marker exists; and
5. records the run, every attempt, run-scoped normalization outcome, and GitHub
   identity in one PostgreSQL transaction.

Provider or normalizer failures skip GitHub and are recorded directly in one
PostgreSQL transaction. A crash after GitHub accepts a submitted review but
before the database commits is recovered by the next sequential retry, which
finds the marker and records the existing review. An ambiguous mutation result
ends the attempt without guessing. The next invocation checks for that
submitted marker first, then for one matching unpublished draft: this
publisher, this run marker, the exact reviewed head, `PENDING`, and no
submission. Only that draft is deleted and recreated. Unrelated drafts,
mismatched author or commit, and submitted reviews are never deleted. There is
no per-comment resume state machine. If the pull request advances during review, GitHub
retains the review against its original commit and may display affected inline
comments as outdated. Publishing against the reviewed commit preserves useful
subscription-funded work and follows GitHub's normal commit-specific review
history; users rely on the recorded commit and outdated-comment presentation to
interpret it.

Because GitHub does not provide a documented idempotency key for creating pull
request reviews, this provides effectively-once publication for sequential
retries, not an exactly-once guarantee. Recovery is the concurrent redrive path.
The per-run PostgreSQL transaction advisory lock serializes finalizers through
marker reconciliation, GitHub publication, and history recording, as described
in [Manual recovery after a usage limit](#manual-recovery-after-a-usage-limit),
so concurrent finalizers cannot both miss the marker. The residual duplicate
risk is an ambiguous GitHub acceptance, not overlapping finalizers. Losing or
failing to discover the marker is that same residual.

### Selected relational database target

Production uses Aurora Serverless v2 PostgreSQL. Local development uses a
containerized PostgreSQL instance so the schema, constraints, transactions, and
queries remain portable. DynamoDB is not selected because the workflow state
and artifact relationships benefit from relational transactions and would
otherwise require an environment-specific data model.

The production cluster starts with one Aurora Serverless v2 writer on an engine
version and in a Region that support auto-pause, configured with a minimum
capacity of 0 ACU and the five-minute minimum auto-pause interval. This accepts
cold-start latency in exchange for zero database compute charges while idle.
Storage, I/O, backups, and other non-instance resources can still incur idle
charges. Aurora automated backups provide a 7-day retention window for
continuous point-in-time recovery (PITR) against operational errors or data
corruption. Continuous PITR rollback capability is bounded by this 7-day automated
backup window, whereas indefinite persistence of historical review records is
provided by cluster lifecycle retention (`RemovalPolicy.RETAIN` and deletion
protection) rather than continuous point-in-time recovery. A single writer also
does not provide instance-level high availability; additional readers are
deferred until product availability requirements justify their ongoing cost.

The application must tolerate an ordinary resume of approximately 15 seconds
and a potentially longer resume after prolonged inactivity. It must also avoid
features that hold database connections open and prevent auto-pause. Trusted
finalizer tasks connect through the standard PostgreSQL protocol. The RDS Data
API and RDS Proxy are not used. Provider runners and model-assisted normalizers
do not receive database access.

## Local-First Boundary

Docker Compose defines the local PostgreSQL instance. A thin local driver
starts reviewer branches concurrently against credential-free containers. Each
branch extracts its own committed native review as soon as that review ends,
using the same stage functions as hosted runs. The driver waits for every
branch, then groups once and finalizes once.

The local driver reports provider and normalizer failures explicitly but treats
them as recorded product outcomes when trusted finalization succeeds. It fails
when preparation, orchestration, or trusted finalization fails.

The driver owns local process orchestration and the mechanical S3 transfer
around provider and normalizer containers. It downloads verified immutable
inputs into provider-private directories and uploads the completed local
artifacts those credential-free containers produce. Trusted host code validates
normalized JSON and scans for credentials;
it does not interpret native review prose, reproduce Step Functions execution
history, persist a second workflow state model, introduce a queue or
always-running coordinator, or grow into a general workflow engine. Containers
use the same versioned request, artifact, and exit contracts. The local driver
is a thin environment-specific translation of that one application workflow.
The AWS translation is one Standard Step Functions workflow per review, plus a
separate fixture machine that uses only trusted fixture stage tasks.

Provider task failures are reconciled by a separate short-lived Lambda that
reuses the review-status image but has its own role and handler mode. Step
Functions supplies its terminal ECS failure cause to that trusted boundary.
Pre-start proof is either an identity-matched `TaskFailedToStart` record with
no task/container start or exit evidence, including `AmazonECS.Unknown` when
that is the integration error name, or a validated ECS `RunTask` `Failures`
list. A proven pre-start failure is retried, at most twice, only when it is a
placement failure (a `RESOURCE:` Failures reason) or an image-pull failure
(`CannotPullContainerError`) whose immediate ECR `DescribeImages` probe does not
prove the digest absent. Bare `ECS.ServerException` and
`ECS.AmazonECSException` causes — plaintext or JSON API envelopes without task
or Failures identity — also consume remaining outer launches and do not commit
a `launch_failed` outcome. Oversized causes, JSON scalars, malformed object or
array text, and a Failures or task document that fails pre-start or identity
checks stay unreconciled. Each launch with proof is
retained with allowlisted task metadata or failure reasons and an immediate ECR
`DescribeImages` probe. The reconciler immutably commits a
`provider-attempt-manifest.v3` failure with `recorded_by: orchestration` and a
separate `launch_evidence` reference at the first proven non-retryable attempt
(reason `not_retryable`, for example an image the probe reports `not_found` or
a non-capacity `RunTask` Failures reason) or when the third launch also fails
with proof (reason `final_attempt`).
Started, malformed, denied, uncertain, or conflicting outcomes remain
infrastructure failures. The reviewer Map waits for siblings, then prevents
grouping when any branch is unreconciled. A caught extraction task failure is a
separate record: the reporting path verifies its identity against the run and
provider manifests and commits `launch-evidence` and a failed
`extraction-attempt-manifest.v1` with `recorded_by: orchestration`, never a
native provider outcome. The Map item drops the raw ECS
cause after the reconciler returns; retained evidence lives in S3.

The reconciler task retries only `ReconciliationTransient`, the Lambda
function timeout `Sandbox.Timedout`, and Lambda invocation errors; reruns are
idempotent. The handler returns `ReconciliationTransient` for a retryable S3
failure (5xx, throttling, request timeout, a 409 `ConditionalRequestConflict`,
DNS or timeout transport, or a connection that produced no response) and for
work cut off by its own deadline, 5 s before the Lambda timeout, so a hung
storage call is retried with its failure record retained. `Sandbox.Timedout`
is only a backstop. Denials, validation failures, and every other classified
failure are deterministic, so the branch ends unreconciled without another
invocation. An unreconciled branch result
carries `unreconciled_error`, the Step Functions error name only (for example
`ReconciliationTransient`, `States.Timeout`, `InvalidReconciliationResult`, or
`unknown_provider` when the failure has none), which reporting copies into the
join record. Deploy the review-status image that accepts this field before the
state machine that emits it; an older reporting image records those join
instances as invalid.

Artifact storage is the deliberate non-local dependency: development uses real
Amazon S3 rather than a filesystem adapter or third-party S3 emulator. This
keeps the storage implementation and its behavior the same in development and
production without requiring an emulated AWS control plane. Step Functions
Local and LocalStack are not part of the primary development path, and running
provider tools directly on the host is not the supported workflow.

| Responsibility | Initial local implementation | Possible cloud implementation |
|---|---|---|
| Isolated execution | Local containers | Standalone ECS Fargate tasks |
| Artifact storage | Dedicated Amazon S3 development bucket | Amazon S3 production bucket |
| Workflow orchestration | Thin local driver | Step Functions Standard |
| Relational history | Containerized PostgreSQL | Aurora Serverless v2 PostgreSQL |
| Provider secrets | Docker-mounted native homes and ignored local secrets | Per-provider EFS access points and encrypted secrets |
| Trigger | CLI | Signed GitHub webhook or hosted CLI |
| Publication | Trusted finalizer container using GitHub | Trusted finalizer Fargate task using GitHub |

The development path should exercise the actual provider adapters, normalizer
contract, validation, publication behavior, and S3 API behaviors on which
production depends. Docker and AWS credentials scoped to the development bucket
are therefore local prerequisites. A direct filesystem artifact implementation
is not part of the primary development path.

Development S3 access must be isolated from production with a dedicated bucket
and least-privilege identity that cannot access production resources. Block
Public Access and bucket versioning should be enabled. Developer and automated
test objects use distinct prefixes. A low AWS budget alert provides a cost
guardrail, but artifacts are not automatically expired because complete review
history is a product requirement.

The local review driver requires an existing development bucket; `mar install`
now provisions the hosted artifact bucket through `MarAssets`. The trusted preparer
and finalizer and the local driver receive the development AWS identity. The
driver transfers immutable inputs and completed outputs for provider and
normalizer containers; those containers receive no AWS identity. A native model
process never receives the trusted host's GitHub credential.

Review agents and the Codex normalizer run with native YOLO permissions:
Codex uses `approval_policy=never` and `sandbox_mode=danger-full-access`;
Claude and Antigravity use `--dangerously-skip-permissions`; Grok uses
`--permission-mode bypassPermissions --always-approve`. No command-specific
approval allowlist or nested native sandbox is imposed. Agent Layer's launch
code is a reference for these flags, not a runtime dependency.

An Antigravity review may continue its exact native conversation once when the
first process exits normally with the observed `ERROR` stream-interruption
message and matching, valid init/result conversation IDs. It waits one second,
rechecks checkout integrity,
and supplies only a neutral continuation prompt with `--conversation`. Both
processes share the original task deadline, native home, selected model/effort
and pinned inputs. Corrupt or ambiguous envelopes, unrecognized stream event
kinds, unrelated errors, cancellation, timeout, changed inputs and insufficient
remaining time do not continue. A second interruption remains a failure; there
is no third invocation or whole-review replay.

Both native invocations retain numbered output, command and diagnostic chunks
under one immutable `execution-evidence.v1` index. Optional `invocations` records
retain each process's timing, exit code, classification, native status and
conversation ID; optional chunk and gap `invocation` numbers bind evidence and
capture loss to a process. Existing single-process indexes remain readable.
Same-named streams flush pending records and inherit unterminated private-key
redaction state across the two invocations, including a JSON begin marker that
follows ordinary text.
Aggregate native timing spans the first start through the last actual process
exit (including the continuation wait); a continuation that never starts does
not clear that timing. Per-invocation timings describe actual process intervals.
Only an explicit successful result
from the original conversation supplies the recovered review body. Recovery uses
normal success presentation; the first interruption remains in private evidence.

The container remains the enforced security boundary: no Docker socket or host
workspace mount, restricted credentials, an unprivileged native child and
read-only task inputs for stage execution. The local driver mounts the disposable
checkout read-only and retains checkout mutation checks. Run the local driver
as a non-root user: its containers inherit the invoking UID, and Claude refuses
YOLO execution as root. Container stages explicitly drop native children to
UID 65532. YOLO removes interactive tool approvals;
it does not grant host access or remove checkout-integrity/output validation.
Provider authentication is necessarily visible to that provider's child and
must not be confused with the separate trusted AWS/GitHub/database credentials.

Trusted preparation and publication initially use a developer-supplied GitHub
credential with only the repository permissions required by those stages. It
may be a fine-grained user token or a short-lived GitHub App installation token;
the trusted boundary resolves the authenticated actor through GraphQL before it
creates a run. An installation token is preferred when a realistic demo may
approve a pull request authored by the developer. This local credential input
does not replace the hosted product's eventual installation-token minting.

## Implementation Languages

Use Go for the application runtime: the local CLI and workflow driver, trusted
preparer, provider host and adapters, normalizer host, and trusted finalizer.
Go's process, context, signal, and PTY model has already been proven against the
four native agents in the failed implementation. Reuse that behavioral evidence
and its relevant failure cases, not its package structure or generalized
frameworks.

Use TypeScript only for the AWS CDK application. Infrastructure synthesis and
deployment are operationally separate from runtime execution, so the two
languages do not share application models or create a cross-language runtime
contract. Persisted and inter-stage contracts remain language-neutral,
versioned JSON Schema and SQL rather than Go or TypeScript types.

This is an intentional two-language system, not a transitional state. Select
the best implementation language for each boundary rather than forcing CDK Go
bindings or rewriting the proven provider lifecycle in Node.js. It does not
select a language or framework for a future management interface.

## Infrastructure Definition

Define AWS infrastructure with one AWS CDK application written in TypeScript.
The CDK synthesizes ordinary CloudFormation, and CloudFormation remains the
deployment engine and owner of deployed stack state. Release production uses CDK
for synthesis; the Go `mar` installer submits packaged templates through the AWS
SDK so installation needs no Node.js, Docker, or source checkout. Do not add a
separate deployment ledger, generic repair framework, or automatic updater.
The installer creates new installations, reuses the same release, and updates
MAR-owned installations through inspected CloudFormation change sets while
preserving configuration. Resource removal and stateful replacement require
separately reviewed migrations; unowned stacks are never adopted. TypeScript is CDK's
native interface; using CDK's Go bindings would still require the Node.js/JSII
toolchain without improving the separate Go application runtime.

Application releases use a coordinated maintenance window: the installer stops
running executions of all owned workflows, including the optional development
resume-canary workflow when present, then stops and observes all active
tasks in the dedicated cluster before executing a validated application change
set. `ReleaseInterrupted` aborts produce failed Checks titled "Release interrupted
review"; generic aborts remain cancelled. After confirmed deployment, the installer
invokes the new reporter and can retry reporting on an exact-release rerun using
the execution's target-release cause. There is no permanent admission gate,
deployment ledger, or retained task-revision system. Repeated discovery cannot
replace the operator's pause on new starts. Failed updates do not restart cancelled
work. See [the update procedure](installation.md) for recovery and permissions.

Keep the CDK source direct and inspectable:

- do not introduce CDK Pipelines initially;
- do not create custom reusable constructs until demonstrated repetition needs
  them;
- avoid high-level pattern constructs that implicitly create ECS services,
  load balancers, NAT gateways, or other continuously billed infrastructure;
- use ordinary L2 constructs only when their synthesized resources and
  permissions are understood, and use L1 constructs for exact cost-sensitive
  or security-sensitive properties when needed;
- explicitly define networking with zero NAT gateways and no inbound access to
  one-shot tasks;
- pin Node.js, AWS CDK, and package dependency versions; and
- keep synthesis deterministic and free of AWS-side mutations or uncached
  environment lookups.

Tests over the synthesized template must protect the architecture's important
cost and authority invariants. At minimum, they assert that no NAT gateway, ECS
service, or load balancer exists; Aurora has one Serverless v2 writer with a
minimum of 0 ACU; task definitions retain their intended CPU and memory; task
security groups have no inbound access; and IAM authority remains separated
between preparation, providers, normalization, and finalization. These tests
supplement review of `cdk diff`; they do not replace a real development-stack
deployment before production.

Published templates do not require CDK bootstrap. The CDK-defined `MarAssets`
stack creates the destination account's private S3 bucket and ECR repository;
`mar` copies digest-pinned images there before creating the application stack.
The application owns the bucket's single TLS/history-protection policy. No
additional IaC state backend is introduced. Storage/request costs remain even
when application compute scales to zero.

Private release archives contain self-contained Go binaries for Linux/macOS,
amd64/arm64, with checksums and embedded templates/image references. GitHub package
download credentials remain local to installation, separate from AWS deployment
credentials and native-provider/GitHub App authentication. Homebrew distribution
and public releases are later efforts. See [installation](installation.md).

Fresh installation precedes onboarding: GitHub identifiers default to unconfigured,
no public webhook URL is created, and no provider credentials are fabricated or
copied from a development account. `mar verify` exercises the credential-free
hosted fixture; it is not proof of native authentication or GitHub publication.

## Selected AWS Compute Target

The production target is:

- one trusted repository-preparation Fargate task for each review run;
- one standalone ECS Fargate task for each provider attempt;
- one standalone ECS Fargate task for each extraction of a successful native
  review;
- one standalone ECS Fargate task for each grouping (normalization) attempt;
- one short-lived trusted finalizer/publisher Fargate task for each review run;
  and
- one small AWS Step Functions Standard workflow to orchestrate those branches.

Fargate tasks are ephemeral and no ECS service or worker instance remains
running while the product is idle. Step Functions waits for work without
keeping application compute running. Worker compute scaling to zero is a hard
requirement; persistent storage and networking may still have small idle
charges. This is the AWS target whose meaningful runtime constraints local
containers should reproduce; it does not change the decision to implement and
iterate locally first. Standalone ECS tasks meet these requirements directly,
so an additional AWS Batch worker and scheduling layer is not part of the
design.

AWS Batch, ECS on EC2, EKS, and Lambda-based reviewer execution are not selected.
Batch adds a scheduling layer without removing the product workflow; EC2 worker
capacity and EKS add idle cost or scale-from-zero operations; Lambda cannot
support the 30-minute review limit.

### Initial task envelope

Each reviewer has its own task definition so it can be measured and resized
independently. Initial sizing is based on the old implementation's successful
hosted 1-vCPU, 2-GiB task envelope, adjusted for Claude's current published
4-GiB minimum:

| Task | vCPU | Memory | Ephemeral disk |
|---|---:|---:|---:|
| Trusted repository preparer | 1 | 2 GiB | 20 GiB |
| Codex reviewer | 1 | 2 GiB | 20 GiB |
| Claude reviewer | 1 | 4 GiB | 20 GiB |
| Antigravity reviewer | 1 | 2 GiB | 20 GiB |
| Grok reviewer | 1 | 2 GiB | 20 GiB |
| Muse reviewer | 1 | 2 GiB | 20 GiB |
| Codex extraction, per reviewer (provisional) | 0.5 | 2 GiB | 20 GiB |
| Codex grouping (provisional) | 0.5 | 2 GiB | 20 GiB |
| Trusted finalizer/publisher | 0.25 | 0.5 GiB | 20 GiB |

These are starting allocations, not asserted minimum requirements. Fargate's
default ephemeral volume is 20 GiB; CDK does not set a custom size because AWS
only accepts explicit values from 21 GiB. The provisional normalizer envelope
matches the Codex starting allocation while allowing less CPU for its narrower
task. Capture peak CPU, memory, and disk use during representative reviews,
then right-size each attempt from evidence. Start with Linux x86-64 because
every old hosted image used it and provider binary support is already known.
Reconsider ARM per task after its exact provider image is supported and
qualified.

Hosted provider and normalizer tasks run the Go stage host as root and the
native process as UID/GID 65532. The child environment is closed and does not
receive AWS credential variables, GitHub authority, or database connectivity.
Fargate still exposes the task credential endpoint at `169.254.170.2`; without
the randomized relative URI the child cannot address it, but Fargate offers no
in-task packet-filter boundary. This residual risk is accepted. `SYS_PTRACE` is
never added. Hosted tasks drop exactly `AUDIT_WRITE`, `MKNOD`,
`NET_BIND_SERVICE`, `NET_RAW`, and `SETFCAP`, keep `CHOWN`, `DAC_OVERRIDE`,
`FOWNER`, `FSETID`, `KILL`, `SETGID`, `SETPCAP`, `SETUID`, and `SYS_CHROOT`,
and use a read-only root filesystem with task-local writable mounts. The
normalization schemas are copied into the shared runtime image at
`/opt/mar/schemas`. `infrastructure/go.mod` is a nested module so
`go test ./...` from the repository root does not compile AWS CDK Go samples
under `infrastructure/node_modules`.

### Persistent provider authentication

The selected concurrency design is one shared authentication directory per
provider and subscription identity, mounted into that provider's concurrent
tasks. Native harnesses read and update the same credentials directly; the
product does not serialize reviews or add a custom refresh lock. Shared
storage is not a guarantee that concurrent native token refresh is safe. This
is an accepted operational risk for the proof of concept: address demonstrated
provider problems rather than building speculative coordination now.

Only authentication state is shared. Session history, memories, learned
instructions, caches, and review workspaces remain task-local. Product history
in S3 and Aurora is independent of what reviewing agents can access. Hosted
Claude continues to use its SSM setup-token rather than acquiring a shared
directory unnecessarily.

Authentication, credential access, and credential-save failures must produce
explicit failed stage outcomes with actionable, secret-safe diagnostics. They
must not be reported as successful reviews, silently switch to API-key billing,
or cause every task to start an interactive login. Do not log credential values.

The CDK declares one encrypted EFS file system, per-provider access points, and
auth task definitions. `hosted-auth` starts those tasks and `cloud-stage auth`
runs native login. Fixture tasks do not mount EFS or receive provider secrets.
The file-system policy refuses anonymous (non-IAM) NFS clients, so every mount
needs IAM `ClientMount`, which each task role holds only for its provider's
access point.

EFS is mounted at `/var/lib/mar/auth`, accessible to the unprivileged native
child through a root-owned traversable parent. Native homes remain task-local:
Codex reviews/normalization, Antigravity, and local Claude receive credential-file
symlinks into the shared store; Grok uses its separate `GROK_AUTH_PATH`. Native writers update the
shared credential files directly. There is no invocation snapshot to copy back
on exit. The host checks for missing/invalid credentials and detached credential
links, reporting failures instead of silently saving an isolated replacement.
This checks observable filesystem failures, not whether a provider accepted a
token refresh remotely or silently swallowed an internal error.

Authentication lifecycle logs correlate provider and attempt ID with millisecond
timestamps: task entry, approval readiness, response storage and receipt, native
input delivery/result, the login process's exit (`native_exited`, with
`exit_code` or `signal`), credential persistence, cleanup start, and task
completion. Task completion includes duration and success/deadline flags. A
failed task logs its `task_finished` record at ERROR with stage `auth`, status
`auth_failed`, classification, phase, the MAR-authored message, the login
process's `exit_code` or `signal` when known (so a crashed or killed login CLI
is distinguishable from a rejected or expired approval), error types, and
allowlisted AWS metadata for AWS causes; the stage outcome is `auth_failed`.
A Claude login that exits before a code was submitted reports "Claude sign-in
ended before a code was submitted; reconnect to retry". A request
rejected before task entry logs ERROR `provider_auth_failed` with
`reason=invalid_request` and no provider or attempt. Logs never include
approval URLs, codes, tokens, handoff IDs, or raw terminal output. Compare these
with Step Functions timestamps to separate task startup, user approval, native
processing, and AWS completion reporting. Device-flow providers do not expose the
instant of browser approval; their approval-to-native-exit interval includes user time.

Interactive Codex and Antigravity login instead use fresh private candidate
credentials: Codex can delete old credentials during login, and Antigravity
replaces its credential file atomically. Only successful login publishes the
credential-only candidate to EFS as a replacement set: supported destination
paths that the candidate did not write are removed so a reconnect cannot leave
a previous Antigravity layout in place. Failed reconnects preserve existing
credentials.
Claude setup-token completion is recognized from the complete native success
screen before stopping its interactive process and saving the token to SSM.
Claude's authorization code is submitted using terminal bracketed paste followed
by Enter; unframed long input can cause its native UI to swallow the submit key.

New management attempts include an optional, attempt-bound SSM result parameter.
Only the native auth task can write its connected receipt, after durable credential
persistence. Management can read/delete it but cannot write it. Temporary approval
cleanup never deletes the receipt; retiring an old attempt removes it before the
next one starts. The UI uses the receipt immediately, without waiting for ECS/SFN
completion, and retains success with a warning if background cleanup fails. Older
attempts without a receipt keep the existing terminal-execution fallback. Active
tasks cannot be reconnected even if their receipt already confirms success.

- Codex persists `$CODEX_HOME/auth.json`. Official Codex CI/CD auth keeps the
  refreshed file; `--ephemeral` drops session files, not credentials.
- Grok persists `auth.json` at `GROK_AUTH_PATH`; `GROK_HOME` remains private.
- Antigravity persists `antigravity-oauth-token` or the nested
  `antigravity-cli/` path, whichever the successful login wrote, never both.
- Claude hosted login stores an encrypted SSM setup-token and injects
  `CLAUDE_CODE_OAUTH_TOKEN`. Local review links only `.credentials.json` into
  its private Claude config directory.

Local Docker runs use `.mar-auth/<provider>/` as the canonical shared store.
The first run imports only credentials from the old workspace auth directory;
subsequent runs use the shared store without reimporting or copying back to the
old directory. Both Git and Docker build contexts exclude `.mar-auth/`.

`hosted-auth` uses each provider's native login. Codex and Grok use device
login; Antigravity uses interactive login with the authorization response
supplied on stdin; Claude reads the setup-token from stdin into SSM. There is
no custom OAuth refresh client. Codex device login clears/revokes its existing
login before acquiring a new credential, so it starts in an empty private home
without a shared credential link. After native login succeeds, the host securely
publishes only the new `auth.json` to EFS with an atomic replacement and native-user
ownership. Failed or cancelled login never publishes its private candidate;
existing shared credentials are not exposed to native login for revocation.
This explicit login publication is separate from review-time refresh: reviews
still write directly to shared credentials and never copy a snapshot back.
Other providers retain the private-home/shared-credential login layout.
Neither review start nor login rejects an active review. Interactive
`hosted-auth` retains a best-effort check against another interactive auth task;
this is not an atomic lock or a concurrency guarantee. Codex extraction tasks
of one run overlap each other, that run's still-running reviewers, and other
runs' Codex invocations on the shared credential.

### Automatic GitHub triggers

A scale-to-zero Go Lambda Function URL receives GitHub App webhooks. It verifies
the SHA-256 HMAC over the original request bytes using an SSM SecureString secret
and checks the configured installation. `pull_request` actions `opened`,
`reopened`, `synchronize`, and `ready_for_review` on open PRs trigger the enabled
reviewer instances, including draft PRs. Other pull request actions do not start
work. GitHub automatically subscribes Apps with Checks write permission to
`check_run`; new Apps also list it explicitly, and older pull-request-only Apps
receive it without a settings change. `requested_action` with identifier
`resume_review`, and `rerequested`, request manual recovery of an eligible
usage-limit failure; they do not start a fresh review.
Each handled request emits a structured receipt and terminal decision with safe delivery
correlation, HTTP status, reason, duration, and run/execution identity when started.
Payloads, signatures, and credentials are excluded. Receipt without a decision is
an incomplete invocation, not evidence of acceptance. Events that never reach
the receiver still require GitHub-side delivery evidence. Dependency operations
(secret lookup, stored-input reuse, settings lookup, input storage, workflow start)
emit start/completion records and elapsed time. Lambda invocation IDs connect
these records to runtime timeout/crash reports even if no terminal decision can
be written. A missing completion identifies the in-flight operation, not the
underlying service's root cause. Raw SDK messages are not logged.
`webhook_operation_completed` and `webhook_decision` carry `detail`, the
MAR-authored message naming the failed check or step (for example "existing
execution input does not match this delivery" or "execution input could not be
stored"). A rejected or ignored delivery names its check with `code`:
`signature_missing`, `signature_prefix_missing`, `signature_not_hex`, or
`signature_mismatch` for the HMAC check, and `pull_request_not_open` (with
`pull_request_state`), `pull_number_invalid`, or `repository_id_invalid` for the
event. A failure without an earlier operation names it with `operation`:
`validate_configuration` (detail "state machine ARN is not configured" or
"artifact bucket name is invalid") or `create_execution_input`. Once review
settings resolve, the decision records `settings_revision`,
`enabled_reviewers` (enabled reviewer instances), and `enabled_providers`
(distinct enabled providers). `error_code` is the AWS error code
only after token screening, otherwise `unavailable`. Records carry the Lambda
request and delivery correlation (`lambda_request_id`, `delivery_id`,
`delivery_sha256`), and so do the `service_failure` records logged with that
context. A receiver that cannot start logs ERROR `webhook_startup_failed` with
`reason` `aws_config_unavailable`, `installation_config_invalid`, or
`deployment_parameter_invalid`. When stored review input cannot be reused or
stored because storage is unavailable, denied, timed out, or cancelled, the
reply is 503 and asks for redelivery after resolving storage access. When MAR
rejects the input (origin mismatch, invalid stored input, payload quota, or an
invalid deployment snapshot), the reply is 500 and points to the decision's
`detail`. When the repository's settings enable more than 10 reviewers, no
workflow starts: the reply is 422 with a plain-text message. When the webhook
resolved the current settings, it asks the owner to disable or remove
reviewers in review settings and then redeliver. When a redelivery reuses a
stored input over the limit, which cannot change, it says the input is refused
on every redelivery and asks the owner to fix the settings and trigger a new
delivery (push a commit or reopen the pull request). The decision logs
`decision` `rejected` at ERROR (only the owner can fix it) with `code` `too_many_reviewers`,
`max_enabled_reviewers`, the `detail` naming the count and the limit, and
`operation` `resolve_settings` (with `enabled_reviewers`) or
`reuse_execution_input` (a previously stored input over the limit).
Webhook operational logs are retained for 30 days. Missing reviews are investigated
using GitHub delivery history and these logs; there is no scheduled delivery
reconciliation service or separate delivery ledger. Expired evidence cannot be
recovered by extending retention.

The webhook starts the existing Standard Step Functions workflow and returns
without waiting for Fargate. GitHub delivery identity provides a deterministic
execution name for redelivery suppression. It does not pin the payload's head:
the admission Lambda resolves the current head before allocating preparation.

The first live workflow step is a dedicated admission Lambda (using the existing
review-status image with `MAR_HANDLER_MODE=admission`). Both webhook and manual
starts pass through it. It atomically records admission in the existing
management DynamoDB table under the `review-progress` partition. Conditional
transactions update the per-PR counter and immutable run/head records together.
The first automatic review is followed by at most two automatic follow-ups by
default; installation defaults and repository overrides can change that limit,
including zero. Admitted attempts count even if preparation or providers fail.
Automatic triggers for an already admitted head finish as `duplicate_head`.
Explicit `hosted-start` requests bypass head deduplication and the limit, neither
consuming nor resetting the automatic allowance. Increasing the limit permits
future automatic triggers; it does not rerun previous rejected executions.
An exhausted allowance is reported, not reviewed: admission's policy result
records the shared checkpoint it saw, and the reporter creates one completed
skipped Check on the resolved head, attributed to the PR and reused by later
triggers for the same PR and head, with no comment, reaction, recovery action or
review work. Its text describes that automatic trigger's admission-time
snapshot. A missing or invalid head or checkpoint record fails the report. Duplicate heads and no-change commits stay
silent. Neither limit nor duplicate-head exits launch Fargate.
Status reporting waits for the preparation result before opening a check.
Admitted failures still report explicitly;
silence is not a successful review of the current head.
Admission's own work ends 5 s before the Lambda deadline, so a stalled step fails
with "admission did not finish before its deadline" (the Lambda error and the
`admission_decision` detail, with `deadline=stage_deadline` and the stalled
`operation`) instead of a Lambda timeout.
Admission retries reuse their original commits, shared checkpoint and outcome. This does
not promise that all preparation artifacts can be recreated after partial
immutable uploads. Admitted runs finish their pinned heads after newer pushes.
Lambda writes `admission.json` (`admission.v1`) containing the canonical repository
ID, frozen progress decision, and hash of the hydrated execution input. It returns
the object's size and SHA-256 to Step Functions; its fixed filename is derived,
not repeated in the reference. Preparation verifies that
identity and input binding, rejects policy skips and repository mismatches, and
uses the admitted commits even if GitHub's PR head has since changed. Preparation
has no review-progress DynamoDB permission and does not make another claim.
Review-progress records do not set the table's `expires` attribute; they are
retained until the table is removed so retries, duplicate-head suppression, and
the shared reviewed-commit checkpoint remains available.

Any verified successful reviewer advances one shared PR checkpoint. Failed
siblings do not retain separate coverage, and all-failed runs do not advance it.
The existing status reporter records this while processing reviewer outcomes,
independently of normalization or GitHub publication success. It is invoked after
each provider and on later workflow transitions/failures. No container task can
write review progress. Checkpoint errors remain explicit, but do not suppress
GitHub status reporting or prevent publication/history work from being attempted.
An older admission finishing late cannot replace a newer checkpoint. Preparation
selects one common native-review range using the shared checkpoint head only
when it remains an ancestor and the PR base is unchanged. Otherwise all reviewers
perform a full review with a recorded reason. Model/reasoning changes do not
invalidate the shared checkpoint. The complete checkout and full postable PR diff remain available. Manifests, published bodies and Checks identify
the shared range as "changes since the shared review checkpoint"; a clean
incremental review does not reassess earlier findings, and Checks and published
bodies say that a failed or newly added reviewer does not separately review the
earlier changes.
Provider types are derived from selected reviewer instances and their frozen
settings rather than repeated in new `run-manifest.v2` preparation manifests.
Historical examples remain unchanged; the obsolete v1 schema and runtime contract
are removed rather than supported through compatibility branches. This development
change does not migrate old run artifacts or obsolete development history tables.
Fixed execution-input and admission references have a pathless type containing
size/checksum only; their
paths are defined by the receiving stage. The preparation artifact inventory
still names the objects it verifies; those names are not redundant path copies.

The immutable `execution-input.json` freezes the effective repository review
settings and revision, reviewer schedule, and a size/checksum reference to the
configured deployment snapshot. Before a new hosted run is scheduled, the
receiver or CLI reads the deployment configuration published by infrastructure
to `/multi-agent-reviewer/hosted/deployment` and retains it at
`deployments/<sha256>.json` in the artifact bucket. Subsequent runs with identical
configuration share that immutable object. Redelivery reuses the original input
and deployment reference instead of rebinding to today's configuration.

Infrastructure derives the snapshot from its configured constructs: release
image digests and repository, task-definition identities, task CPU/memory and
timeouts, Lambda memory/timeouts/concurrency, and workflow timeout, reviewer
concurrency and Fargate platform selection. The snapshot contains no credential
values, environment dump or secret payloads. Missing or invalid configuration
(including a reviewer concurrency below the 10-reviewer limit, which would
break the one-wave deadline bound) fails the new-run path explicitly; content integrity is verified when retained
and when the stored run input is consumed.

This is **configured deployment provenance**, not a claim that mutable AWS
workflow routing or `LATEST` platform selection has been pinned. Actual launch
and execution observations remain separate evidence. Old runs without a snapshot
are not assigned invented deployment history. No new service or custom resource
is required; the configuration document uses Standard SSM and existing S3.

Step Functions branches on the admission Lambda's returned decision. Admission
writes `runs/<run-id>/preparation.json` for policy skips; preparation writes it
for preparation outcomes. The reporter reads this artifact. Duplicate-head and
no-change skips stay silent and do not open or update a GitHub Check; a capped
head gets the skipped Check described above. Missing/invalid
results and S3 failures fail the workflow and remain visible; they are not
interpreted as successful policy skips.
Full native review history remains in S3/Aurora, independently of admission state.
There is no additional database, always-running listener, or authentication queue.

A failure to authenticate a delivery or start its workflow returns an explicit
HTTP error and safe diagnostics. GitHub does not automatically redeliver failed
webhooks: the operator must resolve the problem and redeliver from GitHub.

### Network and deadlines

Every provider and normalizer receives outbound internet access. Prefer
temporary public networking with no inbound security-group access over an
always-on NAT gateway so the idle system carries no network compute charge.
The trusted finalizer uses the same temporary networking to reach GitHub while
using its private VPC address to reach Aurora.
The trusted preparer uses temporary outbound access to GitHub and S3, then
terminates before any provider task begins.

Each native provider review, extraction, and grouping has its own 30-minute
hard application limit,
enforced by the runner host in this increment. The later graceful-finalization
feature will attempt a provider-specific finalization request at 25 minutes
without changing that hard deadline. AWS task-stop grace is only an
infrastructure backstop and does not implement either application behavior.
The 25-minute request is deferred and must be proven against each provider's
native session behavior.

Preparation, including the hosted fixture's preparation, has a 12-minute
in-process deadline, below its 900-second Step Functions task timeout. The task
clock starts before Fargate provisioning and image pull (about 46 s cold), so
the remaining 3 minutes cover startup and the writes after the deadline. The
stage deadline therefore ends slow work before task cancellation does, and
`stage_deadline_ended_work` records `deadline=stage_deadline` (or
`task_canceled`) with the run ID and failing phase. The whole review workflow
has the 5 h deadline described under the minimal review state machine.

## Trust and Data Boundaries

- Repository content and model output are untrusted inputs.
- GitHub checkout credentials exist only in the trusted preparer and are absent
  from the prepared archive.
- Provider runners receive no GitHub write authority.
- Provider runners and normalizers receive no database credentials or network
  authorization to Aurora.
- Each provider sees only its own subscription credentials.
- Native review output is retained without treating it as trusted structured
  data unless credential detection requires its body to be discarded.
- Normalized output is validated before publication.
- Credential-bearing model output must never be persisted or published, and
  operational logs must not contain credentials. Prepared repository and PR
  inputs can contain sensitive material and are retained as protected inputs.
- Publication is bound to the exact reviewed head commit, remains publishable
  after the pull request advances, and is effectively once for supported
  sequential retries.

The boundary limits authority; it does not make model output trustworthy. It
cannot guarantee that a finding is correct, prevent a reviewer from following
malicious repository instructions, or prevent a finding from quoting sensitive
repository content that the reviewer was allowed to read. Known-secret matching
and format-based secret scanning may provide defense in depth, but they cannot
prove that arbitrary model output contains no sensitive information.

Because reviewers have shell tools and outbound internet access, this boundary
also cannot prevent a compromised reviewer from sending readable repository
content to an external destination. Each reviewer can necessarily use its own
subscription credential. These are explicit residual risks, not guarantees
provided by output scanning.

Keeping GitHub write credentials outside model-influenced execution does prevent
prompt injection from directly turning those credentials into arbitrary GitHub
API access. The publisher further constrains writes to the configured repository
and pull request, reviewed head, supported output types, and
bounded content.

## Selected Normalization Boundary

The selected structure is:

- provider runner container: native review only;
- isolated per-review extraction: one model conversation that selects exact
  source passages and writes one normalized comment per finding, with trusted
  host validation of every source range;
- isolated grouping: model-assisted selection among existing normalized
  comments, with deterministic host rendering that preserves the selected
  comment and its location; and
- trusted finalizer/publisher task: deterministic database ingestion,
  revalidation, and GitHub publication.

Each completed native review is retained before its extraction begins.
Extraction runs in that reviewer's branch without waiting for other reviewers,
which removes the all-reviewers barrier before extraction but not ECS startup
time; total runtime is not guaranteed to be shorter for every run. The workflow
waits for every branch, then runs one grouping and one finalization. Extraction
and grouping artifacts are immutable, so a failure can be diagnosed without
repeating provider reviews or reconstructing their execution environments. A
slow provider delays the combined review, but provider failures do not prevent
successful sibling results from being extracted and grouped.

One task per source adds billed task launches and overlapping use of the shared
Codex credential. That cost is accepted for independent per-review progress,
narrower credential and storage permissions, full raw history, and simpler
provider runners.

## Manual recovery after a usage limit

A development stack synthesized with the `resumeCanaryRepository` context adds
a resume-canary workflow for recovery qualification: the live workflow's
admission, preparation, reporting and finalizer with the credential-free fixture
review, extraction and grouping tasks. Only an operator can start it (the
webhook role cannot), its first state accepts only the configured repository
and non-automatic input. Rejection fails the execution as
`resume_canary_target_rejected` before admission and writes no preparation or
head record; the terminal reporter returns without a Check, because the input
repository may not be the canary repository. Its fixture outcomes fail only
the original attempt, and recoveries start on the original execution's
workflow. It is absent unless a synthesis sets that context;
`scripts/package-release.mjs` sets none.

`check_run.requested_action` with identifier `resume_review` and GitHub's
`check_run.rerequested` both request bounded recovery of the original logical
review. Checks write permission subscribes every MAR App to `check_run`
automatically; new Apps also list it next to `pull_request`. The
signed webhook queues the event to the serialized reporter; it does
not turn either event into a fresh `hosted-start`. An IAM-only authorizer, using
the management image in `authorize-review` mode, checks the numeric sender against
the current installation owner or current-generation administrator grant. It
checks again immediately before starting paid work. The webhook and reporter have
no access to the management OAuth secret. Unauthorized requests leave the Check
unchanged and start no work.

The documented recovery control is **Resume review** on the failed Check, which
identifies one logical run. A generic GitHub **Re-run** click can deliver
`check_suite.rerequested`; MAR ignores `check_suite` events because a suite can
contain multiple logical runs on the same commit. The existing
`check_run.rerequested` handler remains for direct Check run deliveries.

Only current-format, fully reconciled usage-limit failures qualify. Independent
authentication, infrastructure, credential, unknown, invalid-output or missing
outcomes prevent recovery. Retained successful native output, source hashes,
original checkout/diff, model selection and input lineage are verified before
claiming work. The original PR number, commit, base/range, settings and admission
ordinal remain authoritative even when the PR advances or merges. A changed head
is called out in the Check summary. Publication rejection against the pinned
commit is an error, never permission to substitute the current head.

The existing `review-progress` partition stores one conditional generation record
and permanent delivery receipts. Each generation uses a deterministic execution
name and a separate `runs/<root>/recovery/<generation>/execution-input.json`.
That immutable input links the original input checksum, previous generation,
selected native attempts, requester ID, new normalization attempt and deployed
snapshot. The original `execution-input.json` is never rewritten. A duplicate
or concurrent click joins the winning generation; redelivery after it terminates
cannot spend again. A crash between claim and launch retries that same immutable
input. A changed deployment blocks an unstarted old claim explicitly.

Recovery enters the existing hosted state machine after admission/preparation.
Only failed native reviewers run again. Every selected successful native output
is extracted again, including outputs newly obtained by earlier recovery attempts.
Grouping and finalization consume only that generation's extractions. Successful
reviewer evidence may update the original admission checkpoint; its ordinal cannot
regress a newer checkpoint or consume another admission.

Before a recovery starts, Step Functions must have successfully terminated and
all predecessor tasks must be proven stopped. Typed `ecs:runTask.sync` completion
history can prove STOPPED after ECS's transient task records expire. Unresolved
launches require live inspection; desired RUNNING and desired STOPPED inventories
are both checked for tasks still shutting down. Timeout, abort, missing history
or uncertain termination requires operator investigation. Release interruption
continues to use the existing workflow/task inventory and terminal reporter.

All finalizers use the original publication marker and a PostgreSQL transaction
advisory lock. Submitted-review readback and database reconciliation recover a
GitHub acceptance whose response or history write was lost. Pending drafts and
substring copies of the marker are not publication proof. Finalization fails
closed on a conflicting author, commit, or duplicate marker. Check reporting
counts only the publishing App's submitted reviews: another author's copy of
the marker is not this run's publication and does not block reporting, while a
second marker from that App, or one on a different commit, remains ambiguous.
GitHub review creation has no transactional idempotency key: an ambiguous
external acceptance remains a residual risk, not a strict exactly-once guarantee.

Each recovery creates a new **Multi-Agent Review** Check on the original commit.
Attempt zero keeps the root run as its `external_id`; recovery N uses
`<run>/recovery/<N>`. The reporter finds by head, external ID and App before
creating, uses the mutation response to record the latest Check ID in the existing
progress record, and then reads that ID directly for later updates. Only then does it remove the previous Check's actions and link
that historical Check to its successor. The previous conclusion and failure
summary remain intact; failures are never relabeled neutral or successful.
Repeated reporting reconciles interrupted creation/linking by recorded ID or
identity lookup; duplicate identities fail explicitly rather than being guessed.

Delayed reporting for superseded executions retains any join evidence but does
not create or update Checks. Stale clicks/re-runs are recorded and ignored; only
the latest recorded Check can request another paid attempt. Until the successor
Check is recorded, a fresh click on its immediate predecessor can finish or join
that same interrupted claim, but cannot allocate another generation.
The PR remains the Check details URL; Codex capacity failures additionally link
to `/connections/codex`, without exposing account identity in public output.
There is no additional run-list UI. GitHub cannot reopen a completed Check;
separate attempts provide a truthful running badge. A required-check canary must
still verify failed-old → running-new → successful-new mergeability before release;
no rules are weakened and no old failures are neutralized to force it to pass.
Historical PR 31 runs are not migrated or retroactively made eligible.

## GitHub Operational Status

The trusted Check reporter projects Step Functions execution history and
immutable S3 completion manifests onto one `Multi-Agent Review` Check per run.
Branch labels include the frozen reviewer label, model, reasoning and, for
Claude, effective native review intensity. Identical selections additionally
qualify the roster with stable reviewer IDs. Status keys and outcome matching
continue to use those IDs independently of the display text.
It has reserved concurrency one so concurrent updates cannot overwrite newer
Check state. A separate extraction-status Lambda uses the same image to derive
branch results, record caught extraction failures, and probe bounded pre-start
pull retries. It has independent capacity, no GitHub App identity, and no
Check-writing path or permission. Branch results remain isolated by run,
reviewer, provider attempt, and normalization attempt.
Preparation retains the resolved head before cloning when possible; the complete
run manifest remains the canonical review snapshot. A failed early preparation
with no recorded snapshot is labeled explicitly as not having reviewed the
current head. A `resume_canary_target_rejected` execution is not that
preparation failure and produces no Check. The reporter logs
`review_report_canary_target_rejected` and returns status `ignored` without
naming a run, because this rejection is not an admitted review. Successful
duplicate-head suppression produces no additional Check.

The workflow invokes reporting after preparation, after each provider finishes,
after each extraction, after grouping, and after finalization (including caught
failures). Reporting
does not grant GitHub or AWS write access to native agents. Its GitHub token is
single-repository Checks write and Pull requests write (required for reactions
on PRs; Issues write alone does not suffice). The reporting token has no Contents
permission. GitHub does not offer a reaction-only PR permission. Its AWS
permissions read the live workflow's execution history, completion metadata, and
App private key. To derive each branch's extraction status from verified
artifacts, it also reads provider manifests, native output, and extraction
artifacts, and it can create only an extraction `launch-evidence` object and
failed extraction manifest for a caught extraction task failure. For authorized
recovery it can also retain deployment snapshots and immutable recovery inputs;
it cannot write native outputs or successful extraction/grouping artifacts. Its `s3:ListBucket` is conditioned to exactly the keys
it reads, so it can prove an object absent without enumerating other keys. Fidelity warnings are shown as nonblocking run
diagnostics without changing the review outcome.

Reporting and resume coordination share Lambda reserved concurrency one.
Finalizers additionally hold a per-root PostgreSQL transaction advisory lock
through marker reconciliation, publication, and history persistence.
Each invocation reloads canonical state and finds the Check by App identity, head,
and attempt external ID before creating or updating it. This also recovers a Check whose create
response was lost. Provider reviews remain concurrent. No second status database,
continuously running service, or provider authentication lock is introduced.

A terminal Step Functions EventBridge rule additionally reports execution timeout
and operator abort, when ordinary workflow steps may not run. This is event-driven,
not an idle polling service. Event delivery and GitHub availability are not an
absolute guarantee: bounded retries and explicit CloudWatch errors expose reporting
problems, but cannot guarantee an always-current GitHub display during outages.
The underlying review continues when status reporting fails.

The persistent 👀 reaction acknowledges that the PR was picked up. Only the Check
describes current progress. Completed Checks distinguish full success, partial or
failed execution, authentication/usage-limit action required, timeout, and abort.
They do not infer code approval or change repository merge policy. Raw model text
and error response bodies are never copied into operational status.

## Management authentication

The management slice is a separate Go Lambda Function URL serving embedded HTML,
with two reserved concurrency slots. It remains reachable while review connection
parameters are unset, but is locked until an AWS-authorized installer completes
the GitHub App Manifest flow and configures OAuth credentials and the initial owner. The management
Lambda can read its OAuth/deployment parameters and access its DynamoDB auth
table, except the `review-progress` partition, which an explicit IAM deny
excludes. It can start and describe the dedicated provider connection workflows,
read/delete their UI-specific handoff parameters, and write authorization responses
for Claude and Antigravity. It reads the GitHub App private key to verify current
installation permissions and discover repositories using a metadata-only token.
It cannot read provider credentials, pass IAM roles, or start review tasks.

OAuth uses browser-bound, single-use state and PKCE S256. Opaque HttpOnly/Secure
SameSite=Lax session cookies identify hashed DynamoDB records with an eight-hour
expiry; application checks, not delayed TTL cleanup, enforce expiry. Exact-origin
and session-CSRF checks protect mutations. Unauthenticated login starts are
bounded per client address from the Function URL source IP; a browser that still
has a valid pending flow reuses it instead of creating another. Every authorized
request reads current configuration and a strongly consistent grant. Recovery generations isolate old
grants; grant generations prevent removed/re-added users from reviving sessions.
GitHub user access/refresh tokens are not retained after identity verification.

Normal `mar install` or resumable `mar github connect` creates the review App
through GitHub's official Manifest flow. The existing management Function URL
hosts an unguessable, expiring setup route and one-time conversion callback. It
can read the scoped request/completion markers and temporary credential result,
and write the result and completion marker. Reading the saved result lets setup
and callback retries recover without exchanging GitHub's one-time code again. The
AWS-authorized CLI copies the PEM, OAuth client secret, and webhook secret directly
to SSM SecureString, validates the App and installation, and updates only the two
CloudFormation GitHub ID parameters while preserving every other parameter.

The AWS-only `mar access configure` command recovers management sign-in only; it
does not connect or adopt an App for reviews, and MAR has no adopt command
(see [GitHub connection recovery](installation.md#github-connection-recovery)).
`--replace` resets all access to a new owner/configuration
generation. The current origin comes from a separate deployed
SSM output to avoid a Function URL dependency cycle and stale secret copies.
Additional administrators are added through username lookup and confirmation.
All admitted users have management permissions; teams and automatic organization
membership/departure enforcement are not implemented. See the
[installation guide](installation.md#management-sign-in-and-access) for setup and limits.

Management responses separate client outcomes from dependency failures:

| Outcome | Status |
| --- | --- |
| Stale provider connection response | 409 |
| Stale or no-longer-offered connection start or retry | 303 redirect to the connection page |
| Invalid or expired authorization response, including a code pasted for a device-approval provider | 400 |
| Access lookup for an unknown user, invalid username, or non-user account | 400 |
| Sign-in callback where GitHub rejects the OAuth code or the account is not a user | 400 |
| Sign-in rejected for this installation's OAuth configuration (`incorrect_client_credentials`, `redirect_uri_mismatch`, `application_suspended`) | 400 |
| Any other GitHub 4xx during sign-in (`github_sign_in_rejected`) | 502 |
| Any failed GitHub API call (any error status, invalid response, or transport failure), including settings repository-access checks | 502 |
| Other dependency and readiness failures (AWS, incomplete repository list, invalid repository metadata, empty token, suspended installation, invalid App key) | 503 |

The Lambda writes JSON records whose message is a stable event name.
Dependency failures log ERROR `management_operation_failed`; client and
security outcomes (for example CSRF mismatch, a stale response, sign-in
required, an unknown page, or a rejected settings revision) log WARN
`management_request_rejected`. An OAuth configuration rejection stays 400 but
logs ERROR `management_operation_failed` with reason
`oauth_configuration_rejected`, because every sign-in fails until an operator
repairs it. A start that changes nothing logs INFO `connection_start_noop`
with `provider`, `attempt_id`, and reason `attempt_stale`, `start_not_offered`,
`start_race_lost` (a concurrent submit recorded its own attempt first), or
`execution_already_exists`; a repeated response logs INFO
`connection_respond_noop` with reason `response_already_submitted`. A settings
save that the document's own validation refuses is a 400 with WARN
`management_request_rejected` and reason `settings_invalid`,
`too_many_reviewers` (with `max_enabled_reviewers`), or `settings_too_large`.
The page shows the specific validation message and keeps the submitted rows;
the log's `detail` is the fixed sentinel, because a validation message can
quote submitted values. A roster refusal names the scope over the limit (the
installation defaults, or the repository by name and ID), the count, and the
limit. When that scope is not the one being saved (for example a repository
saved before the limit existed), the page
says to fix that scope first instead of "Check the values below". For
`settings_too_large` the page asks the administrator to remove unused
repository overrides to stay under the 350 KiB limit. The reviewer summary
shows "N of 10 enabled". A branding path logs
WARN `brand_request_rejected` (`method_not_allowed`, 405) or ERROR
`brand_asset_unavailable` (`asset_read_failed` or `asset_marker_missing`, 500).

A GitHub readiness failure (workspace, repository list, or repository access
check) is logged at the level of its state, with `readiness_reason` set to the
readiness check's category: INFO `management_readiness_not_ready` while GitHub
is not yet connected (`setup_incomplete`); WARN `management_readiness_not_ready`
when the GitHub owner must change the installation (`installation_unavailable`,
`installation_scope_invalid`, `installation_permissions`,
`installation_permissions_extra`), the repository list
changed while being read (`repository_list_changed`), or MAR is waiting on an
external service (`github_unavailable`, `github_rate_limited`, or
`credentials_unreadable` because Parameter Store throttled, failed with a 5xx,
timed out, or could not be resolved); and ERROR `management_operation_failed`
for a broken state that needs operator action (missing, invalid, or denied App
credentials, or a rejected or invalid GitHub request). A verified installation
whose repository list is not usable logs WARN `management_readiness_not_ready`
with `repositories_listed`, `repositories_total`, and `readiness_reason`
`no_repositories` (no repository chosen), `list_incomplete` (the check ran out
of time; reload), or `list_truncated` (more than 1,000 repositories; only the
first 1,000 are listed). An action on a repository missing from a truncated
list is refused with 503 and WARN reason `repository_list_truncated`, and asks
the owner to limit the App to fewer repositories; one missing from a list that
timed out logs ERROR `repository_list_incomplete` and asks for a retry. Until
`mar github connect` completes, every page except the `/github/` setup pages
returns 503 "locked" and logs INFO
`management_setup_incomplete` (reason `config_missing`). The page shows the state's MAR-authored message followed by its
unblocking step, for example running `mar github connect`, unsuspending or
reinstalling the App, choosing repository access or approving pending
permissions in the App's installation settings (with a link to them), reloading
the page, or retrying shortly. It never shows GitHub or SDK text. Records carry `reason`,
`response_status`, and a MAR-authored `detail` when one exists (a rejected
settings submission logs only its reason, because validation text can quote
submitted values), plus the available correlation (`request_id`,
`lambda_request_id`, actor, subject, repository, provider, `action`,
`attempt_id`) and allowlisted AWS or GitHub metadata (`error_code`,
`service_request_id`, `http_status`, `transport`, `github_operation`,
`github_status`, `github_request_id`, `github_error`). Normal lifecycle events log INFO, for
example `management_access_granted`, `management_access_removed`,
`management_access_remove_noop`, `management_sign_in_succeeded`,
`review_settings_saved`, `connection_started`, and
`connection_response_submitted`. Startup failures log
`management_startup_failed`.

### Native provider connections

Each authenticated connection page wraps its provider's authentication task in
a dedicated Standard Step Functions execution, limited to twenty minutes including
Fargate startup; native login retains its fifteen-minute deadline. Each role can
run only its own auth task, with scoped ECS-sync EventBridge/stop/describe permissions.
There are no automatic model-task retries. A non-expiring DynamoDB attempt pointer
is claimed before starting AWS execution; conditional replacement and frozen
execution input/name make duplicate clicks and uncertain starts resumable.

The page reads a validated, non-consuming checkpoint from encrypted SSM. It renders
only a provider-validated approval URL and code to admitted users, with
no-store headers and no external referrers. Device codes are not copied into
DynamoDB or application logs. Native exit performs bounded checkpoint cleanup;
the page also cleans terminal attempts. Abrupt task termination may leave a
checkpoint until the page is reopened or retried. New attempts show Connected
after an attempt-bound receipt confirms native success and durable credential
storage, even while task cleanup continues. Older attempts without a receipt
fall back to successful execution completion. Neither is a credential-health
probe. Missing execution history is
explicitly unknown. Timeout/cancellation retry waits for the native deadline to
elapse before allowing another writer; CLI/browser simultaneous login is unsupported.

Codex and Grok use native device approval. Claude and Antigravity accept a one-time
authorization code through a CSRF-protected POST bound to the provider and current
attempt; the page pauses refresh while typing and resumes after submission.
Claude runs native `setup-token` in a private PTY without existing credentials or EFS.
Only its task can write the resulting token to the canonical Claude SSM parameter;
the token never enters management, the checkpoint, or logs. Native exit and successful
SSM storage are required before login succeeds; the interactive success screen
is explicitly terminated once its complete token has been captured.

The workspace combines last native sign-in outcomes with current GitHub installation,
permission, suspension, and repository checks. It reports setup completion, not ongoing
provider credential health. Its first-review guidance points to authorized repositories
and the existing GitHub Check; no new review-history store or review trigger is introduced.

### Authentication timing telemetry

Authentication remains on-demand. Two EventBridge rules send allowlisted task and
workflow lifecycle metadata directly to the `AuthTimingLogs` CloudWatch log group
(14-day retention); no telemetry worker or polling service is introduced. Task
events are restricted to this cluster's four current authentication task definitions,
at RUNNING and STOPPED. Workflow events are restricted to the four connection
state machines. Raw ECS/Step Functions events are never logged: they can contain
command overrides, handoff parameters, inputs, and outputs. Only identifiers,
status, timestamps, task sizing, availability zone, platform version, image digest,
and the fixed ECS stop-code classification are retained. Native output, stop-reason
text, approval URLs/codes, credentials, and handoff IDs are excluded.

The connection execution ARN ends with the attempt ID used by application
`provider_auth_progress` logs. The application log stream ends with the ECS task ID,
which joins to `task_arn` in the timing log. Step Functions execution history also
links the workflow to its submitted task. This allows investigation after the
short-lived ECS task record is no longer available. Provider task logs retain
14 days; management submission logs retain seven days. Capture evidence within
those windows rather than assuming this is permanent analytics storage.

Use the source timestamps, not CloudWatch ingestion time:

| Measurement | Boundaries |
| --- | --- |
| Workflow scheduling | Workflow `started_at` to ECS `created_at` |
| Pre-image startup (provisioning and prerequisites) | ECS `created_at` to `pull_started_at` |
| Image loading | ECS `pull_started_at` to `pull_stopped_at` |
| Total prompt startup | Workflow `started_at` to application `approval_ready` |
| Native initialization | Application `task_entered` to `approval_ready` |
| Submitted-code handoff | Management `response_stored` to task `response_received` |
| Credential completion | Task `response_received` to `connection_confirmed` |
| Cleanup | `connection_confirmed` to `task_finished`, then ECS/workflow stop |

Each timing log message is one JSON object whose `event` is `AuthTaskTiming` or
`AuthWorkflowTiming`, followed by those allowlisted fields; every value is a string and
an absent field is `""`. Workflow start/stop values and application
`time_unix_ms` are epoch milliseconds; ECS times are ISO timestamps. Application `elapsed_ms` is local to the process's
handoff initialization, so use absolute timestamps to compare processes. Missing
fields are unknown, not zero. Source timestamps can overlap and event delivery can
be delayed, duplicated, or missing; deduplicate by task/status or execution/status
and do not sum overlapping phases. A missing terminal event does not prove success.
For device-approval providers (Codex/Grok), the browser approval occurs outside MAR:
approval-ready to native completion includes human wait and provider polling, which
cannot be separated precisely with current telemetry. Claude/Antigravity code
submission has the explicit handoff boundaries above. No browser-render timing or
latency target is claimed.

## Deliberately Deferred

The following choices are not part of the current architecture agreement:

- archive size limits and initial submodule and Git LFS behavior;
- configurable trigger policies and debounce behavior;
- immediate native-login cancellation;
- agent responses to human discussion in review threads;
- queryable findings, analytics, and retrospective processing;
- general model-stage retries and advanced checkpoint recovery beyond the bounded
  Antigravity same-conversation interruption continuation;
- automated S3/database reconciliation;
- destructive migration/uninstallation workflows and public/package-manager distribution; and
- GitHub presentation beyond the initial Milestone 1 review format.

The failed implementation may provide evidence for these decisions, but it is
not a source of truth for this repository.

## First Implementation Milestone

The repository currently delivers trusted GitHub pull-request preparation, S3
artifact handoff, five isolated provider adapters (Muse is opt-in), per-reviewer Codex
extraction, one run-scoped Codex grouping, one trusted finalization, local Compose PostgreSQL, one GitHub
review, the TypeScript CDK definition of the MultiAgentReviewer stack, and a
deterministic hosted fixture. `review-pr` prepares one exact credential-free
snapshot, stores it immutably in a development S3 bucket, runs selected
provider containers against independently verified copies of that input,
extracts each successful review as soon as it ends, waits for every branch,
groups once into one host-rendered review, records the run in PostgreSQL, and
publishes at most one GitHub review. `reviewer cloud-stage` exposes the same
prepare, review, extract, normalize (grouping), finalize, and auth contracts as
explicit Docker
entrypoints, plus `fixture-prepare` for the hosted fixture. `hosted-fixture`
starts the credential-free fixture state machine: four parallel trusted review
and deterministic extraction branches, one deterministic grouping and finalize, synthetic GitHub identity, and
no provider secrets. `hosted-auth` logs a provider in through its native CLI
and `hosted-start` starts the live review machine with no fixture product
outcomes. Local `demo-native` and `review-pr` project the same credential-only
input and do not copy developer homes into the native process. The
fixture-based `demo-native` command remains as a cheap native-only diagnostic.

When complete, the first milestone targets the entire local product loop with
all four providers plus hosted live authentication: a CLI-triggered real GitHub
pull request is prepared once, reviewed independently by every provider through
the shared review boundary, extracted per review, grouped once, validated,
published as at most
one combined GitHub review, and recorded in PostgreSQL/Aurora while all
complete artifacts remain in S3. Compute scales to zero. Detailed delivery
plans and completion checklists are kept as ephemeral working artifacts under
`.agent-layer/tmp/`, not as repository documentation.

### Muse native review and connection

Muse is opt-in: existing instance lists and four-provider historical settings
remain valid. Its headless `exec` command receives the same pinned commit-range
review instruction as the other generic native adapters; the pinned CLI has no
dedicated review command or bundled review skill. Model and reasoning choices
are captured from Agent Layer's dispatch catalog.

Its private native configuration directory contains a link from `auth.json` to
the shared provider credential store. The pinned file backend follows that link
for writes. Session data remains private to the invocation; browser reconnect
uses a separate credential candidate and publishes only after native login
succeeds and MAR validates the saved OAuth credential shape. Native login
exchanges browser approval for OAuth tokens and mints a key for that account;
connection success does not verify Model API access. Independently supplied
API-key credentials are rejected. Login metadata supplies the connected email
when available; the first real review checks current model access.

The raw checksum-pinned binary bypasses the updating shell launcher. Production
runs have no auth/mint/model endpoint override; qualification uses explicit
loopback overrides with synthetic credentials. The provider's own judgment and
review prose are preserved.
