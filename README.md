# Multi-Agent Reviewer

<a href="docs/branding.md"><img src="internal/branding/assets/logo.svg" width="112" height="112" alt="Multi-Agent Reviewer logo"></a>

> Cloud-based pull request review by the agents you already pay for.

Multi-Agent Reviewer runs independent reviews from OpenAI, Anthropic, Google,
and xAI agents using the user's existing agent subscriptions. It brings those
reviews into one workflow so developers get multiple perspectives without
paying for a separate subscription to another review service.

The current increment prepares one real GitHub pull request into an immutable,
checksummed S3 snapshot, runs configured native reviewer instances (at most 10
enabled per repository) against identical verified copies of that input,
extracts each successful review's findings as soon as that review ends, then
groups the findings once and publishes at most one GitHub review. That loop still runs locally through `review-pr`. The same
prepare, review, extract, normalize (grouping), and finalize work can also be
invoked as explicit Docker stages
through `reviewer cloud-stage`. AWS infrastructure is defined in
`infrastructure/` and packaged for the Go `mar` installer. See
[AWS installation](docs/installation.md) for release download, prerequisites,
installation, and credential-free verification. The
`hosted-fixture` command provides a deterministic hosted diagnostic.
Native hosted authentication is `hosted-auth`; live reviews are started with
`hosted-start`, or automatically from signed GitHub App webhooks once configured.
Local `demo-native` remains available as a cheap native-only diagnostic. Reviews
share only provider credentials; native sessions, memories, and caches remain private.

## GitHub automatic reviews

