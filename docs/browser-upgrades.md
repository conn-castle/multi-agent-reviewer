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
they run. A Step Functions workflow (`MultiAgentReviewerLifecycle`) runs them.
Prepare changes nothing in use, so it runs beside Pause reviews and Back up;
Update starts only after the images are prepared and both backups are
complete. See [How the update waits](#how-the-update-waits).

1. **Prepare.** MAR creates a CloudFormation change set for each stack:
   `MarAssets`, `MultiAgentReviewer` and `MultiAgentReviewerLifecycle`.
   Creating one changes nothing. Then one CodeBuild job downloads the release
   worker, checks its SHA-256 and runs it. The worker verifies the release
   metadata, then copies all nine images into the private `MarAssets`
   repository with the same loop as first installation, including
   checksum-pinned review tools from their official sources. Reviews keep
   running until Pause reviews closes admission.
2. **Pause reviews.** Review admission closes. Reviews still running finish on
   their own, and Pause waits for them. Then the writer gate closes and MAR
   records the number of saved reviews. If the review history database is still resuming,
   the count is recorded during Back up instead, and Back up does not finish
   without it. If reviews are still paused from an update that ended without
   reopening them, MAR keeps the count recorded then, so a later check still
   compares against it. New requests that arrive while paused are stored and
   replayed later.

   Pause asks AWS, each time it looks, whether anything still runs under each
   registered review or model-catalog workflow and provider sign-in task. A
   workflow that Step Functions reports running or pending a redrive is left
   alone. Once it has ended, or Step Functions no longer has it, MAR looks in
   the review cluster for its tasks: with none running it marks the workflow
   finished; a task it left running is stopped, and Pause waits until ECS
   reports that task stopped. Before each stop and before marking the workflow
   finished, MAR reads its status again and does neither if it is running again
   or was redriven. A sign-in task is never stopped; Pause waits until ECS
   reports it stopped or no longer has it. AWS can take a while to show a
   launch it accepted (ECS recommends retrying reads for up to about five
   minutes), so for five minutes after AWS accepted a workflow or sign-in task,
   MAR does not count AWS not showing it as ended; Pause looks again within two
   minutes. Five minutes is MAR's cutoff, not an AWS guarantee: if AWS shows a
   launch only after that, its registration may already be finished and its
   tasks are then refused. The events of an ended workflow or task settle its
   own registration the same way.

   After Pause the writer gate is closed and every checked write is refused:
   AWS changes by review tasks and Lambda functions, the GitHub review posted by Publish
   and the review-history COMMIT. A finished workflow's tasks are also
   refused when they start and at each checked write, even after reviews
   reopen; its Lambda steps are not, but each Lambda invocation has its own
   bounded registration that Pause waits for. Limits: a write that passed its
   check can still complete the one request it had in flight, including its
   retries; the file system that keeps the Codex, Antigravity, Grok and Muse
   sign-ins is not checked, so a provider CLI already running in a task can
   save a refreshed sign-in there and the task can remove one a reconnect
   replaced (updates neither back up nor restore it; it has its own daily
   backup); and Step Functions' reads are eventually consistent, so a manual
   redrive they do not show yet can have its tasks stopped or its workflow
   marked finished. A redrive of a workflow already marked finished fails if
   it needs to start an ECS task, because that task is refused; a redrive that
   starts no task, such as one resuming at the final status report, can still
   complete.

   If Step Functions, ECS or the `/multi-agent-reviewer/hosted/outputs`
   parameter cannot be read, or a task cannot be stopped, Pause fails naming
   the workflow or task, the AWS error and the permission to check
   (`states:DescribeExecution`, `ecs:ListTasks`, `ecs:DescribeTasks`,
   `ecs:StopTask` or `ssm:GetParameter`), after settling the others. Reviews
   reopen by the rule in [When something fails](#when-something-fails); start
   the update again. If a workflow's or sign-in task's launch reply was lost
   and AWS shows no such workflow or task, Pause fails naming its registration
   until someone inspects it. A sign-in task whose ARN MAR has recorded (the
   task reported in, or ECS showed it) is not such a lost launch: once ECS no
   longer shows it, it counts as ended.

3. **Back up.** AWS Backup starts on-demand backups of the Aurora review history
   cluster and the `ManagementAuth` settings table together, into the lifecycle
   stack's retained `mar-preupdate-*` vault. Each recovery point is deleted by
   AWS Backup after 30 days. Both must complete before any change set runs.
   While they run, MAR checks each change set as CloudFormation finishes it and
   refuses the update if one would remove or replace a data store: an Aurora
   cluster, DynamoDB table, S3 bucket, EFS file system, KMS key, backup vault,
   Secrets Manager secret or the ECR image repository. Back up finishes only
   once Prepare has recorded all three change sets, CloudFormation has
   finished each and all three passed this check, so a refusal comes before
   or during Back up, before any stack changes. Then, because reviews are
   already paused, Back up waits for the image job if it is still running,
   and fails the update at the 15-minute limit. Step Functions then tries to
   stop the job, which AWS documents as best effort, and the CodeBuild project
   runs one build at a time: before starting the update again, check in
   CodeBuild that the latest build of project `MultiAgentReviewerLifecycle`
   has ended, and stop it there if it has not.
4. **Update.** Once the images are prepared and both backups are complete, the
   change sets run one at a time (MAR also refuses to start one unless the
   image job is recorded as done), in order: `MarAssets`, `MultiAgentReviewer`,
   then `MultiAgentReviewerLifecycle`, with CloudFormation's automatic
   rollback. MAR records each stack update as started before it starts it.
5. **Check.** The update page, review dashboard and webhook must respond, and
   the saved review count must equal the count recorded after pausing. While
   the review history database is resuming or unavailable, which resolves on
   its own, Back up, Check, Resume and the failure step wait for it; other
   database errors, such as a statement timeout, fail the step. So that an
   update cannot stay running forever, the workflow stops after 4 hours, far
   longer than a normal update. That deadline can stop any step, including
   Update; the outcome is then recorded from the stacks as in
   [When something fails](#when-something-fails).
6. **Resume.** Reviews reopen by the rule in
   [When something fails](#when-something-fails). The binding records the new
   release only when all three stacks report its `ReleaseID`, and stored
   requests are replayed. A stack that had nothing to change keeps its unused
   change set until the update ends; MAR then deletes it.

### How the update waits

A step that waits on AWS does not poll on a fixed interval. It parks the
workflow on a Step Functions task token, and the lifecycle stack's Failure
function, which receives these EventBridge events, ends the wait:

- CloudFormation stack status changes of the three stacks (Update, and the
  failure step waiting for a stack to settle);
- AWS Backup job state changes in the `mar-preupdate-*` vault (Back up);
- RDS events of the review history database, such as its resume from
  auto-pause (Pause reviews, Back up, Check, Resume and the failure step);
- the image job's success, recorded by the workflow (Back up waiting for the
  images);
- ended review tasks and review workflows (Pause reviews): ECS task stops in
  the application's cluster and Step Functions execution ends of the
  application's state machines, the same events that settle their
  registrations.

The image job uses Step Functions' CodeBuild integration, which waits for the
build itself. An event can be lost or arrive before the workflow waits, so
each event and each step, before it looks at AWS, increments a counter in the
lifecycle table, and a wait parks only if the counter is still its step's. An
event since the step looked therefore ends the wait at once, and a wait whose
step was overtaken, such as one still in flight from a stopped branch, cannot
displace the current wait. Each wait also has a safety re-check after 2
minutes: the step looks at AWS again and waits again. AWS documents AWS
Backup's, RDS's and Step Functions' events as best effort, so a late event can
delay a step by up to that re-check. Two things send no event and are
re-checked sooner: a change set still being planned (every 30 seconds) and a
review's Lambda invocation still saving (every 15 seconds). Lambda reports no
invocation end to EventBridge; the writer record's deletion could reach the
Failure function through a DynamoDB stream, but the installed deployment role
may create event source mappings only for application functions. Before
Update starts a stack, a re-check never comes later than the 15-minute limit.
If DynamoDB or Step Functions fails while a step updates the counter, while a
wait parks or while an event ends it, MAR logs the error and the wait ends at
its safety re-check instead of failing the update; the step itself, including
the failure step, still runs.

The Failure function writes `lifecycle_wake` at Info when an event ended a
parked wait. For every other CloudFormation stack and AWS Backup job event it
records, including one that arrives before a wait parks, it writes the line
with `released` false at Debug, so it is absent at the default level. For RDS
events, which the review history database also sends as it resumes and pauses
around ordinary reviews, and for ended review tasks and workflows, it writes
the line only when the event ended a parked wait. The line includes
`source`, `detail_type`, `event_time`, `delay_seconds` (sampled before the wake
attempt) and `released`. `released` is true when Step Functions accepted the
callback that ends the parked wait, and false when no wait was parked, the wait
had already ended, or the wake failed. An event that arrives before a wait
parks has `released` false, yet still advances the workflow through the counter
check. Step Functions can also accept a callback whose response fails to reach
MAR. After a wake, the step checks AWS again to determine whether it can
advance.

When MAR cannot confirm that an event was recorded in the update's event
counter, it writes `lifecycle_event_unrecorded` at Error instead of
`lifecycle_wake`, with the event's `source`, `detail_type`, `event_time` and
`delay_seconds` and the failure's cause; the function fails and Lambda runs the
event again. For an ended review task or workflow, a failure to settle its
registration writes `lifecycle_receipt_failed` at Error with the event's
`source`, `detail_type` and `event_time` and the failure's cause; the wake is
still attempted, and the function fails and runs again. When ending the wait
fails, `lifecycle_wake_failed` at Warning carries the event's `source`,
`detail_type` and `event_time`. On all of these lines `detail_type` is AWS's
text and is left out when it fails MAR's screen for names, as the Step
Functions event type does; `source` then identifies the event.

While a stack updates, MAR also starts resuming an auto-paused review history
database. Starting the resume early usually spares the application stack's
history reader and Check that wait; if the database is still resuming, Check
waits for it as described above.

### How the update stack updates itself

The lifecycle stack is updated last, by the same workflow, with the release's
lifecycle template. Its Lambda functions run the release's management image
from the private repository, selected by the `ControllerDigest` parameter. A
change to the digest or the Lambda logging settings publishes a new Lambda version
and moves each function's `active` alias to it. The workflow and event rules
call `active`, so the following steps use the new version. A running workflow
keeps the definition it started with, so the new code must also serve the
installed release's workflow: its steps, their inputs and outputs, and the
waiter record in the lifecycle table stay compatible. The Check step confirms
the lifecycle stack reached the release too.

In CloudWatch, the lifecycle functions' system events use JSON once `active`
serves a version with the new logging configuration. Older entries keep their
original format. See [Lambda platform logs](review-evidence.md#lambda-platform-logs)
for request IDs and examples of both formats.

The installed lifecycle deployment role applies the application and lifecycle
change sets. For `MarAssets`, the updater uses the `AssetsDeploymentRoleArn`
output from the installed application when it is available. This role grants
bucket configuration access to the physical artifacts bucket. Installations
without that output use the lifecycle role to reach the release that creates
it. Ship new deployment permissions in one release and the resource changes
that use them in a later release.

## When something fails

Reviews reopen in one way only: once a review count has been recorded, the
update page, review dashboard and webhook must respond and the saved review
count must still equal it. Otherwise reviews stay paused, the page names the
failed check and offers **Run checks again**, which reopens reviews when the
checks pass and records the new release only if every stack is at it.

- **Before Update** (Prepare, Pause reviews or Back up, including a refused
  change set): the page shows what failed, reviews reopen by that rule, and
  **Start update** tries again. Failure handling finds this attempt's change
  sets on all three stacks by name, recorded or not, and deletes them.
  CloudFormation cannot delete a change set while creating it and sends no
  event when it finishes. So while any of them is still being created, or its
  status cannot be read, no part of MAR finishes the failed update, and
  reviews stay paused; a change set that does not exist counts as finished.
  The workflow's failure step checks again every 30 seconds. When the
  update's execution ends, however it ended, the lifecycle stack's Failure
  function, run by the execution's Step Functions status event, checks every
  5 seconds until it can finish or the 5-minute limit below has passed; if
  it still cannot finish, it returns an error so that Lambda runs it again,
  at most twice (about 1 and 2 minutes later). Each load of the update page
  also checks once, from a minute after failure handling first found such a
  change set. Meanwhile the
  page says the update is waiting for CloudFormation. Once every change set
  is created or gone, MAR deletes them and finishes the update by the rule
  above. This keeps reviews paused at most about 5 minutes longer:
  CloudFormation created all three change sets in about 83 seconds in a
  measured update, and 5 minutes after failure handling first finds such a
  change set, it finishes the update anyway, by the same rule, and the page
  names the change set to delete by hand from any of the three stacks where
  it remains. A change set left this way is not run by MAR: each attempt
  uses new change set names. If the Failure function's runs all fail for
  another reason, such as DynamoDB being unavailable, and the update page
  still shows the update as running, the next load of the page continues the
  handling. Once the page shows the update as failed, loading it does not look
  for change sets again; delete any `mar-*` change set left on a MAR stack by
  hand. While failure handling waits, no other step of the failed update
  runs. If 15 minutes
  have passed since the update started at any point before Update starts the
  first stack update (for example, a review is still running), the update
  stops this way, and the page names what it was waiting for. Pause does not
  close admission, Back up does not start backups and Update does not start a
  stack after that point; backups already started expire on their own after
  30 days. AWS Backup runs one backup or copy job per resource at a time, so
  an attempt started while the previous attempt's backups still run has to
  wait for them. AWS documents that such a job can fail with "Backup job failed
  because there was a running job for the same resource" or wait to start; it
  does not say which applies to Aurora or DynamoDB. In either case the page
  says so, and the update can be started again once the earlier backups
  finish (the AWS Backup console lists them under Jobs). The CodeBuild job
  may wait at most 5 minutes in CodeBuild's queue and run at most 15 minutes;
  because reviews are paused while it runs, the update also fails if the
  images are not ready 15 minutes after it started. Stopping the job then is
  best effort (see Back up above). A Prepare that finishes planning after its
  update ended and was started again deletes its own change sets once
  CloudFormation has created them, checking for at most 5 minutes.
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
  themselves, not from its saved progress. As before Update, a change set
  still being created or whose status cannot be read delays the outcome, by
  at most about 5 minutes. A change set it cannot delete is
  logged and does not delay the outcome; it takes effect only if someone runs
  it by hand in CloudFormation, so delete any `mar-*` change set left on a MAR
  stack after a failed update. If all three are at the new version, it is
  handled as a Check failure.
  Otherwise the page lists the stacks already at the new version and reviews
  reopen by the rule above. If the stacks cannot be read, reviews stay paused
  and the page says so. Starting again finishes the remaining stacks. Update has
  no time limit of its own; only the 4-hour workflow deadline can stop it, and
  if a stack is still changing then, reviews stay paused and the page says to
  start again once the stacks finish. Until Update records its first stack
  update as starting, an error reading or starting a change set fails the
  update with nothing changed. After that, a temporary CloudFormation error,
  such as throttling, makes Update look again at its next re-check instead of
  failing a stack update that is still running.
- **Check**: reviews stay paused and the page names the failed check. Fix the
  problem, then choose **Run checks again**. There is no automatic rollback.
- If the workflow stops without reaching its failure step (for example, it is
  stopped in the AWS console), an event rule records it the same way, except
  that the review count is compared only by the workflow: with a count
  recorded, reviews stay paused until **Run checks again** passes. The same
  rule's function, and the update page, finish it only once CloudFormation
  has finished creating the attempt's change sets, as described under Before
  Update, then delete them. When the update page loads, it also records an
  update whose workflow never started or already ended. If the page cannot read the
  workflow's status, it says so and names the execution; reviews stay as they
  are until the status can be read.

The page links to the workflow execution in the AWS console. Restore from a
pre-update backup into new resources; never restore over live data.

Upgrade to alpha.53 before alpha.54. During Update, CloudFormation uses the
installed application's `AssetsDeploymentRoleArn` to enable Object Lock and
`snapshots/` expiry on the existing bucket while admission is paused. The
application change set uses the lifecycle deployment role to update the
bucket policy, install daily renewal, and retire the `MARReviewFiles` backup
schedule. Fresh installations create the locked Assets bucket using the
browser installer's credentials. The review-file vault and any remaining
recovery points are retained. Object Lock activation and completed S3
lifecycle actions survive stack rollback.
See [review-file protection](installation.md#review-file-protection).

## Requests while paused

New review requests are acknowledged only after durable storage in the
lifecycle table, and coalesce per PR. After reopening, a scheduled worker checks
repository access, PR state and settings, then starts the latest eligible
revision. Closed, inaccessible, disabled or already-claimed work is skipped. An
execution admitted before the pause cannot cross the reopened admission epoch.

## Other backups

Independent of updates, the `ManagementAuth` table has point-in-time recovery,
and saved review-tool credentials on EFS are backed up daily by AWS Backup into
the application's retained vault, named `mar-auth-` followed by the last part
of the application stack's ID, and kept for 30 days. AWS backup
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
   next attempt cannot create a vault of the same name. The credentials
   vault is `mar-auth-` followed by the last part of the application stack's
   ID (the `mar-auth-s3-` review-file vault belongs to `MarAssets`). Delete
   the empty credentials vault first, with the operator's credentials, using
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

Local tests cover the step order, the parallel start, the event waits and
their re-checks, failure handling, data-store refusal, catalog checks, the
update page and the synthesized templates. Documented sample events in
`internal/lifecycleruntime/testdata/events` are routed by the Failure
function's tests and matched against the synthesized rules by the CDK tests,
including other stacks', vaults', databases', workflows' and clusters' events
that no rule may deliver. Only an update in AWS confirms
CloudFormation, CodeBuild, AWS Backup and EventBridge behavior, including how
late AWS delivers each event.
