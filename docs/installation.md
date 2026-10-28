# Installing on AWS

The current installer is the packaged `mar` CLI. It installs into your AWS
account and opens browser-based GitHub setup and the hosted management dashboard.
It needs no repository checkout, Go, Node.js, CDK, or Docker. The browser path is documented in [browser-installation.md](browser-installation.md);
its interface5 cutover and live qualification prerequisites are tracked separately.

## Prerequisites

- Access to a published release and its digest-pinned ECR Public images.
  Public image access is separate from commercial-use licensing.
- AWS credentials for a dedicated non-production account in a commercial AWS
  region supporting the release's Aurora PostgreSQL/Serverless v2 capabilities.
  Use a short-lived administrator deployment identity, such as IAM Identity
  Center / SSO or an assumed role; installation creates IAM roles and policies.
- **10 available unreserved Lambda concurrency slots** for a fresh installation.
  No function has a positive reservation. Background status work queues outside
  Lambda; other functions in the account compete for the same capacity. A quota
  increase is an optional throughput improvement. The installer checks available
  unreserved capacity and fails before creating resources if it is unknown or
  below 10; it does not request increases.
- Fargate capacity for your enabled reviewers and overlapping runs. The initial
  four-reviewer configuration can run four 1-vCPU review tasks concurrently;
  configurations can enable up to ten reviewer instances. A smaller deterministic
  fixture does not qualify native-review capacity.

AWS compute, requests, storage, and verification are billable. Paused Aurora
compute and idle review workers do not eliminate retained storage/backup costs.
Provider subscriptions and usage are separate.

## Download

Choose a published version and your platform: `darwin_arm64`, `darwin_amd64`,
`linux_arm64`, or `linux_amd64`. Download into a fresh directory for each release.
This example uses Apple Silicon; GitHub CLI is a download option, not an
installer dependency.

```bash
gh release list --repo conn-castle/multi-agent-reviewer
export MAR_VERSION='<published-version>'
mkdir "mar-$MAR_VERSION"
cd "mar-$MAR_VERSION"
export MAR_ARCHIVE="mar_${MAR_VERSION}_darwin_arm64.tar.gz"
gh release download "$MAR_VERSION" --repo conn-castle/multi-agent-reviewer \
  --pattern "$MAR_ARCHIVE" --pattern checksums.txt
awk -v archive="$MAR_ARCHIVE" '$2 == archive { print }' checksums.txt | shasum -a 256 --check
tar -xzf "$MAR_ARCHIVE"
./mar version
```

Verify that the checksum command found and passed the archive's entry before
extracting. Checksums detect corruption; their trust comes from the same
release channel, not a separate signature. The binary contains its templates
and digests and needs no adjacent files. It never updates itself. Move it onto
your PATH if desired; examples below use `./mar`.

## Install

For an already configured SSO profile, start device authorization:

```bash
aws sso login --profile your-profile --use-device-code --no-browser
```

Follow AWS's printed approval link/code. `mar` uses the normal AWS credential
chain. Image pulls authenticate with those customer AWS credentials using
`ecr-public:GetAuthorizationToken` and `sts:GetServiceBearerToken` in us-east-1,
regardless of the selected deployment region. No vendor GitHub or registry token
is needed; public authorization failure stops installation. Images are copied
to ordinary customer ECR in the selected region before Lambda/ECS deployment.
See [distribution prerequisites and costs](ecr-public-distribution.md).

For a GitHub organization:

```bash
./mar install --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1 \
  --github-organization YOUR_GITHUB_ORG --github-admin YOUR_GITHUB_USERNAME
```

For a personal installation, replace the GitHub options with
`--github-personal YOUR_GITHUB_USERNAME`. That user is the initial administrator
unless `--github-admin` overrides it. `--github-admin` alone is invalid.
`--account` checks the authenticated identity; it does not select credentials.
The CLI prints the account, region, release, and resource summary and asks you
to type the account number. `--yes` skips only that confirmation.

Installation checks identity/ownership/quota/image access, creates the retained
`MarAssets` bucket and image repository, copies the release's nine digest-pinned
images without Docker, and deploys `MultiAgentReviewer`. One secure setup link
asks you to create the customer-owned GitHub App and choose repositories. GitHub
sends its credentials directly to the installation; you do not download/copy keys.
The installer saves them in SSM SecureString, verifies configuration/access,
and prints the management URL and verification command.

