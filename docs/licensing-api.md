# Customer-installation licensing API

Status: the Commercial v1 licensing contract—installation linking, original trial
storage, all eight `GET /api/license` states, Stripe billing projection
semantics, customer-side outage-grace cache rules, review-admission boundaries,
and the cached `GET /api/releases/latest` version check—is frozen for
Commercial v1. Installation linking and original trial storage are deployed and
qualified as recorded in the [account and installation plan](account-and-installation-plan.md);
billing, customer-side review admission, and cached version checks remain
subject to their respective qualification gates before launch.

The licensing flow was approved on 2026-10-09. The user clarified that the existing
approvals stand; writing this specification does not create a new approval
gate. The account-management UI and commercial policies are approved in
[User experience design](user-experience.md). Implementation sequencing is in
[Account and installation plan](account-and-installation-plan.md).

## What crosses the boundary

The installation makes outbound HTTPS requests to
`https://multiagentreviewer.com` across these licensing and release-catalog
operations. Our website gets no AWS role and makes no inbound connection to
customer AWS.

| Operation | Installation sends | Our service returns |
| --- | --- | --- |
| `POST /api/installation-links` | Random installation ID; optional display label | Approval URL containing the short-lived code, attempt ID, expiration, polling interval, and a separate private claim secret |
| `POST /api/installation-links/{link_id}/claim` | The private claim secret in the Authorization header; no body | Pending, denied, expired, or the approved installation key |
| `GET /api/license` | Installation key in the Authorization header; no body | Account ID, this installation’s commercial/non-commercial declaration, access state, relevant deadlines, and licensed numeric GitHub account IDs when assignments apply |
| `POST /api/license/trial-start` | Installation key, random idempotency key and first commercial review's start time | The same license response, with the account's original trial dates |
| `POST /api/license/installation` | Installation key with `installation:write`; installed GitHub account ID/login/type and public dashboard origin | `{accepted: true}` |
| `GET /api/releases/latest` | Unauthenticated GET; no body | `{protocol, latest}` (`version` and `bundle_id` of the newest non-withdrawn release, or `null`) |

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
repository access and App creation remain in customer AWS. For interface 3,
customer AWS may transiently request exactly one public organization login via
the scoped download-bearer profile endpoint. This creates no membership access
or stored organization association; GitHub enforces App-creation permission.

## Installation display metadata

`POST /api/license/installation` accepts at most 1,024 bytes of JSON containing
exactly `{github_account: {id, login, type}, dashboard_url}`. Account IDs must be
positive safe integers, logins valid GitHub account names, and type `User` or
`Organization`. The dashboard address must be a canonical HTTPS Lambda Function
URL origin with a trailing slash, no credentials, port, query, fragment or setup
path. For browser installations its region must match the saved selection.
The address enables **Manage** to open the customer's dashboard directly.
The installed GitHub account comes from GitHub's App installation response,
separately from the App owner and the setup administrator. No repository list,
organization roster or GitHub credential is reported.

New connection keys include the explicit `installation:write` scope in addition
to the two licensing scopes. Older keys remain valid for licensing; their owners
must reconnect in the updated AWS dashboard to obtain metadata-write permission.
Anonymous pairing requests, claim secrets and free-text labels cannot report
these details. Authentication selects the installation; a request cannot choose
another installation or account. The server rechecks the active key under the
installation lease before changing its canonical record, so disconnected or
retired keys cannot overwrite details. Reporting is limited to 120 requests per
minute per installation. Identical retries leave the record revision unchanged;
new verified details replace the prior display snapshot, including renames.
Reconnection preserves the snapshot until the new connection reports it again.

Installation completion depends on AWS resources, GitHub connection and MAR
account linking, not display reporting. A linked workspace reports from its
HTML/API display handlers after the existing GitHub readiness check verifies
the installed account. Invalid display metadata leaves verified repository
readiness intact and produces an explicit warning; it is not reported. The
review-start path never reports display metadata.

