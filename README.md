# Multi-Agent Reviewer

<a href="docs/branding.md"><img src="internal/branding/assets/logo.svg" width="112" height="112" alt="Multi-Agent Reviewer logo"></a>

Independent pull request reviews from the AI agents you already use, consolidated
into one GitHub review. MAR runs in your AWS account using your existing provider
subscriptions. Your connected AI providers process the code they review.

## How it works

1. **Prepare** an immutable snapshot of the pull request.
2. **Review** the same changes independently with each selected reviewer in parallel.
3. **Normalize** each successful native review into source-linked comments.
4. **Consolidate** duplicate findings, select representative comments, and retain source attribution.
5. **Publish** one GitHub review and record the run history.

The **Multi-Agent Review** Check shows progress.

MAR uses Codex and Claude's built-in review modes. For Antigravity, Grok, and
Muse, it supplies only a minimal request to review the target changes. MAR does
not maintain a custom review rubric or tune what the reviewers look for; their
native behavior evolves with their providers. Bundled CLI updates are separately
qualified before release.

## Get started

Start at [multiagentreviewer.com](https://multiagentreviewer.com) using the
browser installation journey and customer-hosted dashboard (see the
[website docs](https://multiagentreviewer.com/docs) and
[installation guide](docs/installation.md)). Public MAR CLI binaries are no
longer packaged; release availability remains subject to distribution and
qualification gates:

1. Sign in at [multiagentreviewer.com](https://multiagentreviewer.com) and
   [install MAR in your browser](docs/installation.md) in a dedicated AWS account.
2. Approve the customer-owned GitHub App and choose its repositories.
3. Sign in to the AWS-hosted dashboard and connect the accounts selected for
   your reviewers and the agents for Normalize and Consolidate.
4. Open or update a pull request and follow its **Multi-Agent Review** Check.

Supported reviewers are Codex, Claude, Antigravity, Grok, and opt-in Muse.
Normalize and Consolidate each have their own agent, model, and reasoning
settings in the dashboard and default to Codex (or any other connected provider
can be chosen). Connect those stage agents as well as your reviewers. The
dashboard supports multiple configurations of a provider and up to ten enabled
reviewer instances. Connecting an account does not add it to the roster.

## Licensing, billing, and data ownership

MAR is dual-licensed:

- **Non-commercial use:** Free under the [PolyForm Noncommercial License 1.0.0](LICENSE)
  (source-available). Connected installations declare commercial vs.
  non-commercial use per installation in [multiagentreviewer.com](https://multiagentreviewer.com).
- **Commercial use:** Requires a Commercial License under the
  [Terms of Service](https://multiagentreviewer.com/terms). Starts with a
  **14-day no-card free trial** on your first qualifying commercial review (no
  automatic charge when the trial ends), then **$5 USD per licensed GitHub
  PR-author account per month** with no minimum seat count via Stripe Billing.
  Each PR-author account (human, agent, or automation) is counted once across
  repositories and linked AWS installations; read-only viewers and genuine
  GitHub Dependabot PRs do not require a seat.
- **Account and installation lifecycle:** Manage seats, Stripe payment methods
  and invoices, **Disconnect**, and self-service account deletion in your
  [multiagentreviewer.com](https://multiagentreviewer.com) account. When you want
  to tear down AWS resources cleanly, use `scripts/uninstall.mjs` (see
  [Data retention and removal](docs/installation.md#data-retention-and-removal)).
- **Data custody:** Source code, PR diffs, GitHub App keys, provider
  credentials, and review artifacts stay in your AWS account and are sent
  directly to your connected AI providers. See the
  [Privacy Policy](https://multiagentreviewer.com/privacy) and
  [Security Policy](SECURITY.md).

AWS compute, requests, and retained storage incur charges. Provider subscriptions
and usage are separate. See [browser installation](docs/browser-installation.md)
for setup architecture and release availability gates. Source changes do not
imply a published or deployed release.

## Everyday review behavior

- Opening, reopening, updating, or marking an open PR ready can trigger reviews,
  including drafts, subject to the saved settings and automatic allowance.
- The default allowance is one initial automatic review and two follow-ups.
  Duplicate deliveries and updates with no reviewable changes start no agents
  and consume no allowance.
- Reviewers share one incremental coverage checkpoint: a verified successful
  native review advances it. A failed or newly added reviewer does not get a
  separate catch-up review of older changes.
- Repositories that use Git LFS can be reviewed, but MAR does not download LFS
  objects. When the reviewed changes include LFS assets, the review lists them
  and says that only their Git pointers were available.
- Saving settings does not trigger a review. New commits, merge, and closure do
  not cancel an admitted review; results stay attached to its pinned commit.
- Agent failures remain visible. Successful siblings can contribute, but a
  successful native review that cannot be normalized blocks publication.
  Operational success does not establish the correctness of the findings.

The GitHub Check shows execution status and recovery actions; findings appear
in the consolidated review. The permanent 👀 reaction acknowledges receipt and is
not a live progress indicator. For eligible provider usage-limit failures,
restore the account's allowance and choose **Resume review** on the Check;
completed native reviews are reused. See [recovery](docs/installation.md#recover-an-eligible-usage-limit-failure).

## Documentation

Start with the [online user guide](https://multiagentreviewer.com/docs) or the
[repository documentation guide](docs/README.md).

- [Installation, updates, and uninstall](docs/installation.md)
- [Architecture and trust boundaries](docs/architecture.md)
- [Diagnostics and review timings](docs/review-evidence.md)
- [Development and releases](docs/development.md)
- [Qualification gates](docs/review-qualification.md)
- [Security policy](SECURITY.md)
- [Terms of Service](https://multiagentreviewer.com/terms) · [Privacy Policy](https://multiagentreviewer.com/privacy) · [Contact](https://multiagentreviewer.com/contact)
- [Repository map](TOC.md)

The [North Star](NORTH_STAR.md) defines the product's direction.
