# Multi-Agent Reviewer

> Cloud-based pull request review by the agents you already pay for.

Multi-Agent Reviewer runs independent reviews from OpenAI, Anthropic, Google,
and xAI agents using the user's existing agent subscriptions. It brings those
reviews into one workflow so developers get multiple perspectives without
paying for a separate subscription to another review service.

The current local increment prepares one real GitHub pull request into an
immutable, checksummed S3 snapshot and runs the four native reviewers against
identical verified copies of that input. Normalization, PostgreSQL, GitHub
publication, and AWS infrastructure definition are not implemented yet. The
fixture-based `demo-native` command remains available as a cheap diagnostic.

## Product Principles

- Use each provider's native agent harness and built-in review mode where one
  exists, with only the minimal review instruction needed otherwise.
- Preserve independent reviewer perspectives instead of blending agents into a
  single review process.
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
database, sibling, or metered API-key credentials.

### Local development models

Local development uses the lowest-cost requested native selections by default:

| Agent | Native CLI model identifier | Reasoning effort |
|---|---|---|
| Codex | `gpt-5.6-luna` | `low` |
| Claude | `sonnet` | `low` |
| Grok | `grok-4.6` | `low` |
| Antigravity | `gemini-3.8-flash-low` | `low` |

These defaults apply to local reviews and other model-assisted development
stages. The initial local normalizer will therefore use Codex with
`gpt-5.6-luna` and `low` reasoning. Targeted compatibility or quality tests may
override a selection explicitly; production model policy is a separate concern.

## Review a GitHub pull request

From the repository root, with Docker, `gh` authentication, an AWS Region, and
a pre-provisioned development S3 bucket:

```bash
go run ./cmd/reviewer review-pr --repo owner/name --pr 123 --bucket your-dev-bucket
```

The command validates GitHub authentication, the AWS Region, and bucket access
before creating a run. It then prepares one credential-free snapshot, uploads
it immutably to `runs/{run_id}/...` (writing `run-manifest.json` last), and
gives every selected provider its own verified S3 download of that same input.
Use `--providers codex,grok` to run a subset. Do not use a pull request in this
repository as the example; choose an external test PR.

The command prints the run ID, S3 prefix, local run directory, and every
provider outcome. It returns nonzero when preparation, S3 handoff, or the
selected-provider aggregate fails.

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
credentials into a reviewer process.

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
