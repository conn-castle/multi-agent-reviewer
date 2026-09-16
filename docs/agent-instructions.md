# Agent instruction inventory

This is the source-file inventory for reviewing instructions one file at a
time. Paths are repository-relative. Invocation evidence retains executable,
arguments, and a stdin size/digest with separately retained safe stdin; normalization
call logs additionally retain the exact instruction, schema, and input.
Prepared context and the reviewed checkout are immutable run artifacts.

## Product instructions and native entrypoints

| File | What reaches an agent |
| --- | --- |
| `internal/reviewer/validate.go` | `reviewInstruction`: target commit range, context location, read/no-publication boundaries. No findings rubric or output schema. |
| `internal/reviewer/codex.go` | Native `codex exec review --base`; target/context developer instruction, model/effort, diagnostic transport and runtime isolation flags. |
| `internal/reviewer/claude.go` | Native `/review` with independent review intensity plus target/context; model/reasoning effort, safe-mode and streaming/diagnostic flags. No replacement system prompt. |
| `internal/reviewer/antigravity.go` | Native print-mode review request and vendor harness; slash expansion disabled, model/effort and diagnostic flags. No MAR review rubric or findings schema. |
| `internal/reviewer/grok.go` | Native single-turn review request and vendor harness; model/effort, permissions, stream/diagnostic flags. No replacement system prompt. |
| `internal/prepare/context.go` | `writeREADME`: generated PR-context reading instructions and the source-file index. PR metadata, conversation, reviews, and code are source material, not trusted MAR instructions. |
| `internal/normalize/instructions/extract.md` | Dedicated extraction agent's purpose and local finding CLI instructions. |
| `internal/normalize/instructions/group.md` | Duplicate-selection instructions; preserves original representatives and every finding ID. |
| `internal/normalize/instructions/correct.md` | Same-session correction instructions for grouping JSON, with validator feedback. |
| `internal/normalize/instructions/correct-tool.md` | Same-session instructions for finishing or repairing saved CLI findings. |
| `internal/normalize/findings.go` | Host-generated `source-extraction.v3` artifact schema and `duplicate-selection.v1` grouping JSON schema; instructions are separate embedded files. |
| `internal/normalize/finding_tool.go` | Local CLI, source matching, ordering, completion, and host revalidation; not native reviewer instructions. |
| `internal/normalize/normalize.go` | Operation selection and combined retained instruction specification. |
| `internal/normalize/codex.go` | Extraction references Markdown and the finding tool; grouping references mounted input/schema files. Validates results and sends correction feedback; no reviewed checkout. |
| `internal/normalize/dispatch.go` | Isolated Agent Layer project, dispatch start/continue/wait/cancel, full artifact retention. Agent Layer owns native session handling; adds no review rubric. |
| `internal/normalize/compose.go` | Labeled source/input envelope, including requested provider/model/attempt and availability. |
| `internal/normalize/pipeline.go` | Materializes per-call instruction/schema/input/output and retains the resolved bytes. |

Composition order is: native vendor behavior → minimal target/context invocation
→ reviewed repository/context source material. Normalization is separate:
extraction instructions → original Markdown → local finding tool. Grouping uses
its separate instructions → retained findings and availability → required JSON schema.

Codex and Claude have explicit built-in review entrypoints. The pinned
Antigravity/Grok integrations use their native general agent harnesses with
the minimal review request; they do not have a MAR-authored review skill.
Vendor-owned internal/system prompts and native review implementation details
are not maintained by MAR and cannot be fully enumerated from this repository.
Their emitted diagnostics are retained where accessible; that does not imply
all internal prompts or reasoning are exposed.

Reviewed repositories may contain their own instruction files (for example
`AGENTS.md`, `CLAUDE.md`, or provider configuration). The immutable checkout is
the source of truth for those files. Whether a native mode reads them is
provider-owned behavior; isolation flags are listed in the adapter files above.
Do not claim that a particular file was read without emitted evidence.

## Transport and orchestration files, not additional review prompts

- `cmd/reviewer/main.go`: in-container review/normalization entrypoints.
- `internal/cloudstage/review.go`, `internal/cloudstage/normalize.go`,
  `internal/cloudstage/child.go`: hosted inputs, identities, permissions, and
  separate normalizer runtimes.
- `internal/reviewpr/run.go`, `internal/reviewpr/normalize.go`,
  `internal/containerrun/docker.go`, `internal/containerrun/names.go`: local
  container invocations, isolation, and model settings.
- `internal/reviewer/process.go`, `internal/reviewer/runtime.go`,
  `internal/reviewer/authstate.go`, `internal/reviewer/evidence.go`: child
  environment, credential projection, and safe diagnostic capture.
- `internal/cloudstage/auth.go`, `internal/cloudstage/claude_auth.go`,
  `internal/cloudstage/antigravity_auth.go`: native authentication invocations,
  not review instructions.
- `docker/Dockerfile`: pinned native versions and container execution environment.
- `schemas/normalized-review.v3.schema.json`: final host-rendered publication
  contract, not a native review rubric.
- `schemas/normalized-review-draft.v1.schema.json`,
  `schemas/finding-disposition.v1.schema.json`,
  `schemas/review-reconciliation.v1.schema.json`: historical contracts only;
  the new pipeline does not execute these operations.

## Development-agent instructions, separate from the product

- `.agent-layer/instructions/00_rules.md` and `01_memory.md` are canonical
  development-agent instructions. `AGENTS.md` is their generated projection
  in this checkout. There are no root `CLAUDE.md` or `GEMINI.md` files here.
- `docs/agent-layer/CONTEXT.md`, `DECISIONS.md`, `COMMANDS.md`, `ISSUES.md`, and
  `BACKLOG.md` provide development memory, not injected product review prompts.
- `.agents/skills/*/SKILL.md` contains development workflow skills. The direct
  PR 23 hardening implementation uses `implement/SKILL.md`; earlier implementation
  work also used dispatch and documentation research skills. These are not sent to native
  product reviewers. System-provided skills/instructions are also separate from
  MAR's product source and may not exist as repository files.
- `.agent-layer/tmp/write-plan.20260909-140000-review-evidence.*.md`,
  `.agent-layer/tmp/review-evidence-opus-plan-review.md`, and the final
  `.agent-layer/tmp/review-evidence-fable-review.md` implementation-review prompt are agent-only planning/review inputs,
  not product prompts. They remain private scratch artifacts.

For a future run, inspect its recorded invocation/call log and immutable input
artifacts to determine the actual resolved instructions, rather than assuming
the current working tree is the version that ran.
