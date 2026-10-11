# User experience design

Status: Public website approved and deployed through AWS Amplify Hosting;
source is in [website/](../website/README.md). Browser installation, account
licensing and the customer dashboard redesign are in design. The website account
management design was approved on 2026-10-09. Billing and the
browser installation workflow are not implemented.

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
- Ask at the start whether MAR will be used for commercial purposes, with a
  clear warning that continuing commercial use after the trial requires payment.
- At trial expiration, pause new commercial reviews until purchase. Let running
  reviews finish, retain access to the dashboard and past results, and restore
  use after purchase without requiring reinstallation.
- Installation is a browser journey. Remove the guided local installer only
  when its replacement is ready.
- Installation ends with a Try a review button that opens the dashboard's PR
  page. Define that page separately; onboarding does not have its own PR picker.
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
customer-owned GitHub App. This website/billing stack decision does not replace
that dashboard authentication; its future sign-in experience and the connection
between billing identity and installation remain to be designed.

The contact page follows Example Service's experience: name, email, topic, and
message, with a GitHub issue link for reproducible bugs. The website source
contains the form and request handler, with SES delivery and shared DynamoDB
rate limits for the chosen Amplify host. Live delivery still needs deployment
and verification. Send contact messages to `contact@conncastle.com`. Privacy/legal
text, live Clerk configuration, and Stripe integration are not complete.

## First installation journey

Keep the visible setup stages to Install in AWS, Connect accounts, and Try a
review. The public website explains the product before setup starts.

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
when status cannot be fetched. The first owner’s authorization still needs to
be designed before implementation.

Choose the GitHub App’s owner from a dropdown of the authorized personal
account and organizations, rather than a typed organization name. Discovery
authorization and permissions must be defined before implementation: website
sign-in alone does not provide that access, and the customer-owned review App
does not yet exist at this point.

Before approving the implemented AWS handoff, capture the actual AWS
pre-approval screens with the real installer template and completion/Outputs
screens from a development installation. Simulated AWS pages in design
mockups are not evidence of the actual console experience.

| Screen                    | What the user sees                                                                                                                                                                           | Main action                                   | Next destination                                             |
| ------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------- | ------------------------------------------------------------ |
| Public home               | Independent PR reviews using existing provider accounts, customer-owned AWS deployment, free non-commercial use, and $5/licensed GitHub account/month commercial use with no minimum after a no-card trial | Get started                                   | Use declaration                                              |
| Use declaration           | Commercial-use question, the $5/licensed GitHub account/month warning after the trial, or the non-commercial confirmation checkbox                                                                         | Continue                                      | Installation introduction for either plan                    |
| Installation introduction | What will be installed, required AWS permissions, required GitHub access, provider accounts, and the distinction between AWS charges, MAR licensing, and provider usage                      | Continue to AWS                               | AWS browser installation                                     |
| AWS installation          | Account, region, resources, permissions approval, deployment progress, and actionable failures                                                                                               | Approve installation, then Open MAR           | Setup in the customer's installation                         |
| Connect GitHub            | Choose the GitHub App's personal or organization owner, approve App creation, and select authorized repositories                                                                             | Connect GitHub                                | Dashboard sign-in using the newly created customer-owned App |
| Connect reviewers         | Select reviewers and connect their accounts; sensible defaults avoid requiring model configuration during setup                                                                              | Continue                                      | Setup summary                                                |
| Setup summary             | What is connected, what remains incomplete, and free non-commercial, commercial trial, or paid license status                                                                                | Try a review, when required setup is complete | Dashboard PR page; its behavior is deferred                  |

Commercial purchasing follows a two-week free trial rather than being required
before installation or before trying MAR. The free trial covers MAR licensing;
AWS resources and provider usage remain the customer's responsibility.

For commercial use, the 14-day trial starts when the first real review starts.
Before that, setup shows that the trial has not started. The Try a review button
only opens the PR page; it does not start the trial by itself. The dashboard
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

