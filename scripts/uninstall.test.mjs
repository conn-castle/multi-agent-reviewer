import test from "node:test";
import assert from "node:assert/strict";
import { parseCliArgs, uninstall } from "./uninstall.mjs";

function makeError(message, awsCode) {
  return Object.assign(new Error(message), { awsCode, stderr: message });
}

function baseHarness({ ssm = [], lockedBucket = false, setupOnly = false } = {}) {
  const calls = [];
  const deletedStacks = new Set();
  const stackResources = {
    MultiAgentReviewerSetup: [
      { LogicalResourceId: "InstallerCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-setup-cache" },
      { LogicalResourceId: "InstallerRole", ResourceType: "AWS::IAM::Role", PhysicalResourceId: "MultiAgentReviewerInstallation" },
      { LogicalResourceId: "ControlRole", ResourceType: "AWS::IAM::Role", PhysicalResourceId: "MultiAgentReviewerInstallerControl" },
      { LogicalResourceId: "StatusRole", ResourceType: "AWS::IAM::Role", PhysicalResourceId: "MultiAgentReviewerSetup-StatusRole-111" },
      { LogicalResourceId: "StatusReporter", ResourceType: "AWS::Lambda::Function", PhysicalResourceId: "MultiAgentReviewerSetup-StatusReporter-111" },
      { LogicalResourceId: "InstallWorkflow", ResourceType: "AWS::StepFunctions::StateMachine", PhysicalResourceId: "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerInstaller" },
    ],
    MultiAgentReviewer: [
      { LogicalResourceId: "History", ResourceType: "AWS::RDS::DBCluster", PhysicalResourceId: "mar-history-cluster" },
      { LogicalResourceId: "Vpc", ResourceType: "AWS::EC2::VPC", PhysicalResourceId: "vpc-123" },
      { LogicalResourceId: "AuthFs", ResourceType: "AWS::EFS::FileSystem", PhysicalResourceId: "fs-123" },
      { LogicalResourceId: "AuthFsBackupVault", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: "mar-auth-vault" },
      { LogicalResourceId: "HistorySecret", ResourceType: "AWS::SecretsManager::Secret", PhysicalResourceId: "arn:aws:secretsmanager:us-east-1:111122223333:secret:history" },
      { LogicalResourceId: "ReviewStatusQueue", ResourceType: "AWS::SQS::Queue", PhysicalResourceId: "https://sqs.us-east-1.amazonaws.com/111122223333/status.fifo" },
      { LogicalResourceId: "ManagementAuth", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewer-ManagementAuth" },
      { LogicalResourceId: "ReviewMachine", ResourceType: "AWS::StepFunctions::StateMachine", PhysicalResourceId: "arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine" },
      { LogicalResourceId: "Cluster", ResourceType: "AWS::ECS::Cluster", PhysicalResourceId: "arn:aws:ecs:us-east-1:111122223333:cluster/mar" },
      { LogicalResourceId: "WebhookLogs", ResourceType: "AWS::Logs::LogGroup", PhysicalResourceId: "/aws/lambda/webhook" },
    ],
    MultiAgentReviewerLifecycle: [
      { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle" },
      { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache" },
      { LogicalResourceId: "PreUpdateVault", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: "mar-preupdate-vault" },
      { LogicalResourceId: "RecoveryKey", ResourceType: "AWS::KMS::Key", PhysicalResourceId: "key-123" },
      { LogicalResourceId: "PhaseWorker", ResourceType: "AWS::Lambda::Function", PhysicalResourceId: "MultiAgentReviewerLifecycle-PhaseWorker" },
      { LogicalResourceId: "ApplyBuildLogs", ResourceType: "AWS::Logs::LogGroup", PhysicalResourceId: "MultiAgentReviewerLifecycle-ApplyBuildLogs" },
    ],
    MarAssets: [
      { LogicalResourceId: "Artifacts", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-artifacts-bucket" },
      { LogicalResourceId: "ReviewFilesBackupVault", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: "mar-assets-vault" },
      { LogicalResourceId: "Images", ResourceType: "AWS::ECR::Repository", PhysicalResourceId: "mar-images" },
    ],
  };

  let clusterDeleted = false;
  let instanceDeleted = false;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "sts get-caller-identity") return { Account: "111122223333" };
    if (cmd === "cloudformation describe-stacks") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (deletedStacks.has(name)) {
        throw makeError(`Stack with id ${name} does not exist`, "ValidationError");
      }
      return { Stacks: [{ StackName: name, StackStatus: "CREATE_COMPLETE" }] };
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      return { StackResourceSummaries: stackResources[name] ?? [] };
    }
    if (cmd === "cloudformation delete-stack") {
      const name = args[args.indexOf("--stack-name") + 1];
      deletedStacks.add(name);
      return {};
    }
    if (cmd === "ssm get-parameters-by-path") {
      return { Parameters: ssm.map((Name) => ({ Name })) };
    }
    if (cmd === "stepfunctions list-executions") {
      const sm = args[args.indexOf("--state-machine-arn") + 1];
      if (sm.includes("Installer")) {
        return { executions: [{ executionArn: `${sm}:exec-1` }] };
      }
      return { executions: [] };
    }
    if (cmd === "codebuild list-builds-for-project") {
      const project = args[args.indexOf("--project-name") + 1];
      if (project === "MultiAgentReviewerInstaller") return { ids: ["build-1"] };
      return { ids: [] };
    }
    if (cmd === "codebuild batch-get-builds") {
      return { builds: [{ id: "build-1", buildStatus: "IN_PROGRESS" }] };
    }
    if (cmd === "ecs list-tasks") return { taskArns: ["arn:aws:ecs:us-east-1:111122223333:task/mar/1"] };
    if (cmd === "iam get-role") return { Role: { RoleName: args[args.indexOf("--role-name") + 1] } };
    if (cmd === "iam list-role-policies") return { PolicyNames: ["InlinePolicy"] };
    if (cmd === "iam list-attached-role-policies") return { AttachedPolicies: [{ PolicyArn: "arn:aws:iam::aws:policy/AWSLambdaBasicExecutionRole" }] };
    if (cmd === "events describe-rule") return { Name: args[args.indexOf("--name") + 1] };
    if (cmd === "events list-targets-by-rule") return { Targets: [{ Id: "InstallationStatus" }] };
    if (cmd === "s3api list-object-versions") {
      const bucket = args[args.indexOf("--bucket") + 1];
      if (bucket === "mar-artifacts-bucket") {
        return {
          Versions: [{ Key: "runs/1/result.json", VersionId: "v1" }],
          DeleteMarkers: [{ Key: "snapshots/1/s.tar.gz", VersionId: "dm1" }],
          IsTruncated: false,
        };
      }
      return { Versions: [{ Key: "k", VersionId: "v1" }], DeleteMarkers: [], IsTruncated: false };
    }
    if (cmd === "s3api delete-objects") {
      const bucket = args[args.indexOf("--bucket") + 1];
      if (bucket === "mar-artifacts-bucket" && lockedBucket) {
        return { Errors: [{ Key: "runs/1/result.json", VersionId: "v1", Code: "AccessDenied" }] };
      }
      return { Deleted: [] };
    }
    if (cmd === "rds describe-db-clusters") {
      if (clusterDeleted) throw makeError("DBCluster not found", "DBClusterNotFoundFault");
      return {
        DBClusters: [{
          DBClusterIdentifier: "mar-history-cluster",
          DeletionProtection: true,
          DBClusterMembers: [{ DBInstanceIdentifier: "mar-history-writer" }],
        }],
      };
    }
    if (cmd === "rds delete-db-instance") {
      instanceDeleted = true;
      return {};
    }
    if (cmd === "rds describe-db-instances") {
      if (instanceDeleted) throw makeError("DBInstance not found", "DBInstanceNotFoundFault");
      return { DBInstances: [{ DBInstanceIdentifier: "mar-history-writer" }] };
    }
    if (cmd === "rds delete-db-cluster") {
      clusterDeleted = true;
      return {};
    }
    if (cmd === "ec2 describe-network-interfaces") return { NetworkInterfaces: [] };
    if (cmd === "efs describe-mount-targets") return { MountTargets: [] };
    if (cmd === "backup describe-backup-vault") return { BackupVaultName: args[args.indexOf("--backup-vault-name") + 1] };
    if (cmd === "backup list-recovery-points-by-backup-vault") {
      return { RecoveryPoints: [{ RecoveryPointArn: "arn:aws:backup:us-east-1:111122223333:recovery-point:1" }] };
    }
    if (setupOnly && (args.includes("MultiAgentReviewer") || args.includes("MarAssets") || args.includes("MultiAgentReviewerLifecycle"))) {
      throw new Error(`setup-only unexpectedly touched ${args.join(" ")}`);
    }
    return {};
  };
  return { aws, calls };
}

test("parseCliArgs defaults to --plan and enforces safety flags", () => {
  assert.deepEqual(parseCliArgs(["--region", "us-east-1"]), {
    mode: "plan",
    cleanupSetupOnly: false,
    region: "us-east-1",
    account: undefined,
    profile: undefined,
    finalSnapshotId: undefined,
    skipFinalSnapshot: false,
  });
  assert.throws(() => parseCliArgs([]), /--region is required/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1", "--plan", "--execute"]), /either --plan or --execute/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1", "--account", "bad"]), /12-digit/);
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--final-snapshot-id", "snap-1", "--skip-final-snapshot"]),
    /either --final-snapshot-id or --skip-final-snapshot/,
  );
});

