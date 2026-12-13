# Public website

Next.js implementation of the approved public website, separate from the
customer-owned AWS dashboard. Website identity is managed by Clerk; repository
access and reviewer credentials remain in each customer's installation.

## Development

From the repository root:

```sh
npm ci --prefix website
npm run dev --prefix website
```

The server binds to `localhost`, a loopback address. Use
`http://localhost:3000` consistently: Next.js normalizes numeric loopback
addresses to `localhost`, and mixing those hostnames caused Clerk's internal
rewrite to be treated as an external self-proxy. Copy `.env.example` to `.env.local` in this
directory and configure a dedicated MAR Clerk application to test authentication.
Enable both GitHub and Google sign-in in that application's Clerk instance.
The publishable key is included at build time; changing it requires a rebuild.
The secret key is available only to the server. For local development, set
`CLERK_SECRET_KEY` and leave `MAR_CLERK_SECRET_PARAMETER` empty. Do not use another
product's Clerk credentials or paste secrets into tracked files.

For a private HTTPS review through Tailscale, set `MAR_WEBSITE_DEV_HOST` to the
review hostname (without a scheme or port) before starting the development
server. Next.js uses this exact `allowedDevOrigins` entry for its development
assets and hot-reload connection. The review proxy must provide the public
hostname and HTTPS scheme in trusted forwarding headers so Clerk keeps sign-in
and session-refresh returns on the review address. Verify the rendered sign-in
form and callback destination in a browser; an HTTP 200 alone does not confirm
that authentication can load.

Without credentials, the public pages remain available and account pages
explicitly report unavailable authentication. No synthetic website account is
created. Creating a Clerk account does not start the trial or grant GitHub
repository access.

```sh
npm test --prefix website
npm run typecheck --prefix website
npm run format:check --prefix website
npm run build --prefix website
```

Tests exercise request validation, request-size bounds, origin validation,
concurrent rate limiting, delivery failure, and privacy of error logs. Loopback
AWS fixtures also exercise the real SDK requests and verify that ambiguous SES
failures are not automatically retried. No tests send email or prove live delivery.

## Account workspace

`/account` implements the approved sidebar, installation-specific use management,
public GitHub profile lookup, saved selections, filtering and confirmed removal.
Clerk authenticates the owner for every account API call; the client cannot
select another account ID or supply its own profile details. Numeric GitHub IDs
identify selections. Confirmation rechecks the username to reject a profile
that changed owners between lookup and selection. Public email can be absent;
the UI shows “Not public” and requests no private email or organization access.

`MAR_ACCOUNT_TABLE` selects a dedicated DynamoDB table from the Hosting stack.
Owner mappings and account creation are atomic; account revisions prevent
stale tabs overwriting changes. Assignment rows are separate items, queries
are paginated and strongly consistent, and a revision check covers the whole
snapshot. Lookup limits are shared in this table. GitHub's upstream public
lookup limit is surfaced explicitly rather than borrowing another product's
credentials. The table is retained on stack deletion/replacement and has
point-in-time recovery enabled.

Selections do not purchase or grant paid seats. Sign-in, navigation and purpose
changes never start a trial. The current slice has no Stripe purchases; billing
actions are unavailable with clear explanations. Installation linking is
implemented as described below.
The existing customer AWS dashboard remains separate. Use is saved on each installation
record, allowing mixed commercial and non-commercial installations in one MAR account.
Changing one declaration retains shared seats, subscription and original trial; commercial checkout and cancellation will be implemented
before this workspace can manage a real paid subscription.

The normal tests qualify the account HTTP boundary. Storage integration tests
require a disposable **loopback** DynamoDB endpoint and explicitly report a skip
when it is absent:

```sh
MAR_TEST_DYNAMODB_ENDPOINT=http://localhost:8000 npm test --prefix website
```

These use the real SDK and DynamoDB expressions, test simultaneous first
visits/edits/duplicate selections and shared rate limits, and create only
uniquely named fixture tables. They do not authorize production resources or
establish hosted IAM/Amplify qualification.

