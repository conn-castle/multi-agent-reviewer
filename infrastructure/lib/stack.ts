import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";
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
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as dynamodb from "aws-cdk-lib/aws-dynamodb";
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
  imageRepositoryName: string;
  imageDigests: Record<ImageTarget, string>;
}

export const IMAGE_TARGETS = [
  "trusted",
  "codex",
  "claude",
  "antigravity",
  "grok",
  "webhook",
  "review-status",
  "management",
] as const;
export type ImageTarget = (typeof IMAGE_TARGETS)[number];

interface StageTask {
  definition: ecs.FargateTaskDefinition;
  securityGroup: ec2.ISecurityGroup;
  expectedImage?: string;
  imageDigest?: string;
  timeoutSeconds?: number;
}

const WORKFLOW_RUNTIME = {
  timeout_seconds: 3 * 60 * 60,
  provider_concurrency: 40,
  platform_version: "LATEST",
};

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
      s3ReadPatterns: ["runs/*/execution-input.json"],
    });
    const fixturePrepareTask = trustedStage(this, "FixturePrepareTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "fixture-prepare"],
      securityGroup: prepareSg,
      bucket,
      s3WritePrefix: "runs/",
      s3ReadPatterns: ["runs/*/execution-input.json"],
    });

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
      reviewTasks[provider].expectedImage = repository.repositoryUriForDigest(
        props.imageDigests[provider],
      );
      reviewTasks[provider].imageDigest = props.imageDigests[provider];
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
        "runs/*/execution-input.json",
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
      s3ReadPatterns: ["runs/*/run-manifest.json", "runs/*/checkout.tar.gz"],
      s3WritePrefix: "runs/*/providers/*/review/",
    });
    const fixtureReviewTasks = Object.fromEntries(
      ["codex", "claude", "antigravity", "grok"].map((provider) => [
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

    const fixtureNormalizeTask = trustedStage(this, "FixtureNormalizeTask", {
      cpu: 256,
      memory: 512,
      image: trustedImage,
      command: ["cloud-stage", "normalize"],
      securityGroup: modelSg,
      bucket,
      s3ReadPatterns: [
        "runs/*/run-manifest.json",
        "runs/*/execution-input.json",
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
      s3WritePrefix: "runs/*/finalization/timing/",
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
      s3WritePrefix: "runs/*/finalization/timing/",
      databaseSecret: aurora.secret,
    });

    // Each provider mounts its shared credentials; all native session state is task-local.
    const authTasks: Record<string, StageTask> = {};
    for (const provider of [
      "codex",
      "claude",
      "antigravity",
      "grok",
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
    authTasks.claude.definition.taskRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["ssm:PutParameter"],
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
    const reporting = new lambda.DockerImageFunction(this, "ReviewStatus", {
      code: reportingCode,
      architecture: lambda.Architecture.X86_64,
      memorySize: 256,
      timeout: cdk.Duration.seconds(90),
      // Serialize only brief status writes, never native reviews. Each invocation
      // reloads canonical state so delayed events cannot overwrite newer status.
      reservedConcurrentExecutions: 1,
      retryAttempts: 2,
      environment: {
        MAR_EXECUTION_PREFIX: `arn:${this.partition}:states:${this.region}:${this.account}:execution:`,
        MAR_BUCKET: bucket.bucketName,
        MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
        MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
        MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
      },
      logGroup: new logs.LogGroup(this, "ReviewStatusLogs", {
        retention: logs.RetentionDays.ONE_WEEK,
      }),
    });
    // Explicit digest URI also handles unresolved release parameters for Lambda.
    (reporting.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    githubKey.grantRead(reporting);
    grantCreateOnly(bucket, reporting.role!, "runs/*/status/");
    grantReadOnly(bucket, reporting.role!, [
      "runs/*/head.json",
      "runs/*/preparation.json",
      "runs/*/run-manifest.json",
      "runs/*/providers/*/review/*/manifest.json",
      "runs/*/normalization/*/manifest.json",
    ]);
    // S3 needs ListBucket to distinguish an absent completion marker (404)
    // from denied access (403). Never list or read native review bodies.
    reporting.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:ListBucket"],
        resources: [bucket.bucketArn],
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
          retention: logs.RetentionDays.TWO_WEEKS,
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
      "runs/*/run-manifest.json",
      "runs/*/providers/*/review/*/manifest.json",
      "runs/*/providers/*/review/*/evidence/launch/*.json",
    ]);
    reconciliation.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject", "s3:AbortMultipartUpload"],
        resources: [
          "runs/*/providers/*/review/*/manifest.json",
          "runs/*/providers/*/review/*/evidence/launch/*.json",
          "runs/*/providers/*/review/*/evidence/reconciliation-failures/*.json",
        ].map((pattern) => bucket.arnForObjects(pattern)),
      }),
    );
    reconciliation.addToRolePolicy(
      new iam.PolicyStatement({
        // The reconciler issues ListObjectsV2 with the complete canonical key
        // as Prefix and MaxKeys=1, then rejects non-exact prefix siblings.
        actions: ["s3:ListBucket"],
        resources: [bucket.bucketArn],
        conditions: {
          StringLike: {
            "s3:prefix": [
              "runs/*/run-manifest.json",
              "runs/*/providers/*/review/*/manifest.json",
              "runs/*/providers/*/review/*/evidence/launch/*.json",
            ],
          },
        },
      }),
    );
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
        retention: logs.RetentionDays.TWO_WEEKS,
      }),
    });
    (admission.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
      "Code.ImageUri",
      repository.repositoryUriForDigest(props.imageDigests["review-status"]),
    );
    githubKey.grantRead(admission);
    const admissionObjects = [
      "admission.json",
      "head.json",
      "preparation.json",
    ];
    admission.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject"],
        resources: admissionObjects.map((name) =>
          bucket.arnForObjects(`runs/*/${name}`),
        ),
      }),
    );
    grantReadOnly(
      bucket,
      admission.role!,
      [...admissionObjects, "execution-input.json"].map(
        (name) => `runs/*/${name}`,
      ),
    );
    grantReadOnly(bucket, prepareTask.definition.taskRole, [
      "runs/*/admission.json",
    ]);
    const reviewMachine = stateMachine(this, "ReviewMachine", {
      admission,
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
      reporting,
      reconciliation,
      imageRepository: props.imageRepositoryName,
      imageRepositoryURI: repository.repositoryUri,
    });
    // Separate policy avoids a CloudFormation dependency cycle between the
    // function and the workflow that invokes it.
    new iam.Policy(this, "ReviewStatusExecutionRead", {
      roles: [reporting.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution", "states:GetExecutionHistory"],
          resources: [
            this.formatArn({
              service: "states",
              resource: "execution",
              resourceName: `${reviewMachine.stateMachineName}:*`,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ],
        }),
      ],
    });
    new events.Rule(this, "ReviewStatusTerminal", {
      eventPattern: {
        source: ["aws.states"],
        detailType: ["Step Functions Execution Status Change"],
        detail: {
          stateMachineArn: [reviewMachine.stateMachineArn],
          status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
        },
      },
      targets: [
        new targets.LambdaFunction(reporting, {
          retryAttempts: 3,
          maxEventAge: cdk.Duration.hours(1),
        }),
      ],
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
      reconciliation,
      fixtureLaunchFailedTask,
      imageRepository: props.imageRepositoryName,
      imageRepositoryURI: repository.repositoryUri,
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
    for (const provider of ["codex", "claude", "antigravity", "grok"]) {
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
        false,
        "{% $string($states.input) %}",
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

    // ECS task records are short-lived. Preserve only timing/identity fields,
    // never the raw event (which includes command/environment overrides).
    const authTimingLogs = new logs.LogGroup(this, "AuthTimingLogs", {
      retention: logs.RetentionDays.TWO_WEEKS,
    });
    const authTimingPolicy = new logs.ResourcePolicy(this, "AuthTimingPolicy", {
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
    const timingEvents: Array<{
      id: string;
      source: string;
      detailType: string;
      detail: Record<string, string[]>;
      fields: Record<string, string>;
    }> = [
      {
        id: "AuthTaskTiming",
        source: "aws.ecs",
        detailType: "ECS Task State Change",
        detail: {
          clusterArn: [cluster.clusterArn],
          taskDefinitionArn: Object.values(authTasks).map(
            (task) => task.definition.taskDefinitionArn,
          ),
          lastStatus: ["RUNNING", "STOPPED"],
        },
        fields: {
          task_arn: "$.detail.taskArn",
          task_definition: "$.detail.taskDefinitionArn",
          status: "$.detail.lastStatus",
          created_at: "$.detail.createdAt",
          pull_started_at: "$.detail.pullStartedAt",
          pull_stopped_at: "$.detail.pullStoppedAt",
          started_at: "$.detail.startedAt",
          stopped_at: "$.detail.stoppedAt",
          availability_zone: "$.detail.availabilityZone",
          cpu: "$.detail.cpu",
          memory: "$.detail.memory",
          platform_version: "$.detail.platformVersion",
          image_digest: "$.detail.containers[0].imageDigest",
          stop_code: "$.detail.stopCode",
        },
      },
      {
        id: "AuthWorkflowTiming",
        source: "aws.states",
        detailType: "Step Functions Execution Status Change",
        detail: {
          stateMachineArn: Object.values(connectionMachines).map(
            (machine) => machine.stateMachineArn,
          ),
        },
        fields: {
          execution_arn: "$.detail.executionArn",
          status: "$.detail.status",
          started_at: "$.detail.startDate",
          stopped_at: "$.detail.stopDate",
        },
      },
    ];
    for (const event of timingEvents) {
      const { fields } = event;
      const rule = new events.CfnRule(this, event.id, {
        eventPattern: {
          source: [event.source],
          "detail-type": [event.detailType],
          detail: event.detail,
        },
        targets: [
          {
            id: "TimingLog",
            arn: this.formatArn({
              service: "logs",
              resource: "log-group",
              resourceName: authTimingLogs.logGroupName,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
            inputTransformer: {
              inputPathsMap: { eventTime: "$.time", ...fields },
              // Keep optional fields inside the message string: an absent ECS
              // timestamp becomes empty rather than invalid JSON or zero latency.
              inputTemplate: `{"timestamp":<eventTime>,"message":${JSON.stringify(
                `event=${event.id} ${Object.keys(fields)
                  .map((key) => `${key}=<${key}>`)
                  .join(" ")}`,
              )}}`,
            },
          },
        ],
      });
      rule.node.addDependency(authTimingPolicy);
    }

    const authTable = new dynamodb.Table(this, "ManagementAuth", {
      partitionKey: { name: "pk", type: dynamodb.AttributeType.STRING },
      sortKey: { name: "sk", type: dynamodb.AttributeType.STRING },
      billingMode: dynamodb.BillingMode.PAY_PER_REQUEST,
      timeToLiveAttribute: "expires",
      encryption: dynamodb.TableEncryption.AWS_MANAGED,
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
    const management = new lambda.DockerImageFunction(this, "Management", {
      code: lambda.DockerImageCode.fromEcr(repository, {
        tagOrDigest: props.imageDigests.management,
      }),
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      timeout: cdk.Duration.seconds(30),
      reservedConcurrentExecutions: 2,
      environment: {
        MAR_AUTH_TABLE: authTable.tableName,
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
        retention: logs.RetentionDays.ONE_WEEK,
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
        resources: ["request", "result", "complete", "ready", "failed"].map(
          (name) =>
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
        resources: ["result", "complete"].map((name) =>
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
        resources: ["codex", "claude", "antigravity", "grok"].flatMap(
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
          normalize: normalizeTask,
          finalize: finalizeTask,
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
        Object.entries({ webhook, admission, reporting, reconciliation }).map(
          ([name, fn]) => {
            const resource = fn.node.defaultChild as lambda.CfnFunction;
            return [
              name,
              {
                memory_mib: resource.memorySize,
                timeout_seconds: resource.timeout,
                reserved_concurrency: resource.reservedConcurrentExecutions,
              },
            ];
          },
        ),
      ),
      workflow: WORKFLOW_RUNTIME,
    };
    const deploymentParameter = new ssm.StringParameter(
      this,
      "DeploymentSnapshot",
      {
        parameterName: "/multi-agent-reviewer/hosted/deployment",
        stringValue: JSON.stringify(deployment),
      },
    );
    deploymentParameter.grantRead(webhook);
    grantReadOnly(bucket, admission.role!, ["deployments/*.json"]);
    for (const task of [prepareTask, normalizeTask, finalizeTask]) {
      grantReadOnly(bucket, task.definition.taskRole, ["deployments/*.json"]);
    }

    const outputs = {
      deploymentParameter: deploymentParameter.parameterName,
      settingsTable: authTable.tableName,
      githubAppId: githubIdString(props.githubAppId),
      githubInstallationId: githubIdString(props.githubInstallationId),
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
  admission?: lambda.IFunction;
  reporting?: lambda.IFunction;
  reconciliation: lambda.IFunction;
  imageRepository: string;
  imageRepositoryURI: string;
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
  fixtureLaunchFailedTask?: StageTask;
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

  const definition = reviewDefinition(scope, id, opts);
  if (opts.reporting) opts.reporting.grantInvoke(role);
  if (opts.admission) opts.admission.grantInvoke(role);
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
    maxConcurrency: WORKFLOW_RUNTIME.provider_concurrency,
    queryLanguage: sfn.QueryLanguage.JSONATA,
    items: sfn.ProvideItems.jsonata("{% $states.input.providers %}"),
    jsonataItemSelector: itemSelector(opts.fixture),
    outputs:
      '{% $merge([$states.input, {"provider_results": $states.result}]) %}',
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
  const reportNormalized = reportThen(
    scope,
    `${id}ReportNormalized`,
    opts.reporting,
    finalize,
  );
  finalize.addCatch(reportFailure, preserve);
  finalize.next(reportComplete);
  normalize.addCatch(reportNormalized, preserve);
  normalize.next(reportNormalized);
  const reconciliationGate = new sfn.Choice(scope, `${id}ReconciliationGate`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const unreconciled = new sfn.Fail(scope, `${id}Unreconciled`, {
    error: "provider_reconciliation_failed",
    cause:
      "one or more provider outcomes could not be authoritatively reconciled",
  });
  reconciliationGate.when(
    sfn.Condition.jsonata(
      "{% $type($states.input.provider_results) = 'array' and $count($states.input.provider_results) > 0 and $count($states.input.provider_results) = $count($states.input.providers) and $count($states.input.provider_results[$ = true]) = $count($states.input.providers) %}",
    ),
    reportThen(
      scope,
      `${id}ReportJoined`,
      opts.reporting,
      normalize,
      false,
      false,
      "passed",
    ),
  );
  reconciliationGate.otherwise(
    reportThen(
      scope,
      `${id}ReportUnreconciled`,
      opts.reporting,
      unreconciled,
      true,
      false,
      "blocked",
    ),
  );
  map.next(reconciliationGate);
  if (opts.fixture) {
    return prepare.next(map);
  }
  if (!opts.admission) throw new Error("Live reviews require admission Lambda");
  const admit = new sfn.CustomState(scope, `${id}Admission`, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: opts.admission.functionArn,
        Payload: "{% $states.input %}",
      },
      Output:
        '{% $merge([$states.input, {"admission_result": $states.result.Payload, "admission": $states.result.Payload.handoff}]) %}',
      TimeoutSeconds: 65,
      Retry: [
        {
          ErrorEquals: [
            "Lambda.TooManyRequestsException",
            "Lambda.ServiceException",
            "Lambda.AWSLambdaException",
            "Lambda.SdkClientException",
          ],
          IntervalSeconds: 2,
          MaxAttempts: 3,
          BackoffRate: 2,
        },
      ],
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
    prepare,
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
  prepare.addCatch(reportPreparationFailure, preserve);
  admit.addCatch(reportPreparationFailure, preserve);
  prepare.next(reportThen(scope, `${id}ReportPrepared`, opts.reporting, map));
  return admit.next(admissionDecision);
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
    "reviewer_id": $exists($states.context.Map.Item.Value.reviewer_id) ? $states.context.Map.Item.Value.reviewer_id : $states.context.Map.Item.Value.provider,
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
  const done = new sfn.Pass(scope, `${id}ReviewDone`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs: '{% $states.input.reconciliation.status = "recorded" %}',
  });
  const reported = reportThen(
    scope,
    `${id}ReportProvider`,
    opts.reporting,
    done,
  );
  const reviewChoice = new sfn.Choice(scope, `${id}ReviewChoice`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  for (const provider of ["codex", "claude", "antigravity", "grok"]) {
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
  const otherwise = new sfn.Pass(scope, `${id}UnknownProvider`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
    outputs:
      '{% $merge([$states.input, {"reconciliation": {"status": "unreconciled"}}]) %}',
  });
  return reviewChoice.otherwise(otherwise);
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
  for (let attempt = 0; attempt <= 2; attempt++) {
    const review = ecsTask(
      scope,
      `${id}Review${attempt + 1}`,
      opts.cluster,
      opts.vpc,
      task,
      opts.modelSg,
      45 * 60,
      false,
      reviewRequest(opts.fixture),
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
  // The reconciler cannot return retry for launch attempt 2. Fail closed if a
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
): sfn.CustomState {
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
      TimeoutSeconds: 35,
      Retry: [
        {
          ErrorEquals: [
            "Lambda.TooManyRequestsException",
            "Lambda.ServiceException",
            "Lambda.AWSLambdaException",
            "Lambda.SdkClientException",
            "States.TaskFailed",
          ],
          IntervalSeconds: 2,
          BackoffRate: 2,
          MaxAttempts: 3,
        },
      ],
    },
  });
  (reconcile as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  reconcile.addCatch(unreconciledNext, {
    outputs:
      '{% $merge([$sift($states.input, function($v, $k) {$k != "launch_failure"}), {"reconciliation_failure": $states.errorOutput, "reconciliation": {"status": "unreconciled", "failure": $states.errorOutput}}]) %}',
  });
  return reconcile;
}

function reportThen(
  scope: Construct,
  id: string,
  fn: lambda.IFunction | undefined,
  next: sfn.IChainable,
  failed = false,
  retainResult = false,
  joinDecision?: "passed" | "blocked",
): sfn.IChainable {
  if (!fn) return next;
  const report = new sfn.CustomState(scope, id, {
    stateJson: {
      Type: "Task",
      QueryLanguage: "JSONata",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: fn.functionArn,
        Payload: {
          execution_arn: "{% $states.context.Execution.Id %}",
          failed,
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
      Output: retainResult
        ? '{% $merge([$states.input, {"review_result": $states.result.Payload}]) %}'
        : "{% $states.input %}",
      TimeoutSeconds: 100,
      Retry: [
        {
          ErrorEquals: [
            "Lambda.TooManyRequestsException",
            "Lambda.ServiceException",
            "Lambda.AWSLambdaException",
            "Lambda.SdkClientException",
          ],
          IntervalSeconds: 2,
          BackoffRate: 2,
          MaxAttempts: 5,
        },
      ],
    },
  });
  (report as unknown as { queryLanguage: sfn.QueryLanguage }).queryLanguage =
    sfn.QueryLanguage.JSONATA;
  // Lambda logs reporting errors. Failed invocations are also retained in
  // execution history, but cannot change the underlying review's outcome.
  report.addCatch(next, { outputs: "{% $states.input %}" });
  report.next(next);
  return report;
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
  retryTransient = true,
): sfn.CustomState {
  task.timeoutSeconds = timeoutSeconds;
  const state: Record<string, unknown> = {
    Type: "Task",
    QueryLanguage: "JSONata",
    Resource: "arn:aws:states:::ecs:runTask.sync",
    Arguments: {
      Cluster: cluster.clusterArn,
      TaskDefinition: task.definition.taskDefinitionArn,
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
    "settings": $exists($states.input.settings) ? $states.input.settings : null,
    "stored_input": $exists($states.input.stored_input) ? $states.input.stored_input : null,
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

function aggregateRequest(fixture: boolean): string {
  return `{% $string({
    "run_id": $states.input.run_id,
    "repository": $states.input.repository,
    "pull_number": $states.input.pull_number,
    "bucket": $states.input.bucket,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "providers": $exists($states.input.stored_input) ? null : $states.input.providers,
    "stored_input": $exists($states.input.stored_input) ? $states.input.stored_input : null,
    "fixture": ${fixture},
    "skip_github": ${fixture}
  }) %}`;
}
