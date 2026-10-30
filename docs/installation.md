# Installing and maintaining MAR on AWS

Install MAR through the [browser installation journey](browser-installation.md).
There is no public MAR CLI or platform archive. The internal installation engine,
browser worker, developer reviewer tools and native provider CLIs remain separate.
Published availability still depends on the release and distribution qualification
gates; a source build or local test does not make a release available.

## Prerequisites

- Access to a published release and its digest-pinned ECR Public images.
  Public image access is separate from commercial-use licensing.
- AWS credentials for a dedicated non-production account in a commercial AWS
  region supporting the release's Aurora PostgreSQL/Serverless v2 capabilities.
  Use a short-lived administrator deployment identity, such as IAM Identity
  Center / SSO or an assumed role; installation creates IAM roles and policies.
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
The approved numeric GitHub owner creates the GitHub App and confirms setup.
The App credentials go directly to customer AWS. Sign in to the customer dashboard
with GitHub; owner-granted administrators can manage reviews and settings.

Installation progress remains the entry point for interrupted setup. Preserve the
App, credentials and AWS resources when setup reports an inconsistency. Do not
create another App or delete stacks to retry. Read the exact setup diagnostics
before repairing a missing credential or resuming the saved installation.

## Connect reviewer accounts

The dashboard lists Codex, Claude, Antigravity, Grok, and Muse. Connect enabled
reviewers and the agents selected for normalization and combination, even when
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
defaults and authorized repositories' effective overrides, including the agents selected for normalization and combination.
A partial/unavailable GitHub repository list is not proof a repository lacks access.
Use **Manage repositories** in GitHub, then reload when access cannot be checked.

Once setup is complete, open a PR or push reviewable changes in an authorized
repository. Follow the **Multi-Agent Review** Check and read its combined review.
This first real run validates subscriptions, webhook delivery, execution, and
publication; setup receipts and the deterministic fixture do not establish that.

## Configure reviews

**Installation defaults** apply until a repository customizes a complete settings
block. The reviewer list is one block: membership, order, labels, enabled state,
models, reasoning, and review intensity are saved together. Normalizer settings
(agent, model, reasoning), combiner settings (agent, model, reasoning), and the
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

**Normalize the findings** and **Combine the findings** each have independent
agent, model, and reasoning controls, at installation and repository scope.
Connect both selected agents; disabling an agent as a reviewer does not disable
its normalization or combination role. Existing shared selections keep using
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
extraction/publication fails. Failed or newly added reviewers do not have separate
catch-up coverage. Operator starts bypass automatic limits and deduplication and
run the selected reviewers afresh; they are not Resume review.

## Recover an eligible usage-limit failure

An eligible failed Check offers **Resume review**. GitHub's generic **Re-run**
button is not this action. Restore provider capacity by reconnecting/switching
accounts or waiting for reset, then choose Resume on the **latest** failed Check.
Only the MAR owner or a current management administrator can start it.

Recovery pins the original commits/settings, reuses successful native reviews,
reruns failed native reviewers, and reruns extractions in a new generation. It
uses the deployed release and incurs usage. Missing evidence, a different failure,
or unproven predecessor termination requires investigation instead. Each attempt
gets a new Check; the failed predecessor remains linked and truthful. Stale
controls do not create another generation. Reconnecting alone does not retry an
already claimed head. See the [hosted canary](review-qualification.md#hosted-resume-canary).

## Updates

The approved standard upgrade is customer-owned: review an immutable release,
explicitly start it, pause admission, drain running work, create an independent
backup, inspect both stack changes, apply, verify preservation and health, then
restore the prior admission state. Live availability must remain blocked until
the release, source schema and real AWS component restore evidence are qualified.
Local orchestration checks do not qualify a live installation or prove recovery.

The persistent customer lifecycle page is the control and recovery entry
from both dashboards. Numeric installation owners alone control updates; dashboard
administrators have read-only update status. Signing in or reading status cannot
start work. Sessions may expire without losing an operation.

Requests received during maintenance must be acknowledged only after durable
customer-AWS acceptance, coalesced per PR and automatically rechecked against
current PR state, permissions and settings when reopening. Active reviews finish;
the standard update never force-stops them. A failure keeps maintenance and recovery
holds until the owner chooses the phase-specific retry or safe pre-apply cancel.

Cancellation ends at the first release mutation, including images and assets.
After apply starts, resume reconciles the same exact operation/release. Verification
retry runs checks only. These controls must never imply an automatic rollback.

See [Browser upgrades and independent recovery](browser-upgrades.md) for the
implemented flow, waiting-request semantics, native retry states and release gates.

## Recovery and backup retention

Managed pre-update copies expire 60 days after creation. Copies required by an
unresolved operation or recovery stay held through controller outages and browser
closure. Expiry verifies exact product ownership and operation linkage; it never
expires existing backups or live data. Partial copies are labelled incomplete and
cannot authorize an update. AWS compute, requests, backup and storage charges apply.

Recovery means separate restored resources plus verified history, artifact,
configuration and provenance reads, with an explicit plan for newer live data.
Never restore an older lifecycle snapshot over current requests/control state,
reactivate expired sessions or revoked permissions, or overwrite live storage.
Same-account backups are not cross-account disaster recovery or a full cloned app.
Live component restore qualification and any actual recovery require their own
controlled authorization. No cloud restore is implied by local tests.

## Data retention and removal

There is no uninstall command or implicit wipe. Artifacts/images, EFS credentials,
Aurora/history, secrets, and management state can be retained after stack removal.
Aurora deletion protection and seven-day backups are separate from indefinite
resource retention. Removing the application stack removes its S3 deletion-deny
policy but does not delete the retained bucket. Storage remains billable.

Removal of retained data is a separate deliberate operation, not an update or
troubleshooting shortcut. Inspect resource ownership and the data you need to
preserve before authorizing deletion. See [architecture](architecture.md#runtime-installation-and-retention).

## Further reference

- [Browser installation](browser-installation.md)
- [Development and qualification](development.md)
- [Native CLI upgrade contract](cli-upgrades.md)
