# Table of Contents

This file is the repository map. It lists the current sources of truth without
prescribing architecture or future structure.

## Start Here

- [`README.md`](README.md) — Product overview and current project status
- [`NORTH_STAR.md`](NORTH_STAR.md) — Product purpose and decision compass
- [`docs/installation.md`](docs/installation.md) — Packaged CLI installation, AWS prerequisites, and verification
- [`docs/architecture.md`](docs/architecture.md) — Logical system structure,
  boundaries, and deferred decisions
- [`docs/review-evidence.md`](docs/review-evidence.md) — Retention, redaction, completeness, and latency interpretation
- [`docs/review-qualification.md`](docs/review-qualification.md) — Local integration, native and end-to-end readiness gates independent of releases
- [`docs/review-hardening-incident-2026-09-09.md`](docs/review-hardening-incident-2026-09-09.md) — PR 23 incident evidence, unresolved failures, and hardening planning handoff
- [`docs/review-hardening-solutions-2026-09-09.md`](docs/review-hardening-solutions-2026-09-09.md) — Per-issue hardening proposals, acceptance criteria, and resolved publication policy
- [`docs/review-hardening-implementation-2026-09-09.md`](docs/review-hardening-implementation-2026-09-09.md) — Implemented dispositions, verification and remaining live qualification gates
- [`docs/agent-instructions.md`](docs/agent-instructions.md) — Product and development-agent instruction-file inventory
- [`docs/container-stages.md`](docs/container-stages.md) — Container invocation,
  credentials, permissions, and stage handoffs
- [`TOC.md`](TOC.md) — This repository map

## Implemented application

- [`cmd/mar/`](cmd/mar/) — Self-contained release installer and hosted verification CLI
- [`cmd/management/`](cmd/management/) — Hosted management Lambda entrypoint
- [`internal/management/`](internal/management/) — GitHub sign-in, username access grants, sessions, and embedded access page
- [`internal/install/`](internal/install/) — Release validation, account checks, image copying, and CloudFormation installation
- [`scripts/package-release.mjs`](scripts/package-release.mjs) — Versioned binary archives with embedded release assets and checksums
- [`scripts/package-release-privacy.mjs`](scripts/package-release-privacy.mjs) — Release package privacy gate run before and after image pushes
- [`cmd/reviewer/main.go`](cmd/reviewer/main.go) — `review-pr`, `finalize`,
  `demo-native`, `hosted-start`, `hosted-auth`, `hosted-fixture`, `cloud-stage`, and the in-container
  `review` and `normalize` subcommands
- [`internal/reviewer/`](internal/reviewer/) — `Reviewer` interface, request and
  output validation, native process runner, and four provider adapters
- [`internal/normalize/`](internal/normalize/) — `Normalizer` interface, Codex
  adapter, source-linked extraction and normalization, duplicate selection, diff placement, and JSON
  contract validation
- [`internal/prepare/`](internal/prepare/) — trusted GitHub PR snapshot
  preparation, checkout sanitization, and archive packing
- [`internal/artifacts/`](internal/artifacts/) — immutable S3 upload and
  verified download
- [`internal/reviewpr/`](internal/reviewpr/) — `review-pr` orchestration,
  review preview, and run-scoped finalization
- [`internal/stage/`](internal/stage/) — shared immutable S3 consume/commit
  logic for provider, per-reviewer extraction, and grouping attempts
- [`internal/cloudstage/`](internal/cloudstage/) — production prepare, review,
  extract, normalize (grouping), finalize, auth, and fixture-prepare container entrypoints
- [`internal/hosted/`](internal/hosted/) — live/fixture starters, fixture
  verdict verification against committed artifacts, native login,
  overlapping-execution preflight, and hosted outputs contract
- [`internal/authhandoff/`](internal/authhandoff/) — encrypted, attempt-scoped
  SSM checkpoint/response transport for hosted native login
- [`infrastructure/`](infrastructure/) — TypeScript CDK app, template tests,
  and Standard Step Functions definition
- [`internal/githubapp/`](internal/githubapp/) — GitHub App JWT and
  installation-token minting used by prepare and finalize
- [`internal/finalize/`](internal/finalize/) — trusted S3 revalidation,
  PostgreSQL recording, and GitHub publication
- [`internal/postgres/`](internal/postgres/) — embedded SQL schema, pool, and
  transactional history writes
- [`internal/githubcli/`](internal/githubcli/) — credential-safe `gh api`
  runner used by preparation and publication
- [`internal/manifests/`](internal/manifests/) — shared attempt-manifest types
  and strict decode/validation
- [`internal/failure/`](internal/failure/) — MAR-authored failure messages that
  are safe for logs and stage outcomes
- [`internal/logctx/`](internal/logctx/) — JSON `slog` handler that adds
  context-carried correlation IDs to every record
- [`compose.yaml`](compose.yaml) — local PostgreSQL service
- [`compose.qualification.yaml`](compose.qualification.yaml) — isolated test-only PostgreSQL and S3 emulator
- [`scripts/qualify.mjs`](scripts/qualify.mjs) — candidate qualification commands and retained result reports
- [`internal/containerrun/`](internal/containerrun/) — local provider and
  normalizer container execution, auth projection, image names, and model
  selections
- [`internal/demo/`](internal/demo/) — fixture materialization, demo
  orchestration, manifests, and presentation
- [`schemas/`](schemas/) — language-neutral run, provider-attempt, normalized
  review, disposition, reconciliation, and aggregate normalization-attempt
  manifest contracts
- [`docker/Dockerfile`](docker/Dockerfile) — trusted stage image and
  provider-specific native CLI images
- [`docker/antigravity-project-secret.py`](docker/antigravity-project-secret.py)
  — host-side projection of the existing Antigravity Secret Service item
- [`fixtures/`](fixtures/) — checked-in base/head trees and reviewer-visible PR
  context for the native-review demo

## Agent Guidance and Memory

- [`AGENTS.md`](AGENTS.md) — Generated, gitignored repository instructions
  created by `al sync`; edit the Agent Layer sources rather than this projection
- [`docs/agent-layer/CONTEXT.md`](docs/agent-layer/CONTEXT.md) — Durable project
  context and lessons
- [`docs/agent-layer/DECISIONS.md`](docs/agent-layer/DECISIONS.md) —
  Future-guiding rationale not recoverable from architecture or implementation
- [`docs/agent-layer/COMMANDS.md`](docs/agent-layer/COMMANDS.md) — Canonical
  development commands
- [`docs/agent-layer/ISSUES.md`](docs/agent-layer/ISSUES.md) — Verified deferred
  engineering problems
- [`docs/agent-layer/BACKLOG.md`](docs/agent-layer/BACKLOG.md) — Unscheduled
  user-visible work

## Agent Layer Instruction Sources

- [`.agent-layer/instructions/00_rules.md`](.agent-layer/instructions/00_rules.md)
  — Project working rules
- [`.agent-layer/instructions/01_memory.md`](.agent-layer/instructions/01_memory.md)
  — Project memory guidance
- [`.agent-layer/instructions/02_release-policy.md`](.agent-layer/instructions/02_release-policy.md)
  — Release approval and CLI freshness policy
- [`.agent-layer/instructions/03_dispatch-completion.md`](.agent-layer/instructions/03_dispatch-completion.md)
  — External dispatch completion requirements