test("--plan never executes mutating AWS commands", async () => {
  const { aws, calls } = baseHarness({
    ssm: [
      "/multi-agent-reviewer/setup/identity",
      "/multi-agent-reviewer/setup/progress",
      "/multi-agent-reviewer/license/installation",
      "/multi-agent-reviewer/management/config",
    ],
  });
  const logs = [];
  const plan = await uninstall(parseCliArgs(["--region", "us-east-1"]), {
    aws,
    sleep: async () => {},
    log: (m) => logs.push(m),
  });
  assert.equal(plan.mode, "full");
  assert.equal(plan.application.clusters[0], "mar-history-cluster");
  assert.ok(logs[0].includes('"action": "plan"'));
  const mutating = calls.filter(([svc, op]) =>
    /^(delete|put|stop|modify|remove|detach|schedule|create)/.test(op) ||
    (svc === "s3api" && op === "delete-objects"),
  );
  assert.deepEqual(mutating, []);
});

test("--cleanup-setup-only --execute removes setup resources while strictly preserving setup/* and license/* SSM", async () => {
  const ssm = [
    "/multi-agent-reviewer/setup/identity",
    "/multi-agent-reviewer/setup/progress",
    "/multi-agent-reviewer/setup/control",
    "/multi-agent-reviewer/license/installation",
    "/multi-agent-reviewer/license/setup-link/123",
    "/multi-agent-reviewer/management/config",
  ];
  const { aws, calls } = baseHarness({ ssm, setupOnly: true });
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--cleanup-setup-only"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });

  const joined = calls.map((a) => a.join(" "));
  assert.ok(joined.some((c) => c.startsWith("events disable-rule --name MultiAgentReviewerInstallationStatus")));
  assert.ok(joined.some((c) => c.startsWith("lambda put-function-concurrency --function-name MultiAgentReviewerSetup-StatusReporter-111")));
  assert.ok(joined.some((c) => c.startsWith("stepfunctions stop-execution")));
  assert.ok(joined.some((c) => c.startsWith("codebuild stop-build --id build-1")));
  assert.ok(joined.some((c) => c === "cloudformation delete-stack --stack-name MultiAgentReviewerSetup"));
  assert.ok(joined.some((c) => c === "s3api delete-bucket --bucket mar-setup-cache"));
  assert.ok(joined.some((c) => c === "iam delete-role --role-name MultiAgentReviewerInstallation"));
  assert.ok(joined.some((c) => c === "iam delete-role --role-name MultiAgentReviewerInstallerControl"));
  assert.ok(joined.some((c) => c === "iam delete-role --role-name MultiAgentReviewerSetup-StatusRole-111"));
  assert.ok(joined.some((c) => c === "codebuild delete-project --name MultiAgentReviewerInstaller"));
  assert.ok(joined.some((c) => c === "events delete-rule --name MultiAgentReviewerInstallationStatus"));
  assert.ok(joined.some((c) => c.startsWith("lambda delete-function-url-config")));
  assert.ok(joined.some((c) => c.startsWith("lambda delete-function --function-name MultiAgentReviewerSetup-StatusReporter-111")));
  assert.equal(calls.some(([svc, op]) => svc === "ssm" && op.startsWith("delete")), false);
});