Ask at the start: Will you use MAR for commercial purposes?

Explain alongside the choice: Commercial use costs $5/licensed GitHub account/month after
your 14-day free trial, with no minimum spend. No payment card is required to
try MAR. AWS costs and provider usage are separate.

The free non-commercial route has an explicit checkbox: I confirm that I will
use MAR only for non-commercial purposes. Both routes continue to the same
browser installation. The public website also links to the GitHub source.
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
approved account-management behavior is defined below. Account purpose, GitHub
selections, installation linking and trial storage are implemented; Stripe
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

## Approved website account management

Approved on 2026-10-09 after review of the account-management prototype. This
describes the approved website interface. Account settings, Licensed accounts
and Installations are implemented; Billing and purchase actions remain planned.

Use a persistent application sidebar with Licensed accounts, Billing,
Installations and Account settings. Keep the marketing website's logo, Inter
body font, STIX page headings, warm neutral colors and coral actions. Primary
text and inputs are 16px; supporting text is at least 14px. Table rows are
compact, and row actions have visible button borders and usable touch targets.
On narrow screens, stack table fields without shrinking the text.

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
- **Installations:** List each linked installation and its licensing connection
  status. Disconnect requires confirmation and revokes only that connection.
  Reconnect begins in the affected customer AWS dashboard and repeats automatic
  browser linking; retain billing, GitHub/provider setup and AWS resources.
- **Account settings:** Show the account-wide use declaration, subscription and
  connected installations. Switching to non-commercial requires an explicit
  confirmation that every linked installation will be used non-commercially.
  It cancels future renewal without refunding paid time or removing outstanding
  invoices. Returning to commercial preserves the original trial and payment
  history; it does not silently restart a canceled subscription or reset a
  trial or payment-recovery deadline.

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
- The initial setup entry must be authorized through the customer's AWS
  installation. GitHub dashboard sign-in becomes available after the GitHub
  App exists; the implementation of that initial entry is to be designed later.
- The GitHub App's credentials go directly to the customer's installation.
  App creation and selecting repositories are part of one Connect GitHub stage.
- Provider sign-in happens from the customer's dashboard. Show the account
  identity when the provider exposes it, and distinguish unavailable identity
  information from a failed connection.
- Codex is currently required to combine findings even when it is not selected
  as a reviewer. Explain this requirement beside the connection action.
- Reviewer selection and sign-in must not silently change saved model choices
  or create repository overrides. Exact first-install defaults remain to be
  designed.
- Preserve completed setup when the user leaves and returns. An expired
  connection attempt should be restartable without reinstalling MAR.
- Explain failures at the affected step, with a concrete recovery action.
  Failed AWS installation must not look like successful setup, and retrying
  must not accidentally create another installation.
- Connection success is not proof of remaining provider allowance or a
  successful live review. The setup summary must describe what was checked.
- Try a review navigates to the PR page; clicking it does not itself launch a
  review or claim that the pipeline or webhook has been validated.

## Agreed implementation sequence

Complete one working step before moving farther through setup:

1. Build and deploy the approved public website, including Clerk GitHub/Google
   sign-in, navigation, and actual contact delivery.
2. Design, approve, implement, and verify AWS installation, including permission
   approval, progress, completion, and recovery.
3. Repeat that process for connecting GitHub and reviewer accounts in the
   customer dashboard.
4. Build the dashboard's PR view and review status/recovery experience.
5. Connect Stripe to the agreed trial and license behavior after its remaining
   rules are defined.

Decide the account-to-installation relationship before implementation requires
it; website sign-in alone never grants repository or AWS access.

## What we define next

1. Define AWS installation approval, deployment progress, completion, and
   failure recovery beyond the approved website introduction and handoff.
2. Define the customer dashboard's setup screens, then its PR page and everyday
   navigation.
3. Build and assess a clickable UI using example data before implementing the
   installation and backend changes.

Update behavior, license activation details and definitions, billing-to-installation identity,
and recovery of a lost dashboard address remain to be discussed.
