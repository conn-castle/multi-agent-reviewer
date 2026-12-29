#!/usr/bin/env node
import { randomBytes } from "node:crypto";
import { hostname as osHostname } from "node:os";
import {
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  renameSync,
  writeFileSync,
} from "node:fs";
import { dirname, join, resolve } from "node:path";
import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";
import {
  awsCLI,
  createNotFoundHandlers,
  defaultSleep,
  getCallerIdentity,
  listStackResources,
  validateRegionAndAccount,
  waitUntil,
} from "./aws-cli.mjs";

export { awsCLI };

const APP_STACK = "MultiAgentReviewer";
const DRILL_PREFIX = "mar-restore-drill-";
const DRILL_TAG_KEY = "mar:restore-drill";
const DRILL_TAG_VALUE = "true";
const DRILL_ID_TAG_KEY = "mar:drill-id";
const MANAGED_BY_TAG_KEY = "mar:managed-by";
const MANAGED_BY_TAG_VALUE = "mar";
const SOURCE_SNAPSHOT_TAG_KEY = "mar:source-snapshot";
const DEFAULT_STATE_DIR = ".agent-layer/working/restore-drills";
const DEFAULT_DATABASE = "mar";

const SIGNAL_EXIT_CODES = {
  SIGHUP: 129,
  SIGINT: 130,
  SIGTERM: 143,
};

const { isNotFound, ignoreSyncNotFound } = createNotFoundHandlers(["BackupNotFoundException"]);

const ALREADY_EXISTS_CODES = new Set([
  "DBClusterAlreadyExistsFault",
  "DBClusterAlreadyExists",
  "DBInstanceAlreadyExistsFault",
  "DBInstanceAlreadyExists",
  "TableAlreadyExistsException",
]);

const MAX_SIGNAL_RETRIES = 5;
const SIGNAL_EXIT_CODE_SET = new Set(Object.values(SIGNAL_EXIT_CODES));

const RETRYABLE_RDS_DELETE_CODES = new Set([
  "InvalidDBClusterStateFault",
  "InvalidDBClusterState",
  "InvalidDBInstanceStateFault",
  "InvalidDBInstanceState",
]);

const RETRYABLE_DDB_DELETE_CODES = new Set([
  "ResourceInUseException",
  "LimitExceededException",
]);

const NON_DELETABLE_RDS_STATES = new Set([
  "creating",
  "modifying",
  "backing-up",
  "rebooting",
  "upgrading",
  "resetting-master-credentials",
  "renaming",
  "migrating",
]);

const TERMINAL_RESTORE_CLUSTER_STATES = new Set([
  "failed",
  "deleting",
  "deleted",
  "inaccessible-encryption-credentials",
  "inaccessible-encryption-credentials-recoverable",
  "incompatible-restore",
  "incompatible-network",
  "incompatible-option-group",
  "incompatible-parameters",
  "restore-error",
]);

const TERMINAL_RESTORE_INSTANCE_STATES = new Set([
  "failed",
  "deleting",
  "deleted",
  "inaccessible-encryption-credentials",
  "inaccessible-encryption-credentials-recoverable",
  "incompatible-restore",
  "incompatible-network",
  "incompatible-option-group",
  "incompatible-parameters",
  "restore-error",
  "storage-full",
]);

function canRetrySignal(error, budget) {
  if (!error || budget.remaining <= 0) return false;
  if (error.signal && Object.prototype.hasOwnProperty.call(SIGNAL_EXIT_CODES, error.signal)) {
    return true;
  }
  return Number.isInteger(error.status) && SIGNAL_EXIT_CODE_SET.has(error.status);
}

async function callWithSignalRetry(fn, deps, budget = { remaining: MAX_SIGNAL_RETRIES }) {
  for (;;) {
    try {
      return fn();
    } catch (error) {
      if (canRetrySignal(error, budget)) {
        budget.remaining--;
        await deps.sleep(deps.waitIntervalMs);
        continue;
      }
      throw error;
    }
  }
}

function defaultDrillId(now = new Date(), randomHex = randomBytes(2).toString("hex")) {
  const pad = (n) => String(n).padStart(2, "0");
  const stamp = [
    now.getUTCFullYear(),
    pad(now.getUTCMonth() + 1),
    pad(now.getUTCDate()),
    "-",
    pad(now.getUTCHours()),
    pad(now.getUTCMinutes()),
    pad(now.getUTCSeconds()),
  ].join("");
  return `${stamp}-${randomHex}`;
}

function normalizeTagMap(tags) {
  const map = {};
  for (const tag of tags ?? []) {
    const key = tag?.Key ?? tag?.key;
    const value = tag?.Value ?? tag?.value;
    if (key !== undefined) map[String(key)] = String(value ?? "");
  }
  return map;
}

function hasCloudFormationTag(tagMap) {
  return Object.keys(tagMap).some((key) => key.startsWith("aws:cloudformation:"));
}

function isDrillResource(id) {
  return typeof id === "string" && id.startsWith(DRILL_PREFIX);
}

function expectedResourceNamesForDrillId(drillId) {
  return {
    clusterId: `${DRILL_PREFIX}${drillId}`,
    writerId: `${DRILL_PREFIX}${drillId}-writer`,
    tableName: `${DRILL_PREFIX}${drillId}-auth`,
  };
}

function drillIdMatchesFilter(drillIdFilter, resourceName, tagMap) {
  if (!drillIdFilter) return true;
  if (Object.prototype.hasOwnProperty.call(tagMap, DRILL_ID_TAG_KEY)) {
    return tagMap[DRILL_ID_TAG_KEY] === drillIdFilter;
  }
  const names = expectedResourceNamesForDrillId(drillIdFilter);
  return (
    resourceName === names.clusterId ||
    resourceName === names.writerId ||
    resourceName === names.tableName
  );
}

function hasOwnedDrillTags(tagMap, expectedDrillId) {
  if (tagMap[DRILL_TAG_KEY] !== DRILL_TAG_VALUE) return false;
  if (expectedDrillId && tagMap[DRILL_ID_TAG_KEY] !== expectedDrillId) return false;
  return true;
}

