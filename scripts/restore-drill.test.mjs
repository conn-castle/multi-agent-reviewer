import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { parseCliArgs, runRestoreDrill } from "./restore-drill.mjs";

function awsError(service, op, code, message) {
  const err = new Error(`AWS ${service} ${op} failed (${code}): ${message}`);
  err.awsCode = code;
  err.stderr = `An error occurred (${code}) when calling the ${op} operation: ${message}`;
  return err;
}

function makeFakeAws(initial = {}) {
  const calls = [];
  const account = initial.account ?? "333344445555";
  const region = initial.region ?? "us-east-1";
  const liveClusterId = initial.liveClusterId ?? "multiagentreviewer-history-live";
  const liveSecretArn =
    initial.liveSecretArn ??
    `arn:aws:secretsmanager:${region}:${account}:secret:MultiAgentReviewerHistorySe-live`;
  const stacks = initial.stacks ?? {
    MultiAgentReviewer: [
      {
        LogicalResourceId: "HistoryC127576E",
        ResourceType: "AWS::RDS::DBCluster",
        PhysicalResourceId: liveClusterId,
      },
      {
        LogicalResourceId: "HistorySecretAttachment59CAF3D3",
        ResourceType: "AWS::SecretsManager::SecretTargetAttachment",
        PhysicalResourceId: liveSecretArn,
      },
      {
        LogicalResourceId: "ManagementAuth4C693EE5",
        ResourceType: "AWS::DynamoDB::Table",
        PhysicalResourceId: "MultiAgentReviewer-ManagementAuth-live",
      },
    ],
  };
  const snapshots = initial.snapshots ?? [
    {
      DBClusterSnapshotIdentifier: "snap-older",
      DBClusterSnapshotArn: `arn:aws:rds:${region}:${account}:cluster-snapshot:snap-older`,
      DBClusterIdentifier: liveClusterId,
      SnapshotType: "manual",
      Engine: "aurora-postgresql",
      EngineVersion: "16.13",
      Status: "available",
      SnapshotCreateTime: "2026-11-28T00:00:00Z",
    },
    {
      DBClusterSnapshotIdentifier: "snap-latest",
      DBClusterSnapshotArn: `arn:aws:rds:${region}:${account}:cluster-snapshot:snap-latest`,
      DBClusterIdentifier: liveClusterId,
      SnapshotType: "manual",
      Engine: "aurora-postgresql",
      EngineVersion: "16.13",
      Status: "available",
      SnapshotCreateTime: "2026-12-01T00:00:00Z",
    },
    {
      DBClusterSnapshotIdentifier: "rds:live-2026-12-02",
      DBClusterSnapshotArn: `arn:aws:rds:${region}:${account}:cluster-snapshot:rds:live-2026-12-02`,
      DBClusterIdentifier: liveClusterId,
      SnapshotType: "automated",
      Engine: "aurora-postgresql",
      EngineVersion: "16.13",
      Status: "available",
      SnapshotCreateTime: "2026-12-02T00:00:00Z",
    },
  ];
  const backups = initial.backups ?? {
    [`arn:aws:dynamodb:${region}:${account}:table/ManagementAuth/backup/0123456789`]: {
      BackupStatus: "AVAILABLE",
    },
  };

  const clusters = new Map();
  clusters.set(liveClusterId, {
    DBClusterIdentifier: liveClusterId,
    DBClusterArn: `arn:aws:rds:${region}:${account}:cluster:${liveClusterId}`,
    Status: "available",
    DBSubnetGroup: "mar-subnet-group",
    VpcSecurityGroups: [{ VpcSecurityGroupId: "sg-0123456789abcdef0" }],
    DeletionProtection: true,
    HttpEndpointEnabled: true,
    DBClusterMembers: [{ DBInstanceIdentifier: `${liveClusterId}-writer` }],
    TagList: [{ Key: "aws:cloudformation:stack-name", Value: "MultiAgentReviewer" }],
  });
  for (const extra of initial.extraClusters ?? []) {
    clusters.set(extra.DBClusterIdentifier, structuredClone(extra));
  }

  const instances = new Map();
  instances.set(`${liveClusterId}-writer`, {
    DBInstanceIdentifier: `${liveClusterId}-writer`,
    DBClusterIdentifier: liveClusterId,
    DBInstanceStatus: "available",
    TagList: [{ Key: "aws:cloudformation:stack-name", Value: "MultiAgentReviewer" }],
  });
  for (const extra of initial.extraInstances ?? []) {
    instances.set(extra.DBInstanceIdentifier, structuredClone(extra));
  }

  const tables = new Map();
  tables.set("MultiAgentReviewer-ManagementAuth-live", {
    TableName: "MultiAgentReviewer-ManagementAuth-live",
    TableArn: `arn:aws:dynamodb:${region}:${account}:table/MultiAgentReviewer-ManagementAuth-live`,
    TableStatus: "ACTIVE",
    ItemCount: 100,
    Tags: [{ Key: "aws:cloudformation:stack-name", Value: "MultiAgentReviewer" }],
  });
  for (const extra of initial.extraTables ?? []) {
    tables.set(extra.TableName, structuredClone(extra));
  }

  function parseTagArgs(args) {
    const idx = args.indexOf("--tags");
    if (idx < 0) return [];
    const tags = [];
    for (let i = idx + 1; i < args.length; i++) {
      if (args[i].startsWith("--")) break;
      const m = args[i].match(/^Key=([^,]+),Value=(.*)$/);
      if (m) tags.push({ Key: m[1], Value: m[2] });
    }
    return tags;
  }

  function flagValue(args, flag) {
    const idx = args.indexOf(flag);
    return idx >= 0 ? args[idx + 1] : undefined;
  }

  const aws = (args) => {
    calls.push([...args]);
    if (initial.onCall) {
      const override = initial.onCall(args, { clusters, instances, tables, calls });
      if (override !== undefined) return override;
    }

    const [service, op] = args;
    if (service === "sts" && op === "get-caller-identity") {
      return { Account: account, Arn: `arn:aws:sts::${account}:assumed-role/Admin/test` };
    }
    if (service === "cloudformation" && op === "list-stack-resources") {
      const name = flagValue(args, "--stack-name");
      if (!stacks[name]) throw awsError(service, op, "ValidationError", `Stack ${name} does not exist`);
      return { StackResourceSummaries: stacks[name] };
    }
    if (service === "rds" && op === "describe-db-cluster-snapshots") {
      const snapId = flagValue(args, "--db-cluster-snapshot-identifier");
      const clusterId = flagValue(args, "--db-cluster-identifier");
      const snapType = flagValue(args, "--snapshot-type");
      let list = snapshots;
      if (snapId) {
        list = list.filter(
          (s) => s.DBClusterSnapshotIdentifier === snapId || s.DBClusterSnapshotArn === snapId,
        );
        // Simulate AWS requiring --snapshot-type automated for explicit automated snapshot lookups.
        if (!snapType) {
          list = list.filter((s) => s.SnapshotType !== "automated");
        }
      }
      if (snapType) {
        if (!["manual", "automated", "shared", "public", "awsbackup"].includes(snapType)) {
          throw awsError(service, op, "InvalidParameterValue", `Invalid SnapshotType: ${snapType}`);
        }
        list = list.filter((s) => s.SnapshotType === snapType);
      }
      if (clusterId) list = list.filter((s) => s.DBClusterIdentifier === clusterId);
      if (snapId && list.length === 0) {
        throw awsError(service, op, "DBClusterSnapshotNotFoundFault", `Snapshot ${snapId} not found`);
      }
      return { DBClusterSnapshots: list };
    }
    if (service === "rds" && op === "describe-db-clusters") {
      const id = flagValue(args, "--db-cluster-identifier");
      if (id) {
        const c = clusters.get(id);
        if (!c) throw awsError(service, op, "DBClusterNotFoundFault", `Cluster ${id} not found`);
        if (c._statusQueue?.length) {
          c.Status = c._statusQueue.shift();
          if (c.Status === "__DELETED__") {
            clusters.delete(id);
            throw awsError(service, op, "DBClusterNotFoundFault", `Cluster ${id} not found`);
          }
        }
        return { DBClusters: [c] };
      }
      return { DBClusters: Array.from(clusters.values()) };
    }
    if (service === "rds" && op === "restore-db-cluster-from-snapshot") {
      // Guard against invalid CLI options (AWS RestoreDBClusterFromSnapshot rejects --enable-http-endpoint).
      if (args.includes("--enable-http-endpoint")) {
        throw new Error("Unknown options: --enable-http-endpoint");
      }
      const id = flagValue(args, "--db-cluster-identifier");
      if (clusters.has(id)) {
        throw awsError(service, op, "DBClusterAlreadyExistsFault", `Cluster ${id} already exists`);
      }
      const c = {
        DBClusterIdentifier: id,
        DBClusterArn: `arn:aws:rds:${region}:${account}:cluster:${id}`,
        Status: initial.clusterInitialStatus ?? "creating",
        _statusQueue: [...(initial.clusterStatusQueue ?? ["available"])],
        DeletionProtection: false,
        HttpEndpointEnabled: false,
        DBClusterMembers: [],
        TagList: parseTagArgs(args),
      };
      clusters.set(id, c);
      return { DBCluster: c };
    }
    if (service === "rds" && op === "enable-http-endpoint") {
      const arn = flagValue(args, "--resource-arn");
      const c = Array.from(clusters.values()).find((x) => x.DBClusterArn === arn);
      if (!c) throw awsError(service, op, "DBClusterNotFoundFault", `Cluster ${arn} not found`);
      c.HttpEndpointEnabled = true;
      return { ResourceArn: arn, HttpEndpointEnabled: true };
    }
    if (service === "rds" && op === "modify-db-cluster") {
      const id = flagValue(args, "--db-cluster-identifier");
      const c = clusters.get(id);
      if (!c) throw awsError(service, op, "DBClusterNotFoundFault", `Cluster ${id} not found`);
      if (args.includes("--no-deletion-protection")) c.DeletionProtection = false;
      return { DBCluster: c };
    }
    if (service === "rds" && op === "delete-db-cluster") {
      const id = flagValue(args, "--db-cluster-identifier");
      const c = clusters.get(id);
      if (!c) throw awsError(service, op, "DBClusterNotFoundFault", `Cluster ${id} not found`);
      if (c.Status === "creating") {
        throw awsError(service, op, "InvalidDBClusterStateFault", "Cluster is still creating");
      }
      if (c.DeletionProtection) {
        throw awsError(service, op, "InvalidParameterCombination", "Deletion protection is enabled");
      }
      clusters.delete(id);
      return { DBCluster: { ...c, Status: "deleting" } };
    }
    if (service === "rds" && op === "create-db-instance") {
      const id = flagValue(args, "--db-instance-identifier");
      const clusterId = flagValue(args, "--db-cluster-identifier");
      if (instances.has(id)) {
        throw awsError(service, op, "DBInstanceAlreadyExistsFault", `Instance ${id} already exists`);
      }
      const inst = {
        DBInstanceIdentifier: id,
        DBClusterIdentifier: clusterId,
        DBInstanceStatus: "creating",
        _statusQueue: [...(initial.instanceStatusQueue ?? ["available"])],
        TagList: parseTagArgs(args),
      };
      instances.set(id, inst);
      const c = clusters.get(clusterId);
      if (c) c.DBClusterMembers.push({ DBInstanceIdentifier: id });
      return { DBInstance: inst };
    }
    if (service === "rds" && op === "describe-db-instances") {
      const id = flagValue(args, "--db-instance-identifier");
      if (id) {
        const inst = instances.get(id);
        if (!inst) throw awsError(service, op, "DBInstanceNotFoundFault", `Instance ${id} not found`);
        if (inst._statusQueue?.length) {
          inst.DBInstanceStatus = inst._statusQueue.shift();
        }
        return { DBInstances: [inst] };
      }
      return { DBInstances: Array.from(instances.values()) };
    }
    if (service === "rds" && op === "delete-db-instance") {
      const id = flagValue(args, "--db-instance-identifier");
      const inst = instances.get(id);
      if (!inst) throw awsError(service, op, "DBInstanceNotFoundFault", `Instance ${id} not found`);
      if (inst.DBInstanceStatus === "creating") {
        throw awsError(service, op, "InvalidDBInstanceStateFault", "Instance is still creating");
      }
      instances.delete(id);
      const c = clusters.get(inst.DBClusterIdentifier);
      if (c) {
        c.DBClusterMembers = c.DBClusterMembers.filter((m) => m.DBInstanceIdentifier !== id);
      }
      return { DBInstance: { ...inst, DBInstanceStatus: "deleting" } };
    }
    if (service === "rds-data" && op === "execute-statement") {
      return { records: [[{ longValue: initial.reviewRunsCount ?? 42 }]] };
    }
    if (service === "dynamodb" && op === "describe-backup") {
      const arn = flagValue(args, "--backup-arn");
      if (!backups[arn]) throw awsError(service, op, "BackupNotFoundException", `Backup ${arn} not found`);
      return { BackupDescription: { BackupDetails: backups[arn] } };
    }
    if (service === "dynamodb" && op === "restore-table-from-backup") {
      const name = flagValue(args, "--target-table-name");
      const backupArn = flagValue(args, "--backup-arn");
      if (tables.has(name)) {
        throw awsError(service, op, "TableAlreadyExistsException", `Table ${name} already exists`);
      }
      const table = {
        TableName: name,
        TableArn: `arn:aws:dynamodb:${region}:${account}:table/${name}`,
        TableId: `tid-${name}`,
        TableStatus: "CREATING",
        _statusQueue: ["ACTIVE"],
        ItemCount: 77,
        RestoreSummary: { SourceBackupArn: backupArn },
        Tags: [],
      };
      tables.set(name, table);
      return { TableDescription: table };
    }
    if (service === "dynamodb" && op === "list-tables") {
      return { TableNames: Array.from(tables.keys()) };
    }
    if (service === "dynamodb" && op === "describe-table") {
      const name = flagValue(args, "--table-name");
      const table = tables.get(name);
      if (!table) throw awsError(service, op, "ResourceNotFoundException", `Table ${name} not found`);
      if (table._statusQueue?.length) {
        table.TableStatus = table._statusQueue.shift();
      }
      return { Table: table };
    }
    if (service === "dynamodb" && op === "scan") {
      const name = flagValue(args, "--table-name");
      if (!tables.has(name)) throw awsError(service, op, "ResourceNotFoundException", `Table ${name} not found`);
      return { Count: 1, ScannedCount: 1 };
    }
    if (service === "dynamodb" && op === "tag-resource") {
      const arn = flagValue(args, "--resource-arn");
      const table = Array.from(tables.values()).find((t) => t.TableArn === arn);
      if (table) table.Tags.push(...parseTagArgs(args));
      return {};
    }
    if (service === "dynamodb" && op === "list-tags-of-resource") {
      const arn = flagValue(args, "--resource-arn");
      const table = Array.from(tables.values()).find((t) => t.TableArn === arn);
      return { Tags: table?.Tags ?? [] };
    }
    if (service === "dynamodb" && op === "update-table") {
      const name = flagValue(args, "--table-name");
      const table = tables.get(name);
      if (!table) throw awsError(service, op, "ResourceNotFoundException", `Table ${name} not found`);
      if (args.includes("--no-deletion-protection-enabled")) {
        table.DeletionProtectionEnabled = false;
      }
      return { TableDescription: table };
    }
    if (service === "dynamodb" && op === "delete-table") {
      const name = flagValue(args, "--table-name");
      const table = tables.get(name);
      if (!table) throw awsError(service, op, "ResourceNotFoundException", `Table ${name} not found`);
      if (table.TableStatus === "CREATING") {
        throw awsError(service, op, "ResourceInUseException", "Table is still creating");
      }
      if (table.DeletionProtectionEnabled) {
        throw awsError(service, op, "ValidationException", "Deletion protection is enabled");
      }
      tables.delete(name);
      return { TableDescription: { ...table, TableStatus: "DELETING" } };
    }

    throw new Error(`Unhandled fake AWS call: ${args.join(" ")}`);
  };

  return { aws, calls, clusters, instances, tables };
}

