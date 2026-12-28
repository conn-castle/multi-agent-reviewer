# Browser installation implementation

The browser installer uses the current installer flow (`installer_interface: 5`) with customer-owned AWS controls, protected setup progress and automatic account linking. Local UI and handler qualification does not establish a deployed or authenticated AWS/GitHub end-to-end result; deployment and live qualification are separate gates.

## User journey

1. **Create an installation** in the signed-in MAR account frame. This form is
   outside the three installation milestones. Confirm use, GitHub administrator,
   destination AWS account, region and console/SSO sign-in mode. No setup is saved
   until **Open AWS** on the following guide.
2. **Prepare AWS:** review the instructions, open AWS in a separate tab, sign in,
   approve Quick create stack and return to MAR when the setup stack reports
   `CREATE_COMPLETE`. The original MAR tab displays reported progress. It stays
   at the completed Prepare AWS step until the user chooses Continue.
3. Continue uses the verified encrypted handoff to enter the customer-hosted
   `/setup?token=…`. First entry redeems the private cookie and redirects to
   `/setup/welcome`, identifying the self-hosted MAR and selected account/region.
   Continue opens `/setup` for GitHub setup. Resuming a selected, paused or failed
   setup goes directly to its progress rather than repeating the welcome page.
4. **Connect GitHub:** choose the personal account or organization, then open
   GitHub App creation directly in the same tab. Credentials return to customer
   AWS. After choosing repositories on GitHub, return to setup and choose
   **Verify repository access**. Once AWS confirms the connection, choose Continue.
5. **Finish setup:** sign in to the customer dashboard through the GitHub App as
   the AWS-approved numeric administrator, if this browser has no management
   session, then confirm Finish setup. Private installation identity remains
   visible through this boundary without granting dashboard operations to the
   setup cookie. AWS creates the remaining review resources.
6. The trusted installer automatically links the original MAR account using the
   authorization described below. It reports complete only after the account
   connection is confirmed. The completed page offers **Continue to your
   workspace**; it does not call entering this workspace opening another MAR.

Installation ends at this completed page. Entering the workspace is a deliberate installer-to-application transition, although both are already hosted in the customer’s AWS account. Once setup completes, the installer automatically removes the broad `CustomerInstallation` inline policy from the `MultiAgentReviewerInstallation` role (`iam:DeleteRolePolicy` in `internal/browserinstall/run.go`).

Current application behavior, outside installation: in that same AWS-hosted workspace, connect the providers marked Required for
the selected agents. The original MAR account already shows Connected.
Agent customization is optional; after required sign-ins, open a pull request
in an authorized repository for the first review. Connection checks alone do
not start a review or prove remaining provider usage.

Website resume, explicit account reconnection, optional agent settings, abandoned
setup cleanup and failure recovery are alternate routes, not additional required
steps after workspace entry. The screenshot gallery groups them accordingly.

The setup form uses friendly parameter labels, grouped prefilled details and
explanations for each verification or temporary authorization value. Download
authorization expires eight hours after issuance. Open
**ContinueSetup → Renew download access** if it expires, approve the existing
installation and pinned release with normal MAR sign-in, and return to progress.
The customer backend privately claims and persists the fresh eight-hour grant;
no bearer travels through the browser. The original expired grant stays invalid.
Setup authority lasts 24 hours from control creation. Only an AWS-authorized
workflow renewal can extend it; download renewal does not. Expiration retains
AWS resources and completed configuration.

Only the current installer interface is supported. Every saved setup records its
approved release, administrator, destination and start date when it is created.
Retries retain those bindings. If the saved setup is unreadable or unsupported,
preserve its AWS resources and release pins for operator review.
See [ECR Public distribution](ecr-public-distribution.md) for publication blockers,
transfer evidence, protected inventory and the required pre-cutover procedure.

