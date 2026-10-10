# Account management and browser installation plan

Status: account workspace and installation linking deployed and qualified,
2026-10-10. The account-management UI and
[licensing flow](licensing-api.md) are approved. The user clarified that those
approvals stand; no repeated API approval is required.
The account workspace and installation-linking slice are live on the website
and existing development AWS installation;
billing, browser installation and review eligibility remain future steps.
This plan follows the [approved experience](user-experience.md).

## Existing foundation

The public website already uses Next.js on Amplify, Clerk GitHub/Google sign-in,
SSM-backed server credentials, DynamoDB contact rate limits and SES. Its
`/account` now implements the approved account workspace:
Clerk-authorized purpose changes, saved public GitHub selections, filtering
and removal, backed by a dedicated DynamoDB table and conditional account
revisions. The earlier `/get-started` declaration remains a browser preference;
it never overwrites an existing account declaration automatically. Installation
linking now implements the four-call API, explicit browser approval, scoped
Clerk keys, encrypted temporary delivery, customer SecureString storage,
Disconnect/Reconnect and account-wide original trial storage. Stripe billing
and review eligibility are not implemented yet.
Hosted qualification exercised production Clerk sign-in, account purpose,
GitHub-account selection, browser approval, encrypted key delivery, actual
customer SecureString storage, Disconnect/Reconnect and deployed key cleanup.
Reconnect preserved the account, installation identity and original trial
dates, replaced the credential and removed the obsolete private key. Existing
reviewer settings and all five provider connections were preserved.
The customer linking fixture used an owned disposable administrator session;
it did not exercise customer GitHub OAuth sign-in or a new AWS installation.

Customer AWS already has the packaged installer, image import and guarded
update flow, GitHub App manifest onboarding, customer-owned GitHub dashboard
authentication, provider connections, reviewer settings, durable review
admission and the Resume action. Reuse those behaviors. There is no customer
browser-installation bootstrap or license admission gate today.

The GitHub identity fetched before preparation currently contains repository,
head and base identities but not PR author identity. Adding the numeric author
ID and genuine Dependabot identity belongs to deterministic control code; it
does not change reviewer prompts or inputs.

## Architecture and ownership

Keep website pages and HTTP handlers in the existing Amplify application.
Use a dedicated DynamoDB account table for account records, GitHub assignments,
linked installations, pairing attempts and billing operations. Use conditional
writes/transactions for account changes; do not introduce a second vendor
database, another web framework or customer-to-vendor review telemetry.

| Data or authority | Canonical owner |
| --- | --- |
| Website login identity | Clerk |
| Account-wide purpose, selected GitHub IDs, installation association, original trial dates | MAR account records |
| Invoice/payment status, subscription quantity, billing date, cancellation and scheduled reductions | Stripe |
| Installation key creation/verification/revocation | Clerk, with MAR's registered installation/key association |
| AWS permissions, GitHub/provider setup, review artifacts, PR-author identity, admission and Resume history | Customer AWS |

The website stores the minimal derived Stripe projection needed to serve
licensing, including which capacity was actually paid for. It is reconciled
from authoritative Stripe objects, not treated as a second independent billing
ledger. Stripe subscription quantity alone is not proof of payment.

The launch design requires a billing administrator, not a new team-management
product. Bind the initial MAR account to its authenticated Clerk owner; do not
equate GitHub organization membership, a licensed PR author, or a customer
dashboard grant with billing authority. Shared billing administration and
account transfer are not part of the approved screens. Stable MAR account IDs
separate billing state from a user's email or GitHub handle.

Retrieve server secrets from SSM at request time using the website's existing
compute-role pattern. Expand the explicit runtime configuration allowlist and
IAM policy only for the required account table, temporary-delivery KMS key,
Stripe parameters and monitoring resources. Customer license keys use a
separate SSM path; audit every shared task policy so reviewer containers cannot
read them even indirectly.

Use a small scheduled central worker for expired pairing-key cleanup, billing
reconciliation and outage checks/reminders. Requests remain bounded foreground
operations; no background task is left running in Amplify after returning a
response. Durable job state makes retries and repeated emails measurable.

