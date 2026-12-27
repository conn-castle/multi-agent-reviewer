# Container stages

The `cloud-stage` command runs one stage, then exits. It does not schedule the
next stage. Prepare runs once. Review runs concurrently for the selected
reviewers, and Normalize runs as each successful native review finishes.
Consolidate waits for every branch, then Publish runs last. Stage artifacts are immutable
S3 objects; containers need no shared checkout or output volume.

## Runtime requirements

Build `trusted` for Prepare and Publish, and build `runtime-base` for reviews,
normalization, consolidation, `auth`, and `catalog` images. `docker/Dockerfile`
provides `runtime-base` as the payload-free base shared by all five providers;
installation, upgrades, and local build drivers automatically assemble pinned
tools onto `runtime-base` with the shared Go assembler before these images run.
The `trusted` target runs directly and contains GitHub CLI, not a model.

The common runtime parent supplies Python 3 for Normalize and Consolidate JSON
processing and exact UTF-8 byte slicing in every provider image. Normalize and Consolidate
instructions and `reviewer findings --help` name this supported helper and show a byte-preserving submission.
Other helpers such as jq, Node, Ruby and file are not part of this runtime
contract.

The stage parent runs as root. Review, Normalize, and Consolidate children run as UID/GID
65532 with a restricted environment. Containers need
CHOWN, DAC_OVERRIDE, FOWNER, SETUID, and SETGID capabilities to read mounted
credentials, prepare permissions, and drop the child's identity. Keep the
root filesystem read-only with private writable `/work` and `/tmp`. Do not
mount Docker sockets or AWS credential files into native containers.
Before launching a native child, the parent restores `/tmp` to sticky mode
`1777`: Fargate's empty volume otherwise hides the image's directory permissions.

Review-pipeline containers need AWS S3 access and a region. Authentication uses
SSM/EFS, not S3. Hosted identity comes from task roles; local parent credentials
may use environment variables, never literal command arguments. Direct Prepare and Publish containers
receive `MAR_GITHUB_APP_ID`, `MAR_GITHUB_INSTALLATION_ID`, and
`MAR_GITHUB_APP_PRIVATE_KEY`. Publish receives `MAR_DATABASE_URL` or the
injected Aurora secret `MAR_DATABASE_SECRET`. When `MAR_DATABASE_SECRET` is
used, the Publish task connects using `sslmode=verify-full` against the official
Amazon RDS Global CA bundle pinned at `/etc/ssl/certs/rds-ca-bundle.pem` in
the trusted container image. To upgrade this trust bundle, download the
official `global-bundle.pem` from
`https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem`, compute
its SHA256 digest, update the `ADD --checksum=sha256:...` directive in
`docker/Dockerfile` (`trusted` target), and rebuild the trusted image.
Opt-in canary `FixtureReviewTask`, `FixtureExtractTask`, and `FixtureNormalizeTask`
definitions do not receive GitHub App credentials or provider secrets. `FinalizeTask`
(`Publish`) skips GitHub token minting and publication when `skip_github` is true, and
the parent does not pass GitHub App credentials to a native child.

