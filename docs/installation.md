# Installing on AWS

`mar` installs a packaged release into your AWS account. The installer does not
need this repository, Go, Node.js, CDK, or Docker. Release archives contain one
self-contained binary for Linux/macOS, on amd64 or arm64. Homebrew distribution
is planned separately.

## Prerequisites

- A published release and permission to download its private GitHub assets and
  GHCR packages. Releases remain private during development.
- AWS credentials for a dedicated disposable or non-production account and
  region. For this initial installer, use a short-lived administrator
  deployment identity (IAM Identity Center / SSO or an assumed role); it
  creates IAM roles and policies. Do not use a production account.
- A commercial AWS region supporting Aurora PostgreSQL 16.13 and Serverless v2
  auto-pause. Other AWS partitions are not supported by this installer.
- At least 103 available unreserved Lambda concurrency slots before installation.
  One slot is reserved for reporting and two for management, leaving AWS's required unreserved minimum.
  Low-quota accounts must obtain a regional quota increase first. The installer
  checks this before creating resources; it does not submit quota requests.
- Fargate capacity/quota for the workflow: one live review can run four 1-vCPU
  provider tasks concurrently; overlapping reviews need additional headroom.
  The credential-free fixture uses smaller tasks and does not prove native-review
  capacity. AWS can still reject deployment or execution for other account limits;
  the installer reports those errors instead of claiming readiness.

Storage and request charges apply, and verification runs billable AWS tasks.
Aurora and review workers can scale to zero; retained S3, ECR, EFS, database
storage, and backups are not free.

## Download

Choose an available release and your platform. This example uses an Apple Silicon
Mac; replace `darwin_arm64` with `darwin_amd64`, `linux_arm64`, or `linux_amd64`.
The GitHub CLI is one way to download private assets, not an installer dependency.

```bash
gh release list --repo conn-castle/multi-agent-reviewer
export MAR_VERSION='<published-version>'
export MAR_ARCHIVE="mar_${MAR_VERSION}_darwin_arm64.tar.gz"
gh release download "$MAR_VERSION" --repo conn-castle/multi-agent-reviewer \
  --pattern "$MAR_ARCHIVE" --pattern checksums.txt
awk -v archive="$MAR_ARCHIVE" '$2 == archive { print }' checksums.txt | shasum -a 256 --check
tar -xzf "$MAR_ARCHIVE"
./mar version
```

Move `mar` to a directory on your PATH if desired; it needs no adjacent data files
and never modifies or updates its executable. Checksums detect download corruption;
their trust comes from the same authenticated release channel, not a separate signature.

## Install

Configure AWS access explicitly. For IAM Identity Center / SSO, use device login:

```bash
aws sso login --profile your-profile --use-device-code --no-browser
```

Follow the link and device code printed by AWS. The installer uses the normal AWS
credential chain; it does not copy AWS credentials into files or container images.

For private GHCR images, set `MAR_RELEASE_USERNAME` and `MAR_RELEASE_TOKEN` securely
in the environment. Use a GitHub username and a token with `read:packages` and access
to these packages; authorize the token for organization SSO if required. Do not put
the token on a command line or in a tracked file. These are download credentials,
not the GitHub App or native-provider credentials used by reviews. Public images
can be read without these variables when distribution becomes public.

For an organization installation, include the GitHub organization and initial
management administrator:

```bash
./mar install --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1 \
  --github-organization YOUR_GITHUB_ORG --github-admin YOUR_GITHUB_USERNAME
```

For a personal installation, use `--github-personal YOUR_GITHUB_USERNAME`; that
user is also the initial administrator unless `--github-admin` overrides it.
`--github-admin` alone is rejected: it requires `--github-personal` or
`--github-organization`.

`--account` is an expectation, not a way to select credentials: a mismatched
authenticated account fails before any resources are changed. The CLI prints the
account, region, release, and resource summary, then asks you to type the account
number. `--yes` skips only that confirmation, not identity or prerequisite checks.

Progress and results are printed on stdout. Structured JSON log records go to
stderr, and a failed command prints one `mar:` line there. The records are
`mar_command_failed`, the command's one failure record (ERROR, or WARN for
`invalid_arguments` and `installation_not_confirmed`; with `command`, `reason`,
`message`, available account, region, release, stack, change-set, execution
and run identities, `execution_status` and `execution_error` once `mar verify`
observed the execution, and `error_types`), plus `stack_status`,
`stack_update_planning`, `stack_update_started`, `fixture_started`,
`github_onboarding_attempt`, `github_onboarding_failed`,
`github_onboarding_marker_failed`, `github_onboarding_cleanup_failed`, and
`github_readiness_failed` (INFO for `setup_incomplete`; WARN for an
unavailable, out-of-scope, or under-permitted installation, a changed
repository list, and waits on an external service: GitHub unavailable
(`github_unavailable`) or rate-limiting (`github_rate_limited`), or
`credentials_unreadable` because Parameter Store throttled, failed with a 5xx,
timed out, or could not be resolved; ERROR otherwise, including denied,
missing, or invalid credentials and rejected or invalid GitHub requests). AWS failures add `aws_service`,
`aws_operation`, `error_code`, `service_request_id`, `http_status`, and
`transport`. Image-copy failures add `image_target`, `registry` (`source` or
`destination`), `registry_operation`, and `http_status`. Onboarding GitHub
failures add `github_operation`, `http_status`, and `github_request_id`; a
management GitHub account lookup (`mar access configure` or the connect
administrator check) adds `http_status` and, when GitHub returned one,
`github_request_id`. During onboarding, a GitHub 429, or a 403 with no
rate-limit quota left, is `github_rate_limited`, and a 5xx is
`github_unavailable` with its `http_status`. When the failure's
underlying category differs from the command reason (for example a management
configuration write or an onboarding failure re-categorized by the command),
`cause_reason` names it. SDK message text is never
logged, and neither is the onboarding state; `state_digest` (the first 6 bytes
of its SHA-256, in hex) correlates CLI and setup-page records. A release whose
application template does not declare every parameter the installer submits is
refused as `release_invalid` before any resources change.

