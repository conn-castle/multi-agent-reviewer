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
| Manage commercial trial, seats, billing, and account removal | [Licensing and billing](installation.md#licensing-billing-and-account-lifecycle) |
| Apply a new release safely                                 | [Updates](installation.md#updates)                                  |
| Restore a limited provider and resume a review             | [Recovery](installation.md#recover-an-eligible-usage-limit-failure) |
| Uninstall MAR and remove retained AWS resources            | [Data retention and removal](installation.md#data-retention-and-removal) |
| Understand a failed or slow run                            | [Diagnostics](review-evidence.md)                                   |

- [Online user documentation](https://multiagentreviewer.com/docs) — guided onboarding, AWS setup, billing, and troubleshooting on `multiagentreviewer.com`.
- [Browser updates](browser-upgrades.md) — the six update steps, failure handling, and backups.
- [Move to ZIP Lambda functions](zip-lambda-migration.md) — the one-time operator move from container-image functions, GitHub App changes, and recovery.

## Understand and develop MAR

| Topic                                                  | Reference                                            |
| ------------------------------------------------------ | ---------------------------------------------------- |
| Workflow, state, security boundaries, and limitations  | [Architecture](architecture.md)                      |
| Security model and trust boundaries                    | [Security policy](../SECURITY.md)                    |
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

## Website, licensing, and data model

The public website ([multiagentreviewer.com](https://multiagentreviewer.com)),
[online documentation](https://multiagentreviewer.com/docs),
[Terms of Service](https://multiagentreviewer.com/terms),
[Privacy Policy](https://multiagentreviewer.com/privacy), browser AWS
installation, customer-hosted React dashboard, installation linking, Stripe
billing, **Disconnect**, and self-service **Delete MAR account** are
implemented. See [the licensing API specification](licensing-api.md) for the
canonical licensing status contract.

[Data design](data-design.md) describes what MAR retains, what it logs, and
how it makes review history queryable.

## Historical evidence

[Run retrospectives and investigations](history/README.md) preserve dated timing
tables, incident findings, and qualification observations. They are records of
those runs, not current installation instructions or proof of today's deployment.
Development-agent memory under `agent-layer/` is separate from software documentation.
