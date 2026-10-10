# Repository map

## Documentation

- [Product overview](README.md)
- [Documentation guide](docs/README.md)
- [Installation and updates](docs/installation.md)
- [Architecture](docs/architecture.md)
- [Development and releases](docs/development.md)
- [Diagnostics](docs/review-evidence.md)
- [Qualification](docs/review-qualification.md)
- [CLI upgrades](docs/cli-upgrades.md)
- [Container contracts](docs/container-stages.md)
- [Agent instruction inventory](docs/agent-instructions.md)
- [Branding](docs/branding.md)
- [Proposed user experience](docs/user-experience.md)
- [Account and installation implementation plan](docs/account-and-installation-plan.md)
- [Customer-installation licensing API specification](docs/licensing-api.md)
- [Historical reports](docs/history/README.md)
- [North Star](NORTH_STAR.md) — user-owned product direction

## Application

| Location                                      | Responsibility                                                              |
| --------------------------------------------- | --------------------------------------------------------------------------- |
| [cmd/mar](cmd/mar/)                           | Packaged installer, GitHub connection, access recovery, hosted verification |
| [cmd/reviewer](cmd/reviewer/)                 | Local orchestration, container stages, native diagnostics, hosted commands  |
| [cmd/management](cmd/management/)             | Hosted dashboard entrypoint                                                 |
| [internal/management](internal/management/)   | GitHub sign-in, account connections, reviewer settings, access management   |
| [internal/install](internal/install/)         | Release validation, AWS checks, image copying, guarded installation/update  |
| [internal/prepare](internal/prepare/)         | Trusted PR snapshot, checkout sanitization, diff and manifest               |
| [internal/reviewer](internal/reviewer/)       | Five native provider adapters and process/evidence handling                 |
| [internal/normalize](internal/normalize/)     | Codex extraction, duplicate selection, validation, deterministic rendering  |
| [internal/stage](internal/stage/)             | Shared immutable handoffs for local and hosted execution                    |
| [internal/cloudstage](internal/cloudstage/)   | Production stage entrypoints and native login tasks                         |
| [internal/reviewpr](internal/reviewpr/)       | Local review orchestration and finalization                                 |
| [internal/hosted](internal/hosted/)           | Hosted starters, fixture verification, login and deployment outputs         |
| [internal/authhandoff](internal/authhandoff/) | Attempt-bound encrypted browser login handoff                               |
| [internal/githubapp](internal/githubapp/)     | GitHub App JWT and installation tokens                                      |
| [internal/githubcli](internal/githubcli/)     | Credential-safe GitHub CLI calls                                            |
| [internal/finalize](internal/finalize/)       | Artifact revalidation, history, publication and reconciliation              |
| [internal/postgres](internal/postgres/)       | Embedded SQL schema and transactional history                               |
| [internal/artifacts](internal/artifacts/)     | Immutable S3 upload and verified download                                   |
| [infrastructure](infrastructure/)             | CDK resources, workflow and infrastructure tests                            |
| [schemas](schemas/)                           | Versioned artifact and output contracts                                     |
| [docker/Dockerfile](docker/Dockerfile)        | Explicit native/runtime pins and image targets                              |
| [scripts](scripts/)                           | Qualification, diagnostics, packaging and upgrade tooling                   |

## Development-agent configuration

- [.agent-layer/instructions](.agent-layer/instructions/) — instruction sources;
  repository conventions belong in `04_conventions.md`. `NORTH_STAR.md` and
  `00_rules.md` are user-owned and must not be edited by agents.
- [.agent-layer/skills](.agent-layer/skills/) — canonical workflow skills.
- [docs/agent-layer](docs/agent-layer/) — durable development context and work lists.
- `.agent-layer/tmp/` — ignored agent-only plans, prototypes and investigation artifacts.

Run `al sync` to generate client instruction/skill projections. Generated client
files and development memory are not additional product-review prompts.
