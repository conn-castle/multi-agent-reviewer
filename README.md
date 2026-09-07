# Multi-Agent Reviewer

> Cloud-based pull request review by the agents you already pay for.

Multi-Agent Reviewer runs independent reviews from OpenAI, Anthropic, Google,
and xAI agents using the user's existing agent subscriptions. It brings those
reviews into one workflow so developers get multiple perspectives without
paying for a separate subscription to another review service.

The current increment prepares one real GitHub pull request into an immutable,
checksummed S3 snapshot, runs the four native reviewers against identical
verified copies of that input, then synthesizes one Codex normalization over
every committed provider outcome and publishes at most one GitHub review. That
loop still runs locally through `review-pr`. The same prepare, review,
normalize, and finalize work can also be invoked as explicit Docker stages
through `reviewer cloud-stage`. AWS infrastructure is defined in
`infrastructure/` against the existing MultiAgentReviewer stack. The
`hosted-fixture` command provides a deterministic hosted diagnostic.
Native hosted authentication is `hosted-auth`; live reviews are started with
`hosted-start`, or automatically from signed GitHub App webhooks once configured.
Local `demo-native` remains available as a cheap native-only diagnostic. Reviews
share only provider credentials; native sessions, memories, and caches remain private.

## GitHub automatic reviews

### GitHub App setup

Create the App with these **repository permissions** (no organization or account
permissions are required):

| GitHub setting | Minimum access | Purpose |
| --- | --- | --- |
| Contents | Read-only | Clone the repository and read commits/files |
| Pull requests | Read and write | Read PRs/discussions and publish reviews |
| Issues | Read-only | Read PR conversation, timeline, and linked issues |
| Checks | Read-only | Read check runs and annotations |
| Commit statuses | Read-only | Read combined and individual commit statuses |
| Metadata | Read-only (automatic) | Identify the repository |

**Checks and Commit statuses are separate permissions; both are required.**
The development App historically has Checks write access, but the product only
needs read access. Preparation requests a single-repository token with the five
explicit read permissions above. Publication requests only Contents read and
Pull requests write; neither token is given to a review agent.

Install the App on each repository to be reviewed. After changing App permissions,
the installation owner must approve the new permissions before new tokens can
use them. Store the private key in SSM SecureString and configure the App ID,
installation ID, and private-key parameter name in the CDK context. Never store
the key in source control. Automatic per-user App creation is not implemented;
any future registration manifest must use this permission set.

Enable webhooks and subscribe to **Pull request** events. No other event
subscription is required for automatic reviews; review comments and issue
comments do not trigger a new review.

The CDK stack exposes a `WebhookUrl` output backed by a scale-to-zero Lambda.
Store a webhook secret as an SSM SecureString at
`/multi-agent-reviewer/github-app/webhook-secret`, then configure the same secret
and URL in the GitHub App's webhook settings. Subscribe to **Pull request** events.
Do not put the secret in source code, command-line arguments, or logs.

Opening, reopening, updating, or marking an open PR ready starts all four agents,
including for drafts. Preparation reviews the current head, not the webhook's
possibly stale head. A permanent S3 claim prevents a second run from reviewing
the same PR head. New commits do not cancel existing reviews. Failed delivery
or workflow-start requests require operator redelivery from GitHub; check the
delivery response and Lambda logs. Claims remain even if preparation fails after
claiming a head but before the agents start; this increment does not automatically
recover those reviews.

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

The current `Reviewer` interface fits four subscription-backed adapters:

- Codex (OpenAI)
- Claude (Anthropic)
- Antigravity (Google)
- Grok (xAI)

Each adapter writes that provider's exact native review body. Reviewers receive
the same exact checkout and PR context; they do not receive GitHub, AWS,
database, sibling, or metered API-key credentials. GitHub publication and
PostgreSQL access stay in trusted host code.

### Local development models

Local development uses the lowest-cost requested native selections by default:

| Agent | Native CLI model identifier | Reasoning effort |
|---|---|---|
| Codex | `gpt-5.6-luna` | `low` |
| Claude | `sonnet` | `low` |
| Grok | `grok-4.6` | `low` |
| Antigravity | `gemini-3.8-flash-low` | `low` |

