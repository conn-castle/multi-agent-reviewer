# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-11-17 by the official Grok 1.0.88 binary, reporting
`grok 1.0.88 (2fe3608f7398)`. Its 207,586,272-byte raw Linux x86-64 binary has
SHA-256 `a33013fe73ea63d2f18df636f90f84060a88712f9932b77cda0447dd83b4bfe5`,
computed from the official download at
`https://x.ai/cli/grok-1.0.88-linux-x86_64`; no vendor-published checksum is claimed.
The official `https://x.ai/cli/stable` feed reported `1.0.88` at qualification.

The capture used the checksum-verified runtime assembled by the candidate
worker from the existing reusable provider base. It ran with a read-only root,
dropped capabilities, no-new-privileges and UID 1000. A newly created mode-0700
native home initially contained only a zero-byte authentication placeholder:
no helper, manifest, bundle cache or other native files existed. Only the
existing configured native authentication file was mounted separately and
read-only over that placeholder. No private home, session or existing native
cache was mounted or copied. The original authentication file's size, mode and
modification time were unchanged afterward, and the host placeholder remained
empty. Credential contents were not read, copied, printed or hashed by the
capture tooling.

With outbound vendor access, one native `agent --no-leader stdio` invocation
accepted only ACP `initialize`, `session/new` in a fresh empty Git workspace,
and `_x.ai/bundle/sync`. Standard input was then closed and the process exited
0 after 1.591 seconds. No login, `authenticate`, manual refresh, model prompt or
review request was sent. Protocol output was reduced to safe success/version
projections; private native logs were not read. Offline version/help checks
are separate from this authenticated invocation. The UID 1000 capture
establishes fresh helper provenance, not native materialization under UID 65532.

The native process materialized `bundled/manifest.json` with version
`public-2026-10-25-r1`. Its complete 54,959-byte file has SHA-256
`4fc6f07bd470d3f6c619f78bb4fa8cc359cb77fd2502ed2c6b9ca73fff33e9a6`.
Its `checksums["skills/shared/scripts/host.py"]` equals the captured helper's
SHA-256. The helper is 4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`.
These freshly generated helper bytes match the former 1.0.77 fixture; the
manifest hash differs. The fresh empty-home capture and matching manifest
checksum establish provenance for the new binary. Old matching helper bytes
or the manifest's version alone would not establish it. The exact manifest,
safe protocol projections, Docker arguments, termination record and binary
provenance are retained with the local qualification report.

This fixture exercises the vendor Python prerequisite and scratch lifecycle in
the prepared provider image as production UID 65532, without credentials or
network access. It is mounted only for the test; it does not replace or install
the runtime skill. The existing test checks the native version and runs the
unmodified helper, checking scratch ownership, mode 0700, writes and cleanup.
It does not validate capture hashes or the manifest record. Before upgrading,
manually verify binary, helper and manifest provenance and recapture unless
the official binary bytes match a previous capture. This does not prove native
helper invocation during a review or successful model-backed normalization.