export function parseCliArgs(argv = process.argv.slice(2)) {
  const { values } = parseArgs({
    args: argv,
    options: {
      plan: { type: "boolean", default: false },
      execute: { type: "boolean", default: false },
      cleanup: { type: "boolean", default: false },
      region: { type: "string" },
      account: { type: "string" },
      profile: { type: "string" },
      "snapshot-id": { type: "string" },
      "latest-snapshot": { type: "boolean", default: false },
      "dynamodb-backup-arn": { type: "string" },
      "db-subnet-group": { type: "string" },
      "vpc-security-group-id": { type: "string", multiple: true },
      "secret-arn": { type: "string" },
      database: { type: "string", default: DEFAULT_DATABASE },
      "no-query": { type: "boolean", default: false },
      "drill-id": { type: "string" },
      "state-file": { type: "string" },
    },
    strict: true,
  });

  if (values.plan && values.execute) {
    throw new Error("Specify either --plan or --execute, not both");
  }
  validateRegionAndAccount(values);
  if (values["drill-id"] !== undefined) {
    if (
      !/^(?:[a-z0-9]|[a-z0-9](?:[a-z0-9]|-(?!-)){0,22}[a-z0-9])$/.test(values["drill-id"])
    ) {
      throw new Error(
        "--drill-id must be 1-24 lowercase alphanumeric or single-hyphen characters starting and ending with a letter or digit",
      );
    }
  }
  if (values.cleanup) {
    if (values["snapshot-id"] || values["latest-snapshot"] || values["dynamodb-backup-arn"]) {
      throw new Error(
        "--cleanup cannot be combined with --snapshot-id, --latest-snapshot, or --dynamodb-backup-arn",
      );
    }
  } else {
    if (values["snapshot-id"] && values["latest-snapshot"]) {
      throw new Error("Specify either --snapshot-id or --latest-snapshot, not both");
    }
    if (!values["snapshot-id"] && !values["latest-snapshot"]) {
      throw new Error("Specify --snapshot-id <id> or --latest-snapshot (or use --cleanup)");
    }
    if (
      values["snapshot-id"] !== undefined &&
      !/^[a-zA-Z0-9:._-]{1,255}$/.test(values["snapshot-id"])
    ) {
      throw new Error("--snapshot-id must be a valid RDS cluster snapshot identifier or ARN");
    }
    if (
      values["dynamodb-backup-arn"] !== undefined &&
      !/^arn:aws[a-z-]*:dynamodb:[a-z0-9-]+:\d{12}:table\/[^/]+\/backup\/.+$/.test(
        values["dynamodb-backup-arn"],
      )
    ) {
      throw new Error("--dynamodb-backup-arn must be a valid DynamoDB backup ARN");
    }
    if (
      values["secret-arn"] !== undefined &&
      !/^arn:aws[a-z-]*:secretsmanager:[a-z0-9-]+:\d{12}:secret:.+$/.test(values["secret-arn"])
    ) {
      throw new Error("--secret-arn must be a valid Secrets Manager ARN");
    }
    if (!/^[a-zA-Z_][a-zA-Z0-9_]{0,62}$/.test(values.database)) {
      throw new Error("--database must be a valid PostgreSQL database name");
    }
  }

  const securityGroupIds = (values["vpc-security-group-id"] ?? [])
    .flatMap((entry) => entry.split(","))
    .map((entry) => entry.trim())
    .filter(Boolean);
  for (const sg of securityGroupIds) {
    if (!/^sg-[a-f0-9]+$/.test(sg)) {
      throw new Error(`Invalid --vpc-security-group-id: ${sg}`);
    }
  }

  return {
    action: values.cleanup ? "cleanup" : "drill",
    mode: values.execute ? "execute" : "plan",
    region: values.region,
    account: values.account,
    profile: values.profile,
    snapshotId: values["snapshot-id"],
    latestSnapshot: values["latest-snapshot"],
    dynamodbBackupArn: values["dynamodb-backup-arn"],
    dbSubnetGroup: values["db-subnet-group"],
    vpcSecurityGroupIds: securityGroupIds,
    secretArn: values["secret-arn"],
    database: values.database,
    noQuery: values["no-query"],
    drillId: values["drill-id"],
    stateFile: values["state-file"],
  };
}

function saveStateAtomic(filePath, state) {
  if (!filePath) return;
  const abs = resolve(filePath);
  mkdirSync(dirname(abs), { recursive: true, mode: 0o700 });
  const tmp = `${abs}.tmp.${process.pid}`;
  writeFileSync(tmp, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 });
  renameSync(tmp, abs);
}

function loadStateFile(filePath) {
  const abs = resolve(filePath);
  const raw = readFileSync(abs, "utf8");
  const parsed = JSON.parse(raw);
  if (!parsed || typeof parsed !== "object") {
    throw new Error(`Invalid restore-drill state file: ${filePath}`);
  }
  return parsed;
}

function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0 || pid === process.pid) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    return error?.code === "EPERM";
  }
}

function isActiveRunningReceipt(doc, { checkPidAlive = isPidAlive, currentHostname = osHostname() } = {}) {
  if (doc?.status !== "running") return false;
  if (doc.hostname && doc.hostname !== currentHostname) return false;
  return checkPidAlive(doc.pid);
}

function discoverReceiptsFromDir(stateDir, { account, region, drillId, checkPidAlive, currentHostname }) {
  const dir = resolve(stateDir);
  if (!existsSync(dir)) return { recoverable: [], active: [] };
  const recoverable = [];
  const active = [];
  for (const entry of readdirSync(dir)) {
    if (!entry.endsWith(".json")) continue;
    const fullPath = join(dir, entry);
    try {
      const doc = loadStateFile(fullPath);
      if (doc.account !== account || doc.region !== region) continue;
      if (doc.status === "passed" || doc.status === "cleaned_up") continue;
      if (isActiveRunningReceipt(doc, { checkPidAlive, currentHostname })) {
        active.push({ path: fullPath, doc });
        continue;
      }
      if (drillId && doc.drillId !== drillId) continue;
      recoverable.push({ path: fullPath, doc });
    } catch {
      // Ignore unreadable or non-receipt files during directory sweep.
    }
  }
  return { recoverable, active };
}

function listExistingStackResources(call, stackName) {
  return ignoreSyncNotFound(() => listStackResources(call, stackName)) ?? [];
}

function collectLiveStackPhysicalIds(call) {
  const physicalIds = new Set();
  for (const stackName of [
    "MultiAgentReviewer",
    "MultiAgentReviewerLifecycle",
    "MarAssets",
    "MultiAgentReviewerSetup",
  ]) {
    for (const r of listExistingStackResources(call, stackName)) {
      if (r.PhysicalResourceId) physicalIds.add(r.PhysicalResourceId);
    }
  }
  return physicalIds;
}

function discoverLiveAppDefaults(call) {
  const resources = listExistingStackResources(call, APP_STACK);
  const clusterIds = resources
    .filter((r) => r.ResourceType === "AWS::RDS::DBCluster" && r.PhysicalResourceId)
    .map((r) => r.PhysicalResourceId);
  const secretAttachments = resources
    .filter(
      (r) =>
        r.ResourceType === "AWS::SecretsManager::SecretTargetAttachment" &&
        r.PhysicalResourceId,
    )
    .map((r) => r.PhysicalResourceId);
  const historySecrets = resources
    .filter(
      (r) =>
        r.ResourceType === "AWS::SecretsManager::Secret" &&
        r.PhysicalResourceId &&
        String(r.LogicalResourceId ?? "").includes("HistorySecret"),
    )
    .map((r) => r.PhysicalResourceId);

  let cluster = null;
  if (clusterIds.length > 0) {
    const desc = ignoreSyncNotFound(() =>
      call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterIds[0]]),
    );
    cluster = desc?.DBClusters?.[0] ?? null;
  }

  return {
    liveClusterId: cluster?.DBClusterIdentifier ?? clusterIds[0] ?? null,
    dbSubnetGroup: cluster?.DBSubnetGroup ?? null,
    vpcSecurityGroupIds: (cluster?.VpcSecurityGroups ?? [])
      .map((sg) => sg?.VpcSecurityGroupId)
      .filter(Boolean),
    secretArn: secretAttachments[0] ?? historySecrets[0] ?? null,
  };
}

