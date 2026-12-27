#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";

const STACKS = {
  setup: "MultiAgentReviewerSetup",
  app: "MultiAgentReviewer",
  lifecycle: "MultiAgentReviewerLifecycle",
  assets: "MarAssets",
};

const SETUP_FIXED_ROLES = [
  "MultiAgentReviewerInstallation",
  "MultiAgentReviewerInstallerControl",
];
const SETUP_RULE = "MultiAgentReviewerInstallationStatus";
const SETUP_PROJECT = "MultiAgentReviewerInstaller";
const SETUP_WORKFLOW = "MultiAgentReviewerInstaller";
const LIFECYCLE_PROJECT = "MultiAgentReviewerLifecycle";
const LIFECYCLE_WORKFLOW = "MultiAgentReviewerLifecycle";
const LIFECYCLE_TABLE = "MultiAgentReviewerLifecycle";
const SSM_PREFIX = "/multi-agent-reviewer";

const NOT_FOUND_CODES = new Set([
  "ResourceNotFoundException",
  "ResourceNotFound",
  "NoSuchEntity",
  "NoSuchBucket",
  "QueueDoesNotExist",
  "AWS.SimpleQueueService.NonExistentQueue",
  "RepositoryNotFoundException",
  "DBClusterNotFound",
  "DBClusterNotFoundFault",
  "DBClusterSnapshotNotFound",
  "DBClusterSnapshotNotFoundFault",
  "DBInstanceNotFound",
  "DBInstanceNotFoundFault",
  "DBSubnetGroupNotFoundFault",
  "FileSystemNotFound",
  "MountTargetNotFound",
  "StateMachineDoesNotExist",
  "ParameterNotFound",
]);

function defaultSleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