## Delivery order

Complete and verify one working slice at a time. A completed slice is not
permission to commit, deploy or launch a paid service. Obtain request-specific
authorization when publication is needed. Preserve the existing working
installation and CLI until its browser replacement is qualified.

| Step | Build | Completion evidence |
| --- | --- | --- |
| 1. Record approved interface (complete) | Document the agreed four-call licensing flow and data boundary | Existing user approval; routine implementation detail requires qualification, not another approval |
| 2. Account workspace (deployed and qualified) | Implement the approved sidebar, account-purpose persistence, public GitHub lookup, compact account table/filter and real selected-account storage | Real Clerk authorization, cross-account rejection, keyboard/mobile behavior and public/missing email; no simulated payments or connection status |
| 3. Installation linking (deployed and qualified) | Implement browser approval, private key claim, save-before-verification, Disconnect/Reconnect and account-wide trial storage | Link an existing development installation; lost-response/expiry/concurrency tests; reconnect retains setup, ledger and trial; sign-out does not disconnect |
| 4. Browser AWS installation | Resolve initial-owner authorization, then package a customer-hosted installer and deployment role; launch from CloudFormation; authenticated progress, completion and restart | Actual AWS approval/Outputs captures; no vendor AWS access; installation and retry reuse the intended stacks/resources; existing image/capacity checks preserved |
| 5. Connect accounts | Implement the approved GitHub-owner chooser after authorizing discovery; reuse manifest exchange, GitHub dashboard login and provider sign-in | Real personal/org ownership discovery and GitHub approval; credentials delivered directly to customer AWS; interrupted setup resumes without new Apps or overrides |
| 6. PR dashboard | Design/approve the deferred PR page, then implement it; Try a review navigates there | Explicit user actions, real repository/PR scope, visible review status/failures and existing Resume behavior; clicking navigation alone starts nothing |
| 7. Commercial billing | Implement the approved account UI's purchase, additions/replacements/removals, portal, renewal recovery and purpose switching | Stripe test-mode qualification of amounts, paid capacity, recovery deadlines, cancellations and concurrent/boundary cases below |
| 8. Review eligibility and operations | Check licensing in customer AWS before new agent work and on Resume; add central outage detection and repeating owner email | Real blocked GitHub Check → purchase/reconnect → explicit Resume with completed work preserved; outage grace and notifications demonstrated |

The existing authenticated development dashboard lets linking and billing be
qualified without waiting for a new AWS installation or pretending initial
bootstrap authorization exists. Build account pages incrementally: an
unimplemented action must be unavailable with an honest explanation, never a
button that simulates successful billing or connection.

Release distribution is a browser-installation prerequisite: current private
GitHub/GHCR release access requires operator credentials. The new installer
cannot borrow or embed those credentials. Qualify a versioned, checksum/digest
verified distribution path suitable for customers before enabling the public
AWS handoff; publishing those artifacts requires explicit authorization.

Commercial pricing copy changes to the approved account-based definition when
the real account interface is implemented. Licensing does not introduce a new
review prompt, reviewer tool or vendor-access token into an agent container.

## Billing implementation and qualification

Use one Stripe monthly USD price of $5 and native subscription quantities;
paid GitHub-account assignments follow the account ledger. The MAR no-card
trial stays in the account record and never creates a charge automatically.
The website uses Stripe Checkout for an explicit first purchase and the billing
portal for payment details/invoices. Do not enable portal quantity changes that
would bypass named-account assignment and confirmation.

For an addition beyond paid capacity, retrieve the current subscription,
preview the actual Stripe proration, and bind a short-lived server quote to
the account revision, numeric GitHub ID, quantity, billing period, currency
and proration timestamp. Confirming with changed inputs or a different period
requires a fresh quote. Pass the same proration timestamp when applying it.
Use `payment_behavior=pending_if_incomplete` and
`proration_behavior=always_invoice`; preserve the billing anchor. Keep the
proposed account pending until authoritative payment and capacity are verified.

