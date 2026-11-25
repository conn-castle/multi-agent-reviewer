# Development and releases

Use the Go version declared in [go.mod](../go.mod), Node.js supported by
[infrastructure/package.json](../infrastructure/package.json), Docker/Compose,
and authenticated GitHub/AWS tooling for the boundaries you exercise. Native
provider accounts are needed only for explicitly selected live gates.
All agent-only logs, scripts, runs, and prototypes belong under `.agent-layer/tmp/`.

## Local checks

The local gate and Node diagnostics tests require `openssl req` with `-addext`
support for their loopback TLS fixtures. Install infrastructure and browser-test
dependencies before the local gate:

```bash
npm ci --prefix infrastructure
npm ci --prefix browser-tests
npm ci --prefix website
browser-tests/node_modules/.bin/playwright install chromium
node scripts/qualify-images.mjs
npm run build --prefix infrastructure
npm run lint --prefix infrastructure
npm test --prefix infrastructure
```

Chromium may also need its platform libraries; CI provisions them with Playwright's
`--with-deps` option. Do not interpret a skipped native gate as a pass. The
[qualification guide](review-qualification.md) lists gate inputs, side effects,
and known limits. Formatting/build/infra checks are separate from `qualify local`.

`qualify-images.mjs` owns the local image lifetime: it builds `trusted` plus the
five payload-free Codex, Claude, Grok, Antigravity and Muse provider bases (six images total) with unique run
references, sets `MAR_CLAUDE_IMAGE` alongside the other candidate image variables,
and prepares runnable provider images
through the exact compiled worker and shared Go assembler, verifies config/rootfs
transport separately from registry manifest and Docker local IDs, then extracts the pinned Codex/Muse
binaries, runs `qualify.mjs local`, and retires its verified temporary references
and disposable executable inputs after the foreground consumer finishes. Build,
consumer and cleanup logs, image IDs and `report.json` remain under
`.agent-layer/tmp/qualification-images-*`. It sets `TMPDIR` inside that run's
directory and keeps normal compiler/download cache settings. It reuses the
selected Docker builder and all of its cache. When `trusted` is selected,
`scripts/check-rds-ca.mjs` first makes an independent, unconditional HTTPS GET of
the current mutable AWS RDS bundle and verifies the Dockerfile's declared SHA256.
This bounded check retries transient failures up to three attempts; a checksum
mismatch fails without changing the pin or falling back to cached bytes. It
does not refresh apt repositories or every immutable remote build input. Trusted qualification is a build gate,
not a trusted-container runtime or RDS TLS probe. `MAR_TRUSTED_IMAGE` makes the
immutable image available to consumers, but `qualify.mjs local` currently has no
trusted runtime consumer. The fake consumer tests verify input wiring and
ownership, not runtime behavior.
It does not publish images or prune cache,
parents, or volumes. The exact preparation worker and runtime identity JSON
remain as engineering evidence. `MAR_QUALIFICATION_ARTIFACT_ROOT` can place the
run directory under a task-specific scratch directory.
`qualify.mjs` still accepts externally built images and never claims their cleanup.

Extracted executable paths exist only for the wrapped command's lifetime. The
wrapper streams each input into a new exclusively created file; it retains the
source image ID, target/path, size, SHA256 and file identity in the report rather
than another executable copy. Safely identified partial extractions are disposable
too. After consumers terminate, unchanged private inputs are removed individually;
reports, logs, other generated artifacts and run directories are never recursively
removed. Changed/replaced files, symlinks, additional hard links, changed parent
directories, and inputs whose ownership or termination is unconfirmed are
preserved with a cleanup error. Externally supplied binaries and historical inputs
are never registered for retirement.

