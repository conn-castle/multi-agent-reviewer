import test from "node:test";
import assert from "node:assert/strict";
import { parseCliArgs, uninstall } from "./uninstall.mjs";

function makeError(message, awsCode) {
  return Object.assign(new Error(message), { awsCode, stderr: message });
}

function baseHarness({ ssm = [], lockedBucket = false, setupOnly = false, stackRoleArns = {} } = {}) {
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
      { LogicalResourceId: "HistorySubnets", ResourceType: "AWS::RDS::DBSubnetGroup", PhysicalResourceId: "mar-history-subnets" },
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
      { LogicalResourceId: "BucketNotificationsHandlerABC", ResourceType: "AWS::Lambda::Function", PhysicalResourceId: "mar-notifications" },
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
      const stack = { StackName: name, StackStatus: "CREATE_COMPLETE" };
      if (stackRoleArns[name]) stack.RoleARN = stackRoleArns[name];
      return { Stacks: [stack] };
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
    if (cmd === "lambda list-functions") {
      return { Functions: ["Lifecycle-Replaced", "Lifecycle-Other", "-Webhook"].map((n) => ({ FunctionName: `MultiAgentReviewer${n}`, FunctionArn: `arn:${n}` })) };
    }
    if (cmd === "lambda list-tags") {
      return { Tags: { "aws:cloudformation:stack-name": args[3] === "arn:Lifecycle-Replaced" ? "MultiAgentReviewerLifecycle" : "Other" } };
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
    roleArn: undefined,
    finalSnapshotId: undefined,
    skipFinalSnapshot: false,
  });
  assert.equal(
    parseCliArgs(["--region", "us-east-1", "--role-arn", "arn:aws:iam::111122223333:role/CustomCfnDeleteRole"]).roleArn,
    "arn:aws:iam::111122223333:role/CustomCfnDeleteRole",
  );
  assert.equal(
    parseCliArgs(["--region", "us-gov-west-1", "--role-arn", "arn:aws-us-gov:iam::111122223333:role/service-role/CfnDel"]).roleArn,
    "arn:aws-us-gov:iam::111122223333:role/service-role/CfnDel",
  );
  assert.throws(() => parseCliArgs([]), /--region is required/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1", "--plan", "--execute"]), /either --plan or --execute/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1", "--account", "bad"]), /12-digit/);
  assert.throws(() => parseCliArgs(["--region", "us-east-1", "--role-arn", "bad-arn"]), /--role-arn must be a valid IAM role ARN/);
  assert.throws(
    () => parseCliArgs(["--region", "us-east-1", "--role-arn", "arn:aws:iam::111122223333:user/NotARole"]),
    /--role-arn must be a valid IAM role ARN/,
  );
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
  const iSubnets = idx("rds delete-db-subnet-group --db-subnet-group-name mar-history-subnets");
  assert.ok(iDelCluster < iSubnets && iSubnets < (iApp >= 0 ? iApp : iAppExact));
  assert.ok(iAssets < idx("logs delete-log-group --log-group-name /aws/lambda/mar-notifications"));
  assert.ok(iAppExact < iLifecycle);
  assert.ok(iLifecycle < idx("lambda delete-function --function-name MultiAgentReviewerLifecycle-Replaced"));
  assert.equal(idx("lambda delete-function --function-name MultiAgentReviewerLifecycle-Other"), -1);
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

test("vault deletion waits for recovery points but surfaces other invalid requests", async () => {
  const base = baseHarness();
  const attempts = [];
  const aws = (args) => {
    if (args[1] === "delete-backup-vault") {
      attempts.push(args[3]);
      if (attempts.length === 1) throw makeError("Backup vault cannot be deleted because it contains recovery points.", "InvalidRequestException");
      if (attempts.length === 3) throw makeError("invalid vault configuration", "InvalidRequestException");
    }
    return base.aws(args);
  };
  await assert.rejects(uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws, sleep: async () => {}, log: () => {},
  }), /invalid vault configuration/);
  assert.deepEqual(attempts, ["mar-auth-vault", "mar-auth-vault", "mar-preupdate-vault"]);
});

test("full --execute skips mutations and polls to completion when Aurora cluster and DB instance are already deleting", async () => {
  const base = baseHarness({ ssm: [] });
  let clusterPolls = 0;
  let elapsed = 0;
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
      if (elapsed >= 11 * 60_000) {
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
    sleep: async ms => { elapsed += ms; },
    log: () => {},
  });

  assert.ok(elapsed >= 11 * 60_000);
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

test("Defect 1: Step 3 ignores EFS ENIs until MultiAgentReviewer stack deletes mount targets, while waiting for RDS/ECS ENIs", async () => {
  const base = baseHarness({ ssm: [] });
  const calls = [];
  let appStackDeleted = false;
  let rdsEniPolls = 0;
  let ecsEniPolls = 0;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "ec2 describe-network-interfaces") {
      const enis = [];
      if (!appStackDeleted) {
        enis.push({
          NetworkInterfaceId: "eni-efs-1",
          InterfaceType: "efs",
          Description: "EFS mount target for fs-123 (fsmt-1)",
        });
      }
      rdsEniPolls++;
      if (rdsEniPolls < 2) {
        enis.push({
          NetworkInterfaceId: "eni-rds-1",
          InterfaceType: "interface",
          Description: "RDSNetworkInterface",
        });
      }
      ecsEniPolls++;
      if (ecsEniPolls < 2) {
        enis.push({
          NetworkInterfaceId: "eni-ecs-1",
          InterfaceType: "interface",
          Description: "arn:aws:ecs:us-east-1:111122223333:attachment/task-1",
          RequesterId: "123456789012",
        });
      }
      return { NetworkInterfaces: enis };
    }
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer") {
      appStackDeleted = true;
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
    maxWaitAttempts: 3,
  });

  assert.equal(rdsEniPolls, 2);
  assert.equal(ecsEniPolls, 2);
  assert.equal(appStackDeleted, true);
  const eniPollBeforeStack = calls.findIndex((a) => `${a[0]} ${a[1]}` === "ec2 describe-network-interfaces");
  const appDeleteIdx = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a[a.indexOf("--stack-name") + 1] === "MultiAgentReviewer",
  );
  assert.ok(eniPollBeforeStack >= 0 && eniPollBeforeStack < appDeleteIdx);
});

test("Defect 1: Step 3 waits for detaching ECS/Lambda ENIs even when clusters.length === 0 if app stack exists", async () => {
  const base = baseHarness({ ssm: [] });
  const calls = [];
  let ecsPolls = 0;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer") {
      return {
        StackResourceSummaries: [
          { LogicalResourceId: "Vpc", ResourceType: "AWS::EC2::VPC", PhysicalResourceId: "vpc-123" },
          { LogicalResourceId: "AuthFs", ResourceType: "AWS::EFS::FileSystem", PhysicalResourceId: "fs-123" },
        ],
      };
    }
    if (cmd === "ec2 describe-network-interfaces") {
      ecsPolls++;
      if (ecsPolls < 2) {
        return {
          NetworkInterfaces: [
            {
              NetworkInterfaceId: "eni-ecs-req",
              InterfaceType: "interface",
              Description: "attachment",
              RequesterId: "amazon-ecs",
            },
          ],
        };
      }
      return { NetworkInterfaces: [] };
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute"]), {
    aws,
    sleep: async () => {},
    log: () => {},
    maxWaitAttempts: 3,
  });

  assert.equal(ecsPolls, 2);
  const eniIdx = calls.findIndex((a) => `${a[0]} ${a[1]}` === "ec2 describe-network-interfaces");
  const appDeleteIdx = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a[a.indexOf("--stack-name") + 1] === "MultiAgentReviewer",
  );
  assert.ok(eniIdx >= 0 && eniIdx < appDeleteIdx);
});

test("Defect 1: Step 4 fallback deletes surviving EFS mount targets and waits for EFS ENIs before deleting file system", async () => {
  const base = baseHarness({ ssm: [] });
  const calls = [];
  let mtDeleted = false;
  let efsEniPolls = 0;
  let appDeleted = false;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer") {
      appDeleted = true;
    }
    if (cmd === "efs describe-mount-targets") {
      return { MountTargets: mtDeleted ? [] : [{ MountTargetId: "fsmt-surviving" }] };
    }
    if (cmd === "efs delete-mount-target") {
      mtDeleted = true;
      return {};
    }
    if (cmd === "ec2 describe-network-interfaces") {
      if (!appDeleted) return { NetworkInterfaces: [] };
      efsEniPolls++;
      if (efsEniPolls < 2) {
        return {
          NetworkInterfaces: [
            { NetworkInterfaceId: "eni-efs-9", InterfaceType: "efs", Description: "EFS mount target for fs-123" },
          ],
        };
      }
      return { NetworkInterfaces: [] };
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
    maxWaitAttempts: 4,
  });

  assert.equal(mtDeleted, true);
  assert.equal(efsEniPolls, 2);
  const delMtIdx = calls.findIndex((a) => `${a[0]} ${a[1]}` === "efs delete-mount-target");
  const delFsIdx = calls.findIndex((a) => `${a[0]} ${a[1]}` === "efs delete-file-system");
  const postEniIdx = calls.findLastIndex((a) => `${a[0]} ${a[1]}` === "ec2 describe-network-interfaces");
  assert.ok(delMtIdx >= 0 && delMtIdx < postEniIdx && postEniIdx < delFsIdx);
});