test("full --execute requires Aurora snapshot choice when DB cluster exists and deletes in dependency order", async () => {
  const ssm = [
    "/multi-agent-reviewer/setup/identity",
    "/multi-agent-reviewer/license/installation",
    "/multi-agent-reviewer/management/config",
  ];
  const noFlag = baseHarness({ ssm });
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute"]), {
        aws: noFlag.aws,
        sleep: async () => {},
        log: () => {},
      }),
    /specify either --final-snapshot-id .* or --skip-final-snapshot/,
  );

  const { aws, calls } = baseHarness({ ssm });
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });

  const idx = (prefix) => calls.findIndex((a) => a.join(" ").startsWith(prefix));
  const iSetup = idx("cloudformation delete-stack --stack-name MultiAgentReviewerSetup");
  const iNoProtect = idx("rds modify-db-cluster --db-cluster-identifier mar-history-cluster --no-deletion-protection");
  const iDelInst = idx("rds delete-db-instance --db-instance-identifier mar-history-writer");
  const iDelCluster = idx("rds delete-db-cluster --db-cluster-identifier mar-history-cluster --skip-final-snapshot");
  const iApp = idx("cloudformation delete-stack --stack-name MultiAgentReviewer ");
  const iAppExact = calls.findIndex((a) => a.join(" ") === "cloudformation delete-stack --stack-name MultiAgentReviewer");
  const iLifecycle = idx("cloudformation delete-stack --stack-name MultiAgentReviewerLifecycle");
  const iKms = idx("kms schedule-key-deletion --key-id key-123 --pending-window-in-days 7");
  const iAssets = idx("cloudformation delete-stack --stack-name MarAssets");
  const iEcr = idx("ecr delete-repository --repository-name mar-images --force");
  const iSsm = idx("ssm delete-parameters");

  assert.ok(iSetup >= 0);
  assert.ok(iSetup < iNoProtect);
  assert.ok(iNoProtect < iDelInst);
  assert.ok(iDelInst < iDelCluster);
  assert.ok(iDelCluster < (iApp >= 0 ? iApp : iAppExact));
  assert.ok(iAppExact < iLifecycle);
  assert.ok(iLifecycle < iKms);
  assert.ok(iLifecycle < iAssets);
  assert.ok(iAssets < iEcr);
  assert.ok(iAssets < iSsm);

  // Verify S3 versions + delete markers were passed to delete-objects for Artifacts.
  const artifactsDelete = calls.find(
    (a) => a[0] === "s3api" && a[1] === "delete-objects" && a[3] === "mar-artifacts-bucket",
  );
  assert.ok(artifactsDelete);
  const payload = JSON.parse(artifactsDelete[5]);
  assert.deepEqual(payload.Objects, [
    { Key: "runs/1/result.json", VersionId: "v1" },
    { Key: "snapshots/1/s.tar.gz", VersionId: "dm1" },
  ]);
});