A new installation performs these steps (the update path is described below):

1. Check AWS identity, existing stack ownership, Lambda quota, and release image access.
2. Create `MarAssets`: a private, encrypted, versioned S3 bucket and private ECR repository.
3. Copy nine digest-pinned images into ECR in your account/region, without Docker.
4. Upload the embedded CDK-generated application template and create `MultiAgentReviewer`.
5. Open one secure setup link. GitHub asks the user to approve private App
   creation and then choose repository access.
6. Receive the App's one-time private key, OAuth client secret, and webhook
   secret directly from GitHub; store them in SSM SecureString without a download,
   file, prompt, or command-line value.
7. Verify App ownership, exact permissions/events, webhook and callback URLs,
   installation permissions, and repository access; then update and verify the
   CloudFormation App/installation IDs.
8. Report the management URL and verification command.

No existing bucket, CDK bootstrap stack, development-account resources, or stored
provider credentials are assumed. Templates and image digests are embedded in the
binary; CloudFormation owns deployed stack state. GitHub download credentials are
not passed to AWS tasks or persisted by the installer.

Rerunning the same release reuses its completed stacks and identical image tags.
To update an existing MAR installation, download the desired release and run its
`mar install` with the same account, region, and profile. Existing GitHub IDs,
management configuration, and provider credentials are not reset; GitHub onboarding
flags are unnecessary for an already configured installation.

Application updates deliberately interrupt ongoing work. Before running the new
installer, arrange a maintenance window with no new webhook deliveries, CLI
reviews/hosted-auth tasks, or management connection attempts. Keep it in effect
until installation and interruption reporting finish. Disable webhook delivery at
the source if necessary; MAR does not install a permanent admission gate. GitHub
does not automatically redeliver missed deliveries: redeliver them or trigger a
new review after the window.

After validating a nonempty safe application change set, the installer inventories
only the identified application's workflows, dedicated ECS cluster, and Check
reporter, including the optional development resume-canary workflow when present.
It stops running reviews, fixtures, and connection workflows with
`Error=ReleaseInterrupted`, then stops remaining cluster tasks, including pending
and already-stopping tasks, with the same stop reason. It waits for positive
terminal workflow and `STOPPED` task observations and repeats discovery until two
quiet sweeps, five seconds apart. The stop phase has a 20-minute limit. Incomplete
inventory, API failures, or unconfirmed stops prevent change-set execution. A
failure can leave work already cancelled; keep starts paused and rerun the same
release. Stopping work is irreversible even if the subsequent update rolls back.
Repeated listings mitigate delayed discovery; they are not an atomic lock or a
promise to catch starts made during the maintenance window.

Affected review Checks complete with a `failure` conclusion and the title
**Release interrupted review**. Generic aborts keep their existing cancelled
behavior, and incomplete artifact details remain visible. Connection pages explain
release interruption and retain the existing 17-minute retry interval after the
workflow stop; saved connection receipts remain valid. Already saved credentials
and published reviews are not undone. Direct hosted-auth tasks are stopped and
observed through ECS; they do not gain a GitHub Check.

After CloudFormation confirms the requested application release, the installer
synchronously invokes its newly deployed reporter for interrupted reviews, so the
first rollout repairs Checks even if the previous reporter handled the abort.
Development resume-canary reviews are included in this reporting and exact-release
retry behavior.
A reporting failure fails the installer command even though the release is already
installed. Rerun that exact release to retry reporting without stopping new work.
The canonical execution error/cause records identify the interruption and target
release; no deployment ledger is added. Recovery scans retained aborted review
executions and selects only this target release. Complete recovery before moving
to a different release; execution history is not retained indefinitely. EventBridge
terminal notifications remain the fallback, subject to their configured retries.
Fresh creates, asset-only operations, empty change sets, and exact-release reruns
do not stop work. An exact-release rerun can still replay interruption reports.

The installer identity needs `cloudformation:ListStackResources`,
`states:ListExecutions`, `states:DescribeExecution`, `states:StopExecution`,
`ecs:ListTasks`, `ecs:DescribeTasks`, `ecs:StopTask`, and `lambda:InvokeFunction`
in addition to its existing deployment permissions, scoped to the installation
where the APIs support it. This policy is implemented by the new `mar install`;
direct CDK/CloudFormation updates and older installers bypass it. Do not use those
paths for an update with ongoing work.