All reviewers and selected Normalize/Consolidate agents use native YOLO permissions, with no
interactive approval or command-specific allowlist. The outer container, not
the agent's approval UI, enforces isolation. Provider auth remains accessible
to its own native child; trusted orchestration credentials are not forwarded
to native environments. Fargate's task endpoint remains a residual authority
risk: see [trust boundaries](architecture.md#trust-and-credentials). Native
reviewer adapters invoke their tools directly; Normalize and Consolidate require the
checksum-pinned Agent Layer executable bundled in the images. Do not run
`reviewer review`, `reviewer normalize`, or the native `cloud-stage` stages
(`review`, `extract`, `normalize`) directly on an unsandboxed development host.

Hosted Codex, Antigravity, Grok, and Muse review/auth tasks mount provider
credentials from EFS at `/var/lib/mar/auth`. Normalization and consolidation use the same
mount when their selected agent is one of these providers. Hosted Claude review,
normalization, and consolidation tasks receive the subscription setup token from SSM
through `CLAUDE_CODE_OAUTH_TOKEN` and do not mount EFS.
MAR publishes credentials only after native login succeeds. The root-owned parent permits traversal by the native child.
`CODEX_HOME`, `GROK_HOME`, and `JETSKI_APP_DATA_DIR` stay private to each invocation.
Codex and Muse write through credential links. Grok uses a separate
`GROK_AUTH_PATH`. For Grok Normalize and Consolidate, MAR keeps
the Grok home beside the generated Git workspace and seeds its trust file for
that workspace alone. MAR checks the generated project and Grok home
configuration before each continuation and fails if it changed. Grok Review
runs with a fresh home and leaves the PR checkout untrusted.

Antigravity refreshes by atomic rename, so it and file-backed Claude receive
private copies. MAR saves changes under the store lock only if the shared file
still matches the original copy. If another refresh or sign-in already changed
that file, MAR keeps it and logs `credential_refresh_superseded`. A copy that
lost its refresh token fails the task and is not saved. A disconnect
cannot be undone by a late save. Normalize and Consolidate can save even when
MAR could not confirm that the native process stopped.
Missing, invalid, or redirected credentials and replaced Codex or Muse links
fail the task. The pinned native login tests check for writes through links.
Shared storage is not a guarantee against native refresh races.

Local container builds and `reviewer review` / `reviewer normalize` invocations can
mount credential stores in `.mar-auth/<provider>/`. They do not import native homes or mount
developer homes or copy credentials back to them. Antigravity may also receive the host's
already-authorized Secret Service token as a read-only `/antigravity-secret`
file. Hosted Claude uses a subscription setup token supplied through
`CLAUDE_CODE_OAUTH_TOKEN`. Local Claude can use the same setup-token contract
through `MAR_CLAUDE_SETUP_TOKEN_FILE`: a private regular file mounted read-only,
loaded before native execution and excluded from command arguments and evidence.
Native qualification requires this path. Local `.credentials.json` refreshes
do not qualify hosted authentication.
`cloud-stage auth` handles provider sign-in and `disconnect` for all five
providers: it runs browser-driven native login (or PTY `claude setup-token` +
browser OAuth handoff for Claude) in a fresh home and persists only credentials
(SSM for Claude, EFS for the other four). Opt-in canary fixture tasks do not
mount EFS or receive provider secrets.

See [Trust and credentials](architecture.md#trust-and-credentials)
for the accepted native-concurrency risk and the shared-store contract.

## Requests and results

Supply one JSON request through `MAR_CLOUD_REQUEST`. Run and attempt IDs are 16
lowercase letters/digits, generated once per run/attempt. Stable reviewer IDs use
`[a-z][a-z0-9_-]{0,63}` and cannot be `synthesis`; auth handoff IDs are 32
hexadecimal characters. Unknown fields are rejected.
Repository identity for downstream work comes from the verified run manifest.

| Stage                   | Required request fields                                                                                                                                          |
| ----------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `prepare`               | `run_id`, `repository` (`owner/name`), `pull_number`, `bucket`, `normalization_attempt_id`, `providers`                                                          |
| `review`                | `run_id`, `bucket`, `provider`, `provider_attempt_id`                                                                                                            |
| `extract`               | `run_id`, `bucket`, `provider`, `provider_attempt_id`, `normalization_attempt_id`; optional `reviewer_id` (as in the review request)                             |
| `normalize`, `finalize` | `run_id`, `bucket`, `normalization_attempt_id`, `providers`                                                                                                                                      |
| `auth`                  | `provider`, `attempt_id`, `handoff_id`, `checkpoint_parameter`; optional `operation` (`"disconnect"`); Claude and Antigravity also send `response_parameter`; optional attempt-bound `result_parameter` |
| `catalog`               | `provider`, `id`, `image_digest`, `connection_hash`, `started`, `expires`                                                                                                                        |

`providers` is an array of objects with `provider` and `provider_attempt_id`.
Fixture reviews must set `fixture` and may set `product_outcome` to `success`,
`native_failed`, `usage_limit`, `extraction_usage_limit`, `uncommitted`, or
`launch_failed` (`usage_limit` applies to review and `extraction_usage_limit`
applies to extract). The last value is hosted
workflow control for a dedicated task definition with a nonexistent digest and
never reaches the container request. `product_outcome` is rejected unless
`fixture` is true. Fixture `extract`, `normalize`, and `finalize` requests must set `fixture`.
`skip_github` is allowed only on fixture `normalize` and `finalize`
requests, not on fixture review. Unknown fields remain
rejected. Use the same run ID, bucket, and selected attempts across stages.
Downstream requests may carry `repository` and `pull_number`, but these do not
override verified S3 identity. Hosted native models and reasoning use the settings
snapshot in the verified run manifest. Normalize and Consolidate have
independent agent/model/reasoning selections. Runs without a settings snapshot,
such as fixtures and canaries, use Codex for both stages.
Credential-free fixtures can use the documented low-cost development defaults. The `extract` request carries identities and an optional
scheduled-agent hint; the source, selected agent/model/reasoning, and paths come from verified S3
artifacts. A routing or runtime agent mismatch fails before native work.
The `normalize` command runs Consolidate over the committed Normalize results. Fixture Normalize and Consolidate tasks
replace only the model: they drive the real `reviewer findings` tool, normalization
commit, consolidation validation, and host renderer deterministically.

Example review invocation, with `MAR_CLOUD_REQUEST` already set to the review
request and AWS credentials already in the shell environment. The host shell
variable `MAR_STAGE_AUTH_DIR` must identify a dedicated credential-only directory
accessible and writable by UID/GID 65532, matching the hosted EFS access-point
identity. Do not mount a developer home. For local container builds and
qualification, use `scripts/qualify-images.mjs` (see [development](development.md)).

```bash
docker run --rm --read-only --security-opt no-new-privileges \
  --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
  --cap-add SETUID --cap-add SETGID \
  --tmpfs /work:rw,exec,mode=755 --tmpfs /tmp:rw,exec,mode=1777 \
  --mount "type=bind,src=$MAR_STAGE_AUTH_DIR,dst=/var/lib/mar/auth" \
  --env AWS_ACCESS_KEY_ID --env AWS_SECRET_ACCESS_KEY --env AWS_SESSION_TOKEN \
  --env AWS_REGION --env MAR_CLOUD_REQUEST \
  <assembled-codex-image> cloud-stage review
```

Once a valid stage command starts, stdout contains one JSON outcome. `recorded`
means the stage committed its result, not necessarily that the model succeeded;
check `classification`. Normalize's `recorded` covers both a verified
Normalize result and a committed failed result. Its `noop` means the native
review failed and there is no source to normalize. A failed commit exits
nonzero. On a caught task failure without a commit, the hosted workflow records
a failed Normalize result and launch evidence. Consolidate's `noop` means all selected
reviews failed, so there is nothing to group. When a successful review lacks a
verified Normalize result, Consolidate commits a failed Consolidate result and
blocks publication. Admission records the head, checkpoint and any
duplicate, cap or no-change decision in `runs/<run_id>/admission.json`. Accepted
Prepare commits `runs/<run_id>/prepare/result.json.gz` after writing the checkout
to `snapshots/<run_id>/<sha256>.tar.gz`. Infrastructure and uncommitted handoff
failures exit nonzero.
Invalid CLI usage also exits nonzero. Errors are written to stderr as JSON
records without native output or credentials. A failed stage logs one ERROR
`stage_failure` record and reports status `<stage>_failed` (for example
`prepare_failed` or `review_failed`; publication reports `finalizer_failed`),
carrying the MAR-authored message and, for preparation and publication, the
failing phase.
Prepare, Review, Normalize, and Consolidate retain timing events and any ECS
task metadata in their results. Review, Normalize, and Consolidate each have
a 30-minute deadline. Preparation retains its 12-minute work deadline. Hosted
preparation invokes the
existing trusted image through `/opt/mar/trusted-stage` in a non-VPC Lambda
with 10 GiB scratch. Each invocation owns its GitHub token, Git/gh environment
and temporary workspace; a completed immutable snapshot is verified on replay
without cloning again. Only proven local storage exhaustion before any snapshot
upload selects the existing larger-scratch Fargate preparation task. Partial or
ambiguous uploads, permission errors and application failures fail explicitly.
Lambda invocation retries and every capacity-fallback attempt share the original
900-second preparation envelope, capped by the original execution's one-hour
limit. Publication retains its 2-minute deadline and Fargate path.

Hosted review tasks carry their owning Step Functions execution ARN in the ECS
task group. Their `RUNNING` events refresh the existing serialized PR Check
reporter during preparation, native review, normalization, consolidation and
publication. The event supplies only the execution identity; the reporter
reloads current workflow history and committed artifacts, including for delayed
or duplicate events. Authentication and model-catalog tasks are excluded (opt-in
resume-canary tasks only exist when synthesized with `-c resumeCanaryRepository`).
Preparation is shown only after successful admission and entry into
its task, so a retained head alone cannot make a rejected run visible. Existing
completion and failure reports remain in place.

Publish verifies S3 evidence, including every linked normalization and the
fidelity warnings, records PostgreSQL history, and publishes at most one
`COMMENT` GitHub review exactly as Consolidate rendered it. Retry it with the same request to reuse the publication.
Missing completion or normalization manifests are errors, not successful empty
reviews. The sole
automatic repair is an externally proven pre-start task failure; it never
creates native output or native execution evidence.

Local Docker invocations do not replace the hosted CDK stack. Fargate
scheduling, Aurora resume, and scale-to-zero infrastructure are defined in
`infrastructure/` and started by webhook, management, or AWS Step Functions.
Management starts native auth tasks via `cloud-stage auth` (including Claude PTY
setup-token capture). Native task auth has a 15-minute deadline. Live input must
not contain fixture `product_outcome` values.

Preparation Lambda observes its owning execution and generation during work and
checks again before immutable writes. On cancellation it joins the Git command
groups and its status poller before returning. AWS execution status is eventually
consistent; an ECS inventory alone does not prove immediate Lambda
quiescence. Browser updates pause admission and drain active work without
force-stopping it. ECS capacity-fallback preparation runs `cloud-stage prepare`
in the `trusted` image.

Hosted Publish runs `cloud-stage finalize` in the existing trusted ECS task.
It verifies exact S3 artifacts, holds the PostgreSQL publication lock, checks
accepted response and marker identities, and records immutable history in the
same process that publishes the GitHub review. The workflow waits through
`ecs:runTask.sync` with a five-minute task envelope; publication work remains
bounded to two minutes and the original execution deadline. Publish tasks use
public IPv4 subnets for GitHub access and their own security group for private
Aurora access. No NAT gateway or IPv6 egress route is needed.

On orderly exit Publish saves `publish/<generation>-<redrive>/result.json`
under the run prefix. The workflow supplies the Step Functions redrive count,
and the stored Resume input reference supplies the generation. A second task
for the same key verifies the first result after a conditional create conflict.

Preparation's Lambda invocation carries `execution_deadline` derived from the
original Execution.StartTime plus one hour and uses the shared `ExecutionContext`
validation. Captured stage
and physical runtime reserves retain their actual deadline causes; a dependency
failure remains primary if diagnostic cleanup later crosses the hour cutoff.

Direct `cloud-stage finalize` replay retains the same exact-artifact, history,
publisher identity, and marker verification rules.
A missing marker permits Create under the baseline replay policy. An accepted
review whose marker is not yet visible retains the baseline duplicate risk;
publication and history failures are reported with available accepted identities.
