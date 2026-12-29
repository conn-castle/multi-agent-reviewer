# Repository map

## Documentation

- [Product overview](README.md)
- [Documentation guide](docs/README.md)
- [Installation and updates](docs/installation.md)
- [Browser updates](docs/browser-upgrades.md)
- [Move to ZIP Lambda functions](docs/zip-lambda-migration.md)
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
- [Data design](docs/data-design.md)
- [Security policy](SECURITY.md)
- [License](LICENSE)
- [North Star](NORTH_STAR.md) — user-owned product direction

## Application

| Location                                                    | Responsibility                                                                                   |
| ----------------------------------------------------------- | ------------------------------------------------------------------------------------------------ |
| [cmd/reviewer](cmd/reviewer/)                               | Container stages (`review`, `normalize`, `cloud-stage`), submission tools (`findings`, `groups`), and `lifecycle-sql` |
| [cmd/review-index](cmd/review-index/)                       | Offline review-evidence indexer into `mar_index`                                                 |
| [cmd/management](cmd/management/)                           | Hosted dashboard entrypoint                                                                      |
| [cmd/webhook](cmd/webhook/)                                 | GitHub App webhook handler                                                                       |
| [cmd/review-status](cmd/review-status/)                     | Review status, Check reporting, and admission handlers                                           |
| [cmd/review-recorder](cmd/review-recorder/)                 | Event-driven ECS stop-report and execution-end recorder                                          |
| [cmd/package-lambdas](cmd/package-lambdas/)                 | Deterministic ZIP packages of the four Lambda programs                                           |
| [cmd/browser-install](cmd/browser-install/)                 | Customer-AWS installation, update and ZIP migration worker                                       |
| [cmd/package-browser-release](cmd/package-browser-release/) | Browser release artifact and manifest packager                                                   |
| [internal/management](internal/management/)                 | GitHub sign-in, account connections, reviewer settings, access management                        |
| [internal/githubonboarding](internal/githubonboarding/)     | Browser setup, GitHub App connection, installer workflow and GitHub readiness                    |
| [internal/managementconfig](internal/managementconfig/)     | Dashboard sign-in configuration in Parameter Store, shared by setup and management               |
| [internal/install](internal/install/)                       | Release validation, AWS checks, image copying, guarded installation/update                       |
| [internal/prepare](internal/prepare/)                       | Trusted PR snapshot, checkout sanitization, diff and manifest                                    |
| [internal/reviewer](internal/reviewer/)                     | Five native provider adapters and process/evidence handling                                      |
| [internal/findings](internal/findings/)                     | Normalize and Consolidate, source validation, and deterministic rendering                        |
| [internal/stage](internal/stage/)                           | Shared immutable handoffs for container stage execution                                          |
| [internal/cloudstage](internal/cloudstage/)                 | Production stage entrypoints and native login tasks                                              |
| [internal/hosted](internal/hosted/)                         | Execution input construction and deployed configuration readers                                  |
| [internal/authhandoff](internal/authhandoff/)               | Attempt-bound encrypted browser login handoff                                                    |
| [internal/githubapp](internal/githubapp/)                   | GitHub App JWT and installation tokens                                                           |
| [internal/githubcli](internal/githubcli/)                   | Credential-safe GitHub CLI calls                                                                 |
| [internal/publish](internal/publish/)                       | Artifact revalidation, history, publication and reconciliation                                   |
| [internal/postgres](internal/postgres/)                     | Embedded SQL schema, forward-only migrations, and transactional history                          |
| [internal/artifacts](internal/artifacts/)                   | Immutable S3 upload and verified download                                                        |
| [internal/resultframe](internal/resultframe/)               | Gzip and JSON framing shared by the stage result objects                                         |
| [infrastructure](infrastructure/)                           | CDK stacks (`stack.ts` with `network`, `storage`, `tasks`, `workflow`, `management`, plus `lifecycle.ts` and `release.ts`), publisher template, and tests |
| [website](website/)                                         | Public site, `/docs`, account workspace, licensing API, Stripe billing, and dashboard bundle     |
| [schemas](schemas/)                                         | Versioned artifact and output contracts                                                          |
| [docker/Dockerfile](docker/Dockerfile)                      | Pinned `runtime-base` and `trusted` image targets                                                |
| [scripts](scripts/)                                         | Qualification, diagnostics, packaging, upgrade, and uninstall (`uninstall.mjs`) tooling          |

## Development-agent configuration

- [.agent-layer/instructions](.agent-layer/instructions/) — instruction sources;
  repository conventions belong in `04_conventions.md`. Only the owner may edit `NORTH_STAR.md`.
- [.agent-layer/skills](.agent-layer/skills/) — canonical workflow skills.
- `.agent-layer/tmp/` — ignored agent-only plans, prototypes and investigation artifacts.

Run `al sync` to generate client instruction/skill projections. Generated client
files and development memory are not additional product-review prompts.
