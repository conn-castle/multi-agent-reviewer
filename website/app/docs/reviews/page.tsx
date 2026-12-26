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
      sections={[
        { id: "first-review", label: "Run your first review" },
        { id: "automatic-reviews", label: "Automatic reviews" },
        { id: "start-a-fresh-review", label: "Start a fresh review" },
        { id: "licensing-and-trials", label: "Trials, seats, and pauses" },
        { id: "resume-a-failed-review", label: "Resume a paused review" },
        { id: "github-actions", label: "GitHub Actions minutes" },
        { id: "no-check", label: "If no MAR check appears" },
      ]}
    >
      <h2 id="first-review">Run your first review</h2>
      <ol>
        <li>
          Open the MAR dashboard in your AWS account and finish configuring the
          reviewers. In <strong>Connections</strong>, connect the providers for
          the enabled reviewers and the agents selected to normalize and
          consolidate their findings (Codex is the default for Normalize and
          Consolidate, or you can choose any other connected provider). Those
          two stages also need connected accounts when their providers are
          disabled as reviewers.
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
        A MAR owner or management administrator can post{" "}
        <code>/mar review</code> by itself in the <strong>Conversation</strong>{" "}
        tab of an open PR. MAR ignores case and surrounding whitespace. Follow
        the <strong>Multi-Agent Review</strong> check for progress and read the
        findings in the GitHub review.
      </p>
      <p>
        MAR ignores ordinary discussion, app mentions, edits, deletions, and
        unauthorized users. Redelivering the same comment starts at most one
        review.
      </p>
      <p>
        In your MAR dashboard, go to{" "}
        <strong>Reviews → Review a pull request</strong>. Select the repository
        and an open PR, then choose <strong>Start review</strong>. Both methods
        review the current head with the repository’s saved settings, even if
        that commit was already reviewed or the automatic follow-up limit was
        reached.
      </p>
      <h3>Enable comments on an existing installation</h3>
      <p>
        New installations include this trigger. On older installations,
        automatic reviews and dashboard starts keep working while you update the
        App.
      </p>
      <ol>
        <li>
          In your personal or organization settings, open{" "}
          <strong>Developer settings → GitHub Apps</strong>, select your MAR
          App, and open <strong>Permissions &amp; events</strong>.
        </li>
        <li>
          Under <strong>Repository permissions</strong>, set{" "}
          <strong>Issues</strong> to <strong>Read-only</strong> so GitHub can
          deliver PR comments. Leave other permissions unchanged.
        </li>
        <li>
          Under <strong>Subscribe to events</strong>, check{" "}
          <strong>Issue comment</strong> and choose{" "}
          <strong>Save changes</strong>.
        </li>
        <li>
          Approve the pending permission request for the installed App under{" "}
          <strong>Settings → Applications → Installed GitHub Apps</strong> or{" "}
          <strong>Organization settings → GitHub Apps</strong>.
        </li>
      </ol>

      <h2 id="licensing-and-trials">Commercial trials, seats, and pauses</h2>
      <p>
        Non-commercial installations are free and require no seat assignments
        (any installation that reviews any commercial repository is commercial
        in its entirety). Commercial installations include a{" "}
        <strong>14-day free trial with no card required</strong> that starts on
        your first qualifying commercial review and shares its earliest start
        date across linked commercial installations.
      </p>
      <p>
        After the trial, commercial reviews require a paid subscription ($5 USD
        per licensed GitHub account per month) with an assigned seat for each
        GitHub PR author (whether human, agent, or automation). Read-only
        viewers and genuine GitHub Dependabot pull requests do not require a
        seat. If a trial ends, a renewal fails beyond the 14-day payment
        recovery window, or a PR author lacks an assigned seat, new commercial
        reviews pause with a recoverable GitHub check—update billing or seat
        assignments in <a href="/account">your MAR account</a> and choose{" "}
        <strong>Resume review</strong> on the check.
      </p>

      <h2 id="resume-a-failed-review">
        Resume a paused or failed review in GitHub
      </h2>
      <p>
        For eligible provider usage-limit failures, restore provider capacity by
        reconnecting or switching to an eligible account, or by waiting for its
        allowance to reset. For licensing, trial, or seat-assignment pauses,
        resolve access in <a href="/account">your MAR account</a>. On the PR,
        open <strong>Checks → Multi-Agent Review</strong>, select the latest
        eligible check, and choose <strong>Resume review</strong>. A MAR
        administrator can take this action when the check offers it.
      </p>
      <p>
        Resume uses the original commits and settings, reuses successful native
        reviews, and retries the unfinished or paused work. To start over on the
        current head, use the{" "}
        <a href="#start-a-fresh-review">dashboard action</a>.
      </p>
      <p>
        A MAR owner or management administrator can also choose GitHub’s{" "}
        <strong>Re-run</strong> on the latest failed check. MAR resumes eligible
        reviews. If recovery is impossible, MAR starts one fresh review of the
        current PR head, even if you click again. During an update, wait until
        it finishes and try again. <strong>Re-run all checks</strong> has no
        effect.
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
        and has access to this repository. Check whether an installation update
        is currently pausing admission (waiting requests are stored and replay
        automatically once the update finishes), whether the update had
        reviewable changes, and whether the repository has enabled reviewers. If
        an eligible event still produces no check, inspect webhook delivery in
        the GitHub App’s settings. For setup problems, see{" "}
        <a href="/docs/troubleshooting">Troubleshoot setup</a>.
      </p>
    </Guide>
  );
}
