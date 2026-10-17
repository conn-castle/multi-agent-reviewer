# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
captured on 2026-10-16 using the official Grok 1.0.62 binary. Its binary SHA-256
is `2a46d9e4d7ebd7a9cff7f95716714b19dad5f21dd2a497822400b1fb128969aa`.

The native ACP session initialized in an isolated Git workspace and Grok home
using an existing cached-token session and the advertised `grok.com` authentication method. The supported `_x.ai/bundle/sync` call
reported `updated=true`, bundle `public-2026-10-09-r1`, and 412 distributed
skills. No model prompt or review was sent. The native helper appeared after
this sync and was copied directly without modification (4139 bytes). Its SHA-256
is `409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`;
the captured bytes are identical to the previous 1.0.60 fixture.

The bundle's `manifest.json` SHA-256 is
`0daeafed079487acf0225301d9976cdcc611b1e3dfcc6fb2a2a9e900a8ef15fa`.
Unlike the prior bundle, this manifest contains an empty checksum map; it does
not independently attest the helper digest. Provenance is the official binary
and the exact helper it materialized in a fresh native home. The bundle archive
was not retained by native sync, so no archive digest is available.

This fixture exercises the vendor Python prerequisite and scratch lifecycle in
the built provider image without credentials or model requests. It is mounted
only for the test; it does not replace or install the runtime skill. The test
requires the matching native version, so an upgrade must recapture the helper.
It does not prove that the native CLI invokes the helper during a review.
