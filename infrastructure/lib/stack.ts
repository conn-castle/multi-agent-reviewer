import * as path from "path";
import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecr_assets from "aws-cdk-lib/aws-ecr-assets";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as efs from "aws-cdk-lib/aws-efs";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as iam from "aws-cdk-lib/aws-iam";
import * as logs from "aws-cdk-lib/aws-logs";
import * as rds from "aws-cdk-lib/aws-rds";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as ssm from "aws-cdk-lib/aws-ssm";
import * as secretsmanager from "aws-cdk-lib/aws-secretsmanager";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import { Construct } from "constructs";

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
}

interface StageTask {
  definition: ecs.FargateTaskDefinition;
  securityGroup: ec2.ISecurityGroup;
}

function requirePositiveInteger(name: string, value: number): number {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new Error(`${name} must be a positive integer`);
  }
  return value;
}

export class ReviewerStack extends cdk.Stack {
  constructor(scope: Construct, id: string, props: ReviewerStackProps) {
    super(scope, id, props);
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
    const finalizerSg = taskSecurityGroup(this, "FinalizerSg", vpc);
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
    auroraSg.addIngressRule(finalizerSg, ec2.Port.tcp(5432), "finalizer");

    const bucket = s3.Bucket.fromBucketName(
      this,
      "Artifacts",
      props.artifactBucketName,
    );
    // Sole CloudFormation owner of this bucket policy; PutBucketPolicy replaces
    // the complete document. Principal "*" also denies IAM administrators.
    new s3.CfnBucketPolicy(this, "ArtifactsPolicy", {
      bucket: props.artifactBucketName,
      policyDocument: {
        Version: "2012-10-17",
        Statement: [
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

    const authFs = new efs.FileSystem(this, "AuthFs", {
      vpc,
      vpcSubnets: { subnetType: ec2.SubnetType.PRIVATE_ISOLATED },
      securityGroup: efsSg,
      encrypted: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const accessPoints = {
      codex: accessPoint(authFs, "Codex", "/codex"),
      antigravity: accessPoint(authFs, "Antigravity", "/antigravity"),
      grok: accessPoint(authFs, "Grok", "/grok"),
    };

    const aurora = new rds.DatabaseCluster(this, "History", {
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

    const repoRoot = path.join(__dirname, "..", "..");
    const trustedImage = containerImage(
      this,
      "TrustedImage",
      repoRoot,
      "trusted",
    );
    const providerImages = {
      codex: containerImage(this, "CodexImage", repoRoot, "codex"),
      claude: containerImage(this, "ClaudeImage", repoRoot, "claude"),
      antigravity: containerImage(
        this,
        "AntigravityImage",
        repoRoot,
        "antigravity",
      ),
      grok: containerImage(this, "GrokImage", repoRoot, "grok"),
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
      s3WritePrefix: "runs/",
    });
    const fixturePrepareTask = trustedStage(this, "FixturePrepareTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "fixture-prepare"],
      securityGroup: prepareSg,
      bucket,
      s3WritePrefix: "runs/",
    });
    prepareTask.definition.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject", "s3:GetObject"],
        resources: [bucket.arnForObjects("review-heads/*")],
      }),
    );

    const reviewTasks: Record<string, StageTask> = {};
    for (const provider of [
      "codex",
      "claude",
      "antigravity",
      "grok",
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
          s3ReadPatterns: [
            "runs/*/run-manifest.json",
            "runs/*/checkout.tar.gz",
            "runs/*/diff.patch",
            "runs/*/context/*",
          ],
          s3WritePrefix: `runs/*/providers/${provider}/review/`,
          authFs,
          accessPoint:
            provider === "claude"
              ? undefined
              : accessPoints[provider as "codex" | "antigravity" | "grok"],
          claudeToken: provider === "claude" ? claudeToken : undefined,
        },
      );
    }

    const normalizeTask = providerStage(this, "NormalizeTask", {
      cpu: 512,
      memory: 2048,
      image: providerImages.codex,
      command: ["cloud-stage", "normalize"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: [
        "runs/*/run-manifest.json",
        "runs/*/diff.patch",
        "runs/*/providers/*/review/*/*",
      ],
      s3WritePrefix: "runs/*/normalization/",
      authFs,
      accessPoint: accessPoints.codex,
    });

    const fixtureReviewTask = trustedStage(this, "FixtureReviewTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "review"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: [
        "runs/*/run-manifest.json",
        "runs/*/checkout.tar.gz",
        "runs/*/diff.patch",
        "runs/*/context/*",
      ],
      s3WritePrefix: "runs/*/providers/*/review/",
    });
    const fixtureReviewTasks = Object.fromEntries(
      ["codex", "claude", "antigravity", "grok"].map((provider) => [
        provider,
        fixtureReviewTask,
      ]),
    );

    const fixtureNormalizeTask = trustedStage(this, "FixtureNormalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "normalize"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: [
        "runs/*/run-manifest.json",
        "runs/*/diff.patch",
        "runs/*/providers/*/review/*/*",
      ],
      s3WritePrefix: "runs/*/normalization/",
    });

