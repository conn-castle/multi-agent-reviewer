import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as efs from "aws-cdk-lib/aws-efs";
import * as iam from "aws-cdk-lib/aws-iam";
import * as logs from "aws-cdk-lib/aws-logs";
import * as rds from "aws-cdk-lib/aws-rds";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as secretsmanager from "aws-cdk-lib/aws-secretsmanager";
import * as ssm from "aws-cdk-lib/aws-ssm";
import { Construct } from "constructs";
import type { ImageTarget } from "./stack";

export interface StageTask {
  completionBroker?: string;
  definition: ecs.FargateTaskDefinition;
  securityGroup: ec2.ISecurityGroup;
  expectedImage?: string;
  imageDigest?: string;
  timeoutSeconds?: number;
}

// Matches deployment.Parameter in Go.
export const DEPLOYMENT_PARAMETER = "/multi-agent-reviewer/hosted/deployment";

export const REVIEW_RESULT = "runs/*/review/*/*/*/result.json.gz";
export const REVIEW_LAUNCH = "runs/*/review/*/*/*/evidence/launch/*.json";
export const REVIEW_RECONCILIATION_FAILURE =
  "runs/*/review/*/*/*/evidence/reconciliation-failures/*.json";

export function providerReviewPath(pattern: string, provider: string): string {
  return pattern.replace("runs/*/review/*/", `runs/*/review/${provider}/`);
}

export const REVIEW_WRITES = [REVIEW_RESULT, "runs/*/review/*/*/*/output/*.gz"];

export const NATIVE_SOURCE_OBJECTS = [REVIEW_RESULT, REVIEW_LAUNCH];

export const NORMALIZE_RESULT = "runs/*/normalize/*/*/result.json.gz";
export const CONSOLIDATE_RESULT = "runs/*/consolidate/*/result.json.gz";
export const NORMALIZE_LAUNCH = "runs/*/normalize/*/*/launch-evidence";
export const NORMALIZE_WRITES = [
  NORMALIZE_RESULT,
  "runs/*/normalize/*/*/output/??????.gz",
];
export const CONSOLIDATE_WRITES = [
  CONSOLIDATE_RESULT,
  "runs/*/consolidate/*/output/??????.gz",
];

// Branch status records orchestration failure at the canonical result key.
export const NORMALIZATION_FAILURE_OBJECTS = [
  NORMALIZE_LAUNCH,
  NORMALIZE_RESULT,
];

export const SNAPSHOT_OBJECT = "snapshots/*/*.tar.gz";
export const PREPARE_RESULT = "runs/*/prepare/result.json.gz";
export const PREPARED_RUN_OBJECTS = [PREPARE_RESULT, SNAPSHOT_OBJECT];
// The pull request as Prepare saw it, for the review recorder only.
export const PREPARE_DESCRIPTION = "runs/*/prepare/description.json";

// The objects Publish probes by exact key before reading.
export const PUBLISH_EXACT_OBJECTS = [
  PREPARE_RESULT,
  REVIEW_RESULT,
  NORMALIZE_RESULT,
  CONSOLIDATE_RESULT,
];
export const PUBLISH_RESULT = "runs/*/publish/*-*/result.json";

// Every object the Check reporter reads. Its ListBucket is conditioned
// to the same keys: an exact-key list probe distinguishes an absent object
// from denied access without enumerating unrelated keys.
export const RECOVERY_READS = [
  "runs/*/execution-input.json",
  "runs/*/recovery/*/execution-input.json",
  SNAPSHOT_OBJECT,
  "deployments/*.json",
];

export const REPORTING_READS = [
  "runs/*/admission.json",
  "runs/*/license-block/*.json",
  "runs/*/license-status.json",
  PREPARE_RESULT,
  ...NATIVE_SOURCE_OBJECTS,
  NORMALIZE_RESULT,
  NORMALIZE_LAUNCH,
  CONSOLIDATE_RESULT,
];

export const NORMALIZATION_STATUS_READS = [
  PREPARE_RESULT,
  ...NATIVE_SOURCE_OBJECTS,
  NORMALIZE_RESULT,
  NORMALIZE_LAUNCH,
];

