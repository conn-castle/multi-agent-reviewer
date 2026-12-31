# Bundled CLI upgrade gate

On every `v*` tag, `release.yml` runs `node scripts/check-cli-upgrades.mjs`
before publication. It compares the pins in `docker/Dockerfile` and
`internal/install/native-tools.json` for Codex, Claude, Antigravity, Grok, Muse,
Agent Layer and GitHub CLI against their official current release feeds.
Pull requests and branch pushes skip live freshness checks. Offline tests still
validate pin and artifact URL consistency. A new upstream release after merge
can block publication.

Current pins pass without a version bump. Lookup failures block publication
unless waived. The gate checks Antigravity's build ID as part of its version.
Checksum verification, native qualification and integration tests remain required.

Only a human may apply `bypass-cli-upgrade` through the GitHub web interface.
Agents must never apply, reapply or simulate the label. Adding or removing it
triggers no PR check and gives no CI feedback on the PR. The label takes effect
only when a `v*` release runs, and only if it is present on the PR in this
repository whose merge commit exactly matches the tagged commit. A label on
an earlier PR cannot waive freshness for a later merge.

The exception covers only stale or unverified CLIs, including lookup failures.
Missing, malformed or duplicate pins (`invalid_pin`) and download URLs that
disagree with their pinned versions (`pin_mismatch`) always fail. All other
release checks still apply.

`scripts/check-cli-upgrades.mjs` writes one JSON line per result on stderr, with
`level`, a stable `msg` and the correlation fields `run_id`, `run_attempt`,
`event`, `ref` and `sha`. The script still accepts PR and branch events for
local testing. Only PR events add `pr` and `head_sha`. Freshness runs first
and logs one `cli_freshness` record per CLI (`cli`, `pinned`, `latest`,
`reason`, and `detail`, `http_status`, `host` or `code` for failures). The bypass
label is looked up only when a CLI is not current. The run ends with one summary:
`cli_freshness_passed`, `cli_freshness_waived` (with `waiver_pr`, `waiver_sha`
and the `stale` and `unverified` CLIs), `cli_freshness_failed`, or
`cli_bypass_lookup_failed`. Reasons are `current`, `stale`, `lookup_http`,
`lookup_network`, `lookup_timeout`, `invalid_metadata`, `invalid_pin`,
`pin_mismatch`, `invalid_event`, `pr_head_changed`, `unsupported_event`,
`not_current`, and `unexpected_error`. Each upstream request has a 30-second
budget. Upstream response bodies and network error text are never logged.

The `Require all PR CI` ruleset on `main` must require `local-integration`
from the Tests run for the push of the PR head. Keep the ruleset synchronized
with PR CI jobs. GitHub does not automatically require new jobs. Release
freshness is separate from PR CI.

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

Hosted `native-cloudstage` also runs `TestCodexRuntimeDeviceLoginStorage`
(`TestPinnedCodexDeviceLoginStorage` with `MAR_CODEX_NATIVE_TEST=1`) against the
pinned Codex image with networking disabled to verify device-login storage and
in-place token refresh write-through, and assembles Claude's pinned payload onto the
shared runtime base to run the native setup-token long-paste fixture with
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
credentials. Muse requires HTTPS and a Meta hostname for login and refresh.
A test-only loopback proxy terminates TLS locally for that hostname using a
temporary certificate trusted by the fixture process. No provider account is
required.
