# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-12-13 (UTC) by the official Grok 1.0.112 binary, reporting
`grok 1.0.112 (87734434fd21)`. Its 213,046,504-byte raw Linux x86-64 binary has
SHA-256 `ceafd11e39f97a608b7ff467bc7830a4f2102ae5ca2465445f032c12e2233145`,
computed from the [official download](https://x.ai/cli/grok-1.0.112-linux-x86_64).
Grok publishes no checksum for this download. The [stable feed](https://x.ai/cli/stable)
reported `1.0.112` at qualification.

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
1.710 seconds. These were the only protocol requests.
The capture sent no prompt, model request, login command or refresh command.
A separate offline invocation as UID 65532 without credentials reported the
native version and verified CLI help flags (`--debug-file`, `--single`, `--output-format`, `--model`, `--reasoning-effort`, `--permission-mode`, `--always-approve`, `login --device-auth`). The capture retained only
success and version projections from the protocol and left private native logs
unread. Docker reported the capture container exited with PID 0 before removal.

The captured `bundled/manifest.json` reports version `public-2026-10-25-r1`.
Its 54,959 bytes have SHA-256
`217b0772a284dcc8f884ff0849827c0ee7f351a208ce8529f0130511896215cb`.
Its `checksums["skills/shared/scripts/host.py"]` entry matches the captured helper
(4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`).
The helper is byte-for-byte identical to the
[Grok 1.0.106 capture](https://github.com/conn-castle/multi-agent-reviewer/blob/a43e4070267579bc7529cb5c69f90507ca439d3d/internal/cloudstage/testdata/grok-1.0.106/README.md).
The manifest reports the same version and 54,959-byte size as the 1.0.106 capture because its JSON entries are identical but serialized in a different key order, producing a different raw SHA-256. The new binary hash, fresh capture and manifest checksum
establish provenance for 1.0.112. The manifest, safe protocol projections,
Docker arguments and termination evidence are retained outside version control
from the 2026-12-13 (UTC) qualification capture (`cli-upgrade-20261212/grok-capture`,
named for the local date, UTC-5, on which the upgrade began).

The runtime test loads this captured helper and checks the pinned version,
Python prerequisite, scratch ownership and mode, writes, and cleanup as
UID 65532 with networking disabled. Native bundle materialization was observed
under UID 1000. The qualification scope ends before a model-backed review.
Recapture on upgrade unless the official binary bytes match a previous capture.