The installer updates only MAR-owned stacks. It preserves existing parameter values
unless the release supplies a replacement image digest, preserves other stack tags,
and inspects all pages of CloudFormation
UPDATE change sets before execution. It refuses resource removal/import, nested
stack changes, and replacement or potentially replacing modifications of S3, ECR,
RDS, EFS, DynamoDB, Secrets Manager, SSM, and workflow identities. Function URL
configuration changes are refused too; a conditional URL change is allowed only
when its sole property dependency is the ARN of a Lambda function that AWS confirms
will not be replaced. Storage references are checked again after the assets update
and submitted as the same explicit bucket and repository values, never redirected
to a newly added bucket. Other existing parameters are retained with
`UsePreviousValue`. A stack whose physical identity changes during deployment is
refused; the installer does not report a replacement stack's outputs.
Changes requiring such a migration fail explicitly; deleting the installation is
not an update workaround. This is not a general database/schema migration engine
or a promise that arbitrary older releases can be installed over newer ones.

Updates proceed assets-first, then application; they are not an atomic transaction
across both stacks. A failure can leave the assets stack on the requested release
while the application remains on the previous release. Rerun the same installer
to resume. Interrupted creates and identified same-release updates can be waited
on again. Failed updates roll back through CloudFormation and are reported as
failures, never as successful installs; after rollback completes, another update
attempt is allowed. Other failed states require inspection of CloudFormation events.
If the local process stops, an already-started AWS deployment continues. Unowned
resources and concurrent updates targeting another release are never adopted.
Unexecuted failed change sets are cleared so a later retry is not stuck on an old
plan. CloudFormation's reason for a failed or non-executable plan is printed on
stdout (`Update plan failed: …` or `Update plan is not executable: …`), not in the
`mar:` error line. A CloudFormation status outside its documented form is
reported as `UNRECOGNIZED`. An empty plan is not success unless the stack independently confirms the
requested release. Updates leave existing Lambda reservations in place rather
than applying the new-installation concurrency preflight again; AWS can still reject
new resource requirements, which is reported as an update failure.

After updating, run `mar verify` and a real PR review to verify infrastructure and
current provider/GitHub access. Do not reconnect accounts merely to apply an update.

## Verify infrastructure

