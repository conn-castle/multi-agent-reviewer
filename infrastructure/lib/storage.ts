import * as cdk from "aws-cdk-lib";
import * as backup from "aws-cdk-lib/aws-backup";
import * as dynamodb from "aws-cdk-lib/aws-dynamodb";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as efs from "aws-cdk-lib/aws-efs";
import * as events from "aws-cdk-lib/aws-events";
import * as iam from "aws-cdk-lib/aws-iam";
import * as rds from "aws-cdk-lib/aws-rds";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as secretsmanager from "aws-cdk-lib/aws-secretsmanager";
import * as ssm from "aws-cdk-lib/aws-ssm";
import { reviewBackupVaultName } from "./review-backup";

export interface StorageProps {
  artifactBucketName: string;
  imageRepositoryName: string;
  githubPrivateKeyParameterName: string;
  imageTargets: readonly string[];
  imageDigests: Record<string, string>;
  vpc: ec2.Vpc;
  efsSg: ec2.SecurityGroup;
  auroraSg: ec2.SecurityGroup;
  protectHistory: cdk.CfnCondition;
}

export interface StorageResources {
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
}

export function createStorage(
  scope: cdk.Stack,
  props: StorageProps,
): StorageResources {
  const bucket = s3.Bucket.fromBucketName(
    scope,
    "Artifacts",
    props.artifactBucketName,
  );
  // CloudFormation uses this role only for updates to the already installed
  // Assets stack. The application receives the physical bucket and repository
  // names during install and retains them across updates.
  const assetsDeployment = new iam.Role(scope, "AssetsDeploymentRole", {
    assumedBy: new iam.ServicePrincipal("cloudformation.amazonaws.com"),
  });
  const assetArn = (service: string, resource: string) =>
    `arn:${scope.partition}:${service}:${service === "iam" ? "" : scope.region}:${scope.account}:${resource}`;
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
      "ecr:PutLifecyclePolicy",
      "ecr:DeleteLifecyclePolicy",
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
  new cdk.CfnOutput(scope, "AssetsDeploymentRoleArn", {
    value: assetsDeployment.roleArn,
  });

  const authFs = new efs.FileSystem(scope, "AuthFs", {
    vpc: props.vpc,
    vpcSubnets: { subnetType: ec2.SubnetType.PRIVATE_ISOLATED },
    securityGroup: props.efsSg,
    encrypted: true,
    // Emits a file-system policy that refuses anonymous (non-IAM) NFS
    // clients, so every mount needs the access-point-scoped ClientMount.
    allowAnonymousAccess: false,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  // Daily backups of saved CLI credentials, kept for 30 days. The vault is
  // retained so recovery points outlive the stack.
  const authFsBackups = new backup.BackupPlan(scope, "AuthFsBackups", {
    backupVault: new backup.BackupVault(scope, "AuthFsBackupVault", {
      // Retained vault names must not collide when the stack is reinstalled.
      backupVaultName: cdk.Fn.join("", [
        "mar-auth-",
        cdk.Fn.select(2, cdk.Fn.split("/", scope.stackId)),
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
    role: new iam.Role(scope, "AWSBackupRole", {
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

  const aurora = new rds.DatabaseCluster(scope, "History", {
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
    vpc: props.vpc,
    vpcSubnets: { subnetType: ec2.SubnetType.PRIVATE_ISOLATED },
    securityGroups: [props.auroraSg],
    credentials: rds.Credentials.fromGeneratedSecret("mar"),
    storageEncrypted: true,
    deletionProtection: true,
    removalPolicy: cdk.RemovalPolicy.RETAIN_ON_UPDATE_OR_DELETE,
    defaultDatabaseName: "mar",
  });
  (aurora.node.defaultChild as rds.CfnDBCluster).deletionProtection =
    cdk.Fn.conditionIf(
      props.protectHistory.logicalId,
      true,
      false,
    ) as unknown as boolean;
  // The exposed secret is an attachment; retain Writer, Secret, and Attachment
  // on update/delete while still rolling back cleanly if first-install fails.
  cdk.RemovalPolicies.of(aurora).retainOnUpdateOrDelete({
    applyToResourceTypes: [
      "AWS::RDS::DBInstance",
      "AWS::SecretsManager::Secret",
      "AWS::SecretsManager::SecretTargetAttachment",
    ],
  });

  const githubKey = ssm.StringParameter.fromSecureStringParameterAttributes(
    scope,
    "GitHubKey",
    {
      parameterName: props.githubPrivateKeyParameterName,
    },
  );
  const claudeToken = ssm.StringParameter.fromSecureStringParameterAttributes(
    scope,
    "ClaudeTokenParam",
    {
      parameterName: "/multi-agent-reviewer/claude/setup-token",
    },
  );

  const repository = ecr.Repository.fromRepositoryName(
    scope,
    "ReleaseImages",
    props.imageRepositoryName,
  );
  for (const target of props.imageTargets) {
    const digest = props.imageDigests[target];
    if (
      !cdk.Token.isUnresolved(digest) &&
      !/^sha256:[a-f0-9]{64}$/.test(digest ?? "")
    ) {
      throw new Error(`invalid image digest for ${target}`);
    }
  }

  return {
    bucket,
    authFs,
    accessPoints,
    aurora,
    githubKey,
    claudeToken,
    repository,
  };
}

export function createAuthTable(scope: cdk.Stack): dynamodb.Table {
  return new dynamodb.Table(scope, "ManagementAuth", {
    partitionKey: { name: "pk", type: dynamodb.AttributeType.STRING },
    sortKey: { name: "sk", type: dynamodb.AttributeType.STRING },
    billingMode: dynamodb.BillingMode.PAY_PER_REQUEST,
    timeToLiveAttribute: "expires",
    encryption: dynamodb.TableEncryption.AWS_MANAGED,
    pointInTimeRecoverySpecification: { pointInTimeRecoveryEnabled: true },
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
}

export function createHistoryReaderSecret(
  scope: cdk.Stack,
): secretsmanager.Secret {
  return new secretsmanager.Secret(scope, "HistoryReaderSecret", {
    description:
      "Read-only Multi-Agent Reviewer history login. Do not change this value manually: the database role is provisioned only when the stack creates it or a release changes its provisioning inputs.",
    generateSecretString: {
      secretStringTemplate: JSON.stringify({
        username: "mar_history_reader",
      }),
      generateStringKey: "password",
      passwordLength: 40,
    },
    removalPolicy: cdk.RemovalPolicy.RETAIN_ON_UPDATE_OR_DELETE,
  });
}

export function createArtifactsPolicy(
  scope: cdk.Stack,
  bucket: s3.IBucket,
  artifactBucketName: string,
): void {
  // Sole CloudFormation owner of this bucket policy; PutBucketPolicy replaces
  // the complete document. Denying deletes for MAR's own roles prevents
  // runtime deletion while allowing account administrators to empty and
  // delete objects. The policy keeps CloudFormation's default Delete policy:
  // removing the stack removes it. The retained bucket keeps versioning.
  new s3.CfnBucketPolicy(scope, "ArtifactsPolicy", {
    bucket: artifactBucketName,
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
          Condition: {
            ArnLike: {
              "aws:PrincipalArn": Array.from(
                new Set([
                  `arn:${scope.partition}:iam::${scope.account}:role/${scope.stackName}-*`,
                  `arn:${scope.partition}:iam::${scope.account}:role/MultiAgentReviewer-*`,
                  `arn:${scope.partition}:iam::${scope.account}:role/MultiAgentReviewerLifecycle-*`,
                  `arn:${scope.partition}:iam::${scope.account}:role/MultiAgentReviewerLifecyc-*`,
                ]),
              ),
            },
          },
        },
      ],
    },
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