// Highest zero-based review launch attempt: manifests.MaxLaunchAttempt and the
// provider-launch-evidence schema's launch_attempt maximum.
export const MAX_LAUNCH_ATTEMPT = 2;

export const NORMALIZATION_STATUSES = [
  "recorded",
  "failed",
  "skipped_native_failure",
] as const;

export function capitalize(value: string): string {
  return value.charAt(0).toUpperCase() + value.slice(1);
}

export function githubIdString(id: number): string {
  return cdk.Tokenization.stringifyNumber(id);
}

export interface TasksProps {
  vpc: ec2.Vpc;
  prepareSg: ec2.ISecurityGroup;
  modelSg: ec2.ISecurityGroup;
  publishSg: ec2.ISecurityGroup;
  bucket: s3.IBucket;
  authFs: efs.FileSystem;
  accessPoints: Record<
    "codex" | "antigravity" | "grok" | "muse",
    efs.AccessPoint
  >;
  aurora: rds.DatabaseCluster;
  githubKey: ssm.IStringParameter;
  claudeToken: ssm.IStringParameter;
  repository: ecr.IRepository;
  imageDigests: Record<ImageTarget, string>;
  githubAppId: number;
  githubInstallationId: number;
  canaryRepository?: string;
  droppedCapabilities: readonly string[];
}

export interface TaskResources {
  cluster: ecs.Cluster;
  taskImages: Map<ecs.TaskDefinition, ImageTarget>;
  trustedImage: ecs.ContainerImage;
  providerImages: Record<
    "codex" | "claude" | "antigravity" | "grok" | "muse",
    ecs.ContainerImage
  >;
  prepareTask: StageTask;
  reviewTasks: Record<string, StageTask>;
  normalizationTasks: Record<string, StageTask>;
  consolidationTasks: Record<string, StageTask>;
  normalizationTask: StageTask;
  consolidationTask: StageTask;
  canaryTasks?: {
    review: StageTask;
    reviewTasks: Record<string, StageTask>;
    normalization: StageTask;
    consolidation: StageTask;
  };
  publishTask: StageTask;
  authTasks: Record<string, StageTask>;
}