For AWS sign-in, the installation form supports the standard AWS console or
IAM Identity Center (SSO). SSO asks for the AWS-hosted access portal URL and the
12-digit target account ID. Instead of wrapping the CloudFormation Quick-Create
destination inside the IAM Identity Center portal shortcut, Step 1 in the guide
links directly to `<portal>#/console?account_id=<id>` (account selection only,
with no `destination` parameter), while **Open AWS** always opens the direct
CloudFormation Quick-Create URL (`https://<region>.console.aws.amazon.com/cloudformation/home?region=<region>#/stacks/create/review?...`).
AWS handles authentication and role selection; MAR does not specify a role. The
portal URL remains browser-only (`sessionStorage` in that tab so the Step 1 link
survives reloads). The selected account ID and region are saved with the
installation so its owner can identify it later; this grants no vendor AWS
access.

MAR puts installation parameters, including the temporary `param_DownloadToken`
and `param_SetupToken` bearers, only in URL `#/` fragments of the direct
CloudFormation Quick-Create link opened by **Open AWS**. MAR’s Step 1 portal
link omits `destination`, `param_DownloadToken`, and `param_SetupToken`
entirely, so the portal shortcut never places those tokens in
`signin.aws.amazon.com/federation` query strings (`Destination=` or
triple-encoded `Issuer=`) and MAR adds zero bytes to
`signin.aws.amazon.com/federation` HTTP request heads (empirically verified
live to enforce a ~16 KB total request-head limit returning empty-body
`HTTP 400` for multi-account users with large `aws.amazon.com` cookie jars). If
**Open AWS** is opened without an active AWS console session, signed-out
CloudFormation redirects still move the fragment into a `hashArgs` query
parameter on AWS sign-in—which server, proxy, and browser history records may
retain, and whether AWS later forwards those values during downstream sign-in
or external identity-provider redirects is unverified—so SSO users should sign
in via the Step 1 portal link first before clicking **Open AWS**, and always
keep installation links private. See [bearer scope](#distribution-interface-and-data).

Portal validation accepts commercial AWS `*.awsapps.com/start` and regional
IAM Identity Center portal formats. It requires HTTPS, rejects credentials,
nonstandard ports, unrelated hosts and unexpected paths, and normalizes the
portal base while dropping pasted query/fragment navigation. The Step 1 link
supplies only the explicitly entered `account_id`. Custom company redirect
domains must use their underlying AWS-hosted portal URL. Validation happens
before installation reservation/download authorization. Browser tests verify
the Step 1 portal link, direct CloudFormation **Open AWS** handoff, and reload
persistence while intercepting external AWS requests; live SSO sign-in and
role selection still require qualification with real AWS sign-in.

Commercial licensing, trials, and Stripe billing are managed separately in your
MAR account at [multiagentreviewer.com/account](https://multiagentreviewer.com/account)
(see the [Terms of Service](https://multiagentreviewer.com/terms) and
[Privacy Policy](https://multiagentreviewer.com/privacy)). The setup wizard
does not prompt for payment details or consume trial time.

The installation list identifies the installed GitHub personal account or
organization separately from the setup administrator. After AWS reports its
[display details](licensing-api.md#installation-display-metadata), **Manage** opens
the dashboard directly. Older installations need the updated AWS application
and a MAR account reconnection to report these details.

If the dashboard address is missing or no longer works, choose **Can’t open
dashboard?** in Installations. Follow the **Homepage URL** of your private MAR
GitHub App in GitHub Settings or use a saved bookmark. If **Open update** is
available, you can also choose it, sign in with GitHub, and select **More
options → Open review dashboard**. In the dashboard, sign in with GitHub,
reconnect your MAR account if prompted, then reload MAR. As a last resort,
open CloudFormation in the original AWS account and Region and follow
`MultiAgentReviewer` → **Outputs** → `ManagementUrl`.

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
reject changes on retry. Existing successful starters renew their link
through the AWS workflow using the approved environment instead.

The initial qualified release metadata is saved with new installation reservations,
so publishing a newer release cannot silently change a retry's images or checksums.
The current distribution readiness gate still applies: pausing or disabling
distribution prevents new grants for both new installations and retries.

## Distribution interface and data

Private runtime distribution was approved on 2026-10-16. Reuse Clerk; introduce
no separate identity service or lasting vendor download credential in customer AWS.

| Operation                                  | Request                                                                                                                                                         | Response and authority                                                                                                                                        |
| ------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `POST /api/account/install/administrator`  | Signed-in same-origin request, `{login}`                                                                                                                        | Public numeric GitHub user ID and login; not stored or logged as an account association                                                                       |
| `POST /api/account/install`                | Signed-in same-origin request, `{use, confirmed: true, admin_id, aws_account_id, region}`                                                                       | Installation ID, qualified release identity, public non-secret starter-template URL, worker/release-metadata checksums and eight-hour limited download bearer |
| `GET /api/installation-downloads/worker`   | Temporary bearer in Authorization header                                                                                                                        | Five-minute private S3 download URL, checksum and size                                                                                                        |
| `GET /api/installation-downloads/release`  | Same limited bearer                                                                                                                                             | Pinned original release.json download URL, checksum and size                                                                                                  |
| `POST /api/installation-downloads/profile` | Unexpired download bearer; original admin ID or public organization login. Initial preflight also supplies `connection_hash` and signed `aws_identity` headers. | Verified public profile and grant binding/expiry; optional private proof registration as described below.                                                     |
| `POST /api/installation-downloads/connect` | Private AWS-generated setup secret and bound signed AWS identity; installation/release/private attempt IDs.                                                     | Initial-only approval for the canonical original MAR account; no credential returned.                                                                         |
| `POST /api/installation-downloads/renewal` | Public request UUID, installation/release, private claim digest and the Create's renewal proof (`installer_interface: 5`); later private claim secret | Ten-minute pending request or privately delivered fresh grant; repeated claims return the same token until request expiry |
| `GET/POST /api/account/download-renewal`   | Normal MAR session; same-origin explicit owner approval with request/installation revisions                                                                     | Safe preview/status only; atomically saves one encrypted grant delivery and download ledger entry                                                             |

The durable download ledger contains **MAR account, release, request time**.
The expiring authorization stores only a hash of the bearer and immutable
release metadata; display selections are stored only on the canonical installation
record, not duplicated into the download grant or ledger. The installation launch
accepts the public administrator ID plus selected AWS account ID and region for
that display record; it never accepts AWS credentials, organization rosters,
repository/PR/review data or provider credentials. The profile endpoint accepts an
administrator ID or one public organization login transiently, plus the bounded signed STS request for initial proof registration; calling that endpoint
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

## Automatic original-account connection

The short AWS preflight creates a write-once SecureString at
`/multi-agent-reviewer/license/setup-link/{installation-id}`. The secret is never
in a CloudFormation parameter, environment variable, public progress record or
browser response. Its SHA-256 hash is registered through the profile endpoint
using `connection_hash` plus `aws_identity` (the exact signed HTTP headers).

Registration requires an unexpired launch bearer, the original numeric GitHub
administrator and a signed regional AWS STS `GetCallerIdentity` request. Its
signed `x-mar-installation` header binds installation ID, release and secret hash.
MAR relays only that fixed HTTPS STS action, checks freshness, rejects redirects
and verifies the selected AWS account plus the exact installer control/build role.
These roles trust only Lambda or CodeBuild, respectively; a leaked download URL
or a read-only AWS identity cannot register an attacker-owned secret. AWS owns
signature verification ([STS](https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html),
[SigV4 signed headers](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html)).
The server accepts no caller URL or secret access key. Signed identity headers
are transient and never logged or stored. The profile limit applies before STS.

Only `MultiAgentReviewerInstallerControl` and the existing
`MultiAgentReviewerInstallation` build role may register a proof. Public progress
cannot read the private secret. The management function can read private license
storage, as it must for the installation key. Registration is immutable under the
installation lease and tied to its canonical original account, owner and release.
A changed proof fails visibly. Namespacing permits a fresh setup in the same AWS
account after the old setup and resources are removed.

After AWS resource creation, the trusted worker creates and privately persists a
normal licensing attempt. `POST /api/installation-downloads/connect` accepts
`{installation_id, release_id, link_id, aws_identity}` with the private secret as bearer. The signed STS header binds installation, release, link ID and secret hash; the same account/installer-role verification is required again. It
approves only an initial unlinked/pending declaration without a previous key.
Disconnected, reconnecting, removed, connected or differently bound declarations
are refused under the same lease as approval. The server supplies the AWS account
label. An expired/failed initial attempt may be replaced; a live one cannot.

The worker reuses Claim → persist key in private SSM → authenticate License →
promote connection metadata. Saved-key and response-loss recovery never create a
second delivery; busy/rate-limited attempts have bounded retries. The scoped proof
does not expire with downloads and cannot reconnect after disconnection. Linking
starts no trial, review, purchase or billing change. The worker reports the
`linking_account` phase within Finish setup, then complete only after the saved
connection is confirmed. A linking failure retains AWS resources and GitHub
configuration; the existing final workflow can be retried. Explicit `/license`
approval remains a recovery/reconnection operation.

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

The verified worker and original manifest are cached in a private retained control
bucket (`InstallerCache`, whose objects expire automatically after 30 days via
`ExpireInstallerCache`) before endpoint deployment. Cache resume works before
application Outputs exist. Cache does not bypass first administrator
verification. Later phases use customer caches and customer ECR and do not
require vendor downloads or public ECR authorization. Bootstrap alone
authenticates with customer AWS credentials against ECR Public in us-east-1 and
directly copies all six images into regional customer ECR and stores its four
Lambda packages in the artifacts bucket. There is no archive
or OCI staging transport. Application/data resources, App conversion checkpoints
and settings remain separate and retained.

The endpoint-only application template is derived from the canonical full
template. It retains the same function, URL, role, log, auth-table and Outputs
resource identities. Completion adds review infrastructure to that same stack.
The installer keeps existing change-set safety checks. Its narrowly separated
bootstrap transition verifies the exact release and deployed resource inventory
immediately before executing completion. Setup refuses to replace a complete
installation from another release; existing installations use the independent
[browser update lifecycle](browser-upgrades.md), which drains active work and
verifies backups before applying guarded changes. Fresh installations require
10 available unreserved Lambda slots. Status work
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

For a retained setup stack, use **ContinueSetup** to inspect safe progress and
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

The short workflow prepare task records the exact running renewal execution
before renewing setup authority, even before bootstrap creates identity or cache.
Reopen ContinueSetup after that task runs, including if the execution pauses for
download renewal. The setup token, administrator, release and GitHub App remain fixed.
Only this AWS-authorized workflow operation extends the 24-hour setup authority.

For initial control-stack provisioning failure with `ROLLBACK_COMPLETE`, inspect
the failure and obtain explicit authorization before deleting only that rolled-back
setup stack. Never automatically delete the separate application/storage stacks.
A retained `CREATE_COMPLETE` control stack should be resumed, not recreated.
For explicit abandonment or setup cleanup, use **Clean up setup** in
`/account#installations` to remove the MAR entry, or run
`node scripts/uninstall.mjs --execute --cleanup-setup-only --region <aws-region>`
to stop active setup executions/builds and delete `MultiAgentReviewerSetup` and
its retained setup resources (`MultiAgentReviewerInstaller` workflow and CodeBuild
project, control Lambdas/roles/URL, `InstallerCache` bucket, and
`MultiAgentReviewerInstallationStatus` rule) while preserving `/multi-agent-reviewer/setup/*`
and `/multi-agent-reviewer/license/*` SSM parameters if present. Deleting the
CloudFormation stack alone retains these controls and can block recreation with
fixed names. No progress endpoint has a cleanup/delete action. MAR does not
migrate installation state.

Once GitHub is configured, sign in as the approved owner to confirm/retry
completion. Do not create another App to bypass an unknown conversion outcome.
A conversion attempt remains bound to one manifest code for recovery.

## Preparing a deployment candidate

Do not publish or call a fresh installation qualified from local tests alone.

- Run the existing release packaging with candidate digest-pinned images; it
  now includes the derived bootstrap template in `release.json`.
- Prepare private material with `go run ./cmd/package-browser-release --release
  <packaged-release.json> --out <output-directory>`.
  It produces only the worker, original release.json (at most 2 MiB), and
  installer interface 5 manifest/checksums; it performs no registry access or image export.
- Publish the release files and add the release to the catalog as described in
  [public artifact transport](ecr-public-distribution.md#publishing-the-update-catalog).
- Verify that a new installation response reports the promoted version and
  `installer_interface: 5` before calling the new handoff deployed. Existing
  saved releases must retain their exact original records physically. Current
  installer actions support only `installer_interface: 5` and reject unsupported saved setup
  records. Ordinary account, licensing and connection management remain available
  for completed installations regardless of installer provenance; complete
  the operator inventory and individual migration/restart decisions before live
  cutover. Never silently repin them.
- Perform live qualification only after separate authorization in an explicitly
  inspected destination. Existing protected installations and review history must
  remain untouched by candidate qualification.
- In a separately authorized destination, capture actual AWS approval and Outputs,
  new App creation and owner sign-in, URL preservation, insufficient quota,
  denied permissions, retries, interrupted/lost browser sessions and setup
  completion. Verify existing installation behavior separately.

The bootstrap qualification above covers native image import and fresh endpoint
creation. Full completion, guarded updates and the remaining hosted Clerk/AWS
flows still require their own live qualification. Do not weaken required CI/release gates
or apply the human-only `bypass-cli-upgrade` label.

### Release selection for new installations

New installations pin the newest non-withdrawn entry in `MAR_UPGRADE_CATALOG`,
the same one returned by `/api/releases/latest`. The website signs S3 URLs for
the published worker and `release.json` using their catalog paths. If the catalog
is empty, invalid or fully withdrawn, or required settings are missing, new
installations, retries and renewals return HTTP 503 `installer_not_ready`.

Configure two parameters in `website/hosting.cfn.yml`.

- Set `ArtifactBucket` (`MAR_ARTIFACT_BUCKET`) to the publisher stack's
  `ArtifactBucketName` output. This grants the compute role read access to
  `releases/*/worker` and `releases/*/release.json`.
- Set `InstallationTemplateUrl` (`MAR_INSTALLATION_TEMPLATE_URL`) to
  `https://<bucket>.s3.<region>.amazonaws.com/bootstrap/<name>/starter.json`
  in the `infrastructure/installation-distribution.yaml` bucket.

The starter must match the release that new installations use. Before a promotion
or withdrawal changes that release, run
`node scripts/browser-starter.mjs starter.json` from its tag and compare the
result with the deployed file. If they differ, change the URL in the same website
build as the catalog. For a promotion,
upload the new starter under a new `bootstrap/<name>/` prefix. For a withdrawal,
switch back to the starter of the release that becomes newest. Keep every
uploaded starter.

A hosting stack update replaces `MAR_UPGRADE_CATALOG` in Amplify with the stack's
`UpgradeCatalog` parameter. CloudFormation limits that parameter to 4,096 bytes,
about five releases, so restore the catalog in Amplify after every update:

1. Save the live catalog with
   `curl -fsS https://multiagentreviewer.com/api/releases -o catalog.json`.
2. Update the stack. The running website keeps its catalog until the next build,
   so do not push to its branch or start a build yet.
3. Set `MAR_UPGRADE_CATALOG` in Amplify to the saved JSON, including any promotion
   or withdrawal.
4. Build the website, then check `/api/releases` and a new installation response.

When migrating, reuse the SSM manifest's template URL if unchanged. Keep
`InstallationBucket` (`MAR_INSTALLATION_BUCKET`) and its object versions for
saved installations with S3 VersionIds. Deploy the website and verify a fresh
installation before updating the distribution stack, which deletes the old
SSM parameter.

AWS references for the control path: [optimized CodeBuild workflow integration](https://docs.aws.amazon.com/step-functions/latest/dg/connect-codebuild.html),
[Standard execution idempotency](https://docs.aws.amazon.com/step-functions/latest/apireference/API_StartExecution.html),
[CodeBuild managed image source](https://github.com/aws/aws-codebuild-docker-images/blob/master/ubuntu/standard/7.0/Dockerfile).

The AWS handoff follows the [documented quick-create URL and parameter rules](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-create-stacks-quick-create-links.html).

### Guarded recreation after rollback

A new CloudFormation Create may replace only unused starter controls
for the same installation/release/numeric administrator and unchanged stored
worker/release-metadata pins. It must prove the exact prior execution absent, no identity,
cache, build/selection/checkpoint evidence, and no `MultiAgentReviewer` or
`MarAssets` stack. Access/service/Describe errors are not absence. This refreshes
only starter `control`, `attempt`, `progress`, `workflow`, and the initial temporary
download marker; it does not infer a fresh grant expiry. The vendor still enforces
the new token's actual eight-hour deadline. Stack Update cannot change approval.

If any work or uncertain state remains, do not repeat deletion/recreation or
remove `/multi-agent-reviewer/setup/*`. Follow the
[troubleshooting guide](https://multiagentreviewer.com/docs/troubleshooting) to
inspect the exact ARN in `/multi-agent-reviewer/setup/control.execution`, those
two application stacks, and these exact setup keys: `control`, `attempt`,
`progress`, `workflow`, `download-authorization`, `identity`, `cache`,
`execution`, `build`, `selection`, `bootstrap-outcome`, `github-connected`,
`complete`, `setup-renewal-execution`. Preserve App credentials/configuration,
cache and data, and resume existing controls where available; if abandoning an
unfinished setup, use **Clean up setup** in `/account#installations` and
`node scripts/uninstall.mjs --execute --cleanup-setup-only --region <aws-region>`
(or reach out via `/contact` if an unrecoverable state remains). Automatic
replacement never adopts an existing application or erases prior work.

## Automatic status and one installation per AWS account

New releases include a required `ExpectedAWSAccount` parameter alongside the
seven existing prefilled values. The website requires the selected 12-digit
account for either console or SSO sign-in. A CloudFormation Rule compares it
with the actual account before resource creation; the worker independently uses
this expected account. The form and public documentation state **one MAR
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
exist.
The private starter also queries actual MAR stacks across all enabled AWS
regions before writing controls, with bounded parallel read-only requests. An
MAR installation in another region blocks new setup with its stack/region and
Continue/repair guidance; failed or incomplete inspection fails explicitly.

Each download authorization atomically provisions a separate hashed status-only
credential, derived with a domain-separated SHA-256 calculation.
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
state. The schedule (`StatusSchedule` / `MultiAgentReviewerInstallationStatus`) is
disabled automatically after this exact completion sequence is accepted and is
still the newest canonical progress, or automatically after 48 hours of
incomplete/stale progress so an abandoned setup does not keep polling.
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
completion offers **Continue to your workspace →** to that dashboard's origin (never the setup token); otherwise it points to the setup stack's ContinueSetup output.

The website installation route stays inside the existing account frame and sidebar. Private AWS installation pages retain MAR branding, identify **Your AWS account**, and show the authorized account, region and administrator. The AWS-hosted welcome explains the hosting transition. The
Continue action shows **Opening AWS…** and rejects duplicate clicks while the
AWS page loads; if that navigation is stopped or never commits, Continue becomes
available again after 15 seconds. The existing website frame and private installation footer retain the Privacy Policy and Terms of Service links. Cold-start time is part of opening the customer's Lambda URL;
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
confirmed or **Choose a different account** releases it. After confirming, stay
on the setup page until **Create GitHub App →** appears. It sends the prepared
App configuration to GitHub in the same tab for approval. GitHub returns to
this AWS installation after App creation and again after repository approval.
The Connect GitHub milestone says **Action required** when the next approval or
verification needs a click. If a newly available action is offscreen, the page
brings it into view without moving keyboard focus to the button.
The installer saves each approval checkpoint and its AWS run ends successfully.
The browser setup authorization still expires after 24 hours. If GitHub already
created the App, reopen its return page before attempting App creation again.
The suggested App name is `MAR {GitHub owner}`, truncated to GitHub’s 34-character
limit. Users can edit it on GitHub; availability is checked there. MAR records
the returned App ID and slug, independently of the suggestion. Random onboarding
state stays internal and is not included in the suggested name.
After GitHub creates the App, its callback saves the credentials in AWS. The
authorized setup page starts an AWS run to verify the saved App. With JavaScript
disabled, **Continue GitHub setup** starts the same run. Once the saved App is
ready, **Choose repositories on GitHub →** opens repository selection directly.
The separate **Add an App icon (optional)** link offers the recommended MAR
icon download and the exact App settings link; settings open in another tab so
the installation page stays available. The page explains uploading the logo,
preserving the full image when cropping, and setting a white badge background.
Continue and Skip both go directly to GitHub repository approval in the same
installation tab. MAR does not verify or require an upload. Automatic checks
stop on the icon page until the user continues. The icon page at
`/setup/icon` uses the browser's setup authorization and the approved
owner and administrator bindings, so it also resumes a saved App after its
onboarding request expires. Other states redirect to `/setup`; a failed or
definitive answer (such as 409, 410 or 503) is shown at `/setup/icon` with its
status. After a return from GitHub, the direct link back to repository
selection stays as is.
While AWS saves credentials, the intermediate screen shows a loader, current work,
action and next step, approximate waiting guidance, and a stable refresh control.
It checks every five seconds without reloading the page. A transient AWS or
gateway failure keeps that view and keeps checking. Any other outcome (stopped
work, a failed App, App creation, or a request that was cleaned up, expired or
replaced) returns the same tab to `/setup`, which reports canonical progress and
shows the next action for that state. Saved App credentials are retained.
The repository callback always returns to `/setup?github=returned`. Choose
**Verify repository access** to start the AWS check. A request for organization
approval or a reopened link also returns there, so the page keeps a link back
to repository selection. AWS checks GitHub for the approved owner’s installation
and repository permissions before marking GitHub connected. If approval is
still pending, the run ends and the setup page lets the user verify again later.
Refreshing or resuming saved setup never offers App creation again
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
directly to repository approval. Previously saved onboarding links retain their explicit
confirmation pages and direct users to browser setup diagnostics. A Resume from a
stale page while the
workflow runs shows the running setup instead of starting work. After GitHub
connects, **Continue →** opens the dashboard sign-in. **Finish setup** there starts
the final workflow and returns to the setup page, which follows it (for any
browser, without setup authorization) and shows **Continue to your workspace →** when AWS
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
Request logs correlate setup responses, workflow starts and HTTP outcomes
with the Function URL request IDs (`http_request_id`) shown as Support
references. The `browser_setup_workflow_started` record sets `reused` to `true`
or `false` and includes the observed `workflow_status` for a reused execution.
Request logs exclude query strings, setup cookies, OAuth codes and private
onboarding links.

## Abandoned setups and guided cleanup

Reviewing the instructions creates no saved setup. Choosing Open AWS saves the
selected AWS account, region, GitHub administrator, declaration, release and date.
The account list shows each setup’s last reported stage and offers Continue setup
and Clean up setup. A setup without a report is still waiting for status
from AWS.

Cleanup shows account-specific manual instructions for stopping installation
work, deleting its stacks and reviewing retained resources. It does not delete
AWS resources. The owner explicitly acknowledges that responsibility before
removing the saved MAR entry. The same guide remains available at its URL after
removal, including on reload. Older setups without saved AWS destination metadata can select their AWS region to
find their resources without claiming MAR knows their AWS destination.

Removal (`POST /api/account/installations/remove`) is owner-scoped,
revision-checked, and serialized with connection claims. It supports both
unfinished setups (`Clean up setup`) and previously connected installations that
have been explicitly disconnected with no active reconnect attempt (`Remove`
after AWS teardown). It cancels pending connections, removes membership and
destination reservation (`aws-account/<awsAccountId>`), and retains a
`removed` tombstone so old setup URLs, download grants, and progress reports
cannot revive the entry. Existing AWS resources, billing, GitHub selections,
and trial history are unchanged. A fresh setup receives a new installation ID
after deliberate removal or cleanup.

## Independent upgrades after setup

Normal new installations also provision the retained update stack and register
its update-page callback in the same GitHub App. After the original
account link is established, the MAR account receives the installed version and
persistent update address. Both dashboards open the same customer-owned flow;
only the numeric installation owner controls it. See [browser updates](browser-upgrades.md).