export function awsCLI(args, { region, profile } = {}) {
  try {
    const cliArgs = [
      "-k",
      "5s",
      "60s",
      "aws",
      ...args,
      "--output",
      "json",
      "--no-cli-pager",
    ];
    if (region) cliArgs.push("--region", region);
    if (profile) cliArgs.push("--profile", profile);
    const raw = execFileSync("timeout", cliArgs, {
      encoding: "utf8",
      timeout: 65000,
      maxBuffer: 16 << 20,
      env: {
        ...process.env,
        AWS_MAX_ATTEMPTS: "2",
        AWS_CLI_AUTO_PROMPT: "off",
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    const trimmed = String(raw ?? "").trim();
    return trimmed ? JSON.parse(trimmed) : {};
  } catch (error) {
    const stderr = String(error?.stderr ?? "");
    const code = stderr.match(/An error occurred \(([A-Za-z0-9._-]+)\)/)?.[1];
    const message = stderr.split("\n").find((line) => line.trim()) || error.message;
    const err = new Error(
      `AWS ${args[0]} ${args[1]} failed${code ? ` (${code})` : ""}: ${message}`,
    );
    err.awsCode = code;
    err.stderr = stderr;
    throw err;
  }
}

function isNotFound(error, ...extraPatterns) {
  if (!error) return false;
  if (error.awsCode && NOT_FOUND_CODES.has(error.awsCode)) return true;
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  if (error.awsCode === "ValidationError" && /does not exist/i.test(text)) return true;
  return extraPatterns.some((pattern) => pattern.test(text));
}

async function ignoreMissing(fn, ...extraPatterns) {
  try {
    return await fn();
  } catch (error) {
    if (isNotFound(error, ...extraPatterns)) return null;
    throw error;
  }
}

export function parseCliArgs(argv = process.argv.slice(2)) {
  const { values } = parseArgs({
    args: argv,
    options: {
      plan: { type: "boolean", default: false },
      execute: { type: "boolean", default: false },
      "cleanup-setup-only": { type: "boolean", default: false },
      region: { type: "string" },
      account: { type: "string" },
      profile: { type: "string" },
      "role-arn": { type: "string" },
      "final-snapshot-id": { type: "string" },
      "skip-final-snapshot": { type: "boolean", default: false },
    },
    strict: true,
  });

  if (values.plan && values.execute) {
    throw new Error("Specify either --plan or --execute, not both");
  }
  if (values["final-snapshot-id"] && values["skip-final-snapshot"]) {
    throw new Error("Specify either --final-snapshot-id or --skip-final-snapshot, not both");
  }
  if (!values.region || !/^[a-z]{2}(?:-[a-z]+)+-\d+$/.test(values.region)) {
    throw new Error("--region is required and must be a valid AWS region");
  }
  if (values.account !== undefined && !/^\d{12}$/.test(values.account)) {
    throw new Error("--account must be a 12-digit AWS account ID");
  }
  if (
    values["role-arn"] !== undefined &&
    !/^arn:aws[a-z-]*:iam::\d{12}:role\/[A-Za-z0-9_+=,.@\/-]+$/.test(values["role-arn"])
  ) {
    throw new Error("--role-arn must be a valid IAM role ARN");
  }
  if (
    values["final-snapshot-id"] !== undefined &&
    !/^[a-zA-Z][a-zA-Z0-9-]{0,254}$/.test(values["final-snapshot-id"])
  ) {
    throw new Error("--final-snapshot-id must be a valid RDS snapshot identifier");
  }

  return {
    mode: values.execute ? "execute" : "plan",
    cleanupSetupOnly: values["cleanup-setup-only"],
    region: values.region,
    account: values.account,
    profile: values.profile,
    roleArn: values["role-arn"],
    finalSnapshotId: values["final-snapshot-id"],
    skipFinalSnapshot: values["skip-final-snapshot"],
  };
}

function describeStackSafe(call, stackName) {
  const out = call(["cloudformation", "describe-stacks", "--stack-name", stackName]);
  return out?.Stacks?.[0] ?? null;
}

function listStackResourcesSafe(call, stackName) {
  const resources = [];
  let nextToken;
  do {
    const args = ["cloudformation", "list-stack-resources", "--stack-name", stackName];
    if (nextToken) args.push("--next-token", nextToken);
    const out = call(args);
    resources.push(...(out?.StackResourceSummaries ?? []));
    nextToken = out?.NextToken;
  } while (nextToken);
  return resources;
}

function snapshotStack(call, stackName) {
  try {
    const stack = describeStackSafe(call, stackName);
    if (!stack) return { exists: false, stack: null, resources: [] };
    const resources = listStackResourcesSafe(call, stackName);
    return { exists: true, stack, resources };
  } catch (error) {
    if (isNotFound(error)) return { exists: false, stack: null, resources: [] };
    throw error;
  }
}

function byType(resources, resourceType) {
  return resources
    .filter((r) => r.ResourceType === resourceType && r.PhysicalResourceId)
    .map((r) => ({
      logicalId: r.LogicalResourceId,
      physicalId: r.PhysicalResourceId,
    }));
}

function listSsmParameters(call, path) {
  const names = [];
  let nextToken;
  do {
    const args = ["ssm", "get-parameters-by-path", "--path", path, "--recursive"];
    if (nextToken) args.push("--next-token", nextToken);
    const out = call(args);
    for (const param of out?.Parameters ?? []) {
      if (param.Name) names.push(param.Name);
    }
    nextToken = out?.NextToken;
  } while (nextToken);
  return names.sort();
}

const FAILED_STACK_STATUS = /^(?:CREATE_FAILED|UPDATE_FAILED|DELETE_FAILED|ROLLBACK_FAILED|UPDATE_ROLLBACK_FAILED|IMPORT_ROLLBACK_FAILED)$/;

async function waitUntilAbsent(checkFn, description, { sleep, maxAttempts = 60, intervalMs = 5000 }) {
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    const stillPresent = await checkFn(attempt);
    if (!stillPresent) return;
    if (attempt + 1 < maxAttempts) await sleep(intervalMs);
  }
  throw new Error(`Timed out waiting for ${description} deletion`);
}

async function waitStackDeleted(call, stackName, initialStatus = "", deps) {
  const maxAttempts = deps.maxAttempts ?? 60;
  const graceAttempts = Math.min(
    deps.preDeleteGraceAttempts ?? 6,
    Math.max(1, maxAttempts - 1),
  );
  let sawNonFailedTransition = false;
  await waitUntilAbsent(
    async (attempt) => {
      try {
        const stack = describeStackSafe(call, stackName);
        if (!stack || stack.StackStatus === "DELETE_COMPLETE") return false;
        const status = stack.StackStatus ?? "";
        if (
          status === "DELETE_IN_PROGRESS" ||
          (status !== initialStatus && !FAILED_STACK_STATUS.test(status))
        ) {
          sawNonFailedTransition = true;
        }
        if (FAILED_STACK_STATUS.test(status)) {
          const canTolerateInitial =
            FAILED_STACK_STATUS.test(initialStatus) &&
            !sawNonFailedTransition &&
            status === initialStatus &&
            attempt < graceAttempts &&
            attempt + 1 < maxAttempts;
          if (canTolerateInitial) {
            return true;
          }
          const stalled =
            FAILED_STACK_STATUS.test(initialStatus) &&
            !sawNonFailedTransition &&
            status === initialStatus;
          const reason = stack.StackStatusReason ? `: ${stack.StackStatusReason}` : "";
          const err = new Error(
            stalled
              ? `Stack ${stackName} remained in ${status} and did not transition to DELETE_IN_PROGRESS${reason}`
              : `Stack ${stackName} entered ${status}${reason}`,
          );
          err.stackStatus = status;
          err.stackStatusReason = stack.StackStatusReason;
          err.stalled = stalled;
          throw err;
        }
        return true;
      } catch (error) {
        if (isNotFound(error)) return false;
        throw error;
      }
    },
    `CloudFormation stack ${stackName}`,
    deps,
  );
}

function stopStateMachineExecutions(call, arn) {
  if (!arn) return 0;
  let stopped = 0;
  let nextToken;
  do {
    const args = [
      "stepfunctions",
      "list-executions",
      "--state-machine-arn",
      arn,
      "--status-filter",
      "RUNNING",
    ];
    if (nextToken) args.push("--next-token", nextToken);
    const out = ignoreSyncNotFound(() => call(args));
    if (!out) break;
    for (const exec of out.executions ?? []) {
      if (exec.executionArn) {
        ignoreSyncNotFound(() =>
          call(["stepfunctions", "stop-execution", "--execution-arn", exec.executionArn]),
        );
        stopped++;
      }
    }
    nextToken = out.nextToken;
  } while (nextToken);
  return stopped;
}

function ignoreSyncNotFound(fn, ...extraPatterns) {
  try {
    return fn();
  } catch (error) {
    if (isNotFound(error, ...extraPatterns)) return null;
    throw error;
  }
}

function stopCodeBuildBuilds(call, projectName) {
  if (!projectName) return 0;
  let stopped = 0;
  let nextToken;
  const ids = [];
  do {
    const args = ["codebuild", "list-builds-for-project", "--project-name", projectName];
    if (nextToken) args.push("--next-token", nextToken);
    const out = ignoreSyncNotFound(() => call(args));
    if (!out) break;
    ids.push(...(out.ids ?? []));
    nextToken = out.nextToken;
  } while (nextToken);
  for (let i = 0; i < ids.length; i += 100) {
    const batch = ids.slice(i, i + 100);
    if (!batch.length) continue;
    const details = ignoreSyncNotFound(() =>
      call(["codebuild", "batch-get-builds", "--ids", ...batch]),
    );
    for (const build of details?.builds ?? []) {
      if (build.buildStatus === "IN_PROGRESS" && build.id) {
        ignoreSyncNotFound(() => call(["codebuild", "stop-build", "--id", build.id]));
        stopped++;
      }
    }
  }
  return stopped;
}

function stopEcsTasks(call, cluster) {
  if (!cluster) return 0;
  let stopped = 0;
  let nextToken;
  do {
    const args = ["ecs", "list-tasks", "--cluster", cluster, "--desired-status", "RUNNING"];
    if (nextToken) args.push("--next-token", nextToken);
    const out = ignoreSyncNotFound(() => call(args), /ClusterNotFoundException/);
    if (!out) break;
    for (const task of out.taskArns ?? []) {
      ignoreSyncNotFound(() =>
        call(["ecs", "stop-task", "--cluster", cluster, "--task", task, "--reason", "MAR uninstall"]),
      );
      stopped++;
    }
    nextToken = out.nextToken;
  } while (nextToken);
  return stopped;
}

function deleteRole(call, roleName) {
  if (!roleName) return;
  const role = ignoreSyncNotFound(() => call(["iam", "get-role", "--role-name", roleName]));
  if (!role) return;
  let marker;
  do {
    const args = ["iam", "list-role-policies", "--role-name", roleName];
    if (marker) args.push("--marker", marker);
    const out = call(args);
    for (const policyName of out?.PolicyNames ?? []) {
      ignoreSyncNotFound(() =>
        call(["iam", "delete-role-policy", "--role-name", roleName, "--policy-name", policyName]),
      );
    }
    marker = out?.IsTruncated ? out.Marker : undefined;
  } while (marker);
  marker = undefined;
  do {
    const args = ["iam", "list-attached-role-policies", "--role-name", roleName];
    if (marker) args.push("--marker", marker);
    const out = call(args);
    for (const policy of out?.AttachedPolicies ?? []) {
      if (policy.PolicyArn) {
        ignoreSyncNotFound(() =>
          call(["iam", "detach-role-policy", "--role-name", roleName, "--policy-arn", policy.PolicyArn]),
        );
      }
    }
    marker = out?.IsTruncated ? out.Marker : undefined;
  } while (marker);
  ignoreSyncNotFound(() => call(["iam", "delete-role", "--role-name", roleName]));
}

function emptyAndDeleteBucket(call, bucket) {
  if (!bucket) return { bucket, deleted: true };
  const exists = ignoreSyncNotFound(() => call(["s3api", "head-bucket", "--bucket", bucket]), /404|Not Found/);
  if (!exists) return { bucket, deleted: true };
  let totalErrors = 0;
  const sampleErrors = [];
  let keyMarker;
  let versionIdMarker;
  for (;;) {
    const args = ["s3api", "list-object-versions", "--bucket", bucket];
    if (keyMarker) args.push("--key-marker", keyMarker);
    if (versionIdMarker) args.push("--version-id-marker", versionIdMarker);
    const out = call(args);
    const objects = [
      ...(out?.Versions ?? []).map((v) => ({ Key: v.Key, VersionId: v.VersionId })),
      ...(out?.DeleteMarkers ?? []).map((d) => ({ Key: d.Key, VersionId: d.VersionId })),
    ];
    for (let i = 0; i < objects.length; i += 1000) {
      const chunk = objects.slice(i, i + 1000);
      const res = call([
        "s3api",
        "delete-objects",
        "--bucket",
        bucket,
        "--delete",
        JSON.stringify({ Objects: chunk, Quiet: true }),
      ]);
      const errors = res?.Errors ?? [];
      if (errors.length > 0) {
        totalErrors += errors.length;
        for (const err of errors) {
          if (sampleErrors.length < 5) {
            sampleErrors.push(`${err.Key}@${err.VersionId ?? "null"}:${err.Code ?? "Error"}`);
          }
        }
      }
    }
    if (!out?.IsTruncated) break;
    keyMarker = out.NextKeyMarker;
    versionIdMarker = out.NextVersionIdMarker;
  }
  if (totalErrors > 0) {
    return {
      bucket,
      deleted: false,
      errorCount: totalErrors,
      message: `Bucket ${bucket} could not be emptied (${totalErrors} object deletion errors, e.g. ${sampleErrors.join(", ")}; active COMPLIANCE Object Lock prevents deletion until retention expires)`,
    };
  }
  ignoreSyncNotFound(() => call(["s3api", "delete-bucket", "--bucket", bucket]));
  return { bucket, deleted: true };
}

async function deleteBackupVault(call, vaultName, waitOpts) {
  if (!vaultName) return;
  const vault = ignoreSyncNotFound(
    () => call(["backup", "describe-backup-vault", "--backup-vault-name", vaultName]),
    /not found/i,
  );
  if (!vault) return;
  let nextToken;
  do {
    const args = ["backup", "list-recovery-points-by-backup-vault", "--backup-vault-name", vaultName];
    if (nextToken) args.push("--next-token", nextToken);
    const out = call(args);
    for (const point of out?.RecoveryPoints ?? []) {
      if (point.RecoveryPointArn) {
        ignoreSyncNotFound(() =>
          call([
            "backup",
            "delete-recovery-point",
            "--backup-vault-name",
            vaultName,
            "--recovery-point-arn",
            point.RecoveryPointArn,
          ]),
        );
      }
    }
    nextToken = out?.NextToken;
  } while (nextToken);
  // DeleteRecoveryPoint can return before the vault is empty. Retry only
  // that conflict, without deleting any additional recovery points.
  await waitUntilAbsent(() => {
    try {
      ignoreSyncNotFound(() => call(["backup", "delete-backup-vault", "--backup-vault-name", vaultName]));
      return false;
    } catch (error) {
      if (error.awsCode === "InvalidRequestException" && /contains recovery points/i.test(error.message)) return true;
      throw error;
    }
  }, `backup vault ${vaultName}`, waitOpts);
}

function deleteEventRule(call, ruleName) {
  if (!ruleName) return;
  const rule = ignoreSyncNotFound(() => call(["events", "describe-rule", "--name", ruleName]));
  if (!rule) return;
  const targetsOut = ignoreSyncNotFound(() => call(["events", "list-targets-by-rule", "--rule", ruleName]));
  const ids = (targetsOut?.Targets ?? []).map((t) => t.Id).filter(Boolean);
  if (ids.length > 0) {
    ignoreSyncNotFound(() => call(["events", "remove-targets", "--rule", ruleName, "--ids", ...ids]));
  }
  ignoreSyncNotFound(() => call(["events", "delete-rule", "--name", ruleName]));
}

const INVALID_DB_CLUSTER_STATE_CODES = new Set([
  "InvalidDBClusterStateFault",
  "InvalidDBClusterState",
]);
const INVALID_DB_INSTANCE_STATE_CODES = new Set([
  "InvalidDBInstanceStateFault",
  "InvalidDBInstanceState",
]);

function isAlreadyDeletingFault(error, codeSet, isDeletingNow) {
  if (!error) return false;
  if (isNotFound(error)) return true;
  if (!error.awsCode || !codeSet.has(error.awsCode)) return false;
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  if (/already (?:being )?delet(?:ed|ing)/i.test(text)) return true;
  if (isDeletingNow) {
    try {
      return isDeletingNow();
    } catch {
      return false;
    }
  }
  return false;
}

function clusterSnapshotExists(call, clusterId, snapshotId) {
  if (!snapshotId) return false;
  const out = ignoreSyncNotFound(() =>
    call(["rds", "describe-db-cluster-snapshots", "--db-cluster-snapshot-identifier", snapshotId]),
  );
  return (out?.DBClusterSnapshots ?? []).some(
    (snap) =>
      snap.DBClusterSnapshotIdentifier === snapshotId &&
      (!snap.DBClusterIdentifier || snap.DBClusterIdentifier === clusterId) &&
      !["deleted", "deleting", "failed"].includes(String(snap.Status ?? "").toLowerCase()),
  );
}

async function deleteAuroraClusters(call, clusters, { finalSnapshotId, skipFinalSnapshot }, deps) {
  const isClusterDeletingNow = (clusterId) => {
    const out = ignoreSyncNotFound(() =>
      call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]),
    );
    const current = out?.DBClusters?.[0];
    return !current || String(current.Status ?? "").toLowerCase() === "deleting";
  };

  const isInstanceDeletingNow = (instanceId) => {
    const out = ignoreSyncNotFound(() =>
      call(["rds", "describe-db-instances", "--db-instance-identifier", instanceId]),
    );
    const current = out?.DBInstances?.[0];
    return !current || String(current.DBInstanceStatus ?? "").toLowerCase() === "deleting";
  };

  const ensureFinalSnapshotForDeletingCluster = (clusterId) => {
    if (!finalSnapshotId) return;
    if (clusterSnapshotExists(call, clusterId, finalSnapshotId)) return;
    throw new Error(
      `Aurora cluster ${clusterId} is already in "deleting" state; cannot initiate final snapshot ${finalSnapshotId} because the snapshot does not exist`,
    );
  };

  for (const clusterId of clusters) {
    const desc = ignoreSyncNotFound(() =>
      call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]),
    );
    const cluster = desc?.DBClusters?.[0];
    if (!cluster) continue;

    let clusterDeleting = String(cluster.Status ?? "").toLowerCase() === "deleting";
    if (clusterDeleting) {
      ensureFinalSnapshotForDeletingCluster(clusterId);
    }

    if (!clusterDeleting && cluster.DeletionProtection) {
      try {
        call([
          "rds",
          "modify-db-cluster",
          "--db-cluster-identifier",
          clusterId,
          "--no-deletion-protection",
          "--apply-immediately",
        ]);
      } catch (error) {
        if (!isAlreadyDeletingFault(error, INVALID_DB_CLUSTER_STATE_CODES, () => isClusterDeletingNow(clusterId))) {
          throw error;
        }
        clusterDeleting = true;
        ensureFinalSnapshotForDeletingCluster(clusterId);
      }
    }

    const members = (cluster.DBClusterMembers ?? []).map((m) => m.DBInstanceIdentifier).filter(Boolean);
    for (const instanceId of members) {
      const instDesc = ignoreSyncNotFound(() =>
        call(["rds", "describe-db-instances", "--db-instance-identifier", instanceId]),
      );
      const instance = instDesc?.DBInstances?.[0];
      if (!instance) continue;
      if (String(instance.DBInstanceStatus ?? "").toLowerCase() === "deleting") continue;
      try {
        call([
          "rds",
          "delete-db-instance",
          "--db-instance-identifier",
          instanceId,
          "--skip-final-snapshot",
        ]);
      } catch (error) {
        if (!isAlreadyDeletingFault(error, INVALID_DB_INSTANCE_STATE_CODES, () => isInstanceDeletingNow(instanceId))) {
          throw error;
        }
      }
    }

    for (const instanceId of members) {
      await waitUntilAbsent(
        async () => {
          try {
            const out = call(["rds", "describe-db-instances", "--db-instance-identifier", instanceId]);
            return (out?.DBInstances?.length ?? 0) > 0;
          } catch (error) {
            if (isNotFound(error)) return false;
            throw error;
          }
        },
        `RDS DB instance ${instanceId}`,
        deps,
      );
    }

    if (!clusterDeleting) {
      const deleteArgs = ["rds", "delete-db-cluster", "--db-cluster-identifier", clusterId];
      if (finalSnapshotId) {
        deleteArgs.push("--final-snapshot-identifier", finalSnapshotId);
      } else if (skipFinalSnapshot) {
        deleteArgs.push("--skip-final-snapshot");
      }
      try {
        call(deleteArgs);
      } catch (error) {
        if (!isAlreadyDeletingFault(error, INVALID_DB_CLUSTER_STATE_CODES, () => isClusterDeletingNow(clusterId))) {
          throw error;
        }
        ensureFinalSnapshotForDeletingCluster(clusterId);
      }
    }

    await waitUntilAbsent(
      async () => {
        try {
          const out = call(["rds", "describe-db-clusters", "--db-cluster-identifier", clusterId]);
          return (out?.DBClusters?.length ?? 0) > 0;
        } catch (error) {
          if (isNotFound(error)) return false;
          throw error;
        }
      },
      `RDS DB cluster ${clusterId}`,
      deps,
    );
  }
}

