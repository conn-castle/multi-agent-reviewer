# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
captured from the authenticated, separately distributed platform bundle using
the official Grok 1.0.50 binary (`c58f321264ba`). The binary SHA-256 is
`c80de0155706ff2d995623887b102f2d0abd2c62b2643dea3a0cebaf7dd724d5`.

The supported CLI bundle sync used an existing configured cached-token session
against `https://cli-chat-proxy.grok.com/v1`, with an initially empty isolated
Grok home. Sync reported `updated=true` between
`2026-10-08T17:28:10.661925Z` and `2026-10-08T17:28:13.587848Z` and wrote bundle
`public-2026-09-29-r1`. The helper was copied directly from that capture without
modification (4139 bytes). Its SHA-256 is
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`.

Provenance is the captured helper file plus the matching bundle manifest:
`bundled/manifest.json` has SHA-256
`ee085d91cb51dee66e7b27a382b4c92c18c277acd892337f8cafaea723bc993b`, and its checksum
for `skills/shared/scripts/host.py` matches the helper above. No `bundle.json`
or bundle archive remained after sync, so an archive digest is unavailable.
The freshly captured helper bytes are identical to the previous Grok 1.0.46
fixture; that equality was verified against this capture.

This fixture exercises the vendor's Python prerequisite and scratch lifecycle
in the built provider image without credentials or model requests. It is mounted
only for the test; it does not replace or install the runtime skill. The test
requires the matching native version so an upgrade must recapture the helper.
It does not prove that the native CLI loads or invokes the fixture.
