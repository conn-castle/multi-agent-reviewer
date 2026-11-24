# Installing and maintaining MAR on AWS

Install MAR through the [browser installation journey](browser-installation.md).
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
4. **Start browser setup.** In your MAR website account, open **Installations
   → Install MAR**. Enter the new AWS account ID and a supported Region, choose
   IAM Identity Center sign-in, and use your existing AWS access portal.
   Confirm the account ID and Region in AWS before approving the CloudFormation
   setup stack. In **Connect GitHub**, choose the GitHub personal account or
   organization that owns the repositories you want MAR to review.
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
Older receipts may require reconnection to capture identity. Saved connection
success is not a live entitlement or remaining-allowance check.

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
publication; setup receipts and the deterministic fixture do not establish that.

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

**Normalize the findings** and **Consolidate the findings** each have independent
agent, model, and reasoning controls, at installation and repository scope.
Connect both selected agents; disabling an agent as a reviewer does not disable
its Normalize or Consolidate role. Existing shared selections keep using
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
Normalize, Consolidate, or Publish fails. Failed or newly added reviewers do not have separate
catch-up coverage. Operator starts bypass automatic limits and deduplication and
run the selected reviewers afresh; they are not Resume review.

## Recover an eligible usage-limit failure

An eligible failed Check offers **Resume review**. GitHub's generic **Re-run**
button is not this action. Restore provider capacity by reconnecting/switching
accounts or waiting for reset, then choose Resume on the **latest** failed Check.
Only the MAR owner or a current management administrator can start it.

