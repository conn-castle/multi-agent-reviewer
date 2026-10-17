# Customer-installation licensing API

Status: installation linking and original trial storage are deployed and
qualified, as recorded in the [account and installation plan](account-and-installation-plan.md).
Stripe access states and customer-side review admission remain future work;
their payment, outage-grace and admission paths still require qualification.

The licensing flow was approved on 2026-10-09. The user clarified that the existing
approvals stand; writing this specification does not create a new approval
gate. The account-management UI and commercial policies are approved in
[User experience design](user-experience.md). Implementation sequencing is in
[Account and installation plan](account-and-installation-plan.md).

## What crosses the boundary

The installation makes four kinds of outbound HTTPS request to
`https://multiagentreviewer.com`. Our website gets no AWS role and makes no
inbound connection to customer AWS.

| Operation | Installation sends | Our service returns |
| --- | --- | --- |
| `POST /api/installation-links` | Random installation ID; optional display label | Approval URL containing the short-lived code, attempt ID, expiration, polling interval, and a separate private claim secret |
| `POST /api/installation-links/{link_id}/claim` | The private claim secret in the Authorization header; no body | Pending, denied, expired, or the approved installation key |
| `GET /api/license` | Installation key in the Authorization header; no body | Account ID, this installation’s commercial/non-commercial declaration, access state, relevant deadlines, and licensed numeric GitHub account IDs when assignments apply |
| `POST /api/license/trial-start` | Installation key, random idempotency key and first commercial review's start time | The same license response, with the account's original trial dates |

No `/v1` prefix, custom OAuth service, pairing-completion endpoint, or per-PR
licensing request is needed. Clerk authenticates website users and manages
installation keys. Our backend supplies the approval flow and license state.

Source code, repository names, PR numbers/content, commit hashes, reviews,
organization rosters, AWS account numbers/credentials, and provider credentials
are not sent. Eligibility is decided inside customer AWS using the PR author's
numeric GitHub ID. The public GitHub usernames/profiles selected by a billing
administrator are separate website data, not a report of PR activity.

Clarified and approved on 2026-10-11: installation and licensing require no
vendor GitHub connection or organization-membership permission. Optional GitHub
website sign-in remains a Clerk login choice. App authentication, credentials,
repository access and organization lookup during setup belong to customer AWS.

One metadata extension is approved but not implemented in the four operations
above: after GitHub App installation, customer AWS may report the installed
personal or organization account's numeric ID, login and type (`User` or
`Organization`) for installation display. This is not an organization roster,
PR-author report, commercial-use test or vendor GitHub access grant. App
ownership and installation-account identity are distinct. Bind reporting to
the existing authenticated MAR installation association, define its bounded
request/update/retry and reconnect behavior when implementing it, and review
the exact request contract against this permitted field set. Anonymous linking
input and the free-text display label do not establish installed-account identity.
Current installation keys have only `license:read` and `license:trial-start`;
do not silently reinterpret those scopes as a metadata-write permission.

Network infrastructure necessarily observes request IP addresses and timing.
Admission and Resume cause license requests, so their timing can reveal when an
installation is active; requests contain no PR identity. No periodic review
telemetry or usage-upload endpoint is proposed.

## Start a connection

An authorized installation owner chooses Connect or Reconnect in the customer
dashboard. Its backend generates and persists a random installation ID once;
it is not an AWS or GitHub installation ID. Reinstallation recovery must retain
that ID with the installation's private settings.

Request:

```http
POST /api/installation-links
Content-Type: application/json
```

```json
{
  "installation_id": "e05015a7-3853-457d-bd7c-093c08c92191",
  "label": "Production"
}
```

`label` is optional, limited to 80 characters, and chosen by the owner; it is
never populated automatically from repository or AWS identifiers. Anonymous
creation is rate-limited. An installation ID alone grants no authority to
approve, claim, replace a connection, or disclose its billing account.

Response, HTTP 201:

```json
{
  "link_id": "5920965c-2ff7-4b42-991f-bb7fb7aefea5",
  "approval_url": "https://multiagentreviewer.com/connect?code=0123456789abcdef0123456789abcdef",
  "expires_at": "2026-10-09T17:15:00Z",
  "poll_interval_seconds": 2,
  "claim_secret": "<private random secret>"
}
```

The response is illustrative; the secret is not a real credential. Attempts
expire after 15 minutes. The code opens the confirmation page and can be entered
manually as a fallback; it is not the secret that claims the key. The backend
persists `link_id` and `claim_secret` privately and returns only the approval
URL and safe status to the browser.

