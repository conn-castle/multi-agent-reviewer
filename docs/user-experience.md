# User experience design

Status: Public website approved and deployed through AWS Amplify Hosting;
source is in [website/](../website/README.md). Website account management,
installation linking and original trial storage are implemented and were
deployed/qualified on 2026-10-10. The browser-installer candidate was deployed
experimentally on 2026-10-16; private downloads and the guarded update of the
existing development installation were verified. Website login, Home and
installation-form design is now approved following annotation review. The
approved onboarding and account-loading refinements were deployed through
Amplify on 2026-10-16. Fresh AWS installation remains
unqualified. The self-hosted review dashboard is implemented and deployed to
development. Its first-launch walkthrough is approved and implemented locally;
full fresh installation-to-review qualification remains pending. Stripe billing
and customer-side licensing admission remain future work.

## Agreed direction

- The public entry point is multiagentreviewer.com.
- MAR runs in the customer's own AWS account. The customer's installation
  controls repository access and provider credentials.
- One full-featured, source-available product is free for non-commercial use
  and $5/licensed GitHub account/month for commercial use, with no minimum spend. Both plans
  include the same browser installation, full UI, and all supported reviewers.
- Commercial use has a 14-day free trial that starts when the first real review
  starts, preserving trial time while the user installs MAR and connects
  accounts. Non-commercial use is permanently free.
- No payment card is required for the trial. Commercial purchasing is an
  explicit checkout action; the trial does not automatically charge the user.
- Ask once during installation whether that installation will be used for commercial purposes, with a
  clear warning that continuing commercial use after the trial requires payment.
- At trial expiration, pause new commercial reviews until purchase. Let running
  reviews finish, retain access to the dashboard and past results, and restore
  use after purchase without requiring reinstallation.
- Installation is a browser journey. Remove the guided local installer only
  when its replacement is ready.
- Installation ends after AWS resources, GitHub and the original MAR account link are confirmed, with **Continue to your workspace**. The application dashboard, first-launch wizard, provider setup and first-review experience are separate from installation (boundary agreed 2026-10-22; walkthrough approved 2026-10-26). The installer does not contain a PR picker.
- Provider sign-in shows estimated progress while starting and confirming the
  connection, pauses for the user's approval, and completes only on confirmation.
  Approval codes and links each have a copy button. The first pull request review
  is optional: **Skip for now** opens the dashboard with saved settings, including
  when there are no open pull requests.
- Purchasing, installation, and updates must be self-service and exceptionally
  easy. Revenue must not depend on ongoing human support.
- The commercial offer prioritizes adoption and simple recurring licensing;
  there is no paid personal tier, per-repository billing, or UI/reviewer feature
  split in the agreed launch offer.

## Website account and payments

Use **Clerk** for public-website account sign-in and **Stripe** for commercial
checkout, recurring subscriptions, and the self-service billing portal. This
matches the stack used by Example Service and Example Dashboard. A no-card trial does not
create an automatic charge; the user explicitly enters checkout to subscribe.

Enable **GitHub and Google sign-in** in Clerk, with both choices visible on the
website's sign-in screen. These authenticate the website account; signing in
with either provider does not grant MAR repository access. Repository access
still requires connecting the customer-owned GitHub App during installation.

Website account and license data are separate from customer repository content
and provider credentials, which remain in the customer's installation and its
connected AI providers. The current AWS dashboard signs in through its
customer-owned GitHub App. Keep that authentication for customer setup and the
dashboard. The billing-account connection uses the approved, implemented
browser-linking flow; website login alone grants no customer dashboard access.

The vendor website requires no GitHub connection or organization-membership
permission for installation or licensing. The customer-owned App performs
GitHub authentication and repository access in customer AWS. Licensed accounts
are selected through public profile lookup; no organization roster is uploaded.
Customer AWS may report only the installed personal/organization account's
numeric ID, login and type for installation display. That reporting extension
is approved but not yet implemented; see [the API boundary](licensing-api.md).