function isEfsEni(eni) {
  const desc = String(eni?.Description ?? "");
  return (
    String(eni?.InterfaceType ?? "") === "efs" ||
    desc.includes("EFSMountTarget") ||
    desc.includes("EFS mount target")
  );
}

function isPreStackEni(eni) {
  if (isEfsEni(eni)) return false;
  const desc = String(eni?.Description ?? "");
  const requester = String(eni?.RequesterId ?? "");
  return (
    ["RDSNetworkInterface", "Lambda"].some((marker) => desc.includes(marker)) ||
    desc.startsWith("arn:aws:ecs:") ||
    requester.toLowerCase().includes("ecs")
  );
}

async function waitEnisReleased(call, vpcIds, deps, { mode = "pre-stack" } = {}) {
  const matcher = mode === "efs" ? isEfsEni : isPreStackEni;
  for (const vpcId of vpcIds) {
    await waitUntilAbsent(
      async () => {
        const out = ignoreSyncNotFound(() =>
          call([
            "ec2",
            "describe-network-interfaces",
            "--filters",
            `Name=vpc-id,Values=${vpcId}`,
          ]),
        );
        const enis = (out?.NetworkInterfaces ?? []).filter(matcher);
        return enis.length > 0;
      },
      mode === "efs" ? `VPC ${vpcId} EFS network interfaces` : `VPC ${vpcId} network interfaces`,
      deps,
    );
  }
}

function isTransientRoleError(error) {
  if (!error) return false;
  if (error.awsCode && !["ValidationError", "AccessDenied", "AccessDeniedException"].includes(error.awsCode)) {
    return false;
  }
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  return /role .* is invalid|cannot be assumed|not authorized to perform: sts:AssumeRole/i.test(text);
}