This local command requires Bash, tar and Linux `fuser` (from `psmisc`). The
read-only `fuser -I` check must report no remaining visible users before an executable
input is unlinked; a detected user or inspection error preserves the file and fails
cleanup. This is an additional native-process check, limited to processes whose
`/proc` entries the invoking user can read (normally the same user); it cannot
prove other users or arbitrary container bind mounts unused. Custom consumers must
finish all input use in the foreground. It never kills an external consumer. Input cleanup errors follow
the same exit-status rules as image cleanup below. Compiler/download caches remain
independent of these disposable input copies.

For a smaller experiment or several dependent tests, select targets and supply
one foreground command that waits for **all** consumers:

```bash
node scripts/qualify-images.mjs --targets codex,grok -- sh -c 'go test ./internal/cloudstage -count=1 && go test ./internal/reviewer -count=1'
```

Consumers receive immutable image IDs in `MAR_TRUSTED_IMAGE` (trusted),
`MAR_NORMALIZATION_IMAGE` (Codex), `MAR_GROK_IMAGE`, `MAR_ANTIGRAVITY_IMAGE`, and
`MAR_MUSE_IMAGE`, plus
`MAR_CODEX_REVIEW_NATIVE_BINARY`/`MAR_MUSE_BINARY` when those targets are built.
Other selectable Dockerfile targets are `claude`, `management`, `webhook`, and
`review-status`; their IDs use `MAR_CLAUDE_IMAGE`, `MAR_MANAGEMENT_IMAGE`,
`MAR_WEBHOOK_IMAGE`, and
`MAR_REVIEW_STATUS_IMAGE`. `MAR_QUALIFICATION_IMAGES_REPORT` locates the ownership
report. Consumers must use these inputs rather than rebuild under fixed names.
The live `demo-native`/`review-pr` commands still build their own images; this
wrapper does not own those builds. Those drivers automatically prepare their
provider runtimes through the same Go assembler after building the bases.

Cleanup runs on success, failure, SIGINT, SIGTERM, and SIGHUP. It forwards signals
to the command's process group and awaits termination before cleanup; commands
have bounded waits (30 minutes per build, 10 minutes per executable extraction,
60 minutes for consumers, 60 seconds per
Docker metadata/cleanup command, with a 10-second termination grace). A test
failure keeps its exit code even if cleanup also fails. A cleanup failure after
successful tests exits nonzero. Reassigned references and remaining containers
(including stopped ones) are preserved and reported for investigation. Unrelated
aliases are preserved. Cleanup uses only non-forced `docker image rm --no-prune`
on this run's verified references; it never removes consumer containers.

SIGKILL, machine crashes, detached work and arbitrary raw Docker builds bypass
this lifecycle. If the wrapper is killed or crashes, its already-started builds
and consumers may keep running in their separate sessions without cleanup.
Use the retained report and logs to identify this run's processes; stop them and
confirm no consumers remain before manually retiring only references whose
ownership label and image ID still match the report, with non-forced
`docker image rm --no-prune`. New executable inputs may also survive a crash;
preserve them unless their report identity/content and absence of users can be
confirmed. Do not bulk-clean historical run directories. The final native checks
and removal are not atomic: do not race raw alias reassignment or input-file
mutation against cleanup. Concurrent
wrapper runs use independent image references and ownership labels, but the default
`qualify.mjs local` consumer shares the `mar-qualification` Compose project,
loopback ports 15433/14566 and database. Serialize full local qualification runs
across worktrees; targeted experiments may overlap when their consumers also use
independent resources. Retiring a reference
does not promise immediate layer reclamation: shared BuildKit cache may still
retain those layers. This workflow does not enforce a global disk budget.

To run the small real-Docker lifecycle regression (no provider builds, services,
credentials or fixed ports):

```bash
MAR_DOCKER_LIFECYCLE_TEST=1 node --test scripts/qualify-images.test.mjs
```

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
publisher identity, AWS/bucket access, database connectivity, and login for the selected
Normalize and Consolidate agents before admission. It uses immutable S3 input and commits the branch and Consolidate
outcomes before Publish records history and publishes. `--providers codex,grok` selects a
subset. A failed normalization of successful native text blocks consolidation; a provider
failure does not stop siblings. Nonzero infrastructure/publication results require
investigation even if some models succeeded.

