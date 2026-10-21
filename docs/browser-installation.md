# Browser installation implementation

Installer interface 3 is deployed experimentally with durable customer-owned
controls, authenticated public profile lookup and private fresh-download recovery.
On 2026-10-18, an isolated operator download grant qualified a fresh AWS bootstrap:
control creation, exact administrator verification, private release caching,
native image import, permanent endpoints, protected progress and repeated Resume.
Customer-hosted personal/organization lookup and corrective rejection also passed.
An AWS-authorized setup renewal succeeded after that test grant was removed,
preserving the administrator, release, cached artifacts, progress and endpoint URLs.
This did not qualify normal signed-in website issuance/download renewal, GitHub
App creation, administrator OAuth, provider/account linking or full completion.
The qualification account had 1,000 unreserved Lambda slots; it did not establish
live behavior at a 10-slot quota.

The existing vendor OAuth credential is now persisted in SSM and verified through
the actual hosting build role and deployed runtime. Supported Amplify builds run
the live credential readiness gate before application build; an inaccessible test
parameter blocked a real qualification build. Customers perform no credential
provisioning or extra sign-in step. Preserve this prerequisite for future releases;
a public HTTP200 alone does not establish authenticated GitHub access. Existing
immutable interface-1/2 releases retain their original behavior. The approved
scope and remaining billing/PR-page work are in the
[account and installation plan](account-and-installation-plan.md).

## User journey

1. Sign in with the existing MAR website account. Choose commercial/non-commercial
   use once on the installation form. The declaration and an opaque installation
   ID are saved atomically in the website DynamoDB table before the AWS handoff;
   one MAR account can manage both kinds of installation.
2. Look up and confirm the intended GitHub administrator. The browser adds that
   numeric ID to the AWS approval. The website saves the confirmed public ID/login,
   selected AWS account ID (when provided), region and start time as installation
   display metadata. These selections do not prove the actual AWS destination
   or completed installation.
   Customer AWS calls MAR's narrow download-bearer profile endpoint for that ID
   and independently verifies the exact numeric ID, valid login and `User` type.
   A short private Lambda does this before expensive CodeBuild work. Verified
   identity is saved create-only; later phases reuse it without another lookup.
3. **Continue** on the details form opens a short AWS guide before anything is
   reserved: sign in (console or SSO instructions), **Open AWS**, which alone
   reserves the installation and opens AWS (a blocked tab or reload reuses the
   same approval), then create the `MultiAgentReviewerSetup` stack on Quick
   create in the intended AWS account and region, acknowledging IAM resources.
   Detailed steps and the stack-status screenshot are on the public
   `/install/help` page for troubleshooting; waiting for CREATE_COMPLETE is not
   a step in the guide. The private starter saves immutable installation/release/
   administrator controls, initial progress and 24-hour setup authority before
   starting the deterministic workflow. CloudFormation success means controls
   are ready, not that MAR is installed; builds never send later CFN callbacks.
4. Return to the guided MAR tab, which shows AWS-reported progress and opens the
   private AWS setup page when a verified encrypted handoff arrives. Otherwise,
   open **ContinueSetup** in the starter Outputs immediately for protected
   progress, scheduled retry times and **Resume installation**. Once dashboard
   endpoints are verified, continue to the existing GitHub setup page. Personal
   App ownership reuses the verified administrator; organization selection uses
   the same authenticated, rate-bounded vendor service for exactly one public
   organization login. GitHub still verifies App-creation permission. On grant
   expiry, renew access from retained installation progress and return to setup;
   successful bootstrap, selected owner and App configuration are preserved.

5. Create/install the customer-owned GitHub App. Credentials return directly to
   customer AWS. The approved opaque installation identity is retained in customer
   SecureString storage so linking retrieves its saved declaration. Sign in through that App as the approved numeric administrator
   and choose **Finish setup**.
6. Connect providers for enabled reviewers and independently selected normalization
   and combination agents, configure settings, and connect the MAR account using
   the existing dashboard flows. Saved defaults/overrides/catalog behavior stays
   unchanged. Connection checks do not start reviews or prove remaining usage.

The setup form uses friendly parameter labels, grouped prefilled details and
explanations for each verification or temporary authorization value. Download
authorization expires eight hours after issuance. For interface 4, open
**ContinueSetup → Renew download access** if it expires, approve the existing
installation and pinned release with normal MAR sign-in, and return to progress.
The customer backend privately claims and persists the fresh eight-hour grant;
no bearer travels through the browser. The original expired grant stays invalid.
Setup authority lasts 24 hours from control creation. Only an AWS-authorized
workflow renewal can extend it; download renewal does not. Expiration retains
AWS resources and completed configuration.

