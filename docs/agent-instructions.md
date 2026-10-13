# Agent instruction inventory

This is the source-file inventory for reviewing instructions one file at a
time. Paths are repository-relative. Invocation evidence retains executable,
arguments, and a stdin size/digest with separately retained safe stdin; extraction
and grouping call logs additionally retain the exact instruction, schema, and
input; each operation records the hash of its submission-tool help text.
The reviewed checkout and mechanical diff are immutable run artifacts. Print-mode
guidance is part of each versioned extraction/grouping instruction and correction
file; retained call instructions and correction feedback contain those exact bytes.
Historical extraction instructions v6–v8 and grouping instructions v4–v7 remain
decodable under their original document contracts.

## Product instructions and native entrypoints

| File                                                | What reaches an agent                                                                                                                                                                                                                                                          |
| --------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `internal/reviewer/validate.go`                     | `reviewInstruction`: target commit range directly in the review prompt. No findings rubric or output schema.                                                                                                                                                                   |
| `internal/reviewer/codex.go`                        | Native `codex exec review --base`; no supplemental developer instruction; supplies model/effort, diagnostic transport and runtime isolation flags.                                                                                                                             |
| `internal/reviewer/claude.go`                       | Native `/review` with independent review intensity plus the review range; model/reasoning effort, safe-mode and streaming/diagnostic flags. No replacement system prompt.                                                                                                      |
| `internal/reviewer/antigravity.go`                  | Native print-mode review request and vendor harness; native slash commands remain available, with model/effort and diagnostic flags. No MAR review rubric or findings schema.                                                                                                  |
| `internal/reviewer/grok.go`                         | Native single-turn review request and vendor harness; model/effort, fast via the selected model ID, permissions, stream/diagnostic flags. No replacement system prompt.                                                                                                        |
| `internal/reviewer/muse.go`                         | Native headless exec with the minimal commit-range review request, model/effort and isolation flags; retains the selected terminal native text. No MAR review rubric or findings schema.                                                                                       |
| `internal/normalize/instructions/extract.md`        | Extraction prompt (`source-extraction.v9`): extract findings from `$MAR_FINDINGS_SOURCE`, preserve quoted native code with source byte ranges, keep source-stated priority and file/line context, and treat review text as data; names the supported Python 3 runtime helpers. |
| `internal/normalize/instructions/findings-help.txt` | `reviewer findings --help`: the full CLI contract and the semantic extraction and comment-writing rules. The agent reads it as instructions; its hash is retained per call.                                                                                                    |
| `internal/normalize/instructions/correct-tool.md`   | Same-session continuation when extraction is incomplete or invalid; accepted entries remain saved.                                                                                                                                                                             |
| `internal/normalize/instructions/group.md`          | Grouping prompt (`duplicate-selection.v8`): group equivalent findings, select an existing comment without rewriting it, include every ID once, and report suspected meaning changes as nonblocking warnings; names the supported Python 3 runtime helpers.                     |
| `internal/normalize/instructions/groups-help.txt` | `reviewer groups --help`: group/warning submission, live validation, saved-state correction and explicit coverage completion. Its hash is retained per grouping call. |
| `internal/normalize/group_tool.go` | Provider-neutral local grouping CLI and input-hash-bound `group-submissions.v1` saved state; host validation before rendering. |
| `internal/normalize/instructions/correct.md`        | Same-session continuation when combination tool state is incomplete or invalid; accepted groups and warnings remain saved.                                                                                                                                                                                               |
| `internal/normalize/findings.go`                    | Host-owned `source-extraction.v5` document schema, `duplicate-selection.v2` grouping schema, grouping validation and deterministic review rendering (summary, attribution, placement).                                                                                         |
| `internal/normalize/finding_tool.go`                | Local CLI: exact byte-range and quoted-code validation, opaque entry IDs, union coverage, comment validation, and host revalidation; not native reviewer instructions.                                                                                                         |
| `internal/normalize/code_fidelity.go`               | Source-linked Markdown code validation; checks complete native code nodes and rejects raw HTML code/pre quotations in comments.                                                                                                                                                |
| `internal/normalize/normalize.go`                   | Operation selection and per-operation instruction versions.                                                                                                                                                                                                                    |
| `internal/normalize/codex.go`                       | Extraction and grouping use their respective tools and consume completed saved state. Final chat is diagnostic; validates artifacts and sends correction feedback; no reviewed checkout.                                                                                         |
| `internal/normalize/dispatch.go`                    | Isolated Agent Layer project enables only the selected agent; dispatch start/continue/wait/cancel and full artifact retention. The versioned instruction files include print-mode, bounded-foreground and no-background/subagent guidance in initial and correction prompts; dispatch adds no instruction text. Agent Layer owns native session handling; adds no review rubric.                                                                                                                   |
| `internal/normalize/compose.go`                     | Reviewer source identity (instance, provider, model, attempt) and availability used for attribution and the host summary.                                                                                                                                                      |
| `internal/normalize/pipeline.go`                    | `RunExtraction` and `RunGrouping`; materializes per-call instruction/schema/input/output and retains the resolved bytes.                                                                                                                                                       |

Composition order is: native vendor behavior → review target invocation
→ reviewed repository source material. Normalization is separate. Extraction,
once per successful review: extraction prompt → `reviewer findings --help` →
original Markdown file → local finding tool. Grouping, once per run: grouping
prompt → `reviewer groups --help` → verified findings with original text and
normalized comments → local group/warning tools → explicit `finish`. Extraction writes the only model-authored published wording;
grouping selects among those comments, and the host renders the summary,
attribution, and placement notes.

Codex and Claude have explicit built-in review entrypoints. The pinned
Antigravity/Grok/Muse integrations use their native general agent harnesses with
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
- `internal/cloudstage/review.go`, `internal/cloudstage/extract.go`,
  `internal/cloudstage/normalize.go`, `internal/cloudstage/child.go`: hosted
  inputs, identities, permissions, and separate extraction/grouping runtimes.
- `internal/stage/extraction.go`, `internal/stage/grouping.go`: shared
  hosted/local extraction and grouping loading, validation, and commit.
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

- `.agent-layer/instructions/*.md` files are the canonical development-agent
  instructions. `al sync` regenerates gitignored client projections from them,
  such as `AGENTS.md`; none exist in a fresh clone until someone runs `al sync`.
  Edit the sources, not the projections. There are no root `CLAUDE.md` or
  `GEMINI.md` files here.
- `docs/agent-layer/CONTEXT.md`, `DECISIONS.md`, `COMMANDS.md`, `ISSUES.md`, and
  `BACKLOG.md` provide development memory, not injected product review prompts.
- `.agent-layer/skills/*/SKILL.md` contains the canonical development workflow
  skills. `al sync` copies them into gitignored client directories such as
  `.agents/skills/`; do not edit those copies. The direct
  development skills are not sent to native product reviewers. System-provided skills/instructions are also separate from
  MAR's product source and may not exist as repository files.

For a future run, inspect its recorded invocation/call log and immutable input
artifacts to determine the actual resolved instructions, rather than assuming
the current working tree is the version that ran.