test("parseCliArgs validates required flags, modes, and RDS-safe --drill-id rules", () => {
  assert.throws(() => parseCliArgs(["--latest-snapshot"]), /--region is required/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1"]), /Specify --snapshot-id/);
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--plan", "--execute", "--latest-snapshot"]),
    /not both/,
  );
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--cleanup", "--latest-snapshot"]),
    /cannot be combined/,
  );
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--latest-snapshot", "--drill-id", "BAD_ID"]),
    /--drill-id must be/,
  );
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--latest-snapshot", "--drill-id", "trailing-"]),
    /--drill-id must be/,
  );
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--latest-snapshot", "--drill-id", "double--dash"]),
    /--drill-id must be/,
  );

  const parsed = parseCliArgs([
    "--execute",
    "--region",
    "us-east-1",
    "--account",
    "333344445555",
    "--latest-snapshot",
    "--drill-id",
    "20261202-test",
  ]);
  assert.equal(parsed.action, "drill");
  assert.equal(parsed.mode, "execute");
  assert.equal(parsed.drillId, "20261202-test");
});

test("--plan resolves latest snapshot and network defaults without mutating AWS", async () => {
  const fake = makeFakeAws();
  const plan = await runRestoreDrill(
    parseCliArgs(["--plan", "--region", "us-east-1", "--latest-snapshot", "--drill-id", "plan0"]),
    { aws: fake.aws, log: () => {} },
  );

  assert.equal(plan.source.snapshotId, "rds:live-2026-12-02");
  assert.equal(plan.network.dbSubnetGroup, "mar-subnet-group");
  assert.deepEqual(plan.network.vpcSecurityGroupIds, ["sg-0123456789abcdef0"]);
  assert.equal(plan.resources.clusterId, "mar-restore-drill-plan0");
  assert.equal(plan.resources.writerId, "mar-restore-drill-plan0-writer");
  assert.equal(plan.teardownGuaranteed, true);
  assert.equal(
    fake.calls.some((c) => c[1].startsWith("restore-") || c[1].startsWith("create-") || c[1].startsWith("delete-")),
    false,
  );
});