## Installation linking

The four machine endpoints and protected `/connect` page implement the approved
[licensing API](../docs/licensing-api.md). Opening an approval URL approves
nothing. Only the signed-in MAR account owner can approve it. The private claim
secret remains in customer AWS; the lasting key is saved as an immutable SSM
SecureString before the first licensing fetch. Only a confirmed fetch completes
the customer dashboard's connection. Keys, AWS/GitHub identifiers and review
data are never included in the approval URL.

Enable User API keys in the dedicated Clerk instance and configure
`MAR_LICENSE_DELIVERY_KEY` with the Hosting stack's KMS key ARN. Temporary
delivery is KMS encrypted; registered key hashes, ownership, pairing deadlines
and original trial dates are in the account table. Fifteen-minute deadlines are
enforced in requests. Clerk keys are lasting, named uniquely per attempt;
unused and retired keys are revoked by the scheduled worker. Interrupted
creation cannot mint twice for the same attempt and offers a fresh connection.
Disconnect is an immediate central denial even during a provider outage.

The customer owner uses **Manage MAR account connection** → **Connect/Reconnect**
in the existing AWS dashboard. The website's **Installations** page lists actual
connections, incomplete deliveries and deliberate disconnections. Reconnection
retains setup and original trial dates. Reviewer-task roles explicitly deny
both direct and recursive reads of the separate licensing parameter path.

Package the scheduled cleanup worker before updating the Hosting stack:

```sh
node website/scripts/build-license-maintenance.mjs .agent-layer/tmp/license-maintenance
```

Zip its `index.cjs`, upload the immutable artifact to the website account's
deployment bucket, and supply `LicenseWorkerBucket` and `LicenseWorkerKey` to
CloudFormation. Those parameters are required so an update cannot silently
omit cleanup. The worker loads the same protected Clerk parameter at runtime;
its five-minute schedule processes durable jobs with bounded provider calls.
The worker flags billing reconciliation as stale beyond 30 minutes by default.
`MAR_RECONCILE_STALE_AGE_MS` accepts a positive integer in milliseconds.
The previous `MAR_RECONCILE_ALERT_AGE_MS` override still applies when
`MAR_RECONCILE_STALE_AGE_MS` is unset.

Packaging creates local artifacts only; uploading/updating requires publication
authorization. Local browser/native qualification does not establish hosted
Amplify IAM or customer deployment readiness.

## Coming soon and preview

The website shows a standalone coming-soon page by default. Open any page with
`?preview=1` to enter preview; the flag is removed from the URL and remembered in
an HTTP-only cookie for 30 days, including across browser restarts. Navigation
and OAuth callbacks keep that cookie.
Open `/?preview=0` to clear it and return to coming soon.

This is a visibility toggle, not authentication. Preview responses are marked
private, uncached, and unindexed. Static assets remain available, and the contact
API rejects submissions from visitors outside preview.

Hosting's `ComingSoon` parameter defaults to `true`. Set it to `false` and rebuild
when launching publicly; local development uses `MAR_WEBSITE_COMING_SOON=false`
for the same behavior. The build's runtime environment allowlist preserves this
setting in the deployed server bundle.

The customer documentation starts at `/docs`, linked from the homepage,
navigation, and footer. It uses the same preview and public-launch visibility
as the rest of the site. The installer links to the AWS approval and
troubleshooting sections. For the launch check, open the homepage signed out
and follow **Read the docs** to confirm `/docs` opens without a preview cookie.

## Amplify Hosting

The website targets **managed Amplify Hosting compute**, with a normal Next.js
Webpack build and no framework adapter. [amplify.yml](../amplify.yml) selects Node.js 24,
builds this package as a monorepo application through `npm run build:hosting`,
runs its checks, and publishes `.next`. The hosting command first runs the required
live GitHub credential readiness check; failures stop before runtime environment
writing, website building or promotion. Ordinary `npm run build` and PR checks
remain hermetic and require no live AWS/GitHub access. The App must use `WEB_COMPUTE` and
`AMPLIFY_MONOREPO_APP_ROOT=website`.