The hosted management access page uses the **same GitHub App** for user sign-in,
with explicit administrator grants entered by GitHub username. A normal
`mar install` creates and configures that App through GitHub's approval screens; see
[management sign-in and recovery](docs/installation.md#management-sign-in-and-access).
The workspace supports [connecting reviewer accounts](docs/installation.md#connect-reviewer-accounts), including opt-in Muse,
through resumable approval pages. It checks GitHub repository access, shows remaining
setup steps, and guides you to your first automatic review.

### GitHub App setup

The installer creates a private App with these **repository permissions** (no
organization or account permissions are required):

| GitHub setting | Requested App access | Purpose |
| --- | --- | --- |
| Contents | Read-only | Clone the repository and read commits/files |
| Pull requests | Read and write | Read PRs/discussions, publish reviews, and add the 👀 reaction to the PR description |
| Checks | Read and write | Publish operational review status |
| Metadata | Read-only (automatic) | Identify the repository |

Preparation requests a single-repository token with Contents and Pull requests
read. Supplemental comments, linked issues, checks and commit statuses are not
fetched for review context. Publication requests only Contents read
and Pull requests write. The status reporter requests Checks write and Pull
requests write (required for reactions on PRs). None of these tokens is given to a review agent.

During installation, approve the App for each repository to be reviewed. After changing App permissions,
the installation owner must approve the new permissions before new tokens can
use them. GitHub's App Manifest response delivers the private key, OAuth client
secret, and webhook secret directly to the installation. The CLI keeps them in
memory, stores them in SSM SecureString, configures the App and installation IDs,
and verifies the final settings. Users never download or copy these credentials.
The private key's canonical parameter is
`/multi-agent-reviewer/github-app/private-key`; never store it in source control.

Enable webhooks and subscribe to **Pull request** events. No other event
subscription is required for automatic reviews; review comments and issue
comments do not trigger a new review.

The CDK stack exposes a `WebhookUrl` backed by a scale-to-zero Lambda so the
installer can include the exact URL in the App Manifest. Before onboarding it is
inert: missing authentication/configuration cannot start a review. The installer
receives and stores the matching SSM webhook secret automatically and subscribes
to **Pull request** and **Check run** events; GitHub also delivers Check run events
to any App with Checks write permission. No secret appears in source, command arguments,
files, or logs.

Opening, reopening, updating, or marking an open PR ready starts enabled agents,
including for drafts. Preparation reviews the current head, not the webhook's
possibly stale head. A permanent S3 claim prevents a second run from reviewing
the same PR head. New commits do not cancel existing reviews. Failed delivery
or workflow-start requests require operator redelivery from GitHub; check the
delivery response and Lambda logs. Claims remain even if preparation fails after
claiming a head but before the agents start; this increment does not automatically
recover those reviews.

### Review progress and errors

Once preparation has produced the review snapshot, one **Multi-Agent Review**
Check shows each agent's review and extraction progress and outcome, followed
by grouping and publication/history completion. Advisory fidelity warnings
appear as nonblocking diagnostics. The bot also adds 👀 to the PR description and
leaves it there as acknowledgment—not as a live-running indicator. No status
comments are added to the PR conversation.

Partial reviews are explicitly incomplete. Login and subscription-limit failures
produce `action_required` with next steps; other operational failures produce a
failed Check. These statuses describe execution health, not the agents' code
verdicts. Repository rules still determine mergeability.

Duplicate-head runs do not create another Check. Preparation failures use the
resolved head when available. If preparation failed before a snapshot identity
was recorded, the Check explicitly states that it is attached to the PR's current
head and does **not** claim that commit was reviewed. A resume-canary start
rejected before admission (`resume_canary_target_rejected`) is not this case
and opens no Check.

Reporting runs in a separate scale-to-zero Lambda. Status requests have bounded
retries; unresolved errors appear in its CloudWatch logs and failed invocations
in Step Functions history. Reporting failure does not fail the underlying review,
but GitHub may show stale or missing status while reporting is unavailable.
Give the Check's run ID to the operator for investigation. Local CLI and the
credential-free hosted fixture do not publish Checks or reactions.

Before deploying, the AWS Region's Lambda concurrency quota must leave room for
one reserved reporting invocation plus AWS's 100-slot unreserved minimum (at least
101 total, assuming no other reservations). This limits reporting to one update
at a time; it does not provision idle workers or change Fargate review concurrency.
See [AWS reserved concurrency requirements](https://docs.aws.amazon.com/lambda/latest/dg/per-function-concurrency.html).

Local Docker runs initially import workspace credentials into the ignored
`.mar-auth/<provider>/` directories. Those become the canonical local stores;
after reauthentication, update only their credential files rather than the old
import source. Do not use a shared store as a native session home. No review
history or native home is imported, and credentials are never copied back.

## Product Principles

- Use each provider's native agent harness and built-in review mode where one
  exists, with only the minimal review instruction needed otherwise.
- Preserve independent native reviews as raw history, then synthesize one
  published review from the available outcomes.
- Make every finding traceable to its source.
- Measure review activity and outcomes.
- Keep setup and everyday use simple.

The complete product direction is in the [North Star](NORTH_STAR.md).

## Native reviewers

The current `Reviewer` interface supports five subscription-backed adapters:

- Codex (OpenAI)
- Claude (Anthropic)
- Antigravity (Google)
- Grok (xAI)
- Muse (Meta, opt-in)

Each adapter writes that provider's exact native review body. Reviewers receive
the same pinned checkout and exact review range; they do not receive GitHub, AWS,
database, sibling, or metered API-key credentials. GitHub publication and
PostgreSQL access stay in trusted host code.

### Local development models

Local development uses these requested native selections by default:

| Agent | Native CLI model identifier | Reasoning effort |
|---|---|---|
| Codex | `gpt-5.6-luna` | `low` |
| Claude | `sonnet` | `high` |
| Grok | `grok-4.6` | `low` |
| Antigravity | `gemini-3.8-flash-low` | `low` |

Claude separately defaults to **medium review intensity**. Reasoning effort maps
to `--effort`; review intensity maps to the native `/review` level.

These defaults apply to local reviews and other model-assisted development
stages. Local extraction and grouping use Codex with `gpt-5.6-luna` and `low`
reasoning.
Targeted compatibility or quality tests may override a selection explicitly;
hosted installations start with the same defaults and expose
[review settings](docs/installation.md#configure-reviews) for installation defaults,
repository overrides, and a separate Codex synthesis selection.

## Review a GitHub pull request

From the repository root, with Docker Compose PostgreSQL, `gh` authentication,
an AWS Region, and a pre-provisioned development S3 bucket. If Open reports a
stale schema, create a fresh database in the existing container and point
`MAR_DATABASE_URL` at it; do not delete the PostgreSQL volume.

```bash
docker compose up -d --wait
docker compose exec postgres psql -U mar -d postgres -c "CREATE DATABASE mar_aggregate;"
export MAR_DATABASE_URL='postgres://mar:mar@127.0.0.1:5433/mar_aggregate?sslmode=disable'
go run ./cmd/reviewer review-pr --repo owner/name --pr 123 --bucket your-dev-bucket
```

`MAR_DATABASE_URL` is the only local database credential input. The command
validates GitHub authentication and the publisher actor, the AWS Region, bucket
access, database connectivity, and Codex subscription auth (required for
extraction and grouping even when Codex is not a selected reviewer) before creating a
run. It then prepares one credential-free snapshot, uploads it immutably to
`runs/{run_id}/...` (writing `run-manifest.json` last), and gives every
selected provider its own verified S3 download of that same input. As each
review finishes, one Codex extraction selects the exact source passage of every
finding in that review and writes one normalized comment for it. After every
branch finishes, one Codex grouping selects one existing comment per duplicate
group without rewriting it; trusted code renders the review, keeping comments on
verified diff lines inline and the rest general with a placement note. One
trusted finalizer then revalidates S3 evidence, records the run and every
attempt in PostgreSQL, and publishes at most one `COMMENT` GitHub review against
the reviewed head. Use `--providers codex,grok` to run a subset. Do not use a
pull request in this repository as the example; choose an external test PR.
Both user credentials and short-lived GitHub App installation tokens are
supported.

The command prints the run ID, S3 prefix, local run directory, a publication
preview whose body is the GitHub review body including the hidden marker, and
every provider-review, extraction, grouping, and publication outcome. Provider,
extraction, and grouping failures are recorded product outcomes when
finalization succeeds and do not fail sibling providers. A failed extraction of
a successful review fails grouping instead of publishing without its findings. The command returns nonzero when
preparation, S3 handoff, finalization, database, or GitHub publication fails,
or when a completion manifest cannot be committed. Retry run finalization
without rerunning a model:

```bash
go run ./cmd/reviewer finalize --input .agent-layer/tmp/review-pr-<run-id>/finalize.json
```

Rebuild provider images from this tree before the live demo; images built from
older trees do not contain the current `reviewer findings` contract.

## Hosted AWS fixture

Infrastructure lives in `infrastructure/` as a direct TypeScript CDK app.
Releases embed its account-independent templates in `mar`; installation does
not need the CDK CLI or a source checkout. Maintainers can synthesize from
that directory without AWS credentials:

```bash
npx cdk synth
```

`mar install` creates the retained artifact bucket and image repository in
`MarAssets` before deploying `MultiAgentReviewer`. The bucket has versioning,
S3-managed encryption, and all Block Public Access settings enabled. The
application stack is the sole CloudFormation
owner of that bucket policy and replaces the complete document on deploy, so
any extra statements must live in the stack resource. The deny uses
`Principal: "*"`, which also prevents IAM administrators from deleting objects
while the application stack and its policy are in place. The policy is removed
with the application stack; the retained bucket then relies on versioning and
IAM.

Use AWS SSO device authorization, not a localhost callback. Follow the
[installation guide](docs/installation.md); the installer creates new
installations and performs guarded in-place updates of MAR-owned stacks. Do not
delete or replace EFS, Aurora, or other persistent resources without a new
authorization.
Aurora, its database secret, and EFS are retained on stack removal or
replacement; Aurora also has deletion protection. Teardown therefore does not
erase history, and retained storage remains billable until explicitly removed.
Aurora automated backups provide continuous point-in-time recovery (PITR) for up
to 7 days to recover from operational defects or data corruption; indefinite
retention of historical database records across stack lifecycles is governed by
cluster lifecycle retention and deletion protection rather than the PITR window.
Aurora connections established from Secrets Manager credentials enforce
`sslmode=verify-full` against the Amazon RDS Global CA bundle pinned in the
trusted image (`/etc/ssl/certs/rds-ca-bundle.pem`).

Prove Map concurrency and sibling isolation without subscription spend or
GitHub writes. The default fixture succeeds and includes one committed
provider-model failure (Claude). A `SUCCEEDED` status alone is not a pass: the
command also reads the committed artifacts and passes only when each provider's
attempt manifest records its injected outcome (success, Claude's native
failure, or an orchestration-recorded launch failure) and, when any provider
was expected to succeed, the grouping manifest records success. An
all-native-failure selection skips grouping and has no grouping manifest to
check.

Use `--expect-unreconciled-failure` only to prove unreconciled-branch
aggregation. It injects an uncommitted Grok branch and passes only when the
execution fails with the Step Functions error `provider_reconciliation_failed`,
the Grok attempt manifest is confirmed absent (a denied or failed check fails
the verdict), and every other provider still has its committed attempt manifest
with its injected outcome. The error name is the only terminal signal checked; the
free-text Cause is never trusted or printed:

```bash
go run ./cmd/reviewer hosted-fixture
go run ./cmd/reviewer hosted-fixture --expect-unreconciled-failure
```

Each result prints `fixture status: <status> error: <error name> execution:
<arn>`. A started fixture logs INFO `hosted_fixture_started` with its
`execution_arn`, `run_id`, and `normalization_attempt_id`. A failed verdict
logs `hosted_fixture_failed` with `reason` `execution_unobserved`,
`execution_failed`, `unreconciled_failure_not_proved`, or
`verification_failed`, plus the MAR-authored `detail` and any allowlisted AWS
metadata (`aws_service`, `aws_operation`, `error_code`, `service_request_id`,
`http_status`, `transport`). A failure before the fixture starts (AWS
configuration, hosted outputs, or the start itself) logs `hosted_command_failed`
with `command`, `reason`, and `detail`; `hosted-start` also logs INFO
`hosted_review_started` and uses `hosted_command_failed` for its own failures.
Command-line errors log `command_invalid` and exit 2; `reviewer help` and
`reviewer <command> -h` print usage on stdout and exit 0.

The default four-provider selection exercises the complete fixture. Selecting
only Claude exercises the all-providers-failed path: extraction and grouping are
skipped and no review is published. The unreconciled-failure fixture requires
Grok in the selection and cannot be combined with `--launch-failed-provider`.

The fixture uses trusted tasks only. Deterministic fixture extraction and
grouping replace only the model: they drive the real finding tool, extraction
and grouping manifests, and host renderer. It records Aurora history with a reserved
synthetic fixture identity without performing GitHub writes, and does not mint
GitHub App tokens or claim provider authentication. Auth task definitions exist
in the stack for the live deployment. `hosted-auth` and `cloud-stage auth`
run native provider login; `hosted-start` starts a live review with no
fixture product outcomes. Persist only required credentials across
invocations; do not copy developer homes into native processes.

The fixture starter does not check for running executions; overlapping starts
are allowed. Run `hosted-fixture` commands one at a time to avoid extra compute
costs. Each run has separate IDs and artifact prefixes; fixtures do not
perform live GitHub writes or use shared native authentication.

Hosted native processes run as UID 65532 with a closed environment. Fargate
still exposes the task credential endpoint at `169.254.170.2`; that residual
risk is documented in the architecture. Application compute scales to zero:
there is no ECS service, NAT gateway, or load balancer.

## Container stage runtime

`reviewer cloud-stage prepare|review|extract|normalize|finalize` is the production
container entrypoint. Each invocation reads one JSON document from
`MAR_CLOUD_REQUEST`, talks to real S3 as the trusted parent, and writes a
one-line JSON outcome. Prepare and finalize mint a tightly scoped GitHub App
installation token. Review, extract, and normalize copy mounted subscription auth into a
task-owned directory and start native children as uid `65532`; original host
credential files are not chmod'd or chown'd. Native children do not receive
AWS, GitHub, or database credentials.

Reviewers and the extraction/grouping normalizer use native YOLO permissions inside their
containers. Container isolation and validation remain enforced; there is no
Agent Layer runtime dependency or per-command approval allowlist.

Build the trusted image plus the provider images you will run:

```bash
docker build --target trusted -t multi-agent-reviewer-trusted:pr2 -f docker/Dockerfile .
docker build --target codex -t multi-agent-reviewer-codex:pr2 -f docker/Dockerfile .
docker build --target grok -t multi-agent-reviewer-grok:pr2 -f docker/Dockerfile .
```

Pass AWS credentials only to the trusted parent. Mount existing `.codex` or
`.grok-config` directories read-only at `/auth`. Finalize also needs
`MAR_DATABASE_URL` pointing at a fresh local database; do not delete the
existing PostgreSQL volume. Explicit Docker stage commands are not evidence of
Fargate or EFS authentication. See [container stages](docs/container-stages.md)
for request fields, credentials, required container privileges, and invocation.

## Native fixture demo

From the repository root, with Docker available and gitignored workspace auth
state in `.codex`, `.claude-config`, `.agy`, and `.grok-config`:

```bash
go run ./cmd/reviewer demo-native
```

The command builds four provider images, materializes a separate Git fixture
under `.agent-layer/tmp/`, and runs all four reviewers concurrently. It prints
the retained run directory, an aggregate summary, and writes `comparison.md`
for side-by-side inspection. The default provider timeout is 30 minutes.

A shortened cancellation proof, without changing the no-flag command:

```bash
go run ./cmd/reviewer demo-native --short-timeout-provider grok --timeout 8s
```

To run only currently available providers during development:

```bash
go run ./cmd/reviewer demo-native --providers codex,antigravity,grok
```

`review-pr` and `demo-native` use subscription authentication only. They never
pass metered provider API keys, GitHub tokens, AWS credentials, or database
credentials into a reviewer or normalizer process.

Antigravity's host login stores its subscription token in the Linux Secret
Service (service `gemini`, username `antigravity`). The demo projects that
already-authorized item into the native `antigravity-oauth-token` file inside
the container's private runtime. The host session bus is not mounted, and the
token is not copied into retained demo artifacts.

## Repository Guide

The current logical design is in [Architecture](docs/architecture.md). See
[TOC.md](TOC.md) for the complete file map. Agent-facing project memory lives
under [`docs/agent-layer/`](docs/agent-layer/); ephemeral implementation plans,
milestone definitions, and review artifacts live under `.agent-layer/tmp/`.

## Muse reviewer

Muse is available as an opt-in reviewer. In the management UI, connect Muse
using its browser device approval, then add a Muse reviewer in Review settings.
Model and reasoning suggestions come from Agent Layer dispatch options; the
initial selection is `muse-spark-1.3` with `high` reasoning. Existing reviewer
lists stay unchanged. The connected account's email is shown when native login
saves it; missing account metadata remains unknown.

The pinned Muse CLI has no dedicated PR-review command or bundled review skill.
MAR runs `muse exec` with its existing commit-range review instruction and keeps
the completed native review text. Credentials use the browser account's native
OAuth mechanism, including the key Muse mints internally; independently supplied
API keys are rejected. Runtime auto-updates are disabled and the image installs
the raw executable rather than Muse's updating shell launcher.

For local native runs, import only the native `auth.json` into `.muse-config`,
or use the canonical `.mar-auth/muse` store. Select Muse explicitly with
`--providers muse`; the default local selection remains the original four.
