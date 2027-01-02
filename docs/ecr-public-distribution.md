# ECR Public release distribution

The browser installer uses installer interface 5 (`installer_interface: 5`). Official images use one actual
publisher alias and exactly six image targets (`codex`, `claude`,
`antigravity`, `grok`, `muse` and `trusted`):
`public.ecr.aws/<alias>/mar/<target>@sha256:<digest>`. All targets, templates,
linux/amd64 single-platform validation and the original `Bundle.ID()` algorithm
remain required. A release artifact's byte SHA-256 is separate from that ID.

`package-browser-release` copies the exact preparation worker and original `release.json`
(maximum 2 MiB) without reserializing it. `manifest.json` identifies `installer_interface: 5`,
the release ID, and the worker/release byte lengths and SHA-256 values. The browser metadata
packager has no registry credentials, image downloads, `images/`, OCI export or `bundle.tar`.
The worker embeds the four Lambda ZIP packages, whose SHA-256 and size
`release.json` pins in `lambda_code`, so they need no download of their own.
The website signs version-pinned private worker/metadata objects only; image
payloads never pass through the website or its API. The release preparation
worker downloads the pinned artifacts to compute runtime digests.
Public image availability does not grant commercial-use licensing. Existing
account binding, administrator verification, license/link proofs, renewal,
CSRF and customer-owned deployment controls still apply.

## Publisher prerequisites and publication gates

The publisher deploys into `<publisher-account-id>`, region **us-east-1**,
using the `mar-ecr-public-publisher` stack with nine retained repositories (the
six current targets and the retired `webhook`, `review-status` and `management`,
which keep the images of earlier releases and receive no more),
the GitHub OIDC provider, `MarECRPublicPublisher`, `MarECRPublicReader`,
`MarReleaseWithdrawal`, the retained versioned `ArtifactBucket` plus
CloudFront OAC distribution, and the retained versioned `ReleaseCatalogBucket`.
Store the active public alias in the repository
Actions variable `MAR_ECR_PUBLIC_ALIAS`. Store the role ARNs as repository
Actions secrets `MAR_ECR_PUBLIC_PUBLISHER_ROLE` and `MAR_ECR_PUBLIC_READER_ROLE`.
Set the repository Actions secret
`MAR_VENDOR_ACCOUNT_ID` to the 12-digit publisher account ID. Supply the same
value for the stack's required `VendorAccountId` parameter. The release jobs validate
the ID before assuming roles. Local publisher commands also require
`MAR_VENDOR_ACCOUNT_ID` in their environment.

Existing protected installations and accumulating review history are never
disposable; never use protected accounts for destructive qualification, reset,
or cleanup.

