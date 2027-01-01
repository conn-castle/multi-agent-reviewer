# Architecture

MAR reviews GitHub pull requests through independent native subscription agents
and publishes one consolidated review. The deployed application, repository access,
provider credentials, review artifacts, and history live in the customer's AWS
account. AI providers receive the material their agents process. Account
onboarding, licensing, Stripe billing, and public documentation live at
[multiagentreviewer.com](https://multiagentreviewer.com) (`/docs`, `/terms`,
`/privacy`); see [licensing API](licensing-api.md) for the exact licensing status
contract.

## System overview

```mermaid
flowchart LR
    G[GitHub webhook or operator start] --> P[Prepare]
    P --> S[Immutable PR snapshot in S3]
    S --> R[Review in parallel]
    R --> E[Normalize each successful review]
    E --> N[Consolidate]
    N --> F[Publish]
    F --> H[Aurora history]
    F --> V[One GitHub review]
    P & R & E & N & F --> C[GitHub progress Check]
```

Go implements the application, container stages, installer, and management API.
TypeScript CDK defines the infrastructure and Standard Step Functions workflow.
Native reviewers run in separate one-shot Fargate tasks. Each successful branch
starts normalization immediately; consolidation waits for every branch to finish.
Repeated configurations of one provider are separate reviewer instances, not
additional provider types.

Publish writes `publish/<generation>-<redrive>/result.json` under the run prefix.
Step Functions records Normalize, Consolidate, and Publish task names as
`Extract`, `Normalize`, and `Finalize`, respectively.

| Component           | Responsibility                                                                           | Source                                                                              |
| ------------------- | ---------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------- |
| Prepare             | Authorize/admit the run, freeze settings and commits, sanitize checkout, commit snapshot | [prepare](../internal/prepare/), [cloudstage](../internal/cloudstage/)              |
| Review              | Run one native reviewer and retain its terminal text and execution evidence              | [reviewer](../internal/reviewer/)                                                   |
| Normalize           | Turn one successful native review into source-linked comments                            | [findings](../internal/findings/), [stage](../internal/stage/)                    |
| Consolidate         | Select one existing comment per duplicate group without rewriting it                     | [findings](../internal/findings/)                                                 |
| Publish             | Revalidate evidence, record history, reconcile and publish                               | [publish](../internal/publish/), [postgres](../internal/postgres/)                |
| Status and recovery | Report execution health; admit eligible usage-limit recovery                             | [infrastructure](../infrastructure/lib/stack.ts) (`network.ts`, `storage.ts`, `tasks.ts`, `workflow.ts`, `management.ts`), [recovery](../internal/recovery/) |
| Management          | GitHub sign-in, access grants, provider connections, effective review settings           | [management](../internal/management/)                                               |

## Lambda functions

Every MAR Lambda function is Go code on the `provided.al2023` x86-64 runtime,
outside any VPC, deployed as a ZIP package that Lambda copies into its own
storage. No function runs a container image, so none can fail its first request
after weeks without use while AWS prepares an image again.

| Package               | Functions                                                                                                     |
| --------------------- | ------------------------------------------------------------------------------------------------------------- |
| `management.zip`      | Dashboard, sign-in and catalog controls, review authorization, history reader, and the four update functions  |
| `webhook.zip`         | GitHub App webhook                                                                                            |
| `review-status.zip`   | Status and Check reporting, admission, normalization bookkeeping, launch reconciliation, completion and stops |
| `review-recorder.zip` | ECS stop and execution-end records                                                                            |

The release worker carries the packages and stores them in the `MarAssets`
bucket as `lambda-code/<sha256>/<name>.zip`; only CloudFormation reads them.
`release.json` pins each package's SHA-256 and size. Review tasks run the six
container images.

## Review inputs and native behavior

Hosted preparation runs `cloud-stage prepare` in the trusted image on Fargate.
A replay verifies the immutable snapshot instead of preparing again, and every
relaunch keeps the original stage budget and identity.

