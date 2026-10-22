# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
captured on 2026-10-22 using the official Grok 1.0.67 binary. Its binary SHA-256
is `ce33b1a29e37901f56fe59916cda7a1149e6fd377118f918e90d89f9abb52a51`.

The native ACP session initialized in an isolated Git workspace and Grok home
using an existing cached-token session and the advertised `grok.com` authentication method. The supported `_x.ai/bundle/sync` call
reported `updated=true`, bundle `public-2026-10-20-r1`, and 412 distributed
skills. No model prompt or review was sent. The native helper appeared after
this sync and was copied directly without modification (4139 bytes). Its SHA-256
is `409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`;
the captured bytes are identical to the previous 1.0.62 fixture.

The bundle's `manifest.json` SHA-256 is
`496e1d754afe9d962a81f8a11e896a5f37cadace2c9d3ab388d3895f4a4a93a8`.
Its checksum map lists `skills/shared/scripts/host.py` with the helper SHA-256
above. Provenance is the official binary, the exact helper it materialized in a
fresh native home, and that bundle manifest entry. The bundle archive was not
retained by native sync, so no archive digest is available.

This fixture exercises the vendor Python prerequisite and scratch lifecycle in
the built provider image without credentials or model requests. It is mounted
only for the test; it does not replace or install the runtime skill. The test
requires the matching native version, so an upgrade must recapture the helper.
It does not prove that the native CLI invokes the helper during a review.