Opening the URL or signing in approves nothing. A Clerk-authenticated billing
administrator sees the installation label, the selected MAR account and the installation’s saved use
declaration, then explicitly confirms Connect. The account itself has no current
use declaration. An undeclared manually installed instance chooses its use on
this approval screen; a declaration already saved during browser installation
is displayed without another question or checkbox. Approval requires a protected
POST and is bound to this attempt. Approve and Decline send the `link_id` shown
in that tab; the server rejects a mismatch with its protected approval cookie
before changing either attempt. Opening another connection in a separate tab
therefore cannot approve or decline a different installation inadvertently.
Reconnection must select the installation's existing MAR account; moving it to
a different billing account is outside this contract. An expired attempt offers
Try again without resetting setup or trial.

A lost creation response can leave an unused attempt; it expires. Starting a
new attempt does not anonymously revoke an earlier connection or create another
logical installation. An ambiguous failure is never displayed as Connected.

## Claim the key privately

Only the customer's backend polls this operation:

```http
POST /api/installation-links/5920965c-2ff7-4b42-991f-bb7fb7aefea5/claim
Authorization: Bearer <claim_secret>
```

Pending, HTTP 202:

```json
{ "status": "pending" }
```

Approved, HTTP 200:

```json
{
  "status": "approved",
  "installation_key": "<installation-scoped Clerk API key>"
}
```

An explicitly denied attempt returns HTTP 403 with `link_denied`; an expired
attempt returns HTTP 410 with `link_expired`. A missing/incorrect secret returns
HTTP 401 without revealing approval state. Polling too quickly returns HTTP 429
with Retry-After. Transient service failures return HTTP 503 and are retried
within the attempt's deadline, not treated as denial. The customer dashboard
preserves that retry delay and waits for it before polling again.

The approved key is associated with the billing administrator's Clerk identity,
with server-issued account/installation claims and only `license:read` and
`license:trial-start` scopes. Verification also checks the server's registered
key ID and installation record. An unregistered user-created Clerk key or
website session is rejected. Each accepted key resolves only its registered
installation and MAR account; request text cannot change that association.

The backend **persists the key before its first `GET /api/license`**. Successful
authenticated use lets our backend mark the connection complete, delete
temporary key-delivery material, and retire the previous connection key. If
the license response is lost, the saved new key can repeat that request.
The backend shows Connected only after it receives a valid license response.
Subsequent checks of an active key use consistent reads without taking the
installation's mutation lock. Approval, promotion, reconnect and disconnect
remain serialized; concurrent ordinary checks do not report a false conflict.

Until first authenticated use, a lost claim response can be repeated with the
same private secret and returns the same key. Store a temporary encrypted copy
of the creation result for this delivery window; never rely on being able to
recover a secret later from Clerk. Our service persists only the claim secret's
hash for authentication and uses KMS encryption for the temporary key copy.
The customer backend retains its own private claim secret until delivery.
Before writing that secret, it records durable cleanup so a failed metadata
write cannot leave an unreferenced customer SecureString behind.
Expiration is enforced in requests, not by DynamoDB's eventual TTL deletion.

An unused key is revoked on expiration. If key creation succeeds but local
persistence fails or its response is lost, reconcile keys by the server-issued
attempt claim and revoke unused keys; do not report approval until delivery
state is durable. Concurrent approval/claim/cleanup requests must not produce
two active replacement keys or revoke a completed connection. These linking failure
cases are covered by the qualification recorded in the account and installation
plan. Billing and customer-side admission require their own qualification.

Clerk keys are created without physical expiration, with names unique to the
pairing attempt. MAR enforces the delivery deadline before accepting a pending
key and durably queues revocation of unused or retired keys. Its scheduled
worker reconciles server-issued attempt claims; unregistered keys authorize
nothing. Native development qualification found that Clerk accepts a finite
expiry update but retains that expiry when subsequently sent `null`, despite
the SDK describing `null` as never-expiring. The implementation does not depend
on changing an expiring key into a lasting one.

No lasting key goes into a URL, browser storage, review container, agent prompt,
or review artifact. The key belongs in customer SSM SecureString with access
limited to the management and licensing-control paths.

## Persist installation use

Browser launch `POST /api/account/install` takes `{ "use": "commercial" | "noncommercial", "confirmed": true }` under the signed-in owner's same-origin session. An optional `installation_id` retries an existing owner-bound, unlinked installation, keeping its saved declaration and ID; the transaction checks its exact revision and issues a fresh limited grant. Other accounts, changed declarations and installations that have begun linking are rejected. A new launch uses a single DynamoDB transaction to reserve a random installation ID, its owner/account, explicit use and account membership together with the limited download grant and attribution ledger. The launch response supplies `installation_id`; AWS retains this opaque identity in its existing private licensing identity parameter. It is not an AWS account number. Download attribution now also records the opaque installation ID; no AWS/GitHub configuration is collected.

