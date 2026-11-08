# ECR Public release distribution

Issue #98 makes the source path interface5 only. Official images use one actual
publisher alias and exactly nine repositories:
`public.ecr.aws/<alias>/mar/<target>@sha256:<digest>`. All targets, templates,
linux/amd64 single-platform validation and the original `Bundle.ID()` algorithm
remain required. A release artifact's byte SHA-256 is separate from that ID.

`package-browser-release` copies the exact preparation worker and original `release.json`
(maximum 2 MiB) without reserializing it. `manifest.json` identifies interface5,
the release ID, and the worker/release byte lengths and SHA-256 values. The browser metadata
packager has no registry credentials, image downloads, `images/`, OCI export or `bundle.tar`.
The website signs version-pinned private worker/metadata objects only; image
payloads never pass through the website or its API. The release preparation
worker downloads the pinned artifacts to compute runtime digests.
Public image availability does not grant commercial-use licensing. Existing
account binding, administrator verification, license/link proofs, renewal,
CSRF and customer-owned deployment controls still apply.

## Publisher prerequisites and publication gates

The vendor account is **555566667777**, region **us-east-1**. On October 30,
2026, authorized release preparation provisioned the
`mar-ecr-public-publisher` stack with nine empty retained repositories, the
GitHub OIDC provider and `MarECRPublicPublisher` role. The verified ACTIVE public
alias is **v4f0t3y0**. Repository Actions variables `MAR_ECR_PUBLIC_ALIAS` and
`MAR_ECR_PUBLIC_PUBLISHER_ROLE` are configured and read back. No release image has
been published; exact-base native acquisition and real AWS upgrade qualification
remain prerequisites to publication/cutover.

Read-only policy simulation allowed inventory/push in `mar/trusted` and denied
unrelated repository writes and deletion. The policy readback covers all nine
repositories. An actual GitHub OIDC publisher invocation is still required; a
policy simulation is not that proof.
AWS accounts **111122223333** and **333344445555** contain protected installations
and accumulating data. Neither installation nor its data is disposable; do not
use either for destructive qualification, reset or cleanup. The October 30
qualification authorization covers only new, uniquely owned synthetic fixtures
in separately inspected `333344445555` / `us-west-2`. It grants no standing
permission for later tests or changes to existing resources. Both accounts'
existing installations, history and recovery material remain protected.

