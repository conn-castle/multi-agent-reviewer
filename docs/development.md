# Development and releases

Use the Go version declared in [go.mod](../go.mod), Node.js supported by
[infrastructure/package.json](../infrastructure/package.json), Docker/Compose,
and authenticated GitHub/AWS tooling for the boundaries you exercise. Native
provider accounts are needed only for explicitly selected live gates.
All agent-only logs, scripts, runs, and prototypes belong under `.agent-layer/tmp/`.

## Local checks

Install infrastructure and browser-test dependencies before the local gate:

```bash
npm ci --prefix infrastructure
npm ci --prefix browser-tests
browser-tests/node_modules/.bin/playwright install chromium
node scripts/qualify.mjs local
npm run build --prefix infrastructure
npm run lint --prefix infrastructure
npm test --prefix infrastructure
```

Chromium may also need its platform libraries; CI provisions them with Playwright's
`--with-deps` option. Do not interpret a skipped native gate as a pass. The
[qualification guide](review-qualification.md) lists gate inputs, side effects,
and known limits. Formatting/build/infra checks are separate from `qualify local`.

## Self-hosted dashboard

The customer application keeps its Go management authentication and HTTP handlers.
Its React source is in `website/components/dashboard`; it shares the website's
pinned React/esbuild dependencies while embedding a separate application bundle.
After editing the components or CSS, run:

```bash
node website/scripts/build-dashboard.mjs
```

Commit the generated `internal/management/assets/dashboard.{js,css}` with the
source changes. CI and local qualification use `--check` to reject stale assets.
The installation/bootstrap templates remain separate. Basic management forms
remain available when JavaScript is disabled.

## Local native diagnostics

