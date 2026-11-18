# Browser updates

A browser installation updates itself from its own update page. The page runs in
the customer's AWS account in the `MultiAgentReviewerLifecycle` stack, next to
the `MarAssets` and `MultiAgentReviewer` stacks it updates.

Fresh deployments can set the application and lifecycle stacks' `CatalogURL`
parameter; both default to `https://multiagentreviewer.com/api/releases`.

Every release template (assets, application, bootstrap and lifecycle) has a
`ReleaseID` parameter, a lowercase SHA-256 release identity, and a `ReleaseID`
output that references it. The parameter identifies the release deployed on each
stack; stack tags stay unchanged across updates. The lifecycle table's binding
records the installed release, its version and its database schema.

The MAR account installation entry reports the installed and available versions
last received from customer AWS and has one **Open update** link. The review
dashboard links to the same page. Central account sign-in does not authorize
customer AWS changes. On the update page, sign in with GitHub. Only the saved
numeric installation owner can start an update or run checks again; dashboard
administrators can view status. Closing the browser does not stop an update.

## Which release is offered

The page offers the newest non-withdrawn release in the `/api/releases` catalog
(protocol `mar-lifecycle/2`). Each entry names the release metadata and the
release worker with HTTPS URL, size and SHA-256. The update downloads both and
refuses any byte that does not match. The release metadata's identity must equal
the catalog's bundle ID.

Updates only install a release with the same database schema. A release's
`schema` is the SHA-256 of `internal/postgres/schema.sql`, written by
`scripts/package-release.mjs`. The installed schema comes from the database's
schema ledger at installation. If the newest release has another schema, or
declares none, the page says why and offers nothing; there is no schema
migration and no fallback to an older release.

## The six steps

Choose **Start update** once. The page shows six steps and updates itself while
they run. A Step Functions workflow (`MultiAgentReviewerLifecycle`) runs them
and checks progress every 10 seconds.

1. **Prepare.** One CodeBuild job downloads the release worker, checks its
   SHA-256 and runs it. The worker verifies the release metadata, then copies
   all nine images into the private `MarAssets` repository with the same loop as
   first installation, including checksum-pinned review tools from their
   official sources. Reviews keep running.
2. **Pause reviews.** Review admission closes. Reviews already running finish on
   their own; nothing is stopped. Then the writer gate closes and MAR records the
   number of saved reviews. If reviews are still paused from an update that
   ended without reopening them, MAR keeps the count recorded then, so a later
   check still compares against it. New requests that arrive while paused are
   stored and replayed later.
3. **Back up.** AWS Backup starts on-demand backups of the Aurora review history
   cluster and the `ManagementAuth` settings table together, into the lifecycle
   stack's retained `mar-preupdate-*` vault. Each recovery point is deleted by
   AWS Backup after 30 days. Both must complete before anything changes.
4. **Update.** MAR creates a CloudFormation change set for each stack, in order:
   `MarAssets`, `MultiAgentReviewer`, then `MultiAgentReviewerLifecycle`. It
   refuses the update if any change set would remove or replace a data store:
   an Aurora cluster, DynamoDB table, S3 bucket, EFS file system, KMS key,
   backup vault, Secrets Manager secret or the ECR image repository. Change sets then run one at a time
   with CloudFormation's automatic rollback.
