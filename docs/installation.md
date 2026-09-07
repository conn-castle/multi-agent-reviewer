# Installing on AWS

`mar` installs a packaged release into your AWS account. The installer does not
need this repository, Go, Node.js, CDK, or Docker. Release archives contain one
self-contained binary for Linux/macOS, on amd64 or arm64. Homebrew distribution
is planned separately.

## Prerequisites

- A published release and permission to download its private GitHub assets and
  GHCR packages. Releases remain private during development.
- AWS credentials for a dedicated disposable or non-production account and
  region. For this initial installer, use a short-lived administrator
  deployment identity (IAM Identity Center / SSO or an assumed role); it
  creates IAM roles and policies. Do not use a production account.
- A commercial AWS region supporting Aurora PostgreSQL 16.13 and Serverless v2
  auto-pause. Other AWS partitions are not supported by this installer.
- At least 101 available unreserved Lambda concurrency slots before installation.
  One slot is reserved for reporting, leaving AWS's required unreserved minimum.
  Low-quota accounts must obtain a regional quota increase first. The installer
  checks this before creating resources; it does not submit quota requests.
- Fargate capacity/quota for the workflow: one live review can run four 1-vCPU
  provider tasks concurrently; overlapping reviews need additional headroom.
  The credential-free fixture uses smaller tasks and does not prove native-review
  capacity. AWS can still reject deployment or execution for other account limits;
  the installer reports those errors instead of claiming readiness.

Storage and request charges apply, and verification runs billable AWS tasks.
Aurora and review workers can scale to zero; retained S3, ECR, EFS, database
storage, and backups are not free.

## Download

Choose an available release and your platform. This example uses an Apple Silicon
Mac; replace `darwin_arm64` with `darwin_amd64`, `linux_arm64`, or `linux_amd64`.
The GitHub CLI is one way to download private assets, not an installer dependency.

```bash
gh release list --repo conn-castle/multi-agent-reviewer
export MAR_VERSION='<published-version>'
export MAR_ARCHIVE="mar_${MAR_VERSION}_darwin_arm64.tar.gz"
gh release download "$MAR_VERSION" --repo conn-castle/multi-agent-reviewer \
  --pattern "$MAR_ARCHIVE" --pattern checksums.txt
awk -v archive="$MAR_ARCHIVE" '$2 == archive { print }' checksums.txt | shasum -a 256 --check
tar -xzf "$MAR_ARCHIVE"
./mar version
```

Move `mar` to a directory on your PATH if desired; it needs no adjacent data files
and never modifies or updates its executable. Checksums detect download corruption;
their trust comes from the same authenticated release channel, not a separate signature.

## Install

Configure AWS access explicitly. For IAM Identity Center / SSO, use device login:

```bash
aws sso login --profile your-profile --use-device-code --no-browser
```

Follow the link and device code printed by AWS. The installer uses the normal AWS
credential chain; it does not copy AWS credentials into files or container images.

For private GHCR images, set `MAR_RELEASE_USERNAME` and `MAR_RELEASE_TOKEN` securely
in the environment. Use a GitHub username and a token with `read:packages` and access
to these packages; authorize the token for organization SSO if required. Do not put
the token on a command line or in a tracked file. These are download credentials,
not the GitHub App or native-provider credentials used by reviews. Public images
can be read without these variables when distribution becomes public.

```bash
./mar install --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

`--account` is an expectation, not a way to select credentials: a mismatched
authenticated account fails before any resources are changed. The CLI prints the
account, region, release, and resource summary, then asks you to type the account
number. `--yes` skips only that confirmation, not identity or prerequisite checks.

Installation performs these steps:

1. Check AWS identity, existing stack ownership, Lambda quota, and release image access.
2. Create `MarAssets`: a private, encrypted, versioned S3 bucket and private ECR repository.
3. Copy seven digest-pinned images into ECR in your account/region, without Docker.
4. Upload the embedded CDK-generated application template and create `MultiAgentReviewer`.
5. Report CloudFormation completion and the verification command.

No existing bucket, CDK bootstrap stack, development-account resources, or stored
provider credentials are assumed. Templates and image digests are embedded in the
binary; CloudFormation owns deployed stack state. GitHub download credentials are
not passed to AWS tasks or persisted by the installer.

Rerunning the same release reuses its completed stacks and identical image tags.
An interrupted create can be waited on again. A differently owned/versioned stack
or a failed deployment produces an explicit error; this command does not adopt,
upgrade, repair, or delete it. If the local process stops, an already-started AWS
deployment continues. Inspect CloudFormation events before resolving failures.

## Verify infrastructure

```bash
./mar verify --profile your-profile --account YOUR_12_DIGIT_ACCOUNT --region us-east-1
```

This runs the existing credential-free hosted fixture through real preparation,
parallel fixture reviewers, normalization, and history finalization. It includes
one simulated provider failure to exercise sibling isolation. It does not invoke
native subscription agents or write to GitHub. The execution ARN and result are printed.

**Infrastructure installed does not mean onboarding is complete.** GitHub connection
parameters default to unconfigured, the public webhook URL is absent, and no provider
credentials are created. GitHub/provider onboarding is the next product increment.
Existing operator-only hosted authentication commands remain documented separately.

## Data retention and removal

There is no `mar uninstall` command. Removing CloudFormation stacks is not a data wipe:
S3/ECR storage, EFS authentication, Aurora, and database credentials are retained;
Aurora also has deletion protection. The application bucket policy denies deletion
of review artifacts even to administrators. Any intentional teardown/data destruction
must explicitly account for retained resources and requires separate authorization.

## Producing a release (maintainers)

The release workflow runs when an authorized version tag is pushed. It builds and
publishes the seven private GHCR images, pins their digests, synthesizes both templates
from TypeScript CDK, and cross-compiles four Go binaries. It creates a **draft** GitHub
release containing archives, `checksums.txt`, and the embedded `release.json` for inspection.
Publishing the draft is a separate human action. Do not change package visibility
to public until public distribution, including third-party redistribution rights,
has been reviewed. Never include native authentication in the image build context.

Images use `ghcr.io/conn-castle/mar/<target>`. The first release workflow creates
these packages using its own `GITHUB_TOKEN`, so GitHub connects them to this
repository and grants workflow access automatically. No manual package setup or
additional publishing token is required. Let the workflow create these packages;
publish any separate development demos outside this namespace.

Before pushing, the workflow requires each destination to be absent or private.
Each authenticated push verifies workflow write access, and the workflow checks
package privacy afterward. GitHub omits repository metadata from package API
responses to `GITHUB_TOKEN`, so that field is not used as a release gate.
The old public `multi-agent-reviewer/*`
packages and private `multi-agent-reviewer-release/*` demo packages are separate;
existing installations continue using their embedded image references.

For packaging an already-published set of images, `scripts/package-release.mjs`
takes a version, an `images.json` mapping of the seven targets to GHCR digest
references, and a new output directory. Packaging requires Go, Node/npm dependencies,
and `tar`, but no AWS access. It never uploads artifacts. Source `go build ./cmd/mar`
supports help/version but deliberately refuses installation without generated release
assets; placeholder images must never be published as a release.
