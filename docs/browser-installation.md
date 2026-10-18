# Browser installation implementation

The browser-installer candidate is deployed to the website and the existing
development AWS installation. Hosted private downloads and the guarded update
are verified; a fresh disposable AWS installation is not yet qualified. Keep
the existing CLI and working installation until that qualification passes. The approved scope and remaining
billing/PR-page work are in [the account and installation plan](account-and-installation-plan.md).

## User journey

1. Sign in with the existing MAR website account. Choose commercial/non-commercial
   use once on the installation form. The declaration and an opaque installation
   ID are saved atomically in the website DynamoDB table before the AWS handoff;
   one MAR account can manage both kinds of installation.
2. Look up and confirm the intended GitHub administrator. The browser adds that
   numeric ID to the AWS approval; the vendor does not retain this selection.
   Customer AWS resolves the current public username from GitHub using that ID
   before saving the initial approval. Temporary failures use up to three
   attempts within 30 seconds, honoring GitHub retry delays without retrying early
   if that delay exceeds the budget. A rate limit without timing information
   requires at least a minute under GitHub guidance, so it ends this attempt
   without an early retry. When the last failure requires a wait, the build log
   reports that wait and the earliest UTC retry time, rounded up to the second;
   otherwise it asks to retry later. Timing beyond the supported range stops
   without a retry time. Failed lookups leave setup unchanged;
   retries of saved approvals retain the original numeric administrator.
3. Approve the `MultiAgentReviewerSetup` CloudFormation stack in the intended AWS account
   and region. Temporary AWS build compute imports the verified release and
   creates the permanent dashboard and webhook endpoints.
4. Open **ContinueSetup** in the starter stack's Outputs. Choose a personal App
   owner or look up an organization by name. GitHub verifies actual authority.
5. Create/install the customer-owned GitHub App. Credentials return directly to
   customer AWS. The approved opaque installation identity is retained in customer
   SecureString storage so linking retrieves its saved declaration. Sign in through that App as the approved numeric administrator
   and choose **Complete installation**.
6. Connect providers for enabled reviewers and independently selected normalization
   and combination agents, configure settings, and connect the MAR account using
   the existing dashboard flows. Saved defaults/overrides/catalog behavior stays
   unchanged. Connection checks do not start reviews or prove remaining usage.

The setup form uses friendly parameter labels, grouped prefilled details and
explanations for each verification or temporary authorization value. Download
authorization expires eight hours after **Continue to AWS**. Initial GitHub setup
authorization expires 24 hours after AWS creates it during setup, before
ContinueSetup becomes available; renewing setup access starts a new 24-hour
window. The website and AWS parameter descriptions state these lifetimes and
their distinct recovery paths: retry the saved installation in MAR for expired
downloads; renew setup access through the existing AWS workflow for an expired
setup link.
Expiration retains existing AWS resources and completed configuration. New
installations have no separate editable administrator username. Release metadata
marks installer interface version 2; saved releases without that marker retain
the original MarBrowserSetup and AdminLogin handoff when retried. The older
workflow name remains supported for recovery; new installations use
MultiAgentReviewerInstaller for both the workflow and build project.

For AWS sign-in, the installation form supports the standard AWS console or
IAM Identity Center (SSO). SSO asks for the AWS-hosted access portal URL and the
12-digit target account ID, then opens an AWS console shortcut with the complete
installation destination. AWS handles authentication and role selection; MAR
does not specify a role. Portal/account inputs remain in browser state and are
not sent to the vendor API or saved as account metadata.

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

The MAR account’s installation list shows **Retry installation** for a saved
installation that has not begun linking. Retry reuses its original opaque ID
and saved declaration and release with a fresh limited download authorization; it does not
replace customer licensing identity or ask the use question again. The browser
also retains this retry URL when handing off to AWS. After linking begins,
continue recovery from the existing AWS dashboard instead.

When recreating a failed starter, retry must use its original GitHub
administrator. Compare the lookup's numeric account ID with **AdminID** in the
original setup stack's Parameters; a renamed GitHub account retains
its numeric ID. The website does not retain this selection and cannot verify
that match for the customer. Existing successful starters renew their link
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

| Operation | Request | Response and authority |
| --- | --- | --- |
| `POST /api/account/install/administrator` | Signed-in same-origin request, `{login}` | Public numeric GitHub user ID and login; not stored or logged as an account association |
| `POST /api/account/install` | Signed-in same-origin request, `{use, confirmed: true}` | Installation ID, qualified release identity, public non-secret starter-template URL, worker/bundle checksums and eight-hour limited download bearer |
| `GET /api/installation-downloads/worker` | Temporary bearer in Authorization header | Five-minute private S3 object-version download URL, checksum and size |
| `GET /api/installation-downloads/bundle` | Same limited bearer | Pinned private bundle object-version download URL, checksum and size |

The durable download ledger contains **MAR account, release, request time**.
The expiring authorization stores only a hash of the bearer and immutable
release metadata. Neither operation accepts AWS account IDs/credentials, the
administrator selection, org rosters, repository/PR/review data or provider
credentials. Network IP/timing remain ordinary HTTP metadata. Download requests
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