    const finalizeTask = trustedStage(this, "FinalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "finalize"],
      securityGroup: finalizerSg,
      bucket,
      githubKey,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      s3ReadPatterns: ["runs/*"],
      databaseSecret: aurora.secret,
    });
    const fixtureFinalizeTask = trustedStage(this, "FixtureFinalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "finalize"],
      securityGroup: finalizerSg,
      bucket,
      s3ReadPatterns: ["runs/*"],
      databaseSecret: aurora.secret,
    });

    // Each provider mounts its shared credentials; all native session state is task-local.
    const authTasks: Record<string, StageTask> = {};
    for (const provider of ["codex", "antigravity", "grok"] as const) {
      authTasks[provider] = providerStage(
        this,
        `${capitalize(provider)}AuthTask`,
        {
          cpu: 512,
          memory: 1024,
          image: providerImages[provider],
          command: ["cloud-stage", "auth"],
          securityGroup: modelSg,
          authFs,
          accessPoint: accessPoints[provider],
          authHandoff: true,
        },
      );
    }
    const reviewMachine = stateMachine(this, "ReviewMachine", {
      vpc,
      cluster,
      prepare: prepareTask,
      prepareSg,
      reviewTasks,
      modelSg,
      normalize: normalizeTask,
      finalize: finalizeTask,
      finalizerSg,
      fixture: false,
      bucket,
    });
    const fixtureMachine = stateMachine(this, "FixtureMachine", {
      vpc,
      cluster,
      prepare: fixturePrepareTask,
      prepareSg,
      reviewTasks: fixtureReviewTasks,
      modelSg,
      normalize: fixtureNormalizeTask,
      finalize: fixtureFinalizeTask,
      finalizerSg,
      fixture: true,
      bucket,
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
    const webhookCode =
      process.env.MAR_CDK_SKIP_IMAGE_BUILD === "1"
        ? lambda.DockerImageCode.fromEcr(
            ecr.Repository.fromRepositoryName(
              this,
              "TestWebhookRepository",
              "test-webhook",
            ),
          )
        : lambda.DockerImageCode.fromImageAsset(repoRoot, {
            file: "docker/Dockerfile",
            target: "webhook",
            platform: ecr_assets.Platform.LINUX_AMD64,
          });
    const webhook = new lambda.DockerImageFunction(this, "Webhook", {
      code: webhookCode,
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      timeout: cdk.Duration.seconds(8),
      environment: {
        MAR_STATE_MACHINE_ARN: reviewMachine.stateMachineArn,
        MAR_BUCKET: bucket.bucketName,
        MAR_GITHUB_INSTALLATION_ID: String(props.githubInstallationId),
        MAR_WEBHOOK_SECRET_PARAMETER: webhookSecretName,
      },
      logGroup: new logs.LogGroup(this, "WebhookLogs", {
        retention: logs.RetentionDays.ONE_WEEK,
      }),
    });
    webhookSecret.grantRead(webhook);
    reviewMachine.grantStartExecution(webhook);
    const webhookUrl = webhook.addFunctionUrl({
      authType: lambda.FunctionUrlAuthType.NONE,
    });
    new cdk.CfnOutput(this, "WebhookUrl", { value: webhookUrl.url });

    const outputs = {
      stateMachineArn: reviewMachine.stateMachineArn,
      fixtureStateMachineArn: fixtureMachine.stateMachineArn,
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

function containerImage(
  scope: Construct,
  id: string,
  repoRoot: string,
  target: string,
): ecs.ContainerImage {
  if (process.env.MAR_CDK_SKIP_IMAGE_BUILD === "1") {
    if (!process.env.JEST_WORKER_ID) {
      throw new Error(
        "MAR_CDK_SKIP_IMAGE_BUILD is only supported in Jest tests",
      );
    }
    return ecs.ContainerImage.fromRegistry(
      `multi-agent-reviewer-${target}:test`,
    );
  }
  return ecs.ContainerImage.fromDockerImageAsset(
    new ecr_assets.DockerImageAsset(scope, id, {
      directory: repoRoot,
      file: "docker/Dockerfile",
      target,
      platform: ecr_assets.Platform.LINUX_AMD64,
    }),
  );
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
  s3ReadPatterns?: string[];
  databaseSecret?: secretsmanager.ISecret;
  claudeToken?: ssm.IStringParameter;
}

interface ProviderOpts {
  cpu: number;
  memory: number;
  image: ecs.ContainerImage;
  command: string[];
  securityGroup: ec2.ISecurityGroup;
  bucket?: s3.IBucket;
  s3ReadPatterns?: string[];
  s3WritePrefix?: string;
  authFs?: efs.FileSystem;
  accessPoint?: efs.AccessPoint;
  claudeToken?: ssm.IStringParameter;
  authHandoff?: boolean;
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
    retention: logs.RetentionDays.TWO_WEEKS,
    removalPolicy: cdk.RemovalPolicy.DESTROY,
  });
  const secrets: Record<string, ecs.Secret> = {};
  const environment: Record<string, string> = {};
  if (opts.githubKey && opts.githubAppId && opts.githubInstallationId) {
    secrets.MAR_GITHUB_APP_PRIVATE_KEY = ecs.Secret.fromSsmParameter(
      opts.githubKey,
    );
    environment.MAR_GITHUB_APP_ID = String(opts.githubAppId);
    environment.MAR_GITHUB_INSTALLATION_ID = String(opts.githubInstallationId);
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
    logging: ecs.LogDrivers.awsLogs({
      logGroup,
      streamPrefix: id.toLowerCase(),
    }),
    environment,
    secrets,
    linuxParameters: linux,
    readonlyRootFilesystem: true,
    essential: true,
    stopTimeout: cdk.Duration.seconds(120),
  });
  mountScratch(container);
  denyDeletes(task.taskRole);
  if (opts.bucket) {
    grantReadOnly(opts.bucket, task.taskRole, opts.s3ReadPatterns);
  }
  if (opts.bucket && opts.s3WritePrefix) {
    grantCreateOnly(opts.bucket, task.taskRole, opts.s3WritePrefix);
  }
  return { definition: task, securityGroup: opts.securityGroup };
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
    retention: logs.RetentionDays.TWO_WEEKS,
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
    logging: ecs.LogDrivers.awsLogs({
      logGroup,
      streamPrefix: id.toLowerCase(),
    }),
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
  if (opts.bucket) {
    grantReadOnly(opts.bucket, task.taskRole, opts.s3ReadPatterns);
  }
  if (opts.bucket && opts.s3WritePrefix) {
    grantCreateOnly(opts.bucket, task.taskRole, opts.s3WritePrefix);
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
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["s3:PutObject", "s3:AbortMultipartUpload"],
      resources: [bucket.arnForObjects(prefix + "*")],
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
  bucket: s3.IBucket;
  vpc: ec2.Vpc;
  cluster: ecs.Cluster;
  prepare: StageTask;
  prepareSg: ec2.ISecurityGroup;
  reviewTasks: Record<string, StageTask>;
  modelSg: ec2.ISecurityGroup;
  normalize: StageTask;
  finalize: StageTask;
  finalizerSg: ec2.ISecurityGroup;
  fixture: boolean;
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
    opts.normalize.definition,
    opts.finalize.definition,
    ...Object.values(opts.reviewTasks).map((task) => task.definition),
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

  const definition = reviewDefinition(scope, id, opts);
  if (!opts.fixture) {
    role.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [opts.bucket.arnForObjects("runs/*/preparation.json")],
      }),
    );
  }
  return new sfn.StateMachine(scope, id, {
    stateMachineType: sfn.StateMachineType.STANDARD,
    role,
    definitionBody: sfn.DefinitionBody.fromChainable(definition),
    queryLanguage: sfn.QueryLanguage.JSONATA,
    timeout: cdk.Duration.hours(3),
  });
}