Admission writes `runs/<run_id>/admission.json` with the resolved head, policy
decision, and checkpoint. Prepare pins the repository, pull request, commits,
review range, and reviewer and stage selections. It writes
`snapshots/<run_id>/<sha256>.tar.gz` before committing
`runs/<run_id>/prepare/result.json.gz`. The gzip result contains the original run
manifest bytes, the unified diff, and Prepare timings. The manifest pins the
snapshot and diff by size and SHA-256. Review workers verify the snapshot before
materializing an independent checkout. The native review range can be
incremental, and placement is checked against the full PR diff. Prepare rejects
Git submodules. Large repositories are subject to task resource limits.

Prepare keeps Git LFS pointers as committed and never downloads LFS objects.
The manifest lists changed paths with a pointer on either side of the review
range in `changed_lfs_paths`, quoted so that names that are not UTF-8 stay
distinct. Incremental reviews use the shared checkpoint.
The review and Check name those assets and explain that only the pointers were
available, even when there are no findings. The manifest counts paths beyond
one review body's capacity in `changed_lfs_omitted`. A shortened list shows
the omitted count and links to the pinned comparison.

Native reviewers receive the checkout and exact target range. MAR does not
inject PR descriptions, previous findings, discussion history, a review rubric,
or a native findings schema. Repository-owned instruction files remain source
material; whether a native mode reads them is provider-owned behavior.

| Provider    | Native review entrypoint                                                       |
| ----------- | ------------------------------------------------------------------------------ |
| Codex       | `codex exec review --base BASE`                                                |
| Claude      | `/review INTENSITY BASE...HEAD` through the native print harness               |
| Antigravity | Native harness with `Review the pull request changes in git diff BASE...HEAD.` |
| Grok        | Native harness with the same minimal range request                             |
| Muse        | `muse exec` with the same minimal range request; opt-in                        |

Model, reasoning, review-intensity, and supported fast selections come from saved
settings and the native adapter. Transport, permission, isolation, and diagnostic
flags do not replace the vendor's review behavior. Native adapters invoke their
CLIs directly. **Normalize and Consolidate use bundled Agent Layer** to dispatch their
selected agents, continue corrections in the same session, and prove termination.

The selected terminal native review body is preserved exactly. Tool output,
progress, diagnostic logs, resource counters, and available native session traces
are separate execution evidence. A transport's successful exit is not itself a
valid review. See the [instruction inventory](agent-instructions.md) and
[evidence contract](review-evidence.md).

## Normalize, Consolidate, and Publish

Each stage dispatches through the same Agent Layer adapter and validated local
tools. Hosted routing uses that agent's existing provider image and credentials;
no task receives all providers' credentials. Independent stage selections are
frozen in the admitted run snapshot. Each settings block stores its complete
current selection; a repository either inherits it or supplies a complete block. Compact
workflow envelopes carry agent-only scheduling hints derived from the immutable
settings; hydration and stage execution verify them against the canonical data.

The expanded deployment provenance remains one SSM parameter, using the
Advanced tier's 8 KiB capacity. Configured task identities and resources are
retained for every supported stage agent.

Normalize operates on the original native Markdown and the local finding
tool; it does not receive the reviewed checkout. The tool stores exact source
byte ranges, validates quoted native code, and revalidates comments. Corrections
preserve accepted entries and stay in the same session. A successful review
whose Normalize step fails blocks Consolidate and publication.

Consolidate receives verified findings, original source text, and candidate comments.
The agent submits each group and advisory warning through `reviewer groups`
(`add`, `warn`, `remove`, `unwarn`, `list`, `finish`). The tool validates known
IDs, unique membership and representative selection before saving accepted
state. `finish` checks complete coverage; any later edit clears completion.
The host revalidates the completed, input-hash-bound `group-submissions.v1`
document and converts it to the unchanged `duplicate-selection.v2` rendering
contract. It selects an existing comment without writing replacement comments.
Trusted code renders the summary, attribution, and placement notes. Findings on verified diff lines are inline; others are
general with an explicit placement explanation. Fidelity warnings are retained
as nonblocking diagnostics. Byte/code checks do not prove the semantic accuracy
of model-written prose or the correctness of findings.

For MAR-controlled normalization and consolidation, final agent chat is retained only
as diagnostic evidence: application results and completion come from validated
tool state. Vendor-native raw reviewer prose is the intentional exception.
Native completion and process shutdown still must succeed independently of tool
completion. Consolidation snapshots contain group documents and use the
`group-artifact` execution-evidence stream.

