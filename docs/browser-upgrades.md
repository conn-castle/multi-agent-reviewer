# Browser upgrades and independent recovery

New browser installations provision their customer-owned update controls before
GitHub App creation. The same App registers the dashboard, independent update,
and retained recovery callbacks automatically. Existing installations are not
adopted, reset or retrofitted by this feature. Initial enablement of an older
installation is a separately authorized operation.

Fresh deployments can set the application and lifecycle stacks’ `CatalogURL` parameter; both default to `https://multiagentreviewer.com/api/releases`.

Release bundles require a `ReleaseID` parameter (a lowercase SHA-256 identity)
and an output that references that parameter in each included application,
assets, bootstrap and lifecycle template. Stable CloudFormation parameters
identify the deployed release on each stack; stack tags stay unchanged across
updates. Bootstrap and its completed application share the same release ID;
`InstallPhase` identifies the bootstrap phase. The lifecycle binding records
the last verified installation, while an operation records its desired target.
Older alpha stacks without this contract require separately qualified owner
adoption. Updating source does not update an older release's pinned worker.

The MAR account installation entry reports the installed and available versions
last received from customer AWS and has one **Open update** link. The customer
review dashboard reports current update status and links to that same persistent
page. Central account sign-in does not authorize customer AWS changes. On the
independent page, sign in with GitHub. Only the saved numeric installation owner
can start, cancel or retry; current dashboard administrators can view status.
Sessions and browser tabs can close without losing the operation.

## Start and automatic work

Review the immutable release, notes, charges, maintenance impact, backup scope
and cancellation boundary, then choose **Start update** once. The shared
installation Journey presents **Prepare update**, **Update MAR**, and **Verify
and reopen**, with the next automatic work and any required owner action.

Preparation first caches the SHA-pinned target worker and prepares all nine
private images while the current version keeps running. The worker acquires
checksum-pinned review tools directly from official providers in customer AWS,
with bounded automatic retries and reuse of completed private images. No review,
settings or connection gate changes during this phase, and no backup hold is
claimed. Preparation failure keeps the current version running; the existing
retry action continues the same operation and release.

After all nine private pins are verified, MAR revalidates the source and release
withdrawal, then atomically closes review admission and advances its epoch once.
It waits for admitted reviews and native tasks to finish, without force-stopping
them. Ordinary writers remain open during that drain and close only afterward,
before taking preservation baselines and recovery copies. Read-only status and
fresh dashboard sign-in remain available. Ephemeral OAuth/session writes stay
outside the durable writer gate. Paused status deliveries and dead-letter
deliveries are retained without a TTL before acknowledgement, then replayed after
reopening.

The qualified MAR release catalog is checked again before planning and before
apply ownership is committed, so a release withdrawn during maintenance cannot
start applying. These metadata checks do not download provider tools or pull
public images; deployment and recovery use the prepared private image pins.

New browser and GitHub PR requests are acknowledged only after durable storage
in the retained customer lifecycle table. Requests coalesce per PR. The waiting
count is read independently of the operation revision. On reopening, a scheduled,
restart-safe worker checks current repository access, PR state, permissions and
settings, then automatically attempts the latest eligible revision. Closed,
inaccessible, disabled or already claimed work is skipped. A delayed unadmitted
execution from before maintenance cannot cross the reopened admission epoch.
Existing admitted reviews retain their claim and can finish.

A GitHub Resume request received while paused joins this latest-eligible-PR
catch-up contract. Outside maintenance, ordinary failed-review Resume retains
its existing recovery behavior. A launch response alone does not acknowledge a
waiting request: acknowledgement requires the real transactional review claim.
Per-delivery launch receipts do not inherit the ordinary dialog's seven-day TTL.

## Backups, preservation and charges

Before release mutation, MAR creates an independent Aurora snapshot, on-demand
DynamoDB backups, AWS Backup EFS and S3 recovery points, and encrypted copies of
required SSM/Secrets Manager versions and recovery bindings. S3 coverage includes
all object versions and delete markers. The encrypted inventory retains original
version identifiers, timestamps, content hashes and metadata. A read-only trusted
helper records SQL history/schema provenance and raw EFS credential hashes;
verification checks the same data without calling a review provider.

Each recovery set identifies its source inventory, baselines, native jobs,
coverage, creation date, ordinary expiry and operation hold. Partial or ambiguous
copies cannot authorize apply. AWS compute, backup, storage and request charges
apply. Same-account copies are not cross-account disaster recovery or a complete
cloned application.

New product-managed copies expire 60 days after creation, with no unconditional
provider TTL or backup lifecycle rule. Unresolved operations keep the copies held
through controller outages and browser closure. Expiry checks the current or
historical operation resolution and exact owned native copy before deleting it.
Persisted deletion authorization permits reconciliation of a lost delete response;
partial cleanup is retried. Existing backups and live data are outside expiry.

