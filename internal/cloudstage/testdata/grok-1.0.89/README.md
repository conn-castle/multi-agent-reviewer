# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-11-18 by the official Grok 1.0.89 binary, reporting
`grok 1.0.89 (28be5bb1bf65)`. Its 207,850,592-byte raw Linux x86-64 binary has
SHA-256 `a3dface51d9bdc71fd121e0481dd02d9b46a721f7a6b892f756480e9666eba1f`,
computed from `https://x.ai/cli/grok-1.0.89-linux-x86_64`; no vendor-published
checksum is claimed. The official `https://x.ai/cli/stable` feed reported
`1.0.89` at qualification.

The candidate worker assembled the checksum-verified runtime from the reusable
provider base. Capture ran as UID 1000 with a read-only root, dropped
capabilities and no-new-privileges. A fresh mode-0700 home initially contained
only a zero-byte authentication placeholder. The existing configured native
authentication file was mounted separately and read-only over that placeholder;
no private home, session or existing bundle cache was copied or mounted. The
original credential file's size, mode, owner and modification time were unchanged
afterward, and the host placeholder remained empty. Capture tooling did not read,
copy, print or hash credential contents.

One native `agent --no-leader stdio` invocation, with vendor network access,
accepted only ACP `initialize`, `session/new` in a fresh empty Git workspace,
and `_x.ai/bundle/sync`. Closing stdin produced exit 0 after 1.686 seconds.
No login, authentication flow, manual refresh, model prompt or review request
was sent. Version observation was a separate offline invocation without
credentials. Protocol output retained only safe success/version projections;
private native logs were not read. The container's exited state and PID 0
confirmed termination before retirement.

The freshly materialized `bundled/manifest.json` reports version
`public-2026-10-25-r1`. Its complete 54,959 bytes have SHA-256
`4aeec7159dc4628c2bee98b2cd232f189f10f4d658898a23df37728414724038`.
Its `checksums["skills/shared/scripts/host.py"]` matches the captured helper:
4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`.
Helper bytes match the historical Grok 1.0.88 capture, whose
[provenance record is retained in Git](https://github.com/conn-castle/multi-agent-reviewer/blob/7dd13e364b365b1146d847ba6b1c27a97c0c8f19/internal/cloudstage/testdata/grok-1.0.88/README.md);
the manifest hash differs. The fresh
capture, exact binary hash and matching manifest checksum establish provenance;
matching helper bytes alone would not. Exact manifest, safe protocol projections,
Docker arguments and termination evidence remain in the local qualification
artifacts under `.agent-layer/tmp/cli-upgrade-20261118/grok-capture/`.

The runtime test mounts this captured helper only for qualification and checks
the new native version, Python prerequisite, scratch ownership/mode, writes and
cleanup as production UID 65532 with networking disabled. It does not install a
replacement runtime skill or automatically validate capture provenance. Before
upgrading again, recapture unless official binary bytes match a previous capture.
This does not prove native helper invocation during a model-backed review or
native bundle materialization under UID 65532.