The App requests these repository permissions:

| Permission    | Access          | Purpose                                            |
| ------------- | --------------- | -------------------------------------------------- |
| Contents      | Read            | Repository snapshot                                |
| Pull requests | Write           | Read PRs, publish reviews, acknowledgment reaction |
| Checks        | Write           | Progress, failures, Resume review action           |
| Metadata      | Read, automatic | Repository identity                                |

No organization/account permissions or commit-status permission are required.
Native reviewers receive no GitHub installation token. If permissions change,
the installation owner must approve the request in GitHub. Webhooks subscribe
to pull-request events and Check run events; comments do not trigger reviews.

Omitting GitHub options installs infrastructure only. Resume connection with the
same AWS scope:

```bash
./mar github connect --organization YOUR_GITHUB_ORG --admin YOUR_GITHUB_USERNAME \
  --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

Use `--personal YOUR_GITHUB_USERNAME` for a personal App. Rerunning resumes a
recoverable onboarding attempt rather than creating a second App. Templates,
credentials, and existing state are not taken from another development account.

## Verify infrastructure

```bash
./mar verify --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

Verification runs billable real AWS fixture tasks through preparation, parallel
branches, extraction, grouping, and history, including a simulated provider
failure. It does not invoke native subscription agents, authenticate provider
accounts, or publish to GitHub. It checks committed outcomes, not just the
workflow's `SUCCEEDED` status, and prints the execution ARN.

The wait uses the deployed workflow deadline plus ten minutes. Missing deployment
snapshot metadata fails before starting; update the installation rather than
assuming a timeout. `fixture_unobserved` means completion could not be observed,
not that execution failed. Inspect the ARN in Step Functions: interrupted local
waits do not stop AWS, a failed describe requires investigation, and a deadline
requires checking the still-running execution. Avoid starting another billable
fixture until the first is understood. See [diagnostics](review-evidence.md).

## Management sign-in and access

Open the printed management URL and sign in through the same customer-owned
GitHub App. The initial owner grants access by GitHub username after confirming
the linked numeric identity. Every added user is an administrator; the owner
cannot be removed in the UI. Grants follow stable account IDs across renames.
Organization membership alone does not grant or revoke access; teams, viewer
roles, invitations, and Enterprise Managed User discovery are not implemented.

Sessions last eight hours. Logout removes the session. Revoked users are rejected
on subsequent authorization checks, including after re-add; an already-authorized
operation may finish. GitHub user/refresh tokens are not retained. This does not
independently enforce an organization's MFA/SSO policy. Retry rate-limited username
lookups later. Repeated sign-in clicks reuse the pending redirect.

For management OAuth/owner recovery on an **already connected App**:

```bash
./mar access configure --owner YOUR_GITHUB_USERNAME --client-id YOUR_APP_CLIENT_ID \
  --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

The CLI prompts for the client secret without echo (stdin is also supported),
saves SSM configuration, and prints the Callback URL to set in GitHub. Complete
browser sign-in to verify it. Adding `--replace` resets owner/grants and
invalidates previous sessions; it does not reset review credentials. This command
configures management only: using it before App connection can block
`mar github connect`. See [GitHub recovery](#github-connection-recovery).

## Connect reviewer accounts

The dashboard lists Codex, Claude, Antigravity, Grok, and Muse. Connect enabled
reviewers and the agents selected for normalization and combination, even when
those agents are disabled as reviewers.
Choose **Connect** and wait for the private task to display its approval link.

- **Codex, Grok, Muse:** approve the displayed device link/code and return to MAR.
- **Claude, Antigravity:** open the link, sign in, and paste the entire one-time
  authorization code into MAR, including any `#` suffix; choose **Complete connection**.

Duplicate clicks/retries reuse an active attempt. Status checks do not replace
code-entry fields. **Connected** requires successful native login and saved
credentials; cleanup continues separately and failures remain visible. You never
copy credential files. Claude saves a native setup token in SSM; the others save
only required credentials in private EFS.

