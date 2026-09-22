# Bundled CLI upgrade gate

Every PR and release checks the Dockerfile pins for Codex, Claude, Antigravity,
Grok, Agent Layer and GitHub CLI against their official current release feeds.
Already-current pins pass without an artificial bump. A failed lookup fails the
gate, rather than treating an unknown version as current. Antigravity's build ID
is included. This checks versions and artifact URL consistency; it does not
replace checksum verification, native qualification, or integration tests.

A human may apply `bypass-cli-upgrade` to the PR to explicitly waive freshness.
CI trusts label presence, not actor identity. Agents must not apply it. Adding or
removing the label reruns the PR gate; other tests are never bypassed. The release
gate accepts the label only from a merged PR whose merge commit is exactly the
tagged commit. Direct tags without such a PR must pass freshness normally.
Release checks query upstream again: a newer release after PR CI can block
publication. A bypass waives only this freshness gate, including lookup failures.

The active `Require all PR CI` ruleset on `main` requires `local-integration` and
`CLI upgrades` from GitHub Actions, tested against the latest base branch, with
no bypass actors. New PR CI jobs must also be added to the required-check list;
GitHub does not automatically require newly added jobs. The workflow itself does
not change repository protection settings. Checks run before publishing any
release image. No installer or upstream executable runs during freshness checks.

Pins and checksums remain explicit in `docker/Dockerfile`; runtime auto-updates
stay disabled. Update related CI tool pins when changing Agent Layer. Qualify
updated commands and images before shipping; a fresh version is not proof that
a native defect is fixed.

Sources used by `scripts/check-cli-upgrades.mjs`: npm's Codex `latest` metadata,
Claude's native installer `latest` feed, Antigravity's Linux amd64 updater
manifest, Grok's `stable` feed, and GitHub's latest non-prerelease endpoints for
Agent Layer and GitHub CLI. These are live inputs; tests supply representative
responses locally without network access.