`infrastructure/ecr-public-publisher.json` is the canonical, reviewable publisher
template (reconciled against the live `mar-ecr-public-publisher` stack). Edit it
directly. Inspect the deployed stack and all
existing resources before provisioning or updating publisher infrastructure.
The tracked template owns the OIDC provider and retains it and all nine
repositories. Import or reconcile any preexisting provider rather than recreating
it or removing its retained ownership record. Import or reconcile existing
repositories instead of replacing them. The publisher role trusts only audience
`sts.amazonaws.com` and
`repo:conn-castle@256624241/multi-agent-reviewer@1515310707:ref:refs/tags/v*`.
Recheck the actual repository OIDC subject customization before provisioning a
new publisher environment. This is repository/tag scope,
not workflow-only enforcement. The active `Owner release tags` ruleset restricts
creation, update and deletion of flat `refs/tags/v*` and nested
`refs/tags/v*/**/*` tags to the repository owner (`<repo-owner>`, numeric ID
`<owner-github-id>`). The owner can still intentionally run a tagged workflow;
review every workflow that can request OIDC on a release tag. Required branch CI
checks remain enforced separately.
[GitHub documents that AWS does not support custom OIDC claims](https://docs.github.com/en/actions/how-tos/secure-your-work/security-harden-deployments/oidc-in-aws);
no `job_workflow_ref` IAM condition or subject-setting mutation is used. ECR push permissions cover
only the six current repositories, without create/delete/policy writes. Authentication
uses OIDC, with no long-lived AWS keys. The AWS credentials action is pinned to
commit `8e892652a41b1e9ca2f311aa8742dfd36271f739`.

The `package` job uses the separate `MarECRPublicReader` role (`PackageReaderRole`
in `infrastructure/ecr-public-publisher.json`), whose `ReadPublicBases` policy
grants four least-privilege statements:
1. `ecr-public:GetAuthorizationToken` and `sts:GetServiceBearerToken` on `*`
2. `cloudformation:DescribeStacks` on `arn:aws:cloudformation:us-east-1:<publisher-account-id>:stack/mar-ecr-public-publisher/*`
3. `s3:GetObject` on `${ArtifactBucket.Arn}/releases/*`
4. `s3:ListBucket` on `ArtifactBucket`

It cannot push images, write S3 artifacts, or mutate infrastructure. Its trust
uses `StringEquals` for audience `sts.amazonaws.com` and the exact immutable
environment subject
`repo:conn-castle@256624241/multi-agent-reviewer@1515310707:environment:release-package-reader`.
That subject cannot match the publisher's tag-form trust; `MarECRPublicPublisher`
and `MarReleaseWithdrawal` remain separate roles.

When provisioning a new publisher environment from scratch, create the GitHub
environment `release-package-reader` with deployment policy restricted to `v*`
tags, deploy `infrastructure/ecr-public-publisher.json`, and set the secret
`MAR_ECR_PUBLIC_READER_ROLE` from `PackageReaderRoleArn` (`MarECRPublicReader`).
Referencing an unconfigured environment may automatically create it without
protections. On the reconciled vendor stack, these resources and environment
protections are already deployed (`UPDATE_COMPLETE`).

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
limited to the exact ARNs of the six current repositories.

Before the first authorized publication, the release workflow must probe
**verified preexisting empty** vendor public repositories with the intended
OIDC publisher identity. After authentication,
`node scripts/publish-public-release.mjs --probe` runs before any image build or
push. This read-only command requires the exact tagged revision/run identity and
publisher role session. It records the CLI version, identity, ref/SHA and raw
complete, untargeted inventories for the six current repositories. AWS CLI automatic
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

Verify the resource identities before setting the publisher role secret and
alias variable. Use the **observed ACTIVE** alias. The publisher verifies the STS
account, alias,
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
`<scratch>/release-images/candidate-<sha256>/`; image bytes remain in
BuildKit/the local daemon/registries, without retained full-image export archives. CI retains these small JSON records even after failed or
interrupted publication, in a separate artifact for each run attempt. Preserve
active-candidate records and qualification evidence in the operator inventory
before CI artifact retention expires; successful release pins remain in the
GitHub release assets. After all six candidates pass, preflight **all** version
tags before any release-tag promotion. Candidate pushes necessarily precede
this conflict preflight; each exact base is scanned before upload.
Recheck each version tag immediately before its write, skip an identical digest
and refuse any different digest. Promote the same verified manifest file with
[ECR Public PutImage](https://docs.aws.amazon.com/cli/latest/reference/ecr-public/put-image.html),
passing both the expected `--image-digest` and required `--image-tag`. On readback,
read the listing up to 13 times, five seconds apart, for a newly written candidate
or version tag to appear before verifying its digest and raw
manifest/media/platform/labels. No second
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

The six public targets are payload-free bases. Five provider runtimes are
prepared in customer AWS by the SHA-pinned target worker using
`internal/install/native-tools.json`. That one inventory contains official URLs,
versions, checksums, layouts, environment settings and extraction limits. al and
gh remain checksummed Dockerfile downloads. Ordinary third-party notices are
copied into every image; the former clearance ledger and its manual release gate
have been retired. Mechanical checks retain notice inheritance and ADD checksums.
The publisher scans every layer of each exact built base before uploading that
same image and verifies the actual published manifest/config identities.

`release.json` retains all six public base references in `images`. Its required
`native_tools`, `native_recipe`, `native_worker_sha256` and five-entry
`prepared_images` bind the recipe, exact preparation worker and expected runtime
manifest digests into the original Bundle ID, together with the four
`lambda_code` identities. `trusted` always uses its unchanged public base
digest. No prepared runtime is assigned a public URL.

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

Fresh setup provisions the private repository, prepares all six final images,
stores the four Lambda packages, then deploys them. Cached GitHub/completion phases read private expected runtime
pins. Updates run the same preparation loop in one CodeBuild job, using the
target release's worker, while the current version keeps serving reviews; see
[browser updates](browser-upgrades.md). No preparation receipt store replaces
authoritative ECR pins.

Installer interface 5 retains its outer contract. New bundles require complete
acquisition metadata; old workers drop these fields when hashing, so they cannot
match the new catalog Bundle ID. Original saved worker/release bytes remain
independently pinned. Ordinary account listing, status, renewal and disconnect
remain provenance independent.

## Public original release artifacts

The private GitHub repository's release assets are not an anonymous transport.
Original `installer_interface: 5` worker/metadata and notices instead use the retained
private versioned S3 bucket and CloudFront OAC resources in the vendor publisher
template. When updating the stack, inspect the change set so none of the existing
nine repositories, OIDC provider or physical `MarECRPublicPublisher` role are
removed or replaced.
Their trust and original ECR policy remain unchanged. All new origin resources
and the role have retain policies. S3 uses AES256, BucketOwnerEnforced and all
four public-access blocks. Only the exact distribution can anonymously serve
`releases/*`
through OAC; the bucket stays private.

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
`<publisher-account-id>`, region `us-east-1`, stable stack ARN/status and those
outputs before object calls. Release mode also requires the exact tagged
source/run and `MarECRPublicPublisher/mar-release-<run_id>` session. The role
can only Put/Get `releases/*`, plus DescribeStacks on the exact publisher
stack. It has no bucket list, delete, policy or distribution mutation permissions.

The package job obtains only the dedicated reader session described above for
native-pin computation. After native preparation and the canonical Go packager,
the offline `--prepare` operation
copies exactly these eight original files into a new package:

- `worker`, `release.json`, `manifest.json`, `checksums.txt`;
- `third-party/README.md`, `third-party/agent-layer-LICENSE.txt`,
  `third-party/gh-LICENSE.txt`, `third-party/go-dependencies.txt`.

It also records `cohort.json`: original repository/revision/version/run lineage,
the Go-established Bundle ID and every allowlisted file's byte hash/length. The
worker/release are verified against the ORIGINAL packager manifest and native
worker hash, without rebuilding or serializing a second Bundle ID.
Worker maximum is 128 MiB, release/manifest/notices 2 MiB and checksums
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
bytes.

Every write uses a bounded single `s3api put-object`, `IfNoneMatch=*`, expected
owner `<publisher-account-id>`, AES256 and a base64-encoded full SHA256 checksum
(manifest hashes stay hex). The bucket policy also denies PutObject without the conditional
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

Public integration files are mode 0600: `publications.json` maps each file SHA
to `{url,sha256,bytes}`; `release-refs.json` contains `artifact_hosts` and
`published.{release,worker}`. `receipt.json` separately retains private STS,
stack, S3 keys/version IDs, original cohort, attempts and partial status. None of
that private provenance goes in public bytes. Partial verified maps survive
failure too.

## Publishing the update catalog

The release catalog is one private object, `releases.json`, in the publisher
stack's `ReleaseCatalogBucket`. The website reads it on every request, so a
promotion or withdrawal needs no stack update, Amplify setting or build.
`/api/releases` and new installations change at once; `/api/releases/latest` can
be cached for five minutes. A missing, unreadable or invalid catalog returns HTTP
503 until it is fixed: the website never serves an earlier copy.

The document is the public `mar-lifecycle/2` catalog, newest first, with one
private field on each entry. `template_url` names the
[`starter.json`](browser-installation.md#release-selection-for-new-installations)
that installs that release, so promoting or withdrawing a release also selects
its starter. `/api/releases` omits the field. The website and the operator script
validate the document with the same code,
`website/lib/release-catalog-document.ts`. Both accept only the publisher stack's
own CloudFront domain and starter bucket. The website gets these from its hosting
stack, not from the catalog, so write access to the catalog alone cannot point
customers at another source.

The bucket is private, encrypted, versioned and not behind CloudFront. Its policy
refuses any write without `If-Match` or `If-None-Match`, so two operators cannot
overwrite each other. The website can only read `releases.json`.
`MarReleaseWithdrawal` can read and conditionally write it, and cannot delete it.
Each change leaves the previous document as an earlier object version.

### Operator commands

`scripts/release-catalog.mjs` needs Node.js 22.18 or later, AWS credentials for the
vendor account (`AWS_PROFILE` works) and `MAR_VENDOR_ACCOUNT_ID`. It finds the
buckets in the stack outputs, writes conditionally, reads the result back and
prints the stored catalog with its S3 version ID.

```bash
node scripts/release-catalog.mjs inspect
node scripts/release-catalog.mjs promote --receipt receipt.json --starter starter.json --template-url <url>
node scripts/release-catalog.mjs withdraw --version v1.2.3
```

To **promote** a release:

1. Download the release workflow's `release-artifact-receipts-<attempt>` artifact.
   Use the `receipt.json` whose `status` is `complete`.
2. At the release's tag, run `node scripts/browser-starter.mjs starter.json`. If it
   differs from every uploaded starter, upload it under a new `bootstrap/<name>/`
   prefix in the starter bucket.
3. Run `promote` with that receipt, file and URL. It refuses to continue unless
   the URL serves exactly that file, then adds the release as the newest entry.

**Withdraw** marks an entry and keeps its place. Updates step through the whole
list, so never remove an entry. Withdrawing the last active release stops new
installations, retries and download renewals; the script refuses unless you pass
`--allow-no-active-release`.

If a command reports that the stored catalog is not the expected one or differs
from the one written, run `inspect` before trying again.

### Moving a live site to the S3 catalog

Do not promote or withdraw a release during this procedure. Save the Amplify
app's current `MAR_UPGRADE_CATALOG` and `MAR_INSTALLATION_TEMPLATE_URL` first.

Merge the website source before step 3. Its builds stop with
`Missing or invalid Amplify configuration: MAR_RELEASE_CATALOG_BUCKET` until that
step, and the running website keeps working. Updating the hosting stack first is
unsafe: it removes `MAR_UPGRADE_CATALOG`, so a build of the older source would
then offer no release.

1. **Publisher stack.** Update `mar-ecr-public-publisher` from
   `infrastructure/ecr-public-publisher.json`. The `AccountsTableArn` parameter no
   longer exists, so leave it out. Check that the change set adds only
   `ReleaseCatalogBucket` and `ReleaseCatalogBucketPolicy`, modifies only
   `PublisherRole` and `ReleaseWithdrawalRole`, and replaces or removes nothing.
2. **Seed `releases.json`.** Save the live list, then add to every entry,
   including withdrawn ones, the `template_url` of its own starter (step 2 of a
   promotion). The newest entry uses the saved `MAR_INSTALLATION_TEMPLATE_URL`.

   ```bash
   curl -fsS https://multiagentreviewer.com/api/releases -o live.json
   # Write seed.json: live.json plus each entry's template_url.
   node scripts/release-catalog.mjs seed --catalog seed.json
   ```

   `seed` only creates a missing object. For a site that has never had a release,
   seed `{"protocol":"mar-lifecycle/2","entries":[]}`.
3. **Hosting stack.** Update it from `website/hosting.cfn.yml`, setting three new
   parameters from the publisher stack's outputs: `ReleaseCatalogBucket` from
   `ReleaseCatalogBucketName`, `ArtifactHost` from
   `ArtifactDistributionDomainName` and `StarterBucket` from `StarterBucketName`.
   Leave out `UpgradeCatalog` and `InstallationTemplateUrl`, which no longer exist.
   The running website keeps its built-in catalog until the next build.
4. **Website build.** Start an Amplify build of the merged source.
5. **Verify.** `/api/releases` must equal `live.json`, `/api/releases/latest` must
   name its newest active entry, and a new installation response must report that
   version and its `template_url`.

To go back before step 5 passes, restore the two saved Amplify variables and
rebuild the previous commit.