async function createTempDeletionRole(call, { account, partition, sleep, rolePropagateDelayMs = 5000 }, onCreated) {
  const roleName = `mar-uninstall-cfn-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`;
  const trustPolicy = JSON.stringify({
    Version: "2012-10-17",
    Statement: [
      {
        Effect: "Allow",
        Principal: { Service: "cloudformation.amazonaws.com" },
        Action: "sts:AssumeRole",
      },
    ],
  });
  const created = call([
    "iam",
    "create-role",
    "--role-name",
    roleName,
    "--assume-role-policy-document",
    trustPolicy,
    "--description",
    "Temporary role for MAR CloudFormation stack deletion",
  ]);
  onCreated(roleName);
  const inlinePolicy = JSON.stringify({
    Version: "2012-10-17",
    Statement: [
      {
        Effect: "Allow",
        Action: "*",
        Resource: "*",
      },
    ],
  });
  call([
    "iam",
    "put-role-policy",
    "--role-name",
    roleName,
    "--policy-name",
    "MarUninstallCloudFormationDelete",
    "--policy-document",
    inlinePolicy,
  ]);
  await sleep(rolePropagateDelayMs);
  return created?.Role?.Arn ?? `arn:${partition}:iam::${account}:role/${roleName}`;
}

function extractAlarmName(physicalResourceId) {
  if (!physicalResourceId) return "";
  const marker = ":alarm:";
  const idx = physicalResourceId.lastIndexOf(marker);
  return idx >= 0 ? physicalResourceId.slice(idx + marker.length) : physicalResourceId;
}

function deleteAlarms(call, alarmNames) {
  const unique = Array.from(new Set(alarmNames.map(extractAlarmName).filter(Boolean)));
  for (let i = 0; i < unique.length; i += 100) {
    const batch = unique.slice(i, i + 100);
    if (batch.length > 0) {
      ignoreSyncNotFound(() => call(["cloudwatch", "delete-alarms", "--alarm-names", ...batch]));
    }
  }
}

async function invokeDeleteStack(call, stackName, roleArn, extraArgs, deps) {
  const args = ["cloudformation", "delete-stack", "--stack-name", stackName];
  if (roleArn) args.push("--role-arn", roleArn);
  if (extraArgs.length > 0) args.push(...extraArgs);
  const maxAttempts = roleArn ? (deps.maxRolePropagateAttempts ?? 6) : 1;
  const delayMs = deps.rolePropagateDelayMs ?? 5000;
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    try {
      call(args);
      return true;
    } catch (error) {
      if (isNotFound(error)) return false;
      if (roleArn && attempt + 1 < maxAttempts && isTransientRoleError(error)) {
        await deps.sleep(delayMs);
        continue;
      }
      throw error;
    }
  }
  return true;
}

async function deleteStack(call, stackName, snapshot, roleArn, deps) {
  if (!snapshot?.exists) return;
  const skippedAlarmNames = (snapshot.resources ?? [])
    .filter(
      (r) =>
        r.ResourceType === "AWS::CloudWatch::Alarm" &&
        r.ResourceStatus === "DELETE_SKIPPED" &&
        r.PhysicalResourceId,
    )
    .map((r) => r.PhysicalResourceId);
  if (skippedAlarmNames.length > 0) {
    deleteAlarms(call, skippedAlarmNames);
  }
  let initialStatus = snapshot?.stack?.StackStatus ?? "";
  try {
    const currentStack = describeStackSafe(call, stackName);
    if (!currentStack || currentStack.StackStatus === "DELETE_COMPLETE") return;
    if (currentStack.StackStatus) {
      initialStatus = currentStack.StackStatus;
    }
  } catch (error) {
    if (isNotFound(error)) return;
    throw error;
  }
  const initiated = await invokeDeleteStack(call, stackName, roleArn, [], deps);
  if (!initiated) return;
  try {
    await waitStackDeleted(call, stackName, initialStatus, deps);
  } catch (error) {
    if (error?.stackStatus !== "DELETE_FAILED") {
      throw error;
    }
    let resources = [];
    try {
      resources = listStackResourcesSafe(call, stackName);
    } catch (listError) {
      if (isNotFound(listError)) return;
      throw error;
    }
    const failedResources = resources.filter((r) => r.ResourceStatus === "DELETE_FAILED");
    const detailText = failedResources
      .map(
        (r) =>
          `${r.LogicalResourceId ?? "unknown"} (${r.ResourceType ?? "unknown"}): ${r.ResourceStatusReason ?? "DELETE_FAILED"}`,
      )
      .join("; ");
    if (
      failedResources.length === 0 ||
      !failedResources.every((r) => r.ResourceType === "AWS::CloudWatch::Alarm")
    ) {
      throw new Error(
        detailText ? `Stack ${stackName} entered DELETE_FAILED: ${detailText}` : error.message,
      );
    }
    const retainLogicalIds = failedResources.map((r) => r.LogicalResourceId).filter(Boolean);
    if (retainLogicalIds.length === 0) {
      throw new Error(
        detailText ? `Stack ${stackName} entered DELETE_FAILED: ${detailText}` : error.message,
      );
    }
    const snapshotAlarmByLogicalId = new Map(
      byType(snapshot.resources ?? [], "AWS::CloudWatch::Alarm").map((r) => [r.logicalId, r.physicalId]),
    );
    const newlySkippedAlarmNames = resources
      .filter(
        (r) =>
          r.ResourceType === "AWS::CloudWatch::Alarm" &&
          r.ResourceStatus === "DELETE_SKIPPED",
      )
      .map(
        (r) =>
          r.PhysicalResourceId || snapshotAlarmByLogicalId.get(r.LogicalResourceId) || "",
      );
    const alarmNames = [
      ...failedResources.map(
        (r) => r.PhysicalResourceId || snapshotAlarmByLogicalId.get(r.LogicalResourceId) || "",
      ),
      ...newlySkippedAlarmNames,
    ];
    if (deps.log) {
      deps.log(
        JSON.stringify(
          {
            action: "retain-failed-alarms",
            stack: stackName,
            logicalIds: retainLogicalIds,
          },
          null,
          2,
        ),
      );
    }
    // Delete the alarms before --retain-resources removes the stack so an
    // alarm-deletion failure leaves the stack intact and retryable.
    deleteAlarms(call, alarmNames);
    const retried = await invokeDeleteStack(
      call,
      stackName,
      roleArn,
      ["--retain-resources", ...retainLogicalIds],
      deps,
    );
    if (retried) {
      try {
        await waitStackDeleted(call, stackName, "DELETE_FAILED", deps);
      } catch (retryError) {
        if (retryError?.stackStatus !== "DELETE_FAILED") {
          throw retryError;
        }
        let retryFailed = [];
        try {
          retryFailed = listStackResourcesSafe(call, stackName).filter(
            (r) => r.ResourceStatus === "DELETE_FAILED",
          );
        } catch (listErr) {
          if (isNotFound(listErr)) return;
          throw retryError;
        }
        const retryDetail = retryFailed
          .map(
            (r) =>
              `${r.LogicalResourceId ?? "unknown"} (${r.ResourceType ?? "unknown"}): ${r.ResourceStatusReason ?? "DELETE_FAILED"}`,
          )
          .join("; ");
        throw new Error(
          retryDetail
            ? `Stack ${stackName} entered DELETE_FAILED after --retain-resources: ${retryDetail}`
            : retryError.message,
        );
      }
    }
  }
}

function kmsKeyIdFromRef(ref) {
  const s = String(ref ?? "");
  if (!s) return "";
  const idx = s.lastIndexOf("/");
  return idx >= 0 ? s.slice(idx + 1) : s;
}

const MAR_PREUPDATE_UUID_VAULT_RE =
  /^mar-preupd(?:ate)?-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function isAwsAccessDenied(error) {
  if (!error) return false;
  if (error.awsCode && /AccessDenied/i.test(error.awsCode)) return true;
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  return /AccessDeniedException/i.test(text);
}

function isKmsAccessDenied(error) {
  return isAwsAccessDenied(error);
}

function isKmsInvalidKeyState(error) {
  if (!error) return false;
  if (error.awsCode && /^(NotFoundException|KMSInvalidStateException)$/i.test(error.awsCode)) {
    return true;
  }
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  return /(NotFoundException|KMSInvalidStateException)/i.test(text);
}

function isKmsSkippableKeyError(error) {
  return isKmsAccessDenied(error) || isKmsInvalidKeyState(error);
}

function isBackupNotFoundError(error) {
  if (!error) return false;
  if (error.awsCode && /^(ResourceNotFound|NotFound)/i.test(error.awsCode)) return true;
  const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
  return /(ResourceNotFoundException|not found)/i.test(text);
}