5. **Check.** The update page, review dashboard and webhook must respond, and
   the saved review count must equal the count recorded after pausing. While
   the review history database is resuming or unavailable, which resolves on
   its own, Pause, Check, Resume and the failure step wait for it; other
   database errors, such as a statement timeout, fail the step. So that an
   update cannot stay running forever, the workflow stops after 4 hours, far
   longer than a normal update. That deadline can stop any step, including
   Update; the outcome is then recorded from the stacks as in
   [When something fails](#when-something-fails).
6. **Resume.** Reviews reopen by the rule in
   [When something fails](#when-something-fails). The binding records the new
   release only when all three stacks report its `ReleaseID`, and stored
   requests are replayed.

### How the update stack updates itself

The lifecycle stack is updated last, by the same workflow, with the release's
lifecycle template. Its Lambda functions run the release's management image
from the private repository, selected by the `ControllerDigest` parameter. A new
digest publishes a new Lambda version and moves each function's `active` alias
to it; the workflow and event rules call `active`, so the following steps run the
new code. The Check step confirms the lifecycle stack reached the release too.

Every change set runs under the lifecycle stack's deployment role, and because
that stack is updated last, the assets and application stacks change under the
role as the installed release defined it. A release whose assets or application
template needs a new deployment-role permission therefore fails in Update and
rolls back. Ship the permission in one release and the template change that
uses it in a later one.

## When something fails

Reviews reopen in one way only: once a review count has been recorded, the
update page, review dashboard and webhook must respond and the saved review
count must still equal it. Otherwise reviews stay paused, the page names the
failed check and offers **Run checks again**, which reopens reviews when the
checks pass and records the new release only if every stack is at it.

- **Before Update** (Prepare, Pause reviews or Back up): the page shows what
  failed, reviews reopen by that rule, and **Start update** tries again. If 15
  minutes have passed since the update started at any point before Update
  plans its change sets (for example, a review is still running), the update
  stops this way, and the page names what it was waiting for. Pause does not
  close admission and Back up does not start backups after that point; backups
  already started expire on their own after 30 days. The CodeBuild job may
  wait at most 5 minutes in CodeBuild's queue and run at most 15 minutes.
  **Start update** refuses while any stack is still changing from an earlier
  update, saying so; start it again once CloudFormation finishes.
- **During Update**: a stack whose change set MAR runs is updated only when
  it ends `UPDATE_COMPLETE`; otherwise CloudFormation rolls it back, the
  update fails and no later stack is updated. Separately, a stack is at the
  new version when it reports the new `ReleaseID` in `CREATE_COMPLETE`,
  `UPDATE_COMPLETE` or `UPDATE_ROLLBACK_COMPLETE`, whoever put it there;
  failure handling, Check and Resume use this. When Update refuses or fails,
  MAR deletes this attempt's change sets from all three stacks by name at
  once and again after every stack settles, then decides from the stacks
  themselves, not from its saved progress. A change set it cannot delete is
  logged and does not delay the outcome; it takes effect only if someone runs
  it by hand in CloudFormation, so delete any `mar-*` change set left on a MAR
  stack after a failed update. If all three are at the new version, it is
  handled as a Check failure.
  Otherwise the page lists the stacks already at the new version and reviews
  reopen by the rule above. If the stacks cannot be read, reviews stay paused
  and the page says so. Starting again finishes the remaining stacks. Update has
  no time limit of its own; only the 4-hour workflow deadline can stop it, and
  if a stack is still changing then, reviews stay paused and the page says to
  start again once the stacks finish.
- **Check**: reviews stay paused and the page names the failed check. Fix the
  problem, then choose **Run checks again**. There is no automatic rollback.
- If the workflow stops without reaching its failure step (for example, it is
  stopped in the AWS console), an event rule
  records it the same way, except that the review count is compared only by the
  workflow: with a count recorded, reviews stay paused until **Run checks
  again** passes. When the update page loads, it also records an update whose
  workflow never started or already ended. If the page cannot read the
  workflow's status, it says so and names the execution; reviews stay as they
  are until the status can be read.

The page links to the workflow execution in the AWS console. Restore from a
pre-update backup into new resources; never restore over live data.

## Requests while paused

New review requests are acknowledged only after durable storage in the
lifecycle table, and coalesce per PR. After reopening, a scheduled worker checks
repository access, PR state and settings, then starts the latest eligible
revision. Closed, inaccessible, disabled or already-claimed work is skipped. An
execution admitted before the pause cannot cross the reopened admission epoch.

## Other backups

Independent of updates, the `ManagementAuth` table has point-in-time recovery,
and saved review-tool credentials on EFS are backed up daily by AWS Backup into
the application's retained `mar-auth-*` vault and kept for 30 days. AWS backup
and storage charges apply.

## Switching an older installation to this update system

Installations whose update page predates this system (catalog protocol
`mar-lifecycle/1`) cannot read the new catalog. An operator switches them once
with plain CloudFormation updates, using credentials for the customer account:

The switch also removes the unused `/multi-agent-reviewer/lifecycle/configuration-role`
SSM parameter, which only named a role the new system no longer has.

1. Make sure every stack is `*_COMPLETE` and no update workflow is running.
   Choose a time without running reviews.
2. Download the release metadata (`release.json`) and worker from the catalog
   entry and check both SHA-256 values.
3. Prepare the images: run the worker with `MAR_BROWSER_PHASE=lifecycle` and the
   variables `MAR_RELEASE_URL`, `MAR_RELEASE_SHA256`, `MAR_RELEASE_BYTES`,
   `MAR_WORKER_URL`, `MAR_WORKER_SHA256`, `MAR_WORKER_BYTES`,
   `MAR_RELEASE_VERSION`, `MAR_BUNDLE_ID` and `MAR_REPOSITORY` (the `MarAssets`
   `RepositoryUri` output), with permission to push to that repository. The
   existing `MultiAgentReviewerLifecycle` CodeBuild project can run it with a
   buildspec override.
4. Write `assets_template`, `application_template` and `lifecycle_template` from
   `release.json` to files, upload them to an S3 bucket in the account, and update
   `MultiAgentReviewerLifecycle` first, then `MarAssets`, then
   `MultiAgentReviewer`, with `--capabilities CAPABILITY_IAM`. The lifecycle
   stack goes first here, unlike in an update, because of its deployment role.
   On an installation that has been updated from its update page, the other two
   stacks have that role attached and change under it, and the earlier role
   lacks permissions this release's application template needs. Do not pass
   `--role-arn`: a stack with no role attached updates with the operator's
   credentials, and the order then makes no difference. Set `ReleaseID` to the catalog bundle
   ID; set each application `*Digest` parameter to `prepared_images.<target>`
   for review-tool images and to the digest after `@` in `images.<target>` for
   the others; set the lifecycle `ControllerDigest` to the management digest;
   keep every other parameter's previous value. Do not continue if a change set
   removes or replaces a data store.
   Finish all three updates before using the update page: until the
   application stack is at this release, the new page cannot count reviews or
   back up. If the application update fails, CloudFormation rolls it back and
   the installation keeps running its earlier release; correct the cause and
   update that stack again. If the stack ends `UPDATE_ROLLBACK_FAILED`, finish
   the rollback with CloudFormation's `continue-update-rollback` first. The
   rollback keeps the new, empty backup vault if it had been created, and the
   next attempt cannot create a vault of the same name. The vault is
   `mar-auth-` followed by the last part of the application stack's ID. Delete
   it first, with the operator's credentials, using
   `aws backup delete-backup-vault`, which AWS refuses for a vault that holds
   recovery points.
5. Open the update page. It may offer the release just installed; starting it
   runs no-op change sets and records it as installed. An update the earlier
   update page left unfinished (any of its phases, with reviews possibly still
   paused) counts as ended: the page offers **Start update**, not **Run checks
   again**, and that update pauses reviews if they are open, counts them, backs
   up and reopens reviews when its checks pass. Starting it keeps the earlier
   update's record, unchanged, as `earlier-operation/<id>` in the lifecycle
   table, and leaves any `operation/<id>` record as it is.

## Release publication and local verification

The public catalog is configured by the website's non-secret
`MAR_UPGRADE_CATALOG` JSON; an absent catalog offers no release. Entries point
at public CloudFront HTTPS artifact URLs; see
[public artifact transport](ecr-public-distribution.md#public-original-release-artifacts).
`cmd/package-browser-release` copies the exact worker used to compute the
prepared image pins and writes its manifest. Installer interface 5 is unchanged.

Local tests cover the step order, failure handling, data-store refusal, catalog
checks, the update page and the synthesized templates. Only an update in AWS
confirms CloudFormation, CodeBuild and AWS Backup behavior.