## Apply, failure and re-entry

Both application and assets change sets are prepared outside the live artifact
bucket and fully inspected before either executes. Plans retain exact stack and
change-set identities, source revisions, protected bindings, target pins and
change evidence. Unchanged assets are supported. Protected identities and
endpoints must survive; safe additions are permitted. All images are prepared before maintenance. The existing image steps in
**Update MAR** verify private pins after the complete backup and committed apply
transition. Plan, apply and recovery retries use cached release/worker bytes
and private images without vendor downloads or public-registry access.

- Before the first application release mutation, **Cancel update** stops only
  registered, owned preparation builds and proves native termination. An
  unregistered request is durably fenced rather than reported as a stopped job;
  a late helper cannot access provider or base images or publish results without
  live operation, execution, attempt and exact build registration authority.
  Before the maintenance
  handoff it leaves gates untouched; afterward it restores the previous admission
  state and processes waiting requests.
  The page remains **Canceling** until reopening is confirmed. Cancellation
  schedules no later update; retained copies follow their ordinary expiry.
- **Try backup again** stays within the operation, reconciles earlier work and
  reuses completed recovery copies and inventory checkpoints. Unusable components
  receive new native attempts; earlier incomplete copies remain held and labelled.
  Backup failure stays paused; the owner can retry or cancel before apply.
- **Try preparation again** during tool acquisition rechecks existing private
  pins and automatically prepares missing images for the same release. Reviews
  keep running. After maintenance, this same existing control retries a failed
  plan using the saved backup; that later failure remains paused and cancelable.
- **Resume update** reconciles the same target and native work. Supported automatic
  CloudFormation rollbacks receive fresh inspected plans bound to the current
  revisions and original protected identities. Unsupported states, such as
  `UPDATE_ROLLBACK_FAILED`, show the exact recovery blocker and keep maintenance
  and backups held. Before the first release mutation, the page explicitly says
  no release changes have begun and still offers cancellation. Do not delete or
  manually update stacks as a shortcut.
- **Run checks again** reruns acceptance against the original baseline. It does
  not reapply the release. Every preservation check runs again; only new SQL
  rows and artifact prefixes belonging to this operation’s immutable fixture
  launch records are allowed in addition to the original baseline. Original
  rows, object versions and delete markers cannot be excluded. Failed checks
  keep admission closed and backups held.

Successful acceptance verifies protected storage, App/endpoints, historical
content, artifact provenance, raw credentials, durable configuration, initialized
schema, controller versions and the installed credential-free workflow before
reopening. The workflow uses a retained authorization restricted to its exact
execution and fixture task definitions. Its committed provider and grouping
manifests must verify; SQL metadata probes alone do not establish acceptance.
Installed version metadata advances only after this succeeds. Preparation status identifies the current running version. During maintenance,
the page marks the last verified version; the reported semantic version remains
its undecorated canonical value. Stale polling makes no
fresh completion or continuation claim.

The independent recovery details show actual operation, phase, execution, build,
task and recovery-copy identities, dates and hold facts, with an AWS execution
link. The recovery entry uses the same App and its own origin/session namespace.
Both independent sign-in origins read the current retained GitHub OAuth
configuration reference, including after rotation. The last verified controller
remains available there while new controller code is probed and activated through
immutable Lambda versions and guarded aliases.
Protocol 1 accepts same-schema code releases only. There is no registered schema
migration: differing source and target schema identities are rejected before
Start and by the SQL boundary without relabeling or changing existing data.

Protocol-1 upgrades update the retained controller functions' code automatically;
they preserve control URLs, roles, storage and older versions. They do not repin
release-frozen setup records. Unsupported protocols require a separately qualified
migration and are not offered as ordinary compatible releases.

Installations created with the older broad build-cache write grant need a
separately qualified lifecycle-stack policy deployment before live upgrade
qualification. Verify that the deployed build role can create helper outputs but
cannot replace current objects or overwrite SQL baselines, source inventory,
controller plans or configuration copies. The controller code update preserves
the existing role policies.

Deployment permission fixes apply to newly synthesized lifecycle templates;
controller code updates do not migrate an existing `DeploymentRole` policy.
Before a normal upgrade, preflight that role against the source policy and
correct missing `role/MarAssets-BucketNotificationsHandler*` scope and
required application and assets metadata and tag permissions. Verify the
application's existing CloudFormation stack-id ownership tag on EC2/EFS
resources before correcting the new tag-mutation grants. Assets updates
propagate stack tags to the notification IAM role even when the assets
templates are unchanged. If this omission has already caused
`UPDATE_ROLLBACK_FAILED`, correct the policy before `ContinueUpdateRollback`
without resource skips, confirm `UPDATE_ROLLBACK_COMPLETE`, then use product
**Resume update** with the original held backup.