function listAllBackupTags(call, resourceArn) {
  const tags = {};
  if (!resourceArn) return { tags, accessDenied: false, notFound: false };
  let nextToken;
  do {
    const args = ["backup", "list-tags", "--resource-arn", resourceArn];
    if (nextToken) args.push("--next-token", nextToken);
    let out;
    try {
      out = ignoreSyncNotFound(() => call(args));
    } catch (error) {
      if (isBackupNotFoundError(error)) {
        return { tags: null, accessDenied: false, notFound: true };
      }
      if (isAwsAccessDenied(error)) {
        return { tags: null, accessDenied: true, notFound: false };
      }
      throw error;
    }
    if (!out) return { tags: null, accessDenied: false, notFound: true };
    Object.assign(tags, out.Tags ?? {});
    nextToken = out.NextToken;
  } while (nextToken);
  return { tags, accessDenied: false, notFound: false };
}

function listAllKmsResourceTags(call, keyRef) {
  const tags = [];
  let marker;
  do {
    const args = ["kms", "list-resource-tags", "--key-id", keyRef];
    if (marker) args.push("--marker", marker);
    let out;
    try {
      out = ignoreSyncNotFound(() => call(args));
    } catch (error) {
      if (isKmsInvalidKeyState(error)) {
        return { tags: null, accessDenied: false, notFoundOrInvalid: true };
      }
      if (isKmsAccessDenied(error)) {
        return { tags: null, accessDenied: true, notFoundOrInvalid: false };
      }
      throw error;
    }
    if (!out) return { tags: null, accessDenied: false, notFoundOrInvalid: true };
    for (const tag of out.Tags ?? []) {
      tags.push(tag);
    }
    marker = out.Truncated ? out.NextMarker : undefined;
  } while (marker);
  return { tags, accessDenied: false, notFoundOrInvalid: false };
}

function isLifecycleOwnedKeyTags(tags, lifecycleStackId) {
  if (!Array.isArray(tags)) return false;
  if (
    lifecycleStackId &&
    tags.some((t) => t?.TagKey === "aws:cloudformation:stack-id" && t?.TagValue === lifecycleStackId)
  ) {
    return true;
  }
  const matchesStackName = tags.some(
    (t) => t?.TagKey === "aws:cloudformation:stack-name" && t?.TagValue === STACKS.lifecycle,
  );
  const matchesLogicalId = tags.some(
    (t) => t?.TagKey === "aws:cloudformation:logical-id" && /^RecoveryKey/.test(t?.TagValue ?? ""),
  );
  return matchesStackName && matchesLogicalId;
}

function isBackupVaultNameForCurrentStack(name, stackUuid) {
  return Boolean(stackUuid) && (name === `mar-preupdate-${stackUuid}` || name === `mar-preupd-${stackUuid}`);
}

function hasConflictingKeyTags(tags, lifecycleStackId) {
  if (!Array.isArray(tags)) return false;
  const stackNameTag = tags.find((t) => t?.TagKey === "aws:cloudformation:stack-name")?.TagValue;
  for (const tag of tags) {
    const key = tag?.TagKey;
    const value = tag?.TagValue;
    if (!key) continue;
    if (key === "aws:cloudformation:stack-id") {
      if (lifecycleStackId && value !== lifecycleStackId) return true;
      if (!lifecycleStackId && stackNameTag !== STACKS.lifecycle) return true;
    } else if (key === "aws:cloudformation:stack-name") {
      if (value !== STACKS.lifecycle) return true;
    } else if (key === "aws:cloudformation:logical-id") {
      if (!/^RecoveryKey/.test(String(value ?? ""))) return true;
    }
  }
  return false;
}

function isLifecycleOwnedVaultTags(tags, lifecycleStackId) {
  if (!tags || typeof tags !== "object") return false;
  if (lifecycleStackId && tags["aws:cloudformation:stack-id"] === lifecycleStackId) {
    return true;
  }
  return (
    tags["aws:cloudformation:stack-name"] === STACKS.lifecycle &&
    /^PreUpdateVault/.test(tags["aws:cloudformation:logical-id"] ?? "")
  );
}

function hasConflictingVaultTags(tags, lifecycleStackId) {
  if (!tags || typeof tags !== "object") return false;
  for (const [key, value] of Object.entries(tags)) {
    if (key === "aws:cloudformation:stack-id") {
      if (lifecycleStackId && value !== lifecycleStackId) return true;
      if (!lifecycleStackId && tags["aws:cloudformation:stack-name"] !== STACKS.lifecycle) return true;
    } else if (key === "aws:cloudformation:stack-name") {
      if (value !== STACKS.lifecycle) return true;
    } else if (key === "aws:cloudformation:logical-id") {
      if (!/^PreUpdateVault/.test(String(value ?? ""))) return true;
    }
  }
  return false;
}

