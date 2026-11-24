# PR29 normalization regression corpus

Native review prose from runs `6ff11e7bb2fa4c5b` (first) and
`f273fee71e3435d1` (follow-up), extracted from the retained normalization call
inputs. Files have an editorial terminal newline; substantive prose is unchanged.
No credentials, execution transcripts, or raw artifact JSON are included.

`pr29_test.go` specifies finding passages, issue identities, audited
qualifiers and controlled normalized comments independently of the captured
model selections. It drives the real finding CLI (stdin JSON with UTF-8 byte
offsets), per-source extraction, selection-only grouping and the final
GitHub-payload renderer. Only external model choices are controlled. These
tests do **not** establish live model accuracy or rewrite fidelity; live
fidelity requires human-audited replay. The small explicit test diff exercises
placement, not reconstruction of the PR.

## Independently audited expectations

The original-only inventory (first run 15 findings/12 groups, follow-up 8/6)
remains the baseline. The current contract splits compound native passages
into separate findings with overlapping source ranges and preserves every
distinct concern, including residual and nonblocking ones, so the audited
counts changed as listed below.

| Run | Reviewer | Baseline | Current | Change |
| --- | --- | ---: | ---: | --- |
| First | Codex | 1 | 1 | |
| First | Claude medium | 1 | 1 | |
| First | Claude low | 1 | 1 | |
| First | Grok medium | 5 | 7 | #1 split; residual-risk concern added |
| First | Grok high | 7 | 7 | |
| Follow-up | Codex | 0 | 0 | |
| Follow-up | Antigravity | 1 | 1 | |
| Follow-up | Claude medium | 0 | 0 | |
| Follow-up | Claude low | 1 | 1 | |
| Follow-up | Grok medium | 4 | 5 | skip-path nit split |
| Follow-up | Grok high | 2 | 2 | |

Changes from the baseline, with native-source rationale:

- First-run Grok medium #1 reports two asks: the full reporter adds latency on
  the Normalize critical path (fix or accept), and, separately, an unstated
  GitHub Check update whose intent should be documented because tests only
  assert payload/handoff/Catch. Both findings use the identical #1 range.
- First-run Grok medium `Residual risk` states that the npm JSONata tests are
  not the AWS Choice evaluator. The reviewer expects fail-closed behavior, but
  it is still a reported residual concern, so it is preserved. The following
  "I did not run the Go or infrastructure suites" is a disclosure (context).
- Follow-up Grok medium's skip-path nit names two gaps: the retry does not
  assert handoff write/verify, and there is no mismatched `preparation.json`
  case. The second uses a nested range inside the first.

First-run duplicate sets:

- Antigravity slash-command loading: Claude medium, Grok medium #2, Grok high #1.
- Conflict writes misreported as successful: Grok medium #3, Grok high #2.
- All other concerns stay distinct: 17 source findings, 14 groups.

Follow-up duplicate set:

- Duplicated phase-transition helper: Antigravity, Claude low, Grok medium.
- All other concerns stay distinct: 9 source findings, 7 groups.

These are preservation expectations, not endorsements of the reviews' technical
claims. For example, the unchecked assertion and formatting complaints may be
incorrect (Claude medium's first-run checks even contradict Claude low's
assertion claim); normalization must not silently dismiss them.

## Audited conditions and qualifiers

Each controlled comment keeps the conditions, qualifiers and fixes the native
passage states, recorded as `retain` phrases in `pr29_test.go`. Examples:
Claude low's panic is conditional on `HTTPFailure` returning a non
`*RequestError` value; Claude medium flags slash commands for threat-model
confirmation at low severity, not as a regression; Grok high's residuals are
explicitly not blocking and one applies only if vendor `/review` ignores the
range. These phrases check the hand-written controlled comments and the
misleading rewrites in `normalization_semantics_test.go`; they are not a
generic semantic oracle and are not applied to live model output.

## Captured semantic omission

First-run Grok high's `Residual / not blocking` section was classified entirely
as context in the saved extraction. It contains two explicit actionable concerns
(discussion access and SQLSTATE test coverage), plus a conditional concern about
the native Claude review honoring the supplied range. Preserve all three under
the existing rule that normalization does not filter reported concerns. The
positive extraction-suite observation is context. Repeated conclusions and
positive checks are also context; Claude medium's follow-up explicitly declines
to file its alarm observation as a finding and describes intended behavior.

The negative regressions reproduce the lost-residual categorization and a
compound passage reduced to one of its concerns, and prove the independently
audited inventory catches both. Host byte-coverage validation accepts them:
accounting for all bytes cannot prove semantic classification. This is an
explicit limitation, not a claim that the model omission is fixed.

The pipeline tests also reject a grouping that omits source findings and check
that publication preserves the selected normalized comment unchanged,
reviewer-instance attribution (including two instances of one provider) and
placement, and never publishes unselected comments. Representative choice is
controlled for the test, not asserted as the only valid model choice.

## Misleading rewrites

`normalization_semantics_test.go` replaces two PR29 comments with mechanically
valid but misleading rewrites (Claude low's conditional panic stated as
certain with an invented severity; Grok high's slash-command risk overstated).
The finding CLI and grouping validation accept both, the grouping model flags
both, publication proceeds with the selected comment unchanged, and only the
audited expectations identify the two rewrites. Warnings are advisory model
judgments; an empty warning list is not evidence of fidelity.
