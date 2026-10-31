# Account management and browser installation plan

Status: plan reviewed against local `main` at `c25aaef`, including merged PRs
#63–#70. Account workspace and installation linking were deployed and qualified
on 2026-10-10. The subsequent browser-installer candidate and per-installation
use changes were deployed experimentally on 2026-10-16; hosted private downloads
and the guarded update of the existing development installation were verified.
The website login, Home and installation-form design is now approved following
annotation review, alongside the existing [licensing flow](licensing-api.md).
The approved onboarding, account-loading and error-feedback refinements were
deployed through Amplify on 2026-10-16. A fresh browser-driven AWS installation
still requires live qualification. Billing and review eligibility remain future
steps.
The experimental interface-3 revision was qualified through a fresh AWS bootstrap
on 2026-10-18 using an isolated operator download grant. Administrator verification,
private artifact caching, endpoint creation, protected progress, customer-hosted
organization lookup and cache recovery after grant removal passed. Normal signed-in
website issuance and renewal, GitHub App creation, owner OAuth, provider/account
linking and full installation completion remain separate unqualified steps. See
[browser installation](browser-installation.md) for the exact scope.
This plan follows the [approved experience](user-experience.md).
This review verifies repository state, not current live AWS, Clerk or Stripe
readiness; recheck those dependencies during the relevant qualification slice.

## Existing foundation

The public website already uses Next.js on Amplify, Clerk GitHub/Google sign-in,
SSM-backed server credentials, DynamoDB contact rate limits and SES. Its
`/account` now implements the approved account workspace:
Clerk-authorized purpose changes, saved public GitHub selections, filtering
and removal, backed by a dedicated DynamoDB table and conditional account
revisions. The local 2026-10-16 revision moves use declarations to individual
installation records in DynamoDB. `/get-started` redirects to `/install`; the
installation form asks once and reserves its opaque identity and declaration
atomically with download authorization. It hands that identity to customer AWS,
which retains it for linking. Legacy account declarations are copied once onto
legacy installation records using conditional writes; explicit installation
choices take precedence. The experimental deployment verified private download
authorization and an update of the existing development installation; it did
not qualify a fresh AWS deployment. Installation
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

Customer AWS has browser installation, image import and the independent guarded
update flow, GitHub App manifest onboarding, customer-owned GitHub dashboard
authentication, provider connections, reviewer settings, durable review
admission and the Resume action. Reuse those behaviors. The browser-installation
candidate adds the bootstrap described in [browser installation](browser-installation.md);
its experimental distribution is deployed, while fresh installation remains
unqualified.
There is no license admission gate today.

