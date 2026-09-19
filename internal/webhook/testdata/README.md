# PR28 receiver replay

`pr28-deliveries.json` contains all 19 retained GitHub delivery identity/routing
projections captured on 2026-09-18. Source path/hash and conversion scope are in
the fixture. Expected HTTP status and available response bodies are recorded
observations, not generated from today's handler. Six deliveries were accepted;
thirteen were ignored. Empty recorded response text means unavailable, not an
expected empty response.

The test calls the real receiver handler, signs the projected body with a
synthetic secret, and observes the workflow-start boundary. It checks response,
non-execution for ignored events, and repository/PR/automatic identity for
accepted events. The workflow starter is a recorder; no AWS workflow is started.
Original signed bytes, historical settings resolution, and hosted delivery are
not covered by this replay. Separate signature, settings and local-service tests
cover those code paths; they do not recover missing historical evidence.

Run: `go test ./internal/webhook -run TestHistoricalPR28WebhookRouting -count=1`.