function reviewDefinition(
  scope: Construct,
  id: string,
  opts: MachineOpts,
): sfn.IChainable {
  const prepare = ecsTask(
    scope,
    `${id}Prepare`,
    opts.cluster,
    opts.vpc,
    opts.prepare,
    opts.prepareSg,
    15 * 60,
    false,
    prepareRequest(),
  );
  const map = new sfn.Map(scope, `${id}Providers`, {
    maxConcurrency: 4,
    queryLanguage: sfn.QueryLanguage.JSONATA,
    items: sfn.ProvideItems.jsonata("{% $states.input.providers %}"),
    jsonataItemSelector: itemSelector(opts.fixture),
    outputs: "{% $states.input %}",
  });
  map.itemProcessor(branch(scope, id, opts));
  const preserve: sfn.CatchProps = { outputs: "{% $states.input %}" };
  const normalize = ecsTask(
    scope,
    `${id}Normalize`,
    opts.cluster,
    opts.vpc,
    opts.normalize,
    opts.modelSg,
    45 * 60,
    false,
    aggregateRequest(opts.fixture),
  );
  const finalize = ecsTask(
    scope,
    `${id}Finalize`,
    opts.cluster,
    opts.vpc,
    opts.finalize,
    opts.finalizerSg,
    5 * 60,
    true,
    aggregateRequest(opts.fixture),
  );
  const failed = new sfn.Fail(scope, `${id}Failed`, {
    error: "finalizer_failed",
  });
  const succeeded = new sfn.Succeed(scope, `${id}Succeeded`, {
    outputs: '{% "succeeded" %}',
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  finalize.addCatch(failed, preserve);
  finalize.next(succeeded);
  normalize.addCatch(finalize, preserve);
  normalize.next(finalize);
  map.next(normalize);
  if (opts.fixture) {
    return prepare.next(map);
  }
  const prepared = new sfn.CustomState(scope, `${id}PreparationResult`, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::aws-sdk:s3:getObject",
      Retry: [
        {
          ErrorEquals: ["States.TaskFailed"],
          IntervalSeconds: 2,
          MaxAttempts: 3,
          BackoffRate: 2,
        },
      ],
      Arguments: {
        Bucket: "{% $states.input.bucket %}",
        Key: '{% "runs/" & $states.input.run_id & "/preparation.json" %}',
      },
      Output:
        '{% $merge([$states.input, {"preparation": $parse($states.result.Body)}]) %}',
    },
  });
  const decision = new sfn.Choice(scope, `${id}HeadClaim`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const duplicate = new sfn.Succeed(scope, `${id}DuplicateHead`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: '{% "duplicate_head" %}',
  });
  decision.when(
    sfn.Condition.jsonata(
      `{% $states.input.preparation.duplicate_head = false %}`,
    ),
    map,
  );
  decision.when(
    sfn.Condition.jsonata(
      `{% $states.input.preparation.duplicate_head = true %}`,
    ),
    duplicate,
  );
  decision.otherwise(
    new sfn.Fail(scope, `${id}InvalidPreparation`, {
      error: "invalid_preparation_result",
    }),
  );
  return prepare.next(prepared).next(decision);
}