export function createTasks(
  scope: cdk.Stack,
  props: TasksProps,
): TaskResources {
  const cluster = new ecs.Cluster(scope, "Cluster", { vpc: props.vpc });

  // CDK's tag-or-digest helper treats unresolved parameters as tags. Bind the
  // digest URI explicitly, retaining the task execution role's pull grant.
  const taskImages = new Map<ecs.TaskDefinition, ImageTarget>();
  const image = (target: ImageTarget): ecs.ContainerImage => ({
    bind: (_scope, container) => {
      taskImages.set(container.taskDefinition, target);
      props.repository.grantPull(
        container.taskDefinition.obtainExecutionRole(),
      );
      return {
        imageName: props.repository.repositoryUriForDigest(
          props.imageDigests[target],
        ),
      };
    },
  });
  const trustedImage = image("trusted");
  const providerImages = {
    codex: image("codex"),
    claude: image("claude"),
    antigravity: image("antigravity"),
    grok: image("grok"),
    muse: image("muse"),
  };

  const prepareTask = trustedStage(
    scope,
    "PrepareTask",
    {
      cpu: 1024,
      memory: 2048,
      image: trustedImage,
      command: ["cloud-stage", "prepare"],
      securityGroup: props.prepareSg,
      bucket: props.bucket,
      githubKey: props.githubKey,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      s3VerifiedWrites: [...PREPARED_RUN_OBJECTS, PREPARE_DESCRIPTION],
      s3ReadPatterns: ["runs/*/execution-input.json"],
    },
    props.droppedCapabilities,
  );
  prepareTask.expectedImage = props.repository.repositoryUriForDigest(
    props.imageDigests.trusted,
  );

  const reviewReads = PREPARED_RUN_OBJECTS;

  const reviewTasks: Record<string, StageTask> = {};
  for (const provider of [
    "codex",
    "claude",
    "antigravity",
    "grok",
    "muse",
  ] as const) {
    reviewTasks[provider] = providerStage(
      scope,
      `${capitalize(provider)}ReviewTask`,
      {
        cpu: 1024,
        memory: provider === "claude" ? 4096 : 2048,
        image: providerImages[provider],
        command: ["cloud-stage", "review"],
        securityGroup: props.modelSg,
        bucket: props.bucket,
        s3ReadPatterns: reviewReads,
        s3CreatePatterns: REVIEW_WRITES.map((path) =>
          providerReviewPath(path, provider),
        ),
        authFs: props.authFs,
        accessPoint:
          provider === "claude"
            ? undefined
            : props.accessPoints[
                provider as "codex" | "antigravity" | "grok" | "muse"
              ],
        claudeToken: provider === "claude" ? props.claudeToken : undefined,
      },
      props.droppedCapabilities,
    );
    reviewTasks[provider].expectedImage =
      props.repository.repositoryUriForDigest(props.imageDigests[provider]);
    reviewTasks[provider].imageDigest = props.imageDigests[provider];
  }

  // Normalize and Consolidate read committed results and native evidence.
  const normalizationReads = [PREPARE_RESULT, ...NATIVE_SOURCE_OBJECTS];
  const consolidationReads = [
    "runs/*/recovery/*/execution-input.json",
    PREPARE_RESULT,
    "runs/*/execution-input.json",
    ...NATIVE_SOURCE_OBJECTS,
    NORMALIZE_RESULT,
    NORMALIZE_LAUNCH,
  ];
  const normalizationTasks: Record<string, StageTask> = {};
  const consolidationTasks: Record<string, StageTask> = {};
  for (const agent of [
    "codex",
    "claude",
    "antigravity",
    "grok",
    "muse",
  ] as const) {
    for (const [stage, reads, writes, targets] of [
      ["extract", normalizationReads, NORMALIZE_WRITES, normalizationTasks],
      ["normalize", consolidationReads, CONSOLIDATE_WRITES, consolidationTasks],
    ] as const) {
      const base = stage === "extract" ? "ExtractTask" : "NormalizeTask";
      const task = providerStage(
        scope,
        agent === "codex" ? base : `${capitalize(agent)}${base}`,
        {
          cpu: 512,
          memory: 2048,
          image: providerImages[agent],
          command: ["cloud-stage", stage],
          stageAgent: agent,
          securityGroup: props.modelSg,
          bucket: props.bucket,
          s3ReadPatterns: reads,
          s3CreatePatterns: writes,
          authFs: props.authFs,
          accessPoint:
            agent === "claude" ? undefined : props.accessPoints[agent],
          claudeToken: agent === "claude" ? props.claudeToken : undefined,
        },
        props.droppedCapabilities,
      );
      task.expectedImage = props.repository.repositoryUriForDigest(
        props.imageDigests[agent],
      );
      task.imageDigest = props.imageDigests[agent];
      targets[agent] = task;
    }
  }
  const normalizationTask = normalizationTasks.codex;
  const consolidationTask = consolidationTasks.codex;

  for (const task of Object.values(reviewTasks)) {
    grantExactListing(props.bucket, task.definition.taskRole, [
      PREPARE_RESULT,
      SNAPSHOT_OBJECT,
    ]);
  }
  // Exact-key probes distinguish missing stage results from denied access.
  for (const task of Object.values(normalizationTasks)) {
    grantExactListing(props.bucket, task.definition.taskRole, [
      PREPARE_RESULT,
      ...NATIVE_SOURCE_OBJECTS,
    ]);
  }
  for (const task of Object.values(consolidationTasks)) {
    grantExactListing(props.bucket, task.definition.taskRole, [
      PREPARE_RESULT,
      ...NATIVE_SOURCE_OBJECTS,
      NORMALIZE_RESULT,
      NORMALIZE_LAUNCH,
    ]);
  }

  let canaryTasks: TaskResources["canaryTasks"];
  if (props.canaryRepository !== undefined) {
    const fixtureReviewTask = trustedStage(
      scope,
      "FixtureReviewTask",
      {
        cpu: 256,
        memory: 512,
        image: trustedImage,
        command: ["cloud-stage", "review"],
        securityGroup: props.modelSg,
        bucket: props.bucket,
        s3ReadPatterns: reviewReads,
        s3CreatePatterns: [REVIEW_RESULT],
      },
      props.droppedCapabilities,
    );
    grantExactListing(props.bucket, fixtureReviewTask.definition.taskRole, [
      PREPARE_RESULT,
      SNAPSHOT_OBJECT,
    ]);
    const fixtureReviewTasks = Object.fromEntries(
      ["codex", "claude", "antigravity", "grok", "muse"].map((provider) => [
        provider,
        fixtureReviewTask,
      ]),
    );
    for (const task of Object.values(fixtureReviewTasks)) {
      task.expectedImage = props.repository.repositoryUriForDigest(
        props.imageDigests.trusted,
      );
      task.imageDigest = props.imageDigests.trusted;
    }
    const fixtureNormalizationTask = trustedStage(
      scope,
      "FixtureExtractTask",
      {
        cpu: 256,
        memory: 512,
        image: trustedImage,
        command: ["cloud-stage", "extract"],
        securityGroup: props.modelSg,
        bucket: props.bucket,
        s3ReadPatterns: normalizationReads,
        s3CreatePatterns: [NORMALIZE_RESULT],
      },
      props.droppedCapabilities,
    );
    fixtureNormalizationTask.expectedImage =
      props.repository.repositoryUriForDigest(props.imageDigests.trusted);
    const fixtureConsolidationTask = trustedStage(
      scope,
      "FixtureNormalizeTask",
      {
        cpu: 256,
        memory: 512,
        image: trustedImage,
        command: ["cloud-stage", "normalize"],
        securityGroup: props.modelSg,
        bucket: props.bucket,
        s3ReadPatterns: consolidationReads.filter(
          (p) => p !== "runs/*/recovery/*/execution-input.json",
        ),
        s3CreatePatterns: [CONSOLIDATE_RESULT],
      },
      props.droppedCapabilities,
    );
    fixtureConsolidationTask.expectedImage =
      props.repository.repositoryUriForDigest(props.imageDigests.trusted);
    grantExactListing(
      props.bucket,
      fixtureNormalizationTask.definition.taskRole,
      [PREPARE_RESULT, ...NATIVE_SOURCE_OBJECTS],
    );
    grantExactListing(
      props.bucket,
      fixtureConsolidationTask.definition.taskRole,
      [
        PREPARE_RESULT,
        ...NATIVE_SOURCE_OBJECTS,
        NORMALIZE_RESULT,
        NORMALIZE_LAUNCH,
      ],
    );
    canaryTasks = {
      review: fixtureReviewTask,
      reviewTasks: fixtureReviewTasks,
      normalization: fixtureNormalizationTask,
      consolidation: fixtureConsolidationTask,
    };
  }

  const publishTask = trustedStage(
    scope,
    "FinalizeTask",
    {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "finalize"],
      securityGroup: props.publishSg,
      bucket: props.bucket,
      githubKey: props.githubKey,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      s3ReadPatterns: ["runs/*"],
      databaseSecret: props.aurora.secret,
    },
    props.droppedCapabilities,
  );
  publishTask.definition.taskRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:PutObject"],
      resources: [props.bucket.arnForObjects(PUBLISH_RESULT)],
    }),
  );
  publishTask.expectedImage = props.repository.repositoryUriForDigest(
    props.imageDigests.trusted,
  );
  grantExactListing(
    props.bucket,
    publishTask.definition.taskRole,
    PUBLISH_EXACT_OBJECTS,
  );

  // Each provider mounts its shared credentials; all native session state is task-local.
  const authTasks: Record<string, StageTask> = {};
  for (const provider of [
    "codex",
    "claude",
    "antigravity",
    "grok",
    "muse",
  ] as const) {
    authTasks[provider] = providerStage(
      scope,
      `${capitalize(provider)}AuthTask`,
      {
        cpu: 512,
        memory: 1024,
        image: providerImages[provider],
        command: ["cloud-stage", "auth"],
        securityGroup: props.modelSg,
        authFs: provider === "claude" ? undefined : props.authFs,
        accessPoint:
          provider === "claude" ? undefined : props.accessPoints[provider],
        authHandoff: true,
      },
      props.droppedCapabilities,
    );
  }
  for (const task of Object.values(authTasks))
    task.definition.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:DescribeTasks"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
      }),
    );
  authTasks.claude.definition.taskRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["ssm:PutParameter", "ssm:DeleteParameter"],
      resources: [
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: "multi-agent-reviewer/claude/setup-token",
        }),
      ],
    }),
  );

  return {
    cluster,
    taskImages,
    trustedImage,
    providerImages,
    prepareTask,
    reviewTasks,
    normalizationTasks,
    consolidationTasks,
    normalizationTask,
    consolidationTask,
    canaryTasks,
    publishTask,
    authTasks,
  };
}