These defaults apply to local reviews and other model-assisted development
stages. The local normalizer uses Codex with `gpt-5.6-luna` and `low` reasoning.
Targeted compatibility or quality tests may override a selection explicitly;
production model policy is a separate concern.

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
normalization even when Codex is not a selected reviewer) before creating a
run. It then prepares one credential-free snapshot, uploads it immutably to
`runs/{run_id}/...` (writing `run-manifest.json` last), and gives every
selected provider its own verified S3 download of that same input. After every
provider finishes, one Codex normalization synthesizes a single review from
the available native results against the exact reviewed diff. Trusted code
keeps inline comments on supplied hunk lines and requires an explicit
per-finding outcome for every other location: reference a valid inline
finding, drop it, or add it to the overall body. One trusted finalizer then
revalidates S3 evidence, records the run and every attempt in PostgreSQL, and
publishes at most one GitHub review against the reviewed head. Use
`--providers codex,grok` to run a subset. Do not use a pull request in this
repository as the example; choose an external test PR authored by a different
identity than the configured publisher if the normalized event is `APPROVE`.
Both user credentials and short-lived GitHub App installation tokens are
supported.

The command prints the run ID, S3 prefix, local run directory, a publication
preview whose body is the GitHub review body including the hidden marker, and
every provider-review, normalization, and publication outcome. Provider and
normalizer failures are recorded product outcomes when finalization succeeds
and do not fail sibling providers. The command returns nonzero when
preparation, S3 handoff, finalization, database, or GitHub publication fails,
or when a completion manifest cannot be committed. Retry run finalization
without rerunning a model:

```bash
go run ./cmd/reviewer finalize --input .agent-layer/tmp/review-pr-<run-id>/finalize.json
```

Rebuild provider images from this tree before the live demo. The normalizer
CLI now takes `--input` for the composed model input; images built against
`--native`/`--diff` will fail.

## Hosted AWS fixture

Infrastructure lives in `infrastructure/` as a direct TypeScript CDK app. From
that directory, with AWS profile `multi-agent-reviewer-dev-sso` in account
`333344445555` and Region `us-east-1`:

```bash
npx cdk synth
npx cdk diff
```

The retained artifact bucket is intentionally external to the
application stack. It must have versioning, S3-managed encryption, and all
Block Public Access settings enabled. This stack is the sole CloudFormation
owner of that bucket policy and replaces the complete document on deploy, so
any extra statements must live in the stack resource. The deny uses
`Principal: "*"`, which also prevents IAM administrators from deleting objects.

Use AWS SSO device authorization, not a localhost callback. Deploy only after
reviewing `cdk diff` against the existing MultiAgentReviewer stack. Do not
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
provider-model failure. Use `--expect-finalizer-failure` only to prove
finalizer-failure aggregation; that mode treats the failed execution as
success after verifying the failure state and cause:

```bash
go run ./cmd/reviewer hosted-fixture
go run ./cmd/reviewer hosted-fixture --expect-finalizer-failure
```

The default four-provider selection exercises the complete fixture. Selecting
only Claude exercises the all-providers-failed path: normalization is skipped
and no review is published. The failure fixture requires Grok in the selection.

The fixture uses trusted tasks only. It canonicalizes a synthetic
normalized-review.v3 document, records Aurora history with a reserved
synthetic fixture identity without performing GitHub writes, and does not mint
GitHub App tokens or claim provider authentication. Auth task definitions exist
in the stack for the live deployment. `hosted-auth` and `cloud-stage auth`
run native provider login; `hosted-start` starts a live review with no
fixture product outcomes. Persist only required credentials across
invocations; do not copy developer homes into native processes.

The fixture starter checks for running executions, but simultaneous starts can
both pass this check. Run `hosted-fixture` commands one at a time to avoid extra
compute costs. Each run has separate IDs and artifact prefixes; fixtures do not
perform live GitHub writes or use shared native authentication.

Hosted native processes run as UID 65532 with a closed environment. Fargate
still exposes the task credential endpoint at `169.254.170.2`; that residual
risk is documented in the architecture. Application compute scales to zero:
there is no ECS service, NAT gateway, or load balancer.

## Container stage runtime

`reviewer cloud-stage prepare|review|normalize|finalize` is the production
container entrypoint. Each invocation reads one JSON document from
`MAR_CLOUD_REQUEST`, talks to real S3 as the trusted parent, and writes a
one-line JSON outcome. Prepare and finalize mint a tightly scoped GitHub App
installation token. Review and normalize copy mounted subscription auth into a
task-owned directory and start native children as uid `65532`; original host
credential files are not chmod'd or chown'd. Native children do not receive
AWS, GitHub, or database credentials.

Reviewers and the normalizer use native YOLO permissions inside their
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