```bash
./mar verify --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

This runs the existing credential-free hosted fixture through real preparation,
parallel fixture reviewers with deterministic extraction, grouping, and history
finalization. It includes
one simulated provider failure to exercise sibling isolation. It does not invoke
native subscription agents or write to GitHub. The execution ARN is printed.

`mar verify` passes only when the execution SUCCEEDED **and** the committed
artifacts match the fixture: each provider's attempt manifest records its injected
outcome, and the grouping manifest records success. A SUCCEEDED status alone is
not a pass, because grouping and finalization also succeed when they commit a
failed result. A failed execution is reported with its ARN, status and Step
Functions error name; a failed verification names the problem (for example a
missing, unreadable, or mismatched manifest). The Step Functions Cause is never
printed. The command waits for the deployed workflow deadline, read from the
deployment snapshot (`Workflow.TimeoutSeconds`, currently 5 h), plus
10 minutes, so a slow but valid fixture is observed to its own end. If the
snapshot cannot be read, it fails with `deployment_snapshot_unavailable` before
starting the fixture rather than guessing a wait; an older installation whose
hosted outputs do not name the snapshot gets the same reason and is asked to
update with `mar install`, then rerun `mar verify`. If the local wait ends before
a terminal status, the command reports `fixture_unobserved`: the execution
could not be observed to completion, which is not proof that it failed.
`wait_end` names why the wait ended, and the message names the matching step:
`deadline` (still running at the deployed deadline plus 10 minutes; inspect it
in Step Functions), `interrupted` (you interrupted the wait; the execution
continues, so inspect it there or rerun `mar verify`), or `describe_failed`
(Step Functions could not describe the execution; inspect it there, then rerun
`mar verify`).

If GitHub flags were omitted, infrastructure is installed but GitHub remains
unconfigured. Resume the automatic flow with `mar github connect --organization
ORG --admin USER ...` or `mar github connect --personal USER ...`. Rerunning that
command resumes the same durable attempt; it does not create another App. Native
provider credentials are connected separately.

The secure setup link expires after 24 hours. An expired attempt that already
holds GitHub's App result or ready marker is still resumed: the command prints
`Resuming the earlier GitHub onboarding attempt…` instead of a new link and
finishes storing and verifying that App. If such an attempt has a ready marker but
no stored result, it fails with `attempt_result_missing` instead of waiting. An
expired attempt with no result, ready, or failed marker can never complete.
Once it is more than one hour past expiry, the command deletes the `complete`
and `request` parameters the listing found for it (never a `result`, `ready`,
or `failed` parameter, so a result GitHub stores after the listing is kept and
the next run reports that attempt as `attempt_unreadable` instead of creating
another App) and logs INFO `github_onboarding_attempt` with
`action=expired_removed` and `state_digest`, then creates a new request. If that
delete fails, WARN `github_onboarding_cleanup_failed` records it, the new request
still proceeds, and the next run retries the delete. While any
attempt holds App credentials, the command refuses to start another App request
and names that attempt by App slug, owner and administrator; rerun with that
owner and administrator to resume it. The setup pages themselves still enforce
expiry: an expired link shows "invalid or expired", and a page that cannot read
its setup state returns 503 and asks you to retry shortly.

When the stored App result cannot complete the installation
(`app_settings_mismatch`) or cannot be decoded (`result_invalid`), the command
marks the attempt failed, and later reruns refuse it with `attempt_failed`
instead of failing the same way again; its setup page asks you to rerun the
installer. The message names the attempt by its 6-character ID (also shown in
the App name), App slug, owner and administrator. To recover, delete that
attempt's `request`, `result`, `complete`, `ready`, and `failed` parameters
under the SSM prefix and ID the message prints, delete the unused GitHub App,
then rerun the command.

When GitHub credential parameters are throttled or denied, `mar github connect`
reports that they could not be read or checked (with the AWS error code) and
asks you to rerun; the workspace readiness check asks you to retry shortly.
Reconnecting the App is requested only when its private key parameter is absent.

### GitHub connection recovery

`mar github connect` refuses to create another App when the installation
already holds part of a GitHub connection. MAR has no command that adopts or
repairs an existing App for reviews; recover these states manually, then rerun
`mar github connect`. The connection consists of the `MultiAgentReviewer` stack
parameters `GitHubAppId` and `GitHubInstallationId` (both `0` when unconnected)
and three SSM SecureString parameters:
`/multi-agent-reviewer/github-app/private-key`,
`/multi-agent-reviewer/github-app/webhook-secret`, and
`/multi-agent-reviewer/management/oauth`. Onboarding attempts live under
`/multi-agent-reviewer/github-app/onboarding/`. Each refusal names the
parameters it found.

- `connection_partial`: only one of `GitHubAppId` and `GitHubInstallationId` is
  set; the message names which. Either set both to the connected App's values,
  or set both to `0`, delete every parameter under
  `/multi-agent-reviewer/github-app/` and
  `/multi-agent-reviewer/management/oauth`, and delete the unused App in
  GitHub to start over.
- `connection_inconsistent`: both IDs are set but one or more of the three
  credential parameters is missing, or the stored private key cannot sign a
  GitHub App token; the message names each one. For the private key (missing
  or unusable), generate a new private key in the App's GitHub settings and store
  it as SecureString `/multi-agent-reviewer/github-app/private-key`
  (overwriting an unusable value). For the
  webhook secret, set a new secret in the App's GitHub settings and store the
  same value as SecureString `/multi-agent-reviewer/github-app/webhook-secret`.
  For `/multi-agent-reviewer/management/oauth`, run `mar access configure`
  (below) with the App's client ID and a new client secret.
- `credentials_without_attempt`: the stack is not connected and no onboarding
  attempt can resume, but credential parameters exist; the message names them.
  If they belong to an App you still use, set `GitHubAppId` and
  `GitHubInstallationId` to its values. Otherwise delete them (and the unused
  App in GitHub). When only `/multi-agent-reviewer/management/oauth` exists, it
  was written by `mar access configure`, which configures management sign-in
  only: delete it with
  `aws ssm delete-parameter --name /multi-agent-reviewer/management/oauth`.

To set the two IDs, update only those parameters of the `MultiAgentReviewer`
stack, keeping its current template and every other parameter's previous value.
Do not run `mar access configure` on an installation without a connected App:
the parameter it writes blocks `mar github connect` until
`/multi-agent-reviewer/management/oauth` is deleted.

## Management sign-in and access

Releases built with management support include a small hosted access page. Older
published releases do not gain this feature by rerunning their installer. The
new installer must be downloaded to update existing stacks; rerunning an older
binary does not fetch newer code. Do not delete a deployment to perform an update.

Normal installation automatically configures management sign-in from the **same
GitHub App** used for reviews. The user does not handle its OAuth client secret.
`mar access configure` recovers management sign-in only: it rewrites
`/multi-agent-reviewer/management/oauth` for an App that is already connected.
It does not connect an App for reviews (see
[GitHub connection recovery](#github-connection-recovery)). To restore
management sign-in, run:

```bash
mar access configure --owner YOUR_GITHUB_USERNAME --client-id YOUR_APP_CLIENT_ID \
  --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

The command verifies your AWS account, resolves the owner username to a stable
GitHub user ID, and prompts for the client secret without terminal echo. Piped
stdin is supported; do not pass secrets as flags or put them in tracked files.
It stores the configuration as SSM SecureString and prints the exact Callback
URL to set manually in the adopted GitHub App and the management URL to open.
If the deployment's management outputs are absent, it fails with
`outputs_missing` and asks you to install a release with management support;
any other read failure is `outputs_read_failed`, which names the AWS error code
and asks you to rerun. Saving
configuration is not proof of successful OAuth; complete sign-in in your browser.
There is no public first-visitor setup or automatic organization access.