Recovery restores into separate resources, verifies history, artifacts, settings
and provenance, and explicitly accounts for data newer than the backup. Never
restore an older snapshot over the live lifecycle intent/control namespace,
reactivate expired sessions or revoked permissions, or restore over live storage.
There is no automatic rollback or restore-over-live button.

## Release qualification and local verification

The public `/api/releases` catalog is configured by the website's non-secret
`MAR_UPGRADE_CATALOG` JSON. An absent catalog offers no release. Entries bind
direct public CloudFront HTTPS artifact URLs, sizes and SHA-256 hashes for the
bundle, internal worker and compatibility sidecar. The private GitHub release
is not an anonymous artifact source; see [public artifact transport](ecr-public-distribution.md#public-original-release-artifacts).
Original release/worker bytes remain at their immutable keys; later actual
qualification publishes a distinct sidecar and minimal public evidence projections. Component restore evidence and every fixture artifact
must match the exact source schema, target bundle and worker. Withdrawal is
checked again immediately before the preparation-to-maintenance handoff. Unknown sources, missing pins, incomplete
coverage and unqualified restore evidence block availability.

`cmd/package-browser-release` copies the exact worker used to compute prepared
runtime pins and emits its manifest and compatibility sidecar. Without explicit qualified compatibility input, the generated sidecar has
no eligible sources or restore evidence and cannot be offered as an update.
Original saved worker and release bytes remain independently pinned. New
bundles strictly require native inputs, recipe/worker identity and prepared pins;
an old worker cannot reproduce their catalog Bundle ID. Installer interface 5 and
lifecycle protocol 1 remain unchanged. The nine image targets remain unchanged; there are no public MAR CLI
archives. Native provider CLI freshness gates still apply.

Local transaction, helper, controller-response, schema, infrastructure and browser
fixtures test these contracts. They do not qualify an AWS restore, publish a
release, deploy the feature or enable an existing account. Actual AWS restore and
publication evidence remain separate authorized release gates.

## Choosing a newer qualified fix

On a feature-capable independent update or recovery controller, an owner can
review and choose a newer qualified fix through two entry paths. Before controller
upgrades begin, release planning or apply may fail; this path includes a partial
apply that changed images, assets or application stacks, provided both protected
stacks are stable at the original or last accepted plan's release (including
supported automatic rollback). After all six controllers are fully installed,
the controller-stage path allows choosing a fix after failed final checks, or
a later fix after the selected fix's preparation or planning fails before its
first release write, as detailed below. The catalog must place the fix ahead of
the failed target and qualify it against the original installed release and
backup schema. Previously accepted failed targets are excluded.

The review shows both targets and the proposed release notes. Only the owner's
explicit confirmation changes the selected target; refreshing does not. Reviews
stay paused, the complete original backup and preservation baselines stay held,
and the new attempt prepares its own tools and release plan. Preparation failures
can be retried; cancellation is available only if release changes have never
begun. The original apply-started flag stays true after mutation. Ordinary same-target retry remains available
when no qualified fix is published or the catalog is unavailable.

Choosing a fix uses retained controller evidence that previous native work has
finished, was rejected before launch, or has an explicit inert preparation fence.
If that evidence is missing, retry the current release's stage to let its worker
reconcile the saved native requests, then reload. Before release changes begin,
safe cancellation is also available. Selecting a
fix does not poll or change backup jobs from the browser controller. Trusted
terminal execution receipts remain usable after AWS expires execution history.

This option requires preserved original protected stack identities, a complete
original held backup and baseline, closed review and writer gates, terminal
previous native work, and fresh controller proof. Before controller upgrades,
all six active versions must use the original controller digest and handler
modes. The controller-stage path instead requires the fully applied predecessor's
saved versions and digest while retaining all original recovery pins. Busy,
foreign, missing or recovery-required stacks retain their existing recovery paths.
Before a selected fix's first release write, its failed preparation or planning
can be retried or superseded by a later qualified fix, including when the
predecessor's controllers are already fully installed. The anchor remains the accepted
plan of the last target that crossed its first release-write boundary. Inspecting
the new target's plans does not advance that anchor: if C is withdrawn before
its first release write, choosing D still uses the applied B anchor. Both new
stack plans are inspected before either executes, and withdrawal is checked
again before the new target's first release write. If the original held backup,
baseline or accepted-plan evidence cannot be verified, preparation stays blocked.
Preserve the original recovery copies and inspect the saved failure and recovery
guide before arranging separately authorized recovery; do not recapture changed
data as a replacement baseline or cancel after release changes have begun.