The page shows account metadata exposed by the last saved login, including email
where available and Codex's reported plan/account ID. Claude's setup-token flow
provides no email; missing metadata is unavailable, not an invented identity.
Older receipts may require reconnection to capture identity. Saved connection
success is not a live entitlement or remaining-allowance check.

Closing the page does not cancel login. Native login allows fifteen minutes;
AWS preparation/execution together allow twenty. After AWS timeout/operator stop,
retry can remain withheld for seventeen minutes so the previous task can stop.
Ordinary stopped-task failures can be retried immediately; expired device codes
are not reused. Do not run CLI and browser login simultaneously for one provider.

Muse is opt-in: after connecting it, add a Muse entry in **Review settings**.
Connecting an account does not change the saved roster. Setup checks installation
defaults and authorized repositories' effective overrides, including the agents selected for normalization and combination.
A partial/unavailable GitHub repository list is not proof a repository lacks access.
Use **Manage repositories** in GitHub, then reload when access cannot be checked.

Once setup is complete, open a PR or push reviewable changes in an authorized
repository. Follow the **Multi-Agent Review** Check and read its combined review.
This first real run validates subscriptions, webhook delivery, execution, and
publication; setup receipts and the deterministic fixture do not establish that.

## Configure reviews

**Installation defaults** apply until a repository customizes a complete settings
block. The reviewer list is one block: membership, order, labels, enabled state,
models, reasoning, and review intensity are saved together. Normalizer settings
(agent, model, reasoning), combiner settings (agent, model, reasoning), and the
follow-up count are separate blocks. Customizing one never customizes another.
Each block displays its source and one inherit/reset control. Inherited values
remain visible and read-only until you customize the block. Reset restores the
entire block to current installation defaults; later default changes then apply.
A customized block keeps every saved value even if installation models, agents,
reviewer IDs, or membership change. Saving converts released sparse overrides to
complete blocks using their effective values against the pre-edit installation
defaults; reading settings and retained run history does not rewrite them.
Reload after a concurrent-save conflict rather than overwriting it. If GitHub
cannot list repositories, installation defaults remain editable.

The **Available models** panel caches choices discovered through Agent Layer's
native `dispatch options` metadata. Connected providers refresh daily, after a
reconnect or CLI image change, and when you choose **Refresh models**. Discovery
runs in that provider's deployed image and does not call a model. Until the first
successful refresh, the panel labels the bundled choices as packaged. Failures
are shown without replacing the last successful choices. Refreshing preserves
saved selections, Custom IDs, and unsaved form edits; it does not save settings.
The installed CLI's catalog determines which version IDs appear: an alias such
as `haiku` can be advertised without an explicit version ID.

Reviewer entries have stable identities and independent enable/model/reasoning
selections. Multiple configurations of one provider are allowed, up to ten enabled
entries. Removing/reordering a card does not turn it into another reviewer.
Suggestions come from Agent Layer dispatch options; syntax validation does not
prove account/model entitlement. Claude review intensity is separate from
reasoning effort. Fixed Antigravity model variants determine their reasoning
suffix. Grok's fast option is separate from low/medium reasoning.

**Normalize the findings** and **Combine the findings** each have independent
agent, model, and reasoning controls, at installation and repository scope.
Connect both selected agents; disabling an agent as a reviewer does not disable
its normalization or combination role. Existing shared selections keep using
Codex for both stages until changed. Antigravity controlled stages require model
variants ending in `-low`, `-medium`, or `-high`, with matching reasoning; Agent
Layer selects the tier through the model ID rather than a separate effort flag.
Other Antigravity stage selections are rejected explicitly. Raw Antigravity
reviewers retain their separate native effort support. Disabling all reviewer
entries stops new reviews.
Changing settings does not start a run or redo the current commit. New setting
formats can make older releases unable to read retained snapshots; do not roll
back or rewrite immutable history without a schema-compatible plan.

Automatic reviews default to an initial review plus **two follow-ups**, including
drafts. The follow-up setting changes the saved allowance for subsequent admission.
Duplicate/no-diff triggers consume no allowance and create no Check. Failed
admitted reviews can consume allowance. All reviewers share one reviewed-commit
checkpoint; a verified successful native reviewer advances it, even if subsequent
extraction/publication fails. Failed or newly added reviewers do not have separate
catch-up coverage. Operator starts bypass automatic limits and deduplication and
run the selected reviewers afresh; they are not Resume review.