A customer-owned Standard Step Functions workflow runs a fixed CodeBuild project
for separate bounded bootstrap, GitHub and completion phases; there is no build
idling between user steps. Named executions and conditional attempt records
reuse an accepted start after a lost response, and retry an unaccepted start
without relying on CodeBuild's short idempotency window. A confirmed failed
execution permits a fresh attempt. The workflow reports the verified bootstrap outcome back to CloudFormation even when a worker never starts. Only its reporter sends the response; a durable customer SSM result makes retries repeat the same outcome. The worker deadline is measured from workflow start and precedes the workflow task timeout, including build provisioning and queue time.
Bootstrap verifies a private release archive, imports all nine pinned images
into customer ECR, and caches its checksum-pinned worker and release manifest in
customer S3. GitHub/completion phases use customer caches, without vendor access
or expired-download dependence. The workflow's native execution history
(including manual renewals and queued bootstrap builds) and saved execution/request identities are read for progress.
Stopped or timed-out work cannot look indefinitely active based on a stale progress row.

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

The website grants no vendor AWS role. Recovery before GitHub sign-in requires
customer AWS authority: use the workflow/build links in the starter Outputs to inspect work. Use **Resume GitHub setup** or **Complete installation** in the dashboard to retry their respective phases; do not use CodeBuild Retry, which retains the previous execution identity.
If initial stack creation rolls back, its fixed control resources are released
instead of permanently blocking recreation; correct the underlying quota,
permission or download failure and recreate the failed starter stack with the
same release and administrator. If the setup stack is `ROLLBACK_COMPLETE`, delete
only that rolled-back setup stack (`MultiAgentReviewerSetup`, or `MarBrowserSetup`
for an older release) before choosing **Retry installation** in MAR. Keep a
successful setup stack and the separate application/storage stacks. AWS permits
only deletion of a `ROLLBACK_COMPLETE` stack; see its
[stack status reference](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/view-stack-events.html#cfn-console-view-stack-data-resources-status-codes). Existing application/storage/settings are
separate and remain preserved. An AWS-authorized bootstrap rebuild may renew the limited setup link;
it cannot change the frozen administrator, release, selected App or credentials.
Setup-link renewal requires a completed bootstrap and its verified customer
cache. If a successful starter's limited setup link has expired, keep the starter
stack, confirm its status is `CREATE_COMPLETE` or `UPDATE_COMPLETE`, and confirm
no installation workflow execution is running. A retained cache alone does not
prove the setup stack succeeded. Open its **Workflow** output, select **MultiAgentReviewerInstaller** (or **MarBrowserInstaller** for an earlier installation) in Step Functions,
and choose **Start execution** with this non-secret input:

```json
{"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}
```

After it succeeds, reopen the existing stack's **ContinueSetup** output. The
bootstrap reuses its approved project environment and verified customer cache,
renews the same limited token's expiration, and retains all App/configuration
state. This needs customer AWS authority and no new vendor download. Do not
delete a successful starter or try to create another stack with its fixed names.
If bootstrap or its CloudFormation callback failed, even after caching, inspect
the workflow/build logs and correct the original failure. If the setup stack is `ROLLBACK_COMPLETE`,
delete only that rolled-back setup stack, then open the saved installation in
MAR and choose **Retry installation** for fresh download authorization using the
original release and administrator. Keep a successful setup stack and the separate
application/storage stacks. Do not start a cache-based renewal while initial
bootstrap is running or before it completes.
Once GitHub is configured, sign in as the approved owner to confirm/retry
completion. Do not create another App to bypass an unknown conversion outcome.
A conversion attempt binds to one manifest code; uncertain conversion state is
retained for recovery rather than silently creating another App.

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
  manifest with version/release_id/template_url, `installer_interface: 2`, distribution-qualified flag and
  worker/bundle key, immutable S3 version, SHA-256 and byte count. Set Amplify's
  non-secret `MAR_INSTALLATION_BUCKET` and `MAR_INSTALLATION_RELEASE_PARAMETER`.
  A missing/unqualified manifest leaves the real handoff unavailable.
  Copy the interface marker from the packaged `manifest.json`; read back the
  deployed SSM release and verify that a new installation response reports
  `installer_interface: 2` before calling the new handoff deployed. Existing
  saved releases must keep their original interface marker or lack of one.
- Deploy the local candidate to the existing development installation before
  ship-pr, preserving endpoint/storage/workflow identities and all credentials.
- In a disposable AWS account/region, capture actual AWS approval and Outputs,
  new App creation and owner sign-in, URL preservation, insufficient quota,
  denied permissions, retries, interrupted/lost browser sessions and setup
  completion. Verify existing installation behavior separately.

Native image import, CloudFormation change sets and hosted Clerk/AWS behavior
still require that live qualification. Do not weaken required CI/release gates
or apply the human-only `bypass-cli-upgrade` label.

AWS references for the control path: [optimized CodeBuild workflow integration](https://docs.aws.amazon.com/step-functions/latest/dg/connect-codebuild.html),
[Standard execution idempotency](https://docs.aws.amazon.com/step-functions/latest/apireference/API_StartExecution.html),
[CodeBuild managed image source](https://github.com/aws/aws-codebuild-docker-images/blob/master/ubuntu/standard/7.0/Dockerfile).

The AWS handoff follows the [documented quick-create URL and parameter rules](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-create-stacks-quick-create-links.html).