Each installation record is the licensing authority for its declaration. The account's old `use` attribute is read only to migrate existing undeclared installation records with conditional writes; it is excluded from account HTTP responses and cannot be changed through the old account-wide endpoint. New declarations never inherit that legacy value. Missing declarations fail explicitly until selected; they never silently grant free use.

`GET /api/account/installations` includes each installation's `use` and `revision`. Owner-authenticated, same-origin `POST /api/account/installations/use` takes `{ "installation_id": "<opaque UUID>", "revision": 0, "use": "commercial" | "noncommercial", "confirmed": true }`. It checks account/owner membership and exact installation revision under the installation lease, then persists only that installation's declaration. Other installations, seats, subscription and original trial remain unchanged. Reconnect retains the declaration. The account's `/api/account/license` response is `{ "trial": { "status": "trial_not_started" | "trial_active" | "trial_expired", ...dates } }`, a shared trial summary, not an account-wide use declaration.

## Read licensing

```http
GET /api/license
Authorization: Bearer <installation_key>
```

Paid commercial example, HTTP 200:

```json
{
  "account_id": "acct_example",
  "use": "commercial",
  "status": "paid",
  "paid_through": "2026-11-09T12:00:00Z",
  "licensed_github_ids": [583231, 100001]
}
```

Only these fields are returned; omit fields irrelevant to the current state.
Prices, public profile names/emails, invoices, payment methods and dashboard
permissions do not belong in this response.

| Status | Additional fields | Customer-AWS behavior |
| --- | --- | --- |
| `noncommercial` | None | Unrestricted reviews |
| `trial_not_started` | None | Prepare a real review, then activate the trial before agent work |
| `trial_active` | `trial_started_at`, `trial_ends_at` | Unrestricted reviews through trial expiration |
| `trial_expired` | `trial_started_at`, `trial_ends_at` | Pause new reviews; show purchase and Resume guidance |
| `paid` | `paid_through`, `licensed_github_ids` | Permit assigned PR-author accounts and genuine Dependabot |
| `payment_recovery` | `recovery_ends_at`, `licensed_github_ids` | Preserve existing covered access during the 14-day recovery period; show payment warning |
| `payment_paused` | `recovery_ends_at` | Pause new reviews; retain running work/history/dashboard |
| `subscription_expired` | `paid_through` | Pause new reviews; show subscription recovery guidance |

All deadlines are UTC RFC 3339 timestamps. GitHub IDs are positive numeric REST
user IDs. A canceled renewal remains `paid` through its paid period; a failed
initial payment or unpaid seat addition never creates a grant. Trial and
non-commercial access do not require selected or paid account assignments.
Dependabot bypasses the named-seat check, not a paused account's access state.

A valid key with an expired trial still receives HTTP 200 and the explicit
access state. A deliberately disconnected registered key returns HTTP 403
`installation_disconnected`; a genuinely invalid credential returns HTTP 401
`invalid_installation_key`. Failure to contact Clerk or our database returns
HTTP 503, not a fabricated invalid-key or payment-denied response.

Clerk documents that disabling its API-key feature makes existing keys fail
verification without revoking them. Qualification must distinguish that
configuration failure from confirmed revocation/expiration; ambiguous
verification errors for a registered key are service failures. Do not map
every Clerk exception to HTTP 401.

The same endpoint serves connection verification, new-review eligibility and
Resume. It does not poll Stripe synchronously for every review: a verified
billing projection is maintained centrally from Stripe state, signed events
and reconciliation. Unknown/stale billing state is a service problem, not
proof that the customer failed to pay.

## Start the trial once

```http
POST /api/license/trial-start
Authorization: Bearer <installation_key>
Idempotency-Key: 5920965c-2ff7-4b42-991f-bb7fb7aefea5
Content-Type: application/json
```

```json
{ "started_at": "2026-10-09T17:03:00Z" }
```

This timestamp is the only addition to the earlier four-call outline. It lets
the installation report the original start after an outage without blocking
previously authorized reviews or giving the account a new trial on recovery.
The customer backend persists this time and a random operation ID before
making the request; there are no PR, repository, author or run identifiers.
The response is the same license shape, for example:

```json
{
  "account_id": "acct_example",
  "use": "commercial",
  "status": "trial_active",
  "trial_started_at": "2026-10-09T17:03:00Z",
  "trial_ends_at": "2026-10-23T17:03:00Z"
}
```