Removing an assignment changes the central assignment immediately, keeps
already-paid capacity reusable through its period, and sets the next renewal
quantity through a native Stripe subscription schedule without proration or
credit. Every successful replacement/addition updates that future quantity.
Scheduled quantity and paid capacity are different facts; do not shrink usable
paid capacity merely because the next renewal was reduced.

Stripe documents that a schedule phase transition discards a pending upgrade
and voids its invoice. Reconcile the actual invoice/update state before any
grant; an interrupted unpaid operation does not turn into a paid seat. If its
quote/period has expired, show a fresh quote for explicit confirmation. Do not
retry it silently at a new price. Native schedule behavior must be qualified
with test clocks before this approach is called ready.

Persist each billing operation and its Stripe object IDs before acknowledging
success. Serialize account mutations with conditional account revisions and
recoverable operation ownership. Use stable random Stripe idempotency keys;
reconcile ambiguous responses before retrying. Stripe may prune idempotency
keys after 24 hours, so a persistent operation record must prevent an old
purchase from being submitted again as a new charge.

Verify webhook signatures against the raw request body. Durably record event
IDs; duplicate/out-of-order events retrieve current Stripe state rather than
overwriting a newer projection with older payloads. A checkout redirect, client
success query string, event arrival order or unpaid subscription quantity is
not authority to grant access. Periodic reconciliation repairs missed events;
failures remain visible and stale/unknown billing data cannot fabricate denial.

The failed-renewal deadline is anchored once to the unpaid renewal period, not
to each retry or webhook receipt. Preserve existing covered access for 14 days;
an initial purchase or added seat gets no unpaid grace. Successful verified
payment restores eligibility without resetting trial/history. Cancellation
and account-purpose changes follow the already approved account-wide behavior.

Required Stripe test-mode cases:

- Initial purchase success, failure and extra authentication; no premature grant.
- Paid addition quote equals charge; double click, lost API response and changed username/quantity/period do not duplicate charges or use a stale quote.
- Remove and reuse paid capacity for $0; cancel removal before renewal; add beyond capacity after scheduling a reduction.
- Concurrent tabs and installation actions; renewal while an upgrade is pending; application crash after payment but before assignment; no unexpected refund/credit.
- Zero selected accounts, next-cycle quantity, canceled renewal and restored renewal; retained paid time does not depend on table filtering.
- Failed renewal, repeated retries, exact 14-day expiry and later verified recovery; adding capacity during recovery cannot use unpaid time as a paid grant.
- Switch to non-commercial and back; no trial reset, hidden renewal restart, invoice erasure or cross-account change.
- Duplicate/out-of-order/missed webhooks; forged events and unauthorized portal/purchase requests fail at the public boundary.

Tax configuration, seller/payment account setup and final source-available
license terms are release dependencies, not changes to the approved $5/no-minimum
pricing. Configure them before accepting live commercial payments; do not
invent legal terms or claim live billing is ready from test-mode results.

## Customer-side admission and recovery

Reuse `internal/cloudstage/admission.go`, preparation and the existing
`internal/reviewprogress` recovery path. Fetch author identity from GitHub with
the same trusted PR identity query. Do not bill the person pushing a commit or
pressing Resume instead of the PR author. Verify the genuine Dependabot identity
locally; labels or a similar username are insufficient.

Duplicate/no-diff deliveries remain no-ops. License denial must create a
recoverable Check before any paid agent task, with a plain reason and links to
website account management or customer dashboard Reconnect. Preserve review
admission/checkpoint state so resolving a license failure allows the same
logical review to proceed rather than treating it as an already-reviewed head.
Do not build a second queue or parallel recovery mechanism.

For first trial activation, wait until a genuine prepared review has changes,
persist its start time, then call trial-start from a trusted control step
immediately before agent work. A previously authorized installation caught in
an outage proceeds under grace and retains that time for delivery on recovery.
The earliest reported commercial start is shared across installations; a
late report may move dates earlier but can never restart or extend the trial.
Preparation and licensing control may share immutable run references,
but reviewer containers receive neither license keys nor the GitHub-user
ledger. No-diff and synthetic infrastructure runs do not consume trial time.