Validation currently limits native bodies to 1 MiB, diffs to 8 MiB, publication
bodies to 65,535 bytes, and inline comments to 100. Oversized output fails
explicitly; MAR does not truncate it or post continuation reviews.

Publish verifies the immutable artifacts again and holds a transactional
publication lock while reconciling GitHub and recording history. A hidden run
marker identifies the intended publication. A Publish retry uses the same
request and reuses a verified publication. Ambiguous or failed readback is an
error, not proof of success. This is an effectively-once workflow across GitHub
and the database, not a distributed exactly-once transaction.

At orderly exit the hosted task conditionally saves one result per Resume
generation and Step Functions redrive. It contains the outcome, phase and
request timings, ECS startup and resource measurements when available, and
the publication and history identities the task already holds. A storage
failure is logged while the publication and history outcome is preserved.

MAR submits a `COMMENT` review against the pinned reviewed head. Admitted work
continues if the PR changes, merges, or closes; rejection by GitHub is reported
explicitly. It does not create approval or change-request verdicts.

## State and artifacts

| Store                  | Canonical responsibility                                                               |
| ---------------------- | -------------------------------------------------------------------------------------- |
| S3                     | Immutable input, native output/evidence, normalization, consolidation and completion manifests |
| Step Functions / ECS   | Live workflow/task state and termination evidence                                      |
| DynamoDB               | Automatic admission, reviewed-commit checkpoint, allowance and management state        |
| Aurora PostgreSQL      | Terminal run/attempt history and publication index                                     |
| EFS / SSM SecureString | Required native credentials and GitHub/management secrets                              |

Review records are under `runs/<run_id>/`; checkout snapshots have their own
top-level prefix. Downstream attempts keep separate identities and verify their
pinned inputs. Prepare embeds the manifest and diff in `prepare/result.json.gz`.

Review commits
`review/<provider>/<reviewer>/<attempt>/result.json.gz` once per attempt, binding the
manifest, exact native text, measured work, and the capture inventory and final
part. Full 4 MiB capture parts appear under `output/` alongside the result and
survive a task kill. Review's INFO heartbeat carries the last sampled task
state. Normalize, Consolidate, and Resume use verified native bytes from the
result. Normalize commits
`normalize/<reviewer>/<attempt>/result.json.gz`, and Consolidate commits
`consolidate/<attempt>/result.json.gz`. Each binds the instruction, call log,
validated findings or review, capture and measurements. Consolidate also retains
the output schema and warnings. Full capture parts use the same `output/`
layout as Review. See [Review evidence](review-evidence.md) for the capture
and verification contracts and [schemas](../schemas/) for the record formats.

## Triggers, settings, and dashboard

Signed GitHub App webhooks retain a durable intent for supported open-PR
actions, including drafts. For a standalone `/mar review` comment on an open
PR, `ReviewAuthorizer` checks the sender before the webhook saves a manual
intent. A permanent receipt keyed by comment prevents duplicate reviews on
redelivery. The reporter saves the same kind of intent, with a receipt keyed by
Check, for an authorized **Run review** or **Re-run** on a skipped review-limit
Check, and for **Re-run** on a failed Check whose execution and evidence prove
it can never be resumed. Lifecycle replay resolves the latest eligible request,
current authorization, and current settings.
Workflow admission resolves the current head, and preparation validates and
preserves the admitted commits. Automatic admission claims deduplicate heads.
No-change updates start no
agents, consume no allowance, and create no Check. The default allowance is an
initial review plus two follow-ups. Capped review status is distinct from a
failed run. Operator starts and eligible recovery are separate admission paths.

One successful verified native reviewer advances the shared PR commit-coverage
checkpoint. Failed or newly added reviewers do not independently catch up on
older changes. Coverage is not proof that normalization or publication succeeded.
Settings are frozen per admitted run; saving them does not start a review.

The customer-owned GitHub App supplies repository access and dashboard sign-in.
Access is by explicit stable GitHub user-ID grants; all added users are
administrators. Organization membership is not an implicit grant or revocation.
Installation defaults and whole-block repository overrides determine effective
settings. The reviewer list, Normalize selection, Consolidate selection, and
follow-up limit inherit or override independently. A customized block retains
all its values when installation defaults change. At most ten reviewer instances
may be enabled. Normalize and
Consolidate each select an agent, model, and reasoning effort independently of
the reviewer roster. Their selected agents need credentials even when those
agents are disabled as reviewers.

