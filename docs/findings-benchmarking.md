# Comparing Normalize and Consolidate models

Compare each stage independently using its original logged input. A Consolidate
comparison uses the historical normalized findings, not output from the new
Normalize agents. Record an explicit cohort and configurations before running; do
not replace unavailable models or rewrite the earlier trials.

## Prepare and qualify

1. Start from an identified repository candidate and run the complete required
   local qualification in the [development guide](development.md).
2. Recover exact operation input, schema, instruction and outcome bytes from
   retained call logs/artifacts. Identify the run, PR, round and reviewer roster;
   hash originals and copied inputs. Preserve the recorded input shapes and
   document whether they contain native passages or full reviews. Keep prior
   outputs out of model task directories.
3. Freeze the qualified binary, candidate fingerprint, native CLI versions,
   prompts, help hashes and experiment scripts. Verify exact model/effort access
   with a predeclared pilot. Preserve the pilot and state whether it counts in
   the primary cohort; invalidated integration trials stay separately labeled.
4. Verify and date official API pricing, including prompt-cache and context-tier
   rules. Describe the estimate as API-equivalent, not subscription charges.

## Execute through the production result contract

Normalize uses `reviewer findings`; Consolidate uses `reviewer groups`. Each
submission validates immediately and persists accepted state, and explicit
`finish` establishes complete coverage. The host revalidates the completed,
input-bound document. Final agent chat is diagnostic, never application data,
even when it contains valid JSON. Native event transport may be JSON without
making its final chat the result. See [architecture.md](architecture.md).

Use the same submission contract across providers. Document differences in
native harnesses, authentication isolation and termination evidence rather than
calling those integrations identical. A benchmark adapter must consume verified
tool state, never finish on the agent's behalf or strip fences from a final
answer. A structurally valid forensic result does not turn native failure into
operation success.

Randomize the declared schedule and use fresh conversations. On the constrained
local machine use at most **four workers globally**, including pilots and other
agent work. Retain every attempt, tool rejection/correction, accepted document,
input/output hash, native events, observed identity/effort, process outcome and
stop proof. Capture host load and memory pressure. Use bounded foreground
commands and leave no owned provider work running after completion.

## Account and score

- Reconcile actual per-request usage with native terminal/session counters;
  deduplicate completed request/message IDs. Include corrections and known
  failed requests. Zero/unreported reviewer counters do not establish zero cost;
  unknown full-attempt cost remains unknown, with observed partial usage separate.
- For native Codex reviews, use the reconciled session accounting and availability
  contract in [review evidence](review-evidence.md#codex-native-reviewer-usage);
  outer exec zero counters alone are unavailable. Preserve the original records.
- Report Normalize and Consolidate in separate tables. Include average
  API-equivalent cost and known-cost denominator, mean/median/p90 all-attempt
  time, accepted/usable cohorts, native/tool failures and corrections. Exclude
  queue delay from stage duration. Local timing is suspect and cannot predict
  API or hosted production latency.
- Apply one input-derived semantic rubric equally to every usable output, with
  configuration labels hidden where practical. Judge independent concern/request
  retention, false merges, redundant splits, representative fidelity and false
  warnings. Check all selected comments globally before declaring loss. Explicit
  test/CI requests and minor/conditional issues count; bare verification limits
  and upstream normalization defects remain separate.
- Do not use agreement with the old consolidation as correctness. Alternative fixes,
  wording, order and uncertain overlaps need adjudication. Retain original
  inventories, amendments and reasons before revealing model labels; disclose
  audit coverage, judgment uncertainty and any selection bias.

Review the complete paired cohort before selecting a configuration. For close
finalists, predeclare additional independent paired repeats; retain all results
rather than picking favorable samples. Keep historical text-response trials
separate from tool-based trials, and do not attribute lifecycle improvements to
submission tools without causal evidence. Article drafts and comparison reports
are review artifacts; publication requires its own authorization.