AWS retains a delivery-receipt digest bound to the exact account/origin payload
and current connection attempt. Unchanged acknowledged details are not sent
again. Changed reports and their receipts use the existing local connection
lease, so concurrent reporting/reconnection cannot leave a receipt for a payload
different from the last accepted write. A new connection reports again even if
the account and origin are unchanged. On the website an exact authenticated
retry returns without acquiring the installation lease; changed writes recheck
the active connection under that lease.

Workspace reporting has a two-second child deadline. Failure remains visible in
the account-connection message and logs and retries on the next display load,
without changing licensing or provider readiness. Non-owner administrators are
told to ask the owner to reconnect when an old key lacks the write scope.
Deploy the website endpoint before shipping an AWS application that uses it.
Once keys with `installation:write` have been issued, website rollbacks must
retain the compatible scope matching: the older strict two-scope implementation
rejects those keys and breaks their licensing. Do not roll back to that matcher;
preserve the compatibility patch in any rollback candidate.

The account list shows the last reported installed account separately from the
setup admin. Completed installations with a reported address open the dashboard
directly, including through old installation-continuation URLs.

If the dashboard address is missing or no longer works, choose **Can’t open
dashboard?** in Installations. Follow the **Homepage URL** of your private MAR
GitHub App in GitHub Settings or use a saved bookmark. If **Open update** is
available, you can also choose it, sign in with GitHub, and select **More
options → Open review dashboard**. In the dashboard, sign in with GitHub,
reconnect your MAR account if prompted, then reload MAR. As a last resort,
open CloudFormation in the original AWS account and Region and follow
`MultiAgentReviewer` → **Outputs** → `ManagementUrl`.

Network infrastructure necessarily observes request IP addresses and timing.
Admission and Resume cause license requests, so their timing can reveal when an
installation is active; requests contain no PR identity. No periodic review
telemetry or usage-upload endpoint is proposed.

## Approved installation status reporting

Approved 2026-10-18: interface5 browser installations may additionally send a
bounded installation stage, observation timestamp and monotonic progress version,
bound to their saved installation and release. This adds no customer login,
vendor AWS role or licensing-key scope. A distinct status-only capability is
provisioned with each owner-approved download grant; it is not download or
commercial authority. Reporting includes no logs, AWS identifiers/credentials,
customer endpoints, source code, repository/PR identity or review data.