export function createLifecycleSQL(
  scope: cdk.Stack,
  props: {
    trustedImage: ecs.ContainerImage;
    publishSg: ec2.ISecurityGroup;
    aurora: rds.DatabaseCluster;
    historyReaderSecret: secretsmanager.Secret;
    lifecycleTable: string;
    lifecycleCache: string;
    lifecycleKey: string;
    activeLifecycleKey: string;
    hasLifecycleKey: cdk.CfnCondition;
    cluster: ecs.Cluster;
    vpc: ec2.Vpc;
    droppedCapabilities: readonly string[];
  },
) {
  const lifecycleSQL = trustedStage(
    scope,
    "LifecycleSQL",
    {
      image: props.trustedImage,
      cpu: 256,
      memory: 512,
      securityGroup: props.publishSg,
      command: ["lifecycle-sql"],
      databaseSecret: props.aurora.secret,
    },
    props.droppedCapabilities,
  );
  (lifecycleSQL.definition.node.defaultChild as ecs.CfnTaskDefinition).family =
    "multi-agent-reviewer-lifecycle-sql";
  const sqlContainer = lifecycleSQL.definition.defaultContainer!;
  sqlContainer.addSecret(
    "MAR_HISTORY_READER_SECRET",
    ecs.Secret.fromSecretsManager(props.historyReaderSecret),
  );
  for (const [name, value] of Object.entries({
    MAR_LIFECYCLE_TABLE: props.lifecycleTable,
    MAR_LIFECYCLE_CACHE: props.lifecycleCache,
    MAR_LIFECYCLE_KEY: props.activeLifecycleKey,
    MAR_AWS_ACCOUNT: scope.account,
  }))
    sqlContainer.addEnvironment(name, value);
  lifecycleSQL.definition.taskRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: [
        "dynamodb:GetItem",
        "dynamodb:Query",
        "dynamodb:TransactWriteItems",
      ],
      resources: [
        scope.formatArn({
          service: "dynamodb",
          resource: "table",
          resourceName: props.lifecycleTable,
        }),
      ],
    }),
  );
  lifecycleSQL.definition.taskRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:GetObject", "s3:PutObject"],
      resources: [
        `arn:${scope.partition}:s3:::${props.lifecycleCache}/initialization/*`,
      ],
    }),
  );
  const sqlKeyPolicy = new iam.Policy(scope, "LifecycleSQLLifecycleKeyPolicy", {
    roles: [lifecycleSQL.definition.taskRole],
    statements: [
      new iam.PolicyStatement({
        actions: ["kms:Encrypt", "kms:Decrypt", "kms:GenerateDataKey"],
        resources: [props.lifecycleKey],
      }),
    ],
  });
  const sqlKeyCfnPolicy = sqlKeyPolicy.node.defaultChild as iam.CfnPolicy;
  const nilKmsKeyArn = scope.formatArn({
    service: "kms",
    resource: "key",
    resourceName: "00000000-0000-0000-0000-000000000000",
  });
  sqlKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Effect",
    cdk.Fn.conditionIf(props.hasLifecycleKey.logicalId, "Allow", "Deny"),
  );
  sqlKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Resource",
    cdk.Fn.conditionIf(
      props.hasLifecycleKey.logicalId,
      props.lifecycleKey,
      nilKmsKeyArn,
    ),
  );
  (
    lifecycleSQL.definition.node.defaultChild as cdk.CfnResource
  ).addResourceDependency(sqlKeyCfnPolicy);
  const lifecycleSQLBinding = {
    Cluster: props.cluster.clusterArn,
    Definition: lifecycleSQL.definition.taskDefinitionArn,
    Subnets: props.vpc.publicSubnets.map((subnet) => subnet.subnetId),
    SecurityGroups: [props.publishSg.securityGroupId],
  };
  return { lifecycleSQL, lifecycleSQLBinding };
}

