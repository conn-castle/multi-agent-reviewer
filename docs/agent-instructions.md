# Agent instruction inventory

This is the source-file inventory for reviewing instructions one file at a
time. Paths are repository-relative. Invocation evidence retains executable,
arguments, and a stdin size/digest with separately retained safe stdin; normalization
and consolidation call logs additionally retain the exact instruction, schema, and
input; each operation records the hash of its submission-tool help text.
The reviewed checkout and mechanical diff are immutable run artifacts. Print-mode
guidance is part of each versioned Normalize and Consolidate instruction and correction
file; retained call instructions and correction feedback contain those exact bytes.
Only the current normalization and consolidation instruction versions are decodable.

## Product instructions and native entrypoints

| File                                                | What reaches an agent                                                                                                                                                                                                                                                                                                                                                            |
| --------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `internal/reviewer/validate.go`                     | `reviewInstruction`: target commit range directly in the review prompt. No findings rubric or output schema.                                                                                                                                                                                                                                                                     |
| `internal/reviewer/codex.go`                        | Native `codex exec review --base`; no supplemental developer instruction; supplies model/effort, diagnostic transport and runtime isolation flags.                                                                                                                                                                                                                               |
| `internal/reviewer/claude.go`                       | Native `/review` with independent review intensity plus the review range; model/reasoning effort, safe-mode and streaming/diagnostic flags. No replacement system prompt.                                                                                                                                                                                                        |
| `internal/reviewer/antigravity.go`                  | Native print-mode review request and vendor harness; native slash commands remain available, with model/effort and diagnostic flags. No MAR review rubric or findings schema.                                                                                                                                                                                                    |
| `internal/reviewer/grok.go`                         | Native single-turn review request and vendor harness; model/effort, fast via the selected model ID, permissions, stream/diagnostic flags. No replacement system prompt.                                                                                                                                                                                                          |
| `internal/reviewer/muse.go`                         | Native headless exec with the minimal commit-range review request, model/effort and isolation flags; retains the selected terminal native text. No MAR review rubric or findings schema.                                                                                                                                                                                         |
| `internal/findings/instructions/normalize.md`       | Normalize prompt (`source-extraction.v9`): extract findings from `$MAR_FINDINGS_SOURCE`, preserve quoted native code with source byte ranges, keep source-stated priority and file/line context, and treat review text as data; names the supported Python 3 runtime helpers.                                                                                                    |
| `internal/findings/instructions/findings-help.txt`  | `reviewer findings --help`: the full CLI contract and the finding normalization and comment-writing rules. The agent reads it as instructions; its hash is retained per call.                                                                                                                                                                                                    |
| `internal/findings/instructions/correct-tool.md`    | Same-session continuation when normalization is incomplete or invalid; accepted entries remain saved.                                                                                                                                                                                                                                                                            |
| `internal/findings/instructions/consolidate.md`     | Consolidate prompt (`duplicate-selection.v8`): group equivalent findings, select an existing comment without rewriting it, include every ID once, and report suspected meaning changes as nonblocking warnings; names the supported Python 3 runtime helpers.                                                                                                                    |
| `internal/findings/instructions/groups-help.txt`    | `reviewer groups --help`: group/warning submission, live validation, saved-state correction and explicit coverage completion. Its hash is retained per consolidation call.                                                                                                                                                                                                       |
| `internal/findings/group_tool.go`                   | Provider-neutral local consolidation CLI and input-hash-bound `group-submissions.v1` saved state; host validation before rendering.                                                                                                                                                                                                                                              |
| `internal/findings/instructions/correct.md`         | Same-session continuation when consolidation tool state is incomplete or invalid; accepted groups and warnings remain saved.                                                                                                                                                                                                                                                     |
| `internal/findings/findings.go`                     | Host-owned `source-extraction.v5` document schema, `duplicate-selection.v2` consolidation schema, consolidation validation and deterministic review rendering (summary, attribution, placement).                                                                                                                                                                                 |
| `internal/findings/finding_tool.go`                 | Local CLI: exact byte-range and quoted-code validation, opaque entry IDs, union coverage, comment validation, and host revalidation; not native reviewer instructions.                                                                                                                                                                                                           |
| `internal/findings/code_fidelity.go`                | Source-linked Markdown code validation; checks complete native code nodes and rejects raw HTML code/pre quotations in comments.                                                                                                                                                                                                                                                  |
| `internal/findings/operations.go`                   | Operation selection and per-operation instruction versions.                                                                                                                                                                                                                                                                                                                      |
| `internal/findings/codex.go`                        | Normalization and consolidation use their respective tools and consume completed saved state. Final chat is diagnostic; validates artifacts and sends correction feedback; no reviewed checkout.                                                                                                                                                                                 |
| `internal/findings/dispatch.go`                     | Isolated Agent Layer project enables only the selected agent; dispatch start/continue/wait/cancel and full artifact retention. The versioned instruction files include print-mode, bounded-foreground and no-background/subagent guidance in initial and correction prompts; dispatch adds no instruction text. Agent Layer owns native session handling; adds no review rubric. |
| `internal/findings/compose.go`                      | Reviewer source identity (instance, provider, model, attempt) and availability used for attribution and the host summary.                                                                                                                                                                                                                                                        |
| `internal/findings/pipeline.go`                     | Materializes per-call instruction/schema/input/output and retains the resolved bytes.                                                                                                                                                                                                                                                                                            |