test("Defects 2 & 3: creates temporary partition-agnostic CFN deletion role when RoleARN is stored, retries propagation, overrides AssetsDeploymentRole/DeploymentRole, and deletes role in finally", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws-us-gov:iam::111122223333:role/MultiAgentReviewerLifecycle-DeploymentRole-abc",
    MultiAgentReviewerLifecycle: "arn:aws-us-gov:iam::111122223333:role/MultiAgentReviewerLifecycle-DeploymentRole-abc",
    MarAssets: "arn:aws-us-gov:iam::111122223333:role/MultiAgentReviewer-AssetsDeploymentRole-def",
  };
  const base = baseHarness({ ssm: [], stackRoleArns });
  const calls = [];
  const tempPolicies = new Map();
  let createdRoleName = null;
  let createdRoleArn = null;
  let appDeleteAttempts = 0;

  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "sts get-caller-identity") {
      return { Account: "111122223333", Arn: "arn:aws-us-gov:sts::111122223333:assumed-role/Admin/session" };
    }
    if (cmd === "iam create-role") {
      createdRoleName = args[args.indexOf("--role-name") + 1];
      createdRoleArn = `arn:aws-us-gov:iam::111122223333:role/${createdRoleName}`;
      return { Role: { RoleName: createdRoleName, Arn: createdRoleArn } };
    }
    if (cmd === "iam put-role-policy") {
      const roleName = args[args.indexOf("--role-name") + 1];
      const policyName = args[args.indexOf("--policy-name") + 1];
      tempPolicies.set(roleName, [...(tempPolicies.get(roleName) ?? []), policyName]);
      return {};
    }
    if (cmd === "iam list-role-policies") {
      const roleName = args[args.indexOf("--role-name") + 1];
      if (roleName === createdRoleName) return { PolicyNames: tempPolicies.get(roleName) ?? [] };
    }
    if (cmd === "iam list-attached-role-policies") {
      const roleName = args[args.indexOf("--role-name") + 1];
      if (roleName === createdRoleName) return { AttachedPolicies: [] };
    }
    if (cmd === "cloudformation delete-stack") {
      const stackName = args[args.indexOf("--stack-name") + 1];
      if (stackName === "MultiAgentReviewer") {
        appDeleteAttempts++;
        if (appDeleteAttempts === 1) {
          throw makeError(`Role ${createdRoleArn} is invalid or cannot be assumed`, "ValidationError");
        }
      }
    }
    return base.aws(args);
  };

  const sleepCalls = [];
  await uninstall(parseCliArgs(["--region", "us-gov-west-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async (ms) => {
      sleepCalls.push(ms);
    },
    log: () => {},
  });

  assert.ok(createdRoleName);
  assert.ok(createdRoleName.length <= 64);
  assert.equal(createdRoleName.startsWith("MultiAgentReviewer-"), false);
  assert.ok(sleepCalls.includes(5000));
  assert.equal(appDeleteAttempts, 2);

  const createRoleCall = calls.find((a) => `${a[0]} ${a[1]}` === "iam create-role");
  const trustDoc = JSON.parse(createRoleCall[createRoleCall.indexOf("--assume-role-policy-document") + 1]);
  assert.equal(trustDoc.Statement[0].Principal.Service, "cloudformation.amazonaws.com");

  const putPolicyCall = calls.find((a) => `${a[0]} ${a[1]}` === "iam put-role-policy");
  const inlineDoc = JSON.parse(putPolicyCall[putPolicyCall.indexOf("--policy-document") + 1]);
  assert.deepEqual(inlineDoc.Statement[0], { Effect: "Allow", Action: "*", Resource: "*" });
  assert.equal(calls.some((a) => `${a[0]} ${a[1]}` === "iam attach-role-policy"), false);

  const stackDeleteRoleFor = (name) => {
    const match = calls
      .filter((a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a[a.indexOf("--stack-name") + 1] === name)
      .at(-1);
    const roleIdx = match.indexOf("--role-arn");
    return roleIdx >= 0 ? match[roleIdx + 1] : undefined;
  };
  assert.equal(stackDeleteRoleFor("MultiAgentReviewerSetup"), undefined);
  assert.equal(stackDeleteRoleFor("MultiAgentReviewer"), createdRoleArn);
  assert.equal(stackDeleteRoleFor("MultiAgentReviewerLifecycle"), createdRoleArn);
  assert.equal(stackDeleteRoleFor("MarAssets"), createdRoleArn);

  const iApp = calls.findLastIndex(
    (a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a[a.indexOf("--stack-name") + 1] === "MultiAgentReviewer",
  );
  const iAssets = calls.findLastIndex(
    (a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a[a.indexOf("--stack-name") + 1] === "MarAssets",
  );
  const iTempDelPolicy = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "iam delete-role-policy" && a[a.indexOf("--role-name") + 1] === createdRoleName,
  );
  const iTempDelRole = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "iam delete-role" && a[a.indexOf("--role-name") + 1] === createdRoleName,
  );
  assert.ok(iApp < iAssets);
  assert.ok(iAssets < iTempDelPolicy && iTempDelPolicy < iTempDelRole);
});

test("Defects 2 & 3: explicit --role-arn skips temp role creation and --plan with RoleARN stays read-only", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws:iam::111122223333:role/MultiAgentReviewerLifecycle-DeploymentRole-abc",
    MarAssets: "arn:aws:iam::111122223333:role/MultiAgentReviewer-AssetsDeploymentRole-def",
  };
  const customRoleArn = "arn:aws:iam::111122223333:role/CustomCfnDeleteRole";

  const planHarness = baseHarness({ ssm: [], stackRoleArns });
  await uninstall(parseCliArgs(["--region", "us-east-1"]), {
    aws: planHarness.aws,
    sleep: async () => {},
    log: () => {},
  });
  const mutatingInPlan = planHarness.calls.filter(([, op]) => /^(create|delete|put|modify|stop|detach)/.test(op));
  assert.deepEqual(mutatingInPlan, []);

  const execHarness = baseHarness({ ssm: [], stackRoleArns });
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot", "--role-arn", customRoleArn]), {
    aws: execHarness.aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.equal(execHarness.calls.some((a) => `${a[0]} ${a[1]}` === "iam create-role"), false);
  const deleteStackCalls = execHarness.calls.filter((a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack");
  assert.equal(deleteStackCalls.length, 4);
  for (const callArgs of deleteStackCalls) {
    assert.equal(callArgs[callArgs.indexOf("--role-arn") + 1], customRoleArn);
  }
});

test("Defects 2 & 3: finally deletes temp role on mid-run error without masking primary error, and surfaces cleanup failure if primary succeeded", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws:iam::111122223333:role/DeploymentRole",
  };

  const primaryFailBase = baseHarness({ ssm: [], stackRoleArns });
  let tempRolePrimary = null;
  const logsPrimary = [];
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws: (args) => {
          const cmd = `${args[0]} ${args[1]}`;
          if (cmd === "iam create-role") tempRolePrimary = args[args.indexOf("--role-name") + 1];
          if (cmd === "rds delete-db-cluster") throw makeError("RDS boom", "InternalFailure");
          if (cmd === "iam delete-role" && args[args.indexOf("--role-name") + 1] === tempRolePrimary) {
            throw makeError("Cleanup denied", "AccessDenied");
          }
          return primaryFailBase.aws(args);
        },
        sleep: async () => {},
        log: (m) => logsPrimary.push(m),
      }),
    /RDS boom/,
  );
  assert.ok(tempRolePrimary);
  assert.ok(logsPrimary.some((l) => l.includes("Cleanup denied")));

  const cleanupFailBase = baseHarness({ ssm: [], stackRoleArns });
  let tempRoleCleanup = null;
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws: (args) => {
          const cmd = `${args[0]} ${args[1]}`;
          if (cmd === "iam create-role") tempRoleCleanup = args[args.indexOf("--role-name") + 1];
          if (cmd === "iam delete-role" && args[args.indexOf("--role-name") + 1] === tempRoleCleanup) {
            throw makeError("DeleteRole blocked", "AccessDenied");
          }
          return cleanupFailBase.aws(args);
        },
        sleep: async () => {},
        log: () => {},
      }),
    /Failed to delete temporary role .*DeleteRole blocked/,
  );
});

