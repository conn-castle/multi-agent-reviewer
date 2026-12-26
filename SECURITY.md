# Security Policy

## Supported Versions

Security fixes are provided only for the latest published release distributed via
the [Multi-Agent Reviewer](https://multiagentreviewer.com) release catalog.
Older pre-launch alpha prereleases (`v0.1.0-alpha.*`) are unsupported.

## Reporting a Vulnerability

Please report suspected security vulnerabilities **privately**:

- **Primary channel:** [GitHub Private Vulnerability Reporting](https://github.com/conn-castle/multi-agent-reviewer/security/advisories/new)
- **Secondary channel (short, non-sensitive reports):** [multiagentreviewer.com/contact](https://multiagentreviewer.com/contact)

**Do not:**
- Open public GitHub Issues for security vulnerabilities.
- Send AWS credentials, IAM keys, GitHub App private keys, AI provider OAuth or
  setup tokens, or private repository source code through any reporting channel.

## Architecture & Trust Boundaries

### Customer AWS Isolation

Multi-Agent Reviewer (MAR) runs inside your own AWS account. The vendor service
(`multiagentreviewer.com`) receives no AWS IAM roles, repository source code,
pull request contents, or AI provider credentials. Connected AI providers
receive the repository code and diffs processed by their respective review
agents.

### Untrusted-PR YOLO Mode & Unrestricted Internet Egress (Critical Trust Boundary)

Repository code, commit history, pull request diffs, and repository-owned
instruction files (`AGENTS.md`, `CLAUDE.md`, native slash-command files) are
**untrusted input**.

- **Unattended native CLI execution:** All five native review CLIs execute
  unattended inside the checked-out PR directory with interactive permission
  prompts and internal agent sandboxes disabled:
  - Codex (`codex`): `-c approval_policy=never`, `-c sandbox_mode=danger-full-access`
  - Claude (`claude`): `--dangerously-skip-permissions`, `--permission-prompts none`
  - Antigravity (`agy`): `--dangerously-skip-permissions`
  - Grok (`grok`): `--permission-mode bypassPermissions`, `--always-approve`
  - Muse (`muse`): `--disable-approval`, `--disable-sandbox`
- **Repository instructions:** During Review, Claude skips project instructions,
  settings and commands. Codex skips project documents and rules and omits
  both repository and bundled skills from its prompt. Grok enforces folder
  trust and disables memory. Muse omits `--yolo` and `--trust-workspace` so
  project rules, skills and MCP servers stay untrusted. **Antigravity still
  loads** `AGENTS.md`, `GEMINI.md`, workspace rules and skills inside the checkout.
  The [native controls](docs/agent-instructions.md#repository-instructions-during-review)
  leave all files and diffs readable. They cannot prevent prompt injection.
- **Normalization and consolidation:** The Normalize and Consolidate stages run
  via Agent Layer with `mode = "yolo"` (`max_depth = 1`), inside an isolated
  empty Git workspace without the PR checkout.
- **Unrestricted outbound egress:** Fargate review tasks launch in VPC public
  subnets (`AssignPublicIp: ENABLED`) with unrestricted IPv4 and IPv6 outbound
  internet egress (`allowAllOutbound: true`, `allowAllIpv6Outbound: true`) so
  native CLIs can reach their AI provider endpoints.

### Blast Radius Inside the Review Container

Each ECS Fargate stage container parent starts as `root` (with a read-only root
filesystem via `readonlyRootFilesystem: true`, `initProcessEnabled: true`, private
writable `/work` and `/tmp`, and dropped Linux capabilities `AUDIT_WRITE`,
`MKNOD`, `NET_BIND_SERVICE`, `NET_RAW`, and `SETFCAP`, while retaining setup
capabilities to prepare `/work/runtime` and enforce `0444`/`0555` read-only PR
checkouts with a post-exit integrity check) and drops privileges to unprivileged
UID/GID `65532` (`NativeUID`) with a strict environment variable allowlist when
spawning the native CLI child process. `providerStage` task roles have explicit
IAM `Deny` policies on `s3:DeleteObject`, `s3:DeleteObjectVersion`,
`/multi-agent-reviewer/license/*` SSM parameters (`ssm:GetParameter`,
`ssm:GetParameters`), and `ssm:GetParametersByPath` (`*`), while GitHub App
private keys and Aurora database secrets are not granted or injected into
provider stage tasks (no explicit IAM `Deny` policy exists for them). At the
bucket level, the `MarAssets/Artifacts` bucket policy (`DenyArtifactDeletion` in
`infrastructure/lib/storage.ts`) denies `s3:DeleteObject` and
`s3:DeleteObjectVersion` to MAR's own IAM roles (`aws:PrincipalArn` `ArnLike`
patterns matching `${stackName}-*`, `MultiAgentReviewer-*`,
`MultiAgentReviewerLifecycle-*`, and `MultiAgentReviewerLifecyc-*`), rather
than `*`, so customer AWS account administrators retain delete authority.

Even with those controls, a malicious pull request or prompt injection can
execute arbitrary commands inside the ephemeral Fargate container and:

1. **Exfiltrate PR source code:** Read the checked-out repository and transmit it
   over the outbound internet connection.
2. **Read and exfiltrate the active provider's credentials:** Access the active
   provider's credential store—the shared provider EFS mount at
   `/var/lib/mar/auth` (for Codex, Antigravity, Grok, and Muse) or the
   `CLAUDE_CODE_OAUTH_TOKEN` environment variable (for Claude).
3. **Access the reusable Fargate task IAM role:** `internal/reviewer/process.go`
   strips `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI` from the native child
   environment (`commonAllow`), while Fargate still exposes its link-local task
   credential endpoint (`169.254.170.2`) over the container network; if the
   credential path or token is obtained or the privilege boundary is bypassed, a
   process can assume the reusable task IAM role (per-run object capabilities
   are not enforced):
   - **Review task roles (`reviewTasks`):** Grant cross-run `s3:GetObject` and
     `s3:GetObjectVersion` on `snapshots/*/*.tar.gz`
     (`snapshots/<run_id>/<sha256>.tar.gz`), `runs/*/prepare/result.json.gz`,
     `runs/*/review/<provider>/*/*/result.json.gz`, and
     `runs/*/review/<provider>/*/*/evidence/launch/*.json`, plus `s3:PutObject`
     on `runs/*/review/<provider>/*/*/result.json.gz` and
     `runs/*/review/<provider>/*/*/output/*.gz`.
   - **Normalize `providerStage` task roles (`normalizationTasks` / `ExtractTask`):**
     Do **not** receive `snapshots/*/*.tar.gz` access; grant cross-run
     `s3:GetObject` and `s3:GetObjectVersion` on
     `runs/*/prepare/result.json.gz`, `runs/*/review/*/*/*/result.json.gz`,
     `runs/*/review/*/*/*/evidence/launch/*.json`, and
     `runs/*/normalize/*/*/result.json.gz`, plus `s3:PutObject` and
     `s3:AbortMultipartUpload` on `runs/*/normalize/*/*/result.json.gz` and
     `runs/*/normalize/*/*/output/??????.gz`.
   - **Consolidate `providerStage` task roles (`consolidationTasks` / `NormalizeTask`):**
     Do **not** receive `snapshots/*/*.tar.gz` access; grant cross-run
     `s3:GetObject` and `s3:GetObjectVersion` on
     `runs/*/prepare/result.json.gz`, `runs/*/execution-input.json`,
     `runs/*/recovery/*/execution-input.json`,
     `runs/*/review/*/*/*/result.json.gz`,
     `runs/*/review/*/*/*/evidence/launch/*.json`,
     `runs/*/normalize/*/*/result.json.gz`,
     `runs/*/normalize/*/*/launch-evidence`,
     `runs/*/consolidate/*/result.json.gz`, and `deployments/*.json`, plus
     `s3:PutObject` and `s3:AbortMultipartUpload` on
     `runs/*/consolidate/*/result.json.gz` and
     `runs/*/consolidate/*/output/??????.gz`.

### Operational Recommendations

- Deploy MAR into a **dedicated AWS Organizations member account**
  (`mar-<github-account>`), separate from production workloads and unrelated
  sensitive data.
- Scope the customer-owned GitHub App strictly to trusted repositories.
- Do **not** run MAR on untrusted public or forked pull requests unless you
  explicitly understand and accept the blast radius described above.

### Additional Security Controls & Limits

- **Credential screening:** Output and publication screening
  (`internal/credential/`) is best-effort defense-in-depth, not a general
  secret-discovery guarantee.
- **Public Function URLs:** `Webhook` and `Management` expose Lambda Function
  URLs (`AuthType: NONE`) protected in application code by GitHub webhook HMAC
  signature verification (`Webhook`) and customer-owned GitHub App OAuth,
  `__Host-` cookies, CSRF protection, and an explicit numeric GitHub user-ID
  allowlist (`Management`). `Webhook`, `Management`, and `ControlHTTP` support
  an opt-in `-c functionUrlConcurrencyCap=<N>` deployment guardrail
  (`reservedConcurrentExecutions`, unset by default).
- **S3 Object Lock, retention, and uninstall:** `MarAssets/Artifacts`
  (`infrastructure/lib/release.ts`) enables S3 Object Lock
  (`objectLockEnabled: true`) without any default `COMPLIANCE` retention, MAR
  writes objects (`internal/artifacts/s3.go`) without per-object `COMPLIANCE`
  retention headers, and no scheduled object-lock renewal exists. MAR
  runtime roles remain blocked from deleting artifacts, while customer AWS
  account administrators retain authority to delete objects (for example, to
  purge accidentally committed secrets or PII beyond `internal/credential/`'s
  best-effort screening) or run a full teardown with `node scripts/uninstall.mjs`
  (`--plan`, `--execute`, `--cleanup-setup-only`, which fails loudly if any
  legacy `COMPLIANCE`-locked objects remain on preexisting buckets). Temporary
  prefixes expire via S3 lifecycle rules (`snapshots/` and `status-queue/` after
  14 days current / 1 day noncurrent; `releases/` after 30 days current / 7 days
  noncurrent).
