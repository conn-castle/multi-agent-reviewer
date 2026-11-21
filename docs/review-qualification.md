# Review qualification

A successful infrastructure fixture is **not** evidence that MAR produces a
complete, useful, correctly published review. Local qualification and deployment readbacks establish readiness to try the
shipping PR, which is normally the first real end-to-end validation of the
normal PR path. Qualify changed native CLI invocations before deployment.

## Gates

Native execution evidence includes a `process` stream with start/deadline,
five-second process-group and cgroup resource samples, stdout/stderr consumption
counters and delays, host termination signals, and final exit/resource accounting.
Resource counters describe the container cgroup; they are not exclusively model
CPU/memory. Missing measurements are explicitly unavailable, not zero. The offline
diagnostics report separates resource-measurement availability from complete
retention of emitted output. Earlier runs may have no resource measurements.

Local regressions distinguish native nonzero/signal exits from MAR cancellation
and exercise blocked output consumption. Opt-in provider-container tests
`TestContainerResourceDiagnostics` and
`TestContainerOOMIsDistinguishableFromHostCancellation` exercise real cgroup
measurements and a child OOM kill under an explicit Docker memory limit.
These tests do not prove Fargate counter visibility or explain unexposed native
internals. Abrupt host destruction may lose the final unflushed samples; retained
ECS lifecycle evidence remains necessary. A complete capture is not a claim that
every provider-internal failure can be diagnosed.

| Gate                                            | Actual boundaries exercised                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | Deliberate substitutions / limits                                                                                                                                                                                                                                                                          |
| ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Local integration                               | Output admission; native subprocess JSONL capture/redaction; retained PR24 source through extraction validation, grouping, placement and publication rendering; AWS SDK over HTTP to S3; trusted absent-container reconciliation, real per-reviewer extraction and grouping stages with a controlled model, an unchanged selected comment and a nonblocking fidelity warning, PostgreSQL partial publication/exact-once recovery, and DynamoDB admission/checkpoint behavior; offline diagnostics | External model responses are recorded for deterministic replay; S3 and DynamoDB are LocalStack, not AWS; ECR and GitHub are controlled substitutes. These tests do not prove model judgment or live Fargate failure payload compatibility.                                                                 |
| Connected hermetic pipeline (included in local) | Real git preparation, Grok native adapter and subprocess capture, S3 upload/download verification, Codex normalization adapter and subprocess, extraction/grouping, real GitHub publisher protocol handling, PostgreSQL history and publication recovery                                                                                                                                                                                                                                          | Native executables emit controlled responses; gh returns strict protocol fixtures and rejects unexpected operations. Adapters execute on the host, not in provider containers. The PR24 corpus has six off-diff findings; this is not all-provider, UI, Docker-isolation or hosted-orchestration coverage. |
| Native corpus                                   | Real native Codex normalization with the selected model/effort, on retained incident prose; exact finding inventory and rendered payload assertions                                                                                                                                                                                                                                                                                                                                               | Retained reviewer source, not a newly generated review. Uses the installed host CLI, not the pinned container CLI.                                                                                                                                                                                         |
| Native containers                               | Current provider images and native tools, configured models/efforts, credential projection, local git fixture, output admission and retained results                                                                                                                                                                                                                                                                                                                                              | Does not exercise normalization, GitHub or database history. Provider completion alone does not establish review quality.                                                                                                                                                                                  |
| Native end-to-end                               | Legacy four-provider git/gh preparation, provider containers, containerized native normalization, S3 handoffs, finalization, PostgreSQL, GitHub publication and readback                                                                                                                                                                                                                                                                                                                          | Local S3 emulator; uses an explicitly designated private test repository. Requires the fixture's known concurrency and negative-pagination defects to appear inline. Does not exercise hosted webhooks, Checks, Step Functions or Fargate.                                                                 |
| Hosted integration                              | Candidate image digests, IAM, EFS credentials, Fargate, Step Functions, Lambda/Checks and Aurora                                                                                                                                                                                                                                                                                                                                                                                                  | Optional deployment compatibility check. LocalStack cannot prove AWS IAM, scheduling, encryption-at-rest or failure behavior. No release tag is needed to deploy a candidate to dev.                                                                                                                       |
| Hosted live canary                              | The deployed stack's images, stored native credentials and current subscription allowances through every selected reviewer, extraction, grouping and GitHub publication on a private canary PR                                                                                                                                                                                                                                                                                                    | Optional targeted qualification (below), not a prerequisite to `ship-pr` or part of the automated suite. Proves allowance only when run; a subscription can be exhausted afterward. Consumes provider usage and writes a real review.                                                                      |