test("Defect 4: COMPLIANCE-locked bucket drains all unlocked pages/chunks, continues to BackupVault, ECR, SSM, and temp-role cleanup, then fails loudly", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws:iam::111122223333:role/DeploymentRole",
    MultiAgentReviewerLifecycle: "arn:aws:iam::111122223333:role/DeploymentRole",
    MarAssets: "arn:aws:iam::111122223333:role/AssetsDeploymentRole",
  };
  const ssm = [
    "/multi-agent-reviewer/setup/identity",
    "/multi-agent-reviewer/license/installation",
    "/multi-agent-reviewer/management/config",
  ];
  const base = baseHarness({ ssm, stackRoleArns });
  const calls = [];
  const logs = [];
  let createdRoleName = null;
  const page1Versions = Array.from({ length: 1001 }, (_, i) => ({
    Key: `runs/${i}/result.json`,
    VersionId: `v${i}`,
  }));
  const deletedChunks = [];

  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "iam create-role") {
      createdRoleName = args[args.indexOf("--role-name") + 1];
      return { Role: { RoleName: createdRoleName, Arn: `arn:aws:iam::111122223333:role/${createdRoleName}` } };
    }
    if (cmd === "s3api list-object-versions" && args[args.indexOf("--bucket") + 1] === "mar-artifacts-bucket") {
      if (!args.includes("--key-marker")) {
        return {
          Versions: page1Versions,
          DeleteMarkers: [{ Key: "runs/dm/marker", VersionId: "dm0" }],
          IsTruncated: true,
          NextKeyMarker: "page2-key",
          NextVersionIdMarker: "page2-ver",
        };
      }
      return {
        Versions: [{ Key: "deployments/latest.json", VersionId: "v-page2" }],
        DeleteMarkers: [{ Key: "deployments/old.json", VersionId: "dm-page2" }],
        IsTruncated: false,
      };
    }
    if (cmd === "s3api delete-objects" && args[args.indexOf("--bucket") + 1] === "mar-artifacts-bucket") {
      const payload = JSON.parse(args[args.indexOf("--delete") + 1]);
      deletedChunks.push(payload.Objects);
      if (payload.Objects.some((o) => o.Key === "runs/0/result.json")) {
        return {
          Errors: [{ Key: "runs/0/result.json", VersionId: "v0", Code: "AccessDenied" }],
        };
      }
      return { Deleted: payload.Objects };
    }
    return base.aws(args);
  };

  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws,
        sleep: async () => {},
        log: (m) => logs.push(m),
      }),
    /COMPLIANCE Object Lock prevents deletion/,
  );

  // Page 1 had 1002 items (2 chunks: 1000 + 2) and Page 2 had 2 items (1 chunk: 2).
  assert.equal(deletedChunks.length, 3);
  assert.equal(deletedChunks[0].length, 1000);
  assert.equal(deletedChunks[1].length, 2);
  assert.deepEqual(deletedChunks[2], [
    { Key: "deployments/latest.json", VersionId: "v-page2" },
    { Key: "deployments/old.json", VersionId: "dm-page2" },
  ]);

  assert.equal(
    calls.some((a) => `${a[0]} ${a[1]}` === "s3api delete-bucket" && a[a.indexOf("--bucket") + 1] === "mar-artifacts-bucket"),
    false,
  );
  assert.ok(
    calls.some(
      (a) => `${a[0]} ${a[1]}` === "backup delete-backup-vault" && a[a.indexOf("--backup-vault-name") + 1] === "mar-assets-vault",
    ),
  );
  assert.ok(
    calls.some(
      (a) => `${a[0]} ${a[1]}` === "ecr delete-repository" && a[a.indexOf("--repository-name") + 1] === "mar-images" && a.includes("--force"),
    ),
  );
  const ssmDeleteCall = calls.find((a) => `${a[0]} ${a[1]}` === "ssm delete-parameters");
  assert.ok(ssmDeleteCall);
  for (const param of ssm) assert.ok(ssmDeleteCall.includes(param));
  assert.ok(
    calls.some((a) => `${a[0]} ${a[1]}` === "iam delete-role" && a[a.indexOf("--role-name") + 1] === createdRoleName),
  );
  const summaryLog = logs.find((l) => l.includes('"action": "executed"'));
  assert.ok(summaryLog);
  const parsedSummary = JSON.parse(summaryLog);
  assert.equal(parsedSummary.retainedLockedBuckets.length, 1);
  assert.equal(parsedSummary.retainedLockedBuckets[0].bucket, "mar-artifacts-bucket");
});

test("Defect 4: lock-free buckets with RoleARN stacks exit cleanly and delete bucket, vault, ECR, SSM, and temp role", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws:iam::111122223333:role/DeploymentRole",
    MultiAgentReviewerLifecycle: "arn:aws:iam::111122223333:role/DeploymentRole",
    MarAssets: "arn:aws:iam::111122223333:role/AssetsDeploymentRole",
  };
  const { aws, calls } = baseHarness({
    ssm: ["/multi-agent-reviewer/management/config"],
    lockedBucket: false,
    stackRoleArns,
  });
  const logs = [];
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: (m) => logs.push(m),
  });
  assert.ok(
    calls.some((a) => `${a[0]} ${a[1]}` === "s3api delete-bucket" && a[a.indexOf("--bucket") + 1] === "mar-artifacts-bucket"),
  );
  const summary = JSON.parse(logs.find((l) => l.includes('"action": "executed"')));
  assert.deepEqual(summary.retainedLockedBuckets, []);
});

test("starter-fix: tolerates initial ROLLBACK_FAILED and UPDATE_ROLLBACK_FAILED polls before DELETE_IN_PROGRESS and finishes cleanup", async () => {
  const stackRoleArns = {
    MultiAgentReviewer: "arn:aws:iam::111122223333:role/DeploymentRole",
    MultiAgentReviewerLifecycle: "arn:aws:iam::111122223333:role/DeploymentRole",
    MarAssets: "arn:aws:iam::111122223333:role/AssetsDeploymentRole",
  };
  const ssm = ["/multi-agent-reviewer/setup/identity", "/multi-agent-reviewer/management/config"];
  const base = baseHarness({ ssm, stackRoleArns });
  const calls = [];
  let createdRoleName = null;
  const pollsAfterDelete = {
    MultiAgentReviewer: 0,
    MultiAgentReviewerLifecycle: 0,
  };
  const deleteRequested = new Set();

  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "iam create-role") {
      createdRoleName = args[args.indexOf("--role-name") + 1];
      return { Role: { RoleName: createdRoleName, Arn: `arn:aws:iam::111122223333:role/${createdRoleName}` } };
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle", ResourceStatus: "CREATE_COMPLETE" },
            { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache", ResourceStatus: "CREATE_COMPLETE" },
            { LogicalResourceId: "PreUpdateVault", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: "mar-preupdate-vault", ResourceStatus: "CREATE_COMPLETE" },
            { LogicalResourceId: "RecoveryKey", ResourceType: "AWS::KMS::Key", PhysicalResourceId: "key-123", ResourceStatus: "CREATE_COMPLETE" },
            { LogicalResourceId: "PhaseWorker", ResourceType: "AWS::Lambda::Function", PhysicalResourceId: "MultiAgentReviewerLifecycle-PhaseWorker", ResourceStatus: "CREATE_COMPLETE" },
            { LogicalResourceId: "AlarmFailureErrors7340BB18", ResourceType: "AWS::CloudWatch::Alarm", ResourceStatus: "CREATE_FAILED" },
          ],
        };
      }
    }
    if (cmd === "cloudformation delete-stack") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewer" || name === "MultiAgentReviewerLifecycle") {
        deleteRequested.add(name);
        return {};
      }
    }
    if (cmd === "cloudformation describe-stacks") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        if (!deleteRequested.has(name)) {
          return { Stacks: [{ StackName: name, StackStatus: "ROLLBACK_FAILED", RoleARN: stackRoleArns[name] }] };
        }
        pollsAfterDelete[name]++;
        if (pollsAfterDelete[name] <= 2) {
          return { Stacks: [{ StackName: name, StackStatus: "ROLLBACK_FAILED", RoleARN: stackRoleArns[name] }] };
        }
        if (pollsAfterDelete[name] === 3) {
          return { Stacks: [{ StackName: name, StackStatus: "DELETE_IN_PROGRESS", RoleARN: stackRoleArns[name] }] };
        }
        throw makeError(`Stack with id ${name} does not exist`, "ValidationError");
      }
      if (name === "MultiAgentReviewer") {
        if (!deleteRequested.has(name)) {
          return { Stacks: [{ StackName: name, StackStatus: "UPDATE_ROLLBACK_FAILED", RoleARN: stackRoleArns[name] }] };
        }
        pollsAfterDelete[name]++;
        if (pollsAfterDelete[name] === 1) {
          return { Stacks: [{ StackName: name, StackStatus: "UPDATE_ROLLBACK_FAILED", RoleARN: stackRoleArns[name] }] };
        }
        if (pollsAfterDelete[name] === 2) {
          return { Stacks: [{ StackName: name, StackStatus: "DELETE_IN_PROGRESS", RoleARN: stackRoleArns[name] }] };
        }
        return { Stacks: [{ StackName: name, StackStatus: "DELETE_COMPLETE", RoleARN: stackRoleArns[name] }] };
      }
    }
    return base.aws(args);
  };

  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
    maxWaitAttempts: 10,
    preDeleteGraceAttempts: 4,
  });

  assert.equal(pollsAfterDelete.MultiAgentReviewerLifecycle, 4);
  assert.equal(pollsAfterDelete.MultiAgentReviewer, 3);
  assert.ok(calls.some((a) => `${a[0]} ${a[1]}` === "s3api delete-bucket" && a.includes("mar-artifacts-bucket")));
  assert.ok(calls.some((a) => `${a[0]} ${a[1]}` === "ssm delete-parameters"));
  assert.ok(calls.some((a) => `${a[0]} ${a[1]}` === "iam delete-role" && a.includes(createdRoleName)));
  assert.equal(calls.some((a) => a.includes("--retain-resources")), false);
});