Composition order is: native vendor behavior → review target invocation
→ reviewed repository source material. Normalize runs separately,
once per successful review, with the normalization prompt → `reviewer findings --help` →
original Markdown file → local finding tool. Consolidate runs once per review run with the consolidation
prompt → `reviewer groups --help` → verified findings with original text and
normalized comments → local group/warning tools → explicit `finish`. Normalize writes the only model-authored published wording;
Consolidate selects among those comments, and the host renders the summary,
attribution, and placement notes.

Codex and Claude have explicit built-in review entrypoints. The pinned
Antigravity/Grok/Muse integrations use their native general agent harnesses with
the minimal review request; they do not have a MAR-authored review skill.
Vendor-owned internal/system prompts and native review implementation details
are not maintained by MAR and cannot be fully enumerated from this repository.
Their emitted diagnostics are retained where accessible; that does not imply
all internal prompts or reasoning are exposed.

## Repository instructions during Review

Native reviewers run inside the immutable Git checkout. MAR limits automatic
instruction loading with the [pinned CLIs](../internal/install/native-tools.json).
Reviewers can still read these files and review their diffs. Check retained
execution evidence before claiming a reviewer read a particular file.

| Provider | Native controls | Effect in the pinned version |
| --- | --- | --- |
| Claude `2.1.347` | `--safe-mode`, `--setting-sources ""`, `--mcp-config '{"mcpServers":{}}'`, `--strict-mcp-config` | Keeps built-in `/review` and OAuth. Skips root and nested `CLAUDE.md` (including on file reads), `CLAUDE.local.md`, `AGENTS.md` via `cc-plugin-agents-md`, `.claude/CLAUDE.md`, project rules, skills, commands, settings and hooks. |
| Codex `0.177.4` | `-c project_doc_max_bytes=0`, `-c skills.include_instructions=false`, `--ignore-user-config`, `--ignore-rules` | Skips root and nested `AGENTS.md` and `AGENTS.override.md`, user config, untrusted `.codex/config.toml` and exec policy rules. Omitting `<skills_instructions>` removes both repository skills (`.agents/skills/`, `.codex/skills/`) and bundled system skills from the prompt. |
| Grok `1.0.112` | `GROK_FOLDER_TRUST=1`, `GROK_MEMORY=0`, fresh `GROK_HOME`, no `--trust` | Enforces folder trust and leaves the checkout untrusted. Skips `AGENTS.md`, `Agents.md`, `AGENT.md`, `CLAUDE.md`, `Claude.md`, `CLAUDE.local.md`, `.claude/CLAUDE*.md`, Grok, Claude and Cursor rules, project skills, commands, hooks, MCP servers, `.grok/config.toml`, `.claude/settings*.json` and `.envrc`. |
| Muse `1.4.28-R10562.1` | `--disable-approval`, `--disable-sandbox`, `--no-foreign-personal-context`, no `--yolo` or `--trust-workspace` | Runs unattended with the workspace untrusted. Skips `AGENTS.md`, `CLAUDE.md`, `.claude/CLAUDE.md`, `.agents/skills/`, `.claude/skills/` and `.mcp.json`. |
| Antigravity `1.5.30-6546581994995712` | No verified suppression control | Still loads `AGENTS.md`, `GEMINI.md`, `.agents/rules/`, `.agent/rules/` and `.agents/skills/`. Discovery continued with `--disable-slash-commands`, `--new-project`, `trustedWorkspaces: []` or `acp --include-default-customizations=false`. MAR keeps native slash commands available. |

## Transport and orchestration files, not additional review prompts

- `cmd/reviewer/main.go`: in-container Review, Normalize, and Consolidate entrypoints.
- `internal/cloudstage/review.go`, `internal/cloudstage/normalize.go`,
  `internal/cloudstage/consolidate.go`, `internal/cloudstage/child.go`: hosted
  inputs, identities, permissions, and separate Normalize and Consolidate runtimes.
- `internal/stage/normalize.go`, `internal/stage/consolidate.go`: shared
  normalization and consolidation loading, validation, and commit.
- `internal/reviewer/process.go`, `internal/reviewer/runtime.go`,
  `internal/reviewer/authstate.go`, `internal/reviewer/evidence.go`: child
  environment, credential projection, and safe diagnostic capture.
- `internal/cloudstage/auth.go`, `internal/cloudstage/claude_auth.go`,
  `internal/cloudstage/antigravity_auth.go`: native authentication invocations,
  not review instructions.
- `docker/Dockerfile`: pinned native versions and container execution environment.
- `schemas/normalized-review.v3.schema.json`: final host-rendered publication
  contract, not a native review rubric.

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