Required automated tests must be hermetic: no real GitHub repository, provider
subscription, AWS account or operator approval. Use local services and controlled
external protocol responses while exercising production components. Native and
hosted checks are separate, optional compatibility checks, not prerequisites for
running or completing the automated suite. A local pass does not prove deployed
compatibility or model quality. Missing credentials, a skipped optional suite,
failed provider, missing evidence or wrong model is **not a pass** for that check.
Do not switch models, weaken assertions or keep retrying until a model produces
a passing answer. Investigate each failure and retain it.

Local integration requires the standalone Agent Layer executable/checksum pinned
in the CI workflow on `PATH`, not a workstation version launcher that needs the
developer's home/cache. The workstation `.agent-layer/al.version` pin may differ. Native fixtures deliberately use isolated homes and disable network
access. A launcher reporting "version is not cached" in that environment is a
missing test prerequisite; point `PATH` at the installed pinned executable.

## Real-world boundary regression policy

The regression corpus records desired behavior between product blocks, not the
current implementation's output. Use all available historical incidents and
successful runs that are relevant to a boundary; do not restrict the corpus to
one PR, successful runs, or cases with an already convenient artifact shape.

For each case, retain safe input bytes, source run/event identity and hashes,
the observed historical failure or result, and an independently stated expected
behavior. Assert meaningful outputs and side effects: the admitted commit and
reviewer configuration, intentional non-execution, retained evidence, visible
failure, correct findings/attribution, or non-duplicated publication. Avoid tests
that merely compare generated output with another output from the same code.

When a downstream input was not retained, execute earlier production blocks to
generate it using recorded external responses and explicitly defined initial
state. Label this **regenerated under current code**, not an original historical
artifact. Preserve the originals and describe compatibility conversions and
missing dependencies. A delivery intentionally ignored upstream does not create
a downstream execution; denominators follow the actual contract at each block.

Exercise real git, serializers, adapters, and local storage/database services
where practical. Substitute external boundaries, not the logic under test.
Most automated model steps should replay recorded agent responses: live model
calls are costly and non-hermetic. Those tests establish MAR's handling of the
response, not the model's ability to produce it. Evaluate model quality separately.

For every newly discovered failure, first ask **why the existing tests missed
it**. Preserve the exact safe failing input and relevant configuration, add a
regression at the failing public boundary with the desired outcome, reproduce
the failure, then fix it. Add a connected test when the defect is in the handoff
between blocks. If sensitive data must be withheld or a dependency was not
captured, record that limitation rather than inventing an exact replay.

## Known gate limitations

These existing code gaps are not fixed by documentation cleanup:

- **Native containers:** the test requires every current provider (five) but
  accepts only four completed results. Four entries fail its prerequisite;
  five successful entries fail its count check. This optional gate is blocked
  until [qualification_test.go](../internal/demo/qualification_test.go) is fixed.
- **Native end-to-end:** the test requires exactly four enabled providers and indexes
  its settings as the default roster. It does not qualify custom reviewer-instance
  rosters or all five supported providers. See
  [qualification_test.go](../internal/reviewpr/qualification_test.go).
