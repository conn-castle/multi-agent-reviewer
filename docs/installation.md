# Installing and maintaining MAR on AWS

Install MAR from your account at [multiagentreviewer.com](https://multiagentreviewer.com)
through the [online documentation](https://multiagentreviewer.com/docs) and the
[browser installation architecture](browser-installation.md).
There is no public MAR CLI or platform archive. The internal installation engine,
browser worker, developer reviewer tools and native provider CLIs remain separate.
Published availability still depends on the release and distribution qualification
gates; a source build or local test does not make a release available.

## Recommended AWS setup

Use a dedicated AWS Organizations member account for each GitHub user or
organization whose repositories you want MAR to review. Name the AWS account
`mar-{github-account}`, using the GitHub login or organization name that owns
the repositories. For example, use `mar-example-org` for `example-org` and
`mar-example-user` for `example-user`, even if the same person administers both.

MAR supports one installation per AWS account across all regions. Each
installation connects to one GitHub App installation and can review multiple
repositories owned by that GitHub account. To review both personal and
organization repositories, use two AWS member accounts in the same AWS
Organization. You can manage both installations from the same MAR website
account and use the same GitHub user as the administrator for both.

1. **Create the member account.** Sign in to the AWS Organizations management
   account with an authorized role. Under **AWS accounts**, choose **Add an AWS
   account → Create an AWS account**. Enter the `mar-{github-account}` name
   and a root email address or alias you control that is unique to this AWS
   account. Wait for the account to become active and record its 12-digit ID.
   Use your organization's account factory if it manages provisioning through
   AWS Control Tower. [Create a member account in AWS Organizations](https://docs.aws.amazon.com/organizations/latest/userguide/orgs_manage_accounts_create.html)
2. **Assign AWS sign-in access.** In IAM Identity Center, assign your installer
   user or group to the new account using an existing permission set that can
   deploy MAR. If your organization uses `AdministratorAccess` for this work,
   assign it on the dedicated member account. Wait for the assignment to
   complete, then sign in through your existing AWS access portal and verify
   the account ID. For CLI access, configure an SSO profile for the new account
   and verify it with `aws sts get-caller-identity --profile PROFILE --query Account --output text`.
   [Assign access in IAM Identity Center](https://docs.aws.amazon.com/singlesignon/latest/userguide/assignusers.html)
3. **Verify the destination.** Check the account ID and the
   [prerequisites](#prerequisites). Before starting fresh, check your MAR
   **Installations** list and AWS CloudFormation for an existing setup in
   this account. If you find one, continue the saved setup in its original
   Region.
4. **Start browser setup.** In your
   [MAR website account](https://multiagentreviewer.com/account), open
   **Installations → Install MAR**. Enter the new AWS account ID and a supported
   Region, choose IAM Identity Center sign-in, and use your existing AWS access
   portal. Confirm the account ID and Region in AWS before approving the
   CloudFormation setup stack. In **Connect GitHub**, choose the GitHub personal
   account or organization that owns the repositories you want MAR to review.
   [Browser setup and sign-in](#browser-setup-and-sign-in)

You can bring an existing dedicated MAR account into this naming scheme by
updating its AWS account display name in place. Verify its account ID before
and after the rename. MAR uses that ID, so the existing installation and
review history stay with the account. [Update an AWS account name](https://docs.aws.amazon.com/accounts/latest/reference/manage-acct-update-acct-name.html)

## Prerequisites

- Access to a published release and its digest-pinned ECR Public images.
  Public image access is separate from commercial-use licensing.
- AWS credentials for a dedicated account in a commercial AWS Region
  supporting the release's Aurora PostgreSQL/Serverless v2 capabilities.
  Use a separate non-production account for test installations.
  Use a short-lived administrator deployment identity, such as IAM Identity
  Center / SSO or an assumed role. Installation creates IAM roles and policies.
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

## Browser setup and sign-in

Start from your MAR account, select the intended AWS account and region, and
follow the browser approval. Existing installations are not cleared or adopted.
The GitHub user approved as the installation administrator creates the private
GitHub App under the selected personal account or organization and confirms
setup. The App credentials go directly to customer AWS. Sign in to the customer
dashboard with GitHub. The installation administrator can grant other users
access to manage reviews and settings.

Installation progress remains the entry point for interrupted setup. Preserve the
App, credentials and AWS resources when setup reports an inconsistency. Do not
create another App or delete stacks to retry. Read the exact setup diagnostics
before repairing a missing credential or resuming the saved installation.

## Connect reviewer accounts

The dashboard lists Codex, Claude, Antigravity, Grok, and Muse. Connect enabled
reviewers and the agents selected for Normalize and Consolidate, even when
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
Saved connection success is not a live entitlement or remaining-allowance check.

Closing the page does not cancel login. Native login allows fifteen minutes;
AWS preparation/execution together allow twenty. After AWS timeout/operator stop,
retry can remain withheld for seventeen minutes so the previous task can stop.
Ordinary stopped-task failures can be retried immediately; expired device codes
are not reused. Do not run CLI and browser login simultaneously for one provider.

Muse is opt-in: after connecting it, add a Muse entry in **Review settings**.
Connecting an account does not change the saved roster. Setup checks installation
defaults and authorized repositories' effective overrides, including the agents selected for Normalize and Consolidate.
A partial/unavailable GitHub repository list is not proof a repository lacks access.
Use **Manage repositories** in GitHub, then reload when access cannot be checked.

Once setup is complete, open a PR or push reviewable changes in an authorized
repository. Follow the **Multi-Agent Review** Check and read its published review.
This first real run validates subscriptions, webhook delivery, execution, and
publication; setup receipts alone do not establish end-to-end review behavior.

## Licensing, billing, and account lifecycle

Review [multiagentreviewer.com](https://multiagentreviewer.com), the
[Terms of Service](https://multiagentreviewer.com/terms), and the
[Privacy Policy](https://multiagentreviewer.com/privacy) before deploying:

- **Non-commercial use (free):** Permitted non-commercial purposes under the
  [PolyForm Noncommercial License 1.0.0](../LICENSE). For installations
  connected to `multiagentreviewer.com`, use status is declared per
  installation: any installation that reviews any repository outside the
  non-commercial purposes permitted by the PolyForm Noncommercial License 1.0.0
  must be declared commercial and licensed for commercial use under the
  [Terms of Service](https://multiagentreviewer.com/terms).
- **Commercial trial (14 days, no card required):** Commercial installations
  receive one 14-day free trial starting upon the first qualifying commercial
  review (shared earliest start date across linked commercial installations).
  There is no automatic charge when the trial ends; new commercial reviews pause
  while running reviews finish and your AWS dashboard and history remain
  available.
- **Commercial seats & Stripe billing:** Paid commercial licenses cost **$5 USD
  per licensed GitHub PR-author account per month** with no minimum seat count
  through Stripe Checkout and the Stripe Billing Portal. Each GitHub account
  that authors commercial PRs reviewed by MAR (human, agent, or automation) is
  counted once across repositories and linked AWS installations. Read-only
  viewers and genuine GitHub Dependabot PRs do not require a paid seat.
- **Seat changes & payment recovery:** Adding capacity mid-cycle shows a
  prorated quote (**Preview seat**) before charging. Removing a seat frees that
  already-paid capacity immediately for `$0` reassignment until the end of the
  billing period; quantity reductions take effect at the next renewal with no
  partial-period credit or refund. Failed renewals enter a **14-day payment
  recovery** window while keeping covered access active before pausing new
  commercial reviews.
- **Disconnect, Remove & account deletion:** In
  [multiagentreviewer.com/account](https://multiagentreviewer.com/account),
  **Disconnect** revokes an installation's MAR account key while preserving AWS
  resources, history, GitHub selections, and trial dates so you can reconnect
  anytime. After deleting MAR's AWS resources, **Remove** on a disconnected
  installation clears the saved entry and releases that AWS account ID for a
  fresh install (preserving GitHub selections, billing, and trial dates).
  **Account settings → Delete MAR account** permanently deletes your website
  account, saved GitHub selections, and sign-in profile once all connected
  installations are disconnected, unfinished setups are removed, and any active
  subscription is ended (leaving AWS resources intact).

## Configure reviews

**Installation defaults** apply until a repository customizes a complete settings
block. The reviewer list is one block: membership, order, labels, enabled state,
models, reasoning, and review intensity are saved together. Normalize agent settings
(agent, model, reasoning), Consolidate agent settings (agent, model, reasoning), and the
follow-up count are separate blocks. Customizing one never customizes another.
Each block displays its source and one inherit/reset control. Inherited values
remain visible and read-only until you customize the block. Reset restores the
entire block to current installation defaults; later default changes then apply.
A customized block keeps every saved value even if installation models, agents,
reviewer IDs, or membership change.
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

**Normalize the findings** and **Consolidate the findings** each have independent
agent, model, and reasoning controls, at installation and repository scope.
Connect both selected agents; disabling an agent as a reviewer does not disable
its Normalize or Consolidate role. Antigravity controlled stages require model
variants ending in `-low`, `-medium`, or `-high`, with matching reasoning; Agent
Layer selects the tier through the model ID rather than a separate effort flag.
Other Antigravity stage selections are rejected explicitly. Raw Antigravity
reviewers retain their separate native effort support. Disabling all reviewer
entries stops new reviews.
Changing settings does not start a run or redo the current commit. Any release
rollback or rewrite of immutable history requires a plan that preserves access
to retained settings snapshots.

Automatic reviews default to an initial review plus **two follow-ups**, including
drafts. The follow-up setting changes the saved allowance for subsequent admission.
Duplicate/no-diff triggers consume no allowance and create no Check. Failed
admitted reviews can consume allowance. All reviewers share one reviewed-commit
checkpoint; a verified successful native reviewer advances it, even if subsequent
Normalize, Consolidate, or Publish fails. Failed or newly added reviewers do not have separate
catch-up coverage. Operator starts bypass automatic limits and deduplication and
run the selected reviewers afresh; they are not Resume review.

## Start a fresh review from a pull request comment

A MAR owner or management administrator can post `/mar review` by itself in
the **Conversation** tab of an open PR. MAR ignores case and surrounding
whitespace. Each new command reviews the current head with the repository’s
saved settings, even after a previous review of that commit or the automatic
follow-up limit. Follow the **Multi-Agent Review** check for progress and
read the findings in the GitHub review.

MAR ignores ordinary discussion, edits, deletions, comments on issues or closed
PRs, and unauthorized users. Redelivering a comment starts at most one review.

### Enable PR comment triggers on existing installations

New installations include this trigger. For an older installation, update the
private GitHub App once. Automatic reviews, dashboard starts, and Check recovery
continue to work without this change.

1. In your personal or organization settings, open **Developer settings →
   GitHub Apps**, select your MAR App, and open **Permissions & events**.
2. Under **Repository permissions**, set **Issues** to **Read-only** so GitHub
   can deliver PR conversation comments. Leave other permissions unchanged.
3. Under **Subscribe to events**, check **Issue comment** and choose **Save changes**.
4. Select the installed MAR App and approve the pending **Issues (Read-only)**
   permission request. For a personal account, open **Settings → Applications →
   Installed GitHub Apps**. For an organization, open **Organization settings →
   GitHub Apps** or follow GitHub’s permission-review prompt.

<a id="recover-an-eligible-usage-limit-failure"></a>

## Recover a paused or failed review

On the latest failed **Multi-Agent Review** Check, the MAR owner or a management
administrator can choose GitHub's **Re-run**. MAR resumes eligible reviews.
If the review cannot resume, MAR starts a fresh manual review of the current PR
head with the repository's saved settings. This uses paid capacity and creates a
new Check. Repeat clicks start at most one fresh review per failed Check.
If the failed run already published its review, **Re-run** does not start another.
For another review, comment `/mar review`. During an update, MAR refuses
**Re-run**. Try again afterward. MAR ignores **Re-run all checks**.

An eligible failed or licensing-paused Check also offers **Resume review**.
For provider usage-limit failures,
restore provider capacity by reconnecting/switching accounts or waiting for
reset; for commercial trial, billing, or seat-assignment pauses, resolve access
in [multiagentreviewer.com/account](https://multiagentreviewer.com/account). Then
choose **Resume review** on the **latest** Check. Only the MAR owner or a
current management administrator can start it.

Recovery pins the original commits/settings, reuses successful native reviews,
reruns failed or unstarted native reviewers, and reruns Normalize in a new
generation. It uses the deployed release and incurs usage. Missing evidence, a
different failure, or unproven predecessor termination requires investigation
instead. Each attempt gets a new Check; the failed predecessor remains linked
and truthful. Stale controls do not create another generation. Reconnecting
alone does not retry an already claimed head. See the
[hosted resume canary](review-qualification.md#hosted-resume-canary).

## Updates

Updates are customer-owned and run from the update page, linked from both
dashboards. The numeric installation owner alone starts an update; dashboard
administrators can view status. Choose **Start update** once: MAR checks
`/api/releases/latest` (and daily metadata / dashboard checks), selects the
oldest non-withdrawn stepping-stone release newer than the installed release so
updates never skip intermediate steps, prepares images, pauses reviews and lets
running reviews finish, backs up review history and settings, updates the three
stacks with CloudFormation (refusing any change set that would remove or replace
a stateful data store), runs forward-only backward-compatible database migrations
(`LifecycleSQL`) and health checks, and reopens reviews. Requests that arrive
while paused are stored durably and replayed afterward.

A failure before the stack update reopens reviews; start again. A failed stack
update rolls back automatically and reopens reviews if the installation is
healthy. A failed check keeps reviews paused until **Run checks again** passes.
There is no automatic rollback or restore. See [browser updates](browser-upgrades.md).

## Backups

Each update backs up the Aurora history cluster and the settings table with AWS
Backup before changing anything; AWS Backup deletes these recovery points after
7 days, or 30 days for updates from v0.1.0 or earlier. The settings table also has point-in-time recovery, and saved CLI
credentials on EFS are backed up daily and kept 30 days. AWS backup and storage
charges apply.

Recovery means restoring into separate resources and verifying history,
artifacts and settings, with an explicit plan for newer live data. Never restore
an older snapshot over current lifecycle control state, reactivate expired
sessions or revoked permissions, or overwrite live storage. Same-account backups
are not cross-account disaster recovery.

### Restore drills with mandatory teardown

Run backup restore drills through `scripts/restore-drill.mjs` so teardown is
always part of the drill, including on verification failures and interrupted
runs (`SIGINT`, `SIGTERM`, `SIGHUP`):

```bash
# Plan a restore drill against the latest available Aurora snapshot (read-only)
node scripts/restore-drill.mjs --plan --region <aws-region> --latest-snapshot

# Execute the drill (restores Serverless v2 min-0 Aurora + optional DynamoDB backup, verifies, then tears down)
node scripts/restore-drill.mjs --execute --region <aws-region> --latest-snapshot

# Inspect or clean up drill resources left behind after a hard kill (SIGKILL) or expired session
node scripts/restore-drill.mjs --cleanup --plan --region <aws-region>
node scripts/restore-drill.mjs --cleanup --execute --region <aws-region>
```

Drill resources use the `mar-restore-drill-<id>` prefix and `mar:restore-drill=true`
tag, run as auto-pausing Serverless v2 (`db.serverless`, `MinCapacity=0`), record
a receipt under `.agent-layer/working/restore-drills/<id>.json` before creating
AWS resources, and always run teardown in `finally` before exiting. Cleanup only
targets drill-prefixed, drill-tagged non-stack resources and never modifies live
installation resources or source snapshots.

### Review-file protection

The versioned artifacts bucket in `MarAssets` enables S3 Object Lock
(`objectLockEnabled: true`) **without** any default `COMPLIANCE` retention, MAR
writes objects without per-object `COMPLIANCE` retention headers, and no
scheduled object-lock renewal exists.

At the bucket level, `ArtifactsPolicy` (`DenyArtifactDeletion`) denies
`s3:DeleteObject` and `s3:DeleteObjectVersion` to MAR's own IAM roles
(`${stackName}-*`, `MultiAgentReviewer-*`, `MultiAgentReviewerLifecycle-*`, and
`MultiAgentReviewerLifecyc-*`), while customer AWS account administrators retain
authority to delete objects or buckets.

S3 lifecycle rules automatically expire temporary prefixes in `MarAssets/Artifacts`:
- `snapshots/` and `status-queue/`: current versions expire after 14 days,
  noncurrent versions after 1 day, and expired delete markers are removed.
- `releases/`: current versions expire after 30 days, noncurrent versions after
  7 days, and expired delete markers are removed.

In `MultiAgentReviewerLifecycle`, the `RecoveryCache` bucket expires
`operations/` objects after 30 days (noncurrent after 7 days) while preserving
`initialization/`. `MarAssets/Images` ECR keeps up to 1
untagged image, and `ApplyBuildLogs` retains CodeBuild logs for 30 days.
Tagged release images never expire, so ECR storage grows with each update that
changes an image.

Review findings and evidence under `runs/`, `ecs-stop-reports/`, and
`deployments/`, and the Lambda packages under `lambda-code/`, have no automatic
S3 expiration rule. If a pinned snapshot expires
before **Resume review**, start a new review on the pull request; review
findings and evidence remain available. `ReviewBackupVaultName` identifies the
retained review-file backup vault.

## Data retention and removal

Artifacts, ECR images, EFS credentials, Aurora history, secrets, and management
state are retained across stack updates and manual CloudFormation deletions so
ordinary stack removals cannot accidentally destroy history. Retained storage
remains billable until deleted.

To perform a clean, supported teardown from an authorized AWS session, use
`scripts/uninstall.mjs`:

```bash
# Dry-run plan (default; inspects stacks, Aurora, retained buckets/repos/vaults, and SSM parameters)
node scripts/uninstall.mjs --plan --region <aws-region>

# Full teardown (requires --final-snapshot-id <id> or --skip-final-snapshot when Aurora exists)
node scripts/uninstall.mjs --execute --region <aws-region> --final-snapshot-id <snapshot-id>

# Abandoned or incomplete setup cleanup only (leaves /multi-agent-reviewer/setup/* and license/* SSM params if present)
node scripts/uninstall.mjs --execute --cleanup-setup-only --region <aws-region>
```

You can also pass `--account <12-digit-id>` and `--profile <aws-profile>`.
Full teardown stops active Step Functions executions, CodeBuild builds, and ECS
tasks; deletes `MultiAgentReviewerSetup` and retained setup controls; clears
Aurora deletion protection and removes VPC ENIs; deletes `MultiAgentReviewer`,
`MultiAgentReviewerLifecycle`, and `MarAssets` along with their retained S3
buckets, ECR repositories, EFS/KMS resources, and backup vaults; and deletes
`/multi-agent-reviewer/*` SSM parameters. The script fails loudly if preexisting
S3 object versions still carry `COMPLIANCE` Object Lock retention.

Also choose **Disconnect** and then **Remove** (or **Clean up setup** for an
unfinished setup) in
[multiagentreviewer.com/account#installations](https://multiagentreviewer.com/account#installations)
to release the AWS account ID for a fresh install, and delete the private
GitHub App in GitHub developer settings if it is no longer needed. See
[architecture](architecture.md#runtime-installation-and-retention).

## Further reference

- [Browser installation](browser-installation.md)
- [Development and qualification](development.md)
- [Native CLI upgrade contract](cli-upgrades.md)
