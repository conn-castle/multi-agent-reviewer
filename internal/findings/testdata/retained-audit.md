# PR22–24 retained native review audit

Retained native outputs (`pr22-*`, `pr23-*`, `pr24-grok.txt`) and the issue
inventories in `replay_test.go`, audited from the native prose. Passages are
exact source bytes; compound passages yield several findings with nested
ranges. Earlier original-only counts are a baseline, not required new counts.
These inventories are preservation expectations, not endorsements of the
reviews' technical claims, and do not establish live model accuracy.

| Source | Baseline | Current | Change and rationale |
| --- | ---: | ---: | --- |
| pr22-claude | 4 | 5 | Readiness bullet also reports that a short `total_count` turns the empty-page guard into a hard error ("Additionally, ..."). |
| pr22-grok | 3 | 5 | #1 also reports that `hosted-start` inherits the 8s deadline and full pagination; #3 also reports that one bad override fails settings load for every repository. |
| pr23-first-grok | 5 | 9 | #5 adds the ignored `encodeCallLog` error ("Also, ..."); two "Residual risk" concerns; the "What looks solid" bullet notes the effort lock contradicts `docs/review-evidence.md`. |
| pr23-last-grok | 6 | 6 | |
| pr23-first-antigravity | 5 | 7 | #2 lists three observations: per-line regex compilation, `//`-only comment filtering, and unmatched `funcName()` quotes. |
| pr23-last-antigravity | 5 | 5 | Overview lists fixes already made (context). |
| pr24-grok | 6 | 6 | Positive overview, follow-up recap and merge bar add no defect. |

Context in all sources: introductions, scope, tool narration, positive checks,
verification recaps and verdicts that repeat earlier findings.

`pr24-findings.sh` is a controlled extraction session for `pr24-grok.txt`: one
`reviewer findings add` JSON object per audited entry, then `finish`. Its
comments keep each finding's stated severity and proposed fix and carry the
native numbering in the heading. `pr24-group.json` keeps the six defects
distinct; `pr24-extract.json` is the agent's final chat message, which is not
the saved result. `qualification_test.go` checks live output against the six
audited defect sections, permitting splits within a section.

PR38 context regression: `pr38-claude-caveats.txt` and
`pr38-claude-caveats-extraction.json` are exact retained originals from run
`7919ca12afaa6696`, Claude review attempt `sbb833vhyrfw889z`, extraction
`o4aaw5yfw1bx96au`. The source SHA is
`1d05b90f28d6ff6637a13d7d029832d59683d3945176ca5f679ef8e0f332e52e`.
Two findings exclude the initial test-uncertainty caveat and positive conclusion
from their selected passages. `group_input_test.go` verifies that the complete
original reaches the production grouping dispatch file for both findings.
Controlled responses verify transport/validation/publication, not model judgment.