export interface TrustedOpts {
  cpu: number;
  memory: number;
  image: ecs.ContainerImage;
  command: string[];
  securityGroup: ec2.ISecurityGroup;
  bucket?: s3.IBucket;
  githubKey?: ssm.IStringParameter;
  githubAppId?: number;
  githubInstallationId?: number;
  s3CreatePatterns?: string[];
  // Exact keys written through artifacts.PutVerified: create, read back, and
  // list as an exact prefix to reconcile an ambiguous write.
  s3VerifiedWrites?: string[];
  s3ReadPatterns?: string[];
  databaseSecret?: secretsmanager.ISecret;
  claudeToken?: ssm.IStringParameter;
}

export interface ProviderOpts {
  stageAgent?: string;
  cpu: number;
  memory: number;
  image: ecs.ContainerImage;
  command: string[];
  securityGroup: ec2.ISecurityGroup;
  bucket?: s3.IBucket;
  s3ReadPatterns?: string[];
  s3CreatePatterns?: string[];
  s3VerifiedWrites?: string[];
  authFs?: efs.FileSystem;
  accessPoint?: efs.AccessPoint;
  claudeToken?: ssm.IStringParameter;
  authHandoff?: boolean;
}

function taskLogDriver(id: string, logGroup: logs.ILogGroup): ecs.LogDriver {
  return ecs.LogDrivers.awsLogs({
    logGroup,
    streamPrefix: id.toLowerCase(),
    mode: ecs.AwsLogDriverMode.NON_BLOCKING,
    maxBufferSize: cdk.Size.mebibytes(10),
  });
}