function resolveSourceSnapshot(call, options, liveDefaults) {
  if (options.snapshotId) {
    const attempts = [
      ["rds", "describe-db-cluster-snapshots", "--db-cluster-snapshot-identifier", options.snapshotId],
      [
        "rds",
        "describe-db-cluster-snapshots",
        "--db-cluster-snapshot-identifier",
        options.snapshotId,
        "--snapshot-type",
        "automated",
      ],
      [
        "rds",
        "describe-db-cluster-snapshots",
        "--db-cluster-snapshot-identifier",
        options.snapshotId,
        "--snapshot-type",
        "shared",
        "--include-shared",
      ],
    ];
    if (options.snapshotId.startsWith("awsbackup:")) {
      attempts.push([
        "rds",
        "describe-db-cluster-snapshots",
        "--db-cluster-snapshot-identifier",
        options.snapshotId,
        "--snapshot-type",
        "awsbackup",
      ]);
    }
    let snap = null;
    for (const args of attempts) {
      let out = null;
      try {
        out = ignoreSyncNotFound(() => call(args));
      } catch (error) {
        if (args.includes("awsbackup") && error?.awsCode === "InvalidParameterValue") {
          out = null;
        } else {
          throw error;
        }
      }
      if (out?.DBClusterSnapshots?.[0]) {
        snap = out.DBClusterSnapshots[0];
        break;
      }
    }
    if (!snap) {
      throw new Error(`RDS cluster snapshot not found: ${options.snapshotId}`);
    }
    if (String(snap.Status ?? "").toLowerCase() !== "available") {
      throw new Error(
        `RDS cluster snapshot ${snap.DBClusterSnapshotIdentifier} is in state "${snap.Status}", expected "available"`,
      );
    }
    return snap;
  }

  if (!liveDefaults.liveClusterId) {
    throw new Error(
      "--latest-snapshot requires a live MultiAgentReviewer Aurora cluster; pass --snapshot-id explicitly",
    );
  }
  const snapshots = [];
  let marker;
  do {
    const args = [
      "rds",
      "describe-db-cluster-snapshots",
      "--db-cluster-identifier",
      liveDefaults.liveClusterId,
    ];
    if (marker) args.push("--marker", marker);
    const out = call(args);
    snapshots.push(...(out?.DBClusterSnapshots ?? []));
    marker = out?.Marker;
  } while (marker);

  const available = snapshots
    .filter((s) => String(s.Status ?? "").toLowerCase() === "available")
    .sort((a, b) =>
      String(b.SnapshotCreateTime ?? "").localeCompare(String(a.SnapshotCreateTime ?? "")),
    );
  if (available.length === 0) {
    throw new Error(
      `No available Aurora cluster snapshots found for live cluster ${liveDefaults.liveClusterId}`,
    );
  }
  return available[0];
}

function buildCleanupCommand(options, stateFile, drillId) {
  const parts = [
    "node",
    "scripts/restore-drill.mjs",
    "--cleanup",
    "--execute",
    "--region",
    options.region,
  ];
  if (options.profile) parts.push("--profile", options.profile);
  if (options.account) parts.push("--account", options.account);
  if (drillId) parts.push("--drill-id", drillId);
  if (stateFile) parts.push("--state-file", stateFile);
  return parts.join(" ");
}

function assertNoPreexistingDrillResources(call, { clusterId, writerId, tableName }) {
  const existingCluster = ignoreSyncNotFound(() =>
    call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]),
  );
  if (existingCluster?.DBClusters?.[0]) {
    throw new Error(
      `Drill DB cluster ${clusterId} already exists; choose a fresh --drill-id or clean it up with --cleanup`,
    );
  }

  const existingInstance = ignoreSyncNotFound(() =>
    call(["rds", "describe-db-instances", "--db-instance-identifier", writerId]),
  );
  if (existingInstance?.DBInstances?.[0]) {
    throw new Error(
      `Drill DB instance ${writerId} already exists; choose a fresh --drill-id or clean it up with --cleanup`,
    );
  }

  if (tableName) {
    const existingTable = ignoreSyncNotFound(() =>
      call(["dynamodb", "describe-table", "--table-name", tableName]),
    );
    if (existingTable?.Table) {
      throw new Error(
        `Drill DynamoDB table ${tableName} already exists; choose a fresh --drill-id or clean it up with --cleanup`,
      );
    }
  }
}

function tableMatchesReceiptEvidence(table, evidenceList) {
  if (!Array.isArray(evidenceList) || evidenceList.length === 0) return false;
  return evidenceList.some((ev) => {
    if (!ev?.initiated) return false;
    if (ev.tableId) return table?.TableId === ev.tableId;
    return Boolean(ev.backupArn) && table?.RestoreSummary?.SourceBackupArn === ev.backupArn;
  });
}

const INSTANCE = {
  type: "rds:db-instance",
  label: "DB instance",
  status: "DBInstanceStatus",
  describe: (call, id) =>
    call(["rds", "describe-db-instances", "--db-instance-identifier", id])?.DBInstances?.[0],
  remove: (call, id) =>
    call(["rds", "delete-db-instance", "--db-instance-identifier", id, "--skip-final-snapshot"]),
};

const CLUSTER = {
  type: "rds:db-cluster",
  label: "DB cluster",
  status: "Status",
  describe: (call, id) =>
    call(["rds", "describe-db-clusters", "--db-cluster-identifier", id])?.DBClusters?.[0],
  protection: "DeletionProtection",
  unprotect: (call, id) =>
    call([
      "rds",
      "modify-db-cluster",
      "--db-cluster-identifier",
      id,
      "--no-deletion-protection",
      "--apply-immediately",
    ]),
  remove: (call, id) =>
    call(["rds", "delete-db-cluster", "--db-cluster-identifier", id, "--skip-final-snapshot"]),
};

const TABLE = {
  type: "dynamodb:table",
  label: "DynamoDB table",
  status: "TableStatus",
  describe: (call, id) => call(["dynamodb", "describe-table", "--table-name", id])?.Table,
  protection: "DeletionProtectionEnabled",
  unprotect: (call, id) =>
    call(["dynamodb", "update-table", "--table-name", id, "--no-deletion-protection-enabled"]),
  remove: (call, id) => call(["dynamodb", "delete-table", "--table-name", id]),
};

function tableTags(call, table) {
  if (!table.TableArn) return {};
  const out = ignoreSyncNotFound(() =>
    call(["dynamodb", "list-tags-of-resource", "--resource-arn", table.TableArn]),
  );
  return normalizeTagMap(out?.Tags);
}

function assertDrillOwnership(kind, id, tags, ownership, table) {
  if (hasCloudFormationTag(tags)) {
    throw new Error(`Refusing to delete CloudFormation-owned ${kind.label}: ${id}`);
  }
  if (hasOwnedDrillTags(tags, ownership?.drillId)) return;
  if (table && tableMatchesReceiptEvidence(table, ownership?.tableEvidenceByName?.get(id))) return;
  throw new Error(
    `Refusing to delete ${kind.label} ${id}: missing required restore-drill ownership tags` +
      (table ? " or matching backup receipt" : ""),
  );
}

