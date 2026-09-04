# Table of Contents

This file is the repository map. It lists the current sources of truth without
prescribing architecture or future structure.

## Start Here

- [`README.md`](README.md) — Product overview and current project status
- [`NORTH_STAR.md`](NORTH_STAR.md) — Product purpose and decision compass
- [`docs/architecture.md`](docs/architecture.md) — Logical system structure,
  boundaries, and deferred decisions
- [`TOC.md`](TOC.md) — This repository map

## Implemented application

- [`cmd/reviewer/main.go`](cmd/reviewer/main.go) — `demo-native` host command
  and the in-container `review` subcommand
- [`internal/reviewer/`](internal/reviewer/) — `Reviewer` interface, request and
  output validation, native process runner, and four provider adapters
- [`internal/demo/`](internal/demo/) — fixture materialization, Docker
  orchestration, manifests, and demo presentation
- [`docker/Dockerfile`](docker/Dockerfile) — provider-specific native CLI images
- [`docker/antigravity-project-secret.py`](docker/antigravity-project-secret.py)
  — host-side projection of the existing Antigravity Secret Service item
- [`fixtures/`](fixtures/) — checked-in base/head trees and reviewer-visible PR
  context for the native-review demo

## Agent Guidance and Memory

- [`AGENTS.md`](AGENTS.md) — Generated repository instructions; edit the Agent
  Layer sources rather than this projection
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