test("full --execute fails loudly when COMPLIANCE Object Lock blocks S3 emptying", async () => {
  const { aws } = baseHarness({ lockedBucket: true });
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--final-snapshot-id", "mar-final-1"]), {
        aws,
        sleep: async () => {},
        log: () => {},
      }),
    /COMPLIANCE Object Lock prevents deletion/,
  );
});

test("full --execute skips mutations and polls to completion when Aurora cluster and DB instance are already deleting", async () => {
  const base = baseHarness({ ssm: [] });
  let clusterPolls = 0;
  let instancePolls = 0;
  const calls = [];
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "rds describe-db-clusters") {
      clusterPolls++;
      if (clusterPolls >= 3) {
        throw makeError("DBCluster mar-history-cluster not found", "DBClusterNotFoundFault");
      }
      return {
        DBClusters: [{
          DBClusterIdentifier: "mar-history-cluster",
          Status: "deleting",
          DeletionProtection: true,
          DBClusterMembers: [{ DBInstanceIdentifier: "mar-history-writer" }],
        }],
      };
    }
    if (cmd === "rds describe-db-instances") {
      instancePolls++;
      if (instancePolls >= 3) {
        throw makeError("DBInstance mar-history-writer not found", "DBInstanceNotFoundFault");
      }
      return {
        DBInstances: [{
          DBInstanceIdentifier: "mar-history-writer",
          DBInstanceStatus: "deleting",
        }],
      };
    }
    if (cmd === "rds modify-db-cluster" || cmd === "rds delete-db-instance" || cmd === "rds delete-db-cluster") {
      throw new Error(`Unexpected RDS mutation ${cmd} while already deleting`);
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });

  assert.ok(instancePolls >= 3);
  assert.ok(clusterPolls >= 3);
  assert.ok(calls.some((a) => a.join(" ") === "cloudformation delete-stack --stack-name MultiAgentReviewer"));
});