export function trustedStage(
  scope: Construct,
  id: string,
  opts: TrustedOpts,
  droppedCapabilities: readonly string[],
): StageTask {
  const task = new ecs.FargateTaskDefinition(scope, id, {
    cpu: opts.cpu,
    memoryLimitMiB: opts.memory,
    runtimePlatform: {
      cpuArchitecture: ecs.CpuArchitecture.X86_64,
      operatingSystemFamily: ecs.OperatingSystemFamily.LINUX,
    },
  });
  addScratchVolumes(task);
  const linux = new ecs.LinuxParameters(scope, `${id}Linux`, {
    initProcessEnabled: true,
  });
  dropCaps(linux, droppedCapabilities);
  const logGroup = new logs.LogGroup(scope, `${id}Logs`, {
    retention: logs.RetentionDays.ONE_MONTH,
    removalPolicy: cdk.RemovalPolicy.DESTROY,
  });
  const secrets: Record<string, ecs.Secret> = {};
  const environment: Record<string, string> = { MAR_TASK_TYPE: id };
  if (opts.githubKey && opts.githubAppId && opts.githubInstallationId) {
    secrets.MAR_GITHUB_APP_PRIVATE_KEY = ecs.Secret.fromSsmParameter(
      opts.githubKey,
    );
    environment.MAR_GITHUB_APP_ID = githubIdString(opts.githubAppId);
    environment.MAR_GITHUB_INSTALLATION_ID = githubIdString(
      opts.githubInstallationId,
    );
  }
  if (opts.databaseSecret) {
    secrets.MAR_DATABASE_SECRET = ecs.Secret.fromSecretsManager(
      opts.databaseSecret,
    );
  }
  if (opts.claudeToken) {
    secrets.CLAUDE_CODE_OAUTH_TOKEN = ecs.Secret.fromSsmParameter(
      opts.claudeToken,
    );
  }
  const container = task.addContainer("host", {
    image: opts.image,
    command: opts.command,
    logging: taskLogDriver(id, logGroup),
    environment,
    secrets,
    linuxParameters: linux,
    readonlyRootFilesystem: true,
    essential: true,
    stopTimeout: cdk.Duration.seconds(120),
  });
  mountScratch(container);
  denyDeletes(task.taskRole);
  denyLicenseReads(scope, task.taskRole);
  if (opts.bucket) {
    grantReadOnly(opts.bucket, task.taskRole, opts.s3ReadPatterns);
  }
  if (opts.bucket && opts.s3CreatePatterns) {
    grantCreatePatterns(opts.bucket, task.taskRole, opts.s3CreatePatterns);
  }
  if (opts.bucket && opts.s3VerifiedWrites) {
    grantVerifiedWrites(opts.bucket, task.taskRole, opts.s3VerifiedWrites);
  }
  return { definition: task, securityGroup: opts.securityGroup };
}