function itemSelector(fixture: boolean): string {
  const productOutcome = fixture
    ? '$exists($states.context.Map.Item.Value.product_outcome) ? $states.context.Map.Item.Value.product_outcome : "success"'
    : '""';
  return `{% {
    "run_id": $states.input.run_id,
    "bucket": $states.input.bucket,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "provider": $states.context.Map.Item.Value.provider,
    "provider_attempt_id": $states.context.Map.Item.Value.provider_attempt_id,
    "product_outcome": ${productOutcome},
    "fixture": ${fixture}
  } %}`;
}

function branch(
  scope: Construct,
  id: string,
  opts: MachineOpts,
): sfn.IChainable {
  const preserve: sfn.CatchProps = { outputs: "{% $states.input %}" };
  const done = new sfn.Pass(scope, `${id}ReviewDone`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: "{% $states.input %}",
  });
  const reviewChoice = new sfn.Choice(scope, `${id}ReviewChoice`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  for (const provider of ["codex", "claude", "antigravity", "grok"]) {
    const review = ecsTask(
      scope,
      `${id}${capitalize(provider)}Review`,
      opts.cluster,
      opts.vpc,
      opts.reviewTasks[provider],
      opts.modelSg,
      45 * 60,
      false,
    );
    review.addCatch(done, preserve);
    review.next(done);
    reviewChoice.when(
      sfn.Condition.jsonata(`{% $states.input.provider = '${provider}' %}`),
      review,
    );
  }
  const otherwise = new sfn.Pass(scope, `${id}UnknownProvider`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: "{% $states.input %}",
  });
  return reviewChoice.otherwise(otherwise);
}