test("full --execute tolerates InvalidDBClusterStateFault and InvalidDBInstanceStateFault when racing into deleting", async () => {
  const base = baseHarness({ ssm: [] });
  let clusterPolls = 0;
  let instancePolls = 0;
  const aws = (args) => {
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "rds describe-db-clusters") {
      clusterPolls++;
      if (clusterPolls === 1) {
        return {
          DBClusters: [{
            DBClusterIdentifier: "mar-history-cluster",
            Status: "available",
            DeletionProtection: false,
            DBClusterMembers: [{ DBInstanceIdentifier: "mar-history-writer" }],
          }],
        };
      }
      if (clusterPolls === 2) {
        return {
          DBClusters: [{
            DBClusterIdentifier: "mar-history-cluster",
            Status: "deleting",
            DeletionProtection: false,
            DBClusterMembers: [{ DBInstanceIdentifier: "mar-history-writer" }],
          }],
        };
      }
      throw makeError("DBCluster not found", "DBClusterNotFoundFault");
    }
    if (cmd === "rds describe-db-instances") {
      instancePolls++;
      if (instancePolls <= 2) {
        return {
          DBInstances: [{
            DBInstanceIdentifier: "mar-history-writer",
            DBInstanceStatus: "available",
          }],
        };
      }
      throw makeError("DBInstance not found", "DBInstanceNotFoundFault");
    }
    if (cmd === "rds delete-db-instance") {
      throw makeError("Instance mar-history-writer is already being deleted", "InvalidDBInstanceStateFault");
    }
    if (cmd === "rds delete-db-cluster") {
      throw makeError("Cluster mar-history-cluster is already being deleted", "InvalidDBClusterStateFault");
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });

  assert.equal(instancePolls, 3);
  assert.equal(clusterPolls, 3);
});

test("full --execute rethrows non-deleting InvalidDBInstanceStateFault", async () => {
  const base = baseHarness({ ssm: [] });
  const aws = (args) => {
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "rds describe-db-instances") {
      return {
        DBInstances: [{
          DBInstanceIdentifier: "mar-history-writer",
          DBInstanceStatus: "modifying",
        }],
      };
    }
    if (cmd === "rds delete-db-instance") {
      throw makeError("Instance mar-history-writer is in modifying state", "InvalidDBInstanceStateFault");
    }
    return base.aws(args);
  };

  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws,
        sleep: async () => {},
        log: () => {},
      }),
    /modifying state/,
  );
});

test("full --execute with --final-snapshot-id fails clearly when cluster is deleting without that snapshot, and succeeds when snapshot exists", async () => {
  const makeDeletingAws = ({ snapshotExists }) => {
    const base = baseHarness({ ssm: [] });
    let clusterPolls = 0;
    const calls = [];
    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "rds describe-db-clusters") {
        clusterPolls++;
        if (clusterPolls >= 2) {
          throw makeError("DBCluster not found", "DBClusterNotFoundFault");
        }
        return {
          DBClusters: [{
            DBClusterIdentifier: "mar-history-cluster",
            Status: "deleting",
            DeletionProtection: false,
            DBClusterMembers: [],
          }],
        };
      }
      if (cmd === "rds describe-db-cluster-snapshots") {
        if (!snapshotExists) {
          throw makeError("DBClusterSnapshot mar-final-1 not found", "DBClusterSnapshotNotFoundFault");
        }
        return {
          DBClusterSnapshots: [{
            DBClusterSnapshotIdentifier: "mar-final-1",
            DBClusterIdentifier: "mar-history-cluster",
            Status: "creating",
          }],
        };
      }
      return base.aws(args);
    };
    return { aws, calls };
  };

  const missingSnap = makeDeletingAws({ snapshotExists: false });
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--final-snapshot-id", "mar-final-1"]), {
        aws: missingSnap.aws,
        sleep: async () => {},
        log: () => {},
      }),
    /already in "deleting" state; cannot initiate final snapshot mar-final-1/,
  );
  assert.equal(
    missingSnap.calls.some((a) => a.join(" ") === "cloudformation delete-stack --stack-name MultiAgentReviewer"),
    false,
  );

  const existingSnap = makeDeletingAws({ snapshotExists: true });
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--final-snapshot-id", "mar-final-1"]), {
    aws: existingSnap.aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.ok(
    existingSnap.calls.some((a) => a.join(" ") === "cloudformation delete-stack --stack-name MultiAgentReviewer"),
  );
});
