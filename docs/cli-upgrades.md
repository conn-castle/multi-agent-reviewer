# Bundled CLI upgrade gate

Every PR, push to a branch other than `main`, and release checks the Dockerfile and `internal/install/native-tools.json` pins for Codex, Claude, Antigravity,
Grok, Muse, Agent Layer and GitHub CLI against their official current release feeds.
Already-current pins pass without an artificial bump. A failed lookup fails the
gate, rather than treating an unknown version as current. Antigravity's build ID
is included. This checks versions and artifact URL consistency; it does not
replace checksum verification, native qualification, or integration tests.

A human may apply `bypass-cli-upgrade` to the PR to explicitly waive freshness.
CI trusts label presence, not actor identity. Agents must not apply it. Adding or
removing the label reruns the PR gate; other tests are never bypassed. The release
gate accepts the label only from a merged PR whose merge commit is exactly the
tagged commit. Branch pushes cannot use a waiver; direct tags without such a PR
must pass freshness normally.
Release checks query upstream again: a newer release after PR CI can block
publication. A bypass waives only stale or unverified CLIs, including lookup
failures. It never waives a malformed, duplicate or missing Dockerfile and `internal/install/native-tools.json` pin
(`invalid_pin`) or a download URL that does not match its pinned version
(`pin_mismatch`); those always fail.

`scripts/check-cli-upgrades.mjs` writes one JSON line per result on stderr, with
`level`, a stable `msg` and the correlation fields `run_id`, `run_attempt`,
`event`, `ref`, `sha`, and for PRs `pr` and `head_sha`. Freshness always runs
first and logs one `cli_freshness` record per CLI (`cli`, `pinned`, `latest`,
`reason`, and `detail`, `http_status`, `host` or `code` for failures). The bypass
label is looked up only when a CLI is not current. The run ends with one summary:
`cli_freshness_passed`, `cli_freshness_waived` (with `waiver_pr`, `waiver_sha`
and the `stale` and `unverified` CLIs), `cli_freshness_failed`, or
`cli_bypass_lookup_failed`. Reasons are `current`, `stale`, `lookup_http`,
`lookup_network`, `lookup_timeout`, `invalid_metadata`, `invalid_pin`,
`pin_mismatch`, `invalid_event`, `pr_head_changed`, `unsupported_event`,
`not_current`, and `unexpected_error`. Each upstream request has a 30-second
budget. Upstream response bodies and network error text are never logged.

Repository policy requires the `Require all PR CI` ruleset on `main` to require
all PR CI jobs, including `local-integration` and `CLI upgrades`, without weakening
checks to merge failures. These names come from the workflows; verify the live
ruleset when changing required jobs. New PR CI jobs must also be added to the required-check list;
GitHub does not automatically require newly added jobs. The workflow itself does
not change repository protection settings.

Only `pull_request` runs earn the required `CLI upgrades` context. Pushes to
branches other than `main` use `CLI upgrades (push)`, which is branch qualification, not a
PR CI job. It is intentionally not required and must not be added to the ruleset:
requiring it would nullify the human PR exception. It cannot satisfy the required
PR context. Branch pushes still cannot use a waiver and fail for stale or
unverified CLIs. Those failures remain visible even when the required PR checks pass.
A PR's required `local-integration` context comes from the Tests run for the
push of its head. Pushes to `main` trigger neither Tests nor CLI upgrades.
A branch push alone cannot earn all required checks before a direct `main`
update. PR freshness evaluates the merge ref; its success does not certify a
different head tree. Direct updates must still satisfy the strict checks and
fast-forward protection.

Checks run before publishing any release image. No installer or upstream
executable runs during freshness checks. The release reuses a Tests push run only
if it passed every qualification part and the combined coverage check in one
attempt for the same Git tree. Validation records reuse in the job summary and
a receipt artifact. On the reuse path, the publishing job rechecks the live RDS
CA bundle before authenticating to AWS. If the lookup cannot prove full
qualification or the receipt cannot be uploaded, the release calls Tests to run
every part.

Pins and checksums remain explicit in `docker/Dockerfile` and `internal/install/native-tools.json`; runtime auto-updates
stay disabled. Verify vendor-published integrity where available (Codex npm
SHA-512, Claude platform SHA-256, Antigravity updater SHA-512, and Muse artifact
checksum), and compute the inventory SHA-256 from the actual downloaded bytes.
Grok has no vendor-published checksum in this flow; its inventory SHA-256 is
computed from the official download. Check archive layout and measured sizes
against the existing download, extraction and file-count limits.

Hosted `native-cloudstage` also assembles Claude's pinned payload onto the
shared runtime base and runs the native setup-token long-paste fixture with
networking disabled. Its offline Normalize and Consolidate gate and `native-reviewer`'s Muse
gate check canonical executable hashes/versions and actual Agent Layer launches
for normalization and consolidation as UID 65532, with synthetic credentials, bounded
termination and bounded synthetic diagnostics. These checks establish observed
native launch, credential projection and termination, not complete CLI argument
compatibility or successful model-backed Normalize or Consolidate runs.

Keep native qualification tests bound to the upgraded versions. Grok helper
fixtures require a real capture with matching binary and helper provenance; an
existing capture can be reused when the official binary bytes are unchanged.
Matching helper bytes alone do not establish provenance.

Update related CI tool pins when changing Agent Layer. Qualify
updated commands and images before shipping; a fresh version is not proof that
a native defect is fixed.

Sources used by `scripts/check-cli-upgrades.mjs`: npm's Codex `latest` metadata,
Claude's native installer `latest` feed, Antigravity's Linux amd64 updater
manifest, Grok's `stable` feed, Muse's public `muse-stable` channel, and GitHub's latest non-prerelease endpoints for
Agent Layer and GitHub CLI. These are live inputs; tests supply representative
responses locally without network access.

Muse uses the channel's full build version and its published artifact checksum.
Its updating shell launcher is excluded from the image. The required integration
job and release qualification build the Muse image and exercise its raw binary
against loopback authentication and model endpoints with synthetic browser
credentials; these tests require no provider account.
