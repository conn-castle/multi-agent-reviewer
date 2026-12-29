# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-12-29 (UTC) by the official Grok 1.0.122 binary, reporting
`grok 1.0.122 (6601fc1d2a9d)`. Its 239,843,208-byte raw Linux x86-64 binary has
SHA-256 `a13cf78925562bfd98517f272675d735f6881b4983ca40862bc89dee8f9e87f3`,
computed from the [official download](https://x.ai/cli/grok-1.0.122-linux-x86_64).
Grok publishes no checksum for this download. The [stable feed](https://x.ai/cli/stable)
reported `1.0.122` at qualification.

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
1.680 seconds. These were the only protocol requests.
The capture sent no prompt, model request, login command or refresh command.
A separate offline invocation as UID 65532 without credentials reported the
native version and verified CLI help flags (`--debug-file`, `--single`, `--output-format`, `--model`, `--reasoning-effort`, `--permission-mode`, `--always-approve`, `login --device-auth`). The capture retained only
success and version projections from the protocol and left private native logs
unread. Docker reported the capture container exited with PID 0 before removal.

The captured `bundled/manifest.json` reports version `public-2026-10-25-r1`.
Its 54,959 bytes have SHA-256
`a163f2344dc9e500fef74d3d96cd798b901aa97078db02bb8cac5dbc406013bc`.
Its `checksums["skills/shared/scripts/host.py"]` entry matches the captured helper
(4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`).
The helper is byte-for-byte identical to the
[Grok 1.0.121 capture](https://github.com/conn-castle/multi-agent-reviewer/blob/ac4c7cbb23a6284b3921d06ea04cf807d2bc8259/internal/cloudstage/testdata/grok-1.0.121/README.md).
The manifest contains the same entries in a different key order. The new
binary hash, fresh capture and manifest checksum establish provenance for
1.0.122. The qualification worktree retained the manifest, safe protocol
projections, Docker arguments and termination evidence outside version
control in `.agent-layer/working/grok122/capture`.

The runtime test loads this captured helper and checks the pinned version,
Python prerequisite, scratch ownership and mode, writes, and cleanup as
UID 65532 with networking disabled. Native bundle materialization was observed
under UID 1000. The qualification scope ends before a model-backed review.
Recapture on upgrade unless the official binary bytes match a previous capture.