Connection receipts record saved native login success and available identity
metadata, not current entitlement or remaining allowance. Codex, Grok, and Muse
use device approval; Claude and Antigravity accept a provider authorization code.
Browser Claude login runs native `setup-token` inside the provider auth task.
The dashboard and Check provide actionable failures. See
[installation](installation.md) for user tasks.

## Failure, retry, and cancellation

Provider failures are committed outcomes and do not stop successful siblings.
All-native-failure runs skip consolidation. An uncommitted/unreconciled branch is an
infrastructure failure, not a fabricated provider result. Diagnostic storage
loss can coexist with an otherwise committed result and is reported explicitly.

Preparation, native review and normalization may relaunch after trusted
evidence proves the task failed **before its work started**, under bounded
retry rules. They do
not automatically replay an executed model. Normalize and Consolidate corrections use
the same session. Antigravity's supported continuation resumes the exact native
session; its stall detector and cleanup rules are documented in
[diagnostics](review-evidence.md).

Stage deadlines are bounded: Prepare 12 minutes, Review, Normalize, and
Consolidate 30 minutes each, Publish 2 minutes, and native login 15 minutes.
Hosted task limits include additional startup/cleanup time. The entire hosted
review execution has a one-hour elapsed wall-clock ceiling shared by parallel
branches. It may cut off later stages even when their individual maxima have
not elapsed. Step Functions uses the existing ECS `.sync` cancellation path;
the terminal execution reporter projects a timeout to the GitHub Check.
Redrive resets AWS timeout counters, so every workflow Lambda and trusted ECS
host also receives an absolute deadline derived from `Execution.StartTime +
3600s`, independently of `RedriveTime` and caller input. The host rejects
expired work before stage effects; Lambda stage budgets remain capped by that
original deadline. Clock differences never extend these bounds: handlers choose
the earlier captured deadline or local maximum instead of rejecting future
orchestration timestamps. Original execution deadlines allow at most five seconds
of forward clock skew beyond the local one-hour maximum for validation only;
larger values fail explicitly. This allowance never extends the original absolute
deadline or the local one-hour cap. Trusted preparation applies the same validation
allowance to execution and stage starts; its five-second exit reserve keeps slight
forward skew conservative. Retries retain the original captured starts and never
reset the 900-second stage or original-hour envelopes. Existing bounded result, evidence and telemetry tails can
finish after cancellation, as can asynchronous terminal Check reporting. Caught
`ExecutionDeadline.timed_out` failures remain timeouts even if redrive control
flow ends as FAILED or SUCCEEDED. ECS `States.TaskFailed` events at or after
the original hour also remain timeouts, using AWS history timestamps. Other
task/service errors retain their own classification. An independent dependency
timeout is not reclassified when later cleanup outlives the work context:
original-hour attribution requires its cancellation cause at the failed
operation boundary. Earlier stage, invocation and local safety caps do not
establish exhaustion of AWS's original hour.
Verified publication still takes precedence.
Lambda invocation retries separate explicit pre-start capacity rejection from
ambiguous service errors: throttles use bounded exponential backoff with full
jitter (up to 12 retries, ten-second maximum delay), while other service errors
retain two retries and 1/2-second maximum delays. Short task timeouts retain the original stage budget and its 5–10 second
response allowance, capped by the execution hour; no retry renews the work budget.
Application failures and timeouts are not replayed. Status writes instead use
SQS FIFO queues (`statusqueue.MessageGroupID`) scoped per run or execution
(`mar-status/run/<id>` or `mar-status/exec/<sha256>`), falling back to the
legacy `"review-status"` group when identifiers are absent, with durable
per-delivery claims and receipts. SFN waits for its raw typed result outside
Lambda, up to 20 minutes within the original hour; queue work gets 70 seconds
from dequeue with receipt/callback headroom. Expired callbacks are discarded
before any mutation; uncertain claimed writes are never automatically repeated.
Resume's durable controller retains its own reentry authority before the
reporting claim. No default function has a positive concurrency reservation
(unless deployed with opt-in `-c functionUrlConcurrencyCap=<N>`). See
[review evidence](review-evidence.md) for private reporting evidence and failure
correlation. Reporting
retries safe GET/PATCH operations after timeouts, connection failures and server
errors, as does all GitHub App token minting (a repeated mint can leave an unused
token, which expires within an hour), while Check/reaction POSTs
remain single attempts with existing external-ID reconciliation on later reports. Native
process groups receive termination and then hard kill if needed; Normalize and Consolidate
cancels dispatch and requires durable termination proof. An uncatchable kill can leave incomplete evidence; missing completion evidence
never establishes success. A valid completion committed before the kill can
still establish the recorded result.

