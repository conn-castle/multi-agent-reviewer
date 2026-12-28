# Repository PR policy

## MAR review coverage in the merge authorization request

`Multi-Agent Review` is not a required check, and required CI success is not MAR
review coverage. Every merge authorization request must include a **MAR
coverage** section derived from the PR's commit Checks at the requested head:

- The last commit MAR reviewed: its short SHA, run ID, Check conclusion and the
  reviewers that failed on it. A reviewer that failed there did not review that
  range; later incremental reviews do not catch it up.
- Each later commit and its MAR state: a skipped Check such as "Not reviewed —
  automatic review limit reached", a running or failed Check, or no Check.
  Commits with no file changes since the shared review checkpoint and repeated
  heads intentionally have no Check.
- The files changed since the last reviewed commit
  (`git diff --stat <last-reviewed>..<head>`), or "none".

State plainly when the requested head was not reviewed by MAR. A skipped Check
does not certify coverage. Do not raise the automatic review limit, start a
manual review, or change required checks to fill the gap unless the user asks.