## Recover an eligible usage-limit failure

An eligible failed Check offers **Resume review**. GitHub's generic **Re-run**
button is not this action. Restore provider capacity by reconnecting/switching
accounts or waiting for reset, then choose Resume on the **latest** failed Check.
Only the MAR owner or a current management administrator can start it.

Recovery pins the original commits/settings, reuses successful native reviews,
reruns failed native reviewers, and reruns extractions in a new generation. It
uses the deployed release and incurs usage. Missing evidence, a different failure,
or unproven predecessor termination requires investigation instead. Each attempt
gets a new Check; the failed predecessor remains linked and truthful. Stale
controls do not create another generation. Reconnecting alone does not retry an
already claimed head. See the [hosted canary](review-qualification.md#hosted-resume-canary).

## Updates

Download the new packaged binary, then run the same scoped `mar install` command.
An older installer never fetches newer application code. Existing provider accounts,
settings, and history stay in place; do not reconnect merely to update.
The old reserved development installation requires the
[controlled transition](#maintainer-transition-from-the-sole-reserved-development-installation)
instead of this ordinary update procedure.

1. Set **reserved concurrency to 0 on both the Webhook and Management Lambda
   functions**, record their previous concurrency settings, and pause CLI/operator
   starts during the maintenance window. Management admits provider connections,
   settings changes, and scheduled/connect/deployment model catalog refreshes;
   pausing only the webhook leaves those automatic starts active. The installer
   inventories/stops owned work but does not establish an atomic admission lock.
   This procedure requires both functions' reserved concurrency to remain
   unchanged in the release's ordinary change sets. Inspect those properties
   before applying the release: an intentional concurrency change or a
   drift-reconciling update can undo the operator's pause. Such an update needs
   a maintenance plan that keeps admission disabled throughout; setting the
   functions to zero only before the update is insufficient.
2. Apply the new release. A changed application update force-stops ongoing reviews,
   fixtures, login tasks, and catalog discovery, verifies they stopped, then applies validated changes.
3. Complete interruption reporting and any exact-release retry before moving to
   another release. For the default unreserved installation, restore both functions
   with `aws lambda delete-function-concurrency --function-name <owned-function>`
   only after the stack is terminal and interruption reporting finishes. Do not
   restore a positive reservation. Scheduled
   refresh events can then retry. Run infrastructure verification and a real PR
   afterward.

Interrupted review Checks say **Release interrupted review** with failure. Saved
credentials/published reviews are not undone, and interrupted work is not restarted.
Connection retries retain the stop delay. A reporting failure can happen after
the release was installed: keep starts paused and rerun **that exact release**
to repair Checks. Same-release reruns, empty change sets, fresh creates, and
asset-only work do not stop new work again; reporting can still be replayed.

Updates are assets-first then application, not atomic across both stacks. Partial
failure may leave assets ahead; retry the same release. AWS deployments continue
if the local CLI stops. The installer checks stack ownership, release identity,
all change-set pages, and storage references. It refuses removals/imports,
unowned stacks, concurrent unrelated updates, and replacing persistent or workflow
identities. Migration refusals are not instructions to delete the installation.
It is not a general database migration or backwards-compatible rollback engine.

The deployment identity also needs stack resource listing, workflow listing/
description/stopping, ECS task listing/description/stopping, status FIFO send,
and artifact receipt read/exact-list permissions. Rejected executable
plans are deleted; if deletion fails, the installer identifies the plan and
explicitly warns against executing it. Ordinary updates also refuse changes to
Webhook or Management's reserved concurrency. Direct CDK/CloudFormation updates or older installers
bypass interruption safeguards. Use the packaged guarded installer for updates;
[development](development.md#deployment-and-release) describes maintainer preparation.

## GitHub connection recovery

A secure onboarding link expires after 24 hours. Rerun the same scoped connection
command to resume an attempt that already holds the App result. Expired pages
remain invalid; a resumable stored result need not be discarded. An expired attempt without usable result/markers can start a new request. The
one-hour expiry grace controls cleanup of old request records, not starting a
replacement credential-free attempt. Credential-read throttles/denials are read failures,
not proof that the App should be replaced.

For `app_settings_mismatch`, `result_invalid`, or `attempt_failed`, use the
attempt ID/owner/App slug named by the error. If abandoning that failed attempt,
remove its SSM parameters in this order: **result → complete → ready → failed →
conversion → request last**, then remove the unused App in GitHub and rerun connection.
Request-last preserves discoverability if cleanup is interrupted. Never remove
another attempt or an App still used by the installation.

The same inspection and request-last cleanup applies to an abandoned manifest
conversion with a `conversion` marker but no saved `result` (for example, the
one-time callback was lost or expired). Inspect the existing GitHub App and AWS
state before deciding it is unused. An expired attempt reports these steps;
an unexpired attempt remains bound to its original callback. Do not remove the
marker automatically or create another App to bypass an uncertain conversion.

A connection consists of stack `GitHubAppId` / `GitHubInstallationId` and
SSM SecureStrings `/multi-agent-reviewer/github-app/private-key`,
`/multi-agent-reviewer/github-app/webhook-secret`, and
`/multi-agent-reviewer/management/oauth`. Onboarding attempts are under
`/multi-agent-reviewer/github-app/onboarding/`. Recovery refusals name the
specific missing/conflicting state:

| Error                         | Recovery                                                                                                                                                                                                                                |
| ----------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `connection_partial`          | Reconcile both App/installation IDs to the intended App, or deliberately clear an unused partial setup before reconnecting.                                                                                                             |
| `connection_inconsistent`     | Generate a new private key in the connected App and save it as its SecureString; for a missing webhook secret, set a new secret in GitHub and save the same value in SSM. Use `mar access configure` for missing management OAuth only. |
| `credentials_without_attempt` | Reconcile IDs to the App still in use, or remove only abandoned credentials/App before starting again. Management OAuth alone may have been written by `mar access configure`.                                                          |

When changing stack IDs, retain the current template and every other parameter.
MAR has no review-App adoption/repair command; management OAuth recovery alone
cannot connect a review App. A changed dashboard URL requires updating the App's
callback. Do not guess credentials or repeatedly create Apps to mask inconsistent
state. Use [diagnostics](review-evidence.md) with the reported AWS/GitHub identifiers.

## Data retention and removal

There is no uninstall command or implicit wipe. Artifacts/images, EFS credentials,
Aurora/history, secrets, and management state can be retained after stack removal.
Aurora deletion protection and seven-day backups are separate from indefinite
resource retention. Removing the application stack removes its S3 deletion-deny
policy but does not delete the retained bucket. Storage remains billable.

Removal of retained data is a separate deliberate operation, not an update or
troubleshooting shortcut. Inspect resource ownership and the data you need to
preserve before authorizing deletion. See [architecture](architecture.md#runtime-installation-and-retention).

## Further reference

- [Diagnostics and timings](review-evidence.md)
- [Development and release production](development.md)
- [CLI upgrade contract](cli-upgrades.md)
- [Qualification gates and limitations](review-qualification.md)

## Shared Lambda capacity and ordered reporting

ReviewStatus consumes one private SQS FIFO queue, with constant group
`review-status`, batch size 1 and event-source maximum concurrency 2 (AWS's
minimum; the single group actually permits one writer). SFN, EventBridge,
signed Resume requests and installer interruption repair all use that boundary.
Native reviews remain parallel Fargate work. Public Webhook and Management
requests still need shared Lambda capacity; arbitrary account traffic can cause
visible request failures. Retry a failed user action explicitly; no mutation or
login reset is automatically replayed to hide contention.

The worker timeout is 90 seconds, with at most 70 seconds for work and the
remaining time for durable delivery receipts and callbacks. Its work clock starts
on dequeue. Workflow callback waits are at most 1,200 seconds, capped by the
original execution hour, without a heartbeat timer. One crashed receive can hold
the whole group for the 540-second visibility timeout (nine minutes). The wait
allows one such stall plus six worst-case 90-second reports; repeated failures
or arbitrary backlog can still exhaust it. Reporting then stays visibly unknown
or unverified, never successful by assumption.

Monitor SQS `ApproximateAgeOfOldestMessage`, visible/in-flight message counts,
DLQ depth, Lambda Throttles and ERROR logs (`status_queue_*` and
`review_status_update_failed`). These metrics do not send notifications by
themselves. Source retention is one day, FIFO DLQ retention 14 days, with ten
receives before redrive. The artifact bucket retains immutable `status-queue/`
claims/results beyond that lifetime and denies object deletion. Never log queue
bodies: workflow task tokens and signed Resume action data are private.

A completed delivery replays only its bounded receipt/callback. A report claim
without a result means an uncertain effect and never automatically repeats a
GitHub write. Malformed messages and known report failures are acknowledged and
logged so they do not block the group for another nine minutes. Failed callback
transport or unresolved pre-claim infrastructure may cause redelivery. Corrupt
stored receipts or mismatched claim/receipt identities fail a waiting workflow
with `ReportFailed.invalid_evidence` and an ERROR log, then acknowledge delivery
so immutable poison evidence does not block every PR. The stored evidence is
preserved for explicit reconciliation; acknowledgment never confirms reporting.
Temporary receipt/claim storage failures still redeliver. A repeated ingress
nonce with the same complete payload shares its claim/result even when SQS
assigns a new message ID after the deduplication window. Resume
controller errors are acknowledged with an actionable `status_queue_resume_failed`
log and no reporting claim; the existing recovery authority allows an explicit
retry without holding the shared group. Rejected workflow envelopes with a
readable callback token fail that task promptly. Transport accepts up to the
256 KiB Step Functions payload limit. SFN sends are not automatically re-enqueued
on service errors; they follow the explicit reporting-failure path instead of
relying on speculative error names or replaying an uncertain send.

For DLQ recovery, first inspect private delivery evidence and reporter logs,
resolve permissions/capacity, and confirm canonical execution/Check state. Do
not bulk redrive uncertain claims or change message bodies to force reporting.
An expired/closed callback cannot resume its SFN task. Use a new explicit repair
or terminal refresh only after reconciling an uncertain GitHub creation; operator
repair uses a fresh nonce and polls its own receipt outside Lambda. Enqueue
acceptance alone never confirms reporting. Successful deliberate no-Check skips
remain successful. Keep starts paused until interruption reporting is confirmed.
The installer enqueues the complete interruption batch before polling all pending
receipts under one bounded 20-minute operation. Arbitrary backlog can still
exhaust that bound. An explicit rerun uses fresh repair nonces and may report
previously confirmed executions again; Check identity still comes from canonical
execution/external-ID reconciliation, not from transport receipts. Reconcile
uncertain GitHub creation before retrying; this is not exactly-once publication.

## Maintainer transition from the sole reserved development installation

The previous reserved installation is not a zero-pause upgrade target: removing
Management's reservation during an update can erase an operator's concurrency-0
pause. Use a separately reviewed admission-stop and rebuild procedure; this is
not an automatic migration feature. Ordinary updates reject the unsupported
inventory before asset changes or image copies. No rebuild is performed by
local verification.

Before any infrastructure change, inventory and export **all** data and
configuration: S3 objects/versions including frozen inputs and receipts,
Aurora history with a verified restore, DynamoDB settings/auth/recovery state,
SSM parameters and SecureStrings, Secrets Manager versions, EFS provider state,
GitHub App ownership/private key/webhook configuration, deployment provenance,
retained queues and any undelivered messages, and operational evidence/logs.
Keep exports private. Record resource identities, counts/checksums, backups and
restore checks before approving a rebuild. Retained CloudFormation resources
alone do not prove that all data is preserved. Review imports/bindings and verify
restored data/configuration before enabling admission. Do not delete the old
resources until preservation and restored behavior have been independently
confirmed by the maintainer.

Live qualification is still required at the actual observed regional quota:
record STS identity and `GetAccountSettings` first. Run six reviewer branches
with dashboard reads, controlled capacity rejections, backlog drain, delayed
terminal/refresh events, Check identity uniqueness, Resume and guarded release
interruption repair. A larger quota or function reservation set to ten does not
establish behavior in an actual ten-slot account. Native/provider/Fargate quotas
and end-to-end latency require separate qualification.