Ignored credential-only stores are `.mar-auth/<provider>/`; native credentials there are their canonical local source. Never share native homes,
memories, sessions, or caches. The default local roster is Codex, Claude,
Antigravity, and Grok. Credentials must be placed in the provider’s canonical store. See the canonical
[auth path mapping](../internal/containerrun/names.go). Local Claude also accepts
a native setup token through a private `MAR_CLAUDE_SETUP_TOKEN_FILE`; the legacy
credential-file path can fail on native atomic replacement. Antigravity can
project an already-authorized host Secret Service token without mounting its
session bus. See [container authentication](container-stages.md#runtime-requirements). Select Muse explicitly after importing its native OAuth
`auth.json` into `.mar-auth/muse/`. Never supply metered API keys.

```bash
go run ./cmd/reviewer demo-native
go run ./cmd/reviewer demo-native --providers codex,antigravity,grok
go run ./cmd/reviewer demo-native --providers muse
go run ./cmd/reviewer demo-native --short-timeout-provider grok --timeout 8s
```

The demo builds selected images, materializes isolated fixture checkouts, and
retains native outputs/comparison evidence. The short timeout is a cancellation
probe, not a normal review. Native usage is billable/allowance-consuming. These
commands do not prove hosted EFS, Fargate admission, or GitHub publication.

Current default model selections are in
[review settings](../internal/reviewsettings/settings.go) and local container
configuration, not a second documentation table. Hosted saved settings can differ.
Claude reasoning effort and native review intensity are distinct.

## Local real-PR review

Use a disposable external PR, Docker PostgreSQL, `gh` authentication, a configured
AWS region, and a development S3 bucket. Only the current schema is supported:
use a fresh database rather than one created by older source, which is not
detected or migrated. Never delete the PostgreSQL volume. For example:

```bash
docker compose up -d --wait
docker compose exec postgres psql -U mar -d postgres -c "CREATE DATABASE mar_aggregate;"
export MAR_DATABASE_URL='postgres://mar:mar@127.0.0.1:5433/mar_aggregate?sslmode=disable'
go run ./cmd/reviewer review-pr --repo owner/name --pr 123 --bucket your-dev-bucket
```

Choose an unused database name if this one exists. `review-pr` checks GitHub
publisher identity, AWS/bucket access, database connectivity, and Codex synthesis
login before admission. It uses immutable S3 input and commits branch/grouping
outcomes before trusted history/publication. `--providers codex,grok` selects a
subset. A failed extraction of successful native text blocks grouping; a provider
failure does not stop siblings. Nonzero infrastructure/publication results require
investigation even if some models succeeded.

Retry finalization with its retained request without rerunning models:

```bash
go run ./cmd/reviewer finalize --input .agent-layer/tmp/review-pr-<run-id>/finalize.json
```

The preview includes the actual review body/marker. Read retained evidence before
repeating paid model calls. GitHub user credentials or App installation tokens
stay in trusted host code; native children get only their provider credentials.

## Hosted diagnostics

```bash
go run ./cmd/reviewer hosted-fixture
go run ./cmd/reviewer hosted-fixture --expect-unreconciled-failure
```

These use deployed outputs and real billable AWS tasks with deterministic native
outcomes. The default includes a simulated Claude failure and successful siblings;
committed artifacts, not just workflow status, determine the verdict. The second
case requires Grok and proves an uncommitted branch causes
`provider_reconciliation_failed` while sibling manifests survive. Run fixtures
one at a time; overlapping starts are not blocked. They do not publish to GitHub
or prove provider authentication/entitlement.

`hosted-start` performs a fresh live review, bypassing automatic deduplication/
allowances; it is not usage-limit resume. `hosted-auth` is an operator connection
path. For Claude it imports an existing setup token through stdin; browser
connection runs native setup-token in its task. Avoid simultaneous CLI/browser
login for the same provider. See each command's help and
[installation recovery](installation.md#recover-an-eligible-usage-limit-failure).

## Container stages

Build only the targets you need from the current tree:

```bash
docker build --target trusted -t mar-trusted:local -f docker/Dockerfile .
docker build --target codex -t mar-codex:local -f docker/Dockerfile .
docker build --target grok -t mar-grok:local -f docker/Dockerfile .
```

Explicit `cloud-stage` commands run one production stage and exit. AWS handoff
belongs to the parent; reviewed code/native children do not inherit cloud or
publication credentials. Normalization also needs bundled Agent Layer. Required
privileges, request fields, and environment inputs are in
[container stages](container-stages.md). Local Docker commands do not replace
hosted topology qualification.

## Deployment and release

For this repository's live integration workflow, review local changes, deploy the
candidate **before opening its test PR**, then exercise the deployed candidate
through the real PR process. The PR is the first real validation of webhook,
provider, and publication behavior; successful local checks/fixtures are not a
substitute. Verify deployed identity and readiness before triggering it. Merge
only with authorization and after required checks; compare per-step/per-reviewer
run timings in the retrospective. Focus follow-up work on reliability and UX,
not custom review-quality tuning.

Use the guarded packaged installer for deployment/update. It interrupts active
work on changed application updates; pause new starts and complete interruption
reporting. Do not bypass its persistent-resource protections with direct stack
updates. Instructions are in [installation updates](installation.md#updates).

### Producing a release

Release version selection is delegated to the agent. Choose an appropriate,
unused Semantic Version based on the changes, existing releases, and product
maturity, including a prerelease suffix when appropriate. Do not ask the user to
choose or approve version numbers, or surface routine version-number decisions
in progress updates. Record the selected version in the release artifacts and
release notes for traceability.

Choosing a version does not authorize pushing a tag or publishing a release;
those actions still require applicable release authorization. A merge alone does
not publish a release, and local installer-candidate testing does not require a
published release. If publication authorization is missing, ask about the action,
not the version number.

Push release tags one at a time and wait for the previous release workflow to
finish before pushing the next tag. The fixed `release-public` concurrency group
serializes publication, but GitHub retains only one pending run: another tag can
cancel an older pending tag even with `cancel-in-progress: false`.

The release workflow runs when an authorized version tag is pushed. Its validation
job has no OIDC permission and first runs
the [CLI freshness gate](cli-upgrades.md) and the same
`node scripts/qualify.mjs local` qualification as the required PR job, and retains
the qualification reports and logs as the `release-qualification` workflow
artifact. A separate publishing job depends on validation and alone receives
`id-token: write`; it runs no npm installs, Playwright or qualification commands.
Its dependency-free publisher builds and publishes the nine digest-pinned ECR
Public images using vendor AWS OIDC. A third job without OIDC permission consumes
the publishing job's small JSON pins/provenance artifact by its immutable ID from
the same workflow run. It synthesizes both templates from TypeScript CDK,
cross-compiles four Go binaries, and prepares the small interface5 browser worker
and original release metadata. Image payloads remain in the registry;
packaging never rebuilds or transfers them. The GitHub release remains a **draft**
for human inspection.
Publication is blocked until exact binary redistribution audits/notices and the
actual vendor account/alias/repository setup are verified. See
[ecr-public-distribution.md](ecr-public-distribution.md) for the reviewable
publisher template, fail-closed gate, operational blockers and cutover inventory.
No historical private package is republished or deleted by this change.
Never include native authentication in the image build context.

For packaging an already-published set of images, `scripts/package-release.mjs`
takes a version, an `images.json` mapping of the nine targets to canonical ECR Public digest
references, and a new output directory. It names every missing, extra, or invalid
`images.json` target, refuses an existing output directory, and fails if the
synthesized application template's `*Digest` parameters differ from the nine
release targets (tests: `scripts/package-release.test.mjs`). Packaging requires
Go, Node/npm dependencies, and `tar`, but no AWS access. It never uploads artifacts. Source `go build ./cmd/mar`
supports help/version but deliberately refuses installation without generated release
assets; placeholder images must never be published as a release.
A packaging failure logs one `release_package_failed` JSON line on stderr with
the workflow identifiers, a MAR-authored `detail`, and `reason` `usage`,
`invalid_images`, `images_unreadable`, `output_exists`,
`template_parameters_mismatch`, `cdk_synth_failed`, `go_build_failed`,
`archive_failed`, or `unexpected_error` (named by `error_type`); build tools
keep their own output. The `targets` list in `scripts/package-release.mjs` is
the only release target list.

## Historical observations

[Dated reports](history/README.md) preserve incident and live validation evidence.
A report from a previous deployment is not current readiness. Canonical commands,
contracts, and required release policy belong in these guides and source tooling.
