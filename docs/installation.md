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

`--account` is an expectation, not a way to select credentials: a mismatched
authenticated account fails before any resources are changed. The CLI prints the
account, region, release, and resource summary, then asks you to type the account
number. `--yes` skips only that confirmation, not identity or prerequisite checks.

A new installation performs these steps (the update path is described below):

1. Check AWS identity, existing stack ownership, Lambda quota, and release image access.
2. Create `MarAssets`: a private, encrypted, versioned S3 bucket and private ECR repository.
3. Copy eight digest-pinned images into ECR in your account/region, without Docker.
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
plan. An empty plan is not success unless the stack independently confirms the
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
parallel fixture reviewers, normalization, and history finalization. It includes
one simulated provider failure to exercise sibling isolation. It does not invoke
native subscription agents or write to GitHub. The execution ARN and result are printed.

If GitHub flags were omitted, infrastructure is installed but GitHub remains
unconfigured. Resume the automatic flow with `mar github connect --organization
ORG --admin USER ...` or `mar github connect --personal USER ...`. Rerunning that
command resumes the same durable attempt; it does not create another App. Native
provider credentials are connected separately.

## Management sign-in and access

Releases built with management support include a small hosted access page. Older
published releases do not gain this feature by rerunning their installer. The
new installer must be downloaded to update existing stacks; rerunning an older
binary does not fetch newer code. Do not delete a deployment to perform an update.

Normal installation automatically configures management sign-in from the **same
GitHub App** used for reviews. The user does not handle its OAuth client secret.
For recovery or deliberate adoption of an existing App only, run:

```bash
mar access configure --owner YOUR_GITHUB_USERNAME --client-id YOUR_APP_CLIENT_ID \
  --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

The command verifies your AWS account, resolves the owner username to a stable
GitHub user ID, and prompts for the client secret without terminal echo. Piped
stdin is supported; do not pass secrets as flags or put them in tracked files.
It stores the configuration as SSM SecureString and prints the exact Callback
URL to set manually in the adopted GitHub App and the management URL to open. Saving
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

The signed-in workspace lists Codex, Claude, Antigravity, and Grok. Connect the
accounts enabled in your review settings, plus Codex to combine the findings.
Choose **Connect** for an account. Preparing its private login task can take a few minutes.

- **Codex and Grok:** open the displayed approval link, enter the displayed one-time
  code if requested, approve access, and return to MAR.
- **Claude and Antigravity:** open the approval link and sign in. Copy the one-time
  authorization code shown by the provider into MAR and choose **Complete connection**.
  Copy the whole code, including any `#` suffix.
  The page stays still while you type, then checks progress automatically.

You never download or copy provider credential files. Claude's native `setup-token`
command generates its subscription token inside the private task and stores it directly
in SSM SecureString. The other providers store only their credentials in private EFS.
No provider credentials are displayed in the workspace or copied to application logs.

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
If the repository list cannot be loaded completely, the workspace still reports GitHub
access and asks you to reload; settings will not treat an incomplete list as proof
that a repository is unauthorized.

Once all four sign-ins complete and GitHub has at least one authorized repository,
the workspace shows **Setup complete · Try your first review**. Open a pull request
or push a new commit to an existing PR in one of the listed repositories. Follow the
**Multi-Agent Review** check in GitHub, then read the combined review. This real run
verifies current subscription access, webhook delivery, review execution, and publication;
the setup checklist alone does not prove those things.

If the check requests sign-in, reconnect that provider. Reconnecting does not retry
an already claimed commit: push a new commit to test again. For a subscription limit,
wait for the provider allowance to reset. Missing checks require webhook investigation.
Operator CLI authentication remains available for recovery; do not use CLI and browser
login simultaneously for the same provider.

## Configure reviews

In the signed-in workspace, choose **Configure reviews**. Installation defaults
apply to every authorized repository. Select a repository to view its effective
settings. Add, duplicate, remove, or reorder reviewer entries. Multiple entries
may use the same provider, model, and reasoning; each runs independently with a
stable reviewer ID and editable label. There is no fixed reviewer-count limit.
Actual configuration storage and workflow payload quotas are checked explicitly;
hosted fan-out runs at most 40 entries concurrently. Each reviewer row controls enablement, native model ID, and reasoning
effort. **Final review · Codex** separately controls the model and reasoning used to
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

Antigravity Gemini variants are a single model selection, displayed as, for
example, **Gemini 3.8 Flash (High)**. MAR stores the native ID
`gemini-3.8-flash-high` and derives the matching effort automatically; there is
no separate effort choice for these variants. Native IDs are also accepted.
Suggestions are not an exhaustive catalog. Other Antigravity models retain
their independent effort field. The native adapter still sends the matching
`--model` and `--effort` flags.

Repositories use the installation reviewer list until **Use the installation
reviewer list** is unchecked. A customization replaces the entire list; synthesis
and automatic follow-ups inherit independently. Checking list inheritance again
removes the customized list, including pinned model choices. Existing legacy
per-provider overrides are preserved as explicit lists when installation defaults
are converted. Overrides follow GitHub's numeric
repository ID across renames, not another repository later created with its name.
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
attempts consume the allowance even when they fail. Each reviewer instance reviews from
its own last successful head when that history and its settings still apply;
otherwise it performs a full review. Explicit `hosted-start` requests bypass the
limit and automatic same-head deduplication without consuming or resetting the
allowance. Saving settings does not rerun a commit; raising the limit permits
later automatic triggers. Exhaustion is silent: MAR creates no check, comment, or
reaction for that trigger. Admitted failures remain explicit. Draft behavior, timeouts and no cancellation on newer
commits remain unchanged.

<a id="connect-codex-in-the-browser"></a>

## Data retention and removal

There is no `mar uninstall` command. Removing CloudFormation stacks is not a data wipe:
S3/ECR storage, EFS authentication, Aurora, database credentials, and the management
auth table are retained; the CLI-created OAuth parameter is also outside stack deletion.
Aurora also has deletion protection. The application bucket policy denies deletion
of review artifacts even to administrators. Any intentional teardown/data destruction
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

The release workflow runs when an authorized version tag is pushed. It builds and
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
The old public `multi-agent-reviewer/*`
packages and private `multi-agent-reviewer-release/*` demo packages are separate;
existing installations continue using their embedded image references.

For packaging an already-published set of images, `scripts/package-release.mjs`
takes a version, an `images.json` mapping of the eight targets to GHCR digest
references, and a new output directory. Packaging requires Go, Node/npm dependencies,
and `tar`, but no AWS access. It never uploads artifacts. Source `go build ./cmd/mar`
supports help/version but deliberately refuses installation without generated release
assets; placeholder images must never be published as a release.