async function teardownDrillResource(kind, id, call, liveIds, ownership, deps) {
  if (!isDrillResource(id) || liveIds.has(id)) {
    throw new Error(`Refusing to delete non-drill or stack-owned ${kind.label}: ${id}`);
  }
  const describe = () => ignoreSyncNotFound(() => kind.describe(call, id));
  const result = { resource: id, type: kind.type, status: "absent" };
  if (kind === CLUSTER) {
    result.memberResults = [];
    const cluster = await callWithSignalRetry(describe, deps);
    if (!cluster) return result;
    assertDrillOwnership(kind, id, normalizeTagMap(cluster.TagList), ownership);
    for (const member of cluster.DBClusterMembers ?? []) {
      const memberId = member?.DBInstanceIdentifier;
      if (memberId) {
        result.memberResults.push(
          await teardownDrillResource(INSTANCE, memberId, call, liveIds, ownership, deps),
        );
      }
    }
  }

  const maxAttempts = deps.maxTeardownWaitAttempts ?? deps.maxWaitAttempts;
  const signalBudget = { remaining: MAX_SIGNAL_RETRIES };
  let deleteRequested = false;
  // Retry the whole poll after a signal. A mutation may have succeeded before interruption.
  const poll = (attempt) => {
    const current = describe();
    if (!current) {
      return kind === CLUSTER || attempt > 0 ? "deleted" : "absent";
    }
    if (kind === INSTANCE) {
      assertDrillOwnership(kind, id, normalizeTagMap(current.TagList), ownership);
    }
    const status = String(current[kind.status] ?? "").toLowerCase();
    if (status === "deleting") {
      deleteRequested = true;
      return;
    }
    if (kind === TABLE) {
      if (deleteRequested || status === "creating" || status === "updating") return;
    } else if (NON_DELETABLE_RDS_STATES.has(status)) {
      return;
    }

    try {
      if (kind === TABLE) {
        assertDrillOwnership(kind, id, tableTags(call, current), ownership, current);
      }
      // Confirm protection is off on a subsequent poll before deleting.
      if (kind.protection && current[kind.protection]) {
        kind.unprotect(call, id);
      } else if (!deleteRequested) {
        kind.remove(call, id);
        deleteRequested = true;
      }
    } catch (error) {
      if (isNotFound(error)) return "deleted";
      if (canRetrySignal(error, signalBudget)) throw error;
      const retryable = kind === TABLE ? RETRYABLE_DDB_DELETE_CODES : RETRYABLE_RDS_DELETE_CODES;
      if (!retryable.has(error.awsCode)) throw error;
    }
  };

  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    const status = await callWithSignalRetry(() => poll(attempt), deps, signalBudget);
    if (status) return { ...result, status };
    if (attempt + 1 < maxAttempts) await deps.sleep(deps.waitIntervalMs);
  }
  const last = await callWithSignalRetry(describe, deps);
  if (!last) return { ...result, status: "deleted" };
  throw new Error(
    `Timed out waiting for drill ${kind.label} ${id} to be deleted (last status: ${last[kind.status]})`,
  );
}

async function runTeardownResources(call, targets, liveIds, ownership, deps, onProgress) {
  const results = [];
  const errors = [];
  for (const [kind, ids] of [
    [INSTANCE, targets.instances],
    [CLUSTER, targets.clusters],
    [TABLE, targets.tables],
  ]) {
    for (const id of ids ?? []) {
      let result;
      try {
        result = await teardownDrillResource(kind, id, call, liveIds, ownership, deps);
      } catch (error) {
        const message = error?.message ?? String(error);
        errors.push(message);
        result = { resource: id, type: kind.type, status: "failed", error: message };
      }
      results.push(result);
      onProgress?.(result, result.error ?? null);
    }
  }
  return { results, errors };
}

function hasReceiptConflict(evidenceList) {
  if (evidenceList.length <= 1) return false;
  const backupArns = new Set(evidenceList.map((ev) => ev.backupArn).filter(Boolean));
  if (backupArns.size > 1) return true;
  // Treat null tableId (interrupted before restore returned) as compatible with a non-null tableId for the same backup.
  const nonNullTableIds = new Set(evidenceList.map((ev) => ev.tableId).filter(Boolean));
  return nonNullTableIds.size > 1;
}