Retry Publish with its retained request without rerunning models:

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

Use browser setup for installation and the update page for updates. Updates
pause new admission, let active work finish without force-stopping it, back up
with AWS Backup and refuse change sets that remove or replace a data store. Do
not bypass persistent-resource protections with direct stack updates, except
the documented one-time switch. See [browser updates](browser-upgrades.md).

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
job has no OIDC permission and runs the [CLI freshness gate](cli-upgrades.md).
It looks for a successful Tests push run with the tagged commit's Git tree.
Reuse requires every qualification part and the combined `local-integration`
coverage check to have passed in the same attempt. Before permitting reuse,
validation links the source run in the job summary and uploads
`qualification-reuse-<run_attempt>` with the source run ID,
URL, attempt, tree, and passing job records. Retain the receipt with the release
provenance before Actions retention expires. Detailed reports and logs remain
on the source run subject to its retention.

When reuse evidence is unavailable, the release calls
`.github/workflows/test.yml` to run every part and retains the `qualification-*`
and `local-qualification` artifacts on the release run. A separate image
publishing job requires successful validation and either passing or reused
qualification. With reused qualification it rechecks the live RDS CA bundle
before authenticating to AWS, including on retries of the publishing job.
It receives
`id-token: write`; it runs no npm installs, Playwright or qualification commands.
Its dependency-free publisher builds and publishes the nine digest-pinned ECR
Public images using vendor AWS OIDC. A third job without OIDC permission consumes
the publishing job's small JSON pins/provenance artifact by its immutable ID from
the same workflow run. It synthesizes both templates from TypeScript CDK,
prepares the small interface5 browser worker
and original release metadata. Image payloads remain in the registry;
packaging never rebuilds or transfers them. The GitHub release remains a **draft**
for human inspection. Packaging retains the original worker, release,
manifest and notices by immutable Actions artifact ID. The original worker's
actual `native-pins.json` computation record is retained separately in
`release-package-provenance-<run_attempt>`. Download it from the same workflow run
and retain it with the original package and publication provenance for later
qualification; do not reconstruct it from release metadata.
A fourth `publish-artifacts` job downloads only the original package ID and uses
the existing pinned vendor OIDC role to publish and verify the original bytes through private S3 and public CloudFront.
It runs no installs, builds, Docker or provider downloads; the package job has
no AWS credentials or OIDC permission. Failed public publication retains partial
receipts and fails the workflow while the draft stays private. Rerunning that
job uses the original package rather than rebuilding or repinning it.
Immutable candidate image and original-artifact publication requires verified
vendor account, alias and repository setup and ordinary mechanical notice and
checksum checks. These public candidate bytes are needed before cloud
qualification; the GitHub release remains a private draft. Final release or
customer promotion requires actual customer-AWS native acquisition and real AWS
upgrade qualification. See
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
Go and Node/npm dependencies, but no AWS access. It never uploads artifacts.
The internal browser worker requires checksum-pinned release metadata; placeholder
images and unqualified compatibility evidence must never be offered as a release.
A packaging failure logs one `release_package_failed` JSON line on stderr with
the workflow identifiers, a MAR-authored `detail`, and `reason` `usage`,
`invalid_images`, `images_unreadable`, `output_exists`,
`template_parameters_mismatch`, `cdk_synth_failed`, or `unexpected_error` (named by `error_type`); build tools
keep their own output. The `targets` list in `scripts/package-release.mjs` is
the only release target list.

## Historical observations

[Dated reports](history/README.md) preserve incident and live validation evidence.
A report from a previous deployment is not current readiness. Canonical commands,
contracts, and required release policy belong in these guides and source tooling.
