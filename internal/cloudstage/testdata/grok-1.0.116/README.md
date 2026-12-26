# Grok native host helper fixture

`host.py` is the complete, unmodified `skills/shared/scripts/host.py` freshly
materialized on 2026-12-26 (UTC) by the official Grok 1.0.116 binary, reporting
`grok 1.0.116 (d45bc0d81417)`. Its 217,900,104-byte raw Linux x86-64 binary has
SHA-256 `96b7d436d7405eb8b4da5ad5fd9f97c900b8d63175682aa41db119a5ec1c29c0`,
computed from the [official download](https://x.ai/cli/grok-1.0.116-linux-x86_64).
Grok publishes no checksum for this download. The [stable feed](https://x.ai/cli/stable)
reported `1.0.116` at qualification.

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
1.738 seconds. These were the only protocol requests.
The capture sent no prompt, model request, login command or refresh command.
A separate offline invocation as UID 65532 without credentials reported the
native version and verified CLI help flags (`--debug-file`, `--single`, `--output-format`, `--model`, `--reasoning-effort`, `--permission-mode`, `--always-approve`, `login --device-auth`). The capture retained only
success and version projections from the protocol and left private native logs
unread. Docker reported the capture container exited with PID 0 before removal.

The captured `bundled/manifest.json` reports version `public-2026-10-25-r1`.
Its 54,959 bytes have SHA-256
`f6d7555a1f43c38e98f02f244b9b53c2e5471ac7040e8fd0d78aca7df1beeffe`.
Its `checksums["skills/shared/scripts/host.py"]` entry matches the captured helper
(4,139 bytes, mode 0644, SHA-256
`409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`).
The helper is byte-for-byte identical to the
[Grok 1.0.112 capture](https://github.com/conn-castle/multi-agent-reviewer/blob/c5fe66459deac1a5ac0cd64184c2c5e904bd1ea3/internal/cloudstage/testdata/grok-1.0.112/README.md).
The manifest contains the same entries in a different key order. The new
binary hash, fresh capture and manifest checksum establish provenance for
1.0.116. The qualification worktree retained the manifest, safe protocol
projections, Docker arguments and termination evidence outside version
control in `.agent-layer/working/grok-capture`.

The runtime test loads this captured helper and checks the pinned version,
Python prerequisite, scratch ownership and mode, writes, and cleanup as
UID 65532 with networking disabled. Native bundle materialization was observed
under UID 1000. The qualification scope ends before a model-backed review.
Recapture on upgrade unless the official binary bytes match a previous capture.