A conditional account write records the earliest reported first commercial
review across every linked installation. Repeated calls, different idempotency
keys, reconnection, changed use declarations and concurrent AWS installations
never create another trial or move its start/end later. A delayed report from
an earlier review may correct the start/end earlier; the website then shows
the corrected dates. Reject malformed times or timestamps more than five minutes
ahead of the server clock. Cap accepted future timestamps at server time when
storing trial dates; keep the original reported timestamp as the idempotency
identity so a delayed retry remains the same operation. Make this update atomic.
Require this installation’s current saved commercial declaration before accepting a start report;
reject non-commercial requests without writing trial or idempotency records.
Changing use declarations retains any original commercial trial dates; the
response always reflects current licensing.

Call only after a genuine review is eligible to proceed and preparation has
real changes, immediately before agent work. Website visits, linking, the Try
a review navigation button, duplicate/no-diff events and infrastructure
fixtures do not start the trial. The service trusts the installation's report;
it receives no code or PR data to prove this event. Normally confirm activation
before agent work. During a service outage, a previously authorized installation
retains the pending timestamp and proceeds under the approved outage policy;
retry delivery on recovery. A failure after activation does not create a
replacement trial or silently refund elapsed trial time.

## Failures, privacy and recovery

Error bodies contain only an actionable stable code, message and opaque request
ID, for example:

```json
{
  "error": "link_expired",
  "message": "This connection attempt expired. Choose Try again in your MAR dashboard.",
  "request_id": "req_example"
}
```

Previously connected, authorized installations retain unlimited outage grace.
Timeouts, dependency failures, rate limits and invalid service responses must
not invent non-commercial status or unpaid users. A prior explicit disconnect
or access denial remains a denial until fresh authorization establishes
recovery; an outage is not a way to clear that decision. First-time linking
still requires a confirmed service response; a local pending trial timestamp
does not authorize an installation that was never connected. Review-start
requests are bounded so an outage does not leave work hanging indefinitely.

Owner notifications and six-hour outage reminders run centrally; they require
no customer-side reporting endpoint. After recovery, refresh normal eligibility.
Running reviews finish. Dashboard/history remain accessible. Resume uses the
existing GitHub Check action and retries only unfinished work after authorization;
the website does not automatically rerun reviews after payment or reconnection.

All responses use Cache-Control: no-store. Restrict request sizes, validate
JSON/scope/state, prevent credential-bearing redirects, and check the expected
service origin in the installation client. Exclude headers, approval codes,
claim secrets, installation keys, license bodies and query strings from logs
and analytics. Disable third-party analytics on the approval screen and strip
the URL code after binding it to the signed-in confirmation flow. Sanitized
operation/status/dependency/request IDs provide diagnostics.

The existing coming-soon gate must not require an installation to hold a
browser preview cookie. Machine endpoints enforce their own authentication
and limits; website account screens enforce Clerk session authorization.

## Evidence and implementation gates

The installed Clerk backend SDK exposes key creation, custom claims/scopes,
verification, revocation and secret retrieval. Its [machine-auth guide](https://clerk.com/docs/guides/development/machine-auth/api-keys)
also requires enabling user API keys and rejecting unregistered user-issued
keys. The guide says secrets cannot be recovered, while the
[getSecret reference](https://clerk.com/docs/reference/backend/api-keys/get-secret)
and installed SDK expose that operation. This contract deliberately does not
depend on secret retrieval. Live key creation/verification/revocation, private
delivery and lost-response recovery were qualified for the deployed linking
slice on 2026-10-10, as recorded in the implementation plan. Billing, review
admission and the approved installed-account metadata extension remain separate
implementation/qualification work.

Recheck installed SDK behavior and the configured Clerk application when
changing or deploying a new credential flow. Clerk API keys have usage pricing and plan limits;
quota/configuration failures must be monitored as licensing-service failures.
Existing website GitHub/Google sign-in does not prove API keys are enabled.

The public-profile field selection is supported by GitHub's
[Get a user API](https://docs.github.com/en/rest/users/users#get-a-user);
private email and organization access are not required. Stripe's
[pending updates](https://docs.stripe.com/billing/subscriptions/pending-updates)
support payment-gated upgrades, but commercial grants also require qualification
of the approved billing behavior in the implementation plan.

The licensing flow, data boundary and private credential delivery are already
approved. Routine implementation detail does not require renewed approval;
substantive changes to those boundaries or user behavior do. Production
qualification must cover the four public
boundaries, expiry/denial, lost responses, concurrent connections, cross-account
authorization and secret exposure; a mockup cannot establish those guarantees.