Eligible usage-limit recovery preserves the original input/settings and successful
native reviews, reruns only failed native reviewers, and reruns Normalize in a
new generation. It requires verified predecessor evidence and stopped work;
missing termination proof prevents a successor. Each recovery attempt has its
own truthful GitHub Check. See [Resume review](installation.md#recover-an-eligible-usage-limit-failure).

Browser updates run six steps from the owner's update page in the lifecycle
stack: check `/api/releases/latest` (or daily metadata / dashboard loads) and
select the oldest non-withdrawn stepping-stone release newer than installed,
prepare the release's images while reviews run, pause admission and let active
work finish without force-stopping it, back up review history and settings with
AWS Backup, apply CloudFormation change sets to the assets, application and
lifecycle stacks (refusing any that remove or replace a data store), run any
forward-only backward-compatible database schema migration (`LifecycleSQL`) and
check the result, then reopen admission and replay held requests on demand
(`KickReplay`, backed up by daily `ReplaySchedule`). See
[updates](browser-upgrades.md).

## Trust and credentials

Repository and model content are untrusted. The trusted parent owns AWS handoff.
Hosted stage native children use UID 65532 (`NativeUID`), closed credential
environments, private homes, and independent inputs. Native reviewers do not
inherit GitHub, database, or AWS credential environment variables, sibling
sessions, or metered API keys. Normalizers receive source/findings and do not
receive the repository checkout. Hosted preparation and the trusted ECS Publish
task mint scoped GitHub installation tokens in trusted code.

Hosted task IAM roles are reusable and authorize matching artifact prefixes
across runs. They **do not implement request-specific object capabilities**.
Fargate also exposes its task credential endpoint, and native agents have
outbound networking. UID/environment separation is not a guarantee that a
hostile native process cannot reach task authority or exfiltrate readable input.
Stronger per-run authority is an existing code gap, not a current security claim.

Only required provider credentials are shared across reviews, never native
sessions, memory, history, or caches. Claude's subscription token is in SSM;
other native credentials use private provider EFS access points. Native tools
own refresh. MAR saves [private credential changes](container-stages.md) only
while the shared file matches the original copy. Shared credential files do not
prove concurrent remote refresh is race-free.
Dashboard disconnect removes the active credential set immediately; it does not
wait for reviews to finish or revoke the provider's remote session. Hosted EFS
invocations pin a real credential generation so older native refreshes cannot
replace a reconnected account. Native logins write a private candidate. Each
successful EFS sign-in, including one for the same account, publishes it into a
new generation and then makes that generation current. A failed login, or one
overtaken by a disconnect or another sign-in, changes nothing, so it cannot
clear or replace the saved account. Disconnect therefore remains
available after a failed or expired sign-in once its native task has stopped.
Login publication, private refreshes, and removal share a short file lock.
A durable connection-operation receipt confirms removal. Each sign-in and
disconnect also removes supported credential files from every retired generation.
Reviews still using a retired generation can fail because their sign-in is
missing; rerun them. If removal fails after a sign-in, MAR logs
`retired_credentials_sweep_failed`, keeps the new account connected, and retries
at the next sign-in or disconnect. A hosted task
releases its retired generation once its native processes have exited; until
then a still-running native process may write a refreshed token there.
Claude removal deletes its SSM setup token; running tasks may already hold it.
Credentials are screened from retained output, and publication has its own
fail-closed credential check. Scanning is not a general secret-discovery guarantee.

## Runtime, installation, and retention

The deployment uses one-shot Fargate, scale-to-zero Lambda, Standard Step
Functions, and one Aurora Serverless v2 writer. There is no ECS service, NAT
gateway, or load balancer. The trusted Publish and lifecycle SQL tasks have
database ingress. The management application reads bounded, repository-scoped history through RDS
Data API while Aurora remains private. It authenticates as `mar_history_reader`,
a login role that can SELECT MAR's tables but cannot insert, update, delete or
truncate review history, or create or alter tables and schemas; it never
receives the master secret. Like any ordinary PostgreSQL role it keeps built-in
PUBLIC capabilities unrelated to MAR's tables, such as platform-owned functions.
The application stack uses the lifecycle schema provisioning task to create the
reader role. `Custom::HistoryReader` runs provisioning on creation and when its
properties change, including the management code hash, reader secret ARN, version,
or SQL task binding. Changing the reader password outside the stack breaks
history reads until provisioning runs again. The task connects to private
PostgreSQL as the database owner and binds a client-computed SCRAM verifier for
the password generated by Secrets Manager. The same transaction revokes PUBLIC's
schema CREATE and temporary-table rights, grants SELECT on current tables and, through the
owner's default privileges, on tables Publish tasks create later, sets read-only
default transactions as defence in depth, and fails the deployment unless the
database confirms the role has no write, DDL or elevated privilege on MAR's
schema. Removing the stack leaves the role and data in place. Current active executions, stopped
executions that ended before their Publish task recorded history, and immutable
review evidence come from Step Functions and S3; the browser receives no storage
credentials or arbitrary SQL interface. Manual starts freeze configuration once
and use a durable request identity to reconcile lost start responses through the
existing review admission workflow. Aurora can pause after inactivity; storage,
backups, EFS, S3, and ECR remain billable.

Verified browser release bundles contain account-independent templates and
digest-pinned image references. The assets stack precedes the application
stack, and the lifecycle stack is updated last; updates across stacks are not
atomic.
Persistent resources are retained on removal/replacement, and Aurora has deletion
protection and seven-day point-in-time backups. The settings table has
point-in-time recovery, and saved CLI credentials on EFS have daily AWS Backup
recovery points kept 30 days. `MultiAgentReviewer` deploys 9 CloudWatch alarms
and `MultiAgentReviewerLifecycle` deploys 1 CloudWatch alarm (without SNS
subscriptions), `MultiAgentReviewerLifecycle` DynamoDB items use an `expires`
TTL, and `ApplyBuildLogs` keeps CodeBuild logs for 30 days.

The `MarAssets/Artifacts` bucket enables S3 Object Lock
(`objectLockEnabled: true`) without any default `COMPLIANCE` retention, MAR
writes objects without `COMPLIANCE` retention headers, and no scheduled
object-lock renewal exists. `ArtifactsPolicy`
(`DenyArtifactDeletion`) denies `s3:DeleteObject` and `s3:DeleteObjectVersion`
only to MAR's own IAM roles (`${stackName}-*`, `MultiAgentReviewer-*`,
`MultiAgentReviewerLifecycle-*`, and `MultiAgentReviewerLifecyc-*`), allowing
account administrators to delete objects or buckets. Automatic S3 lifecycle
rules never expire `lambda-code/`, which holds the Lambda packages of installed
and earlier releases. They expire `snapshots/` and `status-queue/` (14 days current / 1 day
noncurrent) and `releases/` (30 days current / 7 days noncurrent), `RecoveryCache`
expires `operations/` (30 days current / 7 days noncurrent), and `MarAssets/Images`
ECR keeps 1 untagged image. Tagged release images never expire: releases share
unchanged images, whose first push time does not show that they are still
deployed or needed for a rollback. Clean teardown is
handled by `scripts/uninstall.mjs` (`--plan`, `--execute`,
`--cleanup-setup-only`).

Hermetic CI and local qualification use LocalStack and PostgreSQL 16 test
containers alongside unit tests, while an opt-in `-c resumeCanaryRepository=<owner>/<name>`
context synthesizes a development-only resume-canary workflow (absent in
packaged releases). See [development](development.md),
[container stages](container-stages.md), and
[qualification](review-qualification.md) for commands and their limits.

Native review, normalization and consolidation tasks can finish their existing ECS `.sync`
states through trusted early completion. See [native ECS completion](ecs-early-completion.md)
for root participation, token custody, termination and retained STOPPED proof.