function discoverLifecycleOrphans(call, lifecycleSnapshot) {
  const lifecycleStackId = lifecycleSnapshot?.stack?.StackId ?? "";
  const stackUuid = lifecycleStackId.split("/")[2] ?? "";
  const stackResources = lifecycleSnapshot?.resources ?? [];
  const stackVaults = byType(stackResources, "AWS::Backup::BackupVault").map((r) => r.physicalId);
  const stackKeyIds = byType(stackResources, "AWS::KMS::Key").map((r) => r.physicalId);

  const vaultSet = new Set(stackVaults);
  const candidateStackVaults = stackUuid
    ? [`mar-preupdate-${stackUuid}`, `mar-preupd-${stackUuid}`]
    : [];
  const vaultKeySources = new Map();
  const blockedOrphans = [];
  const unverifiedOrphans = [];
  const recordVaultKey = (keyArn, vaultName) => {
    if (keyArn && !vaultKeySources.has(keyArn)) {
      vaultKeySources.set(keyArn, vaultName);
    }
  };

  const listedVaults = [];
  const listedVaultNames = new Set();
  let vaultToken;
  do {
    const args = ["backup", "list-backup-vaults"];
    if (vaultToken) args.push("--next-token", vaultToken);
    const out = ignoreSyncNotFound(() => call(args));
    if (!out) break;
    for (const v of out.BackupVaultList ?? []) {
      const name = v?.BackupVaultName;
      if (!name) continue;
      listedVaultNames.add(name);
      listedVaults.push(v);
    }
    vaultToken = out.NextToken;
  } while (vaultToken);

  for (const candidateName of candidateStackVaults) {
    if (vaultSet.has(candidateName)) continue;
    let desc;
    try {
      desc = ignoreSyncNotFound(
        () => call(["backup", "describe-backup-vault", "--backup-vault-name", candidateName]),
        /not found/i,
      );
    } catch (error) {
      if (isAwsAccessDenied(error)) {
        if (listedVaultNames.has(candidateName)) {
          blockedOrphans.push(
            `Backup vault ${candidateName}: AccessDenied describing stack candidate backup vault`,
          );
        }
        continue;
      }
      throw error;
    }
    if (desc) {
      vaultSet.add(candidateName);
      recordVaultKey(desc.EncryptionKeyArn, candidateName);
    }
  }

  for (const v of listedVaults) {
    const name = v?.BackupVaultName;
    if (!name || !/^mar-preupd(?:ate)?-/.test(name)) continue;
    if (vaultSet.has(name)) {
      recordVaultKey(v.EncryptionKeyArn, name);
      continue;
    }
    if (!v.BackupVaultArn) continue;
    const isCurrentStackCandidate = isBackupVaultNameForCurrentStack(name, stackUuid);
    const tagResult = listAllBackupTags(call, v.BackupVaultArn);
    if (tagResult.notFound) continue;
    if (tagResult.accessDenied) {
      if (isCurrentStackCandidate || MAR_PREUPDATE_UUID_VAULT_RE.test(name)) {
        blockedOrphans.push(
          `Backup vault ${name} (${v.BackupVaultArn}): AccessDenied listing backup tags`,
        );
      }
      continue;
    }
    if (isLifecycleOwnedVaultTags(tagResult.tags, lifecycleStackId)) {
      vaultSet.add(name);
      recordVaultKey(v.EncryptionKeyArn, name);
      continue;
    }
    if (isCurrentStackCandidate && !hasConflictingVaultTags(tagResult.tags, lifecycleStackId)) {
      vaultSet.add(name);
      recordVaultKey(v.EncryptionKeyArn, name);
      continue;
    }
    if (
      MAR_PREUPDATE_UUID_VAULT_RE.test(name) &&
      !hasConflictingVaultTags(tagResult.tags, lifecycleStackId)
    ) {
      unverifiedOrphans.push(
        `Backup vault ${name} (${v.BackupVaultArn}): missing CloudFormation ownership tags; skipped deletion`,
      );
    }
  }

  for (const vaultName of Array.from(vaultSet)) {
    let desc;
    try {
      desc = ignoreSyncNotFound(
        () => call(["backup", "describe-backup-vault", "--backup-vault-name", vaultName]),
        /not found/i,
      );
    } catch (error) {
      if (isAwsAccessDenied(error)) {
        vaultSet.delete(vaultName);
        blockedOrphans.push(
          `Backup vault ${vaultName}: AccessDenied describing backup vault`,
        );
        continue;
      }
      throw error;
    }
    recordVaultKey(desc?.EncryptionKeyArn, vaultName);
  }

  const seenKeyIds = new Set(stackKeyIds.map(kmsKeyIdFromRef).filter(Boolean));
  const extraKmsKeys = [];
  const describeActiveCustomerKey = (ref) => {
    const normalized = kmsKeyIdFromRef(ref);
    if (!normalized || seenKeyIds.has(normalized)) {
      return { meta: null, accessDenied: false };
    }
    let desc;
    try {
      desc = ignoreSyncNotFound(
        () => call(["kms", "describe-key", "--key-id", ref]),
        /NotFoundException/i,
      );
    } catch (error) {
      if (isKmsAccessDenied(error)) {
        seenKeyIds.add(normalized);
        return { meta: null, accessDenied: true };
      }
      if (isKmsInvalidKeyState(error)) {
        return { meta: null, accessDenied: false };
      }
      throw error;
    }
    const meta = desc?.KeyMetadata;
    if (!meta) return { meta: null, accessDenied: false };
    if (meta.KeyManager && meta.KeyManager !== "CUSTOMER") {
      seenKeyIds.add(normalized);
      return { meta: null, accessDenied: false };
    }
    if (meta.KeyState === "PendingDeletion") {
      seenKeyIds.add(normalized);
      return { meta: null, accessDenied: false };
    }
    return { meta, accessDenied: false };
  };
  const addIfLifecycleOwnedActiveKey = (ref, { ownedVaultName } = {}) => {
    const normalized = kmsKeyIdFromRef(ref);
    const keyDesc = describeActiveCustomerKey(ref);
    if (keyDesc.accessDenied) {
      if (ownedVaultName) {
        blockedOrphans.push(
          `KMS key ${normalized || ref} (encryption key of backup vault ${ownedVaultName}): AccessDenied describing KMS key`,
        );
      }
      return;
    }
    const meta = keyDesc.meta;
    if (!meta) return;
    seenKeyIds.add(normalized);
    const tagResult = listAllKmsResourceTags(call, meta.KeyId || ref);
    if (tagResult.notFoundOrInvalid) return;
    if (tagResult.accessDenied) {
      if (ownedVaultName) {
        blockedOrphans.push(
          `KMS key ${meta.KeyId || ref} (encryption key of backup vault ${ownedVaultName}): AccessDenied listing KMS resource tags`,
        );
      }
      return;
    }
    if (isLifecycleOwnedKeyTags(tagResult.tags, lifecycleStackId)) {
      extraKmsKeys.push(meta.KeyId || ref);
      return;
    }
    if (ownedVaultName && !hasConflictingKeyTags(tagResult.tags, lifecycleStackId)) {
      unverifiedOrphans.push(
        `KMS key ${meta.KeyId || ref} (encryption key of backup vault ${ownedVaultName}): missing CloudFormation ownership tags; skipped key deletion`,
      );
    }
  };

  for (const [keyArn, vaultName] of vaultKeySources.entries()) {
    addIfLifecycleOwnedActiveKey(keyArn, { ownedVaultName: vaultName });
  }

  if (lifecycleStackId) {
    let keyMarker;
    do {
      const args = ["kms", "list-keys"];
      if (keyMarker) args.push("--marker", keyMarker);
      let out;
      try {
        out = ignoreSyncNotFound(() => call(args));
      } catch (error) {
        if (isKmsAccessDenied(error)) break;
        throw error;
      }
      if (!out) break;
      for (const entry of out.Keys ?? []) {
        const keyId = entry?.KeyId;
        const normalized = kmsKeyIdFromRef(keyId);
        if (!keyId || seenKeyIds.has(normalized)) continue;
        addIfLifecycleOwnedActiveKey(keyId);
      }
      keyMarker = out.Truncated ? out.NextMarker : undefined;
    } while (keyMarker);
  }

  return {
    backupVaults: Array.from(vaultSet),
    kmsKeys: extraKmsKeys,
    blockedOrphans,
    unverifiedOrphans,
  };
}

// An unfinished ZIP move (docs/zip-lambda-migration.md) leaves functions that the
// lifecycle stack replaced and no longer lists.
function lifecycleFunctions(call) {
  return (call(["lambda", "list-functions"])?.Functions ?? [])
    // CloudFormation shortens the stack name in long function names.
    .filter((f) => f.FunctionName.startsWith("MultiAgentReviewerLifecyc"))
    .filter((f) => {
      const out = ignoreSyncNotFound(() => call(["lambda", "list-tags", "--resource", f.FunctionArn]));
      return out?.Tags?.["aws:cloudformation:stack-name"] === STACKS.lifecycle;
    })
    .map((f) => f.FunctionName);
}

function buildPlan({
  account,
  region,
  cleanupSetupOnly,
  snapshots,
  ssmParams,
  finalSnapshotId,
  skipFinalSnapshot,
  extraLifecycleBackupVaults = [],
  extraLifecycleKmsKeys = [],
  extraLifecycleLambdas = [],
  blockedLifecycleOrphans = [],
  unverifiedLifecycleOrphans = [],
}) {
  const setupResources = snapshots.setup.resources;
  const setupBuckets = byType(setupResources, "AWS::S3::Bucket").map((r) => r.physicalId);
  const setupRoles = Array.from(
    new Set([
      ...byType(setupResources, "AWS::IAM::Role").map((r) => r.physicalId),
      ...SETUP_FIXED_ROLES,
    ]),
  );
  const setupLambdas = byType(setupResources, "AWS::Lambda::Function").map((r) => r.physicalId);
  const setupMachines = Array.from(
    new Set([
      ...byType(setupResources, "AWS::StepFunctions::StateMachine").map((r) => r.physicalId),
    ]),
  );

  const preservedSsm = ssmParams.filter(
    (name) =>
      name.startsWith(`${SSM_PREFIX}/setup/`) ||
      name.startsWith(`${SSM_PREFIX}/license/`),
  );
  const deletedSsm = cleanupSetupOnly ? [] : ssmParams;

  const plan = {
    mode: cleanupSetupOnly ? "cleanup-setup-only" : "full",
    account,
    region,
    stacks: cleanupSetupOnly ? [STACKS.setup] : [STACKS.setup, STACKS.app, STACKS.lifecycle, STACKS.assets],
    setup: {
      stackExists: snapshots.setup.exists,
      rule: SETUP_RULE,
      project: SETUP_PROJECT,
      workflow: SETUP_WORKFLOW,
      buckets: setupBuckets,
      roles: setupRoles,
      lambdas: setupLambdas,
      machines: setupMachines,
    },
    ssm: {
      preserved: cleanupSetupOnly ? preservedSsm : [],
      deleted: deletedSsm,
    },
  };

  if (!cleanupSetupOnly) {
    const appResources = snapshots.app.resources;
    const lifecycleResources = snapshots.lifecycle.resources;
    const assetsResources = snapshots.assets.resources;
    plan.application = {
      stackExists: snapshots.app.exists,
      subnetGroups: byType(appResources, "AWS::RDS::DBSubnetGroup").map((r) => r.physicalId),
      clusters: byType(appResources, "AWS::RDS::DBCluster").map((r) => r.physicalId),
      vpcs: byType(appResources, "AWS::EC2::VPC").map((r) => r.physicalId),
      efs: byType(appResources, "AWS::EFS::FileSystem").map((r) => r.physicalId),
      backupVaults: byType(appResources, "AWS::Backup::BackupVault").map((r) => r.physicalId),
      secrets: byType(appResources, "AWS::SecretsManager::Secret").map((r) => r.physicalId),
      queues: byType(appResources, "AWS::SQS::Queue").map((r) => r.physicalId),
      tables: byType(appResources, "AWS::DynamoDB::Table").map((r) => r.physicalId),
      machines: byType(appResources, "AWS::StepFunctions::StateMachine").map((r) => r.physicalId),
      ecsClusters: byType(appResources, "AWS::ECS::Cluster").map((r) => r.physicalId),
      alarms: byType(appResources, "AWS::CloudWatch::Alarm").map((r) => r.physicalId),
      logGroups: byType(appResources, "AWS::Logs::LogGroup").map((r) => r.physicalId),
      auroraFinalSnapshot: finalSnapshotId ? `final-snapshot:${finalSnapshotId}` : skipFinalSnapshot ? "skip-final-snapshot" : "unspecified",
    };
    plan.lifecycle = {
      stackExists: snapshots.lifecycle.exists,
      project: LIFECYCLE_PROJECT,
      workflow: LIFECYCLE_WORKFLOW,
      tables: Array.from(
        new Set([
          ...byType(lifecycleResources, "AWS::DynamoDB::Table").map((r) => r.physicalId),
          LIFECYCLE_TABLE,
        ]),
      ),
      buckets: byType(lifecycleResources, "AWS::S3::Bucket").map((r) => r.physicalId),
      backupVaults: Array.from(
        new Set([
          ...byType(lifecycleResources, "AWS::Backup::BackupVault").map((r) => r.physicalId),
          ...extraLifecycleBackupVaults,
        ]),
      ),
      kmsKeys: Array.from(
        new Set([
          ...byType(lifecycleResources, "AWS::KMS::Key").map((r) => r.physicalId),
          ...extraLifecycleKmsKeys,
        ]),
      ),
      blockedOrphans: blockedLifecycleOrphans,
      unverifiedOrphans: unverifiedLifecycleOrphans,
      lambdas: Array.from(
        new Set([
          ...byType(lifecycleResources, "AWS::Lambda::Function").map((r) => r.physicalId),
          ...extraLifecycleLambdas,
        ]),
      ),
      alarms: byType(lifecycleResources, "AWS::CloudWatch::Alarm").map((r) => r.physicalId),
      logGroups: Array.from(
        new Set([
          ...byType(lifecycleResources, "AWS::Logs::LogGroup").map((r) => r.physicalId),
          `/aws/codebuild/${LIFECYCLE_PROJECT}`,
        ]),
      ),
    };
    plan.assets = {
      stackExists: snapshots.assets.exists,
      buckets: byType(assetsResources, "AWS::S3::Bucket").map((r) => r.physicalId),
      backupVaults: byType(assetsResources, "AWS::Backup::BackupVault").map((r) => r.physicalId),
      // CDK's notification handler creates its default log group on first invocation.
      logGroups: byType(assetsResources, "AWS::Lambda::Function")
        .filter((r) => r.logicalId?.startsWith("BucketNotificationsHandler"))
        .map((r) => `/aws/lambda/${r.physicalId}`),
      repositories: byType(assetsResources, "AWS::ECR::Repository").map((r) => r.physicalId),
    };
  }

  return plan;
}