test("starter-fix: ROLLBACK_FAILED transitioning to DELETE_FAILED (with or without DELETE_IN_PROGRESS) fails immediately and cleans up temp role", async () => {
  for (const sawDeleting of [true, false]) {
    const stackRoleArns = {
      MultiAgentReviewerLifecycle: "arn:aws:iam::111122223333:role/DeploymentRole",
    };
    const base = baseHarness({ ssm: [], stackRoleArns });
    const calls = [];
    let createdRoleName = null;
    let deleted = false;
    let lifecyclePolls = 0;

    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "iam create-role") {
        createdRoleName = args[args.indexOf("--role-name") + 1];
        return { Role: { RoleName: createdRoleName, Arn: `arn:aws:iam::111122223333:role/${createdRoleName}` } };
      }
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "RecoveryCache",
              ResourceType: "AWS::S3::Bucket",
              PhysicalResourceId: "mar-recovery-cache",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "Bucket is not empty",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleted = true;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (!deleted) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "ROLLBACK_FAILED", RoleARN: stackRoleArns.MultiAgentReviewerLifecycle }] };
        }
        lifecyclePolls++;
        if (sawDeleting && lifecyclePolls === 1) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_IN_PROGRESS", RoleARN: stackRoleArns.MultiAgentReviewerLifecycle }] };
        }
        return {
          Stacks: [{
            StackName: "MultiAgentReviewerLifecycle",
            StackStatus: "DELETE_FAILED",
            StackStatusReason: "Bucket is not empty",
            RoleARN: stackRoleArns.MultiAgentReviewerLifecycle,
          }],
        };
      }
      return base.aws(args);
    };

    await assert.rejects(
      () =>
        uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
          aws,
          sleep: async () => {},
          log: () => {},
          maxWaitAttempts: 10,
          preDeleteGraceAttempts: 5,
        }),
      /RecoveryCache \(AWS::S3::Bucket\): Bucket is not empty/,
    );

    assert.equal(lifecyclePolls, sawDeleting ? 2 : 1);
    assert.equal(calls.some((a) => a.includes("--retain-resources")), false);
    assert.ok(calls.some((a) => `${a[0]} ${a[1]}` === "iam delete-role" && a.includes(createdRoleName)));
  }
});

test("starter-fix: stalled ROLLBACK_FAILED fails fast after preDeleteGraceAttempts without waiting maxWaitAttempts or calling --retain-resources", async () => {
  const stackRoleArns = {
    MultiAgentReviewerLifecycle: "arn:aws:iam::111122223333:role/DeploymentRole",
  };
  const base = baseHarness({ ssm: [], stackRoleArns });
  const calls = [];
  let createdRoleName = null;
  let deleted = false;
  let lifecyclePolls = 0;

  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "iam create-role") {
      createdRoleName = args[args.indexOf("--role-name") + 1];
      return { Role: { RoleName: createdRoleName, Arn: `arn:aws:iam::111122223333:role/${createdRoleName}` } };
    }
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      deleted = true;
      return {};
    }
    if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      if (!deleted) {
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "ROLLBACK_FAILED", RoleARN: stackRoleArns.MultiAgentReviewerLifecycle }] };
      }
      lifecyclePolls++;
      return {
        Stacks: [{
          StackName: "MultiAgentReviewerLifecycle",
          StackStatus: "ROLLBACK_FAILED",
          StackStatusReason: "Stuck in rollback",
          RoleARN: stackRoleArns.MultiAgentReviewerLifecycle,
        }],
      };
    }
    return base.aws(args);
  };

  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws,
        sleep: async () => {},
        log: () => {},
        maxWaitAttempts: 20,
        preDeleteGraceAttempts: 3,
      }),
    /remained in ROLLBACK_FAILED and did not transition to DELETE_IN_PROGRESS: Stuck in rollback/,
  );

  assert.equal(lifecyclePolls, 4);
  assert.equal(calls.some((a) => a.includes("--retain-resources")), false);
  assert.ok(calls.some((a) => `${a[0]} ${a[1]}` === "iam delete-role" && a.includes(createdRoleName)));
});