New reviews and Resume fetch current licensing with a bounded client timeout.
Store the last valid license and explicit denial locally for the approved
outage behavior. Already authorized installations continue during service
outage; prior explicit denials are not cleared by a timeout. Keep an outage,
revocation, expired trial, missing seat and unpaid renewal distinct in the
dashboard and GitHub Check. Running reviews are not terminated by a later
licensing decision.

Monitor an authenticated synthetic license fetch through the deployed public
host, Clerk verification and the account store, alongside pairing/billing
errors and reconciliation age. A central incident record records first email
and the last successful reminder; check it on a schedule and send another every
six hours until recovery. Test sustained failure and recovery, including SES
failure; a one-time alarm transition is insufficient. Synthetic records never
contain customer PR/repository data and do not create customer subscriptions.

## Decisions and external prerequisites

Ask the user one material decision at a time, after preparing a concrete
proposal. Do not reopen agreed pricing, honor-system purpose, per-GitHub-account
seats, proration, multiple AWS installations or the approved account layout.

1. **Next work, before browser-installer implementation:** Choose initial owner authorization, including secure return/recovery before the GitHub App exists; no CloudFormation output or preview flag may be assumed to be authentication.
2. **Before the GitHub owner chooser:** Review how personal/organization discovery is authorized before the customer App exists; preserve credentials going directly to customer AWS.
3. **Before PR-dashboard work:** Design the PR page's scope, navigation and actions; account-table approval does not approve an undesigned PR page.
4. **Before public paid launch:** Review final commercial-use terms and configure the dedicated Stripe live account/tax settings.

Also verify provider API-key enablement/quotas in the dedicated Clerk
development application and prepare isolated Stripe test configuration. Secret
configuration belongs in `.agent-layer/.env` or protected deployment parameters,
not chat, dispatch prompts, command arguments or tracked files. Missing access
is an explicit prerequisite; do not borrow another product's credentials.

## Validation and publication

Use targeted public-boundary tests for changed behavior, then the repository's
required checks for the final candidate. Exercise the real browser UI with
Clerk and Stripe test mode; qualify the public Amplify runtime because a local
Next.js build is not evidence of hosted compatibility. Exercise real AWS
pre-approval, customer-owned deployment and provider connections in development.

When code is ready and publication is authorized, deploy the local candidate
before ship-pr so the PR exercises that candidate. Run the real PR, then record
the retrospective with process-step rows and a column for each review run.
Fix substantive system/recovery defects; improving agent finding quality is
not this work's objective. Current upstream bundled CLI qualification and all
required PR checks still apply. Agents never apply `bypass-cli-upgrade`.

## Verified references

- Clerk [API keys](https://clerk.com/docs/guides/development/machine-auth/api-keys): server-issued scopes/claims, identity binding, feature enablement and usage limits; installed SDK includes the required operations. Its secret-retrieval documentation conflicts, so pairing uses a temporary encrypted creation result rather than depending on retrieval.
- Stripe [pending updates](https://docs.stripe.com/billing/subscriptions/pending-updates), [prorations](https://docs.stripe.com/billing/subscriptions/prorations), [invoice preview](https://docs.stripe.com/api/invoices/create_preview) and [subscription schedules](https://docs.stripe.com/billing/subscriptions/subscription-schedules): payment-gated upgrades, consistent quotes, future quantities and phase-transition behavior.
- Stripe [webhooks](https://docs.stripe.com/webhooks) and [idempotent requests](https://docs.stripe.com/api/idempotent_requests): signature verification, duplicate/out-of-order delivery and bounded idempotency retention.
- AWS [CloudFormation quick-create links](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-create-stacks-quick-create-links.html): browser approval with prefilled non-secret parameters; this does not authorize the first owner in the new application.

These establish available provider mechanisms. They do not establish that the
MAR integration, billing races or browser bootstrap have been implemented or
qualified; those are explicit completion gates above.