export async function uninstall(options, deps = {}) {
  const aws = deps.aws ?? awsCLI;
  const sleep = deps.sleep ?? defaultSleep;
  const log = deps.log ?? ((msg) => console.log(msg));
  const call = (args) => aws(args, { region: options.region, profile: options.profile });
  const waitOpts = {
    sleep,
    log,
    maxAttempts: deps.maxWaitAttempts ?? 60,
    intervalMs: deps.waitIntervalMs ?? 5000,
    preDeleteGraceAttempts: deps.preDeleteGraceAttempts ?? 6,
    maxRolePropagateAttempts: deps.maxRolePropagateAttempts ?? 6,
    rolePropagateDelayMs: deps.rolePropagateDelayMs ?? 5000,
  };

  const identity = call(["sts", "get-caller-identity"]);
  const account = identity?.Account;
  if (!account) throw new Error("Could not determine AWS account ID from sts get-caller-identity");
  const partition = String(identity?.Arn ?? "").split(":")[1] || "aws";
  if (options.account && account !== options.account) {
    throw new Error(`Connected AWS account ${account} does not match expected --account ${options.account}`);
  }

  const snapshots = {
    setup: snapshotStack(call, STACKS.setup),
    app: options.cleanupSetupOnly ? { exists: false, stack: null, resources: [] } : snapshotStack(call, STACKS.app),
    lifecycle: options.cleanupSetupOnly ? { exists: false, stack: null, resources: [] } : snapshotStack(call, STACKS.lifecycle),
    assets: options.cleanupSetupOnly ? { exists: false, stack: null, resources: [] } : snapshotStack(call, STACKS.assets),
  };
  const ssmParams = listSsmParameters(call, SSM_PREFIX);
  const lifecycleOrphans = options.cleanupSetupOnly
    ? { backupVaults: [], kmsKeys: [], blockedOrphans: [], unverifiedOrphans: [] }
    : discoverLifecycleOrphans(call, snapshots.lifecycle);
  const plan = buildPlan({
    account,
    region: options.region,
    cleanupSetupOnly: options.cleanupSetupOnly,
    snapshots,
    ssmParams,
    finalSnapshotId: options.finalSnapshotId,
    skipFinalSnapshot: options.skipFinalSnapshot,
    extraLifecycleBackupVaults: lifecycleOrphans.backupVaults,
    extraLifecycleKmsKeys: lifecycleOrphans.kmsKeys,
    extraLifecycleLambdas: options.cleanupSetupOnly ? [] : lifecycleFunctions(call),
    blockedLifecycleOrphans: lifecycleOrphans.blockedOrphans,
    unverifiedLifecycleOrphans: lifecycleOrphans.unverifiedOrphans,
  });

  if (options.mode === "plan") {
    log(JSON.stringify({ action: "plan", plan }, null, 2));
    return plan;
  }

  if (
    !options.cleanupSetupOnly &&
    plan.application.clusters.length > 0 &&
    !options.finalSnapshotId &&
    !options.skipFinalSnapshot
  ) {
    throw new Error(
      "Aurora DB clusters exist; specify either --final-snapshot-id <id> or --skip-final-snapshot with --execute",
    );
  }

  if (!options.cleanupSetupOnly && (plan.lifecycle.blockedOrphans ?? []).length > 0) {
    throw new Error(plan.lifecycle.blockedOrphans.join("; "));
  }

  const targetedSnapshots = options.cleanupSetupOnly
    ? [snapshots.setup]
    : [snapshots.setup, snapshots.app, snapshots.lifecycle, snapshots.assets];
  const needsDeletionRole = !options.roleArn && targetedSnapshots.some((s) => s.exists && Boolean(s.stack?.RoleARN));

  const failures = [];
  const retainedLockedBuckets = [];
  const handleBucket = (bucket) => {
    try {
      const result = emptyAndDeleteBucket(call, bucket);
      if (result && !result.deleted) {
        retainedLockedBuckets.push({
          bucket: result.bucket,
          errorCount: result.errorCount,
          message: result.message,
        });
        failures.push(result.message);
        log(JSON.stringify({ action: "warning", bucket: result.bucket, message: result.message }, null, 2));
      }
    } catch (error) {
      const message = error?.message ?? String(error);
      failures.push(message);
      log(JSON.stringify({ action: "warning", bucket, message }, null, 2));
    }
  };

  let tempRoleName = null;
  let deletionRoleArn = options.roleArn;
  let primaryError = null;
  let cleanupError = null;

  const roleArnFor = (snapshot) => options.roleArn || (snapshot.stack?.RoleARN ? deletionRoleArn : undefined);

  try {
    if (needsDeletionRole) {
      deletionRoleArn = await createTempDeletionRole(
        call,
        {
          account,
          partition,
          sleep,
          rolePropagateDelayMs: waitOpts.rolePropagateDelayMs,
        },
        (name) => {
          tempRoleName = name;
        },
      );
    }

    // 1. Stop running work.
    ignoreSyncNotFound(() => call(["events", "disable-rule", "--name", SETUP_RULE]));
    for (const r of byType(snapshots.setup.resources, "AWS::Lambda::Function")) {
      if (r.logicalId === "StatusReporter") {
        ignoreSyncNotFound(() =>
          call([
            "lambda",
            "put-function-concurrency",
            "--function-name",
            r.physicalId,
            "--reserved-concurrent-executions",
            "0",
          ]),
        );
      }
    }
    const setupMachineArns = plan.setup.machines.length
      ? plan.setup.machines
      : [`arn:aws:states:${options.region}:${account}:stateMachine:${SETUP_WORKFLOW}`];
    for (const arn of setupMachineArns) stopStateMachineExecutions(call, arn);
    stopCodeBuildBuilds(call, SETUP_PROJECT);

    if (!options.cleanupSetupOnly) {
      stopCodeBuildBuilds(call, LIFECYCLE_PROJECT);
      for (const arn of [
        ...byType(snapshots.lifecycle.resources, "AWS::StepFunctions::StateMachine").map((r) => r.physicalId),
        `arn:aws:states:${options.region}:${account}:stateMachine:${LIFECYCLE_WORKFLOW}`,
      ]) {
        stopStateMachineExecutions(call, arn);
      }
      for (const arn of plan.application.machines) stopStateMachineExecutions(call, arn);
      for (const cluster of plan.application.ecsClusters) stopEcsTasks(call, cluster);
    }

    // 2. Delete MultiAgentReviewerSetup stack + retained setup resources (preserving setup/* & license/* SSM).
    await deleteStack(call, STACKS.setup, snapshots.setup, roleArnFor(snapshots.setup), waitOpts);
    for (const bucket of plan.setup.buckets) handleBucket(bucket);
    for (const role of plan.setup.roles) deleteRole(call, role);
    for (const arn of setupMachineArns) {
      ignoreSyncNotFound(() => call(["stepfunctions", "delete-state-machine", "--state-machine-arn", arn]));
    }
    ignoreSyncNotFound(() => call(["codebuild", "delete-project", "--name", SETUP_PROJECT]));
    deleteEventRule(call, SETUP_RULE);
    for (const fn of plan.setup.lambdas) {
      ignoreSyncNotFound(() => call(["lambda", "delete-function-url-config", "--function-name", fn]));
      ignoreSyncNotFound(() => call(["lambda", "delete-function", "--function-name", fn]));
      ignoreSyncNotFound(() => call(["logs", "delete-log-group", "--log-group-name", `/aws/lambda/${fn}`]));
    }
    ignoreSyncNotFound(() =>
      call(["logs", "delete-log-group", "--log-group-name", `/aws/codebuild/${SETUP_PROJECT}`]),
    );

    if (!options.cleanupSetupOnly) {
      // 3. Aurora DeletionProtection removal, instance/cluster deletion & non-EFS ENI release before app stack deletion.
      if (plan.application.clusters.length > 0) {
        // Aurora writers can take over ten minutes to disappear. Use the RDS
        // waiter's half-minute cadence without slowing down other resources.
        await deleteAuroraClusters(call, plan.application.clusters, options, {
          ...waitOpts, intervalMs: deps.waitIntervalMs ?? 30000,
        });
      }
      for (const group of plan.application.subnetGroups) {
        ignoreSyncNotFound(() => call(["rds", "delete-db-subnet-group", "--db-subnet-group-name", group]));
      }
      if (plan.application.vpcs.length > 0 && (plan.application.clusters.length > 0 || snapshots.app.exists)) {
        await waitEnisReleased(call, plan.application.vpcs, waitOpts, { mode: "pre-stack" });
      }

      // 4. MultiAgentReviewer stack + retained application resources.
      await deleteStack(call, STACKS.app, snapshots.app, roleArnFor(snapshots.app), waitOpts);
      for (const fsId of plan.application.efs) {
        const mtOut = ignoreSyncNotFound(() =>
          call(["efs", "describe-mount-targets", "--file-system-id", fsId]),
        );
        const mtIds = (mtOut?.MountTargets ?? []).map((mt) => mt.MountTargetId).filter(Boolean);
        for (const mtId of mtIds) {
          ignoreSyncNotFound(() => call(["efs", "delete-mount-target", "--mount-target-id", mtId]));
        }
        if (mtIds.length > 0) {
          await waitUntilAbsent(
            async () => {
              const remaining = ignoreSyncNotFound(() =>
                call(["efs", "describe-mount-targets", "--file-system-id", fsId]),
              );
              return (remaining?.MountTargets?.length ?? 0) > 0;
            },
            `EFS mount targets for ${fsId}`,
            waitOpts,
          );
          if (plan.application.vpcs.length > 0) {
            await waitEnisReleased(call, plan.application.vpcs, waitOpts, { mode: "efs" });
          }
        }
        ignoreSyncNotFound(() => call(["efs", "delete-file-system", "--file-system-id", fsId]));
      }
      for (const vault of plan.application.backupVaults) await deleteBackupVault(call, vault, waitOpts);
      for (const secretId of plan.application.secrets) {
        ignoreSyncNotFound(() =>
          call([
            "secretsmanager",
            "delete-secret",
            "--secret-id",
            secretId,
            "--force-delete-without-recovery",
          ]),
        );
      }
      for (const queueUrl of plan.application.queues) {
        ignoreSyncNotFound(() => call(["sqs", "delete-queue", "--queue-url", queueUrl]));
      }
      for (const table of plan.application.tables) {
        ignoreSyncNotFound(() => call(["dynamodb", "delete-table", "--table-name", table]));
      }
      for (const group of plan.application.logGroups) {
        ignoreSyncNotFound(() => call(["logs", "delete-log-group", "--log-group-name", group]));
      }

      // 5. MultiAgentReviewerLifecycle stack + retained lifecycle resources.
      await deleteStack(call, STACKS.lifecycle, snapshots.lifecycle, roleArnFor(snapshots.lifecycle), waitOpts);
      for (const table of plan.lifecycle.tables) {
        ignoreSyncNotFound(() => call(["dynamodb", "delete-table", "--table-name", table]));
      }
      for (const bucket of plan.lifecycle.buckets) handleBucket(bucket);
      for (const vault of plan.lifecycle.backupVaults) await deleteBackupVault(call, vault, waitOpts);
      for (const keyId of plan.lifecycle.kmsKeys) {
        ignoreSyncNotFound(
          () =>
            call([
              "kms",
              "schedule-key-deletion",
              "--key-id",
              keyId,
              "--pending-window-in-days",
              "7",
            ]),
          /pending deletion|KMSInvalidStateException/i,
        );
      }
      for (const fn of plan.lifecycle.lambdas) {
        ignoreSyncNotFound(() => call(["lambda", "delete-function", "--function-name", fn]));
      }
      for (const group of plan.lifecycle.logGroups) {
        ignoreSyncNotFound(() => call(["logs", "delete-log-group", "--log-group-name", group]));
      }

      // 6. MarAssets stack + retained asset resources (best-effort continuation on COMPLIANCE Object Lock).
      await deleteStack(call, STACKS.assets, snapshots.assets, roleArnFor(snapshots.assets), waitOpts);
      for (const group of plan.assets.logGroups) {
        ignoreSyncNotFound(() => call(["logs", "delete-log-group", "--log-group-name", group]));
      }
      for (const bucket of plan.assets.buckets) handleBucket(bucket);
      for (const vault of plan.assets.backupVaults) await deleteBackupVault(call, vault, waitOpts);
      for (const repo of plan.assets.repositories) {
        ignoreSyncNotFound(() =>
          call(["ecr", "delete-repository", "--repository-name", repo, "--force"]),
        );
      }

      // 7. Delete /multi-agent-reviewer/* SSM parameters.
      for (let i = 0; i < plan.ssm.deleted.length; i += 10) {
        const batch = plan.ssm.deleted.slice(i, i + 10);
        if (batch.length > 0) {
          call(["ssm", "delete-parameters", "--names", ...batch]);
        }
      }
    }
  } catch (error) {
    primaryError = error;
  } finally {
    if (tempRoleName) {
      try {
        deleteRole(call, tempRoleName);
      } catch (error) {
        cleanupError = error;
      }
    }
  }

  if (primaryError) {
    if (cleanupError) {
      log(JSON.stringify({ action: "warning", message: `Failed to delete temporary role ${tempRoleName}: ${cleanupError.message}` }, null, 2));
    }
    throw primaryError;
  }
  if (cleanupError) {
    failures.push(`Failed to delete temporary role ${tempRoleName}: ${cleanupError.message}`);
  }

  if (options.cleanupSetupOnly) {
    log(
      JSON.stringify(
        {
          action: "executed",
          mode: "cleanup-setup-only",
          preservedSsm: plan.ssm.preserved,
          retainedLockedBuckets,
        },
        null,
        2,
      ),
    );
  } else {
    log(
      JSON.stringify(
        {
          action: "executed",
          mode: "full",
          deletedSsmCount: plan.ssm.deleted.length,
          retainedLockedBuckets,
        },
        null,
        2,
      ),
    );
  }

  if (failures.length > 0) {
    throw new Error(failures.join("; "));
  }
  return plan;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const options = parseCliArgs(process.argv.slice(2));
  await uninstall(options);
}