function denyLicenseReads(scope: Construct, role: iam.IRole): void {
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      effect: iam.Effect.DENY,
      actions: ["ssm:GetParameter", "ssm:GetParameters"],
      resources: [
        cdk.Stack.of(scope).formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: "multi-agent-reviewer/license/*",
        }),
      ],
    }),
  );
  // AWS recursive reads of a parent path can bypass a child-resource denial.
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      effect: iam.Effect.DENY,
      actions: ["ssm:GetParametersByPath"],
      resources: ["*"],
    }),
  );
}

export function providerStage(
  scope: Construct,
  id: string,
  opts: ProviderOpts,
  droppedCapabilities: readonly string[],
): StageTask {
  const task = new ecs.FargateTaskDefinition(scope, id, {
    cpu: opts.cpu,
    memoryLimitMiB: opts.memory,
    runtimePlatform: {
      cpuArchitecture: ecs.CpuArchitecture.X86_64,
      operatingSystemFamily: ecs.OperatingSystemFamily.LINUX,
    },
  });
  addScratchVolumes(task);
  if (opts.authFs && opts.accessPoint) {
    task.addVolume({
      name: "auth",
      efsVolumeConfiguration: {
        fileSystemId: opts.authFs.fileSystemId,
        transitEncryption: "ENABLED",
        authorizationConfig: {
          accessPointId: opts.accessPoint.accessPointId,
          iam: "ENABLED",
        },
      },
    });
  }
  const linux = new ecs.LinuxParameters(scope, `${id}Linux`, {
    initProcessEnabled: true,
  });
  dropCaps(linux, droppedCapabilities);
  const logGroup = new logs.LogGroup(scope, `${id}Logs`, {
    retention: logs.RetentionDays.ONE_MONTH,
    removalPolicy: cdk.RemovalPolicy.DESTROY,
  });
  const secrets: Record<string, ecs.Secret> = {};
  if (opts.claudeToken) {
    secrets.CLAUDE_CODE_OAUTH_TOKEN = ecs.Secret.fromSsmParameter(
      opts.claudeToken,
    );
  }
  const container = task.addContainer("host", {
    image: opts.image,
    command: opts.command,
    environment: {
      MAR_TASK_TYPE: id,
      ...(opts.stageAgent ? { MAR_STAGE_AGENT: opts.stageAgent } : {}),
    },
    logging: taskLogDriver(id, logGroup),
    secrets,
    linuxParameters: linux,
    readonlyRootFilesystem: true,
    essential: true,
    stopTimeout: cdk.Duration.seconds(120),
  });
  mountScratch(container);
  if (opts.authFs && opts.accessPoint) {
    container.addMountPoints({
      containerPath: "/var/lib/mar/auth",
      sourceVolume: "auth",
      readOnly: false,
    });
    task.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: [
          "elasticfilesystem:ClientMount",
          "elasticfilesystem:ClientWrite",
        ],
        resources: [opts.authFs.fileSystemArn],
        conditions: {
          StringEquals: {
            "elasticfilesystem:AccessPointArn": opts.accessPoint.accessPointArn,
          },
        },
      }),
    );
  }
  denyDeletes(task.taskRole);
  denyLicenseReads(scope, task.taskRole);
  if (opts.bucket) {
    grantReadOnly(opts.bucket, task.taskRole, opts.s3ReadPatterns);
  }
  if (opts.bucket && opts.s3CreatePatterns) {
    grantCreatePatterns(opts.bucket, task.taskRole, opts.s3CreatePatterns);
  }
  if (opts.bucket && opts.s3VerifiedWrites) {
    grantVerifiedWrites(opts.bucket, task.taskRole, opts.s3VerifiedWrites);
  }
  if (opts.authHandoff) {
    task.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: [
          "ssm:GetParameter",
          "ssm:PutParameter",
          "ssm:DeleteParameter",
        ],
        resources: [
          cdk.Stack.of(scope).formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: "multi-agent-reviewer/auth-handoff/*",
          }),
        ],
      }),
    );
  }
  return { definition: task, securityGroup: opts.securityGroup };
}

