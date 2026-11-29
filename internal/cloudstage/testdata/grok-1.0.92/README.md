# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-11-21 (UTC) by the official Grok 1.0.92 binary, reporting
`grok 1.0.92 (b06756fd6256)`. Its 208,487,936-byte raw Linux x86-64 binary has
SHA-256 `add4d201dbf2c0bd6077a36feb55a76939de30bae48dbb06f16b2307d38ceacb`,
computed from the [official download](https://x.ai/cli/grok-1.0.92-linux-x86_64).
Grok publishes no checksum for this download. The [stable feed](https://x.ai/cli/stable)
reported `1.0.92` at qualification.

The candidate worker assembled the checksum-verified runtime from the reusable
provider base. Capture ran as UID 1000 with a read-only root, dropped
capabilities and no-new-privileges. A fresh mode-0700 home initially contained
only a zero-byte authentication placeholder. The configured native
authentication file was mounted read-only over that placeholder. The original
file's identity, size, mode, owner and timestamps were unchanged afterward, and
the placeholder remained empty. Capture tooling handled only file metadata for
the credential file.

One native `agent --no-leader stdio` invocation with vendor network access
accepted ACP `initialize`, `session/new` in a fresh empty Git workspace,
and `_x.ai/bundle/sync`. Closing stdin produced exit 0 after
1.635 seconds. These were the only protocol requests.
The capture sent no prompt, model request, login command or refresh command.
A separate offline invocation without credentials reported the native version.
The capture retained only success and version projections from the protocol
and left private native logs unread. Docker reported the capture container
exited with PID 0 before removal.

The captured `bundled/manifest.json` reports version `public-2026-10-25-r1`.
Its 54,959 bytes have SHA-256
`6d9ea3309008e68ea2cc8f8b5253aebcb0d27e672bc2080d56222482d06797d5`.
Its `checksums["skills/shared/scripts/host.py"]` entry matches the captured helper
(4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`).
The helper is byte-for-byte identical to the
[Grok 1.0.89 capture](https://github.com/conn-castle/multi-agent-reviewer/blob/f3d4e7ad6f921e483bfaaaf6519ad8543919cba9/internal/cloudstage/testdata/grok-1.0.89/README.md).
The manifest bytes differ. The new binary hash, fresh capture and manifest checksum
establish provenance for 1.0.92. The manifest, safe protocol projections,
Docker arguments and termination evidence are retained outside version control
during the 2026-11-21 qualification capture (`cli-upgrade-20261121/grok-capture`).

The runtime test loads this captured helper and checks the pinned version,
Python prerequisite, scratch ownership and mode, writes, and cleanup as
UID 65532 with networking disabled. Native bundle materialization was observed
under UID 1000. The qualification scope ends before a model-backed review.
Recapture on upgrade unless the official binary bytes match a previous capture.