For the initial controller-stage choice after **Checks need attention**
(`checks_failed`), all six controllers must have fully moved to the failed
target's exact saved numeric versions. This requires valid saved source worker/failure execution pins,
all original function/version pins, the original held backup and baselines,
closed gates, stable protected stacks and confirmed termination of previous work.
Fresh reads must prove the original immutable controller image, environment and
role, unchanged recovery aliases pointing to that original version, and exact
unweighted active aliases. Missing or drifted evidence blocks the choice and
keeps data and recovery copies protected. Legacy operations without saved source
execution pins cannot enter this controller-stage path. Ordinary rollout workers
must also have established recovery aliases at that operation's verified source,
including when controller images are unchanged. Already paused operations from
older workers cannot retrofit this evidence through fix selection; preserve
recovery copies and use separately authorized recovery. Qualifying a
feature-capable source must include this worker behavior before the failed target
is attempted.

Choosing C retains original A as configuration and recovery authority and uses
only fully applied B as its predecessor. C prepares and inspects new plans and
privately probes all six controllers, even when an image or numeric version is
unchanged. Failed C preparation or planning before its first release write also
allows choosing a distinct currently qualified D, with fresh proof of settled B
controllers and all original A pins. Repeated pre-write failures retain the same
B predecessor and applied-plan anchor; inspected but unapplied C/D plans never
replace it, and failed targets remain saved facts. Same-C retry remains available
when no newer fix is offered. Failed C apply and checks retain their existing
same-C retry actions. Choosing D from apply_failed (even before an image write)
or a partial or mixed C rollout is unsupported; C must first fully install and
reach failed final checks. At that point a newer qualified D may be chosen
against C's actually applied plan. Unknown native code
or unowned pending controller updates block progression. All preservation and
health checks, including a fresh credential-free fixture launch, must pass before
reopening; original data, backups and prior fixture evidence remain protected.
If the catalog is unavailable, **Run checks again** remains available. This is a
supported code path, not a claim of live deployment or qualification.

HTTP source proof requires read-only GetAlias/GetFunction access scoped to the
six retained controller functions/versions and GetParameter on the exact
`/multi-agent-reviewer/lifecycle/outputs` parameter. It also requires S3 GetObject
on the lifecycle cache's canonical `operations/*/plan-*-inspected.json`,
`operations/*/resume-plan-*-inspected.json` and `operations/*/source.json` object
families. These reads include the original source inventory and accepted normal
or resume plans with their inline content metadata; they grant no operation
writes or access to configuration or backup-copy objects. A code-only update does not
apply these role changes. Feature-capable source installations need the scoped
policy through separately qualified and authorized setup or adoption. Older
immutable recovery controllers do not gain this capability retroactively.
Enabling an installation still requires a qualified
feature-capable source and separately published real source/failure/fix and
restore evidence; local tests and a code merge do not establish live qualification.

### Workflow execution routing

New updates accepted by a ControlHTTP version configured with
`MAR_LIFECYCLE_EXECUTION_ROUTING=v1` save the source PhaseWorker and Failure
numeric Lambda version ARNs in the acceptance transaction. Acceptance verifies
canonical function identities, unweighted active aliases, the source controller
image digest and handler modes. This does not prove historical environment or
external role-policy state. Workflow ticks and caught task failures use those
saved versions even after active aliases move; supported retries, verification
retries, cancellation reconciliation and pre-controller newer-fix attempts keep
the same source routing and exact native input.

The capability requires the matching lifecycle template's workflow routing and
invoke permissions and a newly published/selected configured ControlHTTP version.
Code-only upgrades without that installed capability retain legacy operation-only
inputs and active-alias routing, with no new source reads. A template change alone
does not change an already published selected ControlHTTP version. Changing only
the template changes `$LATEST`'s environment while the selected version retains
its old environment; ordinary `UpgradeController` rejects that intermediate
state as environment drift. Separately qualified enablement must deploy the
matching template, workflow and permissions and select a configured published
ControlHTTP source version before browser updates. Do not weaken the drift guard.
Source and recovery controllers must support the feature; old immutable fallback
endpoints are not retrofitted. Before ControlHTTP active moves, the capable source
version is retained as recovery.

Existing operations are not adopted or migrated. Unsupported nonempty capabilities
reject new acceptance; existing-operation controls use their saved routing or
legacy input without being blocked by that acceptance flag. Partial or malformed
saved routes fail explicitly. Operators must retain all published lifecycle
controller versions, including source and recovery versions, for all supported
update, retry, cancellation, verification and newer-fix attempts, including paused
failed operations. A deleted saved task version fails its workflow invocation;
the workflow does not substitute an active alias. Terminal-event recording and
reconciliation still use the active handlers described below and preserve
maintenance and backup holds.
Terminal event handlers, Replay and Expiry continue to use active aliases, and
replay does not rediscover source versions. This protects workflow task routing,
not every asynchronous handler or arbitrary controller failure. Supported
controller-stage newer-fix attempts retain the saved source execution routing.