`POST /api/installation-downloads/status` accepts only
`{installation_id, release_id, stage, sequence, observed_at}` plus an optional
opaque `handoff` with the status-only bearer. Fixed stages are setup_started, installing, github_setup,
github_connecting, confirm_installation, completing, aws_complete and
needs_attention. Owner-authenticated
`GET /api/account/installations/{id}/progress` returns only supported/progress
and MAR's current `server_time`. Browsers advance it by the larger of local
monotonic and wall-clock elapsed time to judge report age and sealed deadlines,
never by absolute device time; sleep or a clock change can only age them until
the next response.
`handoff` is a versioned AES-256-GCM envelope (`v1.` + base64url nonce and
ciphertext, at most 1,400 characters) that MAR stores and returns unchanged but
cannot decrypt: its key is HKDF-SHA256 of the setup token that only the launching
browser tab generated and kept. It contains the verified customer dashboard URL,
installation, release and setup-access expiry, so the customer endpoint is never
readable by MAR. An exact same-version report may add or refresh it; omitting it
from that repeat keeps the stored envelope, and a newer sequence stores only its
own.
The customer reports once a minute during installation, retries outages without
blocking deployment, and stops after acknowledged AWS completion. Terminal AWS
completion does not imply provider readiness or licensing connection. See
[browser installation](browser-installation.md#automatic-status-and-one-installation-per-aws-account)
for uniqueness, ordering, stale display and cleanup constraints.
This is an explicitly approved exception to the earlier outbound boundary;
periodic review telemetry remains outside it.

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
with server-issued account/installation claims and `license:read`,
`license:trial-start` and `installation:write` scopes. Verification also checks the server's registered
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
plan. Billing and customer-side admission follow the frozen Commercial v1
contract and must pass their qualification gates before launch.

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

Browser launch `POST /api/account/install` takes `{ "use": "commercial" | "noncommercial", "confirmed": true }` under the signed-in owner's same-origin session. An optional `installation_id` retries an existing owner-bound, unlinked installation, keeping its saved declaration and ID; the transaction checks its exact revision and issues a fresh limited grant. Other accounts, changed declarations and installations that have begun linking are rejected. A new launch uses a single DynamoDB transaction to reserve a random installation ID, its owner/account, explicit use and account membership together with the limited download grant and attribution ledger. The launch response supplies `installation_id`; AWS retains this opaque identity in its existing private licensing identity parameter. It is not an AWS account number. Download attribution now also records the opaque installation ID; that ledger holds only account, installation, release and request time. Separately, the installation record keeps the owner-entered selection (GitHub administrator ID/login, AWS account ID and region) for display, retries and destination admission. No AWS credentials, GitHub credentials, repository data or customer AWS configuration are collected.

Each installation record is the licensing authority for its declaration. A current
record always stores its explicit use and original creation date. Account-wide use,
historical download-ledger backfills and data migrations are not supported.

`GET /api/account/installations` includes each installation's `use` and `revision`. Owner-authenticated, same-origin `POST /api/account/installations/use` takes `{ "installation_id": "<opaque UUID>", "revision": 0, "use": "commercial" | "noncommercial", "confirmed": true }`. It checks account/owner membership and exact installation revision under the installation lease, then persists only that installation's declaration. Other installations, seats, subscription and original trial remain unchanged. Reconnect retains the declaration. Owner-authenticated, same-origin `POST /api/account/installations/remove` takes `{ "installation_id": "<opaque UUID>", "revision": 0, "confirmed": true }` and removes either an unfinished setup or an explicitly disconnected installation (with no pending reconnect) by tombstoning `installation/<id>` (`status: "removed"`), deleting account membership and the `aws-account/<awsAccountId>` destination lock, and keeping key revocation, seats, billing and original trial dates intact. The account's `/api/account/license` response is `{ "trial": { "status": "trial_not_started" | "trial_active" | "trial_expired", ...dates } }`, a shared trial summary, not an account-wide use declaration.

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

### Customer-side outage-grace cache

Customer AWS persists its local licensing cache in `ManagementAuth`
(`MAR_AUTH_TABLE`) under partition key `pk = "licensing"` and sort key
`sk = "cache"` as a JSON string in the `data` attribute, separate from
`sk = "state"` (connection state) and `sk = "lock"` (connection lease). The
`sk = "cache"` record **omits any DynamoDB TTL (`expires`)** so an extended
service outage never silently expires cached licensing state or reopens a
denied installation.

Canonical `sk = "cache"` JSON record shape:

```json
{
  "installation_id": "<uuid>",
  "key_attempt": "<uuid>",
  "outcome": "license",
  "license": {
    "account_id": "<uuid>",
    "use": "commercial",
    "status": "paid",
    "paid_through": "2026-11-09T12:00:00Z",
    "licensed_github_ids": [583231]
  },
  "denial": {
    "http_status": 403,
    "code": "installation_disconnected",
    "recorded_at": "2026-10-09T17:03:00Z"
  },
  "pending_trial_start": {
    "operation_id": "<uuid>",
    "started_at": "2026-10-09T17:03:00Z"
  },
  "updated_at": "2026-10-09T17:03:00Z",
  "last_outage_at": "2026-10-09T17:05:00Z"
}
```

(`license` is present when `outcome == "license"` and omitted when
`outcome == "denied"`; `denial` is present when `outcome == "denied"` and
omitted when `outcome == "license"`; `pending_trial_start` and `last_outage_at`
are omitted when unset.)

Exact state-transition rules:

- **Never connected or unlinked (`sk = "state"` absent, `Connection == "unlinked"`, or no prior `sk = "cache"` with `outcome == "license"`):** Zero outage grace. Require a confirmed HTTP `200` `License` response; a local `pending_trial_start` never authorizes an installation that has never connected.
- **Transient errors (transport/network failure, timeout, HTTP `429`, HTTP `5xx` including `503`, missing `Cache-Control: no-store`, invalid/oversized JSON, or failed `License` schema validation):** Preserve `sk = "cache"` (`outcome`, `license`, `denial`, `pending_trial_start`) unchanged (optionally updating `last_outage_at`). If `Connection == "connected"` and `outcome == "license"`, evaluate the cached `license`: `noncommercial` and `trial_active` allow; `trial_not_started` allows and durably records `pending_trial_start` before agent work for retry on recovery; `paid` and `payment_recovery` allow only if the PR author's numeric GitHub ID is in `licensed_github_ids` or the author is locally verified genuine Dependabot; `trial_expired`, `payment_paused`, and `subscription_expired` deny. If `outcome == "denied"` or `Connection == "disconnected"`, deny.
- **Explicit `401` / `403` denials (`invalid_installation_key`, `invalid_credentials`, `installation_disconnected`, `installation_scope_required`):** Immediately overwrite `sk = "cache"` with `outcome: "denied"` and `denial: { http_status, code, recorded_at }`, clearing `license`. Subsequent outages never bypass a recorded denial.
- **Explicit `409 use_required` on `GET /api/license`:** Classified as an explicit installation-configuration denial (not a transient outage): immediately record/overwrite `sk = "cache"` with `outcome: "denied"` and `denial: { http_status: 409, code: "use_required", recorded_at }`, clearing `license` rather than retaining prior `outcome: "license"` outage grace. Subsequent outages never bypass this recorded denial; clearing it requires owner configuration (yielding a subsequent `200` `License`) or reconnection.
- **Explicit `200` valid `License`:** Verify `license.account_id` matches the connected `state.AccountID`, then immediately overwrite `sk = "cache"` with `outcome: "license"` and `license`, clearing `denial`. If `pending_trial_start` is set and `use == "commercial"` and `status == "trial_not_started"`, flush `POST /api/license/trial-start` using the saved `operation_id` (`Idempotency-Key`) and `started_at`, then overwrite `sk = "cache"` with the returned `License` and clear `pending_trial_start` (also clear `pending_trial_start` if `use == "noncommercial"` or if the server returns `409 commercial_use_required`).
- **Reconnect:** When the owner completes a new connection (`200` `License` with a new `key_attempt`), refresh `sk = "cache"` with `outcome: "license"` and the new `key_attempt`, clearing any prior `denial`.

The hosted worker reports licensing and billing health through structured logs
and CloudWatch alarms. After recovery, refresh normal eligibility.
Running reviews finish. Dashboard/history remain accessible. Resume uses the
existing GitHub Check action and retries only unfinished work after authorization;
the website does not automatically rerun reviews after payment or reconnection.

All responses use Cache-Control: no-store. Restrict request sizes, validate
JSON/scope/state, prevent credential-bearing redirects, and check the expected
service origin in the installation client. Exclude headers, approval codes,
claim secrets, renewal proofs (`renewal_proof`), installation keys, license
bodies and query strings from logs and analytics. Disable third-party analytics on the approval screen and strip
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
slice on 2026-10-10, as recorded in the implementation plan. The Commercial v1
contract is frozen; billing, customer-side review admission, cached release
version checks, and installed-account display metadata deployment must pass
their respective qualification gates before launch.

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

## Cached release version check

`GET /api/releases/latest` is an unauthenticated, read-only machine endpoint on
`https://multiagentreviewer.com` used by customer AWS installations to check for
a newer release without downloading the full release catalog or `release.json`.

- **Success (`200 OK`):** `Content-Type: application/json`,
  `Cache-Control: public, max-age=300, s-maxage=300`:
  ```json
  {
    "protocol": "mar-lifecycle/2",
    "latest": {
      "version": "<tag>",
      "bundle_id": "<64-hex-sha256>"
    }
  }
  ```
  `latest` is `null` when the catalog has no entries or when all
  entries have `withdrawn: true`; otherwise it is the newest non-withdrawn
  catalog entry (`version` and `bundle_id` only).
- **Unavailable catalog (`503 Service Unavailable`):** `Cache-Control: no-store`
  when the private `releases.json` is missing, unreadable, larger than 2 MiB or
  fails [validation](ecr-public-distribution.md#publishing-the-update-catalog).
  `GET /api/releases` fails the same way. Neither serves an earlier catalog.
- **Routing and caching requirements:** Omit `export const dynamic = "force-dynamic"`
  on the route handler so CDN/edge caching honors the 300-second `Cache-Control`
  header once launched; allow only exact `pathname === "/api/releases/latest"`
  in `website/proxy.ts` (`machineRequest`), leaving `MAR_WEBSITE_COMING_SOON`
  preview headers enforced when coming-soon mode is enabled. Customer AWS
  metadata polling checks `GET /api/releases/latest` first and skips fetching
  `/api/releases` and `release.json` whenever `latest === null` or
  `latest.bundle_id === installed_bundle_id`.


## Temporary download renewal

This is separate from installation linking: it creates no Clerk key, license
association, trial or use change. Only interface5 installations can renew. A
customer backend registers `POST /api/installation-downloads/renewal` with exactly
`{request_id, installation_id, release_id, claim_digest, renewal_proof}`. The request UUID is random version 4 and public (private SSM reservation keys
remain deterministic);
the random 32-byte claim secret stays in customer SecureString storage and only
its SHA-256 hex digest is registered.

`renewal_proof` proves the installation's original launch download bearer without
sending it: unpadded base64url SHA-256 of `"mar-download-renewal-v1\0"` plus the
bearer's lowercase hex SHA-256. The private starter derives it from the
CloudFormation `DownloadToken` at Create and keeps it in the immutable
`setup/control` SecureString, which the public progress function can read; that
function still never receives the download bearer. Each signed-in launch or retry
transaction stores a durable verifier `installation-renewal-key/<sha256(proof)>`
bound only to that installation and release, with no expiry, beside its grant.
Approved renewals add no verifier, so the original Create's proof stays the only
renewal root (a guarded recreated Create uses its own new launch grant). The label
differs from the status-only key, so neither value derives the other. The proof
is a static secret that, presented in the JSON body, authorizes only asking the
owner to approve a renewal; it is not a download bearer and carries no download,
profile, status, link or license authority. Treat it as a secret like the other
setup credentials.

Every registration, including an idempotent repeat, rechecks the proof before any
request exists. Missing, malformed, unknown or mismatched proof returns one generic
401 `renewal_proof` with no approval URL and no record, so it does not disclose
whether an installation exists; other malformed fields remain 400. Saved requests
carry only a non-secret proven-origin marker; requests without it are never shown
or approvable. Trusted-address throttling applies. Requests expire after ten
minutes, independently of Dynamo TTL. Knowing installation and release IDs is not
enough to request renewal. Anyone holding the full private launch link, which
carries the download bearer, can still request one, and the owner must still
approve it; renewal adds no customer URL or AWS identity metadata and no new
caller dependency.

The fixed approval URL is `/account/download-renewal?id=<request UUID>`, without
bearer, customer URL or return_to. Existing MAR sign-in is sufficient, including
Google. GET `/api/account/download-renewal?id=...` returns a safe preview only to
the saved owner/account of the unlinked, pinned interface5 installation. POST
requires same origin and `{request_id, revision, installation_revision,
confirmed:true}` (optional `deny:true`). Approval verifies current ownership,
unlinked status, exact saved release and current distribution readiness.

A single conditional transaction saves a fresh normal eight-hour download grant,
a ledger entry, the unchanged installation data/version check and encrypted
request delivery. Concurrent approvals produce one committed result. KMS uses
the existing delivery key with `{purpose:"mar-download-renewal", request:<UUID>}`;
link-key ciphertext cannot be reused in this purpose. Browser responses contain
status and public bindings only, never the new bearer. The expired original grant
is not touched or revived, and the Accounts TTL attribute is unchanged.

The customer privately POSTs `{request_id,claim_secret}` to the machine endpoint.
Pending is 202; approved is 200 with `{status:"ready", token, installation_id,
release_id, expires_at}`. A repeated claim returns the same token until the
request deadline; wrong claims are 401, denied requests 403, expired requests
410, rate limits 429 and temporary failures 503. Claims use existing atomic poll
limits. The customer validates binding/expiry and persists the temporary token
before reconciling bootstrap. After verified bootstrap it refreshes only this
short-lived authorization and returns to existing setup, without another build. No AWS account/region/URL, administrator, provider
secret or browser bearer handoff is accepted. Download renewal does not extend
24-hour setup authority.