The owner signs in with GitHub and enters another person's username on the access
page. Confirm the linked account and numeric ID before granting access. **Every
added user is an administrator**, able to add/remove other administrators.
The owner cannot be removed through the page. Names are labels: grants follow
stable account IDs across renames. Leaving a GitHub organization does not
automatically remove access. Teams, member discovery, email invitations, and
viewer roles are not included. Username lookup uses GitHub's public API and can
be rate-limited; retry later on lookup errors. Enterprise Managed User discovery
is not supported by this unauthenticated lookup.

Sessions last eight hours. Logout removes the session; access removal rejects
that user's sessions on subsequent authorization checks, including after re-add.
Repeated sign-in clicks in the same browser reuse a pending GitHub redirect.
Additional unauthenticated login starts from the same client address are limited;
wait a few seconds and retry.
An already-authorized in-flight operation may finish. No GitHub user/refresh
tokens are retained. Existing GitHub account security protects sign-in; this
does not independently enforce an organization's MFA or SSO policy.

For owner/OAuth recovery, run the same command with **`--replace`**. This explicitly
resets access to the named owner and invalidates all previous sessions and grants.
It never changes review credentials. Use it if the owner loses access or the App
must be replaced. If only the management URL changes, update the App callback to
the current deployment URL; the application reads that URL from current outputs.

## Connect reviewer accounts

The signed-in workspace lists Codex, Claude, Antigravity, Grok, and Muse. Connect the
accounts enabled in your review settings, plus Codex to combine the findings.
Choose **Connect** for an account. Preparing its private login task can take a few minutes.

- **Codex, Grok, and Muse:** open the displayed approval link, enter the displayed one-time
  code if requested, approve access, and return to MAR.
- **Claude and Antigravity:** open the approval link and sign in. Copy the one-time
  authorization code shown by the provider into MAR and choose **Complete connection**.
  Copy the whole code, including any `#` suffix.
  The page stays still while you type, then checks progress automatically.

You never download or copy provider credential files. Claude's native `setup-token`
command generates its subscription token inside the private task and stores it directly
in SSM SecureString. The other providers store only their credentials in private EFS.
No provider credentials are displayed in the workspace or copied to application logs.
After a new successful sign-in, the workspace shows the account email reported by
Codex, Grok, Antigravity, or Muse's saved sign-in credential, when available. It also
shows Codex's reported plan and account ID. These details describe the last
sign-in, not current entitlement; older connections have no captured identity
until reconnected. Claude's hosted setup-token flow does not provide an account
email, so its account identity is shown as unavailable.

While waiting, connection status updates in place every two seconds without
reloading the page. Code-entry forms stay untouched; browsers without JavaScript
refresh only waiting pages. Duplicate clicks reuse the active attempt. If a start
response is lost, **Retry starting** resumes the same attempt safely. Approval alone
is not success: **Connected** appears only after native authentication succeeds and
credentials are securely saved. Container shutdown and temporary approval cleanup
continue in the background. A cleanup failure does not erase the saved connection
and remains visible in task logs and connection status. A successful connection is
the last login result, not a guarantee that credentials remain valid. Reconnecting
is disabled until the previous task has stopped.

The native login has a fifteen-minute limit, with twenty minutes allowed for AWS
preparation and execution together. Closing the page does not cancel it. After an
AWS timeout or operator cancellation, reconnect is temporarily withheld to let
the native task stop (17 minutes after AWS reports the execution stopped). Normal task
failures can be retried immediately. Expired device codes are not reused for a new
attempt. Do not run CLI and browser provider logins simultaneously.