test("starter-fix: DELETE_FAILED retries --retain-resources once only for all-CloudWatch-Alarm failures and deletes alarms", async () => {
  // 1. All DELETE_FAILED resources are AWS::CloudWatch::Alarm (one with PhysicalResourceId, one without) -> recovers.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    let deleteCount = 0;
    let pollAfterRetry = 0;
    let retainedArgs = null;

    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (deleteCount === 0) {
          return {
            StackResourceSummaries: [
              {
                LogicalResourceId: "AlarmFailureErrors7340BB18",
                ResourceType: "AWS::CloudWatch::Alarm",
                PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
                ResourceStatus: "CREATE_COMPLETE",
              },
              {
                LogicalResourceId: "AlarmReplayErrorsE5FF364B",
                ResourceType: "AWS::CloudWatch::Alarm",
                PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmReplayErrorsE5FF364B-XYZ",
                ResourceStatus: "CREATE_COMPLETE",
              },
              {
                LogicalResourceId: "AlarmAlreadyDeleted123",
                ResourceType: "AWS::CloudWatch::Alarm",
                PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmAlreadyDeleted123-OK",
                ResourceStatus: "CREATE_COMPLETE",
              },
              {
                LogicalResourceId: "AlarmNewlySkipped456",
                ResourceType: "AWS::CloudWatch::Alarm",
                PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmNewlySkipped456-SKP",
                ResourceStatus: "CREATE_COMPLETE",
              },
            ],
          };
        }
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "AccessDenied deleting alarm",
            },
            {
              LogicalResourceId: "AlarmReplayErrorsE5FF364B",
              ResourceType: "AWS::CloudWatch::Alarm",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "AccessDenied deleting alarm",
            },
            {
              LogicalResourceId: "AlarmAlreadyDeleted123",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmAlreadyDeleted123-OK",
              ResourceStatus: "DELETE_COMPLETE",
            },
            {
              LogicalResourceId: "AlarmNewlySkipped456",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmNewlySkipped456-SKP",
              ResourceStatus: "DELETE_SKIPPED",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleteCount++;
        if (args.includes("--retain-resources")) {
          retainedArgs = args.slice(args.indexOf("--retain-resources") + 1);
        }
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (deleteCount === 0) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "CREATE_COMPLETE" }] };
        }
        if (deleteCount === 1) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
        }
        pollAfterRetry++;
        if (pollAfterRetry === 1) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
        }
        if (pollAfterRetry === 2) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_IN_PROGRESS" }] };
        }
        throw makeError("Stack with id MultiAgentReviewerLifecycle does not exist", "ValidationError");
      }
      return base.aws(args);
    };

    await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
      aws,
      sleep: async () => {},
      log: () => {},
      maxWaitAttempts: 10,
      preDeleteGraceAttempts: 3,
    });

    assert.equal(deleteCount, 2);
    assert.deepEqual(retainedArgs, ["AlarmFailureErrors7340BB18", "AlarmReplayErrorsE5FF364B"]);
    const cwIdx = calls.findIndex((a) => `${a[0]} ${a[1]}` === "cloudwatch delete-alarms");
    const retainIdx = calls.findIndex((a) => a.includes("--retain-resources"));
    assert.ok(cwIdx >= 0 && retainIdx > cwIdx, "expected cloudwatch delete-alarms before --retain-resources");
    assert.deepEqual(calls[cwIdx], [
      "cloudwatch",
      "delete-alarms",
      "--alarm-names",
      "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
      "MultiAgentReviewerLifecycle-AlarmReplayErrorsE5FF364B-XYZ",
      "MultiAgentReviewerLifecycle-AlarmNewlySkipped456-SKP",
    ]);
  }

  // 2. Mixed alarm + non-alarm (AWS::EC2::VPC) DELETE_FAILED -> never calls --retain-resources and rejects.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    let appDeleted = false;

    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer") {
        if (!appDeleted) return base.aws(args);
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmWebhookErrorsCC6079D6",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewer-AlarmWebhookErrors",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "Alarm failure",
            },
            {
              LogicalResourceId: "Vpc",
              ResourceType: "AWS::EC2::VPC",
              PhysicalResourceId: "vpc-123",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "VPC has dependencies",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer") {
        appDeleted = true;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewer" && appDeleted) {
        return { Stacks: [{ StackName: "MultiAgentReviewer", StackStatus: "DELETE_FAILED" }] };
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
      /Vpc \(AWS::EC2::VPC\): VPC has dependencies/,
    );
    assert.equal(calls.some((a) => a.includes("--retain-resources")), false);
  }

  // 3. Second DELETE_FAILED after --retain-resources -> does NOT loop and rejects with resource details.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    let deleteCount = 0;

    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
              ResourceStatus: "DELETE_FAILED",
              ResourceStatusReason: "Still stuck",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleteCount++;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle" && deleteCount > 0) {
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
      }
      return base.aws(args);
    };

    let lifecycleRetryPolls = 0;
    const wrappedAws = (args) => {
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle" && deleteCount === 2) {
        lifecycleRetryPolls++;
        if (lifecycleRetryPolls === 1) {
          return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_IN_PROGRESS" }] };
        }
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
      }
      return aws(args);
    };

    await assert.rejects(
      () =>
        uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
          aws: wrappedAws,
          sleep: async () => {},
          log: () => {},
          maxWaitAttempts: 10,
          preDeleteGraceAttempts: 3,
        }),
      /entered DELETE_FAILED after --retain-resources: AlarmFailureErrors7340BB18 \(AWS::CloudWatch::Alarm\): Still stuck/,
    );
    assert.equal(deleteCount, 2);
  }
});

test("starter-fix: IMPORT_ROLLBACK_FAILED, CREATE_FAILED, and stale ROLLBACK_IN_PROGRESS snapshot transitions work cleanly", async () => {
  // 1. IMPORT_ROLLBACK_FAILED and CREATE_FAILED fail fast after preDeleteGraceAttempts.
  for (const status of ["IMPORT_ROLLBACK_FAILED", "CREATE_FAILED"]) {
    const base = baseHarness({ ssm: [] });
    let deleted = false;
    let polls = 0;
    const aws = (args) => {
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleted = true;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (!deleted) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: status }] };
        polls++;
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: status, StackStatusReason: "Stuck" }] };
      }
      return base.aws(args);
    };

    await assert.rejects(
      () =>
        uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
          aws,
          sleep: async () => {},
          log: () => {},
          maxWaitAttempts: 20,
          preDeleteGraceAttempts: 2,
        }),
      new RegExp(`remained in ${status} and did not transition to DELETE_IN_PROGRESS: Stuck`),
    );
    assert.equal(polls, 3);
  }

  // 2. Stale ROLLBACK_IN_PROGRESS snapshot refreshed to ROLLBACK_FAILED before delete-stack tolerates grace polls.
  {
    const base = baseHarness({ ssm: [] });
    let snapshotDone = false;
    let deleted = false;
    let polls = 0;
    const aws = (args) => {
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "ssm get-parameters-by-path") {
        snapshotDone = true;
        return base.aws(args);
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleted = true;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (!snapshotDone) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "ROLLBACK_IN_PROGRESS" }] };
        if (!deleted) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "ROLLBACK_FAILED" }] };
        polls++;
        if (polls === 1) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "ROLLBACK_FAILED" }] };
        if (polls === 2) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_IN_PROGRESS" }] };
        throw makeError("Stack with id MultiAgentReviewerLifecycle does not exist", "ValidationError");
      }
      return base.aws(args);
    };

    await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
      aws,
      sleep: async () => {},
      log: () => {},
      maxWaitAttempts: 10,
      preDeleteGraceAttempts: 3,
    });
    assert.equal(polls, 3);
  }
});

test("starter-fix: cleans up DELETE_SKIPPED alarms before delete-stack, aborts before --retain-resources on alarm failure, and surfaces non-DELETE_FAILED retry errors", async () => {
  // 1. DELETE_SKIPPED alarms from an earlier retain retry are deleted before cloudformation delete-stack.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-SkippedAlarm-1",
              ResourceStatus: "DELETE_SKIPPED",
            },
            {
              LogicalResourceId: "Control",
              ResourceType: "AWS::DynamoDB::Table",
              PhysicalResourceId: "MultiAgentReviewerLifecycle",
              ResourceStatus: "DELETE_FAILED",
            },
          ],
        };
      }
      return base.aws(args);
    };

    await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
      aws,
      sleep: async () => {},
      log: () => {},
    });

    const cwIdx = calls.findIndex((a) => `${a[0]} ${a[1]}` === "cloudwatch delete-alarms");
    const delStackIdx = calls.findIndex(
      (a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack" && a.includes("MultiAgentReviewerLifecycle"),
    );
    assert.ok(cwIdx >= 0 && delStackIdx > cwIdx);
    assert.deepEqual(calls[cwIdx], [
      "cloudwatch",
      "delete-alarms",
      "--alarm-names",
      "MultiAgentReviewerLifecycle-SkippedAlarm-1",
    ]);
  }

  // 1b. DELETE_SKIPPED alarms from snapshot are still deleted even if stack disappears before deleteStack runs.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    let snapshotDone = false;
    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "ssm get-parameters-by-path") {
        snapshotDone = true;
        return base.aws(args);
      }
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-SkippedAlarm-Vanished",
              ResourceStatus: "DELETE_SKIPPED",
            },
          ],
        };
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle" && snapshotDone) {
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_COMPLETE" }] };
      }
      return base.aws(args);
    };

    await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
      aws,
      sleep: async () => {},
      log: () => {},
    });

    const cwDelete = calls.find((a) => `${a[0]} ${a[1]}` === "cloudwatch delete-alarms");
    assert.deepEqual(cwDelete, [
      "cloudwatch",
      "delete-alarms",
      "--alarm-names",
      "MultiAgentReviewerLifecycle-SkippedAlarm-Vanished",
    ]);
  }

  // 2. Alarm deletion failure before --retain-resources aborts before deleting the stack.
  {
    const base = baseHarness({ ssm: [] });
    const calls = [];
    let deleted = false;
    const aws = (args) => {
      calls.push(args);
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudwatch delete-alarms") {
        throw makeError("AccessDenied deleting alarms", "AccessDenied");
      }
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
              ResourceStatus: "DELETE_FAILED",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleted = true;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle" && deleted) {
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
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
      /AccessDenied deleting alarms/,
    );
    assert.equal(calls.some((a) => a.includes("--retain-resources")), false);
  }

  // 3. Timeout during --retain-resources wait is not masked by list-stack-resources.
  {
    const base = baseHarness({ ssm: [] });
    let deleteCount = 0;
    const aws = (args) => {
      const cmd = `${args[0]} ${args[1]}`;
      if (cmd === "cloudformation list-stack-resources" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            {
              LogicalResourceId: "AlarmFailureErrors7340BB18",
              ResourceType: "AWS::CloudWatch::Alarm",
              PhysicalResourceId: "MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-ABC",
              ResourceStatus: "DELETE_FAILED",
            },
          ],
        };
      }
      if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        deleteCount++;
        return {};
      }
      if (cmd === "cloudformation describe-stacks" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
        if (deleteCount === 0) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "CREATE_COMPLETE" }] };
        if (deleteCount === 1) return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_FAILED" }] };
        return { Stacks: [{ StackName: "MultiAgentReviewerLifecycle", StackStatus: "DELETE_IN_PROGRESS" }] };
      }
      return base.aws(args);
    };

    await assert.rejects(
      () =>
        uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
          aws,
          sleep: async () => {},
          log: () => {},
          maxWaitAttempts: 2,
          preDeleteGraceAttempts: 1,
        }),
      /Timed out waiting for CloudFormation stack MultiAgentReviewerLifecycle deletion/,
    );
  }
});

