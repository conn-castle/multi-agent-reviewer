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
loop runs locally through `review-pr` or on AWS through a manually started
Step Functions execution. GitHub webhook ingress is not implemented. The
fixture-based `demo-native` command remains available as a cheap native-only
diagnostic.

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
an AWS Region, and a pre-provisioned development S3 bucket:

```bash
docker compose up -d --wait
export MAR_DATABASE_URL='postgres://mar:mar@127.0.0.1:5433/mar?sslmode=disable'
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
the available native results against the exact reviewed diff; invalid inline
locations are moved into the overall body. One trusted finalizer then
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

## Hosted AWS review

Infrastructure lives in `infrastructure/` as a direct TypeScript CDK app. From
that directory, with AWS profile `multi-agent-reviewer-dev-sso` in account
`333344445555` and Region `us-east-1`:

```bash
npx cdk synth
npx cdk diff
npx cdk deploy
```

The retained artifact bucket is intentionally external to the disposable
application stack. It must have versioning, S3-managed encryption, and all
Block Public Access settings enabled. This stack is the sole CloudFormation
owner of that bucket policy and replaces the complete document on deploy, so
any extra statements must live in the stack resource. The deny uses
`Principal: "*"`, which also prevents IAM administrators from deleting objects.

Use AWS SSO device authorization, not a localhost callback. After deploy, seed
or refresh hosted subscription state (Claude setup token on stdin; Codex,
Antigravity, and Grok use native device/browser login against isolated EFS):

```bash
go run ./cmd/reviewer hosted-auth --provider claude < setup-token.txt
go run ./cmd/reviewer hosted-auth --provider codex
```

Start one hosted review. The command mints the run and attempt IDs, refuses if
another hosted execution or authentication task is already running, prints the
future webhook request contract, and starts the state machine:

```bash
go run ./cmd/reviewer hosted-start --repo owner/name --pr 123
```

Prove Map concurrency and sibling isolation without subscription spend or
GitHub writes. The default fixture succeeds and includes one committed
provider-model failure. Use `--expect-finalizer-failure` only to prove
finalizer-failure aggregation; that mode treats the failed execution as
success after verifying the failure state and cause:

```bash
go run ./cmd/reviewer hosted-fixture
go run ./cmd/reviewer hosted-fixture --expect-finalizer-failure
```

Hosted native processes run as UID 65532 with a closed environment. Fargate
still exposes the task credential endpoint at `169.254.170.2`; that residual
risk is documented in the architecture. Application compute scales to zero:
there is no ECS service, NAT gateway, or load balancer.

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
