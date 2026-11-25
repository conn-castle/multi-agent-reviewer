import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as efs from "aws-cdk-lib/aws-efs";
import * as backup from "aws-cdk-lib/aws-backup";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as iam from "aws-cdk-lib/aws-iam";
import * as logs from "aws-cdk-lib/aws-logs";
import * as rds from "aws-cdk-lib/aws-rds";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as ssm from "aws-cdk-lib/aws-ssm";
import * as secretsmanager from "aws-cdk-lib/aws-secretsmanager";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import * as sqs from "aws-cdk-lib/aws-sqs";
import * as sources from "aws-cdk-lib/aws-lambda-event-sources";
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as dynamodb from "aws-cdk-lib/aws-dynamodb";
import * as scheduler from "aws-cdk-lib/aws-scheduler";
import { Construct } from "constructs";
import { applicationLogLevel, applyPlatformLogging } from "./platform-logging";
import { reviewRecorder } from "./recorder";
import { reviewBackupVaultName } from "./review-backup";

export const DROPPED_CAPABILITIES = [
  "AUDIT_WRITE",
  "MKNOD",
  "NET_BIND_SERVICE",
  "NET_RAW",
  "SETFCAP",
] as const;

export const KEPT_CAPABILITIES = [
  "CHOWN",
  "DAC_OVERRIDE",
  "FOWNER",
  "FSETID",
  "KILL",
  "SETGID",
  "SETPCAP",
  "SETUID",
  "SYS_CHROOT",
] as const;

export interface ReviewerStackProps extends cdk.StackProps {
  githubAppId: number;
  githubInstallationId: number;
  githubPrivateKeyParameterName: string;
  artifactBucketName: string;
  imageRepositoryName: string;
  imageDigests: Record<ImageTarget, string>;
  // Recovery qualification, opt-in for development: when set (owner/name), a
  // resume-canary workflow serves only that repository. It is absent unless a
  // synthesis sets the resumeCanaryRepository context; release packaging sets
  // none.
  resumeCanaryRepository?: string;
}

export const IMAGE_TARGETS = [
  "trusted",
  "codex",
  "claude",
  "antigravity",
  "grok",
  "muse",
  "webhook",
  "review-status",
  "management",
] as const;
export type ImageTarget = (typeof IMAGE_TARGETS)[number];

interface StageTask {
  completionBroker?: string;
  definition: ecs.FargateTaskDefinition;
  securityGroup: ec2.ISecurityGroup;
  expectedImage?: string;
  imageDigest?: string;
  timeoutSeconds?: number;
}

// One elapsed wall-clock ceiling covers admission, parallel branches, and
// publication. Stage maxima need not fit: Standard execution timeout ends the
// execution, uses existing .sync cancellation, and reports TIMED_OUT.
const WORKFLOW_RUNTIME = {
  timeout_seconds: 60 * 60,
  provider_concurrency: 40,
  platform_version: "LATEST",
};

const LEGACY_REVIEW_MANIFEST = "runs/*/providers/*/review/*/manifest.json";
const LEGACY_REVIEW_LAUNCH =
  "runs/*/providers/*/review/*/evidence/launch/*.json";
const REVIEW_RESULT = "runs/*/review/*/*/*/result.json.gz";
const REVIEW_LAUNCH = "runs/*/review/*/*/*/evidence/launch/*.json";
const REVIEW_RECONCILIATION_FAILURE =
  "runs/*/review/*/*/*/evidence/reconciliation-failures/*.json";
function providerReviewPath(pattern: string, provider: string): string {
  return pattern
    .replace("runs/*/providers/*/", `runs/*/providers/${provider}/`)
    .replace("runs/*/review/*/", `runs/*/review/${provider}/`);
}

const REVIEW_COMMITS = [LEGACY_REVIEW_MANIFEST, REVIEW_RESULT];
const REVIEW_WRITES = [REVIEW_RESULT, "runs/*/review/*/*/*/output/*.gz"];

// Review attempts can be reused from before the result layout shipped.
const NATIVE_SOURCE_OBJECTS = [
  ...REVIEW_COMMITS,
  "runs/*/providers/*/review/*/native-output",
  LEGACY_REVIEW_LAUNCH,
  REVIEW_LAUNCH,
];

const NORMALIZE_RESULT = "runs/*/normalize/*/*/result.json.gz";
const CONSOLIDATE_RESULT = "runs/*/consolidate/*/result.json.gz";
const NORMALIZE_LAUNCH = "runs/*/normalize/*/*/launch-evidence";
const NORMALIZE_COMMITS = [
  "runs/*/extraction/*/*/manifest.json",
  NORMALIZE_RESULT,
];
const CONSOLIDATE_COMMITS = [
  "runs/*/normalization/*/manifest.json",
  CONSOLIDATE_RESULT,
];
const NORMALIZE_WRITES = [
  NORMALIZE_RESULT,
  "runs/*/normalize/*/*/output/??????.gz",
];
const CONSOLIDATE_WRITES = [
  CONSOLIDATE_RESULT,
  "runs/*/consolidate/*/output/??????.gz",
];

// Consolidate, branch reporting and Resume still verify historical Normalize
// payloads and their capture reference. New payloads are inline.
const HISTORICAL_NORMALIZE_MEMBERS = [
  ...["instruction", "extraction-output", "call-log", "launch-evidence"].map(
    (name) => `runs/*/extraction/*/*/${name}`,
  ),
  "runs/*/extraction/*/*/evidence/*/index.json",
  "runs/*/extraction/*/*/evidence/agent-output/*/*/*.gz",
];
const CONSOLIDATE_VERIFICATION = [
  "runs/*/normalization/*/*",
  CONSOLIDATE_RESULT,
];

// Branch status records orchestration failure at the canonical result key.
const NORMALIZATION_FAILURE_OBJECTS = [NORMALIZE_LAUNCH, NORMALIZE_RESULT];

const SNAPSHOT_OBJECT = "snapshots/*/*.tar.gz";
const PREPARE_COMMIT_READS = [
  "runs/*/run-manifest.json",
  "runs/*/prepare/result.json.gz",
];
const PREPARED_RUN_OBJECTS = [PREPARE_COMMIT_READS[1], SNAPSHOT_OBJECT];
// Replay and capacity fallback protect partial uploads from either layout.
const LEGACY_PREPARED_RUN_OBJECTS = [
  PREPARE_COMMIT_READS[0],
  "runs/*/checkout.tar.gz",
  "runs/*/diff.patch",
];

// The objects Publish probes by exact key before reading.
const PUBLISH_EXACT_OBJECTS = [
  ...PREPARE_COMMIT_READS,
  ...REVIEW_COMMITS,
  ...NORMALIZE_COMMITS,
  ...CONSOLIDATE_COMMITS,
];
const PUBLISH_RESULT = "runs/*/publish/*-*/result.json";
// Every object the Check reporter reads. Its ListBucket is conditioned
// to the same keys: an exact-key list probe distinguishes an absent object
// from denied access without enumerating unrelated keys.
const RECOVERY_READS = [
  "runs/*/execution-input.json",
  "runs/*/recovery/*/execution-input.json",
  "runs/*/checkout.tar.gz",
  SNAPSHOT_OBJECT,
  "runs/*/diff.patch",
  "deployments/*.json",
];

const REPORTING_READS = [
  "runs/*/head.json",
  "runs/*/preparation.json",
  "runs/*/admission.json",
  ...PREPARE_COMMIT_READS,
  ...NATIVE_SOURCE_OBJECTS,
  ...NORMALIZE_COMMITS,
  NORMALIZE_LAUNCH,
  ...HISTORICAL_NORMALIZE_MEMBERS,
  ...CONSOLIDATE_COMMITS,
  "runs/*/normalization/*/warnings",
];

const NORMALIZATION_STATUS_READS = [
  ...PREPARE_COMMIT_READS,
  ...NATIVE_SOURCE_OBJECTS,
  ...NORMALIZE_COMMITS,
  NORMALIZE_LAUNCH,
  ...HISTORICAL_NORMALIZE_MEMBERS,
];

// Highest zero-based review launch attempt: manifests.MaxLaunchAttempt and the
// provider-launch-evidence schema's launch_attempt maximum.
const MAX_LAUNCH_ATTEMPT = 2;

const NORMALIZATION_STATUSES = [
  "recorded",
  "failed",
  "skipped_native_failure",
] as const;

function requirePositiveInteger(name: string, value: number): number {
  if (cdk.Token.isUnresolved(value)) return value;
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new Error(`${name} must be a positive integer`);
  }
  return value;
}

function githubIdString(id: number): string {
  return cdk.Tokenization.stringifyNumber(id);
}

