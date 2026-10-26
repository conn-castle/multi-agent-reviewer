# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
captured on 2026-10-24 using the official Grok 1.0.70 binary. Its binary SHA-256
is `22d281c5964c5444147328096ba2a221f3f0874c6858e27c825656a80f6e58e9`.

The native ACP session initialized in a fresh Git workspace and native home in
an isolated development-account Fargate task, running as UID 65532. It used the
existing dashboard-connected account through the provider's private EFS access
point. No credentials were copied or returned. No `authenticate` call, browser
sign-in, model prompt, or review was sent. Native credential refresh remained
provider-owned. The task stopped successfully before the capture was accepted.

The supported `_x.ai/bundle/sync` returned `updated=true`, version
`public-2026-10-20-r1`, and `skillsCount=0`. The helper was present in the fresh
home after native initialization and sync. This native version retained no
checksum-bound bundle manifest matching the capture search; no manifest or
archive checksum is claimed. Provenance is the checksum-pinned official binary
and the exact helper it materialized in that fresh native home.

The helper is 4139 bytes, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`.
Its freshly captured bytes are identical to the previous 1.0.67 fixture.

This fixture exercises the vendor Python prerequisite and scratch lifecycle in
the built provider image without credentials or model requests. It is mounted
only for the test; it does not replace or install the runtime skill. The test
requires the matching native version, so an upgrade must recapture the helper.
It does not prove that the native CLI invokes the helper during a review.