Recovery pins the original commits/settings, reuses successful native reviews,
reruns failed native reviewers, and reruns Normalize in a new generation. It
uses the deployed release and incurs usage. Missing evidence, a different failure,
or unproven predecessor termination requires investigation instead. Each attempt
gets a new Check; the failed predecessor remains linked and truthful. Stale
controls do not create another generation. Reconnecting alone does not retry an
already claimed head. See the [hosted canary](review-qualification.md#hosted-resume-canary).

## Updates

Updates are customer-owned and run from the update page, linked from both
dashboards. The numeric installation owner alone starts an update; dashboard
administrators can view status. Choose **Start update** once: MAR prepares the
newest release with the installed database schema, pauses reviews and lets
running reviews finish, backs up review history and settings, updates the three
stacks with CloudFormation, checks the result, and reopens reviews. Requests
that arrive while paused are stored durably and replayed afterward.

A failure before the stack update reopens reviews; start again. A failed stack
update rolls back automatically and reopens reviews if the installation is
healthy. A failed check keeps reviews paused until **Run checks again** passes.
There is no automatic rollback or restore. See [browser updates](browser-upgrades.md).

## Backups

Each update backs up the Aurora history cluster and the settings table with AWS
Backup before changing anything; AWS Backup deletes these recovery points after
30 days. The settings table also has point-in-time recovery, and saved CLI
credentials on EFS are backed up daily and kept 30 days. AWS backup and storage
charges apply.

Recovery means restoring into separate resources and verifying history,
artifacts and settings, with an explicit plan for newer live data. Never restore
an older snapshot over current lifecycle control state, reactivate expired
sessions or revoked permissions, or overwrite live storage. Same-account backups
are not cross-account disaster recovery.

### Review-file backups

The `MARReviewFiles` plan covers the entire versioned artifacts bucket,
including review files, shared files outside review folders, object versions,
and delete markers. AWS Backup captures the objects and supported metadata.
Keep a separate record of bucket settings and policies. The continuous rule is
scheduled daily at 02:00 UTC and keeps up to 35 days of point-in-time history
after coverage begins. A snapshot is scheduled on the first of each month at
14:00 UTC and is kept for 365 days. [AWS Backup for S3](https://docs.aws.amazon.com/aws-backup/latest/devguide/s3-backups.html)

#### Check coverage

1. In the installation's Region, read `Bucket` and `ReviewBackupVaultName`
   from the CloudFormation outputs of `MarAssets`.
2. In AWS Backup **Jobs**, find the S3 jobs for that bucket. Check that the first
   backup completes and read the job's status message for any skipped objects
   or other warnings. If the first job is expired or partial, check its status
   message for a missed start window or the two-day completion limit and
   confirm coverage once a job completes.
3. In **Protected resources** or the named vault, check for a continuous
   recovery point with a recent, advancing latest restorable time. After the
   monthly window, check for a snapshot with the expected capture and
   expiration dates. Repeat after changes to backup permissions or bucket
   notifications.
4. If the restorable time is stale, check that **Amazon EventBridge** is on
   under the bucket's **Properties → Event notifications**. Check AWS Backup's
   managed EventBridge rule and backup role access. Preserve other bucket
   notifications when repairing the configuration. Verify that the restorable
   time advances and test a restore. Changes made while EventBridge was
   disabled are not backfilled into continuous history and can be missing
   from point-in-time restores to any time after the gap began. Record the
   interval and use a later monthly snapshot once it includes the affected
   objects. [S3 backup jobs and EventBridge](https://docs.aws.amazon.com/aws-backup/latest/devguide/s3-backups.html)

If another plan continuously backs up the bucket to a different vault, this
plan's jobs fail. AWS Backup allows one continuous backup per bucket, so stop
the other plan's continuous rule for this bucket before using the MAR plan.
[AWS guidance on using the same vault](https://repost.aws/knowledge-center/backup-s3-backups-fail-errors)

#### Restore to a new bucket

1. Create a new, private, empty general-purpose S3 bucket in the recovery
   point's Region. Match the source bucket by choosing **Bucket owner
   enforced**, keeping **Block Public Access** on, and enabling versioning
   and SSE-S3.
2. Ask an AWS administrator for a separate role that trusts AWS Backup and
   has `AWSBackupServiceRolePolicyForS3Restore` or equivalent restore access
   for the destination. The operator needs access to the recovery point,
   permission to start and inspect a restore, and permission to pass that role.
   Keep the restore role available independently of the MAR stacks.
3. In the named vault, select the continuous recovery point and choose
   **Actions → Restore → Specify date and time**. Pick a UTC time in the
   available window. For an older date, select the monthly snapshot with the
   capture time you need.
4. For one review, choose **Item level restore** and enter
   `s3://SOURCE_BUCKET/runs/RUN_ID/`. For another folder, enter its source S3
   prefix URI with the trailing slash. The console accepts up to five objects
   or folders per job. Choose **Restore entire bucket** to recover all files,
   including shared files. Choose the latest versions at the selected time, or
   include earlier versions when needed.
5. Choose **Use existing bucket** and select the new destination. Choose
   **Amazon S3 key (SSE-S3)** and select the separate restore role. The
   recovery point contains no ACLs. For an API or CLI restore, omit
   `RestoreACLs` from the restore metadata or set it to `false`.
   In **Jobs → Restore jobs**, read the status message
   even if the job says **Completed**. Verify the expected keys, contents or
   checksums, and absence of files that should be outside the selected prefix
   or time. Record the restore job ID, time, and destination. [AWS S3 restore guide](https://docs.aws.amazon.com/aws-backup/latest/devguide/restoring-s3.html)

#### Backup costs

Standard warm S3 backup storage in US East (N. Virginia) is $0.05 per GB-month
at the example rate. AWS bills S3 backup storage by GB-day and applies a
minimum billable size per backed-up object or delete marker. For planning, count
each version and marker at 128 KiB or its actual size if larger, then weight by
days stored. Monthly snapshots in the same vault share data with the continuous
recovery point. New versions, larger objects, and history held only by an older
snapshot can increase storage.

For 10,000 reviews with a full month at the 128 KiB floor per file, estimated
storage is $89.72 at 1,470 files per review or $3.05 at 50 files per review.
S3 GET and LIST requests and Inventory reports also incur charges. EventBridge
bills S3 object-change events at AWS's published rate. Restoring incurs charges
for data volume, destination PUT requests, and destination storage.
[AWS Backup pricing](https://aws.amazon.com/backup/pricing/) ·
[EventBridge pricing](https://aws.amazon.com/eventbridge/pricing/)

## Data retention and removal

There is no uninstall command or implicit wipe. Artifacts/images, EFS credentials,
Aurora/history, secrets, and management state can be retained after stack removal.
Aurora deletion protection and seven-day backups are separate from indefinite
resource retention. Removing the application stack removes its S3 deletion-deny
policy but does not delete the retained bucket. Storage remains billable.

Record `Bucket` and `ReviewBackupVaultName` from `MarAssets` before removing
it. Keep the lifecycle deployment role available until the application and
assets stacks are removed. Removing `MultiAgentReviewer` removes the
review-file backup plan and selection, ending their scheduled protection.
Removing `MarAssets` retains the source bucket and backup vault. Existing recovery points stay in the vault
subject to AWS Backup retention and storage charges. Check the vault for
expiration and restore availability after removal. [Stopping continuous backups](https://docs.aws.amazon.com/aws-backup/latest/devguide/point-in-time-recovery-stopping.html)

Removal of retained data is a separate deliberate operation, not an update or
troubleshooting shortcut. Inspect resource ownership and the data you need to
preserve before authorizing deletion. See [architecture](architecture.md#runtime-installation-and-retention).

## Further reference

- [Browser installation](browser-installation.md)
- [Development and qualification](development.md)
- [Native CLI upgrade contract](cli-upgrades.md)