test("cleans orphaned legacy mar-preupdate-* vault + RecoveryKey and mar-preupd-* vaults after R_final retirement", async () => {
  const lifecycleStackId =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/51af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const orphanVault = "mar-preupdate-51af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const orphanVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${orphanVault}`;
  const unrelatedPrefixedVault = "mar-preupdate-manual-archive";
  const unrelatedPrefixedVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${unrelatedPrefixedVault}`;
  const unrelatedPrefixedKeyArn = "arn:aws:kms:us-east-1:111122223333:key/manual-archive-key";
  const v2Vault = "mar-preupd-51af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const v2VaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${v2Vault}`;
  const orphanKeyId = "99999999-aaaa-bbbb-cccc-dddddddddddd";
  const orphanKeyArn = `arn:aws:kms:us-east-1:111122223333:key/${orphanKeyId}`;
  const taggedKeyId = "88888888-aaaa-bbbb-cccc-dddddddddddd";
  const base = baseHarness({ ssm: [] });
  const calls = [];
  let lifecycleDeleted = false;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      lifecycleDeleted = true;
    }
    if (cmd === "cloudformation describe-stacks" && !lifecycleDeleted) {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return { Stacks: [{ StackName: name, StackId: lifecycleStackId, StackStatus: "CREATE_COMPLETE" }] };
      }
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle" },
            { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache" },
            { LogicalResourceId: "PreUpdateVaultV2", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: v2Vault },
            { LogicalResourceId: "PhaseWorker", ResourceType: "AWS::Lambda::Function", PhysicalResourceId: "MultiAgentReviewerLifecycle-PhaseWorker" },
          ],
        };
      }
    }
    if (cmd === "backup list-backup-vaults") {
      return {
        BackupVaultList: [
          { BackupVaultName: orphanVault, BackupVaultArn: orphanVaultArn, EncryptionKeyArn: orphanKeyArn },
          { BackupVaultName: v2Vault, BackupVaultArn: v2VaultArn },
          { BackupVaultName: unrelatedPrefixedVault, BackupVaultArn: unrelatedPrefixedVaultArn, EncryptionKeyArn: unrelatedPrefixedKeyArn },
          { BackupVaultName: "unrelated-vault", BackupVaultArn: "arn:aws:backup:us-east-1:111122223333:backup-vault:unrelated-vault", EncryptionKeyArn: "arn:aws:kms:us-east-1:111122223333:key/keep-me" },
        ],
      };
    }
    if (cmd === "backup list-tags") {
      const resourceArn = args[args.indexOf("--resource-arn") + 1];
      if (resourceArn === orphanVaultArn) {
        return {
          Tags: {
            "aws:cloudformation:stack-name": "MultiAgentReviewerLifecycle",
            "aws:cloudformation:logical-id": "PreUpdateVault08CD257C",
          },
        };
      }
      return { Tags: { Application: "Other" } };
    }
    if (cmd === "backup describe-backup-vault") {
      const vaultName = args[args.indexOf("--backup-vault-name") + 1];
      if (vaultName === orphanVault) return { BackupVaultName: vaultName, EncryptionKeyArn: orphanKeyArn };
      return { BackupVaultName: vaultName };
    }
    if (cmd === "kms list-keys") {
      return { Keys: [{ KeyId: taggedKeyId }, { KeyId: "other-key" }] };
    }
    if (cmd === "kms list-resource-tags") {
      const keyId = args[args.indexOf("--key-id") + 1];
      if (keyId === orphanKeyId) {
        return {
          Tags: [
            { TagKey: "aws:cloudformation:stack-name", TagValue: "MultiAgentReviewerLifecycle" },
            { TagKey: "aws:cloudformation:logical-id", TagValue: "RecoveryKey1234ABCD" },
          ],
        };
      }
      if (keyId === taggedKeyId) {
        return { Tags: [{ TagKey: "aws:cloudformation:stack-id", TagValue: lifecycleStackId }] };
      }
      return { Tags: [] };
    }
    if (cmd === "kms describe-key") {
      const keyId = args[args.indexOf("--key-id") + 1];
      return { KeyMetadata: { KeyId: keyId.split("/").pop(), KeyManager: "CUSTOMER", KeyState: "Enabled" } };
    }
    return base.aws(args);
  };

  const plan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.ok(plan.lifecycle.backupVaults.includes(v2Vault));
  assert.ok(plan.lifecycle.backupVaults.includes(orphanVault));
  assert.equal(plan.lifecycle.backupVaults.includes(unrelatedPrefixedVault), false);
  assert.equal(plan.lifecycle.kmsKeys.length, 2);
  assert.equal(plan.lifecycle.kmsKeys.includes("manual-archive-key"), false);

  calls.length = 0;
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  const deletedVaults = calls
    .filter((a) => `${a[0]} ${a[1]}` === "backup delete-backup-vault")
    .map((a) => a[a.indexOf("--backup-vault-name") + 1]);
  assert.ok(deletedVaults.includes(v2Vault));
  assert.ok(deletedVaults.includes(orphanVault));
  assert.equal(deletedVaults.includes(unrelatedPrefixedVault), false);
  const scheduledKeys = calls
    .filter((a) => `${a[0]} ${a[1]}` === "kms schedule-key-deletion")
    .map((a) => a[a.indexOf("--key-id") + 1]);
  assert.equal(scheduledKeys.length, 2);
  assert.ok(!scheduledKeys.includes("keep-me"));
  assert.ok(!scheduledKeys.includes("manual-archive-key"));
  assert.ok(!scheduledKeys.includes("other-key"));
});

test("handles zero-KMS fresh installs with kmsKeys: [] cleanly", async () => {
  const lifecycleStackId =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/61af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const v2Vault = "mar-preupd-61af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const base = baseHarness({ ssm: [] });
  const calls = [];
  let lifecycleDeleted = false;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      lifecycleDeleted = true;
    }
    if (cmd === "cloudformation describe-stacks" && !lifecycleDeleted) {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return { Stacks: [{ StackName: name, StackId: lifecycleStackId, StackStatus: "CREATE_COMPLETE" }] };
      }
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle" },
            { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache" },
            { LogicalResourceId: "PreUpdateVaultV2", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: v2Vault },
          ],
        };
      }
    }
    if (cmd === "backup describe-backup-vault") {
      const vaultName = args[args.indexOf("--backup-vault-name") + 1];
      if (vaultName.startsWith("mar-preupdate-")) {
        throw makeError("Backup vault not found", "ResourceNotFoundException");
      }
      return { BackupVaultName: vaultName };
    }
    return base.aws(args);
  };

  const plan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.deepEqual(plan.lifecycle.backupVaults, [v2Vault]);
  assert.deepEqual(plan.lifecycle.kmsKeys, []);
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.equal(calls.some((a) => `${a[0]} ${a[1]}` === "kms schedule-key-deletion"), false);
  assert.ok(
    calls.some((a) => `${a[0]} ${a[1]}` === "backup delete-backup-vault" && a[a.indexOf("--backup-vault-name") + 1] === v2Vault),
  );
});