- **Local Muse evidence:** native traces can be skipped during S3 mirroring;
  see [the diagnostic limitation](review-evidence.md#retention-and-security).

Do not weaken the gate or claim it passed to work around these limitations.
Hermetic CI, other targeted native contracts, and real PR validation are distinct
boundaries; these gaps do not establish their outcome.

## Commands

From the repository root. Before the local gate:

```bash
npm ci --prefix infrastructure
npm ci --prefix browser-tests
npm ci --prefix website
browser-tests/node_modules/.bin/playwright install chromium
```

Use `--with-deps` when Chromium's system libraries are also missing. The local
qualification script does not replace infrastructure build/lint/test checks;
see [development](development.md#local-checks).

For a changed normalization runtime, build its candidate image and exercise
Python plus the actual CLI-help byte-slicing example without native credentials:

```bash
node scripts/qualify-images.mjs --targets codex -- go test ./internal/cloudstage -run '^TestNormalizationRuntimeHelpers$' -count=1 -v
```

The check runs as UID 65532 with a read-only root filesystem and networking
disabled. It covers multibyte source text, backslashes, quotes and literal shell
syntax. Set `MAR_NORMALIZATION_IMAGE` to include it in the full local suite;
without that variable it is recorded as an explicit optional skip.
The PR and release workflows build the Codex image and set the variable, making
this check required in their existing qualification jobs before release pushes.

The platform bundle is authenticated and separately distributed. An existing
configured session can sync it through the supported CLI path. Qualification
provenance is the captured helper file plus its matching bundle manifest checksum,
as recorded in the fixture README. The test mounts the helper; it does not prove
that the native CLI loads or invokes the fixture.

For the Grok native review helper prerequisite:

```bash
node scripts/qualify-images.mjs --targets grok -- go test ./internal/cloudstage -run '^TestGrokRuntime(Helpers|RepositoryDiscovery)$' -count=1 -v
```

This executes the exact captured, version-bound vendor `host.py` setup and
cleanup helper as UID 65532, with a read-only root, writable temporary scratch,
dropped capabilities and networking disabled. It checks the installed Python 3
interpreter, private scratch ownership/permissions, artifact writes and cleanup.
Interpreter lookup follows the native skill's `python`, `py -3`, `python3` order.
No credentials or model calls are used in this helper check.

The discovery check runs the real Grok adapter with a trusted root-owned
checkout and native UID 65532. Pinned CLI protocol initialization uses synthetic
credentials and loopback metadata; no review prompt or external model request is
sent. It verifies native `isGitRepo`/`gitRoot`, reproduces the previous ownership
failure, and proves the private home Git configuration trusts only the requested
checkout. Checkout integrity/ownership and credential-only storage are checked.
These checks qualify the helper prerequisite and native repository discovery,
not a full review or hosted execution. The existing PR and release qualification
jobs build the Grok image and set `MAR_GROK_IMAGE`; without that variable the local
Go suite records explicit optional skips.

```bash
node scripts/qualify-images.mjs
```

This starts test-only PostgreSQL and LocalStack containers on loopback ports
15433 and 14566, then runs the full Go suite with PostgreSQL/service integration
enabled and race detection (`go test -race -json`), vet (including the
`live`-tagged lifecycle test build) and the Node
diagnostics, qualification, CLI-freshness and release-packaging tests
(`scripts/package-release.test.mjs`). It does not use cloud credentials.
The release-packaging tests include a real packaging run (CDK synthesis and
internal browser worker compilation), so run `npm ci --prefix infrastructure` first; the test
fails with that instruction when the dependencies are missing.
The Tests workflow runs once for each pushed branch head; a PR's required checks
come from the push run of its head, because the strict ruleset merges only heads
that contain `main`. It runs the same qualification as parallel
parts on separate runners: `node scripts/qualify.mjs local --part <name>`, where
the `parts` table in `scripts/qualify.mjs` assigns every local step and Go
package to exactly one part (Go packages not named by a part run in `go`).
Its `changes` job runs `node scripts/qualify.mjs plan`. On `main` that selects
every part. Elsewhere `plan --base origin/main` selects the parts whose inputs
differ from the branch's merge base with `main`, using the `scopes` table:
documentation and agent configuration select no part, `website/` and
`amplify.yml` select `website` and `browser`, `browser-tests/` selects
`browser`, `infrastructure/` selects `scripts`, and any other path selects every
part. A Go file, a Go module file (`go.mod`, `go.sum`, `go.work`), or a path in
or below a directory holding a Go file selects every part even inside those areas, because Go discovers packages and embedded files
anywhere. A change to `scripts/qualify.mjs` or the Tests workflow also selects
every part, whatever the scopes say. Part jobs the plan does not select are skipped.
Services start on each runner that needs them. The required `local-integration`
job fails unless the plan and every planned part job succeeded, unplanned jobs
were skipped, and `node scripts/qualify.mjs combine --base <merge base>`
recomputes the plan and proves the reports qualified this candidate, ran exactly
the planned parts and, when Go parts ran, every Go package exactly once. Plain
`local`, `main` and a release tag still run every part: the release workflow calls
this same workflow for the tag, so a release is qualified by these jobs, not by
a second copy of them. Each
job installs what its part needs (the checksum-pinned Agent Layer CLI for Go
tests, infrastructure dependencies for packaging); the `scripts` job also lints
the workflows with checksum-pinned actionlint v1.7.12. The `native-cloudstage`
and `native-reviewer` jobs build the five images (`trusted` plus four provider
bases) between them. Each loads the provider bases its part runs
(`native-cloudstage`: Codex, Grok and Antigravity, with the identical Codex base
also used to assemble Claude; `native-reviewer`: Codex and Muse) and supplies them externally, without using `qualify-images.mjs` to retire
those tags. Hosted CI does not build the separate Dockerfile `claude` target:
its current payload-free stage is identical to `codex`, so Claude is assembled
from that shared base. A future Claude-specific Dockerfile stage change would
need its own hosted target build. These five hosted target builds differ from
the six targets of the default local wrapper below.
`native-cloudstage` builds `trusted` cache-only, because no part
runs it; a release's publishing job then builds all nine production images.
On a developer machine the default
`node scripts/qualify-images.mjs` wrapper builds six images (trusted plus all five provider bases,
including Claude) and owns their temporary image lifetime. Its
`MAR_CLAUDE_IMAGE` enables the native Claude token fixture, which hosted jobs
run against the shared Codex base. The additional offline native dispatch launches are explicit
hosted-job steps, rather than part of the default local wrapper. Both paths run the shared
`scripts/check-rds-ca.mjs` before building: it independently downloads the current
mutable RDS bundle and checks the Dockerfile pin, with bounded transient retries
and no stale fallback. All build caching remains enabled. This check is scoped
to the RDS bundle, not apt freshness or all immutable remote build inputs. This is trusted-image
build qualification, not a trusted runtime or RDS TLS smoke test; the real local
suite currently does not consume `MAR_TRUSTED_IMAGE`. Local runs require that CLI on
PATH, along with the GitHub CLI. A real `gh` subprocess test uses a local HTTPS
server and synthetic credentials to verify recovery from a transient GitHub
read failure; it does not contact GitHub. Normalization tests run the real dispatch CLI with offline native-provider
fixtures, including same-conversation correction and detached-worker cancellation.
Existing unit tests remain valuable for failure injection; they are not replaced.
The retained extraction suites use native reviews from PR 29 and PRs 22–24.
Audited model choices go through the production finding tool, extraction and
grouping validation, and host renderer. Source preservation and rewrite fidelity
are separate assertions: exact source ranges and attribution are checked
mechanically, while expected claims, conditions, qualifiers and proposed fixes
come from independently audited native text. Compound native comments may yield
several findings, so earlier original-only inventories are baseline evidence, not
fixed counts. Mechanically valid but misleading rewrites must fail those audited
expectations, and flagged rewrites must still publish with a nonblocking warning.
These are real source inputs with controlled model choices, not evidence of live
extraction or rewrite accuracy; live fidelity requires human-audited replay.
Separate negative cases verify malformed/missing output, cancellation, native
failure, credential rejection, prompt-like review text and clean reviews with no
findings.

Infrastructure tests also evaluate the actual synthesized branch-result and
reconciliation-gate JSONata with the reference JSONata engine, including invalid
shapes, counts and extraction statuses, and evaluate the success/error handoff. Run `npm test -- --runInBand` in `infrastructure`.
This executes the decision expressions, not the AWS Step Functions scheduler.
JSONata is a development-only test dependency, not a new deployed service.
The service suite begins one partial-review case with a genuinely absent
provider completion manifest, runs the trusted pre-start reconciler through the
real local S3 SDK/service boundary, extracts and groups the three successful
siblings through the real stage functions, then verifies they are published
once with the flagged comment unchanged, the failed provider remains visible,
and PostgreSQL recovery does not duplicate publication.
The connected test covers success, malformed native output, credential payloads,
malformed normalization, GitHub validation rejection, and interruption after
GitHub accepts a review but before database persistence. Recovery uses retained
artifacts and must not duplicate publication. No GitHub repository is needed.

Optional native corpus qualification consumes provider usage:

```bash
export MAR_QUALIFICATION_MODEL=gpt-5.6-luna
export MAR_QUALIFICATION_REASONING=xhigh
export MAR_QUALIFICATION_AUTH="$PWD/.mar-auth/codex"
node scripts/qualify.mjs native-corpus
```

Use the candidate's actual synthesis selection and canonical local auth
directory. If only the initial workspace auth store exists, explicitly select
that directory instead. The script does not log or import credentials.

Container and end-to-end qualification take an administrator settings
`Snapshot` JSON file: `revision`, `repository_id`, and `settings` containing
complete effective reviewer-instance, normalizer, and combiner selections,
subject to the per-gate [known limitations](#known-gate-limitations).
The file contains configuration, not credentials.
Repository overrides belong only in the live settings document. Generate
qualification input through canonical `Document.Resolve`: snapshots contain the
complete effective reviewer and stage selections and the follow-up limit, without
`reviewer_fields`, `reviewer_order`, `synthesis_fields`, `normalization_fields`, or
`combination_fields`. Focused settings regressions run with
`go test -race ./internal/reviewsettings ./internal/management` and
`npm test --prefix browser-tests`; the browser fixture uses local rendered pages
and makes no hosted settings writes or model calls.

```bash
export MAR_QUALIFICATION_SETTINGS="$PWD/.agent-layer/tmp/qualification-settings.json"
export MAR_CLAUDE_SETUP_TOKEN_FILE="$PWD/.agent-layer/tmp/private-qualification-credentials/claude-setup-token"
node scripts/qualify.mjs native-containers
```

The Claude file must be a private regular file containing the same setup-token
credential type used by hosted MAR. The operator can provision a local copy
from the canonical SSM parameter without logging its value. SSM remains the
source of truth; tests do not refresh or write it. The file is mounted read-only,
its value is never a Docker command-line argument, and Claude's private state
is not copied back. Do not use the legacy refresh-token file as a substitute:
native atomic replacement of its symlink is a different, unsupported local
authentication path, and does not qualify the hosted setup.

Only for an explicitly requested live publication check, designate a **private** repository named
`example-integration-tests` and a test PR containing the checked-in
`fixtures/base` → `fixtures/head` change. The snapshot must identify that
repository. Use a draft test PR to avoid automatically requesting an unrelated
hosted review. The configured publisher must be allowed to review that PR;
GitHub does not allow an author to approve/request changes on their own PR.

```bash
export MAR_QUALIFICATION_REPOSITORY=your-org/example-integration-tests
export MAR_QUALIFICATION_PR=1
node scripts/qualify.mjs native-e2e
```

This writes a real review. It must not target the MAR shipping PR. It verifies
configured selections, all retained provider outputs, synthesis completion,
known fixture findings, pinned commit, PostgreSQL publication identity, and
exact GitHub body/comment readback. GitHub interaction uses the existing
credential handling; never place tokens in the settings file.

For development, deploy the current local candidate and verify installation,
webhook, reviewer configuration and provider connection state before `ship-pr`.
The shipping PR is normally the first real end-to-end validation. Setup checks
establish readiness to try that PR; they do not prove provider quota or successful
review publication. Resolve known account or configuration blockers first.

When the user requests separate qualification or a concrete blocker needs an
isolated check, run a live canary through the deployed candidate on a private
canary PR:

```bash
go run ./cmd/reviewer hosted-start --repo your-org/example-integration-tests --pr 1
```

It passes only when every selected reviewer and normalization commit success; a
SUCCEEDED execution alone is not a pass (see `docs/agent-layer/COMMANDS.md`).
`hosted-fixture` is credential-free and cannot prove native authentication or
subscription allowance. Extraction and grouping always use the Codex
subscription, so a Codex `usage_limit` blocks publication even when Codex is
not a selected reviewer. A `usage_limit` result is not a pass: wait for the
reported reset or update the subscription. An administrator may explicitly
reconnect or switch the provider account to restore capacity while keeping the
selected models, providers and reviewer roster unchanged.

Each invocation retains logs, durations and a candidate-content hash under
`.agent-layer/tmp/qualification-*/`. Native runs also retain their own
artifacts. The local `go.log` is raw `go test -json` output, and the `go` step in
`report.json` lists every skipped test under `skipped`; a skip is not a pass. A
step that could not be started records its spawn `error` code. A failed run
records `failure: {reason, message}`, where `reason` is `missing_prerequisite`,
`step_failed`, `spawn_error`, `candidate_unidentified`, `candidate_changed`, or
`internal_error` for an unexpected script fault. The script rejects candidate changes during a run.
The candidate is the tracked files plus untracked, non-ignored files inside a
tracked top-level directory or reachable by Go; other untracked paths (such as
root-level editor or IDE state) and nested repositories are excluded, so stage a
new top-level input before qualifying it. Do not delete
evidence automatically or describe results from an older candidate as current.
The script does not automatically clean up containers or test data.

## Heartbeat and preparation logs on a live installation

On an authorized disposable installation, use a normal review, a slow review
with a detached extraction, a retry or failure, and a full-hour case to verify
the deployed log delivery and volume.

- In CloudWatch, check that the container writes its first INFO `heartbeat`
  promptly after startup and attempts another once a minute while the command
  lives. Record each task's lifetime and compare the last heartbeat sequence
  with the task's observed exit. Record startup omissions and delivery gaps.
- Compare live `memory_bytes` and `cpu_percent` with ECS metadata observations
  and the existing cumulative `task_resource_usage` summaries. Confirm that
  `part` follows the stage's top-level timing records, or names `finalize` and
  normalization's `initialize_durable_timing` where those have none, and that
  the agent-output count grows during native review and detached extraction.
  Check that evidence retention and stdout outcomes still match the stage's
  existing contract.
- Verify successful normal Lambda preparation, ECS fallback, and fixture
  preparation emit INFO `preparation_completion` after their respective
  commits. Check the reported scope against the manifest, and exercise failed
  commits and replay. Use the run and invocation or task IDs to correlate the
  log with the stored result.
- Record the count and ingested bytes of both added event types. For planning,
  10 starts and 17 task-minutes estimate 27 heartbeats and one Lambda
  preparation line, about 15.35 KB in total at 550 bytes per heartbeat and
  500 bytes per Lambda line. An ECS preparation line uses 650 bytes in that
  estimate. Measure billed volume on the installation.

## Stop logging on a disposable installation

Check the production log streams and CloudWatch delivery for the task
container and the `ecs-stopped` Lambda. Use a disposable workload to observe a
MAR `StopTask` request, an operator stop, OOM, ordinary nonzero exit, hard
completion exit and a pre-start image pull failure.

- Match the request and outcome by task ARN. Verify when ECS carries MAR's
  exact requested reason into EventBridge and which start, exit and reason
  fields ECS supplies. Compare the screened log fields with the corresponding
  STOPPED receipts.
- Check that replay of an accepted event leaves one unchanged receipt and
  writes the kill line again. Verify Warning for a matching MAR workflow
  request and Error for an external stop or confirmed OOM. Check that ordinary
  and pre-start exits produce no kill line.
- Check coverage for review, extraction and normalization and the absence of
  kill records for preparation, finalization, sign-in and catalog tasks.
- Verify delivery under log-stream pressure and check incremental billed bytes.
  Check OOM alarm delivery when the Error-filter alarm has been deployed.

## Trigger and admission corpus

Retain independent expected admission/side-effect behavior for real webhook,
settings, coverage, and recovery cases. Use the production public boundaries
and controlled external protocol responses. The retained extraction corpus and
provenance are indexed in
[retained-audit.md](../internal/normalize/testdata/retained-audit.md); current
admission/recovery cases live with their boundary tests. Historical run reports
are [indexed separately](history/README.md), not qualification instructions.

## Antigravity renderer stall containment

Antigravity remains enabled. Its native process is stopped when both stdout has
made no progress for two minutes and the native PID has continuously consumed at
least 80% of one CPU core during that period. Busy child tools, quiet network
waits, and missing CPU measurements do not establish this condition. The existing
overall deadline still bounds those cases.

MAR retains an `antigravity_stall` process event, requests Go diagnostic stacks
with SIGQUIT, keeps native-log/stderr capture active, and performs bounded
process-group cleanup. The result is `native_failed`, not successful partial
output. It is not automatically continued. Other successful reviewers still
proceed through extraction, grouping and publication; the failed reviewer is explicitly
identified by the existing availability summary. If no reviewer succeeds, the
run remains failed. This contains the native rendering defect; it does not fix it.

## Resume review qualification

The offline recovery tests chain reporter, signed Check action, webhook,
controller, reused native output, fresh extraction/grouping, finalizer, and
publication readback. They cover concurrent/stale requests, revoked grants,
corrupt evidence, active predecessor tasks, lost launch responses, and deployment
changes. Controlled provider/GitHub responses prove MAR's contracts, not live
provider allowance or GitHub delivery. Conditional transactions additionally use
the loopback service integration suite.

`hosted-fixture --usage-limit` injects native/extraction usage-limit failures
without provider credentials or GitHub publication. Its success means injected
outcomes were retained. The deployed Check/recovery lifecycle is qualified below.

### Hosted resume canary

The repeatable hosted qualification is the resume canary, an opt-in
development workflow that exists only when the stack is synthesized with
`-c resumeCanaryRepository=<owner>/<name>`. It is absent by default, and
`scripts/package-release.mjs` passes no such context when it builds release
templates.
It runs the live admission, preparation, Check reporting, recovery controller
and finalizer publication against real GitHub, but its reviewers, extraction
and grouping are the credential-free fixture tasks: no provider or model is
called. Its original attempt commits an injected Codex usage limit and
usage-limit extractions, the eligible PR 31 shape; every recovery generation
runs the same fixture tasks with success. Only an operator with AWS
permission to start it can do so, only for that repository and only as a
manual start: the webhook cannot start it, its first state rejects any other
repository or an automatic start, that rejection opens no Check, and a
recovery always runs on the workflow of its original execution. AWS resources
used by the run are billed normally.

Check run events need no App setting: GitHub subscribes an App with Checks
write permission automatically. Prerequisites: a private canary repository with
the MAR App installed, review settings for it enabling Codex and at least one
other reviewer (the start refuses anything less, because recovery can only
prove reuse of a sibling that succeeded), a disposable pull request, and a
signed-in GitHub account that is the MAR owner or a management administrator.

1. `go run ./cmd/reviewer hosted-start --resume-canary --repo <owner>/<name> --pr <number> --providers codex,<sibling>`
   passes only when the injected outcomes are committed and prints the run
   ID. It checks retained artifacts only, not GitHub.
2. On the pull request, confirm the **Multi-Agent Review** Check for that run
   shows "Review incomplete — action required" with **Resume review**. If it
   does not, investigate the run's `review_report_completed` and
   `review_resume_unavailable` records; the run is not ready. Otherwise choose
   **Resume review** and confirm a `webhook_decision` record with
   `response_status` `202`
   for that `check_run` delivery.
3. Confirm exactly one `resume-<run-id>-1` execution on the canary workflow.
   `--providers` selects provider types, so every enabled instance of them
   runs. In `runs/<run-id>/recovery/1/execution-input.json`, each successful
   sibling instance has `reuse_native: true` and its original
   `provider_attempt_id`, and each failed Codex instance has a new attempt ID;
   that execution's history shows one review task per failed Codex instance,
   none for reused siblings, and an extraction task for every instance.
4. Confirm the new attempt Check runs and then shows "Review published", the
   old Check reads "Superseded by recovery attempt 1" without its button, and
   exactly one submitted review exists on the pinned commit
   (`gh api repos/<owner>/<name>/pulls/<number>/reviews`). The fixture review
   text is not assessed.
5. Revisit both Checks: the superseded Check and the published Check offer no
   **Resume review** action. Confirm no `resume-<run-id>-2` execution started.
6. Optionally, use GitHub's generic **Re-run** control and record its event and
   decision. This observes event routing, not recovery controller idempotence.
7. Close the pull request without merging (`gh pr close <number> --repo
<owner>/<name>`).

The dedicated **Resume review** path qualifies GitHub delivery from an
authorized account, recovery lineage, native-output reuse, Check transitions
and single publication on the deployed candidate. Checking the completed
Checks' actions does not exercise duplicate requests through the recovery
controller. An unauthorized account and a duplicate `check_run.requested_action`
delivery require separate negative tests.

If the optional generic **Re-run** click delivers `check_suite.rerequested`,
MAR ignores that suite event. That observation does not prove recovery
controller idempotence. The direct `check_run.rerequested` compatibility path
remains implemented; **Resume review** is the documented recovery action.

The canary does not prove a provider's own usage-limit wording, real provider
capacity or provider review content; normal `ship-pr` remains the first real
review validation, and the canary is not a prerequisite for it.

A completed Check cannot return to `in_progress`; each recovery therefore
creates a same-name Check with a distinct attempt identity. This canary does not establish required-check mergeability. If requiring MAR
is proposed, separately verify under
a required-check ruleset that a running recovery blocks merging and a successful
one permits it without altering the original failure or weakening the ruleset;
primary GitHub docs do not establish latest-same-name App Check mergeability.
If the old failure still blocks, stop for a user decision rather than changing
it to neutral. Offline replay does not satisfy these live gates, and the
canary's injected failures qualify recovery, not provider behavior. Required CI
never calls a live account.

### Muse native contract

Build the candidate, extract its pinned Muse executable and run the native tests
within one owned image lifetime:

```bash
node scripts/qualify-images.mjs --targets muse -- go test ./internal/reviewer -run '^TestMuseNative' -count=1 -v
```

The wrapper sets `MAR_MUSE_BINARY` for the consumer, then retires its temporary
reference and unchanged, unused executable input. Lightweight input provenance
and test reports remain; the extracted executable is disposable.
For an externally supplied executable, set `MAR_MUSE_BINARY=/absolute/path/to/muse`
when running `node scripts/qualify.mjs local` or the focused Go test above.
CI extracts the executable from the built image and runs the native tests.
The tests exercise browser device login, key minting, credential publication,
shared file writes, and a complete headless review using only loopback endpoints
and synthetic credentials. They qualify transport and storage, not live
subscription entitlement or provider judgment.

### Antigravity offline startup and deadline

Build the pinned `antigravity` image and set `MAR_ANTIGRAVITY_IMAGE` when running
`node scripts/qualify.mjs local`, or run
`MAR_ANTIGRAVITY_IMAGE=<candidate-image> go test ./internal/cloudstage -run '^TestAntigravityRuntimeOfflineDeadline$' -count=1 -v`.
The check executes the actual adapter/native print invocation with synthetic
flat/nested credentials, a trusted root parent and native UID 65532, a read-only
image and networking disabled. It verifies bounded host cancellation during
unreachable-service startup, retained termination evidence, unchanged credentials
and absence of a successful output. This covers native startup/argument and
failure boundaries; it does not claim a successful upstream model response or
live entitlement. The native test refuses a network interface other than loopback. Existing PR and
release qualification jobs build the Antigravity image and enable this check;
no new CI job is introduced.
