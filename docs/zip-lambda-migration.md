# Move an installation to ZIP Lambda functions

Releases up to the last container-image release run MAR's Lambda functions
from container images. AWS deactivates such a function after it has been idle
for weeks, and its next request fails while AWS prepares the image again. Later
releases run the same functions from ZIP packages.

CloudFormation cannot change a function's package type in place. It replaces
the function, so the dashboard, webhook and update page get **new addresses**,
and the GitHub App must be pointed at them. The update page therefore cannot
make this move: an older installation reports the ZIP release's metadata as
invalid. An operator makes it once, with the command below. Every later update
runs from the update page and keeps its addresses.

Review history, artifacts, settings, provider sign-ins, credentials, backups
and the review gates are preserved. The command refuses any plan that would
remove or replace a data store, as every update does.

We tested the move from the published v0.1.0-alpha.61 release on a disposable
AWS installation in us-east-1. All three addresses changed during the move
and stayed identical through a subsequent six-step ZIP update. Both updates
preserved three synthetic reviews. The test used a local release catalog and
a synthetic GitHub App binding. It did not exercise GitHub sign-in, App
settings or webhook redelivery.

## Before you start

- Update from the update page until it offers the first ZIP release and reports
  its metadata as invalid. The command moves only from the release directly
  before it.
- Use a Linux x86-64 machine with `curl`, `jq` and the AWS CLI. The command
  assembles the review images there, as an update's CodeBuild job
  (`BUILD_GENERAL1_SMALL`) otherwise does.
- Sign in to AWS as an administrator of the installation's account, with
  credentials that stay valid throughout, and set `AWS_REGION` to the
  installation's Region. The command changes an IAM role's policy.
- Have the GitHub App's settings page open, signed in as an owner of the App.
- Do not start an update or run setup until the move is finished.

Reviews pause while the stacks change. Requests that reach MAR meanwhile are
stored and run afterwards. Requests that GitHub sends to the old webhook
address after it is gone fail, and GitHub does not send them again by itself;
[step 3](#3-point-the-github-app-at-the-new-addresses) covers them.

## 1. Download the release worker

```bash
export AWS_REGION=us-east-1 ACCOUNT=<AWS account ID> VERSION=<first ZIP release, for example v1.2.3>
mkdir mar-zip-migration && cd mar-zip-migration
curl -fsS https://multiagentreviewer.com/api/releases |
  jq -e --arg v "$VERSION" '.entries[] | select(.version == $v) | .worker' > worker.json
curl -fsS -o worker "$(jq -r .url worker.json)"
echo "$(jq -r .sha256 worker.json)  worker" | sha256sum --check && chmod +x worker
```

## 2. Run the move

```bash
set -o pipefail
flock --verbose -n migration.lock ./worker migrate-lambdas-to-zip -account "$ACCOUNT" 2>&1 | tee -a migration.log
```

Run only one copy at a time: a second one can make a healthy move fail. The
lock refuses another copy in this directory, but not one elsewhere.

The command:

1. lets the installed deployment role read Lambda packages, with the temporary
   inline policy `mar-zip-migration`. The new release adds that permission, but
   CloudFormation needs it to install the new release;
2. updates the image retention of `MarAssets`, and nothing else in that stack,
   so that release images stop expiring. The old release keeps only 27, and a
   later rollback of the stack would otherwise bring that limit back;
3. copies the six review images and four Lambda packages into the
   installation's repository and bucket while reviews keep running;
4. pauses reviews, waits for running ones, starts the two AWS Backup jobs and
   records the review count, exactly as an update does;
5. updates `MultiAgentReviewerLifecycle`, then `MultiAgentReviewer`, then
   `MarAssets`. Each stack is planned only after the one before it finished,
   because it reads the new addresses and permissions from it. As each stack
   commits, the command records the new addresses in the lifecycle table
   (`Origin`, `ManagementOrigin`, `WebhookOrigin`, `ReplayFunction`) and in the
   update page's sign-in parameter `/multi-agent-reviewer/lifecycle/oauth`. The
   stacks update their own SSM parameters. Once `MultiAgentReviewer` commits,
   every address is final and the command prints the GitHub App's settings;
6. checks that the three new addresses respond and that the review count is
   unchanged, then reopens reviews and records the new release;
7. removes the temporary policy and deletes the old container-image functions,
   which the lifecycle stack keeps when it replaces them.

`MultiAgentReviewer` can stay in `UPDATE_COMPLETE_CLEANUP_IN_PROGRESS` for
several minutes while CloudFormation deletes the old functions. Do step 3 as
soon as the command prints the addresses; do not wait for it to finish.

## 3. Point the GitHub App at the new addresses

Open the App's settings: **Settings → Developer settings → GitHub Apps → Edit**
of the account or organization that owns it. The command prints each value:

| Setting | New value |
| --- | --- |
| Homepage URL | the new dashboard address |
| Callback URL (two entries) | `<dashboard>/auth/callback` and `<update page>/auth/callback` |
| Setup URL | `<dashboard>/github/install/callback`, keeping the existing `?state=…` part |
| Webhook URL | the new webhook address |

Replace the old entries; keep the webhook secret, permissions, events and
private key as they are. GitHub has an API for the webhook address only, so the
other settings need this page.

Then open **Advanced → Recent deliveries** and choose **Redeliver** on every
failed delivery since the application stack changed. GitHub keeps deliveries
for three days.

## 4. Finish

```bash
aws lambda list-functions --output table --query \
  "Functions[?starts_with(FunctionName,'MultiAgentReviewer')].[FunctionName,PackageType,VpcConfig.VpcId]"
```

Every function must show `Zip` and no VPC. Then sign in to the new dashboard
and update page, and push a commit to a pull request to confirm that its review
starts. Links to the old dashboard in earlier GitHub Checks and comments no
longer work; the same reviews are in the new dashboard. The installation entry
on multiagentreviewer.com shows the new address after the dashboard next
reports to it, at the latest within a day.

## If it stops

Run the same command again. It continues an interrupted move, retries a failed
one and skips stacks that already moved. If only the last part, removing the
temporary policy and the old functions, failed, it repeats only that, even when
a newer release is published. The ZIP update page blocks new updates until
the command finishes cleanup, even if reviews have already reopened.
The lifecycle stack keeps its old functions until the move finishes, so the
installation can still run between stack updates.

- **A stack update failed.** CloudFormation rolled that stack back. Reviews
  reopen if the addresses respond and the review count is unchanged. Fix the
  cause shown in the stack's events.
- **A check failed.** Reviews stay paused. Fix the reported problem and run the
  command again. The update page shows the failure but does not offer **Run
  checks again**, because only the command can finish the move.
- **The command was interrupted.** Reviews stay as they were, possibly paused,
  until it runs again. The update page shows the update as running. The
  temporary policy stays, because a stack may still need it, and the next run
  removes it.

## There is no way back to container images

The move only goes forward: CloudFormation rolls back a stack update that
fails, and running the command again finishes the rest. It does not reinstall
the container-image release.

If review history or settings are damaged, restore them from AWS Backup. Before
any stack moves to the new release, the command completes a backup of the review
database and one of the settings table in the update vault. The v0.1.0 worker
keeps them for 30 days; later workers keep them for 7. Restore them only into
new resources, as [Browser updates](browser-upgrades.md) describes; never over
the installed ones.