test("discoverLifecycleOrphans prefilters via describe-key before list-resource-tags and tolerates AccessDeniedException on unrelated CMKs", async () => {
  const lifecycleStackId =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/71af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const v2Vault = "mar-preupd-71af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const awsBackupKeyArn = "arn:aws:kms:us-east-1:111122223333:key/aws-backup-key";
  const awsManagedKeyId = "aws-managed-key";
  const pendingDeletionKeyId = "pending-deletion-key";
  const describeDeniedKeyId = "describe-denied-key";
  const invalidStateKeyId = "invalid-state-key";
  const tagsDeniedKeyId = "tags-denied-key";
  const unrelatedCmkId = "unrelated-cmk";
  const orphanMarKeyId = "orphan-mar-cmk";

  const base = baseHarness({ ssm: [] });
  const calls = [];
  let lifecycleDeleted = false;
  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      lifecycleDeleted = true;
    }
    if (cmd === "cloudformation describe-stacks" && !lifecycleDeleted) {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return { Stacks: [{ StackName: name, StackId: lifecycleStackId, StackStatus: "CREATE_COMPLETE" }] };
      }
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle" },
            { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache" },
            { LogicalResourceId: "PreUpdateVaultV2", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: v2Vault },
          ],
        };
      }
    }
    if (cmd === "backup list-backup-vaults") {
      return {
        BackupVaultList: [{ BackupVaultName: v2Vault, EncryptionKeyArn: awsBackupKeyArn }],
      };
    }
    if (cmd === "backup describe-backup-vault") {
      const vaultName = args[args.indexOf("--backup-vault-name") + 1];
      if (vaultName.startsWith("mar-preupdate-")) {
        throw makeError("Backup vault not found", "ResourceNotFoundException");
      }
      return { BackupVaultName: vaultName, EncryptionKeyArn: awsBackupKeyArn };
    }
    if (cmd === "kms list-keys") {
      return {
        Keys: [
          { KeyId: awsManagedKeyId },
          { KeyId: pendingDeletionKeyId },
          { KeyId: describeDeniedKeyId },
          { KeyId: invalidStateKeyId },
          { KeyId: tagsDeniedKeyId },
          { KeyId: unrelatedCmkId },
          { KeyId: orphanMarKeyId },
        ],
      };
    }
    if (cmd === "kms describe-key") {
      const keyRef = args[args.indexOf("--key-id") + 1];
      const keyId = keyRef.split("/").pop();
      if (keyId === "aws-backup-key" || keyId === awsManagedKeyId) {
        return { KeyMetadata: { KeyId: keyId, KeyManager: "AWS", KeyState: "Enabled" } };
      }
      if (keyId === pendingDeletionKeyId) {
        return { KeyMetadata: { KeyId: keyId, KeyManager: "CUSTOMER", KeyState: "PendingDeletion" } };
      }
      if (keyId === describeDeniedKeyId) {
        throw makeError("User is not authorized to perform: kms:DescribeKey", "AccessDeniedException");
      }
      if (keyId === invalidStateKeyId) {
        throw makeError("Key is pending import", "KMSInvalidStateException");
      }
      return { KeyMetadata: { KeyId: keyId, KeyManager: "CUSTOMER", KeyState: "Enabled" } };
    }
    if (cmd === "kms list-resource-tags") {
      const keyId = args[args.indexOf("--key-id") + 1];
      if (keyId === tagsDeniedKeyId) {
        throw makeError("User is not authorized to perform: kms:ListResourceTags", "AccessDeniedException");
      }
      if (keyId === orphanMarKeyId) {
        const markerIdx = args.indexOf("--marker");
        if (markerIdx < 0) {
          return { Tags: [{ TagKey: "Name", TagValue: "page-1" }], Truncated: true, NextMarker: "tag-page-2" };
        }
        return { Tags: [{ TagKey: "aws:cloudformation:stack-id", TagValue: lifecycleStackId }], Truncated: false };
      }
      return { Tags: [] };
    }
    return base.aws(args);
  };

  const plan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.deepEqual(plan.lifecycle.kmsKeys, [orphanMarKeyId]);

  const tagQueriedKeys = calls
    .filter((a) => `${a[0]} ${a[1]}` === "kms list-resource-tags")
    .map((a) => a[a.indexOf("--key-id") + 1]);
  assert.equal(tagQueriedKeys.includes(awsManagedKeyId), false);
  assert.equal(tagQueriedKeys.includes(pendingDeletionKeyId), false);
  assert.equal(tagQueriedKeys.includes(describeDeniedKeyId), false);
  assert.equal(tagQueriedKeys.includes(invalidStateKeyId), false);
  assert.equal(tagQueriedKeys.includes(tagsDeniedKeyId), true);
  assert.equal(tagQueriedKeys.includes(unrelatedCmkId), true);
  assert.equal(tagQueriedKeys.includes(orphanMarKeyId), true);

  const orphanDescribeIdx = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "kms describe-key" && a[a.indexOf("--key-id") + 1] === orphanMarKeyId,
  );
  const orphanTagsIdx = calls.findIndex(
    (a) => `${a[0]} ${a[1]}` === "kms list-resource-tags" && a[a.indexOf("--key-id") + 1] === orphanMarKeyId,
  );
  assert.ok(orphanDescribeIdx >= 0 && orphanTagsIdx > orphanDescribeIdx);

  calls.length = 0;
  await uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  const scheduledKeys = calls
    .filter((a) => `${a[0]} ${a[1]}` === "kms schedule-key-deletion")
    .map((a) => a[a.indexOf("--key-id") + 1]);
  assert.deepEqual(scheduledKeys, [orphanMarKeyId]);

  // Non-AccessDenied errors during KMS tag scan still fail loudly.
  lifecycleDeleted = false;
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
        aws: (args) => {
          if (`${args[0]} ${args[1]}` === "kms list-resource-tags" && args[args.indexOf("--key-id") + 1] === unrelatedCmkId) {
            throw makeError("Internal KMS failure", "KMSInternalException");
          }
          return aws(args);
        },
        sleep: async () => {},
        log: () => {},
      }),
    /Internal KMS failure/,
  );
});