test("--plan resolves explicit automated snapshots and shared snapshot ARNs without mutating AWS", async () => {
  const fake = makeFakeAws();
  const plan = await runRestoreDrill(
    parseCliArgs([
      "--plan",
      "--region",
      "us-east-1",
      "--snapshot-id",
      "rds:live-2026-12-02",
      "--drill-id",
      "plan1",
    ]),
    { aws: fake.aws, log: () => {} },
  );

  assert.equal(plan.source.snapshotId, "rds:live-2026-12-02");
  assert.equal(
    plan.source.restoreSnapshotRef,
    "arn:aws:rds:us-east-1:333344445555:cluster-snapshot:rds:live-2026-12-02",
  );
  assert.equal(plan.teardownGuaranteed, true);
  assert.equal(
    fake.calls.some((c) => c[1].startsWith("restore-") || c[1].startsWith("create-") || c[1].startsWith("delete-")),
    false,
  );
});

test("--execute enables Data API separately, retries DatabaseResumingException, verifies DynamoDB data plane, and tears down", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "drill.json");
    const backupArn = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/0123456789";
    let dataApiAttempts = 0;
    const fake = makeFakeAws({
      reviewRunsCount: 199,
      onCall: (args) => {
        if (args[0] === "rds-data" && args[1] === "execute-statement") {
          dataApiAttempts++;
          if (dataApiAttempts === 1) {
            throw awsError("rds-data", "execute-statement", "DatabaseResumingException", "Cluster is resuming");
          }
        }
      },
    });

    const result = await runRestoreDrill(
      parseCliArgs([
        "--execute",
        "--region",
        "us-east-1",
        "--latest-snapshot",
        "--dynamodb-backup-arn",
        backupArn,
        "--drill-id",
        "ok1",
        "--state-file",
        stateFile,
      ]),
      {
        aws: fake.aws,
        sleep: async () => {},
        log: () => {},
        registerSignals: () => () => {},
        waitIntervalMs: 0,
      },
    );

    assert.equal(result.status, "passed");
    assert.equal(result.verification.aurora.reviewRunsCount, 199);
    assert.equal(dataApiAttempts, 2);
    assert.equal(result.verification.dynamodb.dataPlaneReadVerified, true);
    assert.equal(result.verification.dynamodb.estimatedItemCount, 77);

    const restoreCall = fake.calls.find((c) => c[1] === "restore-db-cluster-from-snapshot");
    assert.equal(restoreCall.includes("--enable-http-endpoint"), false);
    assert.ok(restoreCall.includes("MinCapacity=0,MaxCapacity=1,SecondsUntilAutoPause=300"));
    assert.ok(restoreCall.includes("--no-deletion-protection"));
    assert.ok(restoreCall.includes("Key=mar:restore-drill,Value=true"));
    // Preserves full snapshot ARN when restoring.
    assert.ok(
      restoreCall.includes(
        "arn:aws:rds:us-east-1:333344445555:cluster-snapshot:rds:live-2026-12-02",
      ),
    );

    const enableEndpointCall = fake.calls.find((c) => c[1] === "enable-http-endpoint");
    assert.ok(enableEndpointCall);

    const scanCall = fake.calls.find((c) => c[0] === "dynamodb" && c[1] === "scan");
    assert.ok(scanCall);
    assert.ok(scanCall.includes("--no-paginate"));

    assert.equal(fake.clusters.has("mar-restore-drill-ok1"), false);
    assert.equal(fake.instances.has("mar-restore-drill-ok1-writer"), false);
    assert.equal(fake.tables.has("mar-restore-drill-ok1-auth"), false);
    assert.equal(fake.clusters.has("multiagentreviewer-history-live"), true);

    const saved = JSON.parse(readFileSync(stateFile, "utf8"));
    assert.equal(saved.status, "passed");
    assert.equal(saved.teardown.length, 3);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("verification failure still tears down all restored drill resources", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "fail.json");
    const backupArn = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/0123456789";
    const fake = makeFakeAws({
      onCall: (args) => {
        if (args[0] === "rds-data" && args[1] === "execute-statement") {
          throw awsError("rds-data", "execute-statement", "BadRequestException", "relation review_runs does not exist");
        }
      },
    });

    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs([
            "--execute",
            "--region",
            "us-east-1",
            "--latest-snapshot",
            "--dynamodb-backup-arn",
            backupArn,
            "--drill-id",
            "verifyfail",
            "--state-file",
            stateFile,
          ]),
          {
            aws: fake.aws,
            sleep: async () => {},
            log: () => {},
            registerSignals: () => () => {},
            waitIntervalMs: 0,
          },
        ),
      /review_runs does not exist/,
    );

    assert.equal(fake.clusters.has("mar-restore-drill-verifyfail"), false);
    assert.equal(fake.instances.has("mar-restore-drill-verifyfail-writer"), false);
    assert.equal(fake.tables.has("mar-restore-drill-verifyfail-auth"), false);
    const saved = JSON.parse(readFileSync(stateFile, "utf8"));
    assert.equal(saved.status, "failed");
    assert.ok(saved.teardown.every((r) => r.status === "deleted" || r.status === "absent"));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("--execute refuses to touch a pre-existing untagged resource matching --drill-id", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "collision.json");
    const fake = makeFakeAws({
      extraClusters: [
        {
          DBClusterIdentifier: "mar-restore-drill-existing",
          Status: "available",
          DeletionProtection: false,
          DBClusterMembers: [],
          TagList: [],
        },
      ],
    });

    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs([
            "--execute",
            "--region",
            "us-east-1",
            "--latest-snapshot",
            "--drill-id",
            "existing",
            "--state-file",
            stateFile,
          ]),
          { aws: fake.aws, sleep: async () => {}, log: () => {}, registerSignals: () => () => {} },
        ),
      /already exists/,
    );

    assert.equal(fake.clusters.has("mar-restore-drill-existing"), true);
    assert.equal(fake.calls.some((c) => c[1] === "delete-db-cluster"), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("terminal restore cluster state fails fast and tears down the drill cluster", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "terminal.json");
    const fake = makeFakeAws({
      clusterInitialStatus: "creating",
      clusterStatusQueue: ["inaccessible-encryption-credentials"],
    });

    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs([
            "--execute",
            "--region",
            "us-east-1",
            "--latest-snapshot",
            "--drill-id",
            "badkms",
            "--state-file",
            stateFile,
          ]),
          {
            aws: fake.aws,
            sleep: async () => {},
            log: () => {},
            registerSignals: () => () => {},
            waitIntervalMs: 0,
          },
        ),
      /terminal status: inaccessible-encryption-credentials/,
    );

    assert.equal(fake.clusters.has("mar-restore-drill-badkms"), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("SIGINT during cluster creation aborts wait and tears down, while SIGINT during teardown preserves passed status", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    // Case 1: SIGINT while restoring
    const stateFile1 = join(dir, "sigint.json");
    let signalHandler = null;
    const fake1 = makeFakeAws({
      clusterInitialStatus: "creating",
      clusterStatusQueue: ["creating", "creating", "available"],
    });
    let sleepCalls = 0;
    const err = await runRestoreDrill(
      parseCliArgs([
        "--execute",
        "--region",
        "us-east-1",
        "--latest-snapshot",
        "--drill-id",
        "sig1",
        "--state-file",
        stateFile1,
      ]),
      {
        aws: fake1.aws,
        log: () => {},
        waitIntervalMs: 0,
        registerSignals: (fn) => {
          signalHandler = fn;
          return () => {};
        },
        sleep: async (_ms, signal) => {
          sleepCalls++;
          if (sleepCalls === 1 && signal) {
            signalHandler("SIGINT");
            const abortErr = new Error("Interrupted: SIGINT");
            abortErr.name = "AbortError";
            throw abortErr;
          }
        },
      },
    ).catch((e) => e);

    assert.equal(err.exitCode, 130);
    assert.equal(fake1.clusters.has("mar-restore-drill-sig1"), false);
    assert.equal(JSON.parse(readFileSync(stateFile1, "utf8")).status, "interrupted");

    // Case 2: SIGINT arriving after verification during teardown still reports passed.
    const stateFile2 = join(dir, "sigint-teardown.json");
    let teardownSigHandler = null;
    let signaledDuringTeardown = false;
    const fake2 = makeFakeAws({
      onCall: (args) => {
        if (args[1] === "delete-db-cluster" && !signaledDuringTeardown) {
          signaledDuringTeardown = true;
          teardownSigHandler("SIGINT");
        }
      },
    });
    const res2 = await runRestoreDrill(
      parseCliArgs([
        "--execute",
        "--region",
        "us-east-1",
        "--latest-snapshot",
        "--drill-id",
        "sig2",
        "--state-file",
        stateFile2,
      ]),
      {
        aws: fake2.aws,
        sleep: async () => {},
        log: () => {},
        waitIntervalMs: 0,
        registerSignals: (fn) => {
          teardownSigHandler = fn;
          return () => {};
        },
      },
    );
    assert.equal(res2.status, "passed");
    assert.equal(res2.interruptedDuringTeardown, "SIGINT");
    assert.equal(fake2.clusters.has("mar-restore-drill-sig2"), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("teardown failure fails loudly and prints the exact --cleanup recovery command", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "td-fail.json");
    const fake = makeFakeAws({
      onCall: (args) => {
        if (args[0] === "rds" && args[1] === "delete-db-cluster") {
          throw awsError("rds", "delete-db-cluster", "AccessDenied", "session expired");
        }
      },
    });

    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs([
            "--execute",
            "--region",
            "us-east-1",
            "--profile",
            "multi-agent-reviewer-dev-sso",
            "--latest-snapshot",
            "--drill-id",
            "tdfail",
            "--state-file",
            stateFile,
          ]),
          {
            aws: fake.aws,
            sleep: async () => {},
            log: () => {},
            registerSignals: () => () => {},
            waitIntervalMs: 0,
          },
        ),
      /--cleanup --execute --region us-east-1 --profile multi-agent-reviewer-dev-sso --drill-id tdfail/,
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("--cleanup uses exact drill-ID matching, honors receipt scope, re-describes after disabling deletion protection, and recovers untagged DynamoDB restores via receipts", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const backupArn = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/0123456789";
    const stateFile = join(dir, "alpha.json");
    writeFileSync(
      stateFile,
      JSON.stringify({
        account: "333344445555",
        region: "us-east-1",
        status: "running",
        pid: 999999,
        dynamodbRestoreInitiated: true,
        drillId: "alpha",
        source: { dynamodbBackupArn: backupArn },
        resources: {
          clusterId: "mar-restore-drill-alpha",
          writerId: "mar-restore-drill-alpha-writer",
          tableName: "mar-restore-drill-alpha-auth",
          tableId: "tid-alpha",
        },
      }),
    );

    const fake = makeFakeAws({
      extraClusters: [
        {
          DBClusterIdentifier: "mar-restore-drill-alpha",
          Status: "available",
          DeletionProtection: true,
          DBClusterMembers: [{ DBInstanceIdentifier: "mar-restore-drill-alpha-writer" }],
          TagList: [
            { Key: "mar:managed-by", Value: "mar" },
            { Key: "mar:restore-drill", Value: "true" },
            { Key: "mar:drill-id", Value: "alpha" },
          ],
        },
        {
          // Prefix-similar other drill MUST NOT be touched when cleaning up drill "alpha"!
          DBClusterIdentifier: "mar-restore-drill-alpha-beta",
          Status: "available",
          DeletionProtection: false,
          DBClusterMembers: [],
          TagList: [
            { Key: "mar:managed-by", Value: "mar" },
            { Key: "mar:restore-drill", Value: "true" },
            { Key: "mar:drill-id", Value: "alpha-beta" },
          ],
        },
        {
          // CloudFormation-owned cluster in an unenumerated stack MUST be skipped and never in targets!
          DBClusterIdentifier: "mar-restore-drill-cfn",
          Status: "available",
          DeletionProtection: false,
          DBClusterMembers: [],
          TagList: [{ Key: "aws:cloudformation:stack-name", Value: "OtherStack" }],
        },
      ],
      extraInstances: [
        {
          DBInstanceIdentifier: "mar-restore-drill-alpha-writer",
          DBClusterIdentifier: "mar-restore-drill-alpha",
          DBInstanceStatus: "available",
          TagList: [
            { Key: "mar:restore-drill", Value: "true" },
            { Key: "mar:drill-id", Value: "alpha" },
          ],
        },
      ],
      extraTables: [
        {
          // Untagged DynamoDB table left after SIGKILL before tagging: recovered via receipt TableId!
          TableName: "mar-restore-drill-alpha-auth",
          TableArn: "arn:aws:dynamodb:us-east-1:333344445555:table/mar-restore-drill-alpha-auth",
          TableId: "tid-alpha",
          TableStatus: "ACTIVE",
          DeletionProtectionEnabled: true,
          RestoreSummary: { SourceBackupArn: backupArn },
          Tags: [],
        },
      ],
    });

    // Bare --cleanup --plan discovers receipt in stateDir and scopes cleanly when --drill-id alpha is passed.
    const plan = await runRestoreDrill(
      parseCliArgs(["--cleanup", "--plan", "--region", "us-east-1", "--drill-id", "alpha"]),
      { aws: fake.aws, log: () => {}, stateDir: dir },
    );
    assert.deepEqual(plan.targets.clusters, ["mar-restore-drill-alpha"]);
    assert.deepEqual(plan.targets.instances, ["mar-restore-drill-alpha-writer"]);
    assert.deepEqual(plan.targets.tables, ["mar-restore-drill-alpha-auth"]);
    assert.equal(plan.targets.clusters.includes("mar-restore-drill-cfn"), false);

    // Passing --state-file without --drill-id also defaults scope to stateDoc.drillId ("alpha")!
    const executed = await runRestoreDrill(
      parseCliArgs(["--cleanup", "--execute", "--region", "us-east-1", "--state-file", stateFile]),
      { aws: fake.aws, sleep: async () => {}, log: () => {}, waitIntervalMs: 0 },
    );
    assert.equal(executed.status, "cleaned");
    assert.equal(executed.drillIdFilter, "alpha");
    assert.equal(fake.clusters.has("mar-restore-drill-alpha"), false);
    assert.equal(fake.instances.has("mar-restore-drill-alpha-writer"), false);
    assert.equal(fake.tables.has("mar-restore-drill-alpha-auth"), false);
    // Sibling active drill "alpha-beta", CFN cluster, and live stack MUST remain untouched!
    assert.equal(fake.clusters.has("mar-restore-drill-alpha-beta"), true);
    assert.equal(fake.clusters.has("mar-restore-drill-cfn"), true);
    assert.equal(fake.clusters.has("multiagentreviewer-history-live"), true);

    // Verify modify-db-cluster was followed by a fresh describe-db-clusters before delete-db-cluster.
    const modIdx = fake.calls.findIndex((c) => c[1] === "modify-db-cluster");
    const delClusterIdx = fake.calls.findIndex((c) => c[1] === "delete-db-cluster");
    assert.ok(modIdx >= 0 && delClusterIdx > modIdx + 1);
    assert.equal(fake.calls[modIdx + 1][1], "describe-db-clusters");

    // Verify update-table was followed by a fresh describe-table before delete-table.
    const updIdx = fake.calls.findIndex((c) => c[1] === "update-table");
    const delTableIdx = fake.calls.findIndex((c) => c[1] === "delete-table");
    assert.ok(updIdx >= 0 && delTableIdx > updIdx + 1);
    assert.equal(fake.calls[updIdx + 1][1], "describe-table");

    assert.equal(JSON.parse(readFileSync(stateFile, "utf8")).status, "cleaned_up");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("--cleanup rejects state files from a different AWS account or conflicting --drill-id", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const otherAcctFile = join(dir, "other-acct.json");
    writeFileSync(
      otherAcctFile,
      JSON.stringify({ account: "111122223333", region: "us-east-1", drillId: "d1", resources: {} }),
    );
    const fake = makeFakeAws({ account: "333344445555" });
    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs(["--cleanup", "--plan", "--region", "us-east-1", "--state-file", otherAcctFile]),
          { aws: fake.aws, log: () => {} },
        ),
      /belongs to AWS account 111122223333/,
    );

    const sameAcctFile = join(dir, "d1.json");
    writeFileSync(
      sameAcctFile,
      JSON.stringify({ account: "333344445555", region: "us-east-1", drillId: "d1", resources: {} }),
    );
    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs([
            "--cleanup",
            "--plan",
            "--region",
            "us-east-1",
            "--drill-id",
            "d2",
            "--state-file",
            sameAcctFile,
          ]),
          { aws: fake.aws, log: () => {} },
        ),
      /belongs to drill "d1", not --drill-id "d2"/,
    );

    const incompleteFile = join(dir, "empty.json");
    writeFileSync(incompleteFile, "{}");
    await assert.rejects(
      () =>
        runRestoreDrill(
          parseCliArgs(["--cleanup", "--plan", "--region", "us-east-1", "--state-file", incompleteFile]),
          { aws: fake.aws, log: () => {} },
        ),
      /missing required identity fields/,
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("teardown retries signal-interrupted AWS calls (both error.signal and exit status 130) including initial describe", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const stateFile = join(dir, "sig-retry.json");
    let describeCount = 0;
    let deleteCount = 0;
    const fake = makeFakeAws({
      onCall: (args) => {
        if (args[0] === "rds" && args[1] === "describe-db-clusters" && args.includes("mar-restore-drill-sr1")) {
          describeCount++;
          // Simulate Ctrl-C killing initial teardown describe with exit status 130 after restore/verification.
          if (describeCount === 3) {
            const err = new Error("AWS rds describe-db-clusters failed: interrupted");
            err.status = 130;
            throw err;
          }
        }
        if (args[0] === "rds" && args[1] === "delete-db-cluster") {
          deleteCount++;
          if (deleteCount <= 2) {
            const err = new Error("AWS rds delete-db-cluster failed: SIGINT");
            err.signal = "SIGINT";
            if (deleteCount === 2) err.awsCode = "InvalidDBClusterStateFault";
            throw err;
          }
        }
      },
    });

    const result = await runRestoreDrill(
      parseCliArgs([
        "--execute",
        "--region",
        "us-east-1",
        "--latest-snapshot",
        "--no-query",
        "--drill-id",
        "sr1",
        "--state-file",
        stateFile,
      ]),
      {
        aws: fake.aws,
        sleep: async () => {},
        log: () => {},
        registerSignals: () => () => {},
        waitIntervalMs: 0,
        maxTeardownWaitAttempts: 1,
      },
    );

    assert.equal(result.status, "passed");
    assert.equal(fake.clusters.has("mar-restore-drill-sr1"), false);
    assert.equal(deleteCount, 3);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("--cleanup excludes active running drill resources from AWS tag sweeps and handles CREATING table ResourceInUseException", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const backupArn = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/0123456789";
    // Active drill receipt (alive PID on same host)
    writeFileSync(
      join(dir, "active1.json"),
      JSON.stringify({
        account: "333344445555",
        region: "us-east-1",
        status: "running",
        pid: 4242,
        hostname: "test-host",
        drillId: "active1",
        resources: {
          clusterId: "mar-restore-drill-active1",
          writerId: "mar-restore-drill-active1-writer",
        },
      }),
    );
    // Dead drill receipt whose DynamoDB table is still CREATING
    writeFileSync(
      join(dir, "dead1.json"),
      JSON.stringify({
        account: "333344445555",
        region: "us-east-1",
        status: "running",
        pid: 9999,
        hostname: "test-host",
        dynamodbRestoreInitiated: true,
        drillId: "dead1",
        source: { dynamodbBackupArn: backupArn },
        resources: { tableName: "mar-restore-drill-dead1-auth" },
      }),
    );

    const fake = makeFakeAws({
      extraClusters: [
        {
          DBClusterIdentifier: "mar-restore-drill-active1",
          Status: "available",
          DeletionProtection: false,
          DBClusterMembers: [],
          TagList: [
            { Key: "mar:restore-drill", Value: "true" },
            { Key: "mar:drill-id", Value: "active1" },
          ],
        },
      ],
      extraTables: [
        {
          TableName: "mar-restore-drill-dead1-auth",
          TableArn: "arn:aws:dynamodb:us-east-1:333344445555:table/mar-restore-drill-dead1-auth",
          TableStatus: "CREATING",
          _statusQueue: ["CREATING", "ACTIVE"],
          RestoreSummary: { SourceBackupArn: backupArn },
          Tags: [],
        },
      ],
      onCall: (args, state) => {
        if (args[0] === "dynamodb" && args[1] === "list-tags-of-resource") {
          const tbl = state.tables.get("mar-restore-drill-dead1-auth");
          if (tbl && tbl.TableStatus === "CREATING") {
            throw awsError("dynamodb", "list-tags-of-resource", "ResourceInUseException", "Table is creating");
          }
        }
      },
    });

    const executed = await runRestoreDrill(
      parseCliArgs(["--cleanup", "--execute", "--region", "us-east-1"]),
      {
        aws: fake.aws,
        sleep: async () => {},
        log: () => {},
        waitIntervalMs: 0,
        stateDir: dir,
        currentHostname: "test-host",
        checkPidAlive: (pid) => pid === 4242,
      },
    );

    assert.equal(executed.status, "cleaned");
    assert.equal(fake.clusters.has("mar-restore-drill-active1"), true, "active drill cluster must be preserved");
    assert.ok(executed.skipped.some((s) => s.resource === "mar-restore-drill-active1" && s.reason === "active-drill"));
    assert.equal(fake.tables.has("mar-restore-drill-dead1-auth"), false, "dead drill CREATING table must be recovered");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("--cleanup handles conflicting receipts: ignores absent tables, fails on live untagged conflicts, and deletes validly tagged tables", async () => {
  const dir = mkdtempSync(join(tmpdir(), "mar-restore-drill-"));
  try {
    const b1 = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/1111";
    const b2 = "arn:aws:dynamodb:us-east-1:333344445555:table/ManagementAuth/backup/2222";
    writeFileSync(
      join(dir, "r1.json"),
      JSON.stringify({
        account: "333344445555",
        region: "us-east-1",
        status: "failed",
        drillId: "dup",
        dynamodbRestoreInitiated: true,
        source: { dynamodbBackupArn: b1 },
        resources: { tableName: "mar-restore-drill-dup-auth" },
      }),
    );
    writeFileSync(
      join(dir, "r2.json"),
      JSON.stringify({
        account: "333344445555",
        region: "us-east-1",
        status: "failed",
        drillId: "dup",
        dynamodbRestoreInitiated: true,
        source: { dynamodbBackupArn: b2 },
        resources: { tableName: "mar-restore-drill-dup-auth" },
      }),
    );

    // 1. Live untagged table with conflicting receipts -> fails as unresolved and preserves table.
    const fakeConflict = makeFakeAws({
      extraTables: [
        {
          TableName: "mar-restore-drill-dup-auth",
          TableArn: "arn:aws:dynamodb:us-east-1:333344445555:table/mar-restore-drill-dup-auth",
          TableStatus: "ACTIVE",
          RestoreSummary: { SourceBackupArn: b1 },
          Tags: [],
        },
      ],
    });
    await assert.rejects(
      () =>
        runRestoreDrill(parseCliArgs(["--cleanup", "--execute", "--region", "us-east-1"]), {
          aws: fakeConflict.aws,
          sleep: async () => {},
          log: () => {},
          waitIntervalMs: 0,
          stateDir: dir,
        }),
      /conflicting-receipts/,
    );
    assert.equal(fakeConflict.tables.has("mar-restore-drill-dup-auth"), true);

    // 2. Same receipts when table is already absent -> cleans up cleanly without stuck unresolved error.
    const fakeAbsent = makeFakeAws();
    const resAbsent = await runRestoreDrill(
      parseCliArgs(["--cleanup", "--execute", "--region", "us-east-1"]),
      {
        aws: fakeAbsent.aws,
        sleep: async () => {},
        log: () => {},
        waitIntervalMs: 0,
        stateDir: dir,
      },
    );
    assert.equal(resAbsent.status, "cleaned");
    assert.deepEqual(resAbsent.unresolved, []);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("awsbackup snapshot lookup works without breaking shared snapshot resolution", async () => {
  const fake = makeFakeAws({
    snapshots: [
      {
        DBClusterSnapshotIdentifier: "awsbackup:job-1234",
        DBClusterSnapshotArn: "arn:aws:rds:us-east-1:333344445555:cluster-snapshot:awsbackup:job-1234",
        SnapshotType: "awsbackup",
        Engine: "aurora-postgresql",
        EngineVersion: "16.13",
        Status: "available",
        SnapshotCreateTime: "2026-12-02T00:00:00Z",
      },
    ],
    onCall: (args) => {
      // Simulate default lookup not returning awsbackup unless --snapshot-type awsbackup is passed.
      if (args[1] === "describe-db-cluster-snapshots" && !args.includes("--snapshot-type")) {
        throw awsError("rds", "describe-db-cluster-snapshots", "DBClusterSnapshotNotFoundFault", "not found");
      }
    },
  });

  const plan = await runRestoreDrill(
    parseCliArgs(["--plan", "--region", "us-east-1", "--snapshot-id", "awsbackup:job-1234", "--drill-id", "bkp1"]),
    { aws: fake.aws, log: () => {} },
  );
  assert.equal(plan.source.snapshotId, "awsbackup:job-1234");
});