Recent merges also provide Lambda preparation with bounded Fargate fallback,
early ECS completion, independent normalization and combination agent settings,
automatic provider model catalogs and bounded diagnostic-write recovery. Reuse
their current runtime, lifecycle and evidence paths rather than recreating them
for browser installation. Normalization and combination each require their
selected provider's connection; Codex is the legacy/default choice, not a
mandatory provider. Catalog refresh runs in customer AWS and must preserve
saved settings and repository inheritance; discovery is not proof of allowance
or entitlement. See [architecture](architecture.md),
[provider setup](installation.md#connect-reviewer-accounts) and
[stage inputs](container-stages.md).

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
| Per-installation use, selected GitHub IDs/public profiles, installation association, original trial dates; limited installed-account display metadata and dashboard origin | MAR account records |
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

Complete and verify one working slice at a time. Apply the user's active
commit/deployment/release authorization; a local qualification result does not
itself authorize publication or a paid launch. Preserve existing installations
and their history while qualifying browser installation and upgrades. The public
MAR CLI is retired; no delivery step relies on it. The plan itself does not
authorize installation changes or deployment.

| Step | Build | Completion evidence |
| --- | --- | --- |
| 1. Record approved interface (complete) | Document the agreed four-call licensing flow and data boundary | Existing user approval; routine implementation detail requires qualification, not another approval |
| 2. Account workspace (deployed and qualified) | Implement the approved sidebar, account-purpose persistence, public GitHub lookup, compact account table/filter and real selected-account storage | Real Clerk authorization, cross-account rejection, keyboard/mobile behavior and public/missing email; no simulated payments or connection status |
| 3. Installation linking (deployed and qualified) | Implement browser approval, private key claim, save-before-verification, Disconnect/Reconnect and account-wide trial storage | Link an existing development installation; lost-response/expiry/concurrency tests; reconnect retains setup, ledger and trial; sign-out does not disconnect |
| 4. Browser AWS installation | Establish permanent customer endpoints and the intended administrator through AWS approval; support customer-hosted progress and secure App setup before completing deployment | Actual AWS approval/Outputs captures; no vendor AWS access; wrong-account/first-visitor rejection; retry and completion preserve endpoints, resources and capacity safeguards |
| 5. Connect accounts | Choose a personal App owner or look up an organization by name in customer AWS; reuse manifest exchange, GitHub dashboard login, independent stage selections, provider sign-in and catalogs | GitHub verifies creation permission; credentials delivered directly to customer AWS; retries preserve App identity, saved choices and inheritance; readiness includes each selected stage provider |
| 6. PR dashboard | Design/approve the deferred PR page, then implement it; Try a review navigates there | Explicit user actions, real repository/PR scope, visible review status/failures and existing Resume behavior; clicking navigation alone starts nothing |
| 7. Commercial billing | Implement the approved account UI's purchase, additions/replacements/removals, portal, renewal recovery and purpose switching | Stripe test-mode qualification of amounts, paid capacity, recovery deadlines, cancellations and concurrent/boundary cases below |
| 8. Review eligibility and operations | Check licensing in customer AWS before new agent work and on Resume; add central outage detection and repeating owner email | Real blocked GitHub Check → purchase/reconnect → explicit Resume with completed work preserved; outage grace and notifications demonstrated |

The existing authenticated development dashboard lets linking and billing be
qualified without waiting for a new AWS installation or pretending initial
bootstrap authorization exists. Build account pages incrementally: an
unimplemented action must be unavailable with an honest explanation, never a
button that simulates successful billing or connection.

The distribution direction is ECR Public for official digest-pinned release
images, superseding the private-image direction approved on 2026-10-16.
Interface5 delivers a checksum-pinned worker and small original `release.json`
through the existing Clerk-authorized download ledger. Image layers travel
as payload-free bases from ECR Public to customer-owned regional ECR; the
customer worker adds pinned native review tools from official providers. The ledger
records MAR account, release and request time. The installation record saves
the selected public GitHub administrator, AWS account ID, region and original
start time for display and continuation. Those selections do not prove the
actual deployment destination, installation success or review usage.

Cache verified worker and release metadata in customer AWS before interactive
setup so download expiry does not interrupt it. Do not introduce another login,
permanent vendor credential in customer AWS, or repository/review telemetry.
The non-secret starter describes the approved AWS resources without granting
worker/metadata download access. Public image access does not grant a commercial
license or replace account, administrator and setup authorization controls.

Current source accepts only interface5, with no archive or old-interface fallback.
Publication requires verified vendor identity/alias/permissions, payload-free
public bases and exact-worker customer-AWS native acquisition qualification. Live handoff and cutover
also require qualification and an inventory of saved pins and in-flight setups;
unsupported records must not be silently repinned or deleted. See
[ecr-public-distribution.md](ecr-public-distribution.md) for the current protocol,
blockers, protected accounts and cutover requirements. Historical private
packages and recovery artifacts remain preserved.

Commercial pricing copy changes to the approved account-based definition when
the real account interface is implemented. Licensing does not introduce a new
review prompt, reviewer tool or vendor-access token into an agent container.

## Approved installation flow and privacy boundary

These decisions were approved on 2026-10-11; they are not outstanding questions.

1. Before AWS approval, confirm the intended initial GitHub administrator's
   public profile and numeric ID. Include that ID in the AWS-approved parameters;
   customer AWS records it and preserves it through setup and retries. A later
   username lookup must not change who owns the installation. Opening the setup
   link first cannot claim administration. Public profile resolution requires
   no GitHub authorization; keep this setup selection out of the vendor account
   ledger and logs rather than introducing another retained GitHub association.
2. The initial AWS deployment establishes the permanent dashboard and webhook
   endpoints and the resources needed for GitHub setup. Preserve those endpoint
   resources when completing deployment; no temporary URL migration or second
   App registration is part of the journey.
3. In customer-hosted setup, choose a personal App owner or look up an
   organization by name and confirm its public profile. GitHub verifies the
   user's creation/installation permission. An organization lookup is not an
   authorization check, and the existing user-only lookup needs explicit org
   support. Do not add vendor organization-membership discovery or require a
   GitHub connection to the website account.
4. Create the customer-owned GitHub App with the permanent webhook, manifest,
   sign-in and installation callback addresses. Its credentials return directly
   to customer AWS. Sign in through that App and verify the authenticated numeric
   ID against the recorded administrator before granting dashboard administration
   or allowing privileged setup controls. No temporary website-login handoff.
5. Complete the review infrastructure behind those endpoints, connect the
   selected reviewers and stage providers, and connect the MAR billing account
   through the existing approved linking flow. Make incomplete requirements
   visible; reviews remain unavailable until required setup is ready. Try a
   review still navigates to the separately designed PR page and starts nothing.

Customer AWS owns GitHub authentication, App/provider credentials, repository
access, PR identity and review execution. Central services own the website
account, billing and licensing state and explicitly selected licensed GitHub
profiles/IDs. They receive no organization roster or customer code/PR/review
activity. Optional GitHub website sign-in remains a Clerk login choice, with no
organization-read requirement. AI providers still receive the material their
agents process; customer-hosting is not a claim that code never leaves AWS.

After App installation, customer AWS reports the installed GitHub account's
numeric ID, login and type, plus its public dashboard origin for direct access.
The [licensing API boundary](licensing-api.md#installation-display-metadata)
defines the scoped authenticated request, updates, retries and reconnect behavior.
The App owner and setup administrator remain distinct from the installed account;
these display details confer no GitHub access and do not trigger commercial use.
Anonymous pairing requests and free-text labels do not establish installed identity.

After building the flow, add a brief **Data ownership and privacy** section to
the single-page marketing website. Enumerate actual vendor-held account/billing
data, selected licensed GitHub profiles/IDs, limited installation metadata and
licensing/trial state; explain what remains in customer AWS and what goes to AI
providers. Include normal sign-in/contact information and network IP/timing
metadata so the summary does not imply zero data collection. Match the shipped
API and Clerk/Stripe boundaries. This is deferred website work, not permission
to publish claims about unimplemented reporting or billing now.

## Browser-installer implementation and qualification

Implement steps 4–5 together where needed for the approved ordering, retaining
the three visible stages Install in AWS, Connect accounts and Try a review.
Use existing code boundaries:

| Area | Reuse | Required adaptation/evidence |
| --- | --- | --- |
| Release packaging and install safety | `scripts/package-release.mjs`, `internal/install/`, `infrastructure/lib/release.ts` | Customer-accessible versioned bootstrap/images; verified source/destination digests; account/region/ownership and release checks; no borrowed credentials |
| Endpoints and phased infrastructure | `infrastructure/lib/stack.ts`, `cmd/management/main.go` | Bootstrap-capable handlers and explicit resource ownership; identical URLs before/after completion and retry; no replacement of existing customer endpoints/storage/workflow identities |
| GitHub setup and administrator binding | `internal/githubonboarding/`, `internal/management/config.go`, `internal/management/handler.go` | Freeze approved numeric administrator; bounded, one-time App exchange; wrong user/replay/race rejection; final callback addresses; GitHub permission verification |
| Progress and recovery | Independent browser lifecycle and customer-owned durable storage | Customer AWS owns deployment progress after the browser closes; idempotent restart joins the intended release/attempt and retains App credentials and completed steps |
| Reviewer and stage readiness | `internal/management/readiness.go`, `internal/reviewsettings/`, `internal/modelcatalog/` | Enabled reviewers plus selected normalizer/combiner providers; real catalog errors/staleness visible; preserve saved choices, overrides and inheritance |

The current endpoints belong to the full `MultiAgentReviewer` application;
they are not an independent setup facade. The original management startup required
the auth table and Codex workflow, and the webhook referenced the full review
machine/deployment. The local candidate derives an endpoint-only template,
adds bootstrap runtime behavior and uses separate customer-owned build phases;
it does not call a long CLI coordinator from an HTTP request. Preserve final resource and
Function URL identities through the bootstrap-to-complete transition. Demonstrate
the change with synthesized templates/change sets before real installation;
do not weaken `internal/install/update.go` safety checks to accommodate removals
or unproven replacements. Keep existing-installation migration distinct from a
fresh install and prove the existing development installation remains usable.

Before GitHub sign-in exists, expose only the narrowly scoped App-onboarding
exchange authorized by the AWS-created attempt, including its bounded owner
lookup/selection and safe read-only setup status. Enforce attempt binding,
expiration, replay and conflict checks; a generic Outputs link, guessed URL or
preview cookie grants no authority to replace configuration, read secrets or
control deployment. If setup expires or the browser state is lost, recovery
must rely on AWS authority or the already configured App and cannot reset the
intended administrator or create a duplicate App. New onboarding requests now carry the frozen numeric administrator and selected
owner identity; configuration does not re-resolve the administrator handle.
Requests without positive numeric owner and administrator IDs are rejected;
mutable usernames cannot authorize conversion or installation recovery.

Retain preflight checks before substantial deployment: current fresh installs
need 10 available unreserved Lambda concurrency slots, and native reviewer
capacity must cover the configured parallel workload. No default function has a
positive reservation; background status work queues and other account functions
share capacity. A quota increase is optional for throughput. Retain image/platform validation,
resource ownership and exact-release recovery. Show actionable capacity failures
and preserve completed work; do not describe an unsubmitted quota increase as
pending approval or successful installation.

Qualification must exercise the real customer-hosted HTTP/AWS boundaries:

- AWS approval and actual Outputs screens; no vendor AWS role or secret URLs in analytics.
- Same dashboard/webhook addresses through bootstrap, completion, retries and update; real App callbacks reach customer AWS.
- Intended administrator succeeds; a first visitor, wrong GitHub user, renamed/reassigned username, replayed attempt and concurrent replacement cannot claim ownership.
- Personal and organization lookup, not-found/rate-limit/unavailable failures, denied GitHub permission and interrupted manifest/installation callbacks.
- Lost browser state and ambiguous/lost service responses resume the same release/App/installation without overwriting private settings or duplicating work.
- CloudFormation failure, quota/image failure and partial assets/application update remain visible with exact-release recovery; setup cannot start a review while incomplete.
- Existing connection, inheritance and independent stage choices survive; provider/catalog failure is distinct from missing configuration or remaining allowance.

Use the independent browser update lifecycle: pause new admission (including
connection and catalog work), let active work finish without force-stopping it,
verify independent backups and guard both stack plans before either mutation.
Retain and coalesce incoming requests durably and replay the latest eligible
PR work after reopening. Progress/recovery stays usable while ordinary
Management admission is paused. Support safe cancellation before apply,
same-target apply resume and checks-only verification retry. Never roll back
over live data. See [browser updates](browser-upgrades.md) for the implemented
contract and qualification limits.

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
is explicit in Billing; installation-purpose changes retain the shared subscription,
selected accounts and original trial, and never affect another installation.

Required Stripe test-mode cases:

- Initial purchase success, failure and extra authentication; no premature grant.
- Paid addition quote equals charge; double click, lost API response and changed username/quantity/period do not duplicate charges or use a stale quote.
- Remove and reuse paid capacity for $0; cancel removal before renewal; add beyond capacity after scheduling a reduction.
- Concurrent tabs and installation actions; renewal while an upgrade is pending; application crash after payment but before assignment; no unexpected refund/credit.
- Zero selected accounts, next-cycle quantity, canceled renewal and restored renewal; retained paid time does not depend on table filtering.
- Failed renewal, repeated retries, exact 14-day expiry and later verified recovery; adding capacity during recovery cannot use unpaid time as a paid grant.
- Switch one installation to non-commercial and back; other installations, shared seats/subscription, original trial and invoices remain unchanged. Stale edits and another account’s installation IDs are rejected.
- Duplicate/out-of-order/missed webhooks; forged events and unauthorized portal/purchase requests fail at the public boundary.

Tax configuration, seller/payment account setup and final source-available
license terms are release dependencies, not changes to the approved $5/no-minimum
pricing. Configure them before accepting live commercial payments; do not
invent legal terms or claim live billing is ready from test-mode results.

## Customer-side admission and recovery

Reuse `internal/cloudstage/admission.go`, preparation and the existing
`internal/reviewprogress` and `internal/recovery` paths. Fetch author identity from GitHub with
the same trusted PR identity query. Do not bill the person pushing a commit or
pressing Resume instead of the PR author. Verify the genuine Dependabot identity
locally; labels or a similar username are insufficient.

Duplicate/no-diff deliveries remain no-ops. License denial must create a
recoverable Check before any paid agent task, with a plain reason and links to
website account management or customer dashboard Reconnect. Preserve review
admission/checkpoint state so resolving a license failure allows the same
logical review to proceed rather than treating it as an already-reviewed head.
Do not build a second queue or parallel recovery mechanism.

Current recovery generations skip admission and preparation and enter the
reviewer/stage workflow directly (`infrastructure/lib/stack.ts`, `RecoveryMode`).
A licensing check only in admission or preparation would therefore miss Resume.
Insert a narrowly authorized trusted license-control boundary after a genuine
prepared run exists and before any agent work, and on every Resume before
unfinished review, normalization or combination work. Establish the existing
prepared run/recovery root before returning a recoverable licensing denial:
today `internal/recovery/controller.go` requires that root. Test blocked Check
→ purchase/reconnect → Resume on the same logical review, without duplicate-head
rejection or replaying completed work. Dashboard permission uses the clicking
sender; licensing uses the frozen PR author, never that sender.

Management currently owns the license SSM access. Shared trusted ECS stages,
including fallback preparation, and provider tasks explicitly deny reads of
`/multi-agent-reviewer/license/*` and recursive Parameter Store reads. Give the
trusted licensing-control path only the required access; preserve those denies
for agent/task roles instead of widening shared policies. Admission/Lambda
preparation and the current dashboard review-authorizer are not already license
checks. Keep keys and the licensing ledger outside agent input and artifacts.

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

Initial administrator authorization, installation ordering, organization lookup
and the vendor data boundary are settled above. Do not reopen them as setup
questions. Publication access, safe phased resource ownership and real AWS
qualification are implementation/external readiness gates, not evidence that
the browser installer is already built.

1. **Before PR-dashboard work:** Design the PR page's scope, navigation and actions; account-table approval does not approve an undesigned PR page.
2. **Before public paid launch:** Review final commercial-use terms and configure the dedicated Stripe live account/tax settings.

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

## Implementation handoff

The local candidate implements browser installation and the GitHub/provider setup needed to make
it usable (steps 4–5), pending review and live qualification. Do not implement Stripe, licensing admission, a new PR
dashboard or marketing privacy copy in that first slice. Keep the latter work
in this plan instead of dropping it when the installer is complete.

First inspect release packaging and synthesize the bootstrap-to-complete
resource transition. Resolve artifact access and prove endpoint preservation
before enabling the website's real AWS handoff. Then implement durable customer
setup and numeric administrator binding, adapt GitHub onboarding, reuse stage
readiness/catalogs, and qualify a disposable new installation plus preservation
of the existing one. Runtime defaults already exist in
`internal/reviewsettings/settings.go`; reuse them and saved values without
silently inventing an onboarding roster or overriding customer choices.

Use the existing guided setup/step-navigation design. Capture actual AWS
approval/Outputs and review any substantive departure from the approved screens
before presenting it as ready. Keep a temporary tracker with the exact release,
phase/resource identities, qualification evidence and remaining work. The plan
is ready to guide implementation; publication and live-install readiness still
require the evidence and external prerequisites described above.

## Verified references

- Clerk [API keys](https://clerk.com/docs/guides/development/machine-auth/api-keys): server-issued scopes/claims, identity binding, feature enablement and usage limits; installed SDK includes the required operations. Its secret-retrieval documentation conflicts, so pairing uses a temporary encrypted creation result rather than depending on retrieval.
- Stripe [pending updates](https://docs.stripe.com/billing/subscriptions/pending-updates), [prorations](https://docs.stripe.com/billing/subscriptions/prorations), [invoice preview](https://docs.stripe.com/api/invoices/create_preview) and [subscription schedules](https://docs.stripe.com/billing/subscriptions/subscription-schedules): payment-gated upgrades, consistent quotes, future quantities and phase-transition behavior.
- Stripe [webhooks](https://docs.stripe.com/webhooks) and [idempotent requests](https://docs.stripe.com/api/idempotent_requests): signature verification, duplicate/out-of-order delivery and bounded idempotency retention.
- AWS [CloudFormation quick-create links](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-create-stacks-quick-create-links.html): browser approval with prefilled non-secret parameters; this does not authorize the first owner in the new application.
- AWS [Lambda function URLs](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html): retain the actual URL resources through installation completion; deleting/replacing them is not an address-preserving migration.
- GitHub [App manifests](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest) and [App webhook configuration](https://docs.github.com/en/rest/apps/webhooks): final callback/webhook addresses can be supplied at creation; later webhook updates use the customer's App identity.

These establish available provider mechanisms. They do not establish that the
MAR integration, billing races or browser bootstrap have been implemented or
qualified; those are explicit completion gates above.