test("enforces strict ownership for untagged vaults/CMKs, allows user tags, ignores unrelated ListTags AccessDenied, and fails pre-teardown on discovery blockers", async () => {
  const lifecycleStackId =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/81af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const v2Vault = "mar-preupd-81af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const currentStackLegacyVault = "mar-preupdate-81af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const currentStackLegacyVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${currentStackLegacyVault}`;
  const untaggedUuidVault = "mar-preupdate-99999999-1111-2222-3333-444444444444";
  const untaggedUuidVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${untaggedUuidVault}`;
  const untaggedVaultKeyId = "aaaaaaaa-1111-2222-3333-444444444444";
  const untaggedVaultKeyArn = `arn:aws:kms:us-east-1:111122223333:key/${untaggedVaultKeyId}`;
  const nonUuidDeniedVault = "mar-preupd-manual";
  const nonUuidDeniedVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${nonUuidDeniedVault}`;
  const blockedTagVault = "mar-preupdate-66666666-1111-2222-3333-444444444444";
  const blockedTagVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${blockedTagVault}`;
  const deniedOwnedKeyVault = "mar-preupd-55555555-1111-2222-3333-444444444444";
  const deniedOwnedKeyVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${deniedOwnedKeyVault}`;
  const deniedOwnedKeyId = "cccccccc-1111-2222-3333-444444444444";
  const deniedOwnedKeyArn = `arn:aws:kms:us-east-1:111122223333:key/${deniedOwnedKeyId}`;
  const deniedDescribeKeyVault = "mar-preupd-33333333-1111-2222-3333-444444444444";
  const deniedDescribeKeyVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${deniedDescribeKeyVault}`;
  const deniedDescribeKeyId = "eeeeeeee-1111-2222-3333-444444444444";
  const deniedDescribeKeyArn = `arn:aws:kms:us-east-1:111122223333:key/${deniedDescribeKeyId}`;
  const otherAppVaultKeyId = "dddddddd-1111-2222-3333-444444444444";
  const otherAppVaultKeyArn = `arn:aws:kms:us-east-1:111122223333:key/${otherAppVaultKeyId}`;
  const taggedOwnedVault = "mar-preupdate-44444444-1111-2222-3333-444444444444";
  const taggedOwnedVaultArn = `arn:aws:backup:us-east-1:111122223333:backup-vault:${taggedOwnedVault}`;

  const base = baseHarness({ ssm: [] });
  const calls = [];
  let lifecycleDeleted = false;
  let includeCurrentCandidateInList = true;
  let blockVaultTags = false;
  let blockOwnedKeyTags = false;
  let blockOwnedKeyDescribe = false;

  const aws = (args) => {
    calls.push(args);
    const cmd = `${args[0]} ${args[1]}`;
    if (cmd === "cloudformation delete-stack" && args[args.indexOf("--stack-name") + 1] === "MultiAgentReviewerLifecycle") {
      lifecycleDeleted = true;
    }
    if (cmd === "cloudformation describe-stacks" && !lifecycleDeleted) {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return { Stacks: [{ StackName: name, StackId: lifecycleStackId, StackStatus: "CREATE_COMPLETE" }] };
      }
    }
    if (cmd === "cloudformation list-stack-resources") {
      const name = args[args.indexOf("--stack-name") + 1];
      if (name === "MultiAgentReviewerLifecycle") {
        return {
          StackResourceSummaries: [
            { LogicalResourceId: "Control", ResourceType: "AWS::DynamoDB::Table", PhysicalResourceId: "MultiAgentReviewerLifecycle" },
            { LogicalResourceId: "RecoveryCache", ResourceType: "AWS::S3::Bucket", PhysicalResourceId: "mar-recovery-cache" },
            { LogicalResourceId: "PreUpdateVaultV2", ResourceType: "AWS::Backup::BackupVault", PhysicalResourceId: v2Vault },
          ],
        };
      }
    }
    if (cmd === "backup list-backup-vaults") {
      return {
        BackupVaultList: [
          ...(includeCurrentCandidateInList
            ? [{ BackupVaultName: currentStackLegacyVault, BackupVaultArn: currentStackLegacyVaultArn, EncryptionKeyArn: untaggedVaultKeyArn }]
            : []),
          { BackupVaultName: untaggedUuidVault, BackupVaultArn: untaggedUuidVaultArn, EncryptionKeyArn: otherAppVaultKeyArn },
          { BackupVaultName: nonUuidDeniedVault, BackupVaultArn: nonUuidDeniedVaultArn },
          { BackupVaultName: taggedOwnedVault, BackupVaultArn: taggedOwnedVaultArn, EncryptionKeyArn: otherAppVaultKeyArn },
          ...(blockVaultTags ? [{ BackupVaultName: blockedTagVault, BackupVaultArn: blockedTagVaultArn }] : []),
          ...(blockOwnedKeyTags
            ? [{ BackupVaultName: deniedOwnedKeyVault, BackupVaultArn: deniedOwnedKeyVaultArn, EncryptionKeyArn: deniedOwnedKeyArn }]
            : []),
          ...(blockOwnedKeyDescribe
            ? [{ BackupVaultName: deniedDescribeKeyVault, BackupVaultArn: deniedDescribeKeyVaultArn, EncryptionKeyArn: deniedDescribeKeyArn }]
            : []),
        ],
      };
    }
    if (cmd === "backup list-tags") {
      const resourceArn = args[args.indexOf("--resource-arn") + 1];
      if (resourceArn === currentStackLegacyVaultArn) return { Tags: { CostCenter: "123" } };
      if (resourceArn === untaggedUuidVaultArn) return { Tags: {} };
      if (resourceArn === nonUuidDeniedVaultArn || resourceArn === blockedTagVaultArn) {
        throw makeError("Access denied listing backup tags", "AccessDeniedException");
      }
      if (resourceArn === taggedOwnedVaultArn) {
        return {
          Tags: {
            "aws:cloudformation:stack-name": "MultiAgentReviewerLifecycle",
            "aws:cloudformation:logical-id": "PreUpdateVault08CD257C",
          },
        };
      }
      if (resourceArn === deniedOwnedKeyVaultArn || resourceArn === deniedDescribeKeyVaultArn) {
        return {
          Tags: {
            "aws:cloudformation:stack-name": "MultiAgentReviewerLifecycle",
            "aws:cloudformation:logical-id": "PreUpdateVault08CD257C",
          },
        };
      }
      return { Tags: {} };
    }
    if (cmd === "backup describe-backup-vault") {
      const vaultName = args[args.indexOf("--backup-vault-name") + 1];
      if (!includeCurrentCandidateInList && vaultName === currentStackLegacyVault) {
        throw makeError("Access denied describing candidate vault", "AccessDeniedException");
      }
      if (vaultName === currentStackLegacyVault) return { BackupVaultName: vaultName, EncryptionKeyArn: untaggedVaultKeyArn };
      if (vaultName === taggedOwnedVault) return { BackupVaultName: vaultName, EncryptionKeyArn: otherAppVaultKeyArn };
      if (vaultName === deniedOwnedKeyVault) return { BackupVaultName: vaultName, EncryptionKeyArn: deniedOwnedKeyArn };
      if (vaultName === deniedDescribeKeyVault) return { BackupVaultName: vaultName, EncryptionKeyArn: deniedDescribeKeyArn };
      return { BackupVaultName: vaultName };
    }
    if (cmd === "kms list-keys") {
      return {
        Keys: [
          { KeyId: untaggedVaultKeyId },
          { KeyId: otherAppVaultKeyId },
          ...(blockOwnedKeyTags ? [{ KeyId: deniedOwnedKeyId }] : []),
          ...(blockOwnedKeyDescribe ? [{ KeyId: deniedDescribeKeyId }] : []),
        ],
      };
    }
    if (cmd === "kms describe-key") {
      const keyRef = args[args.indexOf("--key-id") + 1];
      const keyId = keyRef.split("/").pop();
      if (keyId === deniedDescribeKeyId) {
        throw makeError("Access denied describing KMS key", "AccessDeniedException");
      }
      return { KeyMetadata: { KeyId: keyId, KeyManager: "CUSTOMER", KeyState: "Enabled" } };
    }
    if (cmd === "kms list-resource-tags") {
      const keyId = args[args.indexOf("--key-id") + 1];
      if (keyId === otherAppVaultKeyId) {
        return { Tags: [{ TagKey: "Application", TagValue: "SharedBackupCMK" }] };
      }
      if (keyId === deniedOwnedKeyId) {
        throw makeError("Access denied listing KMS resource tags", "AccessDeniedException");
      }
      return { Tags: [{ TagKey: "CostCenter", TagValue: "123" }] };
    }
    return base.aws(args);
  };

  // Current stack's own vault with Org/user CostCenter tag IS cleaned; untagged foreign UUID vault & untagged CMKs are skipped cleanly into unverifiedOrphans;
  // AccessDenied on non-UUID mar-preupd-manual does not block; otherAppVaultKeyId is inspected only once across vaultKeySources and kms list-keys.
  const plan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.ok(plan.lifecycle.backupVaults.includes(v2Vault));
  assert.ok(plan.lifecycle.backupVaults.includes(currentStackLegacyVault));
  assert.ok(plan.lifecycle.backupVaults.includes(taggedOwnedVault));
  assert.equal(plan.lifecycle.backupVaults.includes(untaggedUuidVault), false);
  assert.equal(plan.lifecycle.backupVaults.includes(nonUuidDeniedVault), false);
  assert.deepEqual(plan.lifecycle.kmsKeys, []);
  assert.deepEqual(plan.lifecycle.blockedOrphans, []);
  assert.ok(plan.lifecycle.unverifiedOrphans.some((m) => m.includes(untaggedUuidVault)));
  assert.ok(plan.lifecycle.unverifiedOrphans.some((m) => m.includes(untaggedVaultKeyId)));
  const otherKeyTagCalls = calls.filter(
    (a) => `${a[0]} ${a[1]}` === "kms list-resource-tags" && a[a.indexOf("--key-id") + 1] === otherAppVaultKeyId,
  );
  assert.equal(otherKeyTagCalls.length, 1);

  // AccessDenied describing absent candidate vault (not in list-backup-vaults) is tolerated cleanly.
  includeCurrentCandidateInList = false;
  const absentCandidatePlan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.deepEqual(absentCandidatePlan.lifecycle.blockedOrphans, []);

  // AccessDenied on UUID vault ListTags or owned vault CMK DescribeKey / ListResourceTags populates blockedOrphans
  // and fails --execute BEFORE deleting any CloudFormation stacks or Backup vaults (preserving discovery evidence).
  blockVaultTags = true;
  blockOwnedKeyTags = true;
  blockOwnedKeyDescribe = true;
  calls.length = 0;
  const blockedPlan = await uninstall(parseCliArgs(["--region", "us-east-1", "--plan"]), {
    aws,
    sleep: async () => {},
    log: () => {},
  });
  assert.equal(blockedPlan.lifecycle.blockedOrphans.length, 3);
  assert.ok(blockedPlan.lifecycle.blockedOrphans.some((m) => m.includes(blockedTagVault)));
  assert.ok(blockedPlan.lifecycle.blockedOrphans.some((m) => m.includes(deniedOwnedKeyId)));
  assert.ok(blockedPlan.lifecycle.blockedOrphans.some((m) => m.includes(deniedDescribeKeyId)));
  const deniedDescribeCalls = calls.filter(
    (a) => `${a[0]} ${a[1]}` === "kms describe-key" && a[a.indexOf("--key-id") + 1].includes(deniedDescribeKeyId),
  );
  assert.equal(deniedDescribeCalls.length, 1);

  calls.length = 0;
  lifecycleDeleted = false;
  await assert.rejects(
    () =>
      uninstall(parseCliArgs(["--region", "us-east-1", "--execute", "--skip-final-snapshot"]), {
        aws,
        sleep: async () => {},
        log: () => {},
      }),
    /AccessDenied listing backup tags.*AccessDenied listing KMS resource tags.*AccessDenied describing KMS key/s,
  );
  assert.equal(calls.some((a) => `${a[0]} ${a[1]}` === "cloudformation delete-stack"), false);
  assert.equal(calls.some((a) => `${a[0]} ${a[1]}` === "backup delete-backup-vault"), false);
});