`infrastructure/ecr-public-publisher.json` is the canonical, reviewable publisher
template. Edit it directly. Inspect the deployed stack and all
existing resources before provisioning or updating publisher infrastructure.
The tracked template owns the OIDC provider and retains it and all nine
repositories. Its existing repository/OIDC identities match the original deployed stack; the additive artifact resources below still need deployment. Import or
reconcile any preexisting provider rather than recreating it or removing its
retained ownership record. Import or reconcile existing repositories instead of
replacing them. Its role trusts only audience `sts.amazonaws.com` and
`repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v*`.
The direct read-only GitHub API response for
`repos/conn-castle/multi-agent-reviewer/actions/oidc/customization/sub` reported
`use_default=true`, `use_immutable_subject=true` and that repository-ID prefix.
Recheck the actual subject before provisioning. This is repository/tag scope,
not workflow-only enforcement. The active `Owner release tags` ruleset restricts
creation, update and deletion of flat `refs/tags/v*` and nested
`refs/tags/v*/**/*` tags to the numeric GitHub owner
`nicholasjconn` (350756). The owner can still intentionally run a tagged workflow;
review every workflow that can request OIDC on a release tag. Required branch CI
checks remain enforced separately.
[GitHub documents that AWS does not support custom OIDC claims](https://docs.github.com/en/actions/how-tos/secure-your-work/security-harden-deployments/oidc-in-aws);
no `job_workflow_ref` IAM condition or subject-setting mutation is used. ECR push permissions cover
only those repositories, without create/delete/policy writes. Authentication
uses OIDC, with no long-lived AWS keys. The AWS credentials action is pinned to
commit `8e892652a41b1e9ca2f311aa8742dfd36271f739`, verified against upstream during
implementation (2026-10-28 UTC).

The package job uses the separate retained `MarECRPublicPackageReader` role,
added by this template, with only `ecr-public:GetAuthorizationToken` and
`sts:GetServiceBearerToken`. It cannot push images, write S3 artifacts or mutate
infrastructure. Its trust uses `StringEquals` for audience `sts.amazonaws.com`
and the exact immutable environment subject
`repo:conn-castle@256624241/multi-agent-reviewer@1355324347:environment:release-package-reader`.
That subject cannot match the existing publisher's tag-form trust; the publisher
role, its grants and all preexisting resources remain unchanged.

Before using this workflow, the owner must create the GitHub environment
`release-package-reader` and restrict its deployment policy to `v*` tags, inspect
and deploy the additive reader-role change without replacing existing resources,
and configure `MAR_ECR_PUBLIC_READER_ROLE` from `PackageReaderRoleArn`.
Referencing an unconfigured environment may automatically create it without
protections. These are setup prerequisites, not actions performed by this code
change. Verify the actual minted environment subject and assumed reader role
before a live release; retained API subject settings and offline tests do not
establish that live proof.

The pinned credential action supports `output-env-credentials: false` with
`output-credentials: true`. Only the `package-release.mjs` invocation consumes
those outputs; subsequent Go/Node artifact packaging and draft creation do not
inherit that session through `GITHUB_ENV`. The Go build and CDK synthesis children
receive an explicit environment allowlist; only the native-pin child additionally
receives the reader access key, secret and session token. For local release
packaging, export that already-assumed session as `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. All three must be nonblank;
canonical image validation precedes that check and AWS configuration loading.
Pins bind an explicit static credentials provider to that session, so forwarded
`HOME` cannot select default-profile, SSO, web-identity, container or IMDS
credentials. Shared AWS config and credentials files are explicitly ignored,
so `HOME` cannot redirect the signed authorization request or supply TLS settings.
The explicit `AWS_CA_BUNDLE` environment input remains supported. Profile
selection and role/OIDC configuration variables are not forwarded. Common proxy variables (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and
lowercase forms), `SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`, and Go
settings `GOFLAGS`, `GOPRIVATE`, `GONOSUMDB`, `GOINSECURE`, `GOENV` are preserved.
`AWS_CA_BUNDLE` is a pins-only TLS setting, not a credential selector. Arbitrary
`npm_config_*` values, which can contain tokens, are not forwarded. None of
these children receives the runner's OIDC request inputs. This reduces credential inheritance, not access by
malicious code in the same job: all package-job steps have OIDC minting capability,
limited by the dedicated environment subject's reader trust. Review environment
jobs alongside every tag job capable of requesting OIDC.

ECR Public login requires both `ecr-public:GetAuthorizationToken` and
`sts:GetServiceBearerToken`. The bearer dependency allows `Resource: "*"` without
requiring caller service context, following the [AWS bearer-token policy example](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_bearer.html)
and [ECR Public policy example](https://docs.aws.amazon.com/aws-managed-policy/latest/reference/AmazonElasticContainerRegistryPublicPowerUser.html).
Tokens work only in the generating service and region. Repository writes remain
limited to the nine exact repository ARNs above.

Before the first authorized publication, the release workflow must probe
**verified preexisting empty** vendor public repositories with the intended
OIDC publisher identity. After authentication,
`node scripts/publish-public-release.mjs --probe` runs before any image build or
push. This read-only command requires the exact tagged revision/run identity and
publisher role session. It records the CLI version, identity, ref/SHA and raw
complete, untargeted inventories for all nine repositories. AWS CLI automatic
pagination has no item limit or image-ID filter; residual pagination tokens,
malformed output and API errors fail the job instead of implying tag absence.

Expected first-publication absence is a successful complete inventory with
`imageDetails: []`. The [public DescribeImages API](https://docs.aws.amazon.com/AmazonECRPublic/latest/APIReference/API_DescribeImages.html)
documents an error for a requested missing image but does not establish empty
untargeted-inventory behavior. Preserve the actual observations; a private-ECR
response or synthetic fixture does not prove this live public-registry behavior.
An SSO administrator successfully inventoried all nine empty repositories during
initial provisioning. The real publisher-identity probe remains unperformed;
the workflow preserves this first-publication probe before image publication.
The administrator results do not substitute for the probe.

The publication artifact retains successfully captured JSON observations and CLI
version even when a later step fails. Failed AWS-call diagnostics remain in the
workflow log; they are not successful or complete inventory receipts. An API
failure stops publication and must be investigated, including
`ImageNotFoundException` on an untargeted inventory. Successful probe completion
is a prerequisite to an authorized first push; it does not qualify native acquisition or upgrades.

When provisioning another authorized publisher, configure
`MAR_ECR_PUBLIC_PUBLISHER_ROLE` and the **observed ACTIVE** `MAR_ECR_PUBLIC_ALIAS`
as repository Actions variables only after inspecting actual resource identities.
The current vendor variables are already configured; actual OIDC verification
remains a later, distinct workflow step. The publisher verifies STS account, alias,
repository ARNs and URIs before building. Alias validation follows the
[AWS RegistryAlias rule](https://docs.aws.amazon.com/AmazonECRPublic/latest/APIReference/API_RegistryAlias.html):
2–50 characters, `[a-z][a-z0-9]+(?:[._-][a-z0-9]+)*`.

The publisher derives a bounded `candidate-<sha256>` tag from the release version
and exact `GITHUB_SHA`. Each target is built and pushed **once** to that stable
candidate with Docker v2 media types, linux/amd64, no attestations/index and
explicit source, revision, release and target labels. An existing candidate is
verified and reused; it is never rebuilt or overwritten. Builds/pushes have an
explicit 1800-second bound; metadata/login/inspection/promotion calls have a
120-second bound. Timeout diagnostics identify the operation and preserve/retry
procedure. Cold production build duration still needs CI measurement.

For every candidate, hash the exact buildx raw stdout bytes (no trim, newline
insertion or reserialization), check the digest and schemaVersion 2, require
Docker config/layer media types and valid digest/size descriptors, then verify
linux/amd64 and all source labels. The upstream
[buildx raw printer preserves bytes without adding a newline](https://raw.githubusercontent.com/docker/buildx/master/util/imagetools/printers.go).
Small manifest and provenance records live under
`.agent-layer/tmp/release-images/candidate-<sha256>/`; image bytes remain in
BuildKit/the local daemon/registries, without retained full-image export archives. CI retains these small JSON records even after failed or
interrupted publication, in a separate artifact for each run attempt. Preserve
active-candidate records and qualification evidence in the operator inventory
before CI artifact retention expires; successful release pins remain in the
GitHub release assets. After all nine candidates pass, preflight **all** version
tags before any release-tag promotion. Candidate pushes necessarily precede
this conflict preflight; each exact base is scanned before upload.
Recheck each version tag immediately before its write, skip an identical digest
and refuse any different digest. Promote the same verified manifest file with
[ECR Public PutImage](https://docs.aws.amazon.com/cli/latest/reference/ecr-public/put-image.html),
passing both the expected `--image-digest` and required `--image-tag`. Verify the
version-tag digest and raw manifest/media/platform/labels on readback. No second
build or layer copy is part of promotion.

An interrupted candidate push or partial version-tag promotion resumes with the
same version/revision and existing candidate pins, including when the first
attempt stopped before local build metadata was written. Failed candidate
verification requires investigation; retry never replaces its tag. A saved local
candidate pin that disappears or changes in the registry blocks retry rather
than rebuilding or repinning it. CLI fixture
regressions exercise this real orchestration, exact byte corruption, source
label mismatch, last-target conflict before any promotion and partial retry.
These are synthetic local boundary tests; no actual public push has occurred.
Publication is serialized by the `release-public` workflow concurrency group.
ECR Public tags are mutable: keep this role as the sole automated writer and
serialize any separately authorized human writer with releases. Installation
identity always uses digests. The role has no retirement permissions. Required
CLI upgrade/native/integration gates and the draft human release remain intact.

## Customer-AWS native acquisition

The nine public targets are payload-free bases. Five provider runtimes are
prepared in customer AWS by the SHA-pinned target worker using
`internal/install/native-tools.json`. That one inventory contains official URLs,
versions, checksums, layouts, environment settings and extraction limits. al and
gh remain checksummed Dockerfile downloads. Ordinary third-party notices are
copied into every image; the former clearance ledger and its manual release gate
have been retired. Mechanical checks retain notice inheritance and ADD checksums.
The publisher scans every layer of each exact built base before uploading that
same image and verifies the actual published manifest/config identities.

`release.json` retains all nine public base references in `images`. Its required
`native_tools`, `native_recipe`, `native_worker_sha256` and five-entry
`prepared_images` bind the recipe, exact preparation worker and expected runtime
manifest digests into the original Bundle ID. Management always uses its
unchanged public base digest. No prepared runtime is assigned a public URL.

Packaging builds one Linux/amd64 worker, executes its internal native-pin mode
against the actual published bases using authenticated ECR Public reads, and
constructs the release with those pins. Canonical image input validation precedes
AWS credential loading and authorization in us-east-1. Credential/token failures
stop without anonymous fallback or a successful native-pin output. Local daemon
preparation remains credential-free.
`package-browser-release --worker <that binary>` verifies the worker hash and
copies it without rebuilding. Local image qualification runs the same assembler
against its exact local bases and verifies Docker config/rootfs transport
identity separately from registry manifest identity. Same-worker determinism is
required; Go compression output across different toolchains is not assumed.

Preparation checks the immutable private final tag before any public/vendor
access. Matching expected pins are reused; conflicts fail without overwriting.
Downloads use a dedicated credential-free HTTPS client, bounded redirects,
public-address validation, checksum verification, safe bounded extraction and
finite transient retries. Retry-After is capped and cancellation interrupts waits.
Completed providers and already uploaded layers survive retries. Partial vendor
downloads are restarted; byte-range resumption is not promised.

Fresh setup provisions the private repository, prepares all nine final images,
then deploys them. Cached GitHub/completion phases read private expected runtime
pins. Upgrades first cache the exact target worker and prepare all nine private
images while the current version continues serving reviews. Owned CodeBuild
jobs retry transient failures automatically within bounded budgets. Cancellation
stops only registered preparation builds and proves termination. A final
private-pin/source/withdrawal check precedes the atomic handoff to maintenance:
admission closes once; writers stay open until admitted reviews drain. Existing
independent encrypted backup, plan, apply, verification and replay follow. Image
apply steps verify prepared private pins without external vendor/public reads.
MAR release metadata is still revalidated before planning and committing apply
ownership, preserving the existing withdrawn-release guard. This does not
repeat provider downloads or public image pulls.
No preparation receipt store replaces authoritative ECR pins.

Installer interface 5 and lifecycle protocol `mar-lifecycle/1` retain their outer
contracts. New bundles require complete acquisition metadata; old workers drop
these fields when hashing, so they cannot match the new catalog Bundle ID.
Original saved worker/release bytes remain independently pinned. Ordinary
account listing, status, renewal and disconnect remain provenance independent.

Source qualification cannot replace real customer-AWS acquisition and upgrade
qualification. Two post-cutover releases A and B, with immutable worker/base/
runtime identities and compatible source metadata, must qualify A→B in separate
synthetic fixtures before a production pointer update. Existing recovered history,
backup evidence and installations are preserved. This implementation makes no
claim that an older controller can automatically adopt the new release contract.

## Public original release artifacts

The private GitHub repository's release assets are not an anonymous transport.
Original interface5 worker/metadata, sidecars and notices instead use the retained
private versioned S3 bucket and CloudFront OAC resources in the vendor publisher
template. This additive template change still requires an actual stack update;
local fixture tests establish no deployed bucket, CDN, OIDC or publication proof.
Before deployment, inspect a change set: none of the existing nine repositories,
OIDC provider or physical `MarECRPublicPublisher` role may be removed or replaced.
Their trust and original ECR policy remain unchanged. All new origin resources
and the role have retain policies. S3 uses AES256, BucketOwnerEnforced and all
four public-access blocks. Only the exact distribution can anonymously serve
`releases/*` and `qualification/*` through OAC; the bucket stays private.

CloudFront uses its managed `cloudfront.net` domain, HTTPS-only GET/HEAD, a
regional REST origin, SigV4-always OAC, `Compress: false` and the managed
[CachingOptimizedForUncompressedObjects policy](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/using-managed-cache-policies.html#managed-cache-policy-caching-optimized-uncompressed).
The default certificate has no configurable minimum-TLS claim. Error-cache TTLs
are zero for 403/404 (S3's minimum can still be one second). The publisher retries
public readback finitely rather than treating propagation failures as success.

`publish-public-release.mjs --probe` requires valid `ArtifactBucketName`,
`ArtifactDistributionDomainName` and `ArtifactDistributionId` from the actual
`mar-ecr-public-publisher` stack before any image push. No copied CDN/bucket
repository variables are used. The artifact helper verifies vendor STS account
555566667777, region us-east-1, stable stack ARN/status and those outputs before
object calls. Release mode also requires the exact tagged source/run and
`MarECRPublicPublisher/mar-release-<run_id>` session. The role can only Put/Get
`releases/*`, plus DescribeStacks on the exact publisher stack. It has no bucket
list, delete, policy or distribution mutation permissions.

The package job obtains only the dedicated reader session described above for
native-pin computation. After native preparation and the canonical Go packager,
the offline `--prepare` operation
copies exactly these nine original files into a new package:

- `worker`, `release.json`, `manifest.json`, `compatibility.json`, `checksums.txt`;
- `third-party/README.md`, `third-party/agent-layer-LICENSE.txt`,
  `third-party/gh-LICENSE.txt`, `third-party/go-dependencies.txt`.

It also records `cohort.json`: original repository/revision/version/run lineage,
the Go-established Bundle ID and every allowlisted file's byte hash/length. The
worker/release are verified against the ORIGINAL packager manifest, native worker
hash and sidecar pins, without rebuilding or serializing a second Bundle ID.
Worker maximum is 128 MiB, release/sidecar/manifest/notices 2 MiB and checksums
64 KiB. Native provider payloads, logs and private configuration are not inputs.

Package uploads this immutable Actions artifact before creating the existing
private draft. The separate `publish-artifacts` OIDC job downloads only its
numeric artifact ID, not a name, tag asset lookup or rebuilt package. It installs
no dependencies, builds nothing and makes no provider downloads. A failed public
job can rerun against the original package; its source attempt may differ from
the new publication attempt. Its failure leaves the draft private and fails the
release workflow. Per-attempt private receipts upload even after failure; retain
both originals and receipts in the operator inventory before Actions expiry.

Release keys are computed, never caller supplied:
`releases/<version>/<BUNDLE_ID>/<FILE_SHA256>/<allowlisted-relative-filename>`.
A single `releases/<version>/cohort.json` is also conditional-create-only: it binds
the entire original cohort/source to the version and rejects a later silent repin.
Same original bytes reuse; a different cohort or object never clobbers existing
bytes. A new qualified sidecar has its own hash/key, leaving original release and
worker references intact.

Every write uses a bounded single `s3api put-object`, `IfNoneMatch=*`, expected
owner 555566667777, AES256 and a base64-encoded full SHA256 checksum (manifest
hashes stay hex). The bucket policy also denies PutObject without the conditional
header for all principals. No HEAD-based absence check, ListBucket, multipart,
copy, overwrite or delete path exists. 409 and ambiguous responses retry the
same conditional bytes up to three PUT attempts; 412 proceeds to verification.
Ambiguous responses include transport loss/timeouts, the coded S3 responses
`InternalError`, `ServiceUnavailable`, `SlowDown` and `RequestTimeout`, and exact
numeric 5xx codes (including empty or non-XML service responses). An authoritative
exact-key S3 GET retries at most three times on ambiguous responses only, with a
separate output file for every attempt. Bounded to expected bytes plus one, it
must match raw hash/length, encryption and version. Permission and integrity
failures are permanent: 403, missing objects, composite or mismatched checksums
and unknown failures remain errors.
An unsigned HTTPS GET then requires 200, exact Content-Length, no Content-Encoding,
raw SHA256/length match and no redirect. It sends `Accept-Encoding: identity`,
ignores proxy environment and carries no AWS/GitHub credentials. Four bounded
public attempts cover propagation; they never issue another write.

## Later qualification projection publication

Only the existing vendor operator SSO profile `multi-agent-reviewer-prod-sso` may
use `--mode qualification --profile multi-agent-reviewer-prod-sso`; STS must
identify an AWSReservedSSO session in vendor account 555566667777. This does not
assume the tagged role or widen trust. It cannot upload release-prefix objects. The explicit `--package`
is the retained ORIGINAL package above; `--root` is the owned new fixture run and
`--manifest` is the helper's mode 0600 `mar-qualification-publication/1` classified
file list. There is no recursive upload or caller-controlled key. Files must be
nonsymlink regular files, mode 0600, inside that root with exact hashes/lengths.

The boundary accepts the actual qualification helper's strict public summary,
EvidenceManifest and Compatibility wire fields, not raw observations. Summaries
contain only component/time/result/counts, exact source/release/schema pins and
commitments to ENTIRE private evidence. Raw account/resource identifiers, native
URLs, history/configuration and direct secret-value hashes have no fields in
that projection. Public evidence manifests point only at the same distribution's
content-addressed component summary; restore qualifications point at component
evidence manifests. Evidence manifests are limited to 4 MiB, projected artifacts
to 8 MiB and sidecars to 2 MiB. Before publishing a qualified sidecar, the publisher reads all five referenced
public evidence manifests and their summaries through the same unsigned bounded
HTTPS transport. Exact target/release/worker/schema/component pins, completion
times, SHA/lengths and the one synthetic source ID must agree across the entire
chain. Every reference must use the actual distribution and content-addressed
target namespace before it is fetched. Only the separately validated actual
observation helper can establish native success.
No current A/B artifact or actual restore success is asserted by local fixtures.

Keys are `qualification/<TARGET_BUNDLE_ID>/<FILE_SHA256>/<component>-summary.json`,
`<component>-evidence.json` or `compatibility.json`. Public integration files are
mode 0600: `publications.json` maps each file SHA to `{url,sha256,bytes}`;
`release-refs.json` contains `artifact_hosts` and `published.{release,worker}` for
the release invocation. Qualification produces `classified-publications.json`,
the original explicit manifest with verified URLs filled in, directly consumable
by the helper's `checked_publications`/`proofs.py --publications` interface.
`receipt.json` separately retains private STS, stack, S3 keys/version IDs, original
cohort, attempts and partial status. None of that private provenance goes in
public proof bytes. Partial verified maps survive failure too.

Root first retains encrypted private observations, obtains real five-component
content/restore proofs on new synthetic fixtures, publishes/readbacks projected
summaries, builds/publishes component evidence, then builds/publishes a SECOND
qualified sidecar. The original placeholder remains unqualified and immutable.
Before setting the qualified catalog, first deploy the current merged APPROVED
website source to the existing production branch through the history-preserving
deployment flow. The old October 28 production commit predates `/api/releases`;
rebuilding it cannot provide the endpoint. Keep the catalog empty during this
deployment and read back the anonymous `/api/releases` JSON with an empty
`entries` array through the production coming-soon gate.

After that readback and full actual qualification, construct the actual
`mar-lifecycle/1` CatalogDocument with exact CDN release/worker/qualified-sidecar
refs, original Bundle ID and synthetic source A's ID only. Root sets compact
`MAR_UPGRADE_CATALOG` through the existing Amplify environment mechanism, rebuilds
the same current approved commit (the value is copied at build time), verifies
the exact intended `/api/releases` JSON readback and verifies normal Catalog.Load
and Ready. Installer `MAR_INSTALLATION_RELEASE_PARAMETER` remains unchanged;
existing customer source IDs remain excluded. Existing controllers still see an
unavailable state; its existing reason may change from no-release to incompatible
release. Full real A-to-B/recovery/data-preservation qualification precedes final
GitHub draft publication or customer cutover. No new UI or approval step is added.