Interface 3 releases retain seven prefilled
parameters and no editable administrator login. Missing/1 markers retain the
original `MarBrowserSetup` and AdminLogin handoff; interface 2 uses
`MultiAgentReviewerSetup` with its original recovery behavior. Saved releases
are immutable and are never silently rebound to a newer starter or worker.
For interfaces 1/2, initial GitHub setup authorization expires 24 hours after AWS
creates it during setup, before ContinueSetup becomes available; renewing setup
access starts a new 24-hour window. The website states their distinct recovery
paths: retry the saved installation in MAR for expired downloads; renew setup
access through the existing AWS workflow for an expired setup link. The older
`MarBrowserInstaller` workflow name remains supported for recovery; new
installations use `MultiAgentReviewerInstaller` for both the workflow and build
project.

For AWS sign-in, the installation form supports the standard AWS console or
IAM Identity Center (SSO). SSO asks for the AWS-hosted access portal URL and the
12-digit target account ID, then opens an AWS console shortcut with the complete
installation destination. AWS handles authentication and role selection; MAR
does not specify a role. The portal URL remains browser-only. The selected account
ID and region are saved with the installation so its owner can identify it later;
this grants no vendor AWS access.

MAR puts installation parameters, including the temporary `param_DownloadToken`
and `param_SetupToken` bearers, only in URL fragments of the links it opens.
Later AWS redirects can move them into query strings, which server, proxy and
history records may retain. The signed-out console page moves its fragment into
a `hashArgs` query parameter (unauthenticated response, 2026-10-17). Static
inspection of the AWS access portal bundle published 2026-10-13
(`https://assets.sso-portal.us-east-1.amazonaws.com/2026-10-13-09-40-59-803/main.js`,
SHA-256 `c413799291893b1a54a137605d6924606212a9b80446da55e3e121f5f62a51e9`)
shows it sending the shortcut destination to AWS sign-in as a `Destination`
query parameter and able to include its deep link in its sign-in request. This
is not an observed authenticated handoff, and whether an external identity
provider receives these values is unverified. See
[bearer scope](#distribution-interface-and-data).

Portal validation accepts commercial AWS `*.awsapps.com/start` and regional
IAM Identity Center portal formats. It requires HTTPS, rejects credentials,
nonstandard ports, unrelated hosts and unexpected paths, and normalizes the
portal base while dropping pasted query/fragment navigation. The generated
shortcut supplies the explicitly entered account and installation destination.
Custom company redirect domains must use their underlying AWS-hosted portal URL.
Validation happens before installation reservation/download authorization.
Browser tests intercept the external handoff; live SSO role selection and
destination preservation still require qualification with real AWS sign-in.

The PR page and its **Try a review** destination remain deferred. The installer
does not add a placeholder review action, billing or licensing admission.

The MAR account’s installation list shows **Continue setup** for a saved
installation, opening a reloadable guidance page with its selected accounts,
region and original start date. AWS sign-in/approval opens in a separate tab;
MAR remains available with completion examples, stack explanations and the
existing stack’s Outputs → ContinueSetup route. Retry remains an explicit
recovery action, rather than the default route back to a running installation. Retry reuses its original opaque ID
and saved declaration and release with a fresh limited download authorization; it does not
replace customer licensing identity or ask the use question again. The browser
also retains this retry URL when handing off to AWS. After linking begins,
continue recovery from the existing AWS dashboard instead.

When recreating a failed starter, retry must use its original GitHub
administrator. Compare the lookup's numeric account ID with **AdminID** in the
original setup stack's Parameters; a renamed GitHub account retains
its numeric ID. New reservations retain the original confirmed selection and
reject changes on retry. Older records without it still require this comparison;
missing historical administrator or destination metadata is never invented. Existing successful starters renew their link
through the AWS workflow using the approved environment instead.

The initial qualified release metadata is saved with new installation reservations,
so publishing a newer release cannot silently change a retry's images or checksums.
The current distribution readiness gate still applies: pausing or disabling
distribution prevents new grants for both new installations and retries.
An older reservation can recover its metadata when the durable download history
identifies exactly one original release matching the available manifest. That
metadata is saved atomically with its retry grant. Missing/conflicting history
or an unavailable original manifest fails explicitly instead of guessing a
release; recover those using their original AWS starter and approved release.

## Distribution interface and data

Private runtime distribution was approved on 2026-10-16. Reuse Clerk; introduce
no separate identity service or lasting vendor download credential in customer AWS.

| Operation                                  | Request                                                                                                                                  | Response and authority                                                                                                                              |
| ------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `POST /api/account/install/administrator`  | Signed-in same-origin request, `{login}`                                                                                                 | Public numeric GitHub user ID and login; not stored or logged as an account association                                                             |
| `POST /api/account/install`                | Signed-in same-origin request, `{use, confirmed: true, admin_id?, aws_account_id?, region?}`                                             | Installation ID, qualified release identity, public non-secret starter-template URL, worker/bundle checksums and eight-hour limited download bearer |
| `GET /api/installation-downloads/worker`   | Temporary bearer in Authorization header                                                                                                 | Five-minute private S3 object-version download URL, checksum and size                                                                               |
| `GET /api/installation-downloads/bundle`   | Same limited bearer                                                                                                                      | Pinned private bundle object-version download URL, checksum and size                                                                                |
| `POST /api/installation-downloads/profile` | Unexpired download bearer; `{installation_id, release_id, admin_id}` or `{installation_id, release_id, organization_login}`              | Only id/login/type and matching grant binding/expiry; exact administrator checked again in customer AWS                                             |
| `POST /api/installation-downloads/renewal` | Public request UUID, installation/release, private claim digest and the Create's renewal proof (interface 4); later private claim secret | Ten-minute pending request or privately delivered fresh grant; repeated claims return the same token until request expiry                           |
| `GET/POST /api/account/download-renewal`   | Normal MAR session; same-origin explicit owner approval with request/installation revisions                                              | Safe preview/status only; atomically saves one encrypted grant delivery and download ledger entry                                                   |

The durable download ledger contains **MAR account, release, request time**.
The expiring authorization stores only a hash of the bearer and immutable
release metadata; display selections are stored only on the canonical installation
record, not duplicated into the download grant or ledger. The installation launch
accepts the public administrator ID plus selected AWS account ID and region for
that display record; it never accepts AWS credentials, organization rosters,
repository/PR/review data or provider credentials. The profile endpoint accepts an
administrator ID or one public organization login transiently; calling that endpoint
alone never creates an association. Website account
management continues to reject organizations where only user/bot profiles are
allowed. Download renewal accepts no administrator or customer URL/AWS metadata. Network IP/timing remain ordinary HTTP metadata. Download requests
do not prove installation completion or review usage. Existing installation
linking remains the authority for which installations are connected.

The starter template is public because AWS CloudFormation needs a directly
fetchable S3 template. It contains infrastructure/build instructions, not runtime
binaries or authorization. Existing private GitHub/GHCR packages stay private.
AWS parameters include **temporary** download/setup bearers visible to users who can read the customer stack parameters (CloudFormation ignores NoEcho parameters in prefilled links) and possibly in AWS redirect query strings ([AWS sign-in](#user-journey));
no AWS/provider credential or lasting MAR installation key is put in the link.
The limited setup URL authorizes only App owner selection/onboarding; numeric
GitHub authentication and CSRF are still required for deployment completion.
Do not put these links/query strings/headers in MAR analytics or application logs.

## AWS execution and recovery

A customer-owned Standard Step Functions workflow runs separate bounded bootstrap,
GitHub and completion phases. A private preflight verifies the frozen approval and
absence of an application before adopting the first identity. An existing matching
identity avoids both GitHub lookup and download-grant dependence for that check.
The direct worker fallback uses the same authenticated vendor profile endpoint.
Successful initial verification retains only the existing temporary grant and
its effective expiry in customer SecureString storage for organization lookup.
Verification only creates that record when absent; fresh grant delivery is its
only replacement, so a renewal published during an in-flight check survives.
Delivery updates this authorization without starting bootstrap again or extending
setup authority. A recreated setup's initial marker has no locally known deadline;
organization lookup lets MAR's grant check decide and asks for renewal on a 401.

Rate-evidenced 403/429 and temporary upstream failures with usable retry timing and
known grant expiry wait in native Step Functions **Wait**, outside CodeBuild.
Positive jitter never retries before the required instant. At most 48 preflights
and eight hours elapsed are allowed; the earlier setup/grant expiry bounds each
wait. Configuration errors, malformed identity, unknown grant validity, unusable
timing or expired grants pause with a reason and Resume/renewal actions. The
workflow timeout is nine hours; each build gets a fresh deadline from that task's
entry time, retaining the 46-minute deadline, 48-minute task and 50-minute project
bounds. No queue, timer poller or separate workflow engine is introduced.

A private prepare task rejects unsupported input and environment overrides.
Only phase, bound execution identity and a safe request ID enter builds; hashes,
release, administrator, account and tokens come from pinned controls/project
settings. Deployment completion still requires the exact GitHub-authenticated
numeric administrator and existing CSRF checks.

Bootstrap resume traverses exact DescribeExecution identities from the original
execution. The child name is a deterministic hash of its confirmed terminal
predecessor. Concurrent clicks and lost starts reconcile that same child; running
executions, including waits, remain active. ListExecutions absence and CodeBuild
concurrency are not used as evidence that bootstrap work is absent. The progress
surface cannot start GitHub or completion phases, and stops offering bootstrap
resume after a verified dashboard outcome. Later phases retain their existing
conditional request records and reconciliation. The GitHub setup page reads the
workflow's native execution history (including manual renewals and queued
bootstrap builds) and saved execution/request identities for progress, so stopped
or timed-out work cannot look indefinitely active based on a stale progress row.

The verified worker, archive and manifest are cached in a private retained control
bucket before endpoint deployment. Cache resume works before application Outputs
exist. Cache does not bypass first administrator verification. Later phases use
customer caches and do not require vendor downloads. Application/data resources,
App conversion checkpoints and settings remain separate and retained.

The endpoint-only application template is derived from the canonical full
template. It retains the same function, URL, role, log, auth-table and Outputs
resource identities. Completion adds review infrastructure to that same stack.
The installer keeps existing change-set safety checks. Its narrowly separated
bootstrap transition verifies the exact deployed resource inventory before
skipping interruption; a complete installation still requires normal guarded
release interruption. Fresh installations require 10 available unreserved Lambda slots. Status work
queues outside Lambda; other account functions share capacity, and a quota
increase is optional for throughput. The bootstrap excludes deferred queue
resources, environment and permissions.

The website grants no vendor AWS role. The progress function has a separate narrow
role, distinct from the private CFN starter and the build role. Setup token authority
arrives in a fragment, is cleared before any network operation and is exchanged by
same-origin POST for an HttpOnly Secure host-only cookie. Protected actions also
require Origin and CSRF checks. The page uses nonce CSP, no-store/no-referrer and
returns no arbitrary environment or callback forwarding. Missing progress or a
CREATE_COMPLETE stack never proves installed status. Only verified endpoint
readiness permits a validated link to the existing AWS `/setup` surface.

For a retained interface-4 stack, use **ContinueSetup** to inspect safe progress and
**Resume installation** after correcting a failure. If download access expired,
choose **Renew download access**, open the fixed MAR approval URL, confirm once
using the existing MAR sign-in (Google remains supported), then return to progress.
The customer backend saves its random private claim secret before registering the
request with the renewal proof its starter derived from the launch `DownloadToken`
(see licensing-api.md); requests without that proof never reach approval. Approval verifies current owner/account, unlinked status, pinned release,
distribution readiness and request/installation revisions. One transaction saves a
normal fresh grant, ledger entry and KMS-encrypted delivery; no Clerk key, license
link, trial, use or account association is created. Customer polling privately
claims the same token after a lost response, validates its binding/expiry, writes
it to a narrow SSM SecureString, then starts/reconciles bootstrap. Request expiry
is enforced in code independently of TTL. The ten-minute delivery and eight-hour
bearer expiry are distinct. Account-table TTL is unchanged; expired tokens are
never reactivated, and earlier unexpired grants retain their original expiry.

If 24-hour setup access expires, confirm no workflow execution is active and start
the existing AWS workflow with this non-secret input using customer AWS authority:

```json
{
  "env": [
    {
      "Name": "MAR_CFN_REQUEST_ID",
      "Value": "setup-link-renewal",
      "Type": "PLAINTEXT"
    }
  ]
}
```

Interface 3 records the exact running renewal execution before renewing setup
authority in its short prepare task, even without identity
or cache. Reopen ContinueSetup after that task runs, including if the execution
subsequently pauses for download renewal. This does not change the original setup
token, administrator, release or App state. Interfaces 1/2 require their original
successful-bootstrap/cache renewal prerequisites. Keep their pinned artifacts.

For interfaces 1/2, setup-link renewal requires a completed bootstrap and its
verified customer cache. Keep the starter stack, confirm its status is
`CREATE_COMPLETE` or `UPDATE_COMPLETE`, and confirm no installation workflow
execution is running; a retained cache alone does not prove the setup stack
succeeded. Start the input above on **MultiAgentReviewerInstaller** (or
**MarBrowserInstaller** for an earlier installation), then reopen ContinueSetup
after it succeeds. Do not start a cache-based renewal while initial bootstrap is
running or before it completes. If bootstrap or its CloudFormation callback
failed, even after caching, inspect the workflow/build logs and correct the
original failure. If the setup stack is `ROLLBACK_COMPLETE`, delete only that
rolled-back setup stack (`MultiAgentReviewerSetup`, or `MarBrowserSetup` for an
older release), then open the saved installation in MAR and choose **Retry
installation** for fresh download authorization using the original release and
administrator. Keep a successful setup stack and the separate application/storage
stacks. AWS permits only deletion of a `ROLLBACK_COMPLETE` stack; see its
[stack status reference](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/view-stack-events.html#cfn-console-view-stack-data-resources-status-codes).

For initial control-stack provisioning failure with `ROLLBACK_COMPLETE`, inspect
the failure and obtain explicit authorization before deleting only that rolled-back
setup stack. Never automatically delete the separate application/storage stacks.
A retained CREATE_COMPLETE control stack should be resumed, not recreated. Explicit
abandonment is a manual customer AWS procedure: stop and confirm termination of
all executions/builds, inventory retained resources and application/data ownership,
then separately authorize removal of named `MultiAgentReviewerInstaller` workflow,
CodeBuild project, retained control Lambdas/roles/URL, control cache bucket/objects
and `/multi-agent-reviewer/setup/*` records. Deleting the stack alone retains these
controls and can block recreation with fixed names. No progress endpoint has a
cleanup/delete action. The failed prelaunch old-release installation can use
support-guided cleanup and a new installation on the fixed release; no permanent
migration/rebind mechanism is added.

Once GitHub is configured, sign in as the approved owner to confirm/retry
completion. Do not create another App to bypass an unknown conversion outcome.
A conversion attempt remains bound to one manifest code for recovery.

## Preparing a deployment candidate

Do not publish or call a fresh installation qualified from local tests alone.

- Run the existing release packaging with candidate digest-pinned images; it
  now includes the derived bootstrap template in `release.json`.
- Prepare private material with `go run ./cmd/package-browser-release --release
<packaged-release.json> --out <new-directory-under-.agent-layer/tmp>`.
  The command uses the operator's registry keychain but packages no credentials.
  It produces the worker, OCI-image bundle and checksums; it uploads nothing.
- Generate the non-secret starter with `node scripts/browser-starter.mjs
<new-starter.json-under-.agent-layer/tmp>`.
- Deploy `infrastructure/installation-distribution.yaml` in the website account
  with the existing Amplify compute role. Keep its manifest unqualified initially.
  Only `bootstrap/*/starter.json` is publicly readable. Runtime object versions
  under `releases/<version>/` remain private.
- After authorized upload and object-access/checksum validation, supply a release
  manifest with version/release_id/template_url, `installer_interface: 4`, distribution-qualified flag and
  worker/bundle key, immutable S3 version, SHA-256 and byte count. Set Amplify's
  non-secret `MAR_INSTALLATION_BUCKET` and `MAR_INSTALLATION_RELEASE_PARAMETER`.
  A missing/unqualified manifest leaves the real handoff unavailable.
  Copy the interface marker from the packaged `manifest.json`; read back the
  deployed SSM release and verify that a new installation response reports
  `installer_interface: 4` before calling the new handoff deployed. Existing
  saved releases must keep their original interface marker or lack of one.
- Deploy the local candidate to the existing development installation before
  ship-pr, preserving endpoint/storage/workflow identities and all credentials.
- In a disposable AWS account/region, capture actual AWS approval and Outputs,
  new App creation and owner sign-in, URL preservation, insufficient quota,
  denied permissions, retries, interrupted/lost browser sessions and setup
  completion. Verify existing installation behavior separately.

The bootstrap qualification above covers native image import and fresh endpoint
creation. Full completion, guarded updates and the remaining hosted Clerk/AWS
flows still require their own live qualification. Do not weaken required CI/release gates
or apply the human-only `bypass-cli-upgrade` label.

AWS references for the control path: [optimized CodeBuild workflow integration](https://docs.aws.amazon.com/step-functions/latest/dg/connect-codebuild.html),
[Standard execution idempotency](https://docs.aws.amazon.com/step-functions/latest/apireference/API_StartExecution.html),
[CodeBuild managed image source](https://github.com/aws/aws-codebuild-docker-images/blob/master/ubuntu/standard/7.0/Dockerfile).

The AWS handoff follows the [documented quick-create URL and parameter rules](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-create-stacks-quick-create-links.html).

### Guarded recreation after rollback

A new interface-3 CloudFormation Create may replace only unused starter controls
for the same installation/release/numeric administrator and unchanged stored
worker/bundle pins. It must prove the exact prior execution absent, no identity,
cache, build/selection/checkpoint evidence, and no `MultiAgentReviewer` or
`MarAssets` stack. Access/service/Describe errors are not absence. This refreshes
only starter `control`, `attempt`, `progress`, `workflow`, and the initial temporary
download marker; it does not infer a fresh grant expiry. The vendor still enforces
the new token's actual eight-hour deadline. Stack Update cannot change approval.

If any work or uncertain state remains, do not repeat deletion/recreation or
remove `/multi-agent-reviewer/setup/*`. Ask MAR support to inspect the exact ARN
in `/multi-agent-reviewer/setup/control.execution`, those two application stacks,
and these exact setup keys: `control`, `attempt`, `progress`, `workflow`,
`download-authorization`, `identity`, `cache`, `execution`, `build`, `selection`,
`bootstrap-outcome`, `github-connected`, `complete`, `setup-renewal-execution`.
Preserve App credentials/configuration, cache and data. Resume existing controls
where available; support determines a recovery from that inventory. Automatic
replacement never adopts an existing application or erases prior work.

## Automatic status and one installation per AWS account (interface 4)

Approved 2026-10-18; implemented locally, not deployed or live-qualified. New
interface-4 releases add a required `ExpectedAWSAccount` parameter to the seven
existing prefilled values. The website requires the selected 12-digit account
for either console or SSO sign-in. A CloudFormation Rule compares it with the
actual account before resource creation; the worker independently uses this
expected account. The form and public documentation must state **one MAR
installation per AWS account across all regions**. One MAR website account can
manage installations in multiple separate AWS accounts.

Website destination admission is atomic within the signed-in MAR account. It
returns an existing saved installation with Continue and explicit repair links,
without minting another grant, including concurrent requests and different
regions. An entered account number does not reserve another customer's AWS
account globally. In AWS, the installer role has the account-global name
`MultiAgentReviewerInstallation`; CloudFormation cannot create a second new
installation in another region or under another MAR account. The named role
requires acknowledging `CAPABILITY_NAMED_IAM`. Retain the successful setup and
its role when repairing. A saved declaration is not proof that AWS resources
exist. Existing interface-1/2/3 installations keep their pinned contracts and
need a separately qualified migration before gaining the new guard/reporting;
changing their release pointer or replacing retained roles is not a migration.
The new private starter also queries actual MAR stacks across all enabled AWS
regions before writing controls, with bounded parallel read-only requests. An
older installation in another region blocks new setup with its stack/region and
Continue/repair guidance; failed or incomplete inspection fails explicitly.

Each interface-4 download authorization atomically provisions a separate hashed
status-only credential, derived with a domain-separated SHA-256 calculation.
The derived value cannot download artifacts, look up profiles, renew downloads,
link accounts, check licensing or start a trial. Download expiry does not expire
status authority; owner-approved download renewals provision the same narrow
purpose for the new grant. The launch grant alone also stores a separately labeled
renewal-proof verifier, which only lets that installation's starter-derived proof
request an owner-approved renewal. No secret is returned by account progress APIs.

A private customer-owned Lambda is scheduled once a minute. During automatic AWS
work (`starting`, `verifying_administrator`, `downloading`, `installing`,
`connecting_github`, `completing`) it takes up to six samples ten seconds apart
within a bounded invocation, as it does for `connect_github` until that report
carries the private setup link (for at most ten minutes after the phase was
reported, after which it falls back to the heartbeat) and before setup records exist; phases that
wait on the user or on recovery report once per run, which keeps the heartbeat
inside the three-minute freshness rule. A report MAR declines as superseded
keeps the run sampling the newest state.
Failed runs are not retried asynchronously (`MaximumRetryAttempts: 0`); the next
scheduled run retries instead, without reserved concurrency. It reads canonical SSM progress
and sends only installation/release identity, an allowlisted stage, the SSM
parameter version and the observation timestamp to fixed
`POST /api/installation-downloads/status`. It sends no AWS account number,
customer URL, AWS/provider credential, arbitrary error/log, repository or review
data. This is installation reporting, not periodic review telemetry. Receipts
are conditional and ordered: older versions cannot overwrite newer progress;
conflicting content at the same version fails; exact retries refresh the
server-receipt time as a heartbeat. The reporting capability is distinct from
Clerk licensing-key scopes. Signed-in installation owners read safe progress
through `GET /api/account/installations/{id}/progress`.

Reporting failures produce actionable logs and retry at the next sample or scheduled run,
independently of deployment. The reporter records only accepted deliveries
privately, never moving that receipt backward. A report MAR declines because it
already holds a newer sequence (for example, from an overlapping invocation) is
superseded: nothing is recorded and the next sample reports the newest canonical
state. The schedule is disabled only after this exact completion sequence was
accepted and is still the newest canonical progress.
Unknown, unavailable and stale progress never proves completion or failure.
When bootstrap verifies the dashboard, the worker seals its URL for the launching
browser (`internal/browserinstall/handoff.go`, `website/lib/setup-handoff.ts`):
HKDF-SHA256 of the browser-generated setup token derives an AES-256-GCM key, and
the associated data binds purpose, installation and release. The reporter forwards
only that opaque envelope with its next report. The guided install page keeps the
setup token in that tab's session storage, decrypts a fresh `github_setup` report,
checks installation, release, expiry and an `https` Lambda URL in the selected
region, then enables **Continue** to open `/setup?token=`. It stays on the status
page until the user chooses Continue; background updates never navigate. Report age and
sealed expiry use MAR's `server_time` plus the larger of monotonic and wall-clock
elapsed time, never absolute device time, so OS sleep fails closed until a fresh
response.
An authentic
link past its sealed deadline is reported as expired; any other failed check
shows the Outputs → ContinueSetup fallback instead.
The guided installation polls every five seconds while setup is active (other
account views every fifteen), pauses while the tab is hidden and checks again
when it is shown again. Once a completed step (AWS ready or GitHub connected) has
a verified continuation link, automatic checks stop, including on tab return;
manual refresh remains available. Connecting GitHub is still in progress, so it
keeps checking. Automatic checks resume if a pause ends, for example when this
tab no longer holds its launch state. Continue revalidates an aged link on demand
before opening it; it never navigates later on that request by itself. Refresh controls
keep their text and appearance during checks; only the checked timestamp updates
when a response arrives. The page points to Outputs → ContinueSetup
for authoritative detailed progress and recovery. `aws_complete` confirms AWS
infrastructure completion only; provider configuration, stage-agent choices and
MAR account connection remain separate steps. Releases without the reporter
explicitly direct users to AWS rather than fabricating live progress.

The guided status page labels its time bars as estimates, measured from the
2026-10-20 installation's canonical progress history: `starting` took 5.27 s
(budget from 6 s) and the website `installing` stage, from the administrator check
to `connect_github`, took 159.52 s (160 s). Before AWS reports, the stack-creation
time is unknown, so the page shows only a waiting label with no estimate. A phase
budget is 1.5 times its measured duration;
the bar reaches 75% after 75% of the measured duration, then slows and holds below
100% until AWS confirms the next phase. Overruns say they are taking longer than
estimated. Human-controlled GitHub steps have no fabricated time estimate. The
final infrastructure step has a live activity indicator until a completed-run
sample is available. If the guided tab verified the private setup page, AWS
completion offers **Open your MAR →** to that dashboard's origin (never the setup
token); otherwise it points to the setup stack's ContinueSetup output.

The installation route uses a dedicated header and footer matching the private
AWS pages, with location labels **MAR website** and **Your AWS account**. The
Continue action shows **Opening AWS…** and rejects duplicate clicks while the
AWS page loads; if that navigation is stopped or never commits, Continue becomes
available again after 15 seconds. The installation footer keeps the Privacy
Policy and Terms of Service links. Cold-start time is part of opening the customer's Lambda URL;
this visible feedback does not eliminate that latency.

The website status page and the private AWS pages (setup, GitHub App and
dashboard sign-in/Finish setup) share one wizard layout with three overall
steps: Prepare AWS, Connect GitHub and Finish setup. Steps are marked complete
only from reported state; old or unavailable status marks the rest unconfirmed.
Each completed step (AWS ready, GitHub verified) keeps its own step number and
highlight until the user chooses **Continue →**; the next step stays upcoming.
Nothing navigates without that explicit action.

On the private setup page, a personal App is fixed to the approved administrator;
only an organization name is entered and looked up. The initial form omits status
notices and refresh controls until setup work or recovery makes them useful. A
fixed form-feedback slot shows lookup errors; lookup updates the step text and
confirmation card in place, holding the entered account (disabled) until it is
confirmed or **Choose a different account** releases it. **Install GitHub App →**
posts the verified App manifest directly to GitHub in the same tab. GitHub
returns to this AWS installation after App creation and repository approval.
There is no intermediate MAR App-creation page.
The suggested App name is `MAR {GitHub owner}`, truncated to GitHub’s 34-character
limit. Users can edit it on GitHub; availability is checked there. MAR records
the returned App ID and slug, independently of the suggestion. Random onboarding
state stays internal and is not included in the suggested name.
After GitHub creates the App, its callback returns to AWS to secure and verify
credentials, then automatically continues to GitHub repository approval once the
saved App is ready. The intermediate AWS screen shows a loader, current work,
action and next step, approximate waiting guidance, and a stable refresh control.
It checks every five seconds without reloading the page. A transient AWS or
gateway failure keeps that view and keeps checking. Any other outcome (stopped
work, a failed App, App creation, or a request that was cleaned up, expired or
replaced) returns the same tab to `/setup`, which reports canonical progress and
offers Resume instead of implying progress; saved App credentials are retained.
The repository callback always returns to `/setup?github=returned`, without
reading the onboarding request: this display hint grants nothing, shows access
verification while the worker runs, and never substitutes for canonical GitHub
confirmation. Because a request for approval or a reopened link also returns
there, that view keeps a direct link back to repository selection on GitHub. Refreshing or resuming saved setup never offers App creation again
after conversion starts or once management sign-in credentials exist. Those
credentials are the last state read before creation can be offered; Connect
stores them before it cleans up the attempt and never removes them, so a page
read during cleanup shows the connection finishing. The authorized `/setup`
page resumes a saved App from an expired request; an expired request without
one (including one whose App creation started but was still unsaved an hour
after expiry, when no callback can still save it), or a
request whose owner or administrator differs from the approved installation,
needs attention and stops automatic checks, even while the workflow runs; manual
refresh remains. A creation callback whose request expired or was
removed cannot save GitHub's one-time credentials: it says so, links to the
installation status, and asks the user to keep or delete the unsaved App rather
than create another. An existing ready App links
directly to repository approval. CLI onboarding links retain their explicit
confirmation pages and installer guidance. A Resume from a
stale page while the
workflow runs shows the running setup instead of starting work. After GitHub
connects, **Continue →** opens the dashboard sign-in. **Finish setup** there starts
the final workflow and returns to the setup page, which follows it (for any
browser, without setup authorization) and shows **Open your MAR →** when AWS
reports completion. The final update replaces the bootstrap function with the
full dashboard before the installer reports completion; the full function keeps
serving `/setup` read-only (no setup forms or POSTs) from least-privilege reads
of the setup progress records and installer workflow status, so the same page
keeps following the work and then confirms completion. Installations without
browser setup records still redirect `/setup` to the dashboard. A refresh that
returns anything other than an installation page is reported as unconfirmed.
A failed automatic check, including a transient 503 installation page, keeps the
current view and focus, reports the failed check and keeps polling; the 503 page
itself keeps refreshing without JavaScript. A definitive answer on an automatic
check (such as a 409 or 410) replaces the view without moving focus. Step changes are announced through
a polite live region outside the replaced content and update the page title;
routine checks are not announced and never move focus. Longer-wait guidance is
announced once when it appears. Refresh during an
in-flight check reloads the page. A form submitted during a check cancels that
check and is sent once; the latest submission wins. Automatic refresh never
reloads over the owner form; that view asks the user to reload to check progress. Steps follow reported phases only: before the
dashboard exists the page stays on Prepare AWS, and unknown phases confirm no
step. Installer progress records the Step Functions execution that wrote it,
and a stop is recorded while that execution is still shutting down. A stop is
shown as needing attention until AWS reports it finished; only a different
running execution (a retry, or Finish setup after GitHub) is shown as running
work. A completion that a later workflow left needing attention stays on Finish
setup. Without JavaScript, active pages refresh
automatically.

If the final workflow fails after Finish setup was confirmed for the release,
the page stays on Finish setup (AWS and GitHub complete) and never offers
**Resume GitHub setup**, which cannot start that work. The bootstrap function
links to the dashboard, where the owner-only, CSRF-protected Finish setup retries
it; the read-only full function instead points to the setup stack, workflow and
build logs. Opening a setup link after completion redirects to `/setup` without
the token, without redeeming or validating it. The unsigned bootstrap dashboard
shows Connect GitHub as complete only once the GitHub App installation is
verified.
Request logs correlate setup responses, workflow starts/reuse and HTTP outcomes
with the AWS request IDs shown as support references. They exclude query strings,
setup cookies, OAuth codes and private onboarding links.
