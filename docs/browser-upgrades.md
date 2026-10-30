# Browser upgrades and independent recovery

New browser installations provision their customer-owned update controls before
GitHub App creation. The same App registers the dashboard, independent update,
and retained recovery callbacks automatically. Existing installations are not
adopted, reset or retrofitted by this feature. Initial enablement of an older
installation is a separately authorized operation.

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

Preparation closes review admission transactionally and waits for admitted
reviews, native tasks and bounded writers to finish. It never force-stops them.
It then closes ordinary settings, connection, grant, license, catalog and status
writers before taking the preservation baseline and recovery copies. Read-only
status and fresh dashboard sign-in remain available. Ephemeral OAuth/session writes stay outside the durable writer gate. Paused status deliveries and dead-letter deliveries are retained without a TTL before acknowledgement, then replayed after reopening.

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
endpoints must survive; safe additions are permitted. Images are copied only in
**Update MAR**, after the complete backup and committed apply transition.

- Before the first release/image mutation, **Cancel update** reconciles native
  work, restores the previous admission state and processes waiting requests.
  The page remains **Canceling** until reopening is confirmed. Cancellation
  schedules no later update; retained copies follow their ordinary expiry.
- **Try backup again** stays within the operation, reconciles earlier work and
  reuses completed recovery copies and inventory checkpoints. Unusable components
  receive new native attempts; earlier incomplete copies remain held and labelled.
  Backup failure stays paused; the owner can retry or cancel before apply.
- **Try preparation again** inspects fresh plans for the same pinned release and
  reuses the saved backup. Preparation failure stays paused and remains cancelable.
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
Installed version metadata advances only after this succeeds. Pending status
always identifies the last verified installed version. Stale polling makes no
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

Recovery restores into separate resources, verifies history, artifacts, settings
and provenance, and explicitly accounts for data newer than the backup. Never
restore an older snapshot over the live lifecycle intent/control namespace,
reactivate expired sessions or revoked permissions, or restore over live storage.
There is no automatic rollback or restore-over-live button.

## Release qualification and local verification

The public `/api/releases` catalog is configured by the website's non-secret
`MAR_UPGRADE_CATALOG` JSON. An absent catalog offers no release. Entries bind
HTTPS artifact URLs, sizes and SHA-256 hashes for the bundle, internal worker and
compatibility sidecar. Component restore evidence and every fixture artifact
must match the exact source schema, target bundle and worker. Withdrawal is
checked again before release effects. Unknown sources, missing pins, incomplete
coverage and unqualified restore evidence block availability.

`cmd/package-browser-release` emits the internal worker, manifest and compatibility
sidecar. Without explicit qualified compatibility input, the generated sidecar has
no eligible sources or restore evidence and cannot be offered as an update.
Historical bundle IDs remain stable when optional lifecycle fields are absent.
The nine runtime image targets remain unchanged; there are no public MAR CLI
archives. Native provider CLI freshness gates still apply.

Local transaction, helper, controller-response, schema, infrastructure and browser
fixtures test these contracts. They do not qualify an AWS restore, publish a
release, deploy the feature or enable an existing account. Actual AWS restore and
publication evidence remain separate authorized release gates.
