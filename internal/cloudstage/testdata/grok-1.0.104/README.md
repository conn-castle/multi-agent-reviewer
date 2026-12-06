# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-12-06 (UTC) by the official Grok 1.0.104 binary, reporting
`grok 1.0.104 (c886b8920efa)`. Its 207,626,248-byte raw Linux x86-64 binary has
SHA-256 `04d1d6192c3e9f0f3ae1b646444309d79e6fa9ec02bbcc7ba57f384b8d0406b1`,
computed from the [official download](https://x.ai/cli/grok-1.0.104-linux-x86_64).
Grok publishes no checksum for this download. The [stable feed](https://x.ai/cli/stable)
reported `1.0.104` at qualification.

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
1.963 seconds. These were the only protocol requests.
The capture sent no prompt, model request, login command or refresh command.
A separate offline invocation as UID 65532 without credentials reported the
native version and verified CLI help flags (`--debug-file`, `--single`, `--output-format`, `--model`, `--reasoning-effort`, `--permission-mode`, `--always-approve`, `login --device-auth`). The capture retained only
success and version projections from the protocol and left private native logs
unread. Docker reported the capture container exited with PID 0 before removal.

The captured `bundled/manifest.json` reports version `public-2026-10-25-r1`.
Its 54,959 bytes have SHA-256
`654add4c4875463700f965d912b020229f778978eace4378168d5f90853d4fb4`.
Its `checksums["skills/shared/scripts/host.py"]` entry matches the captured helper
(4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`).
The helper is byte-for-byte identical to the
[Grok 1.0.100 capture](https://github.com/conn-castle/multi-agent-reviewer/blob/ca7919dfbae38dc5832137a2056eba156f84b2e0/internal/cloudstage/testdata/grok-1.0.100/README.md).
The manifest reports the same version and 54,959-byte size as the 1.0.100 capture because its JSON entries are identical but serialized in a different key order, producing a different raw SHA-256. The new binary hash, fresh capture and manifest checksum
establish provenance for 1.0.104. The manifest, safe protocol projections,
Docker arguments and termination evidence are retained outside version control
from the 2026-12-06 qualification capture (`cli-upgrade-20261206/grok-capture`).

The runtime test loads this captured helper and checks the pinned version,
Python prerequisite, scratch ownership and mode, writes, and cleanup as
UID 65532 with networking disabled. Native bundle materialization was observed
under UID 1000. The qualification scope ends before a model-backed review.
Recapture on upgrade unless the official binary bytes match a previous capture.