function discoverLeftoverDrillResources(
  call,
  liveIds,
  {
    account,
    region,
    drillId,
    stateFile,
    stateDir = DEFAULT_STATE_DIR,
    checkPidAlive = isPidAlive,
    currentHostname = osHostname(),
  },
) {
  const clusters = new Set();
  const instances = new Set();
  const tables = new Set();
  const skipped = [];
  const unresolved = [];
  const tableEvidenceByName = new Map();
  const receiptRecords = [];
  const activeDrillIds = new Set();
  const activeResourceNames = new Set();
  const receiptResourceNames = new Set();

  let effectiveDrillId = drillId ?? null;
  let stateDoc = null;
  if (stateFile) {
    stateDoc = loadStateFile(stateFile);
    if (!stateDoc.account || !stateDoc.region || !stateDoc.drillId) {
      throw new Error(
        `State file ${stateFile} is missing required identity fields (account, region, drillId)`,
      );
    }
    if (stateDoc.account !== account) {
      throw new Error(
        `State file ${stateFile} belongs to AWS account ${stateDoc.account}, not connected account ${account}`,
      );
    }
    if (stateDoc.region !== region) {
      throw new Error(
        `State file ${stateFile} belongs to AWS region ${stateDoc.region}, not --region ${region}`,
      );
    }
    if (effectiveDrillId && stateDoc.drillId !== effectiveDrillId) {
      throw new Error(
        `State file ${stateFile} belongs to drill "${stateDoc.drillId}", not --drill-id "${effectiveDrillId}"`,
      );
    }
    if (isActiveRunningReceipt(stateDoc, { checkPidAlive, currentHostname })) {
      throw new Error(
        `State file ${stateFile} belongs to an active running drill (pid ${stateDoc.pid}); wait for it or stop it before running --cleanup`,
      );
    }
    effectiveDrillId = stateDoc.drillId;
    receiptRecords.push({ path: stateFile, doc: stateDoc });
  }

  const dirReceipts = discoverReceiptsFromDir(stateDir, {
    account,
    region,
    drillId: effectiveDrillId,
    checkPidAlive,
    currentHostname,
  });
  for (const active of dirReceipts.active) {
    if (active.doc.drillId) activeDrillIds.add(active.doc.drillId);
    const ar = active.doc.resources ?? {};
    for (const name of [ar.clusterId, ar.writerId, ar.tableName].filter(Boolean)) {
      activeResourceNames.add(name);
    }
  }
  if (!stateFile) {
    receiptRecords.push(...dirReceipts.recoverable);
  }

  for (const { path: receiptPath, doc } of receiptRecords) {
    const r = doc.resources ?? {};
    for (const name of [r.clusterId, r.writerId, r.tableName].filter(Boolean)) {
      receiptResourceNames.add(name);
    }
    const backupArn = doc.source?.dynamodbBackupArn ?? null;
    const alreadyDeletedTable = (doc.teardown ?? []).some(
      (t) =>
        t?.type === "dynamodb:table" &&
        t?.resource === r.tableName &&
        (t.status === "deleted" || t.status === "absent"),
    );
    const initiated =
      !alreadyDeletedTable &&
      (Boolean(doc.dynamodbRestoreInitiated) ||
        Boolean(r.tableId) ||
        (doc.created ?? []).some((c) => c?.type === "dynamodb:table" && c?.resource === r.tableName));
    if (isDrillResource(r.tableName) && initiated) {
      const list = tableEvidenceByName.get(r.tableName) ?? [];
      list.push({
        receiptPath,
        drillId: doc.drillId ?? null,
        backupArn,
        tableId: r.tableId ?? null,
        initiated: true,
      });
      tableEvidenceByName.set(r.tableName, list);
    }
  }

  const conflictedTables = new Map();
  for (const [tname, list] of tableEvidenceByName.entries()) {
    if (hasReceiptConflict(list)) {
      conflictedTables.set(
        tname,
        list.map((ev) => ev.receiptPath),
      );
    }
  }

  function consider(targets, kind, id, tags, table) {
    const skip = (reason) => {
      targets.delete(id);
      if (reason) skipped.push({ type: kind.type, resource: id, reason });
      return false;
    };
    if (liveIds.has(id) || hasCloudFormationTag(tags)) return skip("stack-owned");
    if (activeResourceNames.has(id) || activeDrillIds.has(tags[DRILL_ID_TAG_KEY])) {
      return skip("active-drill");
    }
    if (!hasOwnedDrillTags(tags, effectiveDrillId)) {
      if (table && conflictedTables.has(id)) {
        unresolved.push({
          type: kind.type,
          resource: id,
          reason: "conflicting-receipts",
          receipts: conflictedTables.get(id),
        });
        return skip();
      }
      if (!table || !tableMatchesReceiptEvidence(table, tableEvidenceByName.get(id))) {
        if (tags[DRILL_TAG_KEY] !== DRILL_TAG_VALUE) return skip("missing-drill-tag");
        return skip(receiptResourceNames.has(id) ? "mismatched-or-missing-drill-id-tag" : null);
      }
    }
    if (table && !drillIdMatchesFilter(effectiveDrillId, id, tags)) return skip();
    targets.add(id);
    return true;
  }

  let clusterMarker;
  do {
    const args = ["rds", "describe-db-clusters"];
    if (clusterMarker) args.push("--marker", clusterMarker);
    const out = call(args);
    for (const c of out?.DBClusters ?? []) {
      const id = c?.DBClusterIdentifier;
      if (!isDrillResource(id)) continue;
      if (!consider(clusters, CLUSTER, id, normalizeTagMap(c.TagList))) continue;
      for (const member of c.DBClusterMembers ?? []) {
        const mId = member?.DBInstanceIdentifier;
        if (isDrillResource(mId) && !liveIds.has(mId) && !activeResourceNames.has(mId)) {
          instances.add(mId);
        }
      }
    }
    clusterMarker = out?.Marker;
  } while (clusterMarker);

  let instMarker;
  do {
    const args = ["rds", "describe-db-instances"];
    if (instMarker) args.push("--marker", instMarker);
    const out = call(args);
    for (const i of out?.DBInstances ?? []) {
      const id = i?.DBInstanceIdentifier;
      if (isDrillResource(id)) consider(instances, INSTANCE, id, normalizeTagMap(i.TagList));
    }
    instMarker = out?.Marker;
  } while (instMarker);

  let lastTable;
  do {
    const args = ["dynamodb", "list-tables"];
    if (lastTable) args.push("--exclusive-start-table-name", lastTable);
    const out = call(args);
    for (const tname of out?.TableNames ?? []) {
      if (!isDrillResource(tname)) continue;
      if (liveIds.has(tname) || activeResourceNames.has(tname)) {
        consider(tables, TABLE, tname, {});
        continue;
      }
      const table = ignoreSyncNotFound(() => TABLE.describe(call, tname));
      if (!table?.TableArn) continue;
      let tags = {};
      try {
        tags = tableTags(call, table);
      } catch (error) {
        const creating = String(table.TableStatus ?? "").toUpperCase() === "CREATING";
        if (!creating || !RETRYABLE_DDB_DELETE_CODES.has(error.awsCode)) throw error;
      }
      consider(tables, TABLE, tname, tags, table);
    }
    lastTable = out?.LastEvaluatedTableName;
  } while (lastTable);

  return {
    effectiveDrillId,
    instances: Array.from(instances).sort(),
    clusters: Array.from(clusters).sort(),
    tables: Array.from(tables).sort(),
    skipped,
    unresolved,
    stateDoc,
    receiptRecords,
    tableEvidenceByName,
  };
}

