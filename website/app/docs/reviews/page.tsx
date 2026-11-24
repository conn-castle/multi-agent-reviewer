import type { Metadata } from "next";
import Guide from "../Guide";

export const metadata: Metadata = {
  title: "Run and recover MAR reviews",
  description:
    "Learn which pull request events start a review, how to start a fresh run, when to use Resume review, and how MAR relates to GitHub Actions.",
};

export default function ReviewsGuide() {
  return (
    <Guide
      path="/docs/reviews"
      title="Run and recover reviews"
      description="MAR posts a Multi-Agent Review check for progress and publishes the consolidated findings as a review on the pull request."
    >
      <h2 id="first-review">Run your first review</h2>
      <ol>
        <li>
          Open the MAR dashboard in your AWS account and finish configuring the
          reviewers. In <strong>Connections</strong>, connect the providers for
          the enabled reviewers and the agents selected to normalize and
          consolidate their findings. Those two stages also need connected
          accounts when their providers are disabled as reviewers.
        </li>
        <li>
          Make sure the GitHub App can access the repository. Open or update a
          PR, or choose <strong>Reviews → Review a pull request</strong> in the
          MAR dashboard.
        </li>
        <li>
          Follow the <strong>Multi-Agent Review</strong> check in GitHub. Read
          the consolidated findings in the PR review when it finishes.
        </li>
      </ol>

      <h2 id="automatic-reviews">Automatic reviews</h2>
      <p>
        Opening, reopening, pushing commits to, or marking a pull request ready
        for review can trigger MAR. Drafts are eligible. By default MAR runs an
        initial review and up to two automatic follow-ups. Configure the limit
        in review settings. Changes to the limit apply to future triggers.
        Duplicate events and updates with no reviewable changes start no review
        and consume no allowance.
      </p>
      <p>
        Automatic follow-ups use a shared reviewed-commit checkpoint. A
        <strong> skipped</strong> check can mean the follow-up cap was reached.
        Use a fresh manual review for a PR you still want to review.
      </p>

      <h2 id="start-a-fresh-review">Start a fresh review of the current PR</h2>
      <p>
        In your MAR dashboard, go to{" "}
        <strong>Reviews → Review a pull request</strong>. Select the repository
        and an open PR, then choose <strong>Start review</strong>. A MAR
        administrator can use this to review the current head again, including
        after the automatic follow-up limit was reached. Each fresh run uses the
        repository’s saved settings and runs the selected reviewers again.
      </p>
      <p>
        The dashboard is the entry point for a fresh manual review. GitHub’s
        generic <strong>Re-run</strong> button, app mentions, and slash commands
        do not start a fresh MAR review.
      </p>

      <h2 id="resume-a-failed-review">
        Resume an eligible failed review in GitHub
      </h2>
      <p>
        Restore provider capacity by reconnecting or switching to an eligible
        account, or by waiting for its allowance to reset. On the PR, open{" "}
        <strong>Checks → Multi-Agent Review</strong>, select the latest eligible
        failed check, and choose <strong>Resume review</strong>. A MAR
        administrator can take this action when the check offers it.
      </p>
      <p>
        Resume uses the original commits and settings, reuses successful native
        reviews, and retries the unfinished work. If the button is missing, read
        the check to see what failed. To start over on the current head, use the{" "}
        <a href="#start-a-fresh-review">dashboard action</a>.
      </p>

      <h2 id="github-actions">GitHub Actions minutes</h2>
      <p>
        <strong>
          Running out of GitHub Actions minutes does not stop MAR.
        </strong>{" "}
        GitHub sends PR events to the installed App, and MAR runs the review in
        your AWS account. The resulting GitHub check and review use no GitHub
        Actions minutes.
      </p>
      <p>
        GitHub bills eligible Actions jobs to the repository owner. If that
        account runs out of included usage and billing or a budget blocks
        additional Actions use, required CI can still block the merge while MAR
        runs or completes.{" "}
        <a href="https://docs.github.com/en/billing/concepts/product-billing/github-actions">
          GitHub Actions billing rules
        </a>
      </p>

      <h2 id="no-check">If no MAR check appears</h2>
      <p>
        Confirm the App is installed on the repository owner’s GitHub account
        and has access to this repository. Check whether the update had
        reviewable changes and whether the repository has enabled reviewers. If
        an eligible event still produces no check, inspect webhook delivery in
        the GitHub App’s settings. For setup problems, see{" "}
        <a href="/docs/troubleshooting">Troubleshoot setup</a>.
      </p>
    </Guide>
  );
}