After building the installation flow, add a brief **Data ownership and privacy**
section to the single-page marketing website. Enumerate the limited account,
billing, selected GitHub-profile, installation and licensing/trial data actually
received, plus normal sign-in/contact and network metadata. Explain that the
vendor gains no customer AWS access or customer App/reviewer credentials and
receives no organization roster, customer source, repository/PR content or
reviews. AI providers receive the material their agents process. Keep this copy
brief and consistent with the shipped boundaries; this website work is deferred
until after the flow is built.

The contact page follows Example Service's experience: name, email, topic, and
message, with a GitHub issue link for reproducible bugs. The website source
contains the form and request handler, with SES delivery and shared DynamoDB
rate limits for the chosen Amplify host. Send contact messages to
`contact@conncastle.com`; verify hosted delivery when changing that path. Clerk
website sign-in has been qualified; final privacy/legal text and Stripe
integration remain incomplete.

## First installation journey

The creation form is outside the numbered installation milestones and uses the existing account frame. The installation wizard shows three steps: Prepare AWS, Connect GitHub and Finish setup. Completion ends this installer journey. Review-provider setup continues in the installed application’s [self-hosted dashboard first launch](#self-hosted-dashboard-first-launch), not in the installer. The public website explains the product before setup starts.

The selected approach is a guided flow with one focused screen at a time and
the workspace prototype’s persistent step navigation (approved 2026-10-09).
The user approves the installer in AWS and opens its setup link; progress,
GitHub setup and reviewer connections then continue in the customer’s AWS
installation. Make this hosting boundary visible. The public website does not
receive AWS access. Use a readable default installer stack name,
`Multi-Agent-Reviewer-Installer`.

Installation progress and pending capacity checks update automatically every
few seconds without a manual Refresh button. The customer-hosted backend
reports actual installation state; preserve completed steps and clearly show
when status cannot be fetched.

Approved initial-owner flow (2026-10-11): AWS approval designates the intended
GitHub administrator and customer AWS records the numeric identity. Establish
the permanent dashboard/webhook endpoints first, create the customer-owned App
with those addresses, then sign in through it. The authenticated numeric ID
must match the designated administrator before granting administration or
privileged setup. Opening the link first grants neither. Complete the review
infrastructure behind the same endpoints and connect the selected providers;
reviews remain unavailable until required setup is ready. No temporary
website-login handoff, second App registration or manual callback URL editing
is part of the flow. See [the implementation requirements](account-and-installation-plan.md#browser-installer-implementation-and-qualification).

The owner-selector decision is amended (2026-10-11): choose a personal owner or
look up an organization by name in customer-hosted setup and confirm its public
profile. GitHub verifies permission during App creation/installation. This
replaces the automatic private-organization dropdown, avoiding vendor
organization-read authorization. App ownership, installation account, dashboard
administration and paid GitHub-account assignments are separate concepts.

Before approving the implemented AWS handoff, capture the actual AWS
pre-approval screens with the real installer template and completion/Outputs
screens from a development installation. Simulated AWS pages in design
mockups are not evidence of the actual console experience.

| Screen                    | What the user sees                                                                                                                                                                           | Main action                                   | Next destination                                             |
| ------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------- | ------------------------------------------------------------ |
| Public home               | Independent PR reviews using existing provider accounts, customer-owned AWS deployment, free non-commercial use, and $5/licensed GitHub account/month commercial use with no minimum after a no-card trial | Get started                                   | Browser installation                                              |
| Browser installation | This installation’s use declaration, what will be installed, required AWS permissions, GitHub administrator, provider accounts, and separate AWS/MAR/provider costs                      | Continue to AWS                               | AWS browser installation                                     |
| AWS installation          | Account, region, resources, permissions approval, deployment progress, and actionable failures                                                                                               | Approve installation, then Open MAR           | Setup in the customer's installation                         |
| Connect GitHub            | Choose the GitHub App's personal or organization owner, approve App creation, and select authorized repositories                                                                             | Connect GitHub                                | Dashboard sign-in using the newly created customer-owned App |
| Dashboard first launch    | The installed application's five-step walkthrough after installer completion. Its final step is a brief readiness message, not a setup summary.                                              | Choose a pull request, when server readiness passes | Existing pull-request picker. Only its explicit Start review action launches work. |

Commercial purchasing follows a two-week free trial rather than being required
before installation or before trying MAR. The free trial covers MAR licensing;
AWS resources and provider usage remain the customer's responsibility.

For commercial use, the 14-day trial starts when the first real review starts.
Before that, setup shows that the trial has not started. `Choose a pull request`
only opens the existing picker; it does not start the trial or a review. Only
the picker's explicit `Start review` action launches work. The dashboard
should show the remaining commercial trial time and a purchase action once the
trial starts. Non-commercial installations show Free non-commercial instead
of a trial countdown.

The trial requires no payment card and does not automatically convert into a
paid charge. At expiration, pause new commercial reviews until purchase, let
reviews already running finish, and keep the dashboard and past results
accessible with a clear Trial expired message and purchase action. Purchasing
restores use without reinstalling. The installation is retained, so AWS charges
can continue.

## Use declaration and plans

Ask once inside browser installation: **How will you use this installation?**

The declaration belongs to the installation, not the MAR login or billing account.
One account can manage both free non-commercial and commercial installations.
An installation with any commercial repositories is commercial. Store its explicit
declaration in DynamoDB before handing off to AWS; browser preferences are not licensing authority.

Explain alongside the choice: Commercial use costs $5/licensed GitHub account/month after
your 14-day free trial, with no minimum spend. No payment card is required to
try MAR. AWS costs and provider usage are separate.

The non-commercial choice has an explicit checkbox: I confirm this installation
will be used only for non-commercial purposes. Both choices use the same
browser installation. Do not repeat the declaration during connection approval
when it is already saved for that installation. A manually installed instance
without a declaration chooses once when approving its first connection. The public website also links to the GitHub source.
Eligibility follows the already agreed commercial-purpose declaration on the
honor system; do not introduce a revenue threshold or a pre-revenue exception.
Formal license wording must reflect that rule; the checkbox makes it visible.
Describe the source
distribution as source available, because restricting business use is
incompatible with the [Open Source Definition](https://opensource.org/osd).

| Plan           | Price                                                        | Product access                                             |
| -------------- | ------------------------------------------------------------ | ---------------------------------------------------------- |
| Non-commercial | Free                                                         | Browser installation, full UI, and all supported reviewers |
| Commercial     | $5/licensed GitHub account/month, no minimum, after a 14-day no-card trial | The same product, with ongoing commercial-use rights       |

For pricing, one seat licenses one GitHub account that authors commercial PRs
MAR reviews, counted once across repositories and linked AWS accounts. Human
and automation accounts follow the same rule. An agent using a person's GitHub
credentials uses that account's seat; a separate automation account uses its
own seat. A shared automation account remains one account. Do not infer an
underlying human or build owner mappings or per-PR attribution controls.
Accounts that only read review results and GitHub's built-in Dependabot do not
require additional seats. Recognize genuine Dependabot PR authors locally; a
bot name or dependency label alone does not establish exemption. Update public
pricing explanations to this account-based definition when implementing the
billing interface.
Commercial-purpose declaration is on the honor system: GitHub organization
ownership is not a payment trigger. Maintain a central ledger of licensed
GitHub users on the MAR website, counted once across repositories and linked
AWS installations. The billing administrator can add users without granting
our service GitHub organization access; public profile lookup supplies stable
user IDs. Licensed-developer status is separate from installation-dashboard
access and billing administration.

One MAR billing account can cover multiple installations in multiple AWS
accounts. Its subscription and licensed-user ledger are shared across those
installations: each licensed GitHub account is billed once within that MAR account,
regardless of the number of AWS accounts or repositories.

The customer installation contacts an account-scoped licensing API using its
own credential. The proposed response combines the use declaration,
subscription/trial state and licensed GitHub IDs, with admission checked inside
customer AWS. Non-commercial use has no licensing limits. After a commercial
trial, a missing paid user prevents new review work and produces an actionable
GitHub Check linking to website user management. Following confirmed purchase,
Resume review refreshes licensing and retries without repeating completed work.
Only the billing administrator authorizes purchases; a PR link grants no
billing permission. Subscription checks must not expose repository/PR content,
provider credentials, AWS credentials or organization rosters to our service.

Use existing Clerk website sign-in and Clerk-managed installation API keys,
rather than building our own OAuth service. Drop the proposed `/v1` prefix.
Automatic browser linking, the four-operation licensing flow and private
credential delivery are approved, as described below. Installation linking, private
credential delivery and original trial storage are deployed and qualified, as
recorded in the [account and installation plan](account-and-installation-plan.md).
Billing and customer-side review admission remain planned.

This direction was approved on 2026-10-09. The user clarified that the existing
licensing and interface approvals stand; writing a more detailed implementation
specification does not create another approval gate. Ask again only for a
substantive change to approved behavior or data boundaries. The website
account-management interface and pairing/refresh/retry mechanics are deployed
and qualified; billing and customer-side admission still require implementation
and qualification. The 14-day no-card trial and access to the
dashboard/history are preserved.

There is no middle tier or per-repository charge in the launch offer. The
approved account-management behavior is defined below. Installation-specific use, GitHub
selections, installation linking and trial storage are implemented locally; Stripe
billing and customer-side review eligibility remain future work.

The concrete [account and installation implementation plan](account-and-installation-plan.md)
maps the approved screens to the existing website/customer-AWS boundaries and
delivery gates. The [four-operation licensing API specification](licensing-api.md)
records payloads, automatic credential delivery, recovery and data exposure
for the approved flow. The first-review timestamp is an implementation detail
that preserves the agreed trial timing during an outage without changing
outage grace or exposing PR data; it was added during specification, not part
of the earlier outline. Hosted qualification of the implemented account and
linking slice is recorded in the implementation plan; the remaining billing
and customer-side admission behavior still requires qualification.

## Self-hosted dashboard first launch

Approved on 2026-10-26. Preserve the installed application's distinct workspace
identity, MAR branding and the approved installation boundary. Use a traditional
five-step walkthrough: Your workspace, Connect providers, Review settings,
Repositories and Ready for reviews. Show the AWS account, Region and
administrator on arrival. Installation completion does not imply review
readiness or a successful live review.

The first arrival into an installed, unconfigured workspace opens setup.
Existing configured workspaces keep the normal dashboard. `Finish later` saves
changed settings before returning to Reviews; an incomplete workspace offers
`Continue setup`. Setup URLs retain the current step across reloads. Saved
configuration and actual connection/readiness responses determine progress;
there is no separate persistent setup-completed flag.

Connections and reviewer configuration remain separate. Connecting an account
does not silently change saved reviewer or stage selections. For the first
unsaved configuration, entering Review settings preselects connected runtime
reviewers and recommended stages as a local draft. These choices take effect
only when the user saves or continues. Show only connected
providers when adding reviewers or selecting a stage agent; retain enabled
saved reviewers whose connection needs repair. Reviewers keep their individual
model/reasoning choices and Claude review intensity. Normalize and
Consolidate each have a visible explanation, agent/model/reasoning controls and
a recommended starting point. Existing installations use their saved stage
selections; a new configuration uses runtime defaults and available connections.
Model status opens a centered popup without expanding the settings layout;
Refresh models stays at the right of the shared control group. Model discovery
does not prove entitlement or remaining allowance.

The browser installer automatically links and confirms the original MAR account
before handing the user into the workspace. Normal first launch requires no
second account approval and shows no account-linking control. The walkthrough
focuses on review providers, reviewer settings and repositories.

When the account link is missing, the provider/final step shows a centered
owner-only connection control. It reuses pending attempts and preserves saved
configuration; it is not another normal installation step. Reads never start an
approval. Linking starts no review, trial or purchase, and does not bypass
account admission.

Repository overrides use the same settings editor as the dashboard, in a
centered modal with a fixed header and fixed save controls. Connection status
for each of the Normalize and Consolidate steps appears in its heading beside the inheritance badge.
Repository lists use labeled, distinct pills for inherited and customized settings. Only the settings body scrolls. Stack labeled fields on narrow screens
instead of requiring horizontal scrolling or shrinking text. Preserve independent
inheritance, saved revisions and conflict handling. Walkthrough and repository
controls use 16px text; supporting text is at least 14px.

The final step is a brief readiness message and explicit next action, with no
summary table. `Choose a pull request` opens the dashboard's existing PR picker;
only its explicit `Start review` action launches work. Current server readiness,
including repository overrides and the MAR account connection, gates this path.
A saved configuration or successful sign-in must never be described as a
completed pipeline test. The first actual review verifies execution/publication.

## Website account management and onboarding

The account-management prototype was approved on 2026-10-09. Subsequent login
and installation review identified missing first-time guidance and premature
commercial controls. The website login, Home and browser installation form
are now approved following annotation review. This approval covers the design;
fresh AWS installation still needs live qualification. Billing and purchase
actions remain planned.

Use a persistent application sidebar with Home, Installations and Account
settings. Show Licensed accounts and Billing when a commercial installation
has begun linking, GitHub licensing selections already exist, or commercial
trial history exists. Preserve historical trial information through use changes.
Keep the marketing website's logo, Inter
body font, STIX page headings, warm neutral colors and coral actions. Primary
text and inputs are 16px; supporting text is at least 14px. Table rows are
compact, and row actions have visible button borders and usable touch targets.
On narrow screens, stack table fields without shrinking the text.

- **Home:** Default signed-in destination, including unknown fragments. Explain
  Install in AWS → Connect accounts → the installed application's first review,
  with one prominent next action and a secondary path for an existing AWS
  installation. Use saved installation connection state; a reserved installation
  ID does not prove deployment and a licensing link does not prove
  GitHub/provider readiness. Continue those checks in the customer AWS dashboard.
  Let owners choose which installation to continue when they have several. This
  vendor account home does not launch reviews. The customer dashboard's Ready
  for reviews step is specified above; only its explicit Start review action
  launches work. Server-load installation metadata with the
  initial account so first render does not depend on browser API refreshes.
- **Licensed accounts:** Show separate Name, GitHub account, Public email and
  Status columns, a confirmed Remove action, and an Add GitHub account action.
  Filter by displayed name, handle or public email without changing assignment
  counts or billing. Show the subscription summary alongside the table when
  space permits, otherwise below it. Public email is optional profile data;
  show Not public when unavailable. Do not request private email access or
  organization membership to manage licensed accounts.
- **Adding an account:** Look up the public GitHub username, show the resolved
  identity and the amount due before confirmation. Reusing already-paid
  capacity costs nothing. Additional paid capacity requires explicit purchase
  and verified payment. Changing the username invalidates its previous quote.
- **Billing:** Show assigned accounts, current paid capacity, the renewal
  amount/date, payment recovery status and remaining time, and access to
  Stripe's payment/invoice management. Cancellation stops future renewal while
  preserving access through the paid period; restoring renewal is explicit.
  A trial never purchases a subscription automatically.
- **Installations:** List each installation, its saved commercial/non-commercial
  declaration and licensing connection status. Let the owner change only that
  installation with explicit non-commercial confirmation; stale edits require a
  refresh. Changing use retains shared seats, paid subscription and original trial.
  Subscription cancellation remains an explicit Billing action. Disconnect requires confirmation and revokes only that connection.
  Reconnect begins in the affected customer AWS dashboard and repeats automatic
  browser linking; retain billing, GitHub/provider setup and AWS resources. After
  uninstalling MAR from AWS, a disconnected installation offers a confirmed Remove
  action that tombstones the entry and releases that AWS account destination for
  a fresh install while retaining shared seats, billing and trial dates.
- **Account settings:** Show the signed-in account and link to installation-specific
  use settings. There is no account-wide use declaration. Shared commercial trial
  and payment history survive use changes, disconnects and reconnects; no change
  silently restarts a trial, renewal or payment-recovery deadline.

The interface distinguishes trial not started, active trial, expired trial,
active subscription, canceled renewal, failed-renewal recovery, paused reviews
and free non-commercial use. Retain selected accounts and setup through these
states. After verified payment, tell users to Resume review on the affected
GitHub Check; do not imply that the website automatically reruns completed work.

## License account connection and recovery

Agreed on 2026-10-09: initial connection and reconnection use the same automatic
browser flow. An authorized installation owner chooses Connect MAR account.
The installation opens our website with a short-lived approval code already
included in the URL. A billing administrator signs in through Clerk if needed,
checks the installation and selected MAR account, and explicitly confirms
Connect. The installation receives its credential privately through outbound
HTTPS and updates to Connected automatically. Manually entering an approval
code is a fallback; copying a lasting connection key is not the normal flow.

The approval URL must not contain the connection key or the separate secret
needed to retrieve it. Opening the URL alone approves nothing. The installation
keeps its credential privately in customer AWS; agents and reviewer containers
receive neither the credential nor the licensing ledger. Our service gains no
AWS role or inbound access to the installation. Clerk handles website sign-in
and connection-key management; a reviewed pairing workflow is still required.

Signing out of the MAR website must leave installations connected. The website
account lists linked installations and offers an explicit Disconnect action.
Disconnecting affects that installation's licensing credential only; it does
not cancel billing, delete AWS resources, remove paid users or alter GitHub and
provider connections. Subscription cancellation remains an explicit billing
action.

Show connection status and Reconnect in the installation dashboard. A revoked
or lost credential is distinct from an outage; never call a timeout a
disconnect. Reconnect repeats automatic linking for the same installation and
MAR account, preserving configuration, subscription, paid-user ledger and the
original trial. An expired approval attempt offers Try again. Reconnection
must not require reinstalling AWS resources, signing into reviewers again,
buying another subscription or restarting the trial.

If a commercial review cannot start because licensing is disconnected, publish
an actionable GitHub Check linking to the installation's licensing settings.
After reconnection, Resume review refreshes licensing and retries admission
without repeating completed work. Dashboard/history access and already running
reviews remain available. Disconnect is not a promise of immediate offline
revocation during a service outage.

Agreed outage policy, 2026-10-09: previously connected and authorized
installations have unlimited grace while licensing cannot be refreshed. Our
service failure must not interrupt their reviews. Retain the known account
purpose and temporarily defer eligibility checks that require current service
data; stale user assignments or billing dates are not proof of missing payment.
Do not silently relabel commercial use as non-commercial. A fresh explicit
payment/access denial or deliberate disconnect is distinct from a timeout.
First-time account linking still requires the service; no prior authorization
can be invented. Refresh after recovery and resume normal licensing enforcement.

Treat a confirmed central licensing outage as a critical operational incident:
email the product owner on detection and every six hours while it persists.
Stop reminders on recovery. This monitoring belongs to our infrastructure, not
a new customer AWS API or credential request. Qualify the full licensing path
and repeating notifications during implementation; ordinary alarm transition
notifications alone do not meet the six-hour requirement.

The installation obtains valid users from the central named-seat ledger via
`licensed_github_ids` in the license response. Our website resolves the selected
public GitHub username to the REST API's numeric user ID; the installation
compares it with the PR author's numeric ID locally. GraphQL node IDs are
strings and are a separate GitHub identifier format. Do not send PR authors or
repository metadata to the central service to perform this check.

The licensing interface review covers only requests/data exchanged between
the customer's AWS installation and our service. Vendor website account
management and Stripe callbacks are separate implementation interfaces, not
requirements imposed on the customer's installation.

The narrowed API proposal has four outbound operations: start pairing, claim
the approved key, fetch licensing, and activate the trial once. The backend
must persist a claimed key before its first authenticated license fetch; that
request confirms the connection and permits cleanup of temporary key-delivery
material. A separate pairing-completion endpoint is unnecessary. Verify lost
claim/license responses and retry behavior before implementation.

## Seat management and billing cycles

Agreed on 2026-10-09, amended during discussion: seat quantity follows assigned
GitHub accounts automatically. Additions beyond current paid capacity are charged
for the remaining part of the current billing cycle, using Stripe's proration
calculation. Show the amount for explicit purchase confirmation; activate the
additional capacity only after verified payment. Preserve the account's billing
date; subsequent renewals charge the full $5 per assigned GitHub account per month.

Seat-count reductions take effect at renewal. Mid-cycle user removal creates
neither a prorated refund nor an unused-time credit. The next cycle uses the
assigned-account count; administrators do not separately purchase and reduce
a fixed seat count. This replaces the earlier no-proration decision; monthly
billing in arrears was proposed and rejected.

An existing paid customer whose renewal payment fails has a 14-day recovery
period: reviews continue, billing warnings identify the deadline and provide
a self-service payment link, and Stripe retries collection. If payment is
still unresolved at the deadline, pause new commercial reviews while preserving
running reviews, the dashboard and history. Verified payment restores normal
eligibility; Resume refreshes licensing without repeating completed review work.
Repeated retries do not restart the recovery period. This policy does not grant
unpaid initial subscriptions or added capacity and is separate from unlimited
grace during a central MAR licensing outage.

Unassigning an account removes that assignment immediately from the central
ledger. Replacing someone within capacity already paid for does not create a
new charge or a second license for each AWS installation. Installation
enforcement follows refreshed license information; cached grants cannot
promise immediate offline revocation.

Use Stripe's subscription/invoice state for paid capacity and its native
proration and scheduling features for billing. Qualify successful and failed
payments, duplicate requests, replacement assignments, scheduled reductions
followed by additions, and renewal-boundary races before release. No billing
implementation exists yet.

## Behavior to preserve while simplifying setup

- AWS permissions are approved through AWS. The public website does not ask
  users to paste AWS access keys.
- AWS approval fixes the intended initial administrator. The restricted App
  setup exchange cannot grant dashboard administration; after App creation,
  verify the signed-in numeric GitHub ID against the recorded administrator.
- The GitHub App's credentials go directly to the customer's installation.
  App creation and selecting repositories are part of one Connect GitHub stage.
- Provider sign-in happens from the customer's dashboard. Show the account
  identity when the provider exposes it, and distinguish unavailable identity
  information from a failed connection.
- Normalize and Consolidate independently select their provider, model and
  reasoning. Connect the providers required by both stages and enabled reviewers,
  including applicable repository overrides. Codex is the default stage
  provider, not a mandatory connection for every configuration.
- Reviewer selection, sign-in and automatic catalog refresh must not silently
  change saved choices, inheritance or repository overrides. Reuse current
  runtime defaults for the first browser implementation; a different default
  roster would be a separate product change. Surface catalog failures/staleness
  without representing discovery as subscription entitlement or remaining usage.
- Preserve completed setup when the user leaves and returns. An expired
  connection attempt should be restartable without reinstalling MAR.
- Explain failures at the affected step, with a concrete recovery action.
  Failed AWS installation must not look like successful setup, and retrying
  must not accidentally create another installation.
- Connection success is not proof of remaining provider allowance or a
  successful live review. The Ready for reviews step is a brief readiness
  message, not a setup summary of checked items, and it is not a completed
  pipeline test.
- `Choose a pull request` opens the existing pull-request picker. Only its
  explicit `Start review` action launches a review.

## Agreed implementation sequence

The [account and installation plan](account-and-installation-plan.md#delivery-order)
is the canonical delivery order. The public website and account/linking slices
are implemented. Next implement and qualify the approved AWS installation and
customer GitHub/provider setup together where their ordering requires it.
The installed application's first launch already opens the existing pull-request
picker from Choose a pull request; only its explicit Start review action launches
work. Billing/admission and operational recovery remain later work under the
already approved commercial rules.
Website sign-in alone never grants repository, dashboard or customer AWS access.

## What we define next

The guided setup design, administrator policy, endpoint ordering, organization
lookup, billing identity and licensing rules are already approved. Their
implementation still needs real AWS approval/Outputs captures, secure setup
recovery and qualification as specified in the plan. Do not reopen those
decisions because an earlier prototype or backlog entry predates them.

The dashboard and first-launch design are approved. Complete fresh end-to-end
qualification after deployment. Final commercial-use terms and live Stripe/tax setup remain
paid-launch prerequisites. A material change to the approved installation
experience or privacy boundary requires discussion; routine implementation
details do not create another approval gate.