function addScratchVolumes(task: ecs.FargateTaskDefinition): void {
  for (const name of ["work", "tmp"]) {
    task.addVolume({ name });
  }
}

function mountScratch(container: ecs.ContainerDefinition): void {
  container.addMountPoints(
    { containerPath: "/work", sourceVolume: "work", readOnly: false },
    { containerPath: "/tmp", sourceVolume: "tmp", readOnly: false },
  );
}

function dropCaps(
  linux: ecs.LinuxParameters,
  droppedCapabilities: readonly string[],
): void {
  linux.dropCapabilities(
    ...droppedCapabilities.map((name) => {
      const cap = ecs.Capability[name as keyof typeof ecs.Capability];
      if (!cap) {
        throw new Error(`unknown dropped capability ${name}`);
      }
      return cap;
    }),
  );
}

function denyDeletes(role: iam.IRole): void {
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      effect: iam.Effect.DENY,
      actions: ["s3:DeleteObject", "s3:DeleteObjectVersion"],
      resources: ["*"],
    }),
  );
}

export function grantCreateOnly(
  bucket: s3.IBucket,
  role: iam.IRole,
  prefix: string,
): void {
  grantCreatePatterns(bucket, role, [prefix + "*"]);
}

export function grantCreatePatterns(
  bucket: s3.IBucket,
  role: iam.IRole,
  patterns: string[],
): void {
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:PutObject", "s3:AbortMultipartUpload"],
      resources: patterns.map((pattern) => bucket.arnForObjects(pattern)),
    }),
  );
}

export function grantVerifiedWrites(
  bucket: s3.IBucket,
  role: iam.IRole,
  patterns: string[],
): void {
  grantCreatePatterns(bucket, role, patterns);
  grantReadOnly(bucket, role, patterns);
  grantExactListing(bucket, role, patterns);
}

// ListBucket conditioned to exact key patterns the role already reads. It
// serves artifacts.ExactObjectExists (ListObjectsV2 with the exact key as the
// prefix), so an absent key is proven absent instead of read as a denied GET.
// It never lists keys outside these patterns and never returns object bodies.
export function grantExactListing(
  bucket: s3.IBucket,
  role: iam.IRole,
  patterns: string[],
): void {
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:ListBucket"],
      resources: [bucket.bucketArn],
      conditions: { StringLike: { "s3:prefix": patterns } },
    }),
  );
}

export function grantReadOnly(
  bucket: s3.IBucket,
  role: iam.IRole,
  patterns?: string[],
): void {
  if (!patterns || patterns.length === 0) {
    return;
  }
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:GetObject", "s3:GetObjectVersion"],
      resources: patterns.map((pattern) => bucket.arnForObjects(pattern)),
    }),
  );
}
