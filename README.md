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

MAR uses a browser installation journey and a customer-hosted dashboard. Public
MAR CLI binaries are no longer packaged; release availability remains subject to
distribution and qualification gates:

1. [Install MAR in your browser](docs/installation.md) in your AWS account.
2. Approve the customer-owned GitHub App and choose its repositories.
3. Sign in to the dashboard and connect the accounts selected for your reviewers
   and the agents for Normalize and Consolidate.
4. Open or update a pull request and follow its **Multi-Agent Review** Check.

Supported reviewers are Codex, Claude, Antigravity, Grok, and opt-in Muse.
Normalize and Consolidate each have their own agent, model, and reasoning
settings in the dashboard and default to Codex. Connect those stage agents as
well as your reviewers; Codex is required when selected for either role.
The dashboard supports multiple configurations of a provider and up to ten
enabled reviewer instances. Connecting an account does not add it to the roster.

AWS compute, requests, and retained storage incur charges. Provider subscriptions
and usage are separate. See [browser installation](docs/browser-installation.md) for setup behavior and
release availability gates. Source changes do not imply a published or deployed release.

## Everyday review behavior

- Opening, reopening, updating, or marking an open PR ready can trigger reviews,
  including drafts, subject to the saved settings and automatic allowance.
- The default allowance is one initial automatic review and two follow-ups.
  Duplicate deliveries and updates with no reviewable changes start no agents
  and consume no allowance.
- Reviewers share one incremental coverage checkpoint: a verified successful
  native review advances it. A failed or newly added reviewer does not get a
  separate catch-up review of older changes.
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

Start with the [documentation guide](docs/README.md).

- [Installation and updates](docs/installation.md)
- [Architecture and trust boundaries](docs/architecture.md)
- [Diagnostics and review timings](docs/review-evidence.md)
- [Development and releases](docs/development.md)
- [Public website development](website/README.md)
- [Qualification gates](docs/review-qualification.md)
- [Repository map](TOC.md)

The [North Star](NORTH_STAR.md) defines the product's direction. Dated run reports
are indexed separately as [historical evidence](docs/history/README.md).