The production build explicitly uses `next build --webpack` and native Node
imports for the AWS clients. Turbopack's hashed external-package aliases were
missing from the managed runtime during qualification; see the
[upstream report](https://github.com/vercel/next.js/issues/93849).

AWS's published Next.js support range still ends at 15. This package uses 16;
successful local checks are not evidence of Amplify compatibility. Qualify the
actual deployed build, Node proxy, authentication, and contact route before
calling the deployment ready. Avoid Edge API routes, streaming-dependent
behavior, on-demand ISR, and middleware for static assets or images, which are
outside the documented managed Hosting support. See
[AWS's framework support](https://docs.aws.amazon.com/amplify/latest/userguide/ssr-amplify-support.html).

[hosting.cfn.yml](hosting.cfn.yml) defines the website's separate AWS resources:

- An Amplify App and one branch, with automatic builds and no PR previews.
- A service role for Hosting logs and read-only access to the exact GitHub OAuth
  SecureString for the build readiness check, plus a separate branch-specific
  compute role. The compute role can read the Clerk and GitHub OAuth parameters,
  update the contact rate-limit table,
  read/query/mutate the private account table, and send email from the configured
  identity to the configured contact recipient.
- The runtime log group, created before the branch, with 30-day retention.
- An optional domain association, enabled by `ConnectDomain=true` after the
  temporary URL passes qualification. Its certificate record is a stack output.
- A DynamoDB table with expiration for contact rate limits.
- A retained DynamoDB account table with expiration for lookup limits and
  point-in-time recovery. No account or assignment row has a TTL.
- A verified SES domain identity; its DKIM records are stack outputs and must
  be added to the domain's DNS before delivery can work.

These belong to the vendor's website account, separate from customer MAR
installations. They do not receive customer repository content or provider
credentials. The template does not register a domain, create a Clerk application,
approve SES production access, or change DNS.

### Configuration and first deployment

1. Choose the website AWS account and sign in to it. Create a dedicated MAR
   Clerk application, enable GitHub and Google, and obtain its publishable key
   and secret. Start with its development instance if qualifying the temporary
   Amplify URL; the production instance needs its real domain and the providers'
   production OAuth configuration.
2. Store the secret in an SSM **SecureString**, in the same region as Hosting,
   at `/mar/website/clerk-secret-key` or the path supplied to the template. The
   template expects the default AWS-managed SSM encryption key. A custom KMS key
   would also require its decrypt permission on the compute role. Separately
   provision and verify the GitHub public-profile OAuth SecureString using the
   procedure below before enabling a Hosting build. The template supplies the
   build's expected account through `MAR_AWS_ACCOUNT_ID: !Ref AWS::AccountId`;
   account, region and parameter path must come from the intended stack, never
   from whichever AWS credentials happen to be active.
3. Publish the website source and root build specification to the Git branch
   that Amplify will build, with explicit authorization before committing or
   pushing. Amplify's managed SSR deployment requires a Git source;
   [manual uploads do not support SSR](https://docs.aws.amazon.com/amplify/latest/userguide/manual-deploys.html).
4. Install the regional Amplify GitHub App and grant it access to this
   repository. For CloudFormation deployment, use a fine-grained GitHub personal
   access token limited to the website repository. Set Contents, Metadata, and
   Administration to read-only, and Webhooks to read and write. Use a short
   expiration and revoke this setup token after qualification. Do not use the
   GitHub CLI OAuth token or a classic token: our initial connections attempted
   forbidden deploy keys or could not read the private repository. AWS's classic
   token example is incomplete for this setup; the
   [upstream Hosting report](https://github.com/aws-amplify/amplify-hosting/issues/4103)
   describes the token-type behavior. See also
   [AWS's GitHub connection instructions](https://docs.aws.amazon.com/amplify/latest/userguide/setting-up-GitHub-access.html).
   Create the stack using the repository, source branch, publishable key, SSM
   parameter name, and that connection token. `GitHubAccessToken` is a `NoEcho`
   parameter; Amplify does not retain the token. Supply credentials through
   protected files, never command arguments, chat, or tracked files. An
   IAM-capable CloudFormation deployment is required. Verify the resulting App's
   `repositoryCloneMethod` is `TOKEN`.
5. Add the SES DKIM DNS records, confirm that the identity is verified, and
   check the region's SES account status. In the SES sandbox, the recipient
   must also be verified. Contact messages go to `contact@conncastle.com` by
   default, with the visitor's address as Reply-To.
6. Start the branch build and qualify its stack-provided Amplify URL. After
   qualification, update the stack with `ConnectDomain=true`, the production
   publishable key, and its matching `ClerkSecretParameter` path. Add Amplify's
   certificate and domain DNS records, configure Clerk's production
   domain/providers, and rebuild.

Amplify's non-secret environment variables are copied into `.env.production`
by [scripts/runtime-env.mjs](scripts/runtime-env.mjs). The allowlist is also the
configuration reference. It includes the public Clerk key, AWS region, SSM
parameter name, rate-limit and account table names, sender, and recipient. Do not put
`CLERK_SECRET_KEY` or static AWS keys in Amplify's build environment or build
artifacts. AWS recommends
[runtime IAM roles for SSR credentials](https://docs.aws.amazon.com/amplify/latest/userguide/amplify-SSR-compute-role.html).

During requests, [lib/auth.ts](lib/auth.ts) retrieves the Clerk secret using the
compute role before Clerk's server modules load. Amplify supplies those IAM
credentials during requests, so startup hooks cannot perform this lookup. The
validated key is retained in the server process and concurrent first requests
share one lookup. Invalid or inaccessible credentials fail authentication setup
with a sanitized log. Builds never fetch the Clerk secret; the separate OAuth
readiness gate decrypts only the configured GitHub secret in memory. Secret rotation requires a
redeployment to replace existing server processes; changing the public key also
requires a rebuild.

### Configured Clerk application

The dedicated application is **Multi-Agent Reviewer**,
`app_example`. The Clerk CLI links this repository to that
application. Both instances have GitHub and Google enabled for sign-up and sign-in,
with `/sign-in`, `/sign-up`, and `/` configured as their website paths. The
website SDK sends successful sign-in and sign-up to `/account` by default.

| Instance    | ID                                | AWS SSM parameter prefix   |
| ----------- | --------------------------------- | -------------------------- |
| Development | `ins_example` | `/mar/website/`            |
| Production  | `ins_example` | `/mar/website/production/` |

Each prefix contains `clerk-publishable-key` and a `clerk-secret-key`
**SecureString** in account `555566667777`, region `us-east-1`. The default
Hosting template parameter path still selects the development secret for
temporary-URL qualification. For the production domain, supply the production
publishable key and set `ClerkSecretParameter` to
`/mar/website/production/clerk-secret-key` together.

Production Clerk domain and provider credentials are configured. Qualify both
actual sign-in flows on the deployed website before public launch. These CNAME
records are managed in the Cloudflare Free zone; the Host column is relative to
`multiagentreviewer.com`.
Keep Clerk records **DNS only**, with proxying disabled. Preserve existing records.

| Host              | Target                              |
| ----------------- | ----------------------------------- |
| `clerk`           | `frontend-api.clerk.services`       |
| `accounts`        | `accounts.clerk.services`           |
| `clkmail`         | `mail.psv4dkhck0qt.clerk.services`  |
| `clk._domainkey`  | `dkim1.psv4dkhck0qt.clerk.services` |
| `clk2._domainkey` | `dkim2.psv4dkhck0qt.clerk.services` |

DNS is hosted in Cloudflare account `example-identifier`, the
same account used by Example Service. MAR zone `example-identifier`
has assigned nameservers `princess.ns.cloudflare.com` and
`wells.ns.cloudflare.com`; all five records were checked on both servers.
Spaceship remains the registrar; the website uses Amplify Hosting.

The nameserver change was saved in Spaceship on October 8, 2026. Both checked
`.com` registry servers and the Cloudflare and Google public resolvers now
return the assigned Cloudflare nameservers. All five CNAME records were also
verified directly on both assigned servers. Cloudflare is **active**. Clerk DNS,
certificate, email DNS, and provider credential checks are complete. Actual
website sign-in must be qualified separately from these configuration checks.

DNSSEC was disabled for the migration. The old DS record is absent from the
checked parent and public resolvers; the user explicitly chose to switch
immediately rather than wait for all possible cached copies to expire. Restore
DNSSEC through Cloudflare and publish its DS record through Spaceship after
the new delegation has propagated. See
[Cloudflare's migration guidance](https://developers.cloudflare.com/dns/zone-setups/full-setup/setup/).

The separate MAR production OAuth providers are configured:

- **GitHub:** the dedicated **Multi-Agent Reviewer** OAuth application is
  registered under `conn-castle`, application ID `1000000`, with homepage
  `https://multiagentreviewer.com` and authorization callback
  `https://clerk.multiagentreviewer.com/v1/oauth_callback`. Its client ID is
  `Ov23li0TX4SVLsZcnvo7`. Its dedicated client credentials are configured in
  the production Clerk instance, and the saved connection is enabled for
  sign-up and sign-in. CLI readback verifies the expected client ID and a
  stored secret; only the GitHub credential fields changed. The approved MAR
  logo is saved on the OAuth app and verified after reloading.
  Website sign-in does not require repository permissions.
- **Google:** the dedicated project `example-website-project` (number
  `123456789012`) is owned by `operator@example.com`. Its consent configuration
  is named Multi-Agent Reviewer with an external audience. A Web application
  client named MAR Website Production was created with origin
  `https://multiagentreviewer.com` and redirect URI
  `https://clerk.multiagentreviewer.com/v1/oauth_callback`. Its client ID is
  `123456789012-example.apps.googleusercontent.com`.
  Its credentials are saved in production Clerk; native CLI readback verifies
  the client ID and stored secret, with only the Google credential fields changed.
  The Google client has one enabled secret. Retain only the basic `openid`, email,
  and profile scopes. Before public launch, publish the
  finished privacy policy, complete Google branding requirements, and set the
  audience publishing status to **In production**. Add the `www` origin only
  if Hosting also serves that hostname.

See Clerk's [GitHub](https://clerk.com/docs/guides/configure/auth-strategies/social-connections/github)
and [Google](https://clerk.com/docs/guides/configure/auth-strategies/social-connections/google)
setup guides. Enter provider credentials directly into the production Clerk
Dashboard, or supply them through protected local files for a CLI config patch;
never paste secrets into chat, shell arguments, or tracked files. Clerk CLI
configuration summaries can print secrets to stderr; capture both stdout and
stderr in protected files. Config exports redact stored secrets, so they prove
presence rather than equality. The development instance uses Clerk's shared
OAuth credentials and does not need these custom provider credentials.

Use `clerk deploy status` to check DNS, certificates, email DNS, and missing OAuth
credentials. After DNS is added, run the instance's DNS check and confirm that
status becomes complete. Then qualify both actual sign-in flows on the deployed
website; a saved configuration or complete deployment status alone does not
prove those flows.

### Qualification before launch

Verify public pages, assets, refreshes on nested URLs, and the responsive layout
on the deployed URL. Verify the sign-in screen shows both GitHub and Google,
complete each OAuth flow, confirm `/account` shows the right identity, sign out,
and confirm signed-out account access returns to sign-in.

Submit an authorized contact message through the actual form and confirm it
arrives with the right Reply-To. Verify invalid input and repeated requests
produce useful errors rather than false success. Check that Amplify supplies the
viewer IP as the last `x-forwarded-for` value and preserves the public origin
for the contact request; these are platform assumptions to qualify, not proven
by the loopback tests. The shared limit is five attempts per minute per address.
Only a hash, counter, and expiration are stored in DynamoDB; message contents and
email addresses are excluded from application logs.

Check Hosting runtime logs when a request fails. Contact failures record an
error ID, operation, error name, and AWS request metadata; users see the error
ID on the form. An SES timeout may mean the message was accepted without a
response, so the UI reports an unconfirmed send rather than claiming that
nothing was delivered.

## Current implementation boundary

The website is deployed at [multiagentreviewer.com](https://multiagentreviewer.com)
from the `website-preview` branch, in the dedicated production account
`555566667777`, region `us-east-1`. It shows coming soon by default; open
[preview](https://multiagentreviewer.com/?preview=1) to see the approved marketing
pages, sample reviews, installation with its use declaration, contact form,
and Clerk account routes. [Close preview](https://multiagentreviewer.com/?preview=0)
returns to coming soon.

The deployed HTTP and native browser checks cover the gate, responsive layout,
preview activation and clearing, cache isolation, request-time SSM credentials,
contact origin/input validation, and production GitHub/Google sign-in screens.
Both Clerk instances use dedicated MAR credentials stored separately in SSM.
Complete actual OAuth flows and confirm contact-email delivery before public
launch. In this account's SES sandbox, the configured contact recipient must be
verified. Google public-launch configuration and DNSSEC restoration remain
separate prerequisites described above.

Browser installation is implemented through Clerk-authorized private downloads
and customer-approved AWS infrastructure. The handoff stays unavailable until
the operator configures a qualified release; see [browser installation](../docs/browser-installation.md)
for the API boundary, distribution setup, recovery and required live qualification.
The website receives no customer AWS role or provider/repository credentials.
Download authorization does not begin a trial. Stripe checkout, licensing
admission and the PR dashboard remain deferred.

## Server-authenticated public GitHub profiles (interface5)

The server uses HTTP Basic with the existing MAR OAuth application client
`Ov23li0TX4SVLsZcnvo7` (app 1000000) for public profile selection and the scoped
installation profile endpoint. Google website sign-in remains supported. Never
substitute Clerk user OAuth tokens, a personal token, customer App credentials or
an unauthenticated fallback.

`MAR_GITHUB_OAUTH_CLIENT_ID` is the public client ID above.
`MAR_GITHUB_OAUTH_SECRET_PARAMETER` names a vendor SSM **SecureString**, defaulting
to `/mar/website/production/github-oauth-client-secret`. Hosting compute may read
only that parameter in addition to the existing Clerk parameter. The runtime
configuration bundle contains the parameter name and client ID, never the secret.
Runtime resolution checks SecureString type and 40-character hex secret format,
with a short memory cache keyed by client ID, exact parameter path and region. New interface5 issuance checks this configuration
before reserving an installation; it does not probe GitHub on every launch.

Provisioning is a vendor operator prerequisite BEFORE deploying this website.
All username/account and administrator lookups now use this transport, including
interface5 handoffs. Unsupported saved interfaces fail explicitly and must not
be repinned. Complete the [cutover inventory](../docs/ecr-public-distribution.md)
before deployment; missing credentials or live authenticated probes fail closed. Customers
perform no provisioning or additional GitHub sign-in/permission step.

The sign-in secret is managed inside Clerk. Prefer an additional secret on the
**same** OAuth app and preserve the secret used by existing Clerk sign-in. The
vendor operator obtains that credential through the authorized app owner; this
command does not retrieve GitHub secrets, rotate existing records or reconfigure
Clerk consumers.

From the `website` directory, set only the nonsecret expected stack configuration:

```sh
export MAR_AWS_ACCOUNT_ID=555566667777
export MAR_AWS_REGION=us-east-1
export MAR_GITHUB_OAUTH_CLIENT_ID=Ov23li0TX4SVLsZcnvo7
export MAR_GITHUB_OAUTH_SECRET_PARAMETER=/mar/website/production/github-oauth-client-secret
```

Confirm these values against the intended Hosting CloudFormation stack. Select
the authorized operator AWS identity separately. Supply the secret from a protected
secret source directly to the provisioning command's stdin (substitute the source
command; do not type a secret literal into a shell pipeline):

```sh
<protected-secret-source-command> | timeout -k 30s 90s npm run credentials:provision
```

The command accepts one 40-character hexadecimal secret, optionally followed by
one newline. It refuses secret arguments and terminal input. Never store the app
secret in tooling `.env`, `.env.production`, Amplify variables, shell history,
plaintext scratch, chat or build artifacts. Keep command tracing disabled and
ensure the source command does not log its output elsewhere. The command uses the
official AWS SDK credential chain; it does not load tooling `.env` files.

Provisioning verifies the STS caller account before any SSM read/write, creates
only the exact configured SecureString with `Overwrite: false` using the default
AWS-managed SSM key, decrypts a fresh readback and checks value/version equality,
then probes using that canonical persisted value. A matching existing record is
verified idempotently; a different or invalid record is a blocking conflict and
is preserved. Operator permissions need `ssm:GetParameter` and `ssm:PutParameter`
for that exact parameter. The Hosting build role needs only `ssm:GetParameter`;
it cannot provision or overwrite credentials. No broad KMS grant is added.

Recheck readiness independently, or retry after service/rate failures:

```sh
timeout -k 30s 90s npm run credentials:check
```

Every invocation verifies the account and freshly decrypts SSM without the runtime
cache. Returned ARN, parameter name, region/account binding, SecureString type,
positive version and secret format must match. The real bounded, nonredirecting
request to `https://api.github.com/user/350756` uses the same authenticated runtime
transport and requires the exact public `User` ID plus a `core` rate-limit quota of
at least 5000. An anonymous HTTP 200 with quota 60 fails. Rejected, revoked, denied,
malformed, rate-limited or unavailable responses block deployment, with safe retry
diagnostics and no bypass. AWS failures include only a sanitized error type and
request ID; only explicitly transient service/network/429/5xx failures include a
retry delay. Deterministic or unclassified failures require investigation first.
The CLI has a 60-second total deadline; individual
AWS calls and the GitHub request are also bounded. Success emits only account,
region, the validated STS caller ARN, parameter ARN/version, app/client IDs and
probe evidence, with `scope: "caller-identity-only"`; provisioning
also reports persistence mode and equality. A failure after a write can leave the
new parameter persisted: inspect metadata and rerun verification; the command
never deletes or rolls back it automatically.

Keep the operational order **SSM persistence → decrypted readback → consumer
configuration → live verification**. Provisioning's final probe verifies the
persisted credential before enabling consumers; Amplify then repeats the live
check with its actual build identity. That build receipt proves only the Hosting
service role. It does not establish branch SSR compute-role permissions: qualify
the deployed installation profile/organization path through the actual runtime,
and verify existing Google/GitHub website sign-in before enabling the release.
Unconfigured dev/preview must fail closed; do not use Clerk's shared development
OAuth credentials.

Minute limits remain; website GitHub lookups and installation authorizations
share a 60/hour owner cap. Machine
profile lookups have 12/hour per grant and 60/hour per account caps using atomic
Dynamo counters. Rate responses distinguish local caps, upstream rate limits and
credential configuration. Authenticated profile errors include the grant expiry
so customer workflow waits cannot extend beyond it. Missing or unusable timing
pauses rather than retrying early. Application authentication does not eliminate
GitHub outages. Interface5 organization selection uses the same authenticated,
rate-bounded service for a single exact public login. It requires no roster,
membership permission, user token or lasting organization association. Customer
SSM retains only the temporary installation grant and its effective expiry;
private renewal after bootstrap refreshes that grant without rerunning bootstrap
or extending 24-hour setup authority. Profile diagnostics log safe classifications
and correlation IDs, never credentials or upstream response bodies.

Fresh download recovery reuses the licensing delivery KMS key with the separate
`mar-download-renewal` encryption context and `download-renewal/` records. It
creates no license linkage or Clerk key. See [browser installation](../docs/browser-installation.md)
and [the renewal contract](../docs/licensing-api.md#temporary-download-renewal).