export class ReviewerStack extends cdk.Stack {
  constructor(scope: Construct, id: string, props: ReviewerStackProps) {
    super(scope, id, props);
    applyPlatformLogging(this, applicationLogLevel(this));
    const catalogURL = new cdk.CfnParameter(this, "CatalogURL", {
      type: "String",
      minLength: 1,
      default: "https://multiagentreviewer.com/api/releases",
    });
    requirePositiveInteger("githubAppId", props.githubAppId);
    requirePositiveInteger("githubInstallationId", props.githubInstallationId);

    const vpc = new ec2.Vpc(this, "Vpc", {
      availabilityZones: [
        cdk.Fn.select(0, cdk.Fn.getAzs(this.region)),
        cdk.Fn.select(1, cdk.Fn.getAzs(this.region)),
      ],
      natGateways: 0,
      subnetConfiguration: [
        { name: "Public", subnetType: ec2.SubnetType.PUBLIC, cidrMask: 24 },
        {
          name: "Isolated",
          subnetType: ec2.SubnetType.PRIVATE_ISOLATED,
          cidrMask: 24,
        },
      ],
      gatewayEndpoints: {
        S3: { service: ec2.GatewayVpcEndpointAwsService.S3 },
      },
    });

    const prepareSg = taskSecurityGroup(this, "PrepareSg", vpc);
    const modelSg = taskSecurityGroup(this, "ModelSg", vpc);
    const publishSg = taskSecurityGroup(this, "FinalizerSg", vpc);
    const efsSg = new ec2.SecurityGroup(this, "EfsSg", {
      vpc,
      allowAllOutbound: true,
      description: "EFS auth",
    });
    efsSg.addIngressRule(modelSg, ec2.Port.tcp(2049), "model tasks");
    const auroraSg = new ec2.SecurityGroup(this, "AuroraSg", {
      vpc,
      allowAllOutbound: true,
      description: "Aurora",
    });
    auroraSg.addIngressRule(publishSg, ec2.Port.tcp(5432), "finalizer");

    const bucket = s3.Bucket.fromBucketName(
      this,
      "Artifacts",
      props.artifactBucketName,
    );
    // Sole CloudFormation owner of this bucket policy; PutBucketPolicy replaces
    // the complete document. Principal "*" also denies IAM administrators
    // while the stack exists. The policy keeps CloudFormation's default Delete
    // policy: removing the stack removes it, and the retained, versioned bucket
    // then relies on IAM and versioning alone.
    new s3.CfnBucketPolicy(this, "ArtifactsPolicy", {
      bucket: props.artifactBucketName,
      policyDocument: {
        Version: "2012-10-17",
        Statement: [
          {
            Sid: "DenyInsecureTransport",
            Effect: "Deny",
            Principal: "*",
            Action: "s3:*",
            Resource: [bucket.bucketArn, bucket.arnForObjects("*")],
            Condition: { Bool: { "aws:SecureTransport": "false" } },
          },
          {
            Sid: "DenyArtifactDeletion",
            Effect: "Deny",
            Principal: "*",
            Action: ["s3:DeleteObject", "s3:DeleteObjectVersion"],
            Resource: bucket.arnForObjects("*"),
          },
        ],
      },
    });

    // CloudFormation uses this role only for updates to the already installed
    // Assets stack. The application receives the physical bucket and repository
    // names during install and retains them across updates.
    const assetsDeployment = new iam.Role(this, "AssetsDeploymentRole", {
      assumedBy: new iam.ServicePrincipal("cloudformation.amazonaws.com"),
    });
    const assetArn = (service: string, resource: string) =>
      `arn:${this.partition}:${service}:${service === "iam" ? "" : this.region}:${this.account}:${resource}`;
    const allowAssetUpdate = (actions: string[], resource: string) =>
      assetsDeployment.addToPolicy(
        new iam.PolicyStatement({ actions, resources: [resource] }),
      );
    allowAssetUpdate(
      [
        "s3:GetBucket*",
        "s3:GetAccelerateConfiguration",
        "s3:GetLifecycleConfiguration",
        "s3:GetAnalyticsConfiguration",
        "s3:GetEncryptionConfiguration",
        "s3:GetInventoryConfiguration",
        "s3:GetMetricsConfiguration",
        "s3:GetReplicationConfiguration",
        "s3:GetIntelligentTieringConfiguration",
        "s3:ListTagsForResource",
        "s3:ListBucket",
        "s3:PutBucketTagging",
        "s3:TagResource",
        "s3:UntagResource",
        "s3:PutBucketVersioning",
        "s3:PutEncryptionConfiguration",
        "s3:PutBucketNotification",
        "s3:PutBucketObjectLockConfiguration",
        "s3:PutLifecycleConfiguration",
      ],
      bucket.bucketArn,
    );
    allowAssetUpdate(
      [
        "ecr:DescribeRepositories",
        "ecr:GetLifecyclePolicy",
        "ecr:GetRepositoryPolicy",
        "ecr:SetRepositoryPolicy",
        "ecr:PutImageScanningConfiguration",
        "ecr:PutImageTagMutability",
        "ecr:TagResource",
        "ecr:UntagResource",
        "ecr:ListTagsForResource",
      ],
      assetArn("ecr", `repository/${props.imageRepositoryName}`),
    );
    allowAssetUpdate(
      [
        "backup:DescribeBackupVault",
        "backup:GetBackupVaultAccessPolicy",
        "backup:GetBackupVaultNotifications",
        "backup:ListTags",
        "backup:TagResource",
        "backup:UntagResource",
      ],
      assetArn(
        "backup",
        `backup-vault:${reviewBackupVaultName(props.artifactBucketName)}`,
      ),
    );
    allowAssetUpdate(
      [
        "lambda:GetFunction",
        "lambda:GetFunctionCodeSigningConfig",
        "lambda:GetFunctionRecursionConfig",
        "lambda:GetRuntimeManagementConfig",
        "lambda:GetFunctionScalingConfig",
        "lambda:ListTags",
        "lambda:TagResource",
        "lambda:UntagResource",
      ],
      assetArn("lambda", "function:MarAssets-BucketNotificationsHandler*"),
    );
    allowAssetUpdate(
      [
        "iam:GetRole",
        "iam:ListRolePolicies",
        "iam:GetRolePolicy",
        "iam:ListRoleTags",
        "iam:ListAttachedRolePolicies",
        "iam:TagRole",
        "iam:UntagRole",
      ],
      assetArn("iam", "role/MarAssets-BucketNotificationsHandler*"),
    );
    new cdk.CfnOutput(this, "AssetsDeploymentRoleArn", {
      value: assetsDeployment.roleArn,
    });

    const reviewBackups = new backup.BackupPlan(this, "ReviewFilesBackupPlan", {
      backupPlanName: "MARReviewFiles",
      backupVault: backup.BackupVault.fromBackupVaultName(
        this,
        "ReviewFilesBackupVault",
        reviewBackupVaultName(props.artifactBucketName),
      ),
      backupPlanRules: [
        new backup.BackupPlanRule({
          ruleName: "Continuous",
          enableContinuousBackup: true,
          scheduleExpression: events.Schedule.cron({ minute: "0", hour: "2" }),
          scheduleExpressionTimezone: cdk.TimeZone.of("UTC"),
          startWindow: cdk.Duration.hours(2),
          completionWindow: cdk.Duration.days(2),
          deleteAfter: cdk.Duration.days(35),
        }),
        new backup.BackupPlanRule({
          ruleName: "Monthly",
          enableContinuousBackup: false,
          scheduleExpression: events.Schedule.cron({
            minute: "0",
            hour: "14",
            day: "1",
          }),
          scheduleExpressionTimezone: cdk.TimeZone.of("UTC"),
          startWindow: cdk.Duration.hours(2),
          completionWindow: cdk.Duration.days(2),
          deleteAfter: cdk.Duration.days(365),
        }),
      ],
    });
    (
      reviewBackups.node.defaultChild as backup.CfnBackupPlan
    ).addPropertyOverride("BackupPlan.AdvancedBackupSettings", [
      { ResourceType: "S3", BackupOptions: { BackupACLs: "disabled" } },
    ]);
    reviewBackups.addSelection("ReviewFiles", {
      backupSelectionName: "MARReviewFiles",
      resources: [backup.BackupResource.fromArn(bucket.bucketArn)],
      disableDefaultBackupPolicy: true,
      role: new iam.Role(this, "AWSBackupS3Role", {
        assumedBy: new iam.ServicePrincipal("backup.amazonaws.com"),
        inlinePolicies: {
          ReviewFilesBackup: new iam.PolicyDocument({
            statements: [
              new iam.PolicyStatement({
                actions: [
                  "s3:GetBucketAcl",
                  "s3:GetBucketLocation",
                  "s3:GetBucketNotification",
                  "s3:GetBucketTagging",
                  "s3:GetBucketVersioning",
                  "s3:ListBucket",
                  "s3:ListBucketVersions",
                  "s3:GetInventoryConfiguration",
                  "s3:PutInventoryConfiguration",
                  "s3:PutBucketNotification",
                ],
                resources: [bucket.bucketArn],
              }),
              new iam.PolicyStatement({
                actions: ["s3:ListTagsForResource"],
                resources: [bucket.bucketArn],
                conditions: {
                  StringEquals: {
                    "aws:PrincipalAccount": "${aws:ResourceAccount}",
                  },
                },
              }),
              new iam.PolicyStatement({
                actions: [
                  "s3:GetObject",
                  "s3:GetObjectAcl",
                  "s3:GetObjectTagging",
                  "s3:GetObjectVersion",
                  "s3:GetObjectVersionAcl",
                  "s3:GetObjectVersionTagging",
                ],
                resources: [bucket.arnForObjects("*")],
              }),
              new iam.PolicyStatement({
                actions: [
                  "events:DeleteRule",
                  "events:DescribeRule",
                  "events:DisableRule",
                  "events:EnableRule",
                  "events:ListTargetsByRule",
                  "events:PutRule",
                  "events:PutTargets",
                  "events:RemoveTargets",
                ],
                resources: [
                  this.formatArn({
                    service: "events",
                    resource: "rule",
                    resourceName: "AwsBackupManagedRule*",
                    arnFormat: cdk.ArnFormat.SLASH_RESOURCE_NAME,
                  }),
                ],
              }),
              new iam.PolicyStatement({
                actions: [
                  "cloudwatch:GetMetricData",
                  "events:ListRules",
                  "s3:ListAllMyBuckets",
                ],
                resources: ["*"],
              }),
              new iam.PolicyStatement({
                actions: ["backup:TagResource"],
                resources: [
                  this.formatArn({
                    service: "backup",
                    resource: "recovery-point",
                    resourceName: "*",
                    arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
                  }),
                ],
              }),
            ],
          }),
        },
      }),
    });
    const authFs = new efs.FileSystem(this, "AuthFs", {
      vpc,
      vpcSubnets: { subnetType: ec2.SubnetType.PRIVATE_ISOLATED },
      securityGroup: efsSg,
      encrypted: true,
      // Emits a file-system policy that refuses anonymous (non-IAM) NFS
      // clients, so every mount needs the access-point-scoped ClientMount.
      allowAnonymousAccess: false,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    // Daily backups of saved CLI credentials, kept for 30 days. The vault is
    // retained so recovery points outlive the stack.
    const authFsBackups = new backup.BackupPlan(this, "AuthFsBackups", {
      backupVault: new backup.BackupVault(this, "AuthFsBackupVault", {
        // Retained vault names must not collide when the stack is reinstalled.
        backupVaultName: cdk.Fn.join("", [
          "mar-auth-",
          cdk.Fn.select(2, cdk.Fn.split("/", this.stackId)),
        ]),
        removalPolicy: cdk.RemovalPolicy.RETAIN,
      }),
      backupPlanRules: [
        new backup.BackupPlanRule({
          ruleName: "Daily",
          scheduleExpression: events.Schedule.cron({ minute: "0", hour: "5" }),
          deleteAfter: cdk.Duration.days(30),
        }),
      ],
    });
    authFsBackups.addSelection("AuthFs", {
      resources: [backup.BackupResource.fromEfsFileSystem(authFs)],
      // AWS Backup requires AWSBackup in the name of a non-default role; the
      // generated name keeps the logical ID (see the lifecycle backup role).
      role: new iam.Role(this, "AWSBackupRole", {
        assumedBy: new iam.ServicePrincipal("backup.amazonaws.com"),
        managedPolicies: [
          iam.ManagedPolicy.fromAwsManagedPolicyName(
            "service-role/AWSBackupServiceRolePolicyForBackup",
          ),
        ],
      }),
    });
    const accessPoints = {
      codex: accessPoint(authFs, "Codex", "/codex"),
      antigravity: accessPoint(authFs, "Antigravity", "/antigravity"),
      grok: accessPoint(authFs, "Grok", "/grok"),
      muse: accessPoint(authFs, "Muse", "/muse"),
    };

    const aurora = new rds.DatabaseCluster(this, "History", {
      enableDataApi: true,
      engine: rds.DatabaseClusterEngine.auroraPostgres({
        version: rds.AuroraPostgresEngineVersion.VER_16_13,
      }),
      serverlessV2MinCapacity: 0,
      serverlessV2MaxCapacity: 1,
      serverlessV2AutoPauseDuration: cdk.Duration.minutes(5),
      writer: rds.ClusterInstance.serverlessV2("Writer", {
        publiclyAccessible: false,
      }),
      backup: {
        retention: cdk.Duration.days(7),
      },
      vpc,
      vpcSubnets: { subnetType: ec2.SubnetType.PRIVATE_ISOLATED },
      securityGroups: [auroraSg],
      credentials: rds.Credentials.fromGeneratedSecret("mar"),
      storageEncrypted: true,
      deletionProtection: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
      defaultDatabaseName: "mar",
    });
    // The exposed secret is an attachment; retain both it and the generated
    // credential resource without changing either resource's logical identity.
    cdk.RemovalPolicies.of(aurora).retain({
      applyToResourceTypes: [
        "AWS::SecretsManager::Secret",
        "AWS::SecretsManager::SecretTargetAttachment",
      ],
    });

    const cluster = new ecs.Cluster(this, "Cluster", { vpc });

    const githubKey = ssm.StringParameter.fromSecureStringParameterAttributes(
      this,
      "GitHubKey",
      {
        parameterName: props.githubPrivateKeyParameterName,
      },
    );
    const claudeToken = ssm.StringParameter.fromSecureStringParameterAttributes(
      this,
      "ClaudeTokenParam",
      {
        parameterName: "/multi-agent-reviewer/claude/setup-token",
      },
    );

    const repository = ecr.Repository.fromRepositoryName(
      this,
      "ReleaseImages",
      props.imageRepositoryName,
    );
    for (const target of IMAGE_TARGETS) {
      const digest = props.imageDigests[target];
      if (
        !cdk.Token.isUnresolved(digest) &&
        !/^sha256:[a-f0-9]{64}$/.test(digest ?? "")
      ) {
        throw new Error(`invalid image digest for ${target}`);
      }
    }
    // CDK's tag-or-digest helper treats unresolved parameters as tags. Bind the
    // digest URI explicitly, retaining the task execution role's pull grant.
    const taskImages = new Map<ecs.TaskDefinition, ImageTarget>();
    const image = (target: ImageTarget): ecs.ContainerImage => ({
      bind: (_scope, container) => {
        taskImages.set(container.taskDefinition, target);
        repository.grantPull(container.taskDefinition.obtainExecutionRole());
        return {
          imageName: repository.repositoryUriForDigest(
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

    const prepareTask = trustedStage(this, "PrepareTask", {
      cpu: 1024,
      memory: 2048,
      image: trustedImage,
      command: ["cloud-stage", "prepare"],
      securityGroup: prepareSg,
      bucket,
      githubKey,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      s3VerifiedWrites: PREPARED_RUN_OBJECTS,
      s3ReadPatterns: [
        "runs/*/execution-input.json",
        ...LEGACY_PREPARED_RUN_OBJECTS,
      ],
    });
    const fixturePrepareTask = trustedStage(this, "FixturePrepareTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "fixture-prepare"],
      securityGroup: prepareSg,
      bucket,
      s3VerifiedWrites: PREPARED_RUN_OBJECTS,
      s3ReadPatterns: [
        "runs/*/execution-input.json",
        ...LEGACY_PREPARED_RUN_OBJECTS,
      ],
    });

    for (const task of [prepareTask, fixturePrepareTask]) {
      grantExactListing(
        bucket,
        task.definition.taskRole,
        LEGACY_PREPARED_RUN_OBJECTS,
      );
    }

    const reviewReads = [
      ...PREPARE_COMMIT_READS,
      "runs/*/checkout.tar.gz",
      SNAPSHOT_OBJECT,
    ];

    const reviewTasks: Record<string, StageTask> = {};
    for (const provider of [
      "codex",
      "claude",
      "antigravity",
      "grok",
      "muse",
    ] as const) {
      reviewTasks[provider] = providerStage(
        this,
        `${capitalize(provider)}ReviewTask`,
        {
          cpu: 1024,
          memory: provider === "claude" ? 4096 : 2048,
          image: providerImages[provider],
          command: ["cloud-stage", "review"],
          securityGroup: modelSg,
          bucket,
          s3ReadPatterns: reviewReads,
          s3CreatePatterns: REVIEW_WRITES.map((path) =>
            providerReviewPath(path, provider),
          ),
          authFs,
          accessPoint:
            provider === "claude"
              ? undefined
              : accessPoints[
                  provider as "codex" | "antigravity" | "grok" | "muse"
                ],
          claudeToken: provider === "claude" ? claudeToken : undefined,
        },
      );
      reviewTasks[provider].expectedImage = repository.repositoryUriForDigest(
        props.imageDigests[provider],
      );
      reviewTasks[provider].imageDigest = props.imageDigests[provider];
    }

    // Normalize reads only its verified run/native source and writes only its
    // own prefix. Consolidate reads committed Normalize results
    // and the diff. Neither reads the checkout; the normalizer image is shared.
    const normalizationReads = [
      ...PREPARE_COMMIT_READS,
      ...NATIVE_SOURCE_OBJECTS,
    ];
    const consolidationReads = [
      "runs/*/recovery/*/execution-input.json",
      ...PREPARE_COMMIT_READS,
      "runs/*/execution-input.json",
      "runs/*/diff.patch",
      ...NATIVE_SOURCE_OBJECTS,
      ...NORMALIZE_COMMITS,
      NORMALIZE_LAUNCH,
      ...HISTORICAL_NORMALIZE_MEMBERS,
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
        [
          "normalize",
          consolidationReads,
          CONSOLIDATE_WRITES,
          consolidationTasks,
        ],
      ] as const) {
        const base = stage === "extract" ? "ExtractTask" : "NormalizeTask";
        const task = providerStage(
          this,
          agent === "codex" ? base : `${capitalize(agent)}${base}`,
          {
            cpu: 512,
            memory: 2048,
            image: providerImages[agent],
            command: ["cloud-stage", stage],
            stageAgent: agent,
            securityGroup: modelSg,
            bucket,
            s3ReadPatterns: reads,
            s3CreatePatterns: writes,
            authFs,
            accessPoint: agent === "claude" ? undefined : accessPoints[agent],
            claudeToken: agent === "claude" ? claudeToken : undefined,
          },
        );
        task.expectedImage = repository.repositoryUriForDigest(
          props.imageDigests[agent],
        );
        task.imageDigest = props.imageDigests[agent];
        targets[agent] = task;
      }
    }
    const normalizationTask = normalizationTasks.codex;
    const consolidationTask = consolidationTasks.codex;

    const fixtureReviewTask = trustedStage(this, "FixtureReviewTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "review"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: reviewReads,
      s3CreatePatterns: [REVIEW_RESULT],
    });
    for (const task of [...Object.values(reviewTasks), fixtureReviewTask]) {
      grantExactListing(bucket, task.definition.taskRole, [
        ...PREPARE_COMMIT_READS,
        SNAPSHOT_OBJECT,
      ]);
    }
    const fixtureReviewTasks = Object.fromEntries(
      ["codex", "claude", "antigravity", "grok", "muse"].map((provider) => [
        provider,
        fixtureReviewTask,
      ]),
    );
    for (const task of Object.values(fixtureReviewTasks)) {
      task.expectedImage = repository.repositoryUriForDigest(
        props.imageDigests.trusted,
      );
      task.imageDigest = props.imageDigests.trusted;
    }
    const failedFixtureDigest = `sha256:${"0".repeat(64)}`;
    const fixtureLaunchFailedTask = trustedStage(
      this,
      "FixtureLaunchFailedTask",
      {
        cpu: 256,
        memory: 512,
        image: ecs.ContainerImage.fromRegistry(
          repository.repositoryUriForDigest(failedFixtureDigest),
        ),
        command: ["cloud-stage", "review"],
        securityGroup: modelSg,
      },
    );
    fixtureLaunchFailedTask.expectedImage =
      repository.repositoryUriForDigest(failedFixtureDigest);
    fixtureLaunchFailedTask.imageDigest = failedFixtureDigest;
    repository.grantPull(fixtureLaunchFailedTask.definition.executionRole!);

    const fixtureNormalizationTask = trustedStage(this, "FixtureExtractTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "extract"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: normalizationReads,
      s3CreatePatterns: [NORMALIZE_RESULT],
    });
    fixtureNormalizationTask.expectedImage = repository.repositoryUriForDigest(
      props.imageDigests.trusted,
    );
    const fixtureConsolidationTask = trustedStage(
      this,
      "FixtureNormalizeTask",
      {
        cpu: 256,
        memory: 512,
        image: trustedImage,
        command: ["cloud-stage", "normalize"],
        securityGroup: modelSg,
        bucket,
        s3ReadPatterns: consolidationReads.filter(
          (p) => p !== "runs/*/recovery/*/execution-input.json",
        ),
        s3CreatePatterns: [CONSOLIDATE_RESULT],
      },
    );
    fixtureConsolidationTask.expectedImage = repository.repositoryUriForDigest(
      props.imageDigests.trusted,
    );
    // Loaders tell a missing provider manifest, native source, diff, or
    // normalization from denied access with an exact-key list probe. The two
    // Prepare commit keys are probed to reject an ambiguous layout.
    // Fixture stages get the same grants so fixture runs exercise the same
    // absence path.
    for (const task of [
      ...Object.values(normalizationTasks),
      fixtureNormalizationTask,
    ]) {
      grantExactListing(bucket, task.definition.taskRole, [
        ...PREPARE_COMMIT_READS,
        ...NATIVE_SOURCE_OBJECTS,
      ]);
    }
    for (const task of [
      ...Object.values(consolidationTasks),
      fixtureConsolidationTask,
    ]) {
      grantExactListing(bucket, task.definition.taskRole, [
        ...PREPARE_COMMIT_READS,
        "runs/*/diff.patch",
        ...NATIVE_SOURCE_OBJECTS,
        ...NORMALIZE_COMMITS,
        NORMALIZE_LAUNCH,
        ...HISTORICAL_NORMALIZE_MEMBERS,
      ]);
    }

    const publishTask = trustedStage(this, "FinalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "finalize"],
      securityGroup: publishSg,
      bucket,
      githubKey,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      s3ReadPatterns: ["runs/*"],
      databaseSecret: aurora.secret,
    });
    const fixturePublishTask = trustedStage(this, "FixtureFinalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "finalize"],
      securityGroup: publishSg,
      bucket,
      s3ReadPatterns: ["runs/*"],
      databaseSecret: aurora.secret,
    });
    for (const task of [publishTask, fixturePublishTask]) {
      task.definition.taskRole.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions: ["s3:PutObject"],
          resources: [bucket.arnForObjects(PUBLISH_RESULT)],
        }),
      );
      task.expectedImage = repository.repositoryUriForDigest(
        props.imageDigests.trusted,
      );
      grantExactListing(
        bucket,
        task.definition.taskRole,
        PUBLISH_EXACT_OBJECTS,
      );
    }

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
        this,
        `${capitalize(provider)}AuthTask`,
        {
          cpu: 512,
          memory: 1024,
          image: providerImages[provider],
          command: ["cloud-stage", "auth"],
          securityGroup: modelSg,
          authFs: provider === "claude" ? undefined : authFs,
          accessPoint:
            provider === "claude" ? undefined : accessPoints[provider],
          authHandoff: true,
        },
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
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: "multi-agent-reviewer/claude/setup-token",
          }),
        ],
      }),
    );
    const reportingCode = lambda.DockerImageCode.fromEcr(repository, {
      tagOrDigest: props.imageDigests["review-status"],
    });
    // Keep launch ownership in runTask.sync. These functions only complete
    // verified native work and retain separate STOPPED recovery evidence.
    const nativeStages = [
      ...Object.values(reviewTasks).map((task) => ({
        task,
        stage: "review",
        fixture: false,
      })),
      ...Object.values(normalizationTasks).map((task) => ({
        task,
        stage: "extract",
        fixture: false,
      })),
      ...Object.values(consolidationTasks).map((task) => ({
        task,
        stage: "normalize",
        fixture: false,
      })),
      { task: fixtureReviewTask, stage: "review", fixture: true },
      { task: fixtureNormalizationTask, stage: "extract", fixture: true },
      { task: fixtureConsolidationTask, stage: "normalize", fixture: true },
    ];
    // Lambda environment variables have a 4 KB total limit. Share repeated
    // ARN prefixes and image URIs while retaining every exact definition/revision.
    const completionTargets = [
      ...new Set(
        nativeStages.map(({ task }) => {
          const target = taskImages.get(task.definition);
          if (!target)
            throw new Error("native completion task has no image target");
          return target;
        }),
      ),
    ];
    const completionImages = completionTargets.map(
      (target) =>
        nativeStages.find(
          ({ task }) => taskImages.get(task.definition) === target,
        )!.task.expectedImage,
    );
    const completionDefinitions = {
      version: 1,
      prefix: `arn:${cdk.Aws.PARTITION}:ecs:${cdk.Aws.REGION}:${cdk.Aws.ACCOUNT_ID}:task-definition/`,
      images: completionImages,
      definitions: nativeStages.map(({ task, stage, fixture }) => ({
        name: cdk.Fn.select(
          1,
          cdk.Fn.split("/", task.definition.taskDefinitionArn),
        ),
        stage,
        image: completionTargets.indexOf(taskImages.get(task.definition)!),
        ...(fixture ? { fixture: true } : {}),
      })),
    };
    const completionFunction = (id: string, mode: string) => {
      const fn = new lambda.DockerImageFunction(this, id, {
        code: reportingCode,
        architecture: lambda.Architecture.X86_64,
        memorySize: 256,
        timeout: cdk.Duration.seconds(20),
        retryAttempts: mode === "ecs-stopped" ? 2 : 0,
        environment: {
          MAR_HANDLER_MODE: mode,
          MAR_BUCKET: bucket.bucketName,
          MAR_CLUSTER_ARN: cluster.clusterArn,
          // The STOPPED writer uses only family identity. Keep its legacy
          // configuration readable during an update with digest-only images.
          MAR_COMPLETION_DEFINITIONS: this.toJsonString(
            mode === "ecs-stopped"
              ? {
                  ...completionDefinitions,
                  images: completionTargets.map(
                    (target) => props.imageDigests[target],
                  ),
                }
              : completionDefinitions,
          ),
        },
        logGroup: new logs.LogGroup(this, `${id}Logs`, {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      });
      (fn.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
        "Code.ImageUri",
        repository.repositoryUriForDigest(props.imageDigests["review-status"]),
      );
      return fn;
    };
    const completionBroker = completionFunction(
      "ECSCompletion",
      "ecs-completion",
    );
    const stoppedObserver = completionFunction(
      "ECSStoppedEvidence",
      "ecs-stopped",
    );
    const completionReads = [
      ...PREPARE_COMMIT_READS,
      ...RECOVERY_READS.filter(
        (p) => p !== "runs/*/checkout.tar.gz" && p !== SNAPSHOT_OBJECT,
      ),
      ...NATIVE_SOURCE_OBJECTS,
      ...NORMALIZE_COMMITS,
      ...HISTORICAL_NORMALIZE_MEMBERS,
      ...CONSOLIDATE_VERIFICATION,
    ];
    grantReadOnly(bucket, completionBroker.role!, completionReads);
    grantExactListing(bucket, completionBroker.role!, [
      ...PREPARE_COMMIT_READS,
      ...NATIVE_SOURCE_OBJECTS,
      ...NORMALIZE_COMMITS,
      ...HISTORICAL_NORMALIZE_MEMBERS,
      ...CONSOLIDATE_COMMITS,
    ]);
    completionBroker.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ecs:DescribeTasks"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
      }),
    );
    // Task definitions must not depend on the broker: the broker independently
    // pins those definitions. Pass its ARN in the .sync override instead.
    new iam.Policy(this, "NativeCompletionInvoke", {
      roles: nativeStages.map(({ task }) => task.definition.taskRole),
      statements: [
        new iam.PolicyStatement({
          actions: ["lambda:InvokeFunction"],
          resources: [completionBroker.functionArn],
        }),
      ],
    });
    for (const { task, stage } of nativeStages) {
      task.completionBroker = completionBroker.functionArn;
      const provider = Object.entries(reviewTasks).find(
        ([, t]) => t === task,
      )?.[0];
      const ownReads =
        stage === "review"
          ? NATIVE_SOURCE_OBJECTS.map((path) =>
              provider === undefined
                ? path
                : providerReviewPath(path, provider),
            )
          : stage === "extract"
            ? NORMALIZE_COMMITS
            : CONSOLIDATE_COMMITS;
      grantReadOnly(
        bucket,
        task.definition.taskRole,
        stage === "normalize" ? CONSOLIDATE_VERIFICATION : ownReads,
      );
      grantExactListing(bucket, task.definition.taskRole, ownReads);
    }

    const statusDLQ = new sqs.Queue(this, "ReviewStatusDLQ", {
      fifo: true,
      visibilityTimeout: cdk.Duration.seconds(540),
      retentionPeriod: cdk.Duration.days(14),
      encryption: sqs.QueueEncryption.SQS_MANAGED,
      enforceSSL: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const statusQueue = new sqs.Queue(this, "ReviewStatusQueue", {
      fifo: true,
      contentBasedDeduplication: true,
      visibilityTimeout: cdk.Duration.seconds(540),
      retentionPeriod: cdk.Duration.days(1),
      encryption: sqs.QueueEncryption.SQS_MANAGED,
      enforceSSL: true,
      deadLetterQueue: { queue: statusDLQ, maxReceiveCount: 10 },
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    new cdk.CfnOutput(this, "ReviewStatusQueueUrl", {
      value: statusQueue.queueUrl,
    });
    const reporting = new lambda.DockerImageFunction(this, "ReviewStatus", {
      code: reportingCode,
      architecture: lambda.Architecture.X86_64,
      memorySize: 256,
      timeout: cdk.Duration.seconds(90),
      // One FIFO group serializes status writes without reserved Lambda slots.
      environment: {
        MAR_STATUS_QUEUE_ARN: statusQueue.queueArn,
        MAR_STATUS_DLQ_ARN: statusDLQ.queueArn,
        MAR_EXECUTION_PREFIX: `arn:${this.partition}:states:${this.region}:${this.account}:execution:`,
        MAR_BUCKET: bucket.bucketName,
        MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
        MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
        MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
      },
      logGroup: new logs.LogGroup(this, "ReviewStatusLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    });
    // Explicit digest URI also handles unresolved release parameters for Lambda.
    (reporting.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    reporting.addEventSource(
      new sources.SqsEventSource(statusQueue, {
        batchSize: 1,
        maxConcurrency: 2,
      }),
    );
    reporting.addEventSource(
      new sources.SqsEventSource(statusDLQ, {
        batchSize: 1,
        maxConcurrency: 2,
      }),
    );
    reporting.addToRolePolicy(
      new iam.PolicyStatement({
        actions: [
          "states:SendTaskHeartbeat",
          "states:SendTaskSuccess",
          "states:SendTaskFailure",
        ],
        resources: ["*"],
      }),
    );
    grantCreateOnly(bucket, reporting.role!, "status-queue/");
    grantReadOnly(bucket, reporting.role!, ["status-queue/*"]);
    grantExactListing(bucket, reporting.role!, ["status-queue/*"]);
    githubKey.grantRead(reporting);
    // Reporting derives each branch's normalization status from verified
    // artifacts, which revalidates normalization against the native source.
    grantReadOnly(bucket, reporting.role!, [
      ...REPORTING_READS,
      ...RECOVERY_READS,
      "ecs-stopped/*.json",
    ]);
    reporting.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [bucket.arnForObjects("ecs-stop-reports/*.json")],
      }),
    );
    // Absence is proven by listing the exact key as a prefix; a conditioned
    // ListBucket makes S3 answer 403, never 404, for an absent readable key.
    grantExactListing(bucket, reporting.role!, [
      ...REPORTING_READS,
      SNAPSHOT_OBJECT,
      "ecs-stop-reports/*.json",
      "ecs-stopped/*.json",
    ]);
    // Branch normalization bookkeeping uses the reporting image, but has its
    // own capacity and no GitHub identity or Check-writing permissions.
    const normalizationStatus = new lambda.DockerImageFunction(
      this,
      "ExtractionStatus",
      {
        code: reportingCode,
        architecture: lambda.Architecture.X86_64,
        memorySize: 256,
        timeout: cdk.Duration.seconds(90),
        retryAttempts: 0,
        environment: {
          MAR_HANDLER_MODE: "extraction",
          MAR_EXECUTION_PREFIX: `arn:${this.partition}:states:${this.region}:${this.account}:execution:`,
          MAR_BUCKET: bucket.bucketName,
        },
        logGroup: new logs.LogGroup(this, "ExtractionStatusLogs", {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      },
    );
    (
      normalizationStatus.node.defaultChild as lambda.CfnFunction
    ).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    grantReadOnly(
      bucket,
      normalizationStatus.role!,
      NORMALIZATION_STATUS_READS,
    );
    grantExactListing(bucket, normalizationStatus.role!, [
      ...PREPARE_COMMIT_READS,
      ...NATIVE_SOURCE_OBJECTS,
      ...NORMALIZE_COMMITS,
      NORMALIZE_LAUNCH,
      ...HISTORICAL_NORMALIZE_MEMBERS,
    ]);
    normalizationStatus.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject"],
        resources: NORMALIZATION_FAILURE_OBJECTS.map((pattern) =>
          bucket.arnForObjects(pattern),
        ),
      }),
    );
    const reconciliation = new lambda.DockerImageFunction(
      this,
      "LaunchReconciliation",
      {
        code: reportingCode,
        architecture: lambda.Architecture.X86_64,
        memorySize: 256,
        timeout: cdk.Duration.seconds(30),
        retryAttempts: 0,
        environment: {
          MAR_HANDLER_MODE: "reconcile-launch",
        },
        logGroup: new logs.LogGroup(this, "LaunchReconciliationLogs", {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      },
    );
    (
      reconciliation.node.defaultChild as lambda.CfnFunction
    ).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    reconciliation.addEnvironment(
      "MAR_RECONCILER_IDENTITY",
      reconciliation.role!.roleArn,
    );
    grantReadOnly(bucket, reconciliation.role!, [
      ...PREPARE_COMMIT_READS,
      ...REVIEW_COMMITS,
      LEGACY_REVIEW_LAUNCH,
      REVIEW_LAUNCH,
    ]);
    grantCreatePatterns(bucket, reconciliation.role!, [
      REVIEW_RESULT,
      REVIEW_LAUNCH,
      REVIEW_RECONCILIATION_FAILURE,
    ]);
    grantExactListing(bucket, reconciliation.role!, [
      ...PREPARE_COMMIT_READS,
      ...REVIEW_COMMITS,
      REVIEW_LAUNCH,
    ]);
    reconciliation.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ecr:DescribeImages"],
        resources: [repository.repositoryArn],
      }),
    );
    const admission = new lambda.DockerImageFunction(this, "ReviewAdmission", {
      code: reportingCode,
      architecture: lambda.Architecture.X86_64,
      memorySize: 256,
      timeout: cdk.Duration.seconds(60),
      environment: {
        MAR_HANDLER_MODE: "admission",
        MAR_BUCKET: bucket.bucketName,
        MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
        MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
        MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
      },
      logGroup: new logs.LogGroup(this, "ReviewAdmissionLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    });
    (admission.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    githubKey.grantRead(admission);
    admission.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject"],
        resources: [bucket.arnForObjects("runs/*/admission.json")],
      }),
    );
    grantReadOnly(bucket, admission.role!, [
      "runs/*/admission.json",
      "runs/*/execution-input.json",
    ]);
    // Prepare reads its verified inputs by digest and never probes them, so
    // they get no listing.
    grantReadOnly(bucket, prepareTask.definition.taskRole, [
      "runs/*/admission.json",
    ]);
    // ECS remains reachable for proven local scratch exhaustion before uploads.
    const prepareFunction = (id: string, mode: string) => {
      const fn = new lambda.DockerImageFunction(this, id, {
        code: lambda.DockerImageCode.fromEcr(repository, {
          tagOrDigest: props.imageDigests.trusted,
          entrypoint: ["/opt/mar/trusted-stage"],
          // Override the image’s ECS command; the Go Lambda entrypoint ignores argv.
          cmd: ["bootstrap"],
        }),
        architecture: lambda.Architecture.X86_64,
        memorySize: 2048,
        timeout: cdk.Duration.seconds(895),
        ephemeralStorageSize: cdk.Size.gibibytes(10),
        environment: { MAR_HANDLER_MODE: mode },
        logGroup: new logs.LogGroup(this, `${id}Logs`, {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      });
      (fn.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
        "Code.ImageUri",
        repository.repositoryUriForDigest(props.imageDigests.trusted),
      );
      grantReadOnly(bucket, fn.role!, [
        ...LEGACY_PREPARED_RUN_OBJECTS,
        "runs/*/execution-input.json",
        "runs/*/admission.json",
        "deployments/*.json",
      ]);
      grantVerifiedWrites(bucket, fn.role!, PREPARED_RUN_OBJECTS);
      grantExactListing(bucket, fn.role!, LEGACY_PREPARED_RUN_OBJECTS);
      return fn;
    };
    const prepareLambda = prepareFunction("PrepareLambda", "prepare");
    const fixturePrepareLambda = prepareFunction(
      "FixturePrepareLambda",
      "fixture-prepare",
    );
    githubKey.grantRead(prepareLambda);
    prepareLambda.addEnvironment(
      "MAR_GITHUB_PRIVATE_KEY_PARAMETER",
      props.githubPrivateKeyParameterName,
    );
    prepareLambda.addEnvironment(
      "MAR_GITHUB_APP_ID",
      githubIdString(props.githubAppId),
    );
    prepareLambda.addEnvironment(
      "MAR_GITHUB_INSTALLATION_ID",
      githubIdString(props.githubInstallationId),
    );

    const reviewMachine = stateMachine(this, "ReviewMachine", {
      admission,
      vpc,
      cluster,
      prepare: prepareTask,
      prepareLambda,
      prepareSg,
      reviewTasks,
      modelSg,
      normalization: normalizationTask,
      consolidation: consolidationTask,
      normalizationTasks,
      consolidationTasks,
      publish: publishTask,
      publishSg,
      fixture: false,
      bucket,
      reporting: statusQueue,
      normalizationStatus,
      reconciliation,
      imageRepository: props.imageRepositoryName,
      imageRepositoryURI: repository.repositoryUri,
    });
    const fixtureMachine = stateMachine(this, "FixtureMachine", {
      vpc,
      cluster,
      prepare: fixturePrepareTask,
      prepareLambda: fixturePrepareLambda,
      prepareSg,
      reviewTasks: fixtureReviewTasks,
      modelSg,
      normalization: fixtureNormalizationTask,
      consolidation: fixtureConsolidationTask,
      publish: fixturePublishTask,
      publishSg,
      fixture: true,
      bucket,
      joinReporting: statusQueue,
      normalizationStatus,
      reconciliation,
      fixtureLaunchFailedTask,
      imageRepository: props.imageRepositoryName,
      imageRepositoryURI: repository.repositoryUri,
    });
    // Recovery qualification: live admission, preparation, Checks, recovery
    // and publication with fixture reviewers. Only an operator can start it,
    // only for the one configured repository; its injected Codex usage limit
    // applies to the original attempt, so recovery succeeds without provider
    // or model calls.
    const canaryRepository = props.resumeCanaryRepository;
    if (
      canaryRepository !== undefined &&
      !/^[A-Za-z0-9-]+\/[A-Za-z0-9._-]+$/.test(canaryRepository)
    ) {
      throw new Error("resumeCanaryRepository must be owner/name");
    }
    const canaryMachine =
      canaryRepository === undefined
        ? undefined
        : stateMachine(this, "ResumeCanaryMachine", {
            vpc,
            cluster,
            prepare: prepareTask,
            prepareLambda,
            prepareSg,
            reviewTasks: fixtureReviewTasks,
            modelSg,
            normalization: fixtureNormalizationTask,
            consolidation: fixtureConsolidationTask,
            publish: publishTask,
            publishSg,
            fixture: false,
            canaryRepository,
            bucket,
            reporting: statusQueue,
            normalizationStatus,
            reconciliation,
            admission,
            imageRepository: props.imageRepositoryName,
            imageRepositoryURI: repository.repositoryUri,
          });
    const reportedMachines = canaryMachine
      ? [reviewMachine, canaryMachine]
      : [reviewMachine];
    // A separate policy avoids a cycle: machine definitions invoke these
    // functions, while these read-only grants reference the resulting machines.
    new iam.Policy(this, "PreparationWorkflowStatus", {
      roles: [prepareLambda.role!, fixturePrepareLambda.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution"],
          resources: [
            reviewMachine,
            fixtureMachine,
            ...(canaryMachine ? [canaryMachine] : []),
          ].map((machine) =>
            this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${machine.stateMachineName}:*`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ),
        }),
      ],
    });
    const completionMachines = [...reportedMachines, fixtureMachine];
    // CloudFormation's generated state machine names begin with logical-ID-. Derive
    // that namespace without a machine Ref, avoiding a machine -> broker ->
    // machine cycle. DescribeExecution still binds each exact task Group.
    const completionPrefixes = completionMachines.map((machine) =>
      this.formatArn({
        service: "states",
        resource: "execution",
        resourceName: `${this.getLogicalId(machine.node.defaultChild as sfn.CfnStateMachine)}-`,
        arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
      }),
    );
    for (const fn of [completionBroker, stoppedObserver])
      fn.addEnvironment(
        "MAR_COMPLETION_EXECUTIONS",
        this.toJsonString(completionPrefixes),
      );
    if (canaryMachine) {
      completionBroker.addEnvironment(
        "MAR_COMPLETION_CANARY_EXECUTION",
        completionPrefixes[completionMachines.indexOf(canaryMachine)],
      );
    }
    completionBroker.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: completionPrefixes.map((prefix) => `${prefix}*:*`),
      }),
    );
    // Callback APIs do not support execution ARN resource scoping. Only this
    // trusted broker holds the permission; native roles get exact Invoke only.
    completionBroker.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:SendTaskSuccess"],
        resources: ["*"],
      }),
    );
    // Keep each pattern within EventBridge's 2 KB quota. Disjoint family
    // batches retain the same matching scope without duplicate invocations.
    for (let offset = 0; offset < nativeStages.length; offset += 9) {
      new events.Rule(
        this,
        `ECSStoppedEvidenceRule${offset === 0 ? "" : offset / 9 + 1}`,
        {
          eventPattern: {
            source: ["aws.ecs"],
            detailType: ["ECS Task State Change"],
            detail: {
              clusterArn: [cluster.clusterArn],
              taskDefinitionArn: nativeStages
                .slice(offset, offset + 9)
                .map(({ task }) => ({
                  prefix: this.formatArn({
                    service: "ecs",
                    resource: "task-definition",
                    resourceName: `${task.definition.family}:`,
                    arnFormat: cdk.ArnFormat.SLASH_RESOURCE_NAME,
                  }),
                })),
              lastStatus: ["STOPPED"],
              desiredStatus: ["STOPPED"],
              group: completionPrefixes.map((prefix) => ({ prefix })),
            },
          },
          targets: [
            new targets.LambdaFunction(stoppedObserver, {
              retryAttempts: 3,
              maxEventAge: cdk.Duration.hours(24),
            }),
          ],
        },
      );
    }
    // A task entering RUNNING refreshes the Check while its stage is active,
    // rather than leaving the last completion report visible until it ends.
    // Group is the owning execution ARN, set by ecsTask; standalone fixture
    // and auth executions are excluded even with a shared task definition.
    // The event carries identity only. Reporting reloads current workflow and
    // artifact state, so duplicate/delayed events cannot restore old progress.
    new events.Rule(this, "ReviewStatusTaskStarted", {
      eventPattern: {
        source: ["aws.ecs"],
        detailType: ["ECS Task State Change"],
        detail: {
          clusterArn: [cluster.clusterArn],
          lastStatus: ["RUNNING"],
          desiredStatus: ["RUNNING"],
          group: reportedMachines.map((machine) => ({
            prefix: this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${machine.stateMachineName}:`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          })),
        },
      },
      targets: [
        new targets.SqsQueue(statusQueue, {
          messageGroupId: "review-status",
          message: events.RuleTargetInput.fromObject({
            version: 1,
            kind: "refresh",
            event_id: events.EventField.fromPath("$.id"),
            event: {
              execution_arn: events.EventField.fromPath("$.detail.group"),
            },
          }),
          retryAttempts: 3,
          maxEventAge: cdk.Duration.hours(1),
        }),
      ],
    });
    if (canaryMachine) {
      // The canary uses fixture Consolidate with real stored launch inputs and
      // recovery lineage, so it must verify the same deployment/input objects.
      grantReadOnly(bucket, fixtureConsolidationTask.definition.taskRole, [
        "deployments/*.json",
        "runs/*/recovery/*/execution-input.json",
      ]);
    }
    new events.Rule(this, "ReviewStatusTerminal", {
      eventPattern: {
        source: ["aws.states"],
        detailType: ["Step Functions Execution Status Change"],
        detail: {
          stateMachineArn: reportedMachines.map(
            (machine) => machine.stateMachineArn,
          ),
          status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
        },
      },
      targets: [
        new targets.SqsQueue(statusQueue, {
          messageGroupId: "review-status",
          message: events.RuleTargetInput.fromObject({
            version: 1,
            kind: "refresh",
            event_id: events.EventField.fromPath("$.id"),
            event: {
              execution_arn: events.EventField.fromPath(
                "$.detail.executionArn",
              ),
            },
          }),
          retryAttempts: 3,
          maxEventAge: cdk.Duration.hours(1),
        }),
      ],
    });
    // Separate policy avoids a CloudFormation dependency cycle between the
    // function and the workflows that invoke it. Fixture executions report
    // normalization status and the join verdict, without GitHub updates.
    new iam.Policy(this, "ReviewStatusExecutionRead", {
      roles: [reporting.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution", "states:GetExecutionHistory"],
          resources: [...reportedMachines, fixtureMachine].map((machine) =>
            this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${machine.stateMachineName}:*`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ),
        }),
      ],
    });
    new iam.Policy(this, "ExtractionStatusExecutionRead", {
      roles: [normalizationStatus.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution"],
          resources: [...reportedMachines, fixtureMachine].map((machine) =>
            this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${machine.stateMachineName}:*`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ),
        }),
      ],
    });

    const webhookSecretName = "/multi-agent-reviewer/github-app/webhook-secret";
    const webhookSecret =
      ssm.StringParameter.fromSecureStringParameterAttributes(
        this,
        "WebhookSecret",
        {
          parameterName: webhookSecretName,
        },
      );
    const webhookCode = lambda.DockerImageCode.fromEcr(repository, {
      tagOrDigest: props.imageDigests.webhook,
    });
    const webhook = new lambda.DockerImageFunction(this, "Webhook", {
      code: webhookCode,
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      timeout: cdk.Duration.seconds(8),
      environment: {
        MAR_STATE_MACHINE_ARN: reviewMachine.stateMachineArn,
        MAR_BUCKET: bucket.bucketName,
        MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
        MAR_WEBHOOK_SECRET_PARAMETER: webhookSecretName,
        MAR_DEPLOYMENT_PARAMETER: "/multi-agent-reviewer/hosted/deployment",
      },
      logGroup: new logs.LogGroup(this, "WebhookLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    });
    (webhook.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests.webhook),
    );
    webhookSecret.grantRead(webhook);
    statusQueue.grantSendMessages(webhook);
    webhook.addEnvironment("MAR_STATUS_QUEUE_URL", statusQueue.queueUrl);
    webhook.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject", "s3:GetObject"],
        resources: [
          bucket.arnForObjects("runs/*/execution-input.json"),
          bucket.arnForObjects("deployments/*.json"),
        ],
      }),
    );
    reviewMachine.grantStartExecution(webhook);
    webhook.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:ListBucket"],
        resources: [bucket.bucketArn],
        conditions: {
          StringLike: { "s3:prefix": "runs/*/execution-input.json" },
        },
      }),
    );
    const webhookUrl = webhook.addFunctionUrl({
      authType: lambda.FunctionUrlAuthType.NONE,
    });
    new cdk.CfnOutput(this, "WebhookUrl", {
      value: webhookUrl.url,
    });

    // A durable execution owns native login after the browser request ends.
    // Each workflow can run only its provider's authentication task.
    const connectionMachines: Record<string, sfn.StateMachine> = {};
    for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
      const connectionRole = new iam.Role(
        this,
        `${capitalize(provider)}ConnectionRole`,
        {
          assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
        },
      );
      authTasks[provider].definition.grantRun(connectionRole);
      connectionRole.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions: [
            "events:PutTargets",
            "events:PutRule",
            "events:DescribeRule",
          ],
          resources: [
            this.formatArn({
              service: "events",
              resource: "rule",
              resourceName: "StepFunctionsGetEventsForECSTaskRule",
            }),
          ],
        }),
      );
      connectionRole.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions: ["ecs:DescribeTasks", "ecs:StopTask"],
          resources: ["*"],
          conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
        }),
      );
      const connectionTask = ecsTask(
        this,
        `${capitalize(provider)}ConnectionLogin`,
        cluster,
        vpc,
        authTasks[provider],
        modelSg,
        20 * 60,
        "{% $string($states.input) %}",
        false,
        false,
      );
      connectionMachines[provider] = new sfn.StateMachine(
        this,
        `${capitalize(provider)}Connection`,
        {
          stateMachineType: sfn.StateMachineType.STANDARD,
          role: connectionRole,
          definitionBody: sfn.DefinitionBody.fromChainable(connectionTask),
          queryLanguage: sfn.QueryLanguage.JSONATA,
          timeout: cdk.Duration.minutes(20),
        },
      );
    }

    // Keep the existing group so its sign-in timing events expire in place.
    const authTimingLogs = new logs.LogGroup(this, "AuthTimingLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    });

    // The update role cannot delete this account-level Logs resource policy.
    // Keep it in the stack. Nothing writes through it once the rules are removed.
    new logs.ResourcePolicy(this, "AuthTimingPolicy", {
      policyStatements: [
        new iam.PolicyStatement({
          principals: [
            new iam.ServicePrincipal("events.amazonaws.com"),
            new iam.ServicePrincipal("delivery.logs.amazonaws.com"),
          ],
          actions: ["logs:CreateLogStream", "logs:PutLogEvents"],
          resources: [authTimingLogs.logGroupArn],
          conditions: {
            StringEquals: { "aws:SourceAccount": this.account },
          },
        }),
      ],
    });

    const authTable = new dynamodb.Table(this, "ManagementAuth", {
      partitionKey: { name: "pk", type: dynamodb.AttributeType.STRING },
      sortKey: { name: "sk", type: dynamodb.AttributeType.STRING },
      billingMode: dynamodb.BillingMode.PAY_PER_REQUEST,
      timeToLiveAttribute: "expires",
      encryption: dynamodb.TableEncryption.AWS_MANAGED,
      pointInTimeRecoverySpecification: { pointInTimeRecoveryEnabled: true },
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    webhook.addEnvironment("MAR_AUTH_TABLE", authTable.tableName);
    reporting.addEnvironment("MAR_REVIEW_PROGRESS_TABLE", authTable.tableName);
    reporting.addToRolePolicy(
      new iam.PolicyStatement({
        actions: [
          "dynamodb:GetItem",
          "dynamodb:PutItem",
          "dynamodb:TransactWriteItems",
        ],
        resources: [authTable.tableArn],
        conditions: {
          "ForAllValues:StringEquals": {
            "dynamodb:LeadingKeys": ["review-progress"],
          },
        },
      }),
    );
    admission.addEnvironment("MAR_REVIEW_PROGRESS_TABLE", authTable.tableName);
    admission.addToRolePolicy(
      new iam.PolicyStatement({
        actions: [
          "dynamodb:GetItem",
          "dynamodb:PutItem",
          "dynamodb:TransactWriteItems",
        ],
        resources: [authTable.tableArn],
        conditions: {
          "ForAllValues:StringEquals": {
            "dynamodb:LeadingKeys": ["review-progress"],
          },
        },
      }),
    );
    webhook.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:GetItem"],
        resources: [authTable.tableArn],
        conditions: {
          "ForAllValues:StringEquals": {
            "dynamodb:LeadingKeys": ["review-settings"],
          },
        },
      }),
    );
    const authorizer = new lambda.DockerImageFunction(
      this,
      "ReviewAuthorizer",
      {
        code: lambda.DockerImageCode.fromEcr(repository, {
          tagOrDigest: props.imageDigests.management,
        }),
        architecture: lambda.Architecture.X86_64,
        memorySize: 128,
        timeout: cdk.Duration.seconds(15),
        environment: {
          MAR_HANDLER_MODE: "authorize-review",
          MAR_AUTH_TABLE: authTable.tableName,
        },
        logGroup: new logs.LogGroup(this, "ReviewAuthorizerLogs", {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      },
    );
    (authorizer.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests.management),
    );
    authorizer.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameters"],
        resources: ["oauth", "outputs"].map((name) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/management/${name}`,
          }),
        ),
      }),
    );
    authorizer.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:GetItem"],
        resources: [authTable.tableArn],
        conditions: {
          "ForAllValues:StringLike": { "dynamodb:LeadingKeys": ["grants:*"] },
        },
      }),
    );
    authorizer.grantInvoke(reporting);
    reporting.addEnvironment("MAR_RESUME_AUTHORIZER", authorizer.functionArn);
    reporting.addEnvironment("MAR_CLUSTER_ARN", cluster.clusterArn);

    new iam.Policy(this, "ReviewResumeStart", {
      roles: [reporting.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["states:StartExecution"],
          resources: reportedMachines.map((machine) => machine.stateMachineArn),
        }),
      ],
    });
    reporting.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ecs:ListTasks", "ecs:DescribeTasks"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
      }),
    );
    grantCreateOnly(bucket, reporting.role!, "runs/*/recovery/");
    grantCreateOnly(bucket, reporting.role!, "deployments/");
    // Management reads history as a login role that can SELECT MAR's tables
    // but cannot modify review history or create tables or schemas. This
    // deployment-time custom resource creates or converges that role through
    // the Data API, using the master secret by ARN, before the management
    // function is created or updated. CloudFormation runs it on creation and
    // whenever its properties change: the management image digest, the reader
    // secret ARN or the provisioning version. An update that changes none of
    // them does not run it, so it never re-syncs a manually changed reader
    // password. Secrets Manager generates that password; it never appears in
    // the template. Delete is a no-op; both secrets are retained.
    const historyReaderSecret = new secretsmanager.Secret(
      this,
      "HistoryReaderSecret",
      {
        description:
          "Read-only Multi-Agent Reviewer history login. Do not change this value manually: the database role is provisioned only when the stack creates it or a release changes its provisioning inputs.",
        generateSecretString: {
          secretStringTemplate: JSON.stringify({
            username: "mar_history_reader",
          }),
          generateStringKey: "password",
          passwordLength: 40,
        },
        removalPolicy: cdk.RemovalPolicy.RETAIN,
      },
    );
    const lifecycleTable = "MultiAgentReviewerLifecycle";
    const lifecycleCache = ssm.StringParameter.valueForStringParameter(
      this,
      "/multi-agent-reviewer/lifecycle/cache",
    );
    const lifecycleKey = ssm.StringParameter.valueForStringParameter(
      this,
      "/multi-agent-reviewer/lifecycle/key",
    );
    const lifecycleSQL = trustedStage(this, "LifecycleSQL", {
      image: trustedImage,
      cpu: 256,
      memory: 512,
      securityGroup: publishSg,
      command: ["lifecycle-sql"],
      databaseSecret: aurora.secret,
    });
    (
      lifecycleSQL.definition.node.defaultChild as ecs.CfnTaskDefinition
    ).family = "multi-agent-reviewer-lifecycle-sql";
    const sqlContainer = lifecycleSQL.definition.defaultContainer!;
    sqlContainer.addSecret(
      "MAR_HISTORY_READER_SECRET",
      ecs.Secret.fromSecretsManager(historyReaderSecret),
    );
    for (const [name, value] of Object.entries({
      MAR_LIFECYCLE_TABLE: lifecycleTable,
      MAR_LIFECYCLE_CACHE: lifecycleCache,
      MAR_LIFECYCLE_KEY: lifecycleKey,
      MAR_AWS_ACCOUNT: this.account,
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
          this.formatArn({
            service: "dynamodb",
            resource: "table",
            resourceName: lifecycleTable,
          }),
        ],
      }),
    );
    lifecycleSQL.definition.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject", "s3:PutObject"],
        resources: [
          `arn:${this.partition}:s3:::${lifecycleCache}/operations/*`,
          `arn:${this.partition}:s3:::${lifecycleCache}/initialization/*`,
        ],
      }),
    );
    lifecycleSQL.definition.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["kms:Encrypt", "kms:Decrypt", "kms:GenerateDataKey"],
        resources: [lifecycleKey],
      }),
    );
    const lifecycleSQLBinding = {
      Cluster: cluster.clusterArn,
      Definition: lifecycleSQL.definition.taskDefinitionArn,
      Subnets: vpc.publicSubnets.map((subnet) => subnet.subnetId),
      SecurityGroups: [publishSg.securityGroupId],
    };
    const historyReaderProvisioner = new lambda.DockerImageFunction(
      this,
      "HistoryReaderProvisioner",
      {
        code: lambda.DockerImageCode.fromEcr(repository, {
          tagOrDigest: props.imageDigests.management,
        }),
        architecture: lambda.Architecture.X86_64,
        memorySize: 128,
        // Aurora Serverless v2 may resume from zero capacity first.
        timeout: cdk.Duration.minutes(10),
        environment: {
          MAR_HANDLER_MODE: "lifecycle-schema-provision",
          MAR_LIFECYCLE_TABLE: lifecycleTable,
          MAR_LIFECYCLE_CACHE: lifecycleCache,
          MAR_LIFECYCLE_KEY: lifecycleKey,
          MAR_AWS_ACCOUNT: this.account,
        },
        logGroup: new logs.LogGroup(this, "HistoryReaderProvisionerLogs", {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      },
    );
    (
      historyReaderProvisioner.node.defaultChild as lambda.CfnFunction
    ).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests.management),
    );
    const historyReader = new cdk.CustomResource(this, "HistoryReader", {
      serviceToken: historyReaderProvisioner.functionArn,
      resourceType: "Custom::HistoryReader",
      serviceTimeout: cdk.Duration.minutes(15),
      properties: {
        Cluster: aurora.clusterArn,
        ReaderSecret: historyReaderSecret.secretArn,
        ManagementImage: props.imageDigests.management,
        // Increment when the provisioning SQL changes, so every installation
        // converges even if a release reuses the management image.
        Version: "3",
        SQLTask: cdk.Stack.of(this).toJsonString(lifecycleSQLBinding),
      },
    });
    // The writer instance and the provisioner's IAM policy must exist first.
    historyReader.node.addDependency(
      aurora,
      historyReaderProvisioner,
      lifecycleSQL.definition,
    );
    new cdk.CfnOutput(this, "LifecycleSchemaReceipt", {
      value: historyReader.getAttString("SchemaReceipt"),
    });
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ecs:ListTasks"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:PutItem", "dynamodb:UpdateItem"],
        resources: [
          this.formatArn({
            service: "dynamodb",
            resource: "table",
            resourceName: lifecycleTable,
          }),
        ],
        conditions: {
          "ForAllValues:StringEquals": {
            "dynamodb:LeadingKeys": ["lifecycle-provision"],
          },
        },
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ecs:RunTask", "ecs:DescribeTasks"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
        resources: [
          lifecycleSQL.definition.taskDefinitionArn,
          this.formatArn({
            service: "ecs",
            resource: "task",
            resourceName: `${cluster.clusterName}/*`,
          }),
        ],
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [
          lifecycleSQL.definition.taskRole.roleArn,
          lifecycleSQL.definition.executionRole!.roleArn,
        ],
        conditions: {
          StringEquals: { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
        },
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: [
          "dynamodb:GetItem",
          "dynamodb:Query",
          "dynamodb:TransactWriteItems",
        ],
        resources: [
          this.formatArn({
            service: "dynamodb",
            resource: "table",
            resourceName: lifecycleTable,
          }),
        ],
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [
          `arn:${this.partition}:s3:::${lifecycleCache}/initialization/*`,
          `arn:${this.partition}:s3:::${lifecycleCache}/operations/*/source.json`,
        ],
      }),
    );
    historyReaderProvisioner.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["kms:Decrypt"],
        resources: [lifecycleKey],
      }),
    );
    const management = new lambda.DockerImageFunction(this, "Management", {
      code: lambda.DockerImageCode.fromEcr(repository, {
        tagOrDigest: props.imageDigests.management,
      }),
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      timeout: cdk.Duration.seconds(30),
      environment: {
        MAR_AUTH_TABLE: authTable.tableName,
        MAR_AWS_ACCOUNT: this.account,
        MAR_REVIEW_MACHINE: reviewMachine.stateMachineArn,
        MAR_REVIEW_BUCKET: bucket.bucketName,
        MAR_HISTORY_CLUSTER_ARN: aurora.clusterArn,
        MAR_HISTORY_SECRET_ARN: historyReaderSecret.secretArn,
        MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
        ...Object.fromEntries(
          Object.entries(connectionMachines).map(([provider, machine]) => [
            `MAR_${provider.toUpperCase()}_AUTH_MACHINE`,
            machine.stateMachineArn,
          ]),
        ),
        MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
        MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
      },
      logGroup: new logs.LogGroup(this, "ManagementLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    });
    (management.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests.management),
    );
    authTable.grant(
      management,
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:DeleteItem",
      "dynamodb:Query",
      "dynamodb:TransactWriteItems",
    );
    // The HTTP API issues only fixed, bounded history SELECTs, as a database
    // role that cannot write. Aurora stays private; the console needs neither
    // a VPC route nor a public database.
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["rds-data:ExecuteStatement"],
        resources: [aurora.clusterArn],
      }),
    );
    historyReaderSecret.grantRead(management);
    // Create or update the management function only after the reader is
    // provisioned. Only the function depends on it: the Function URL must
    // stay identical to the bootstrap stack's permanent endpoint.
    (management.node.defaultChild as lambda.CfnFunction).addResourceDependency(
      historyReader.node.defaultChild as cdk.CfnResource,
    );
    reviewMachine.grantStartExecution(management);
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:ListExecutions"],
        resources: [reviewMachine.stateMachineArn],
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: [
          this.formatArn({
            service: "states",
            resource: "execution",
            resourceName: `${reviewMachine.stateMachineName}:*`,
            arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
          }),
        ],
      }),
    );
    grantReadOnly(bucket, management.role!, [
      ...PREPARE_COMMIT_READS,
      "runs/*/execution-input.json",
      "runs/*/recovery/*/execution-input.json",
      ...REVIEW_COMMITS,
      ...NORMALIZE_COMMITS,
      ...CONSOLIDATE_COMMITS,
      "runs/*/normalization/*/normalized-output",
      "runs/*/normalization/*/call-log",
      "deployments/*.json",
    ]);
    grantExactListing(bucket, management.role!, PUBLISH_EXACT_OBJECTS);
    grantCreateOnly(bucket, management.role!, "runs/*/execution-input.json");
    grantCreateOnly(bucket, management.role!, "deployments/");
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: "multi-agent-reviewer/hosted/outputs",
          }),
        ],
      }),
    );
    // The internet-facing console never uses review-progress admission claims.
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: [
          "ssm:GetParameter",
          "ssm:PutParameter",
          "ssm:DeleteParameter",
        ],
        resources: [
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: "multi-agent-reviewer/license/*",
          }),
        ],
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        effect: iam.Effect.DENY,
        actions: [
          "dynamodb:PutItem",
          "dynamodb:UpdateItem",
          "dynamodb:DeleteItem",
          "dynamodb:TransactWriteItems",
        ],
        resources: [authTable.tableArn],
        conditions: {
          "ForAnyValue:StringEquals": {
            "dynamodb:LeadingKeys": ["review-progress"],
          },
        },
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter", "ssm:GetParameters"],
        resources: ["oauth", "outputs"].map((name) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/management/${name}`,
          }),
        ),
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        // Callback recovery reads the saved conversion result before retrying
        // GitHub's one-time manifest code, including on the initial setup page.
        resources: [
          "request",
          "result",
          "complete",
          "ready",
          "failed",
          "conversion",
        ].map((name) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/github-app/onboarding/*/${name}`,
          }),
        ),
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:PutParameter"],
        resources: ["result", "complete", "conversion"].map((name) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/github-app/onboarding/*/${name}`,
          }),
        ),
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [githubKey.parameterArn],
      }),
    );
    // A browser installation's final update replaces the bootstrap function
    // before the installer reports completion. Its installation page keeps
    // reporting that progress from these reads; setup writes and workflow
    // starts remain bootstrap-only.
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [
          "progress",
          "complete",
          "attempt",
          "cache",
          "identity",
          "selection",
          "onboarding",
          "workflow",
          "execution",
        ].map((name) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/setup/${name}`,
          }),
        ),
      }),
    );
    const installers = ["MultiAgentReviewerInstaller"];
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:ListExecutions"],
        resources: installers.map((name) =>
          this.formatArn({
            service: "states",
            resource: "stateMachine",
            resourceName: name,
            arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
          }),
        ),
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: installers.map((name) =>
          this.formatArn({
            service: "states",
            resource: "execution",
            resourceName: `${name}:*`,
            arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
          }),
        ),
      }),
    );
    for (const connectionMachine of Object.values(connectionMachines)) {
      connectionMachine.grantStartExecution(management);
      management.addToRolePolicy(
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution"],
          resources: [
            this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${connectionMachine.stateMachineName}:*`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ],
        }),
      );
    }
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter", "ssm:DeleteParameter"],
        resources: ["codex", "claude", "antigravity", "grok", "muse"].flatMap(
          (provider) =>
            ["checkpoint", "response", "result"].map((name) =>
              this.formatArn({
                service: "ssm",
                resource: "parameter",
                resourceName: `multi-agent-reviewer/auth-handoff/ui-${provider}/*/${name}`,
              }),
            ),
        ),
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:PutParameter"],
        resources: ["claude", "antigravity"].map((provider) =>
          this.formatArn({
            service: "ssm",
            resource: "parameter",
            resourceName: `multi-agent-reviewer/auth-handoff/ui-${provider}/*/response`,
          }),
        ),
      }),
    );
    // Metadata discovery shares management admission, so release maintenance
    // requires operators to pause Management as well as Webhook, covering HTTP
    // and scheduled refresh starts. No inference is performed.
    const catalogResult = new lambda.DockerImageFunction(
      this,
      "ModelCatalogResult",
      {
        code: lambda.DockerImageCode.fromEcr(repository, {
          tagOrDigest: props.imageDigests.management,
        }),
        architecture: lambda.Architecture.X86_64,
        memorySize: 128,
        timeout: cdk.Duration.seconds(20),
        environment: {
          MAR_HANDLER_MODE: "model-catalog-result",
          MAR_AUTH_TABLE: authTable.tableName,
        },
        logGroup: new logs.LogGroup(this, "ModelCatalogResultLogs", {
          retention: logs.RetentionDays.ONE_MONTH,
        }),
      },
    );
    (catalogResult.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests.management),
    );
    const catalogRole = new iam.Role(this, "ModelCatalogRole", {
      assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
    });
    catalogResult.grantInvoke(catalogRole);
    const catalogStates: Record<string, unknown> = {
      ChooseProvider: {
        Type: "Choice",
        Choices: [],
        Default: "InvalidProvider",
      },
      InvalidProvider: { Type: "Fail", Error: "InvalidCatalogProvider" },
      RecordFailure: {
        Type: "Task",
        Resource: "arn:aws:states:::lambda:invoke",
        Arguments: {
          FunctionName: catalogResult.functionArn,
          Payload: "{% $states.input %}",
        },
        Retry: [
          {
            ErrorEquals: [
              "Lambda.ServiceException",
              "Lambda.AWSLambdaException",
              "Lambda.SdkClientException",
              "Lambda.TooManyRequestsException",
              "States.TaskFailed",
            ],
            IntervalSeconds: 2,
            MaxAttempts: 3,
            BackoffRate: 2,
          },
        ],
        End: true,
      },
    };
    const catalogTasks: StageTask[] = [];
    for (const provider of [
      "codex",
      "claude",
      "antigravity",
      "grok",
      "muse",
    ] as const) {
      const task = providerStage(this, `${capitalize(provider)}CatalogTask`, {
        cpu: 512,
        memory: 2048,
        image: providerImages[provider],
        command: ["cloud-stage", "catalog"],
        stageAgent: provider,
        securityGroup: modelSg,
        authFs: provider === "claude" ? undefined : authFs,
        accessPoint: provider === "claude" ? undefined : accessPoints[provider],
        claudeToken: provider === "claude" ? claudeToken : undefined,
      });
      catalogTasks.push(task);
      task.definition.defaultContainer!.addEnvironment(
        "MAR_AUTH_TABLE",
        authTable.tableName,
      );
      task.definition.defaultContainer!.addEnvironment(
        "MAR_CATALOG_IMAGE_DIGEST",
        props.imageDigests[provider],
      );
      task.definition.grantRun(catalogRole);
      const grantCatalog = (
        role: iam.IGrantable,
        actions: string[],
        keys: string[],
      ) =>
        role.grantPrincipal.addToPrincipalPolicy(
          new iam.PolicyStatement({
            actions,
            resources: [authTable.tableArn],
            conditions: {
              "ForAllValues:StringEquals": { "dynamodb:LeadingKeys": keys },
            },
          }),
        );
      for (const principal of [task.definition.taskRole, catalogResult]) {
        grantCatalog(
          principal,
          ["dynamodb:GetItem"],
          [`model-catalog:${provider}`, `connection:${provider}`],
        );
        grantCatalog(
          principal,
          ["dynamodb:PutItem"],
          [`model-catalog:${provider}`],
        );
        grantCatalog(
          principal,
          ["dynamodb:ConditionCheckItem"],
          [`connection:${provider}`],
        );
      }
      const state = `Discover${capitalize(provider)}`;
      (catalogStates.ChooseProvider as { Choices: unknown[] }).Choices.push({
        Condition: `{% $states.input.provider = '${provider}' %}`,
        Next: state,
      });
      catalogStates[state] = {
        Type: "Task",
        Resource: "arn:aws:states:::ecs:runTask.sync",
        TimeoutSeconds: 600,
        Arguments: {
          Cluster: cluster.clusterArn,
          TaskDefinition: task.definition.taskDefinitionArn,
          Group: "{% $states.context.Execution.Id %}",
          LaunchType: "FARGATE",
          PlatformVersion: "LATEST",
          NetworkConfiguration: {
            AwsvpcConfiguration: {
              Subnets: vpc.publicSubnets.map((subnet) => subnet.subnetId),
              SecurityGroups: [modelSg.securityGroupId],
              AssignPublicIp: "ENABLED",
            },
          },
          Overrides: {
            ContainerOverrides: [
              {
                Name: "host",
                Environment: [
                  {
                    Name: "MAR_CLOUD_REQUEST",
                    Value: "{% $string($states.input) %}",
                  },
                  {
                    Name: "MAR_EXECUTION_DEADLINE",
                    Value: "{% $fromMillis($states.input.expires * 1000) %}",
                  },
                  {
                    Name: "MAR_LIFECYCLE_PARENT",
                    Value: "{% $states.context.Execution.Id %}",
                  },
                ],
              },
            ],
          },
        },
        Catch: [
          {
            ErrorEquals: ["States.ALL"],
            Output: "{% $states.input %}",
            Next: "RecordFailure",
          },
        ],
        End: true,
      };
    }
    catalogRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
        resources: [
          this.formatArn({
            service: "events",
            resource: "rule",
            resourceName: "StepFunctionsGetEventsForECSTaskRule",
          }),
        ],
      }),
    );
    catalogRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:DescribeTasks", "ecs:StopTask"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
      }),
    );
    const catalogMachine = new sfn.StateMachine(this, "ModelCatalogMachine", {
      role: catalogRole,
      stateMachineType: sfn.StateMachineType.STANDARD,
      definitionBody: sfn.DefinitionBody.fromString(
        cdk.Stack.of(this).toJsonString({
          QueryLanguage: "JSONata",
          StartAt: "ChooseProvider",
          States: catalogStates,
        }),
      ),
      timeout: cdk.Duration.minutes(12),
    });
    // Use the same family/group bindings for EventBridge and the log-only
    // writer. Keep each sign-in family paired with its own connection machine
    // and ECS default group so no cross-provider combinations can match.
    const familyPrefix = cdk.Names.uniqueId(this);
    const stopOnlyRule = (
      id: string,
      tasks: StageTask[],
      machines: sfn.StateMachine[],
      { direct, stack }: { direct?: boolean; stack?: string } = {},
    ) => {
      const families = tasks.map(({ definition }) => {
        // SQL overrides Family on the L1, after the L2 computed its default.
        const family = (definition.node.defaultChild as ecs.CfnTaskDefinition)
          .family;
        if (!family || (!stack && !family.startsWith(familyPrefix))) {
          throw new Error(`unexpected task family for ${definition.node.path}`);
        }
        return family;
      });
      // As for native completion, use logical IDs to avoid a machine Ref.
      const machineIds = machines.map((machine) =>
        this.getLogicalId(machine.node.defaultChild as sfn.CfnStateMachine),
      );
      const group: (string | { prefix: string })[] = machineIds.map((name) => ({
        prefix: this.formatArn({
          service: "states",
          resource: "execution",
          resourceName: `${name}-`,
          arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
        }),
      }));
      if (direct) group.push(`family:${families[0]}`);
      if (stack) group.push(stack);
      const rule = new events.Rule(this, `ECSStopOnly${id}Rule`, {
        eventPattern: {
          source: ["aws.ecs"],
          detailType: ["ECS Task State Change"],
          detail: {
            clusterArn: [cluster.clusterArn],
            taskDefinitionArn: families.map((family) => ({
              prefix: this.formatArn({
                service: "ecs",
                resource: "task-definition",
                resourceName: `${family}:`,
                arnFormat: cdk.ArnFormat.SLASH_RESOURCE_NAME,
              }),
            })),
            lastStatus: ["STOPPED"],
            desiredStatus: ["STOPPED"],
            group,
          },
        },
        targets: [
          new targets.LambdaFunction(stoppedObserver, {
            retryAttempts: 3,
            maxEventAge: cdk.Duration.hours(24),
          }),
        ],
      });
      (rule.node.defaultChild as events.CfnRule).addResourceDependency(
        stoppedObserver.node.defaultChild as lambda.CfnFunction,
      );
      // Provisioning can run during stack creation and update. Its SQL task
      // needs the rule and its invoke permission before the custom resource runs.
      if (stack) historyReader.node.addDependency(rule);
      return {
        families: stack
          ? families
          : families.map((family) => family.slice(familyPrefix.length)),
        machines: machineIds,
      };
    };
    const workflows = [
      stopOnlyRule("Review", [prepareTask, publishTask], reportedMachines),
      stopOnlyRule(
        "Fixture",
        [fixturePrepareTask, fixturePublishTask, fixtureLaunchFailedTask],
        [fixtureMachine],
      ),
      stopOnlyRule("Catalog", catalogTasks, [catalogMachine]),
    ];
    const auth = Object.fromEntries(
      Object.entries(authTasks).map(([provider, task]) => {
        const { families, machines } = stopOnlyRule(
          `${capitalize(provider)}Auth`,
          [task],
          [connectionMachines[provider]],
          { direct: true },
        );
        return [machines[0], families[0]];
      }),
    );
    const sql = stopOnlyRule("SQL", [lifecycleSQL], [], {
      stack: this.stackId,
    });
    stoppedObserver.addEnvironment(
      "MAR_STOP_ONLY_TASKS",
      this.toJsonString({
        prefix: familyPrefix,
        workflows,
        auth,
        sql: { family: sql.families[0], stack: this.stackId },
      }),
    );
    const recorderMachines = [
      reviewMachine,
      fixtureMachine,
      ...(canaryMachine ? [canaryMachine] : []),
    ];
    const allRecorderMachines = (1 << recorderMachines.length) - 1;
    const fixtureRecorderMachine =
      1 << recorderMachines.indexOf(fixtureMachine);
    const reviewRecorderMachines = allRecorderMachines ^ fixtureRecorderMachine;
    const recorder = reviewRecorder(this, {
      bucket,
      repository,
      digest: props.imageDigests["review-status"],
      clusterArn: cluster.clusterArn,
      groupPrefixes: completionPrefixes,
      machines: recorderMachines,
      families: Object.fromEntries([
        ...nativeStages.map(({ task }) => [
          task.definition.family,
          allRecorderMachines,
        ]),
        ...workflows[0].families.map((family) => [
          familyPrefix + family,
          reviewRecorderMachines,
        ]),
        ...workflows[1].families.map((family) => [
          familyPrefix + family,
          fixtureRecorderMachine,
        ]),
      ]),
      lifecycleTable,
      lifecycleKey,
    });
    catalogMachine.grantStartExecution(management);
    management.addEnvironment(
      "MAR_CATALOG_MACHINE",
      catalogMachine.stateMachineArn,
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:ConditionCheckItem"],
        resources: [authTable.tableArn],
        conditions: {
          "ForAllValues:StringLike": {
            "dynamodb:LeadingKeys": ["connection:*"],
          },
        },
      }),
    );
    const refreshInput = events.RuleTargetInput.fromObject({
      operation: "catalog_refresh",
    });
    new events.Rule(this, "ModelCatalogConnected", {
      eventPattern: {
        source: ["aws.states"],
        detailType: ["Step Functions Execution Status Change"],
        detail: {
          status: ["SUCCEEDED"],
          stateMachineArn: Object.values(connectionMachines).map(
            (machine) => machine.stateMachineArn,
          ),
        },
      },
      targets: [
        new targets.LambdaFunction(management, { event: refreshInput }),
      ],
    });
    new events.Rule(this, "ModelCatalogDeployed", {
      eventPattern: {
        source: ["aws.cloudformation"],
        detailType: ["CloudFormation Stack Status Change"],
        detail: {
          "stack-id": [this.stackId],
          "status-details": { status: ["CREATE_COMPLETE", "UPDATE_COMPLETE"] },
        },
      },
      targets: [
        new targets.LambdaFunction(management, { event: refreshInput }),
      ],
    });
    const scheduleRole = new iam.Role(this, "ModelCatalogScheduleRole", {
      assumedBy: new iam.ServicePrincipal("scheduler.amazonaws.com"),
    });
    management.grantInvoke(scheduleRole);
    new scheduler.CfnSchedule(this, "ModelCatalogDaily", {
      scheduleExpression: "rate(1 day)",
      flexibleTimeWindow: { mode: "FLEXIBLE", maximumWindowInMinutes: 15 },
      target: {
        arn: management.functionArn,
        roleArn: scheduleRole.roleArn,
        input: JSON.stringify({ operation: "catalog_refresh" }),
        retryPolicy: {
          maximumEventAgeInSeconds: 3600,
          maximumRetryAttempts: 3,
        },
      },
    });
    const managementURL = management.addFunctionUrl({
      authType: lambda.FunctionUrlAuthType.NONE,
    });
    // No URL -> function environment reference: it would create a dependency cycle.
    // Runtime and CLI read this trusted URL directly from deployment outputs.
    new ssm.StringParameter(this, "ManagementOutputs", {
      parameterName: "/multi-agent-reviewer/management/outputs",
      stringValue: JSON.stringify({
        url: managementURL.url,
        webhook_url: webhookUrl.url,
      }),
    });
    new cdk.CfnOutput(this, "ManagementUrl", { value: managementURL.url });
    new cdk.CfnOutput(this, "ManagementAuthTable", {
      value: authTable.tableName,
    });
    reporting.addEnvironment("MAR_MANAGEMENT_URL", managementURL.url);

    // Retain only explicit non-secret runtime properties from their canonical
    // constructs. Webhook and CLI freeze this snapshot before scheduling;
    // it does not claim that mutable workflow routing or LATEST is pinned.
    const deployment = {
      schema_version: 1,
      image_repository: repository.repositoryUri,
      images: props.imageDigests,
      tasks: Object.fromEntries(
        Object.entries({
          prepare: prepareTask,
          extract: normalizationTask,
          normalize: consolidationTask,
          ...Object.fromEntries(
            Object.entries(normalizationTasks)
              .filter(([agent]) => agent !== "codex")
              .map(([agent, task]) => [`extract-${agent}`, task]),
          ),
          ...Object.fromEntries(
            Object.entries(consolidationTasks)
              .filter(([agent]) => agent !== "codex")
              .map(([agent, task]) => [`normalize-${agent}`, task]),
          ),
          finalize: publishTask,
          ...reviewTasks,
        }).map(([name, task]) => [
          name,
          {
            definition: task.definition.taskDefinitionArn,
            image: taskImages.get(task.definition),
            cpu: task.definition.cpu,
            memory_mib: task.definition.memoryMiB,
            timeout_seconds: task.timeoutSeconds,
          },
        ]),
      ),
      functions: Object.fromEntries(
        Object.entries({
          webhook,
          admission,
          reporting,
          reconciliation,
          prepare: prepareLambda,
          fixture_prepare: fixturePrepareLambda,
          // Listed so a reader of stored reviews can tell that the deployment
          // a review started under included the recorder.
          recorder,
        }).map(([name, fn]) => {
          const resource = fn.node.defaultChild as lambda.CfnFunction;
          return [
            name,
            {
              memory_mib: resource.memorySize,
              timeout_seconds: resource.timeout,
              reserved_concurrency: resource.reservedConcurrentExecutions,
            },
          ];
        }),
      ),
      workflow: WORKFLOW_RUNTIME,
    };
    const deploymentParameter = new ssm.StringParameter(
      this,
      "DeploymentSnapshot",
      {
        parameterName: "/multi-agent-reviewer/hosted/deployment",
        tier: ssm.ParameterTier.ADVANCED,
        stringValue: JSON.stringify(deployment),
      },
    );
    deploymentParameter.grantRead(webhook);
    deploymentParameter.grantRead(reporting);
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [deploymentParameter.parameterArn],
      }),
    );
    grantReadOnly(bucket, admission.role!, ["deployments/*.json"]);
    for (const task of [
      prepareTask,
      ...Object.values(consolidationTasks),
      publishTask,
    ]) {
      grantReadOnly(bucket, task.definition.taskRole, ["deployments/*.json"]);
    }

    const fixtureTasks = [
      fixturePrepareTask,
      fixtureReviewTask,
      fixtureNormalizationTask,
      fixtureConsolidationTask,
      fixturePublishTask,
    ];
    for (const task of fixtureTasks)
      task.definition.taskRole.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions: ["ecs:DescribeTasks"],
          conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
          resources: [
            this.formatArn({
              service: "ecs",
              resource: "task",
              resourceName: `${cluster.clusterName}/*`,
            }),
          ],
        }),
      );
    const outputs = {
      lifecycleSQL: lifecycleSQLBinding,
      historyCluster: aurora.clusterArn,
      historyReaderSecret: historyReaderSecret.secretArn,
      lifecycleReplayFunction: management.functionArn,
      lifecycleTable,
      deploymentParameter: deploymentParameter.parameterName,
      settingsTable: authTable.tableName,
      githubAppId: githubIdString(props.githubAppId),
      githubInstallationId: githubIdString(props.githubInstallationId),
      stateMachineArn: reviewMachine.stateMachineArn,
      fixtureStateMachineArn: fixtureMachine.stateMachineArn,
      lifecycleStatusFunction: reporting.functionArn,
      ...(canaryMachine
        ? {
            resumeCanaryStateMachineArn: canaryMachine.stateMachineArn,
            resumeCanaryRepository: canaryRepository,
          }
        : {}),
      clusterName: cluster.clusterName,
      bucket: props.artifactBucketName,
      claudeSetupTokenParameter: "/multi-agent-reviewer/claude/setup-token",
      authHandoffPrefix: "/multi-agent-reviewer/auth-handoff",
      auth: Object.fromEntries(
        Object.entries(authTasks).map(([provider, task]) => [
          provider,
          {
            taskDefinition: task.definition.taskDefinitionArn,
            subnets: vpc.publicSubnets.map((subnet) => subnet.subnetId),
            securityGroups: [task.securityGroup.securityGroupId],
          },
        ]),
      ),
    };
    new ssm.StringParameter(this, "HostedOutputs", {
      parameterName: "/multi-agent-reviewer/hosted/outputs",
      stringValue: JSON.stringify(outputs),
    });

    new cdk.CfnOutput(this, "StateMachineArn", {
      value: reviewMachine.stateMachineArn,
    });
    new cdk.CfnOutput(this, "FixtureStateMachineArn", {
      value: fixtureMachine.stateMachineArn,
    });
    new cdk.CfnOutput(this, "ClusterName", { value: cluster.clusterName });
    for (const child of this.node.findAll()) {
      if (
        child instanceof lambda.DockerImageFunction &&
        child !== authorizer &&
        child !== recorder
      ) {
        child.addEnvironment("MAR_LIFECYCLE_TABLE", lifecycleTable);
        if (child === management) {
          child.addEnvironment(
            "MAR_LIFECYCLE_URL",
            ssm.StringParameter.valueForStringParameter(
              this,
              "/multi-agent-reviewer/lifecycle/url",
            ),
          );
          child.addEnvironment("MAR_LIFECYCLE_CACHE", lifecycleCache);
          child.addEnvironment("MAR_LIFECYCLE_KEY", lifecycleKey);
          child.addEnvironment("MAR_CATALOG_URL", catalogURL.valueAsString);
        }
        if (child === management || child === webhook)
          child.addEnvironment(
            "MAR_LIFECYCLE_REPLAY",
            ssm.StringParameter.valueForStringParameter(
              this,
              "/multi-agent-reviewer/lifecycle/replay",
            ),
          );
        child.addToRolePolicy(
          new iam.PolicyStatement({
            actions: [
              "kms:Decrypt",
              "kms:Encrypt",
              "kms:GenerateDataKey",
              "kms:DescribeKey",
            ],
            resources: [lifecycleKey],
            conditions: {
              StringEquals: {
                "kms:ViaService": `dynamodb.${this.region}.amazonaws.com`,
              },
            },
          }),
        );
        child.addToRolePolicy(
          new iam.PolicyStatement({
            actions: [
              "dynamodb:GetItem",
              "dynamodb:Query",
              "dynamodb:ConditionCheckItem",
            ],
            resources: [
              this.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: lifecycleTable,
              }),
            ],
          }),
        );
        child.addToRolePolicy(
          new iam.PolicyStatement({
            actions: [
              "dynamodb:PutItem",
              "dynamodb:DeleteItem",
              "dynamodb:UpdateItem",
            ],
            resources: [
              this.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: lifecycleTable,
              }),
            ],
            conditions: {
              "ForAllValues:StringEquals": {
                "dynamodb:LeadingKeys": [
                  "lifecycle-writer",
                  "lifecycle-intent",
                  "lifecycle-delivery",
                  "lifecycle-availability",
                  "lifecycle-status",
                ],
              },
            },
          }),
        );
      }
      if (child instanceof ecs.FargateTaskDefinition) {
        child.defaultContainer?.addEnvironment(
          "MAR_LIFECYCLE_TABLE",
          lifecycleTable,
        );
        child.taskRole.addToPrincipalPolicy(
          new iam.PolicyStatement({
            actions: [
              "kms:Decrypt",
              "kms:Encrypt",
              "kms:GenerateDataKey",
              "kms:DescribeKey",
            ],
            resources: [lifecycleKey],
            conditions: {
              StringEquals: {
                "kms:ViaService": `dynamodb.${this.region}.amazonaws.com`,
              },
            },
          }),
        );
        child.taskRole.addToPrincipalPolicy(
          new iam.PolicyStatement({
            actions: [
              "dynamodb:GetItem",
              "dynamodb:Query",
              "dynamodb:ConditionCheckItem",
            ],
            resources: [
              this.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: lifecycleTable,
              }),
            ],
          }),
        );
        child.taskRole.addToPrincipalPolicy(
          new iam.PolicyStatement({
            actions: [
              "dynamodb:PutItem",
              "dynamodb:DeleteItem",
              "dynamodb:UpdateItem",
            ],
            resources: [
              this.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: lifecycleTable,
              }),
            ],
            conditions: {
              "ForAllValues:StringEquals": {
                "dynamodb:LeadingKeys": [
                  "lifecycle-writer",
                  "lifecycle-intent",
                  "lifecycle-delivery",
                  "lifecycle-availability",
                  "lifecycle-status",
                ],
              },
            },
          }),
        );
      }
    }
    for (const caller of [management, webhook])
      caller.addToRolePolicy(
        new iam.PolicyStatement({
          actions: ["lambda:InvokeFunction"],
          resources: [
            this.formatArn({
              service: "lambda",
              resource: "function",
              resourceName: "MultiAgentReviewerLifecycle-Replay*",
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ],
        }),
      );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject", "s3:PutObject"],
        resources: [`arn:${this.partition}:s3:::${lifecycleCache}/releases/*`],
      }),
    );
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["kms:Encrypt", "kms:Decrypt", "kms:GenerateDataKey"],
        resources: [lifecycleKey],
      }),
    );
    new cdk.CfnOutput(this, "HostedOutputsParameter", {
      value: "/multi-agent-reviewer/hosted/outputs",
    });
  }
}

function taskSecurityGroup(
  scope: Construct,
  id: string,
  vpc: ec2.Vpc,
): ec2.SecurityGroup {
  return new ec2.SecurityGroup(scope, id, {
    vpc,
    allowAllOutbound: true,
    description: id,
    allowAllIpv6Outbound: true,
  });
}

function accessPoint(
  fs: efs.FileSystem,
  id: string,
  p: string,
): efs.AccessPoint {
  return fs.addAccessPoint(id, {
    path: p,
    posixUser: { uid: "65532", gid: "65532" },
    createAcl: { ownerUid: "65532", ownerGid: "65532", permissions: "0700" },
  });
}

function capitalize(value: string): string {
  return value.charAt(0).toUpperCase() + value.slice(1);
}

interface TrustedOpts {
  cpu: number;
  memory: number;
  image: ecs.ContainerImage;
  command: string[];
  securityGroup: ec2.ISecurityGroup;
  bucket?: s3.IBucket;
  githubKey?: ssm.IStringParameter;
  githubAppId?: number;
  githubInstallationId?: number;
  s3WritePrefix?: string;
  s3CreatePatterns?: string[];
  // Exact keys written through artifacts.PutVerified: create, read back, and
  // list as an exact prefix to reconcile an ambiguous write.
  s3VerifiedWrites?: string[];
  s3ReadPatterns?: string[];
  databaseSecret?: secretsmanager.ISecret;
  claudeToken?: ssm.IStringParameter;
}

interface ProviderOpts {
  stageAgent?: string;
  cpu: number;
  memory: number;
  image: ecs.ContainerImage;
  command: string[];
  securityGroup: ec2.ISecurityGroup;
  bucket?: s3.IBucket;
  s3ReadPatterns?: string[];
  s3WritePrefix?: string;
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

function trustedStage(
  scope: Construct,
  id: string,
  opts: TrustedOpts,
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
  dropCaps(linux);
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
  if (opts.bucket && opts.s3WritePrefix) {
    grantCreateOnly(opts.bucket, task.taskRole, opts.s3WritePrefix);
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

function providerStage(
  scope: Construct,
  id: string,
  opts: ProviderOpts,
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
  dropCaps(linux);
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
  if (opts.bucket && opts.s3WritePrefix) {
    grantCreateOnly(opts.bucket, task.taskRole, opts.s3WritePrefix);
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

function dropCaps(linux: ecs.LinuxParameters): void {
  linux.dropCapabilities(
    ...DROPPED_CAPABILITIES.map((name) => {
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

function grantCreateOnly(
  bucket: s3.IBucket,
  role: iam.IRole,
  prefix: string,
): void {
  grantCreatePatterns(bucket, role, [prefix + "*"]);
}

function grantCreatePatterns(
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

function grantVerifiedWrites(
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
function grantExactListing(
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

function grantReadOnly(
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

interface MachineOpts {
  admission?: lambda.IFunction;
  reporting?: sqs.IQueue;
  joinReporting?: sqs.IQueue;
  // Trusted artifact reader that derives each branch's normalization status and
  // records caught normalization task failures. Never the native reconciler.
  normalizationStatus: lambda.IFunction;
  reconciliation: lambda.IFunction;
  imageRepository: string;
  imageRepositoryURI: string;
  bucket: s3.IBucket;
  vpc: ec2.Vpc;
  cluster: ecs.Cluster;
  prepare: StageTask;
  prepareLambda: lambda.IFunction;
  prepareSg: ec2.ISecurityGroup;
  reviewTasks: Record<string, StageTask>;
  modelSg: ec2.ISecurityGroup;
  normalization: StageTask;
  consolidation: StageTask;
  normalizationTasks?: Record<string, StageTask>;
  consolidationTasks?: Record<string, StageTask>;
  publish: StageTask;
  publishSg: ec2.ISecurityGroup;
  fixture: boolean;
  // Resume canary: live topology with fixture stage outcomes, limited to
  // this repository.
  canaryRepository?: string;
  fixtureLaunchFailedTask?: StageTask;
}

// Fixture stage outcomes run in the fixture workflow and the resume canary,
// never in the live review workflow.
function injectsOutcomes(opts: MachineOpts): boolean {
  return opts.fixture || opts.canaryRepository !== undefined;
}

function stateMachine(
  scope: Construct,
  id: string,
  opts: MachineOpts,
): sfn.StateMachine {
  const role = new iam.Role(scope, `${id}Role`, {
    assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
  });
  const defs = [
    opts.prepare.definition,
    opts.normalization.definition,
    opts.consolidation.definition,
    opts.publish.definition,
    ...Object.values(opts.reviewTasks).map((task) => task.definition),
    ...Object.values(opts.normalizationTasks ?? {}).map(
      (task) => task.definition,
    ),
    ...Object.values(opts.consolidationTasks ?? {}).map(
      (task) => task.definition,
    ),
    ...(opts.fixtureLaunchFailedTask
      ? [opts.fixtureLaunchFailedTask.definition]
      : []),
  ];
  for (const def of defs) {
    def.grantRun(role);
  }
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
      resources: [
        cdk.Stack.of(scope).formatArn({
          service: "events",
          resource: "rule",
          resourceName: "StepFunctionsGetEventsForECSTaskRule",
        }),
      ],
    }),
  );
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["ecs:DescribeTasks", "ecs:StopTask"],
      resources: ["*"],
      conditions: {
        ArnEquals: { "ecs:cluster": opts.cluster.clusterArn },
      },
    }),
  );

  opts.prepareLambda.grantInvoke(role);
  const definition = reviewDefinition(scope, id, opts);
  if (opts.reporting) opts.reporting.grantSendMessages(role);
  if (opts.joinReporting) opts.joinReporting.grantSendMessages(role);
  if (opts.admission) opts.admission.grantInvoke(role);
  opts.normalizationStatus.grantInvoke(role);
  opts.reconciliation.grantInvoke(role);
  return new sfn.StateMachine(scope, id, {
    stateMachineType: sfn.StateMachineType.STANDARD,
    role,
    definitionBody: sfn.DefinitionBody.fromChainable(definition),
    queryLanguage: sfn.QueryLanguage.JSONATA,
    timeout: cdk.Duration.seconds(WORKFLOW_RUNTIME.timeout_seconds),
  });
}

function reviewDefinition(
  scope: Construct,
  id: string,
  opts: MachineOpts,
): sfn.IChainable {
  const prepare = new sfn.CustomState(scope, `${id}Prepare`, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: opts.prepareLambda.functionArn,
        Payload: {
          request: prepareRequest(),
          execution_arn: "{% $states.context.Execution.Id %}",
          execution_deadline: executionDeadline(),
          stage_started_at: lambdaStartedAt(`${id}Prepare`),
          redrive_count:
            "{% $exists($states.context.Execution.RedriveCount) ? $states.context.Execution.RedriveCount : 0 %}",
        },
      },
      TimeoutSeconds: preparationRemaining(id),
      Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
      Output: "{% $states.input %}",
    },
  });
  (prepare as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  const prepareEntry = captureLambdaStart(scope, `${id}Prepare`, prepare);
  const fallback = ecsTask(
    scope,
    `${id}PrepareCapacityFallback`,
    opts.cluster,
    opts.vpc,
    opts.prepare,
    opts.prepareSg,
    900,
    prepareRequest(),
    true,
    true,
    id,
  );
  prepare.addCatch(fallback, {
    errors: ["PrepareCapacity"],
    outputs: "{% $states.input %}",
  });
  const map = new sfn.Map(scope, `${id}Providers`, {
    maxConcurrency: WORKFLOW_RUNTIME.provider_concurrency,
    queryLanguage: sfn.QueryLanguage.JSONATA,
    items: sfn.ProvideItems.jsonata("{% $states.input.providers %}"),
    jsonataItemSelector: itemSelector(
      injectsOutcomes(opts),
      opts.canaryRepository !== undefined,
    ),
    outputs:
      '{% $merge([$states.input, {"provider_results": $states.result}]) %}',
  });
  map.itemProcessor(branch(scope, id, opts));
  const caughtStage = (stage: "admission" | "prepare"): sfn.CatchProps => ({
    outputs: `{% $merge([$states.input, {"workflow_failure": {"stage": "${stage}", "error": $states.errorOutput.Error}}]) %}`,
  });
  const failed = new sfn.Fail(scope, `${id}Failed`, {
    error: "finalizer_failed",
  });
  const succeeded = new sfn.Succeed(scope, `${id}Succeeded`, {
    outputs:
      '{% {"orchestration": "completed", "run_id": $states.input.run_id, "review_result": $exists($states.input.review_result) ? $states.input.review_result : {"status": "unknown", "reason": "report unavailable; inspect retained artifacts"}} %}',
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const reportFailure = reportThen(
    scope,
    `${id}ReportFailure`,
    opts.reporting,
    failed,
    true,
  );
  const reportComplete = reportThen(
    scope,
    `${id}ReportComplete`,
    opts.reporting,
    succeeded,
    false,
    true,
  );
  const publish = guardedPullFlow(
    scope,
    id,
    opts,
    "Finalize",
    opts.publish,
    aggregateRequest(injectsOutcomes(opts), opts.fixture),
    reportComplete,
    reportFailure,
  );
  const reportConsolidated = reportThen(
    scope,
    `${id}ReportNormalized`,
    opts.reporting,
    publish,
  );
  const consolidate = agentStageFlow(
    scope,
    id,
    opts,
    "Normalize",
    opts.consolidation,
    opts.consolidationTasks,
    aggregateRequest(injectsOutcomes(opts), opts.fixture, true),
    reportConsolidated,
  );
  const reconciliationGate = new sfn.Choice(scope, `${id}ReconciliationGate`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const unreconciled = new sfn.Fail(scope, `${id}Unreconciled`, {
    error: "provider_reconciliation_failed",
    cause:
      "one or more provider outcomes could not be authoritatively reconciled",
  });
  // Every branch must report a reconciled native outcome. Normalize status
  // does not gate: Consolidate verifies every branch from durable artifacts and
  // commits the failed aggregate that blocks publication.
  reconciliationGate.when(
    sfn.Condition.jsonata(
      "{% $type($states.input.provider_results) = 'array' and $count($states.input.provider_results) > 0 and $count($states.input.provider_results) = $count($states.input.providers) and $count($states.input.provider_results[$type($) = 'object' and reconciliation = 'recorded']) = $count($states.input.providers) %}",
    ),
    reportThen(
      scope,
      `${id}ReportJoined`,
      opts.joinReporting ?? opts.reporting,
      consolidate,
      false,
      false,
      "passed",
      opts.fixture,
    ),
  );
  reconciliationGate.otherwise(
    reportThen(
      scope,
      `${id}ReportUnreconciled`,
      opts.joinReporting ?? opts.reporting,
      unreconciled,
      true,
      false,
      "blocked",
      opts.fixture,
    ),
  );
  map.next(reconciliationGate);
  if (opts.fixture) {
    prepare.next(map);
    fallback.next(map);
    return prepareEntry;
  }
  if (!opts.admission) throw new Error("Live reviews require admission Lambda");
  const admit = new sfn.CustomState(scope, `${id}Admission`, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: opts.admission.functionArn,
        Payload: `{% $merge([$states.input, {"stage_started_at": $${id}AdmissionStartedAt, "execution_deadline": $fromMillis($toMillis($states.context.Execution.StartTime) + ${WORKFLOW_RUNTIME.timeout_seconds * 1000})}]) %}`,
      },
      Output:
        '{% $merge([$states.input, {"admission_result": $states.result.Payload, "admission": $states.result.Payload.handoff}]) %}',
      TimeoutSeconds: lambdaRemaining(`${id}Admission`, 60),
      Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
    },
  });
  (admit as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  const admissionDecision = new sfn.Choice(scope, `${id}AdmissionDecision`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  admissionDecision.when(
    sfn.Condition.jsonata(
      '{% $states.input.admission_result.decision = "accepted" %}',
    ),
    prepareEntry,
  );
  admissionDecision.when(
    sfn.Condition.jsonata(
      '{% $states.input.admission_result.decision = "duplicate_head" %}',
    ),
    new sfn.Succeed(scope, `${id}AdmissionDuplicate`, {
      queryLanguage: sfn.QueryLanguage.JSONATA,
      outputs: '{% "duplicate_head" %}',
    }),
  );
  admissionDecision.when(
    sfn.Condition.jsonata(
      '{% $states.input.admission_result.decision = "review_limit_reached" %}',
    ),
    new sfn.Succeed(scope, `${id}AdmissionLimit`, {
      queryLanguage: sfn.QueryLanguage.JSONATA,
      outputs: '{% "review_limit_reached" %}',
    }),
  );
  admissionDecision.when(
    sfn.Condition.jsonata(
      '{% $states.input.admission_result.decision = "no_changes" %}',
    ),
    new sfn.Succeed(scope, `${id}AdmissionNoChanges`, {
      queryLanguage: sfn.QueryLanguage.JSONATA,
      outputs: '{% "no_changes" %}',
    }),
  );
  admissionDecision.otherwise(
    new sfn.Fail(scope, `${id}InvalidAdmission`, {
      error: "invalid_admission_result",
    }),
  );
  const preparationFailed = new sfn.Fail(scope, `${id}PreparationFailed`, {
    error: "prepare_failed",
  });
  const reportPreparationFailure = reportThen(
    scope,
    `${id}ReportPreparationFailure`,
    opts.reporting,
    preparationFailed,
    true,
  );
  prepare.addCatch(reportPreparationFailure, caughtStage("prepare"));
  fallback.addCatch(reportPreparationFailure, caughtStage("prepare"));
  admit.addCatch(reportPreparationFailure, caughtStage("admission"));
  const reportPrepared = reportThen(
    scope,
    `${id}ReportPrepared`,
    opts.reporting,
    map,
  );
  prepare.next(reportPrepared);
  fallback.next(reportPrepared);
  admit.next(admissionDecision);
  const mode = new sfn.Choice(scope, `${id}RecoveryMode`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  mode.when(
    sfn.Condition.jsonata(
      "{% $exists($states.input.recovery.generation) and $states.input.recovery.generation > 0 %}",
    ),
    reportThen(scope, `${id}ReportRecovery`, opts.reporting, map),
  );
  mode.otherwise(captureLambdaStart(scope, `${id}Admission`, admit));
  if (opts.canaryRepository === undefined) return mode;
  // Operator starts and their recoveries serve only the configured
  // repository; anything else fails before any stage runs.
  const target = new sfn.Choice(scope, `${id}CanaryTarget`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  target.when(
    sfn.Condition.jsonata(
      `{% $type($states.input.repository) = 'string' and $lowercase($states.input.repository) = '${opts.canaryRepository.toLowerCase()}' and $not($exists($states.input.automatic) and $states.input.automatic = true) %}`,
    ),
    mode,
  );
  return target.otherwise(
    new sfn.Fail(scope, `${id}CanaryTargetRejected`, {
      error: "resume_canary_target_rejected",
    }),
  );
}

function itemSelector(fixture: boolean, canary = false): string {
  // A resume canary injects failures into its original attempt only; every
  // recovery generation then succeeds.
  const injected =
    '$exists($states.context.Map.Item.Value.product_outcome) ? $states.context.Map.Item.Value.product_outcome : "success"';
  const productOutcome = !fixture
    ? '""'
    : canary
      ? `($exists($states.input.recovery.generation) and $states.input.recovery.generation > 0) ? "success" : (${injected})`
      : injected;
  return `{% {
    "run_id": $states.input.run_id,
    "bucket": $states.input.bucket,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "provider": $states.context.Map.Item.Value.provider,
    "reviewer_id": $exists($states.context.Map.Item.Value.reviewer_id) ? $states.context.Map.Item.Value.reviewer_id : $states.context.Map.Item.Value.provider,
    "provider_attempt_id": $states.context.Map.Item.Value.provider_attempt_id,
 "reuse_native": $exists($states.context.Map.Item.Value.reuse_native) ? $states.context.Map.Item.Value.reuse_native : false,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "normalizer_agent": ${stageAgentExpression("normalization")},
    "product_outcome": ${productOutcome},
    "fixture": ${fixture}
  } %}`;
}

function jsonataList(values: readonly string[]): string {
  return `[${values.map((value) => `'${value}'`).join(", ")}]`;
}

// Each branch runs Review, reconciles, then runs Normalize independently of siblings.
// Every failure is caught, so the Map never cancels other branches, and each
// branch ends with one typed result for the join.
function branch(
  scope: Construct,
  id: string,
  opts: MachineOpts,
): sfn.IChainable {
  const identity = `"reviewer_id": $states.input.reviewer_id,
    "provider": $states.input.provider,
    "provider_attempt_id": $states.input.provider_attempt_id`;
  // Carries the Step Functions error name only, never its Cause. A provider
  // with no launch flow has no reconciliation and names itself.
  const unreconciled = new sfn.Pass(scope, `${id}BranchUnreconciled`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: `{% {
    ${identity},
    "reconciliation": "unreconciled",
    "extraction": "skipped_native_failure",
    "unreconciled_error": $exists($states.input.reconciliation.failure.Error) ? $states.input.reconciliation.failure.Error : "unknown_provider"
  } %}`,
  });
  // Only the trusted reader's typed status for this branch survives; any other
  // value, or none because reporting failed, is an explicit failure.
  const result = new sfn.Pass(scope, `${id}BranchResult`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: `{% {
    ${identity},
    "reconciliation": "recorded",
    "extraction": $states.input.extraction_status in ${jsonataList(NORMALIZATION_STATUSES)} ? $states.input.extraction_status : "failed",
    "extraction_report_error": $states.input.extraction_report_error
  } %}`,
  });
  const report = reportNormalization(
    scope,
    `${id}ReportExtraction`,
    opts.normalizationStatus,
    result,
  );
  const firstNormalize = agentStageFlow(
    scope,
    id,
    opts,
    "Extract",
    opts.normalization,
    opts.normalizationTasks,
    normalizationRequest(injectsOutcomes(opts)),
    report,
  );
  const normalization = new sfn.Choice(scope, `${id}ExtractionChoice`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  // The provider report verified a committed native failure for this branch:
  // report that Normalize was skipped without launching a task. Any other recorded
  // outcome, including an unverified one, runs Normalize and the task's own guard
  // still skips a failure.
  normalization.when(
    sfn.Condition.jsonata(
      "{% $states.input.reconciliation.status = 'recorded' and $states.input.native_outcome = 'failed' %}",
    ),
    report,
  );
  normalization.when(
    sfn.Condition.jsonata(
      "{% $states.input.reconciliation.status = 'recorded' %}",
    ),
    firstNormalize!,
  );
  normalization.otherwise(unreconciled);
  const reported = reportThen(
    scope,
    `${id}ReportProvider`,
    opts.reporting,
    normalization,
    false,
    false,
    undefined,
    false,
    true,
  );
  const reviewChoice = new sfn.Choice(scope, `${id}ReviewChoice`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
    const normal = providerLaunchFlow(
      scope,
      `${id}${capitalize(provider)}`,
      opts,
      opts.reviewTasks[provider],
      reported,
    );
    let review: sfn.IChainable = normal;
    if (opts.fixture && opts.fixtureLaunchFailedTask) {
      const launchChoice = new sfn.Choice(
        scope,
        `${id}${capitalize(provider)}FixtureLaunchChoice`,
        { queryLanguage: sfn.QueryLanguage.JSONATA },
      );
      launchChoice.when(
        sfn.Condition.jsonata(
          "{% $states.input.product_outcome = 'launch_failed' %}",
        ),
        providerLaunchFlow(
          scope,
          `${id}${capitalize(provider)}LaunchFixture`,
          opts,
          opts.fixtureLaunchFailedTask,
          reported,
        ),
      );
      launchChoice.otherwise(normal);
      review = launchChoice;
    }
    reviewChoice.when(
      sfn.Condition.jsonata(`{% $states.input.provider = '${provider}' %}`),
      review,
    );
  }
  reviewChoice.otherwise(unreconciled);
  const reuse = new sfn.Choice(scope, `${id}ReuseNative`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  reuse.when(
    sfn.Condition.jsonata("{% $states.input.reuse_native = true %}"),
    firstNormalize!,
  );
  return reuse.otherwise(reviewChoice);
}

// Only Lambda invocation failures retry. A retry may follow executed work,
// so every attempt also receives the once-captured original stage start.
const LAMBDA_INVOCATION_RETRY = {
  ErrorEquals: [
    "Lambda.ServiceException",
    "Lambda.AWSLambdaException",
    "Lambda.SdkClientException",
  ],
  IntervalSeconds: 1,
  BackoffRate: 2,
  MaxDelaySeconds: 2,
  JitterStrategy: "FULL",
  MaxAttempts: 2,
};

const LAMBDA_CAPACITY_RETRY = {
  ErrorEquals: ["Lambda.TooManyRequestsException"],
  IntervalSeconds: 1,
  BackoffRate: 2,
  MaxDelaySeconds: 10,
  JitterStrategy: "FULL",
  MaxAttempts: 12,
};

// Keep the original work budget and its response allowance across retries;
// neither may extend the execution hour. The handler still stops work earlier.
function lambdaRemaining(
  id: string,
  seconds: number,
  responseSeconds = 5,
): string {
  return `{% $max([1, $floor(($min([$toMillis($${id}StartedAt) + ${(seconds + responseSeconds) * 1000}, $toMillis($states.context.Execution.StartTime) + 3600000]) - $millis()) / 1000)]) %}`;
}

// Assign before invocation rather than on the retried Task: neither a caller's
// input nor another attempt can reset this stage's budget. Unique variables
// also keep Map branches independent of parent reporting stages.
function captureLambdaStart(
  scope: Construct,
  id: string,
  task: sfn.CustomState,
): sfn.Chain {
  return sfn.Chain.start(
    new sfn.Pass(scope, `${id}Budget`, {
      queryLanguage: sfn.QueryLanguage.JSONATA,
      assign: { [`${id}StartedAt`]: "{% $states.context.State.EnteredTime %}" },
    }),
  ).next(task);
}

// Redrive resets timeout counters, but has a distinct RedriveTime. Always
// derive the absolute bound from the original execution context, never input.
function executionDeadline(): string {
  return `{% $fromMillis($toMillis($states.context.Execution.StartTime) + ${WORKFLOW_RUNTIME.timeout_seconds * 1000}) %}`;
}

function lambdaStartedAt(id: string): string {
  return `{% $${id}StartedAt %}`;
}

// The normalization task exits 0 for verified success, a committed failed
// manifest, and a skipped native failure alike, so the trusted reporting reader
// derives the status from durable artifacts. It records a caught task failure
// (task ARN, cause) first and binds the identity to the execution input.
function reportNormalization(
  scope: Construct,
  id: string,
  fn: lambda.IFunction,
  next: sfn.IChainable,
): sfn.Chain {
  const report = new sfn.CustomState(scope, id, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: fn.functionArn,
        Payload: {
          stage_started_at: lambdaStartedAt(id),
          execution_deadline: executionDeadline(),
          execution_arn: "{% $states.context.Execution.Id %}",
          // Host-owned task failure fields match the reporting API.
          extraction:
            '{% {"reviewer_id": $states.input.reviewer_id, "provider": $states.input.provider, "provider_attempt_id": $states.input.provider_attempt_id, "task_failure": $exists($states.input.extraction_failure) ? {"error": $states.input.extraction_failure.Error, "cause": $exists($states.input.extraction_failure.Cause) ? $states.input.extraction_failure.Cause : ""} : null} %}',
        },
      },
      // Accept the status only for this branch's identity and native outcome.
      Output:
        '{% $merge([$states.input, {"extraction_status": $states.result.Payload.branch.reviewer_id = $states.input.reviewer_id and $states.result.Payload.branch.provider = $states.input.provider and $states.result.Payload.branch.provider_attempt_id = $states.input.provider_attempt_id and $states.result.Payload.branch.reconciliation = "recorded" ? $states.result.Payload.branch.extraction : "failed"}]) %}',
      TimeoutSeconds: lambdaRemaining(id, 90, 10),
      Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
    },
  });
  (report as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  report.addCatch(next, {
    outputs:
      '{% $merge([$states.input, {"extraction_report_error": $states.errorOutput.Error}]) %}',
  });
  report.next(next);
  return captureLambdaStart(scope, id, report);
}

// Only a trusted pre-start pull verdict admits another launch. Both model
// stages share the normalization policy: three launches, 15/30-second waits, and
// removal of the old failure before recovery. Started work is never retried.
function stageAgentExpression(stage: "normalization" | "combination"): string {
  return `$exists($states.input.stage_agents.${stage}) ? $states.input.stage_agents.${stage} : ($exists($states.input.settings.settings.${stage}.agent) ? $states.input.settings.settings.${stage}.agent : "codex")`;
}

function agentStageFlow(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  stage: "Extract" | "Normalize",
  fixtureTask: StageTask,
  tasks: Record<string, StageTask> | undefined,
  request: string,
  next: sfn.IChainable,
): sfn.IChainable {
  if (!tasks) {
    if (!opts.fixture && !opts.canaryRepository)
      throw new Error(`${id} requires tasks for every stage agent`);
    return guardedPullFlow(scope, id, opts, stage, fixtureTask, request, next);
  }
  const choice = new sfn.Choice(scope, `${id}${stage}Agent`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const selected =
    stage === "Extract"
      ? "$states.input.normalizer_agent"
      : `(${stageAgentExpression("combination")})`;
  for (const [agent, task] of Object.entries(tasks)) {
    const taskId =
      agent === "codex" ? id : `${id}${stage}Agent${capitalize(agent)}`;
    choice.when(
      sfn.Condition.jsonata(`{% ${selected} = '${agent}' %}`),
      guardedPullFlow(scope, taskId, opts, stage, task, request, next),
    );
  }
  return choice.otherwise(
    new sfn.Fail(scope, `${id}${stage}AgentInvalid`, {
      error: "invalid_stage_agent",
      cause: "The scheduled stage agent is missing or unsupported",
    }),
  );
}

function guardedPullFlow(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  stage: "Extract" | "Normalize" | "Finalize",
  task: StageTask,
  request: string,
  next: sfn.IChainable,
  failureDestination?: sfn.IChainable,
): sfn.CustomState {
  if (!task.expectedImage)
    throw new Error(`${id} ${stage} is missing its pinned image identity`);
  const prefix =
    stage === "Extract"
      ? "extraction"
      : stage === "Normalize"
        ? "normalization"
        : "finalization";
  const failure = `${prefix}_failure`;
  const retry = `${prefix}_retry`;
  // Aggregate reporting derives failures from durable completion artifacts.
  // Branch normalization reporting still needs its caught ECS failure contract.
  const completed =
    stage === "Normalize"
      ? new sfn.Pass(scope, `${id}${stage}Complete`, {
          queryLanguage: sfn.QueryLanguage.JSONATA,
          outputs: `{% $sift($states.input, function($v, $k) {$k != "${failure}" and $k != "${retry}"}) %}`,
        })
      : undefined;
  completed?.next(next);
  const exit = completed ?? next;
  const failedInput =
    stage === "Finalize" && failureDestination
      ? new sfn.Pass(scope, `${id}${stage}FailedInput`, {
          queryLanguage: sfn.QueryLanguage.JSONATA,
          outputs: `{% $sift($states.input, function($v, $k) {$k != "${failure}" and $k != "${retry}"}) %}`,
        })
      : undefined;
  failedInput?.next(failureDestination!);
  const failed = failedInput ?? failureDestination ?? exit;
  let first!: sfn.CustomState;
  let previousRetryInput: sfn.Pass | undefined;
  for (let attempt = 0; attempt < 3; attempt++) {
    const launch = ecsTask(
      scope,
      attempt === 0 ? `${id}${stage}` : `${id}${stage}Retry${attempt + 1}`,
      opts.cluster,
      opts.vpc,
      task,
      stage === "Finalize" ? opts.publishSg : opts.modelSg,
      stage === "Finalize" ? 5 * 60 : 45 * 60,
      request,
      stage !== "Finalize",
    );
    if (attempt === 0) first = launch;
    if (previousRetryInput) previousRetryInput.next(launch);
    launch.next(exit);
    const caught = {
      outputs: `{% $merge([$states.input, {"${failure}": $states.errorOutput}]) %}`,
    };
    if (attempt === 2) {
      launch.addCatch(
        failed,
        stage === "Normalize" || stage === "Finalize"
          ? { outputs: "{% $states.input %}" }
          : caught,
      );
      break;
    }
    const probe = stageRetryProbe(
      scope,
      `${id}${stage}RetryProbe${attempt + 1}`,
      opts,
      stage,
      task,
    );
    launch.addCatch(probe, caught);
    const decision = new sfn.Choice(
      scope,
      `${id}${stage}RetryChoice${attempt + 1}`,
      { queryLanguage: sfn.QueryLanguage.JSONATA },
    );
    probe.next(decision);
    const wait = new sfn.Wait(scope, `${id}${stage}RetryWait${attempt + 1}`, {
      time: sfn.WaitTime.duration(cdk.Duration.seconds(15 * (attempt + 1))),
      queryLanguage: sfn.QueryLanguage.JSONATA,
    });
    decision.when(
      sfn.Condition.jsonata(`{% $states.input.${retry} = true %}`),
      wait,
    );
    decision.otherwise(failed);
    (probe.endStates[0] as sfn.CustomState).addCatch(failed, {
      outputs: "{% $states.input %}",
    });
    const retryInput = new sfn.Pass(
      scope,
      `${id}${stage}RetryInput${attempt + 1}`,
      {
        queryLanguage: sfn.QueryLanguage.JSONATA,
        outputs: `{% $sift($states.input, function($v, $k) {$k != "${failure}" and $k != "${retry}"}) %}`,
      },
    );
    wait.next(retryInput);
    previousRetryInput = retryInput;
  }
  return first;
}

function stageRetryProbe(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  stage: "Extract" | "Normalize" | "Finalize",
  task: StageTask,
): sfn.Chain {
  const prefix =
    stage === "Extract"
      ? "extraction"
      : stage === "Normalize"
        ? "normalization"
        : "finalization";
  const taskFailure = {
    error: `{% $states.input.${prefix}_failure.Error %}`,
    cause: `{% $exists($states.input.${prefix}_failure.Cause) ? $states.input.${prefix}_failure.Cause : '' %}`,
  };
  const identity = {
    cluster_arn: opts.cluster.clusterArn,
    task_definition_arn: task.definition.taskDefinitionArn,
    image: task.expectedImage,
  };
  const payload =
    stage === "Extract"
      ? {
          extraction: {
            reviewer_id: "{% $states.input.reviewer_id %}",
            provider: "{% $states.input.provider %}",
            provider_attempt_id: "{% $states.input.provider_attempt_id %}",
            task_failure: taskFailure,
            retry_probe: identity,
          },
        }
      : {
          [prefix]: {
            task_failure: taskFailure,
            task: identity,
            fixture: injectsOutcomes(opts),
            skip_github: opts.fixture,
          },
        };
  const probe = new sfn.CustomState(scope, id, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: opts.normalizationStatus.functionArn,
        Payload: {
          stage_started_at: lambdaStartedAt(id),
          execution_deadline: executionDeadline(),
          execution_arn: "{% $states.context.Execution.Id %}",
          ...payload,
        },
      },
      Output:
        stage === "Finalize"
          ? `{% $merge([$sift($states.input, function($v, $k) {$k != "${prefix}_failure"}), {"${prefix}_retry": $states.result.Payload.${prefix}_retry = true}]) %}`
          : `{% $merge([$states.input, {"${prefix}_retry": $states.result.Payload.${prefix}_retry = true}]) %}`,
      TimeoutSeconds: lambdaRemaining(id, 90, 10),
      // Share the least-privileged serialized host probe and invocation budget.
      Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
    },
  });
  (probe as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  return captureLambdaStart(scope, id, probe);
}

function providerLaunchFlow(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  task: StageTask,
  reported: sfn.IChainable,
): sfn.IChainable {
  if (!task.expectedImage || !task.imageDigest) {
    throw new Error(`${id} is missing its expected immutable image identity`);
  }
  const completed = new sfn.Pass(scope, `${id}Completed`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs:
      '{% $merge([$states.input, {"reconciliation": {"status": "recorded"}}]) %}',
  });
  completed.next(reported);
  const unresolved = new sfn.Pass(scope, `${id}Unresolved`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs:
      '{% $merge([$states.input, {"reconciliation": {"status": "unreconciled", "failure": $exists($states.input.reconciliation_failure) ? $states.input.reconciliation_failure : {"Error": "InvalidReconciliationResult", "Cause": "launch reconciler returned an unknown, missing, or out-of-range status"}}}]) %}',
  });
  unresolved.next(reported);
  let first: sfn.CustomState | undefined;
  let previousRetry: sfn.Choice | undefined;
  for (let attempt = 0; attempt <= MAX_LAUNCH_ATTEMPT; attempt++) {
    const review = ecsTask(
      scope,
      `${id}Review${attempt + 1}`,
      opts.cluster,
      opts.vpc,
      task,
      opts.modelSg,
      45 * 60,
      reviewRequest(injectsOutcomes(opts)),
      false,
    );
    const reconcile = reconcileLaunch(
      scope,
      `${id}Reconcile${attempt + 1}`,
      opts,
      task,
      attempt,
      unresolved,
    );
    review.addCatch(reconcile, {
      outputs: `{% $merge([$states.input, {"launch_failure": $states.errorOutput, "launch_attempt": ${attempt}}]) %}`,
    });
    review.next(completed);
    if (!first) first = review;
    if (previousRetry) {
      previousRetry.when(
        sfn.Condition.jsonata(
          "{% $states.input.reconciliation.status = 'retry' %}",
        ),
        review,
      );
      previousRetry.otherwise(unresolved);
    }
    const decision = new sfn.Choice(scope, `${id}RetryChoice${attempt + 1}`, {
      queryLanguage: sfn.QueryLanguage.JSONATA,
    });
    reconcile.next(decision);
    decision.when(
      sfn.Condition.jsonata(
        "{% $states.input.reconciliation.status = 'recorded' %}",
      ),
      reported,
    );
    previousRetry = decision;
  }
  // The reconciler cannot return retry for the last launch attempt. Fail closed if a
  // malformed or newer handler violates that bounded contract.
  previousRetry!.otherwise(unresolved);
  return first!;
}

function reconcileLaunch(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  task: StageTask,
  attempt: number,
  unreconciledNext: sfn.IChainable,
): sfn.Chain {
  const reconcile = new sfn.CustomState(scope, id, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: opts.reconciliation.functionArn,
        Payload: {
          run_id: "{% $states.input.run_id %}",
          bucket: "{% $states.input.bucket %}",
          provider: "{% $states.input.provider %}",
          reviewer_id:
            "{% $exists($states.input.reviewer_id) ? $states.input.reviewer_id : $states.input.provider %}",
          provider_attempt_id: "{% $states.input.provider_attempt_id %}",
          stage_started_at: lambdaStartedAt(id),
          execution_deadline: executionDeadline(),
          execution_arn: "{% $states.context.Execution.Id %}",
          error: "{% $states.input.launch_failure.Error %}",
          cause:
            "{% $exists($states.input.launch_failure.Cause) ? $states.input.launch_failure.Cause : '' %}",
          expected_cluster: opts.cluster.clusterArn,
          expected_task_definition: task.definition.taskDefinitionArn,
          expected_execution_role: task.definition.executionRole!.roleArn,
          expected_image: task.expectedImage,
          image_repository: opts.imageRepository,
          image_repository_uri: opts.imageRepositoryURI,
          image_digest: task.imageDigest,
          launch_attempt: attempt,
          fixture: opts.fixture,
        },
      },
      Output:
        '{% $merge([$sift($states.input, function($v, $k) {$k != "launch_failure"}), {"reconciliation": $states.result.Payload}]) %}',
      TimeoutSeconds: lambdaRemaining(id, 30),
      Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
    },
  });
  (reconcile as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  reconcile.addCatch(unreconciledNext, {
    outputs:
      '{% $merge([$sift($states.input, function($v, $k) {$k != "launch_failure"}), {"reconciliation_failure": $states.errorOutput, "reconciliation": {"status": "unreconciled", "failure": $states.errorOutput}}]) %}',
  });
  return captureLambdaStart(scope, id, reconcile);
}

function reportThen(
  scope: Construct,
  id: string,
  queue: sqs.IQueue | undefined,
  next: sfn.IChainable,
  failed = false,
  retainResult = false,
  joinDecision?: "passed" | "blocked",
  fixtureJoin = false,
  branchOutcome = false,
): sfn.IChainable {
  if (!queue) return next;
  // Only the reporter's verified outcome for this exact branch is kept.
  const output = branchOutcome
    ? '{% $merge([$states.input, {"native_outcome": ($n := $states.result.native; $n.reviewer_id = $states.input.reviewer_id and $n.provider = $states.input.provider and $n.provider_attempt_id = $states.input.provider_attempt_id and $n.outcome in ["success", "failed"] ? $n.outcome : "unverified")}]) %}'
    : retainResult
      ? '{% $merge([$states.input, {"review_result": $states.result}]) %}'
      : "{% $states.input %}";
  const report = new sfn.CustomState(scope, id, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
      Arguments: {
        QueueUrl: queue.queueUrl,
        MessageGroupId: "review-status",
        MessageBody: {
          version: 1,
          kind: "workflow",
          task_token: "{% $states.context.Task.Token %}",
          deadline: executionDeadline(),
          event: {
            execution_deadline: executionDeadline(),
            execution_arn: "{% $states.context.Execution.Id %}",
            failed,
            workflow_failure:
              "{% $exists($states.input.workflow_failure) ? $states.input.workflow_failure : null %}",
            ...(fixtureJoin ? { fixture_join: true } : {}),
            ...(branchOutcome
              ? {
                  provider_branch:
                    '{% {"reviewer_id": $states.input.reviewer_id, "provider": $states.input.provider, "provider_attempt_id": $states.input.provider_attempt_id} %}',
                }
              : {}),
            ...(joinDecision
              ? {
                  join: {
                    decision: joinDecision,
                    results: "{% $states.input.provider_results %}",
                  },
                }
              : {}),
          },
        },
      },
      Output: output,
      TimeoutSeconds: `{% $max([1, $min([1200, $floor(($toMillis($states.context.Execution.StartTime) + 3600000 - $millis()) / 1000)])]) %}`,
      // Do not automatically re-enqueue a report after an ambiguous send or
      // callback failure. Lambda pre-start capacity retries are independent.
    },
  });
  (report as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  // The queue worker logs reporting errors. Failed invocations are also retained in
  // execution history, but cannot change the underlying review's outcome.
  report.addCatch(next, { outputs: "{% $states.input %}" });
  report.next(next);
  return report;
}

function preparationDeadline(id: string): string {
  return `$min([$toMillis($${id}PrepareStartedAt) + 900000, $toMillis($states.context.Execution.StartTime) + 3600000])`;
}
function preparationRemaining(id: string): string {
  return `{% $max([1, $floor((${preparationDeadline(id)} - $millis()) / 1000)]) %}`;
}

function ecsTask(
  scope: Construct,
  id: string,
  cluster: ecs.Cluster,
  vpc: ec2.Vpc,
  task: StageTask,
  sg: ec2.ISecurityGroup,
  timeoutSeconds: number,
  request: string = "{% $string($states.input) %}",
  retryTransient = true,
  reviewExecution = true,
  preparationId?: string,
): sfn.CustomState {
  task.timeoutSeconds = timeoutSeconds;
  const state: Record<string, unknown> = {
    Type: "Task",
    QueryLanguage: "JSONata",
    Resource: "arn:aws:states:::ecs:runTask.sync",
    Arguments: {
      Cluster: cluster.clusterArn,
      TaskDefinition: task.definition.taskDefinitionArn,
      Group: "{% $states.context.Execution.Id %}",
      LaunchType: "FARGATE",
      PlatformVersion: WORKFLOW_RUNTIME.platform_version,
      NetworkConfiguration: {
        AwsvpcConfiguration: {
          Subnets: vpc.publicSubnets.map((subnet) => subnet.subnetId),
          SecurityGroups: [sg.securityGroupId],
          AssignPublicIp: "ENABLED",
        },
      },
      Overrides: {
        ContainerOverrides: [
          {
            Name: "host",
            Environment: [
              {
                Name: "MAR_CLOUD_REQUEST",
                Value: request,
              },
              {
                Name: "MAR_LIFECYCLE_PARENT",
                Value: "{% $states.context.Execution.Id %}",
              },
              ...(reviewExecution
                ? [
                    {
                      Name: "MAR_EXECUTION_DEADLINE",
                      Value: executionDeadline(),
                    },
                  ]
                : []),
              ...(preparationId
                ? [
                    {
                      Name: "MAR_PREPARATION_DEADLINE",
                      Value: `{% $fromMillis(${preparationDeadline(preparationId)} - 5000) %}`,
                    },
                  ]
                : []),
              ...(task.completionBroker
                ? [
                    {
                      Name: "MAR_ECS_COMPLETION_TOKEN",
                      Value: "{% $states.context.Task.Token %}",
                    },
                    {
                      Name: "MAR_ECS_COMPLETION_BROKER",
                      Value: task.completionBroker,
                    },
                    // Captured at the original stage entry; neither .sync retries
                    // nor redrive grant another hour. PR1 also transports its cap.
                    {
                      Name: "MAR_ECS_COMPLETION_DEADLINE",
                      Value: `{% $fromMillis($min([$toMillis($states.context.State.EnteredTime) + ${timeoutSeconds * 1000}, $toMillis($states.context.Execution.StartTime) + 3600000])) %}`,
                    },
                  ]
                : []),
            ],
          },
        ],
      },
    },
    TimeoutSeconds: preparationId
      ? preparationRemaining(preparationId)
      : timeoutSeconds,
    Output: "{% $states.input %}",
  };
  // Pre-start ECS API/capacity transients only; executed task failures never replay.
  const retries: Array<Record<string, unknown>> = [
    {
      ErrorEquals: [
        "ECS.AmazonECSException",
        "ECS.ServerException",
        "AmazonECS.Unknown",
      ],
      IntervalSeconds: 5,
      MaxAttempts: 5,
      BackoffRate: 2.0,
    },
  ];
  if (retryTransient) state.Retry = retries;
  const custom = new sfn.CustomState(scope, id, { stateJson: state });
  // CustomState does not take queryLanguage, so Catch Output is omitted unless set.
  (custom as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  return custom;
}

function prepareRequest(): string {
  return `{% $string({
    "admission": $exists($states.input.admission) ? $states.input.admission : null,
    "automatic": $exists($states.input.automatic) ? $states.input.automatic : false,
    "lifecycle_epoch": $exists($states.input.lifecycle_epoch) ? $states.input.lifecycle_epoch : 0,
    "settings": $exists($states.input.settings) ? $states.input.settings : null,
    "stored_input": $exists($states.input.stored_input) ? $states.input.stored_input : null,
 "stored_input_path": $exists($states.input.stored_input_path) ? $states.input.stored_input_path : "",
    "run_id": $states.input.run_id,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "bucket": $states.input.bucket,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "providers": $exists($states.input.stored_input) ? null : $states.input.providers
  }) %}`;
}

function reviewRequest(fixture: boolean): string {
  return `{% $string({
		"run_id": $states.input.run_id,
		"repository": $states.input.repository,
		"pull_number": $states.input.pull_number,
		"bucket": $states.input.bucket,
		"provider": $states.input.provider,
		"reviewer_id": $exists($states.input.reviewer_id) ? $states.input.reviewer_id : $states.input.provider,
		"provider_attempt_id": $states.input.provider_attempt_id,
		"product_outcome": $states.input.product_outcome,
		"fixture": ${fixture}
	}) %}`;
}

// Identity only: the source, model and effort come from committed artifacts.
function normalizationRequest(fixture: boolean): string {
  const injected = fixture
    ? '"product_outcome": $exists($states.input.product_outcome) ? $states.input.product_outcome : "",'
    : "";
  return `{% $string({
    "run_id": $states.input.run_id,
    "agent": $exists($states.input.normalizer_agent) ? $states.input.normalizer_agent : "codex",
 ${injected}
    "bucket": $states.input.bucket,
    "reviewer_id": $states.input.reviewer_id,
    "provider": $states.input.provider,
    "provider_attempt_id": $states.input.provider_attempt_id,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "fixture": ${fixture}
  }) %}`;
}

function aggregateRequest(
  fixture: boolean,
  skipGitHub = fixture,
  consolidate = false,
): string {
  return `{% $string({
    "run_id": $states.input.run_id,
    ${
      consolidate
        ? `"agent": ${stageAgentExpression("combination")},`
        : '"redrive_count": $exists($states.context.Execution.RedriveCount) ? $states.context.Execution.RedriveCount : 0,'
    }
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "bucket": $states.input.bucket,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "providers": $exists($states.input.stored_input) ? null : $states.input.providers,
    "stored_input": $exists($states.input.stored_input) ? $states.input.stored_input : null,
 "stored_input_path": $exists($states.input.stored_input_path) ? $states.input.stored_input_path : "",
    "fixture": ${fixture},
    "skip_github": ${skipGitHub}
  }) %}`;
}