export async function runRestoreDrill(options, deps = {}) {
  const aws = deps.aws ?? awsCLI;
  const sleep = deps.sleep ?? defaultSleep;
  const log = deps.log ?? ((msg) => console.log(msg));
  const now = deps.now ?? (() => new Date());
  const stateDir = deps.stateDir ?? DEFAULT_STATE_DIR;
  const waitOpts = {
    sleep,
    maxWaitAttempts: deps.maxWaitAttempts ?? 120,
    maxTeardownWaitAttempts: deps.maxTeardownWaitAttempts ?? 360,
    waitIntervalMs: deps.waitIntervalMs ?? 5000,
  };
  const call = (args, extra = {}) =>
    aws(args, { region: options.region, profile: options.profile, ...extra });

  const { Account: account } = getCallerIdentity(call, options.account);

  const liveIds = collectLiveStackPhysicalIds(call);

  if (options.action === "cleanup") {
    const discovered = discoverLeftoverDrillResources(call, liveIds, {
      account,
      region: options.region,
      drillId: options.drillId,
      stateFile: options.stateFile,
      stateDir,
      checkPidAlive: deps.checkPidAlive,
      currentHostname: deps.currentHostname,
    });
    const plan = {
      action: "cleanup",
      mode: options.mode,
      account,
      region: options.region,
      drillIdFilter: discovered.effectiveDrillId,
      stateFile: options.stateFile ?? null,
      targets: {
        instances: discovered.instances,
        clusters: discovered.clusters,
        tables: discovered.tables,
      },
      skipped: discovered.skipped,
      unresolved: discovered.unresolved,
    };

    if (options.mode === "plan") {
      log(JSON.stringify(plan, null, 2));
      return plan;
    }

    const teardown = await runTeardownResources(
      call,
      plan.targets,
      liveIds,
      {
        drillId: discovered.effectiveDrillId,
        tableEvidenceByName: discovered.tableEvidenceByName,
      },
      waitOpts,
    );
    const unresolvedErrors = discovered.unresolved.map(
      (u) => `Unresolved cleanup conflict for ${u.type} ${u.resource} (${u.reason})`,
    );
    const allErrors = [...teardown.errors, ...unresolvedErrors];
    const result = {
      ...plan,
      status: allErrors.length === 0 ? "cleaned" : "failed",
      teardown: teardown.results,
      errors: allErrors,
    };

    const resultByResource = new Map(teardown.results.map((r) => [r.resource, r]));
    const skippedByResource = new Map(discovered.skipped.map((s) => [s.resource, s]));
    const unresolvedByResource = new Map(discovered.unresolved.map((u) => [u.resource, u]));

    for (const rec of discovered.receiptRecords) {
      const r = rec.doc.resources ?? {};
      const named = [r.writerId, r.clusterId, r.tableName].filter(Boolean);
      const receiptErrors = [];
      for (const name of named) {
        const failed = resultByResource.get(name);
        if (failed?.status === "failed") {
          receiptErrors.push(failed.error ?? `Failed to delete ${name}`);
        }
        const skippedEntry = skippedByResource.get(name);
        if (skippedEntry) {
          receiptErrors.push(
            `Skipped ${skippedEntry.type} ${skippedEntry.resource}: ${skippedEntry.reason}`,
          );
        }
        const unresolvedEntry = unresolvedByResource.get(name);
        if (unresolvedEntry) {
          receiptErrors.push(
            `Unresolved ${unresolvedEntry.type} ${unresolvedEntry.resource}: ${unresolvedEntry.reason}`,
          );
        }
      }
      if (receiptErrors.length > 0) {
        saveStateAtomic(rec.path, {
          ...rec.doc,
          status: "cleanup_failed",
          cleanupCompletedAt: now().toISOString(),
          cleanupTeardown: teardown.results,
          cleanupErrors: receiptErrors,
        });
      } else {
        saveStateAtomic(rec.path, {
          ...rec.doc,
          status: "cleaned_up",
          cleanupCompletedAt: now().toISOString(),
          cleanupTeardown: teardown.results,
          cleanupErrors: [],
        });
      }
    }
    log(JSON.stringify(result, null, 2));
    if (allErrors.length > 0) {
      throw new Error(`Restore-drill cleanup failed: ${allErrors.join("; ")}`);
    }
    return result;
  }

  // Normal drill mode: resolve snapshot, network, and drill resource names.
  const liveDefaults = discoverLiveAppDefaults(call);
  const snapshot = resolveSourceSnapshot(call, options, liveDefaults);
  const dbSubnetGroup = options.dbSubnetGroup ?? liveDefaults.dbSubnetGroup;
  const vpcSecurityGroupIds =
    options.vpcSecurityGroupIds.length > 0
      ? options.vpcSecurityGroupIds
      : liveDefaults.vpcSecurityGroupIds;
  const secretArn = options.noQuery ? null : (options.secretArn ?? liveDefaults.secretArn);

  if (!dbSubnetGroup) {
    throw new Error(
      "Could not resolve DB subnet group from MultiAgentReviewer stack; pass --db-subnet-group",
    );
  }
  if (vpcSecurityGroupIds.length === 0) {
    throw new Error(
      "Could not resolve VPC security groups from MultiAgentReviewer stack; pass --vpc-security-group-id",
    );
  }
  if (!options.noQuery && !secretArn) {
    throw new Error(
      "Could not resolve Aurora secret ARN for Data API verification; pass --secret-arn or --no-query",
    );
  }
  if (options.dynamodbBackupArn) {
    const backupDesc = call([
      "dynamodb",
      "describe-backup",
      "--backup-arn",
      options.dynamodbBackupArn,
    ]);
    const bStatus = String(
      backupDesc?.BackupDescription?.BackupDetails?.BackupStatus ?? "",
    ).toUpperCase();
    if (bStatus && bStatus !== "AVAILABLE") {
      throw new Error(
        `DynamoDB backup ${options.dynamodbBackupArn} is in state "${bStatus}", expected "AVAILABLE"`,
      );
    }
  }

  const drillId = options.drillId ?? defaultDrillId(now(), deps.randomHex);
  const { clusterId, writerId, tableName: baseTableName } =
    expectedResourceNamesForDrillId(drillId);
  const tableName = options.dynamodbBackupArn ? baseTableName : null;
  const stateFile = options.stateFile ?? join(stateDir, `${drillId}.json`);
  const restoreSnapshotRef =
    snapshot.DBClusterSnapshotArn ?? snapshot.DBClusterSnapshotIdentifier;

  for (const candidate of [clusterId, writerId, tableName].filter(Boolean)) {
    if (liveIds.has(candidate)) {
      throw new Error(`Drill resource identifier collides with a live stack resource: ${candidate}`);
    }
  }

  const plan = {
    action: "drill",
    mode: options.mode,
    account,
    region: options.region,
    drillId,
    stateFile,
    source: {
      snapshotId: snapshot.DBClusterSnapshotIdentifier,
      snapshotArn: snapshot.DBClusterSnapshotArn ?? null,
      restoreSnapshotRef,
      engine: snapshot.Engine ?? "aurora-postgresql",
      engineVersion: snapshot.EngineVersion ?? null,
      dynamodbBackupArn: options.dynamodbBackupArn ?? null,
    },
    network: {
      dbSubnetGroup,
      vpcSecurityGroupIds,
    },
    resources: {
      clusterId,
      writerId,
      tableName,
    },
    verification: {
      queryEnabled: !options.noQuery,
      database: options.noQuery ? null : options.database,
      secretArn,
    },
    teardownGuaranteed: true,
    cleanupCommand: buildCleanupCommand(options, stateFile, drillId),
  };

  if (options.mode === "plan") {
    log(JSON.stringify(plan, null, 2));
    return plan;
  }

  // Refuse before writing state or mutating AWS if any planned identifier already exists.
  assertNoPreexistingDrillResources(call, { clusterId, writerId, tableName });

  const state = {
    version: 1,
    pid: process.pid,
    hostname: deps.currentHostname ?? osHostname(),
    status: "running",
    startedAt: now().toISOString(),
    completedAt: null,
    interrupted: null,
    interruptedDuringTeardown: null,
    dynamodbRestoreInitiated: false,
    account,
    region: options.region,
    drillId,
    source: plan.source,
    resources: { ...plan.resources, tableId: null },
    created: [],
    verification: null,
    teardown: [],
    errors: [],
    cleanupCommand: plan.cleanupCommand,
  };
  saveStateAtomic(stateFile, state);

  const abortController = new AbortController();
  let interrupted = null;
  let cleaning = false;
  const registerSignals =
    deps.registerSignals ??
    ((handler) => {
      const listeners = [];
      for (const sig of Object.keys(SIGNAL_EXIT_CODES)) {
        const fn = () => handler(sig);
        process.on(sig, fn);
        listeners.push([sig, fn]);
      }
      return () => {
        for (const [sig, fn] of listeners) {
          process.off(sig, fn);
        }
      };
    });

  const unregisterSignals = registerSignals((sig) => {
    if (cleaning) {
      // Record signal during teardown for auditability while letting teardown finish.
      state.interruptedDuringTeardown ??= sig;
      try {
        saveStateAtomic(stateFile, state);
      } catch {
        // Best-effort state flush.
      }
      return;
    }
    const code = SIGNAL_EXIT_CODES[sig] ?? 130;
    if (!interrupted) {
      interrupted = { signal: sig, code };
      state.interrupted = sig;
      try {
        saveStateAtomic(stateFile, state);
      } catch {
        // Best-effort state flush on interrupt; teardown still proceeds.
      }
    }
    if (!abortController.signal.aborted) {
      abortController.abort(sig);
    }
  });

  let attemptedCluster = false;
  let attemptedWriter = false;
  let attemptedTable = false;
  const tableEvidenceByName = new Map();
  let primaryError = null;
  let teardownOutcome = { results: [], errors: [] };

  try {
    // 1. Restore Aurora cluster into a separate, auto-pausing Serverless v2 drill cluster.
    const restoreArgs = [
      "rds",
      "restore-db-cluster-from-snapshot",
      "--db-cluster-identifier",
      clusterId,
      "--snapshot-identifier",
      restoreSnapshotRef,
      "--engine",
      plan.source.engine,
      "--db-subnet-group-name",
      dbSubnetGroup,
      "--vpc-security-group-ids",
      ...vpcSecurityGroupIds,
      "--serverless-v2-scaling-configuration",
      "MinCapacity=0,MaxCapacity=1,SecondsUntilAutoPause=300",
      "--no-deletion-protection",
      "--backup-retention-period",
      "1",
      "--tags",
      `Key=${MANAGED_BY_TAG_KEY},Value=${MANAGED_BY_TAG_VALUE}`,
      `Key=${DRILL_TAG_KEY},Value=${DRILL_TAG_VALUE}`,
      `Key=${DRILL_ID_TAG_KEY},Value=${drillId}`,
      `Key=${SOURCE_SNAPSHOT_TAG_KEY},Value=${snapshot.DBClusterSnapshotIdentifier}`,
    ];
    if (plan.source.engineVersion) {
      restoreArgs.push("--engine-version", plan.source.engineVersion);
    }

    // Single-attempt create avoids SDK self-retry turning our own create into AlreadyExists,
    // so AlreadyExists always indicates a concurrent/foreign resource we must not delete.
    attemptedCluster = true;
    let restoredCluster;
    try {
      restoredCluster = call(restoreArgs, { maxAttempts: 1 });
    } catch (error) {
      if (ALREADY_EXISTS_CODES.has(error?.awsCode)) {
        attemptedCluster = false;
      }
      throw error;
    }
    state.created.push({
      type: "rds:db-cluster",
      resource: clusterId,
      arn: restoredCluster?.DBCluster?.DBClusterArn ?? null,
    });
    saveStateAtomic(stateFile, state);

    const clusterArn = await waitUntil(
      async () => {
        const desc = call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]);
        const c = desc?.DBClusters?.[0];
        if (!c) throw new Error(`Drill DB cluster disappeared during restore: ${clusterId}`);
        const status = String(c.Status ?? "").toLowerCase();
        if (status === "available") return { done: true, value: c.DBClusterArn };
        if (TERMINAL_RESTORE_CLUSTER_STATES.has(status)) {
          throw new Error(`Drill DB cluster ${clusterId} entered terminal status: ${status}`);
        }
        return { done: false };
      },
      `drill DB cluster ${clusterId} to become available`,
      {
        sleep,
        signal: abortController.signal,
        maxAttempts: waitOpts.maxWaitAttempts,
        intervalMs: waitOpts.waitIntervalMs,
      },
    );

    // 2. Create Serverless v2 writer instance (never provisioned db.t4g.*).
    attemptedWriter = true;
    try {
      call(
        [
          "rds",
          "create-db-instance",
          "--db-instance-identifier",
          writerId,
          "--db-cluster-identifier",
          clusterId,
          "--db-instance-class",
          "db.serverless",
          "--engine",
          plan.source.engine,
          "--no-publicly-accessible",
          "--tags",
          `Key=${MANAGED_BY_TAG_KEY},Value=${MANAGED_BY_TAG_VALUE}`,
          `Key=${DRILL_TAG_KEY},Value=${DRILL_TAG_VALUE}`,
          `Key=${DRILL_ID_TAG_KEY},Value=${drillId}`,
        ],
        { maxAttempts: 1 },
      );
    } catch (error) {
      if (ALREADY_EXISTS_CODES.has(error?.awsCode)) {
        attemptedWriter = false;
      }
      throw error;
    }
    state.created.push({ type: "rds:db-instance", resource: writerId });
    saveStateAtomic(stateFile, state);

    await waitUntil(
      async () => {
        const desc = call(["rds", "describe-db-instances", "--db-instance-identifier", writerId]);
        const inst = desc?.DBInstances?.[0];
        if (!inst) throw new Error(`Drill DB writer disappeared during creation: ${writerId}`);
        const status = String(inst.DBInstanceStatus ?? "").toLowerCase();
        if (status === "available") return { done: true, value: inst };
        if (TERMINAL_RESTORE_INSTANCE_STATES.has(status)) {
          throw new Error(`Drill DB writer ${writerId} entered terminal status: ${status}`);
        }
        return { done: false };
      },
      `drill DB writer ${writerId} to become available`,
      {
        sleep,
        signal: abortController.signal,
        maxAttempts: waitOpts.maxWaitAttempts,
        intervalMs: waitOpts.waitIntervalMs,
      },
    );

    // 3. Optional DynamoDB backup restore + data-plane read check.
    let tableVerification = null;
    if (tableName && options.dynamodbBackupArn) {
      attemptedTable = true;
      state.dynamodbRestoreInitiated = true;
      saveStateAtomic(stateFile, state);
      tableEvidenceByName.set(tableName, [
        { drillId, backupArn: options.dynamodbBackupArn, tableId: null, initiated: true },
      ]);

      let restoredTable;
      try {
        restoredTable = call(
          [
            "dynamodb",
            "restore-table-from-backup",
            "--target-table-name",
            tableName,
            "--backup-arn",
            options.dynamodbBackupArn,
          ],
          { maxAttempts: 1 },
        );
      } catch (error) {
        if (ALREADY_EXISTS_CODES.has(error?.awsCode)) {
          attemptedTable = false;
          state.dynamodbRestoreInitiated = false;
          tableEvidenceByName.delete(tableName);
          saveStateAtomic(stateFile, state);
        }
        throw error;
      }
      const tableArn = restoredTable?.TableDescription?.TableArn ?? null;
      const tableId = restoredTable?.TableDescription?.TableId ?? null;
      if (tableId) {
        state.resources.tableId = tableId;
        tableEvidenceByName.set(tableName, [
          { drillId, backupArn: options.dynamodbBackupArn, tableId, initiated: true },
        ]);
      }
      state.created.push({ type: "dynamodb:table", resource: tableName, arn: tableArn, tableId });
      saveStateAtomic(stateFile, state);

      const activeTable = await waitUntil(
        async () => {
          const desc = call(["dynamodb", "describe-table", "--table-name", tableName]);
          const t = desc?.Table;
          if (!t) throw new Error(`Drill DynamoDB table disappeared during restore: ${tableName}`);
          const status = String(t.TableStatus ?? "").toUpperCase();
          if (status === "ACTIVE") return { done: true, value: t };
          if (["DELETING", "INACCESSIBLE_ENCRYPTION_CREDENTIALS"].includes(status)) {
            throw new Error(`Drill DynamoDB table ${tableName} entered terminal status: ${status}`);
          }
          return { done: false };
        },
        `drill DynamoDB table ${tableName} to become ACTIVE`,
        {
          sleep,
          signal: abortController.signal,
          maxAttempts: waitOpts.maxWaitAttempts,
          intervalMs: waitOpts.waitIntervalMs,
        },
      );

      if (activeTable?.TableArn) {
        call([
          "dynamodb",
          "tag-resource",
          "--resource-arn",
          activeTable.TableArn,
          "--tags",
          `Key=${MANAGED_BY_TAG_KEY},Value=${MANAGED_BY_TAG_VALUE}`,
          `Key=${DRILL_TAG_KEY},Value=${DRILL_TAG_VALUE}`,
          `Key=${DRILL_ID_TAG_KEY},Value=${drillId}`,
        ]);
      }

      const scanOut = call([
        "dynamodb",
        "scan",
        "--table-name",
        tableName,
        "--limit",
        "1",
        "--select",
        "COUNT",
        "--no-paginate",
      ]);

      tableVerification = {
        tableName,
        status: activeTable?.TableStatus ?? "ACTIVE",
        estimatedItemCount: activeTable?.ItemCount ?? null,
        dataPlaneReadVerified: true,
        sampleScannedCount: scanOut?.ScannedCount ?? 0,
      };
    }

    // 4. Enable RDS Data API on the Serverless v2 cluster and run read-only verification.
    let queryVerification = { skipped: true };
    if (!options.noQuery) {
      const targetClusterArn =
        clusterArn ?? `arn:aws:rds:${options.region}:${account}:cluster:${clusterId}`;
      call(["rds", "enable-http-endpoint", "--resource-arn", targetClusterArn]);

      await waitUntil(
        async () => {
          const desc = call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]);
          const c = desc?.DBClusters?.[0];
          if (!c) throw new Error(`Drill DB cluster disappeared while enabling Data API: ${clusterId}`);
          const status = String(c.Status ?? "").toLowerCase();
          if (TERMINAL_RESTORE_CLUSTER_STATES.has(status)) {
            throw new Error(
              `Drill DB cluster ${clusterId} entered terminal status while enabling Data API: ${status}`,
            );
          }
          if (c.HttpEndpointEnabled) return { done: true, value: true };
          return { done: false };
        },
        `Data API HTTP endpoint on ${clusterId}`,
        {
          sleep,
          signal: abortController.signal,
          maxAttempts: waitOpts.maxWaitAttempts,
          intervalMs: waitOpts.waitIntervalMs,
        },
      );

      let lastQueryError = null;
      let stmt;
      try {
        stmt = await waitUntil(
          async () => {
            try {
              const res = call([
                "rds-data",
                "execute-statement",
                "--resource-arn",
                targetClusterArn,
                "--secret-arn",
                secretArn,
                "--database",
                options.database,
                "--sql",
                "SELECT count(*) AS review_runs FROM review_runs",
              ]);
              return { done: true, value: res };
            } catch (error) {
              if (error?.awsCode === "DatabaseResumingException") {
                lastQueryError = error;
                return { done: false };
              }
              const msg = `${error?.message ?? ""} ${error?.stderr ?? ""}`;
              if (
                (error?.awsCode === "BadRequestException" ||
                  error?.awsCode === "StatementTimeoutException") &&
                /http endpoint.*not enabled|communications link failure|(?:database|cluster).*resuming/i.test(
                  msg,
                )
              ) {
                lastQueryError = error;
                return { done: false };
              }
              throw error;
            }
          },
          `Data API verification query on ${clusterId}`,
          {
            sleep,
            signal: abortController.signal,
            maxAttempts: Math.min(waitOpts.maxWaitAttempts, 24),
            intervalMs: waitOpts.waitIntervalMs,
          },
        );
      } catch (error) {
        if (lastQueryError && /Timed out waiting for/.test(error?.message ?? "")) {
          throw lastQueryError;
        }
        throw error;
      }

      const rawVal = stmt?.records?.[0]?.[0];
      const count = rawVal?.longValue ?? rawVal?.stringValue ?? null;
      queryVerification = {
        skipped: false,
        database: options.database,
        reviewRunsCount: count !== null ? Number(count) : null,
      };
    }

    state.verification = {
      aurora: queryVerification,
      dynamodb: tableVerification,
    };
    saveStateAtomic(stateFile, state);
  } catch (error) {
    primaryError = error;
    state.errors.push(error?.message ?? String(error));
  } finally {
    cleaning = true;
    const targets = {
      instances: attemptedWriter ? [writerId] : [],
      clusters: attemptedCluster ? [clusterId] : [],
      tables: attemptedTable && tableName ? [tableName] : [],
    };
    try {
      teardownOutcome = await runTeardownResources(
        call,
        targets,
        liveIds,
        { drillId, tableEvidenceByName },
        waitOpts,
        (res, errMsg) => {
          state.teardown.push(res);
          if (errMsg) state.errors.push(errMsg);
          try {
            saveStateAtomic(stateFile, state);
          } catch {
            // Best-effort incremental receipt flush.
          }
        },
      );
    } catch (teardownFatal) {
      teardownOutcome = {
        results: teardownOutcome.results,
        errors: [...teardownOutcome.errors, teardownFatal?.message ?? String(teardownFatal)],
      };
    } finally {
      unregisterSignals();
    }

    state.teardown = teardownOutcome.results;
    state.errors = Array.from(new Set([...state.errors, ...teardownOutcome.errors]));
    state.completedAt = now().toISOString();
    state.status = interrupted
      ? "interrupted"
      : primaryError || teardownOutcome.errors.length > 0
        ? "failed"
        : "passed";
    try {
      saveStateAtomic(stateFile, state);
    } catch (saveError) {
      state.errors.push(`Failed to save state file ${stateFile}: ${saveError.message}`);
    }
  }

  log(JSON.stringify(state, null, 2));

  if (teardownOutcome.errors.length > 0) {
    const err = new Error(
      `Restore-drill teardown failed (${teardownOutcome.errors.join("; ")}). Recover with: ${plan.cleanupCommand}`,
    );
    err.exitCode = interrupted?.code ?? 1;
    throw err;
  }

  if (interrupted) {
    const err = new Error(
      `Restore drill interrupted by ${interrupted.signal}; all drill resources were torn down`,
    );
    err.exitCode = interrupted.code;
    throw err;
  }

  if (primaryError) {
    throw primaryError;
  }

  return state;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const options = parseCliArgs(process.argv.slice(2));
    await runRestoreDrill(options);
  } catch (error) {
    console.error(error?.message ?? String(error));
    process.exit(Number.isInteger(error?.exitCode) ? error.exitCode : 1);
  }
}