The workspace checks current GitHub installation permissions and repository access.
Use **Manage repositories** to change the App's repository selection in GitHub.
If GitHub is unavailable, the workspace remains usable but does not report setup complete.
When GitHub access needs attention, the workspace says what is wrong and the step
that unblocks it: ask the AWS operator to run `mar github connect` (GitHub not yet
connected, or App credentials missing or invalid; see
[GitHub connection recovery](#github-connection-recovery)); unsuspend or
reinstall the App, choose repository access, approve pending permissions in
the App's GitHub installation settings, or remove unexpected permissions in
the GitHub App registration's Permissions & events page (the workspace links to
the relevant settings when GitHub supplies the App owner); reload the page
(the repository list changed while loading); or retry shortly (GitHub or Parameter
Store did not answer correctly). GitHub and AWS error text is never shown.
If the repository list cannot be loaded completely, the workspace still reports GitHub
access and asks you to reload; settings will not treat an incomplete list as proof
that a repository is unauthorized.

Muse is opt-in: after connecting it, add a Muse reviewer in **Review settings**.
Existing reviewer lists stay unchanged when support is deployed or an account is connected.

Once the enabled reviewer accounts and Codex (also required for synthesis) are
connected and GitHub has at least one authorized repository,
the workspace shows **Setup complete · Try your first review**. Open a pull request
or push a new commit to an existing PR in one of the listed repositories. Follow the
**Multi-Agent Review** check in GitHub, then read the combined review. This real run
verifies current subscription access, webhook delivery, review execution, and publication;
the setup checklist alone does not prove those things.

The checklist uses installation defaults and effective settings for authorized
repositories, including repository overrides. Disabled providers do not require
sign-in. Setup completion waits until the full repository list and review
settings can be checked.

If the check requests sign-in or reports a subscription limit, reconnect that
provider to use another account, or wait for its allowance to reset. Reconnecting
does not retry an already claimed commit. For an eligible usage-limit failure,
use **Resume review** on that check first: it reuses successful native reviews
instead of rerunning every reviewer
([Recover an eligible usage-limit failure](#recover-an-eligible-usage-limit-failure)).
An operator can start a new review of the same PR with `hosted-start`, which
runs every selected reviewer again rather than resuming the failed run. Missing
checks require webhook investigation.
Operator CLI authentication remains available for recovery; do not use CLI and browser
login simultaneously for the same provider.

## Recover an eligible usage-limit failure

For an eligible current-format usage-limit failure, the failed Multi-Agent Review
Check offers **Resume review**. Choose that action for recovery; GitHub's generic
**Re-run** control is not the recovery action. Only the numeric GitHub identity
of the MAR owner or a current management administrator can start it. Restore
capacity by reconnecting or switching the account on the linked management page,
or wait for reset, then request recovery. The original commit, settings and
successful native reviews remain pinned; all extractions run again. A different
failure or missing evidence requires operator investigation. Recovery uses the
deployed release and incurs provider usage. Each attempt gets a new
**Multi-Agent Review** Check with accurate running status; the previous Check
retains its failure and links to its successor. Use **Resume review** on the
latest failed Check; old controls cannot start another attempt. The hosted
qualification procedure is described in
[Hosted resume canary](review-qualification.md#hosted-resume-canary).

The Resume action uses Check run events. GitHub automatically subscribes an App
with Checks write permission, which MAR requires, to Check run events, so no
settings change is needed. An App created by this release also lists Check run
next to Pull request; an App connected earlier lists only Pull request and still
receives these events. `mar github connect` accepts either event list. It rejects
any other event list, and it does not treat Check run as unexpected access.

## Configure reviews

In the signed-in workspace, choose **Configure reviews**. Installation defaults
apply to every authorized repository. Select a repository to view its effective
settings. Add, duplicate, remove, or reorder reviewer entries. Multiple entries
may use the same provider, model, and reasoning; each runs independently with a
stable reviewer ID and editable label. At most 10 reviewers can be enabled per
repository: for the installation defaults and for each repository's effective
settings that resolve. A save checks every such scope, not only the one being
edited; a historical override that no longer resolves against the defaults is
not checked on save, and its reviews are refused (the webhook replies 503) until
it is fixed. A sparse override that would no longer resolve is refused on save
(see below). The page shows "N of 10 enabled", and a save that enables more is
refused with a 400 whose message names the scope, the count, and the limit,
for example "Settings were not saved: repository acme/widget (ID 42): 11
reviewers are enabled, but at most 10 reviewers can be enabled per repository;
open the review settings for acme/widget and disable or remove reviewers
there. Check the values below and save again." For the installation defaults
the message starts "installation defaults:" and ends the rule with "disable or
remove reviewers in the installation defaults". When the over-limit scope is
not the one being saved (for example a repository saved before the limit
existed), the message ends instead with "Those settings are not the ones shown
below: open them from Installation or repository above and reduce their
enabled reviewers (or remove the stored override if the GitHub App can no
longer access that repository), then save these again." Disabled rows do not
count. A save that would exceed the 350 KiB settings storage limit is refused
and asks you to remove unused repository overrides. Settings saved before the
limit existed still load, so the page can show and fix them, but a review of a
repository whose settings enable more than 10 reviewers is refused before any
work starts: the webhook replies 422 with a plain-text message and logs `code`
`too_many_reviewers`, and `hosted-start` exits 1 with reason
`too_many_reviewers`. For a delivery the webhook has not stored yet, the
message asks you to disable or remove reviewers in review settings, then
redeliver from GitHub. For a redelivery of a delivery whose review input was
already stored with more than 10 reviewers, the stored input cannot change, so
the message says it is refused on every redelivery: fix the settings, then
trigger a new delivery by pushing a commit or reopening the pull request. Because the hosted review Map runs up to 40 reviewers concurrently,
every allowed roster runs in one wave. Each reviewer row controls enablement, native model ID, and reasoning
effort through dropdowns with suggestions captured from Agent Layer dispatch options. Select **Custom** to enter another valid native model ID or effort; the suggestions are not a complete catalog, and saving does not prove account access. **Final review · Codex** separately controls the model and reasoning used to
combine findings; disabling the Codex reviewer does not disable synthesis.

Claude defaults to high **Reasoning effort** and medium **Review intensity**.
These are independent: reasoning maps to `--effort`, while review intensity maps
to the native `/review low|medium|high` level. Both can be changed in installation
settings or repository overrides. Existing saved reasoning is preserved; older
settings without a review intensity use medium, independent of reasoning.

**Rollback compatibility:** deploy all readers that support `review_intensity`
and `reviewer_instances` before saving these fields. Older releases strictly reject new fields in both
stored settings and retained run snapshots. Once it has been saved, do not roll
back to those readers without a schema-compatible rollback plan; prefer a forward
fix. Removing the field only from live settings does not make newer immutable
run snapshots readable by old code. Do not rewrite or delete retained review
artifacts as a rollback workaround.

Antigravity Gemini variants are selected by native model ID, for example
`gemini-3.8-flash-high`. The settings page shows those IDs, not display labels.
The `-low`, `-medium`, or `-high` suffix fixes reasoning effort, and the effort
control is omitted while the stored effort already matches. Saving a fixed
variant without an effort uses that suffix. An explicitly submitted effort that
conflicts with it is rejected and left unchanged. Custom is prefilled with the
stored native model ID; a label such as "Gemini 3.8 Flash (High)" is accepted
only as that same ID. Other Antigravity models keep an independent effort
field. The native adapter still sends the matching `--model` and `--effort`
flags.

Repository settings inherit installation defaults until you explicitly override
an individual field. Inherited reviewer cards remain visible with effective
values. Each applicable field shows **Inherited from installation** or
**Repository override**, with distinct styling, an inheritance checkbox (uncheck
to override), and a reset button. Label, enabled state, model, independent
reasoning, Claude review intensity, synthesis model/reasoning, and automatic
follow-ups inherit separately. Explicit selections remain overrides even when
they equal the current installation value; false and zero are explicit values.
Viewing or saving a fully inherited repository creates no override record.

**Use the installation reviewer list** controls membership and order only.
Adding, duplicating, removing, or moving a reviewer customizes this list; changing
a field leaves it inherited. A customized list can still inherit individual
fields for matching installation reviewer IDs. Repository-only reviewers require
complete explicit selections. **Reset reviewer list to installation** restores
membership/order, removes repository-only reviewers, and preserves submitted
field overrides for matching installation IDs. Field reset restores just that
field. Rows removed from the unsaved form restore their initially loaded field
overrides when the list is reset; rows still submitted keep their current edits.
Saving a row removal deletes its field overrides, so a later list reset cannot
restore them. **Remove all repository overrides** restores every field and the list.
If stored repository overrides cannot resolve, the page shows an error and this
removal action without an editable settings form. Remove the overrides or restore
the matching installation reviewer to recover the repository's settings.
If removal is refused, no settings have been changed; the error identifies the
affected saved settings. Repair that scope first: reduce enabled reviewers for
a roster-limit error, or restore the matching installation reviewer ID and
provider for an unresolved reviewer reference. If a storage failure leaves
removal unconfirmed, reload to check the saved state. **Reload saved settings**
loads the current revision before retrying, including after a revision conflict.
The server enforces inheritance, repository access, CSRF and revision checks even
without JavaScript; failed editor saves and conflicts keep submitted edits visible
for retry.

Stored sparse exceptions use `reviewer_fields` keyed by stable reviewer ID,
optional `reviewer_order` (an explicit empty array means no reviewers), and
`synthesis_fields`; absent fields inherit. Automatic follow-ups retain their
optional integer. Installation defaults remain the canonical complete settings,
and immutable execution snapshots contain fully resolved settings only.
Default changes reach all unoverridden fields and inherited membership/order.
An installation edit that would orphan a sparse reviewer identity or conflict
with its explicit provider/settings is refused with the affected repository and
reviewer named; reset the relevant override or restore that identity first.

Historical complete reviewer-list, per-provider reviewer-map, and complete
synthesis overrides remain readable with their explicit values. Editing them
exposes those fields as explicit overrides, even when equal to defaults; saving
converts their intent to sparse fields without guessing from equality. Complete
lists retain customized membership/order. Legacy provider rows retain list
inheritance and their original explicit full-row selections across installation
list edits; removing their referenced IDs is refused until those overrides are
reset. A historical complete-list row with a different provider for the
same installation ID remains a complete repository-only selection.

The new document fields are a forward-only settings format: once saved, a binary
that predates sparse overrides rejects the settings document because loading is
strict. Roll forward to fix problems, or explicitly reset/convert the new live
fields before rolling back. Sparse fields do not enter snapshots; older retained
snapshots remain readable, and existing rollback restrictions for snapshot fields
such as `review_intensity` still apply. No live migration is required.

Overrides follow GitHub's numeric repository ID across renames, not another
repository later created with its name.
Only repositories currently accessible to the installed App can be edited. Stored
overrides for repositories the App can no longer access remain until an
administrator removes them from installation defaults; they still count toward
the configuration size limit.

Model IDs and reasoning values are native provider inputs. Saving validates syntax,
not subscription entitlement or model availability; providers check those during a
native run. All four reviewers initially remain enabled with the existing development
defaults. Disabling all reviewers prevents new workflows for that repository.

Settings are one versioned record in the existing management DynamoDB table, without
secrets or an expiry. Concurrent saves fail with a reload instruction instead of
overwriting another administrator's changes. Each admitted review snapshots its
effective settings into an immutable S3 execution descriptor and run manifest.
The workflow carries the compact reviewer schedule and descriptor checksum; ECS
receives a verified reference rather than the full configuration. Later edits do
not change running reviews. The operator `hosted-start` command uses the same stored
settings; `--providers` may narrow but cannot re-enable disabled reviewers.
`hosted-start` resolves the repository's numeric identity through operator `gh`
authentication and does not decrypt the GitHub App private key. Local
development commands and credential-free `mar verify` fixtures keep their defaults.

Automatic reviews allow one initial review and two follow-ups by default. Set
the follow-up limit to zero to allow only the initial automatic review. Admitted
attempts consume the allowance even when they fail. All reviewers share one
review checkpoint per PR: once any one reviewer succeeds, later automatic reviews
cover only changes since that commit while the PR base is unchanged and the
commit remains in the PR's history; otherwise they perform a full review. A
reviewer that failed or was added since then does not separately review the
earlier changes. Explicit `hosted-start` requests bypass the
limit and automatic same-head deduplication without consuming or resetting the
allowance. An automatic trigger with no file changes since the shared review
checkpoint on the same PR base also does not consume the allowance or start a review;
MAR records the skip but creates no Check, comment, or reaction on that new
commit. Explicit `hosted-start` requests still run. Saving settings does not
rerun a commit; raising the limit permits later automatic triggers. Once the
allowance is exhausted, each later commit with changes gets one completed
**Multi-Agent Review** Check with conclusion skipped, titled "Not reviewed —
automatic review limit reached", naming the shared checkpoint when that trigger
was evaluated. No reviewer runs, no allowance is used, it offers no recovery, and it does
not certify review coverage. Admitted failures remain explicit. Draft behavior, timeouts and no cancellation on newer
commits remain unchanged.

<a id="connect-codex-in-the-browser"></a>

## Data retention and removal

There is no `mar uninstall` command. Removing CloudFormation stacks is not a data wipe:
S3/ECR storage, EFS authentication, Aurora, database credentials, and the management
auth table are retained; the CLI-created OAuth parameter is also outside stack deletion.
Aurora also has deletion protection. While the application stack exists, its
bucket policy denies deletion of review artifacts to every principal, including
administrators. The policy is removed with the stack (and an administrator can
change it), after which the retained bucket's objects are protected only by
versioning and IAM. Any intentional teardown/data destruction
must explicitly account for retained resources and requires separate authorization.

## Producing a release (maintainers)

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

The release workflow runs when an authorized version tag is pushed. It first runs
the [CLI freshness gate](cli-upgrades.md) and the same
`node scripts/qualify.mjs local` qualification as the required PR job, and retains
the qualification reports and logs as the `release-qualification` workflow
artifact. It then builds and
publishes the eight private GHCR images, pins their digests, synthesizes both templates
from TypeScript CDK, and cross-compiles four Go binaries. It creates a **draft** GitHub
release containing archives, `checksums.txt`, and the embedded `release.json` for inspection.
Publishing the draft is a separate human action. Do not change package visibility
to public until public distribution, including third-party redistribution rights,
has been reviewed. Never include native authentication in the image build context.

Images use `ghcr.io/conn-castle/mar/<target>`. The first release workflow creates
these packages using its own `GITHUB_TOKEN`, so GitHub connects them to this
repository and grants workflow access automatically. No manual package setup or
additional publishing token is required. Let the workflow create these packages;
publish any separate development demos outside this namespace.

Before pushing, the workflow requires each destination to be absent or private.
Each authenticated push verifies workflow write access, and the workflow checks
package privacy afterward. GitHub omits repository metadata from package API
responses to `GITHUB_TOKEN`, so that field is not used as a release gate.
Releases require an organization-owned repository namespace. The checks run
`scripts/package-release-privacy.mjs` (tests: `scripts/package-release.test.mjs`).
Each check logs one `release_package_privacy` JSON line on stderr with `level`,
the workflow `run_id`, `run_attempt`, `ref`, and `sha`, `stage` (`before_push`
or `after_push`), and `reason`: INFO `private` (with `checked`, the number of
packages) when every package passed, or ERROR `package_public`,
`package_lookup_failed`, `owner_not_organization`, or `usage`, with the failing
`target` and a MAR-authored `detail`. A lookup failure adds `http_status` and
`gh_exit`, or `gh_error` when `gh` could not be run. A 404 means the package is
absent only before the push; after the push it is a lookup failure. `gh` output
is never echoed. A tag that is not `vMAJOR.MINOR.PATCH` (optionally with a
prerelease suffix) stops the release with ERROR `release_tag_invalid`, reason
`tag_not_semver`, and the same workflow identifiers.
The old public `multi-agent-reviewer/*`
packages and private `multi-agent-reviewer-release/*` demo packages are separate;
existing installations continue using their embedded image references.

For packaging an already-published set of images, `scripts/package-release.mjs`
takes a version, an `images.json` mapping of the eight targets to GHCR digest
references, and a new output directory. It names every missing, extra, or invalid
`images.json` target, refuses an existing output directory, and fails if the
synthesized application template's `*Digest` parameters differ from the eight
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
