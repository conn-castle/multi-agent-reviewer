# Documentation

Multi-Agent Reviewer runs independent, subscription-backed AI reviews in your
AWS account and publishes one consolidated review in GitHub. This guide describes
the current software; proposed behavior is labeled separately.

## Use MAR

| Task                                                       | Guide                                                               |
| ---------------------------------------------------------- | ------------------------------------------------------------------- |
| Choose AWS accounts and set up installer access            | [Recommended AWS setup](installation.md#recommended-aws-setup)      |
| Install, connect accounts, and run the first review        | [Installation](installation.md)                                     |
| Configure reviewers, inheritance, and automatic follow-ups | [Review settings](installation.md#configure-reviews)                |
| Apply a new release safely                                 | [Updates](installation.md#updates)                                  |
| Restore a limited provider and resume a review             | [Recovery](installation.md#recover-an-eligible-usage-limit-failure) |
| Understand a failed or slow run                            | [Diagnostics](review-evidence.md)                                   |

- [Browser updates](browser-upgrades.md) — the six update steps, failure handling, backups and the one-time switch for older installations.

## Understand and develop MAR

| Topic                                                  | Reference                                            |
| ------------------------------------------------------ | ---------------------------------------------------- |
| Workflow, state, security boundaries, and limitations  | [Architecture](architecture.md)                      |
| Local development, diagnostics, and release production | [Development](development.md)                        |
| Container inputs, credentials, privileges, and outputs | [Container stages](container-stages.md)              |
| Native entrypoints and normalization instructions      | [Agent instruction inventory](agent-instructions.md) |
| What each test gate proves and how to run it           | [Qualification](review-qualification.md)             |
| Upstream CLI freshness and release policy              | [CLI upgrades](cli-upgrades.md)                      |
| Product artwork                                        | [Branding](branding.md)                              |
| Source and instruction locations                       | [Repository map](../TOC.md)                          |

Some optional qualification gates and local Muse diagnostic mirroring have
[known limitations](review-qualification.md#known-gate-limitations). Hosted task
roles also have [broader authority than individual run requests](architecture.md#trust-and-credentials).
These are stated limits, not guarantees provided by the documentation.

## Current and planned experience

[User experience design](user-experience.md) records the agreed direction and
open design work for multiagentreviewer.com, browser installation, licensing,
Clerk sign-in, and Stripe billing. The public website, account workspace,
installation linking, and account-wide original trial storage are implemented,
deployed, and qualified; see [website/](../website/README.md). AWS browser
installation, dashboard redesign, Stripe billing, and review admission remain
subsequent work. The [implementation plan](account-and-installation-plan.md)
maps those remaining delivery and validation gates; the
[licensing API specification](licensing-api.md) distinguishes implemented
linking and trial storage from remaining Stripe access states and review admission.

[Data design](data-design.md) is the agreed target for what MAR keeps as data,
what it logs, and how review history becomes queryable. It is not yet
implemented.

## Historical evidence

[Run retrospectives and investigations](history/README.md) preserve dated timing
tables, incident findings, and qualification observations. They are records of
those runs, not current installation instructions or proof of today's deployment.
Development-agent memory under `agent-layer/` is separate from software documentation.