function ecsTask(
  scope: Construct,
  id: string,
  cluster: ecs.Cluster,
  vpc: ec2.Vpc,
  task: StageTask,
  sg: ec2.ISecurityGroup,
  timeoutSeconds: number,
  retry: boolean,
  request: string = "{% $string($states.input) %}",
): sfn.CustomState {
  const state: Record<string, unknown> = {
    Type: "Task",
    QueryLanguage: "JSONata",
    Resource: "arn:aws:states:::ecs:runTask.sync",
    Arguments: {
      Cluster: cluster.clusterArn,
      TaskDefinition: task.definition.taskDefinitionArn,
      LaunchType: "FARGATE",
      PlatformVersion: "LATEST",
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
            ],
          },
        ],
      },
    },
    TimeoutSeconds: timeoutSeconds,
    Output: "{% $states.input %}",
  };
  // Pre-start ECS API/capacity transients only. Model stages must not retry
  // States.TaskFailed; the finalizer may retry deterministic task failure.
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
  if (retry) {
    retries.push({
      ErrorEquals: ["States.TaskFailed"],
      IntervalSeconds: 15,
      MaxAttempts: 3,
      BackoffRate: 2.0,
    });
  }
  state.Retry = retries;
  const custom = new sfn.CustomState(scope, id, { stateJson: state });
  // CustomState does not take queryLanguage, so Catch Output is omitted unless set.
  (custom as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  return custom;
}

function prepareRequest(): string {
  return `{% $string({
    "run_id": $states.input.run_id,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "bucket": $states.input.bucket,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "providers": $states.input.providers
  }) %}`;
}

function aggregateRequest(fixture: boolean): string {
  return `{% $string({
    "run_id": $states.input.run_id,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "bucket": $states.input.bucket,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "providers": $states.input.providers,
    "fixture": ${fixture},
    "skip_github": ${fixture}
  }) %}`;
}
