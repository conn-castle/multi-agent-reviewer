# Admission replay corpus

`historical-admissions.v1.json` contains 18 saved admission decisions with matching
execution inputs: PR25 (2), PR26 (11), PR27 (3), and PR28 (2). Four PR26 cases
retain `review_limit_reached`; the other fourteen retain acceptance. Source paths
and SHA-256 digests identify unchanged local evidence. `pr28-admission.json` is
the original two-case extraction, preserved for provenance, superseded by this set.

The recorded decision is seeded into local DynamoDB and replayed through `Admit`.
This tests saved-decision stability, immutable S3 handoff production, and rejection
at the preparation handoff boundary. It does **not** reconstruct missing historical
pre-decision state or prove the initial decision was correct. Legacy reviewer maps
are explicitly converted to reviewer-instance lists, and historical reviewer
coverage is converted to the chosen common checkpoint contract.

`TestRegeneratedHistoricalWebhookSequence` is a separate current-code scenario.
It routes all 19 recorded PR28 deliveries in chronological order through the
exported webhook boundary into real local S3 and DynamoDB. Thirteen ignored events
must schedule nothing. Starting from empty progress with the documented default
limit, six distinct eligible heads must yield three acceptances and three limit
rejections. Accepted handoffs must pin the recorded head/base, advance ordinals
1–3, and have no completed checkpoint. Redelivery must reuse identical execution
input; admission retry must reuse identical handoff identity. The exported
preparation boundary must reject a tampered handoff before further work.

The connected scenario seeds real DynamoDB settings from the recorded revision 8
six-reviewer configuration for PR28 run `jgb09a615ucqwy91` (source identity in
`pr28-admission.json`). It checks reviewer IDs, providers, models, settings revision,
and synthesis selection against that supplied configuration. After the first
eligible delivery, it saves revision 9 with a changed Codex model and changes the
supplied deployment's webhook memory. Redelivery must retain its original exact
input; new deliveries must capture revision 9 and the new deployment identity.
The frozen deployment is loaded and verified from local S3. Both configuration
changes are controlled current-code scenarios, not reconstructed historical edits.

These regenerated results are not assertions about historical admission results.
GitHub identity, signing secret, workflow start, and runtime configuration are
controlled boundaries. No provider, GitHub, or hosted AWS service is called.
Full checkout/preparation/provider execution is outside these tests.

Run with `MAR_SERVICE_QUALIFICATION=1` and loopback-only
`MAR_QUALIFICATION_DYNAMODB_ENDPOINT` / `MAR_QUALIFICATION_S3_ENDPOINT`:

```sh
go test ./internal/cloudstage -run 'TestHistoricalAdmissionHandoff|TestRegeneratedHistoricalWebhookSequence' -count=1 -v
```

The exhaustive local filename audit and source inventory are retained under
`.agent-layer/tmp/deep-dive-2026-09-18/admission-corpus-audit.json`. Of 34 distinct
input IDs, five are explicitly synthetic fixture runs; 29 are historical live
input IDs. Eleven live input IDs lack a retained saved admission. Those missing
decisions must not be presented as historical saved-decision replay.
