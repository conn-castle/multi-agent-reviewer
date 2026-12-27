import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as iam from "aws-cdk-lib/aws-iam";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as sources from "aws-cdk-lib/aws-lambda-event-sources";
import * as logs from "aws-cdk-lib/aws-logs";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import * as sqs from "aws-cdk-lib/aws-sqs";
import * as ssm from "aws-cdk-lib/aws-ssm";
import { Construct } from "constructs";
import { GoFunction, type LambdaPackage } from "./lambda-code";
import { reviewRecorder } from "./recorder";
import type { ImageTarget } from "./stack";
import {
  CONSOLIDATE_RESULT,
  MAX_LAUNCH_ATTEMPT,
  NATIVE_SOURCE_OBJECTS,
  NORMALIZATION_FAILURE_OBJECTS,
  NORMALIZATION_STATUSES,
  NORMALIZATION_STATUS_READS,
  NORMALIZE_LAUNCH,
  NORMALIZE_RESULT,
  PREPARE_RESULT,
  RECOVERY_READS,
  REPORTING_READS,
  REVIEW_LAUNCH,
  REVIEW_RECONCILIATION_FAILURE,
  REVIEW_RESULT,
  SNAPSHOT_OBJECT,
  StageTask,
  capitalize,
  githubIdString,
  grantCreateOnly,
  grantCreatePatterns,
  grantExactListing,
  grantReadOnly,
  providerReviewPath,
} from "./tasks";

// One elapsed wall-clock ceiling covers admission, parallel branches, and
// publication. Stage maxima need not fit: Standard execution timeout ends the
// execution, uses existing .sync cancellation, and reports TIMED_OUT.
export const WORKFLOW_RUNTIME = {
  timeout_seconds: 60 * 60,
  provider_concurrency: 40,
  platform_version: "LATEST",
};

export interface WorkflowProps {
  vpc: ec2.Vpc;
  prepareSg: ec2.ISecurityGroup;
  modelSg: ec2.ISecurityGroup;
  publishSg: ec2.ISecurityGroup;
  bucket: s3.IBucket;
  githubKey: ssm.IStringParameter;
  repository: ecr.IRepository;
  cluster: ecs.Cluster;
  taskImages: Map<ecs.TaskDefinition, ImageTarget>;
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
  imageRepositoryName: string;
  imageDigests: Record<ImageTarget, string>;
  lambdaCode: Record<LambdaPackage, lambda.Code>;
  githubAppId: number;
  githubInstallationId: number;
  githubPrivateKeyParameterName: string;
  canaryRepository?: string;
  functionUrlConcurrencyCap?: number;
}

export interface NativeStage {
  task: StageTask;
  stage: string;
  fixture: boolean;
}

export interface WorkflowResources {
  nativeStages: NativeStage[];
  completionBroker: lambda.Function;
  stoppedObserver: lambda.Function;
  statusDLQ: sqs.Queue;
  statusQueue: sqs.Queue;
  reporting: lambda.Function;
  normalizationStatus: lambda.Function;
  reconciliation: lambda.Function;
  admission: lambda.Function;
  reviewMachine: sfn.StateMachine;
  canaryMachine?: sfn.StateMachine;
  reportedMachines: sfn.StateMachine[];
  completionPrefixes: string[];
  webhook: lambda.Function;
  webhookUrl: lambda.FunctionUrl;
}

export function createWorkflow(
  scope: cdk.Stack,
  props: WorkflowProps,
): WorkflowResources {
  const reportingCode = props.lambdaCode["review-status"];
  // runTask.sync owns launches. The broker completes verified native work.
  // The STOPPED observer logs diagnostics. The recorder retains stop reports.
  const nativeStages: NativeStage[] = [
    ...Object.values(props.reviewTasks).map((task) => ({
      task,
      stage: "review",
      fixture: false,
    })),
    ...Object.values(props.normalizationTasks).map((task) => ({
      task,
      stage: "extract",
      fixture: false,
    })),
    ...Object.values(props.consolidationTasks).map((task) => ({
      task,
      stage: "normalize",
      fixture: false,
    })),
    ...(props.canaryTasks
      ? [
          { task: props.canaryTasks.review, stage: "review", fixture: true },
          {
            task: props.canaryTasks.normalization,
            stage: "extract",
            fixture: true,
          },
          {
            task: props.canaryTasks.consolidation,
            stage: "normalize",
            fixture: true,
          },
        ]
      : []),
  ];
  // Lambda environment variables have a 4 KB total limit. Share repeated
  // ARN prefixes and image URIs while retaining every exact definition/revision.
  const completionTargets = [
    ...new Set(
      nativeStages.map(({ task }) => {
        const target = props.taskImages.get(task.definition);
        if (!target)
          throw new Error("native completion task has no image target");
        return target;
      }),
    ),
  ];
  const completionImages = completionTargets.map(
    (target) =>
      nativeStages.find(
        ({ task }) => props.taskImages.get(task.definition) === target,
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
      image: completionTargets.indexOf(props.taskImages.get(task.definition)!),
      ...(fixture ? { fixture: true } : {}),
    })),
  };
  const completionFunction = (id: string, mode: string) => {
    const fn = new GoFunction(scope, id, {
      code: reportingCode,
      memorySize: 256,
      timeout: cdk.Duration.seconds(20),
      retryAttempts: mode === "ecs-stopped" ? 2 : 0,
      environment: {
        MAR_HANDLER_MODE: mode,
        ...(mode === "ecs-completion"
          ? { MAR_BUCKET: props.bucket.bucketName }
          : {}),
        MAR_CLUSTER_ARN: props.cluster.clusterArn,
        // The STOPPED observer uses task definition families to identify
        // tasks while their images change during an update.
        MAR_COMPLETION_DEFINITIONS: scope.toJsonString(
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
      logGroup: new logs.LogGroup(scope, `${id}Logs`, {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    });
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
    PREPARE_RESULT,
    ...RECOVERY_READS.filter((p) => p !== SNAPSHOT_OBJECT),
    ...NATIVE_SOURCE_OBJECTS,
    NORMALIZE_RESULT,
    CONSOLIDATE_RESULT,
  ];
  grantReadOnly(props.bucket, completionBroker.role!, completionReads);
  grantExactListing(props.bucket, completionBroker.role!, [
    PREPARE_RESULT,
    ...NATIVE_SOURCE_OBJECTS,
    NORMALIZE_RESULT,
    CONSOLIDATE_RESULT,
  ]);
  completionBroker.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ecs:DescribeTasks"],
      resources: ["*"],
      conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
    }),
  );
  // Task definitions must not depend on the broker: the broker independently
  // pins those definitions. Pass its ARN in the .sync override instead.
  new iam.Policy(scope, "NativeCompletionInvoke", {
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
    const provider = Object.entries(props.reviewTasks).find(
      ([, t]) => t === task,
    )?.[0];
    const ownReads =
      stage === "review"
        ? NATIVE_SOURCE_OBJECTS.map((path) =>
            provider === undefined ? path : providerReviewPath(path, provider),
          )
        : stage === "extract"
          ? [NORMALIZE_RESULT]
          : [CONSOLIDATE_RESULT];
    grantReadOnly(props.bucket, task.definition.taskRole, ownReads);
    grantExactListing(props.bucket, task.definition.taskRole, ownReads);
  }

  const statusDLQ = new sqs.Queue(scope, "ReviewStatusDLQ", {
    fifo: true,
    visibilityTimeout: cdk.Duration.seconds(540),
    retentionPeriod: cdk.Duration.days(14),
    encryption: sqs.QueueEncryption.SQS_MANAGED,
    enforceSSL: true,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  const statusQueue = new sqs.Queue(scope, "ReviewStatusQueue", {
    fifo: true,
    contentBasedDeduplication: true,
    visibilityTimeout: cdk.Duration.seconds(540),
    retentionPeriod: cdk.Duration.days(1),
    encryption: sqs.QueueEncryption.SQS_MANAGED,
    enforceSSL: true,
    deadLetterQueue: { queue: statusDLQ, maxReceiveCount: 10 },
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  new cdk.CfnOutput(scope, "ReviewStatusQueueUrl", {
    value: statusQueue.queueUrl,
  });
  const reporting = new GoFunction(scope, "ReviewStatus", {
    code: reportingCode,
    memorySize: 256,
    timeout: cdk.Duration.seconds(90),
    // One FIFO group serializes status writes without reserved Lambda slots.
    environment: {
      MAR_STATUS_QUEUE_ARN: statusQueue.queueArn,
      MAR_STATUS_DLQ_ARN: statusDLQ.queueArn,
      MAR_EXECUTION_PREFIX: `arn:${scope.partition}:states:${scope.region}:${scope.account}:execution:`,
      MAR_BUCKET: props.bucket.bucketName,
      MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
      MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
      MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
    },
    logGroup: new logs.LogGroup(scope, "ReviewStatusLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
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
  grantCreateOnly(props.bucket, reporting.role!, "status-queue/");
  grantReadOnly(props.bucket, reporting.role!, ["status-queue/*"]);
  grantExactListing(props.bucket, reporting.role!, ["status-queue/*"]);
  props.githubKey.grantRead(reporting);
  // Reporting derives each branch's normalization status from verified
  // artifacts, which revalidates normalization against the native source.
  grantReadOnly(props.bucket, reporting.role!, [
    ...REPORTING_READS,
    ...RECOVERY_READS,
  ]);
  reporting.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["s3:GetObject"],
      resources: [props.bucket.arnForObjects("ecs-stop-reports/*.json")],
    }),
  );
  // Absence is proven by listing the exact key as a prefix; a conditioned
  // ListBucket makes S3 answer 403, never 404, for an absent readable key.
  grantExactListing(props.bucket, reporting.role!, [
    ...REPORTING_READS,
    SNAPSHOT_OBJECT,
    "ecs-stop-reports/*.json",
  ]);
  // Branch normalization bookkeeping uses the reporting image, but has its
  // own capacity and no GitHub identity or Check-writing permissions.
  const normalizationStatus = new GoFunction(scope, "ExtractionStatus", {
    code: reportingCode,
    memorySize: 256,
    timeout: cdk.Duration.seconds(90),
    retryAttempts: 0,
    environment: {
      MAR_HANDLER_MODE: "extraction",
      MAR_EXECUTION_PREFIX: `arn:${scope.partition}:states:${scope.region}:${scope.account}:execution:`,
      MAR_BUCKET: props.bucket.bucketName,
    },
    logGroup: new logs.LogGroup(scope, "ExtractionStatusLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  grantReadOnly(
    props.bucket,
    normalizationStatus.role!,
    NORMALIZATION_STATUS_READS,
  );
  grantExactListing(props.bucket, normalizationStatus.role!, [
    PREPARE_RESULT,
    ...NATIVE_SOURCE_OBJECTS,
    NORMALIZE_RESULT,
    NORMALIZE_LAUNCH,
  ]);
  normalizationStatus.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["s3:PutObject"],
      resources: NORMALIZATION_FAILURE_OBJECTS.map((pattern) =>
        props.bucket.arnForObjects(pattern),
      ),
    }),
  );
  const reconciliation = new GoFunction(scope, "LaunchReconciliation", {
    code: reportingCode,
    memorySize: 256,
    timeout: cdk.Duration.seconds(30),
    retryAttempts: 0,
    environment: {
      MAR_HANDLER_MODE: "reconcile-launch",
    },
    logGroup: new logs.LogGroup(scope, "LaunchReconciliationLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  reconciliation.addEnvironment(
    "MAR_RECONCILER_IDENTITY",
    reconciliation.role!.roleArn,
  );
  grantReadOnly(props.bucket, reconciliation.role!, [
    PREPARE_RESULT,
    REVIEW_RESULT,
    REVIEW_LAUNCH,
  ]);
  grantCreatePatterns(props.bucket, reconciliation.role!, [
    REVIEW_RESULT,
    REVIEW_LAUNCH,
    REVIEW_RECONCILIATION_FAILURE,
  ]);
  grantExactListing(props.bucket, reconciliation.role!, [
    PREPARE_RESULT,
    REVIEW_RESULT,
    REVIEW_LAUNCH,
  ]);
  reconciliation.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ecr:DescribeImages"],
      resources: [props.repository.repositoryArn],
    }),
  );
  const admission = new GoFunction(scope, "ReviewAdmission", {
    code: reportingCode,
    memorySize: 256,
    timeout: cdk.Duration.seconds(60),
    environment: {
      MAR_HANDLER_MODE: "admission",
      MAR_BUCKET: props.bucket.bucketName,
      MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
      MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
      MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
    },
    logGroup: new logs.LogGroup(scope, "ReviewAdmissionLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  props.githubKey.grantRead(admission);
  admission.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["s3:PutObject"],
      resources: [
        props.bucket.arnForObjects("runs/*/admission.json"),
        props.bucket.arnForObjects("runs/*/license-block/*.json"),
        props.bucket.arnForObjects("runs/*/license-status.json"),
      ],
    }),
  );
  grantReadOnly(props.bucket, admission.role!, [
    "runs/*/admission.json",
    "runs/*/execution-input.json",
    "runs/*/recovery/*/execution-input.json",
    PREPARE_RESULT,
    "runs/*/license-block/*.json",
    "runs/*/license-status.json",
  ]);
  grantExactListing(props.bucket, admission.role!, [
    "runs/*/admission.json",
    PREPARE_RESULT,
    "runs/*/license-status.json",
  ]);
  // Prepare reads its verified inputs by digest and never probes them, so
  // they get no listing.
  grantReadOnly(props.bucket, props.prepareTask.definition.taskRole, [
    "runs/*/admission.json",
  ]);
  const reviewMachine = stateMachine(scope, "ReviewMachine", {
    admission,
    vpc: props.vpc,
    cluster: props.cluster,
    prepare: props.prepareTask,
    prepareSg: props.prepareSg,
    reviewTasks: props.reviewTasks,
    modelSg: props.modelSg,
    normalization: props.normalizationTask,
    consolidation: props.consolidationTask,
    normalizationTasks: props.normalizationTasks,
    consolidationTasks: props.consolidationTasks,
    publish: props.publishTask,
    publishSg: props.publishSg,
    bucket: props.bucket,
    reporting: statusQueue,
    normalizationStatus,
    reconciliation,
    imageRepository: props.imageRepositoryName,
    imageRepositoryURI: props.repository.repositoryUri,
  });
  // Recovery qualification: live admission, preparation, Checks, recovery
  // and publication with fixture reviewers. Only an operator can start it,
  // only for the one configured repository; its injected Codex usage limit
  // applies to the original attempt, so recovery succeeds without provider
  // or model calls.
  const canaryMachine =
    props.canaryRepository === undefined || !props.canaryTasks
      ? undefined
      : stateMachine(scope, "ResumeCanaryMachine", {
          vpc: props.vpc,
          cluster: props.cluster,
          prepare: props.prepareTask,
          prepareSg: props.prepareSg,
          reviewTasks: props.canaryTasks.reviewTasks,
          modelSg: props.modelSg,
          normalization: props.canaryTasks.normalization,
          consolidation: props.canaryTasks.consolidation,
          publish: props.publishTask,
          publishSg: props.publishSg,
          canaryRepository: props.canaryRepository,
          bucket: props.bucket,
          reporting: statusQueue,
          normalizationStatus,
          reconciliation,
          admission,
          imageRepository: props.imageRepositoryName,
          imageRepositoryURI: props.repository.repositoryUri,
        });
  reporting.addEnvironment(
    "MAR_STATE_MACHINE_ARN",
    reviewMachine.stateMachineArn,
  );
  if (canaryMachine) {
    reporting.addEnvironment(
      "MAR_CANARY_MACHINE_ARN",
      canaryMachine.stateMachineArn,
    );
  }
  const reportedMachines = canaryMachine
    ? [reviewMachine, canaryMachine]
    : [reviewMachine];
  const completionMachines = reportedMachines;
  // CloudFormation's generated state machine names begin with logical-ID-. Derive
  // that namespace without a machine Ref, avoiding a machine -> broker ->
  // machine cycle. DescribeExecution still binds each exact task Group.
  const completionPrefixes = completionMachines.map((machine) =>
    scope.formatArn({
      service: "states",
      resource: "execution",
      resourceName: `${scope.getLogicalId(machine.node.defaultChild as sfn.CfnStateMachine)}-`,
      arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
    }),
  );
  for (const fn of [completionBroker, stoppedObserver])
    fn.addEnvironment(
      "MAR_COMPLETION_EXECUTIONS",
      scope.toJsonString(completionPrefixes),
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
      scope,
      `ECSStoppedEvidenceRule${offset === 0 ? "" : offset / 9 + 1}`,
      {
        eventPattern: {
          source: ["aws.ecs"],
          detailType: ["ECS Task State Change"],
          detail: {
            clusterArn: [props.cluster.clusterArn],
            taskDefinitionArn: nativeStages
              .slice(offset, offset + 9)
              .map(({ task }) => ({
                prefix: scope.formatArn({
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
  new events.Rule(scope, "ReviewStatusTaskStarted", {
    eventPattern: {
      source: ["aws.ecs"],
      detailType: ["ECS Task State Change"],
      detail: {
        clusterArn: [props.cluster.clusterArn],
        lastStatus: ["RUNNING"],
        desiredStatus: ["RUNNING"],
        group: reportedMachines.map((machine) => ({
          prefix: scope.formatArn({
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
  if (canaryMachine && props.canaryTasks) {
    // The canary uses fixture Consolidate with real stored launch inputs and
    // recovery lineage, so it must verify the same deployment/input objects.
    grantReadOnly(
      props.bucket,
      props.canaryTasks.consolidation.definition.taskRole,
      ["deployments/*.json", "runs/*/recovery/*/execution-input.json"],
    );
  }
  new events.Rule(scope, "ReviewStatusTerminal", {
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
            execution_arn: events.EventField.fromPath("$.detail.executionArn"),
          },
        }),
        retryAttempts: 3,
        maxEventAge: cdk.Duration.hours(1),
      }),
    ],
  });
  // Separate policy avoids a CloudFormation dependency cycle between the
  // function and the workflows that invoke it.
  new iam.Policy(scope, "ReviewStatusExecutionRead", {
    roles: [reporting.role!],
    statements: [
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution", "states:GetExecutionHistory"],
        resources: reportedMachines.map((machine) =>
          scope.formatArn({
            service: "states",
            resource: "execution",
            resourceName: `${machine.stateMachineName}:*`,
            arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
          }),
        ),
      }),
    ],
  });
  new iam.Policy(scope, "ExtractionStatusExecutionRead", {
    roles: [normalizationStatus.role!],
    statements: [
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: reportedMachines.map((machine) =>
          scope.formatArn({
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
  const webhookSecret = ssm.StringParameter.fromSecureStringParameterAttributes(
    scope,
    "WebhookSecret",
    {
      parameterName: webhookSecretName,
    },
  );
  const webhook = new GoFunction(scope, "Webhook", {
    code: props.lambdaCode.webhook,
    memorySize: 128,
    timeout: cdk.Duration.seconds(8),
    ...(props.functionUrlConcurrencyCap !== undefined
      ? { reservedConcurrentExecutions: props.functionUrlConcurrencyCap }
      : {}),
    environment: {
      MAR_BUCKET: props.bucket.bucketName,
      MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
      MAR_WEBHOOK_SECRET_PARAMETER: webhookSecretName,
    },
    logGroup: new logs.LogGroup(scope, "WebhookLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  webhookSecret.grantRead(webhook);
  statusQueue.grantSendMessages(webhook);
  webhook.addEnvironment("MAR_STATUS_QUEUE_URL", statusQueue.queueUrl);
  // Paused Resume reads the original immutable execution input.
  webhook.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["s3:GetObject"],
      resources: [props.bucket.arnForObjects("runs/*/execution-input.json")],
    }),
  );
  const webhookUrl = webhook.addFunctionUrl({
    authType: lambda.FunctionUrlAuthType.NONE,
  });
  new cdk.CfnOutput(scope, "WebhookUrl", {
    value: webhookUrl.url,
  });

  return {
    nativeStages,
    completionBroker,
    stoppedObserver,
    statusDLQ,
    statusQueue,
    reporting,
    normalizationStatus,
    reconciliation,
    admission,
    reviewMachine,
    canaryMachine,
    reportedMachines,
    completionPrefixes,
    webhook,
    webhookUrl,
  };
}

export function createStopOnlyRulesAndRecorder(
  scope: cdk.Stack,
  props: {
    cluster: ecs.Cluster;
    bucket: s3.IBucket;
    recorderCode: lambda.Code;
    stoppedObserver: lambda.Function;
    historyReader: cdk.CustomResource;
    prepareTask: StageTask;
    publishTask: StageTask;
    reportedMachines: sfn.StateMachine[];
    catalogTasks: StageTask[];
    catalogMachine: sfn.StateMachine;
    authTasks: Record<string, StageTask>;
    connectionMachines: Record<string, sfn.StateMachine>;
    lifecycleSQL: StageTask;
    nativeStages: NativeStage[];
    completionPrefixes: string[];
    lifecycleTable: string;
    lifecycleKey: string;
    hasLifecycleKey: cdk.CfnCondition;
  },
) {
  // Use the same family/group bindings for EventBridge and the log-only
  // observer: one rule per workflow kind stays under the 2 KB pattern quota.
  const familyPrefix = cdk.Names.uniqueId(scope);
  const stopOnlyRule = (
    id: string,
    tasks: StageTask[],
    machines: sfn.StateMachine[],
    { direct = false, stack = "" } = {},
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
    const machineIds = machines.map((machine) =>
      scope.getLogicalId(machine.node.defaultChild as sfn.CfnStateMachine),
    );
    const group: unknown[] = machineIds.map((machineId) => ({
      prefix: scope.formatArn({
        service: "states",
        resource: "execution",
        resourceName: `${machineId}-`,
        arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
      }),
    }));
    if (direct) for (const family of families) group.push(`family:${family}`);
    if (stack) group.push(stack);
    const rule = new events.Rule(scope, `ECSStopOnly${id}Rule`, {
      eventPattern: {
        source: ["aws.ecs"],
        detailType: ["ECS Task State Change"],
        detail: {
          clusterArn: [props.cluster.clusterArn],
          taskDefinitionArn: families.map((family) => ({
            prefix: scope.formatArn({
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
        new targets.LambdaFunction(props.stoppedObserver, {
          retryAttempts: 3,
          maxEventAge: cdk.Duration.hours(24),
        }),
      ],
    });
    (rule.node.defaultChild as events.CfnRule).addResourceDependency(
      props.stoppedObserver.node.defaultChild as lambda.CfnFunction,
    );
    // Provisioning can run during stack creation and update. Its SQL task
    // needs the rule and its invoke permission before the custom resource runs.
    if (stack) props.historyReader.node.addDependency(rule);
    return {
      families: stack
        ? families
        : families.map((family) => family.slice(familyPrefix.length)),
      machines: machineIds,
    };
  };
  const workflows = [
    stopOnlyRule(
      "Review",
      [props.prepareTask, props.publishTask],
      props.reportedMachines,
    ),
    stopOnlyRule("Catalog", props.catalogTasks, [props.catalogMachine]),
  ];
  const auth = Object.fromEntries(
    Object.entries(props.authTasks).map(([provider, task]) => {
      const { families, machines } = stopOnlyRule(
        `${capitalize(provider)}Auth`,
        [task],
        [props.connectionMachines[provider]],
        { direct: true },
      );
      return [machines[0], families[0]];
    }),
  );
  const sql = stopOnlyRule("SQL", [props.lifecycleSQL], [], {
    stack: scope.stackId,
  });
  props.stoppedObserver.addEnvironment(
    "MAR_STOP_ONLY_TASKS",
    scope.toJsonString({
      prefix: familyPrefix,
      workflows,
      auth,
      sql: { family: sql.families[0], stack: scope.stackId },
    }),
  );
  const recorderMachines = props.reportedMachines;
  const allRecorderMachines = (1 << recorderMachines.length) - 1;
  return reviewRecorder(scope, {
    bucket: props.bucket,
    code: props.recorderCode,
    clusterArn: props.cluster.clusterArn,
    groupPrefixes: props.completionPrefixes,
    machines: recorderMachines,
    families: Object.fromEntries([
      ...props.nativeStages.map(({ task }) => [
        task.definition.family,
        allRecorderMachines,
      ]),
      ...workflows[0].families.map((family) => [
        familyPrefix + family,
        allRecorderMachines,
      ]),
    ]),
    lifecycleTable: props.lifecycleTable,
    lifecycleKey: props.lifecycleKey,
    hasLifecycleKey: props.hasLifecycleKey,
  });
}

interface MachineOpts {
  admission: lambda.IFunction;
  reporting: sqs.IQueue;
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
  prepareSg: ec2.ISecurityGroup;
  reviewTasks: Record<string, StageTask>;
  modelSg: ec2.ISecurityGroup;
  normalization: StageTask;
  consolidation: StageTask;
  normalizationTasks?: Record<string, StageTask>;
  consolidationTasks?: Record<string, StageTask>;
  publish: StageTask;
  publishSg: ec2.ISecurityGroup;
  // Resume canary: live topology with fixture stage outcomes, limited to
  // this repository.
  canaryRepository?: string;
}

// Fixture stage outcomes run in the resume canary, never in the live review workflow.
function injectsOutcomes(opts: MachineOpts): boolean {
  return opts.canaryRepository !== undefined;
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
  opts.reporting.grantSendMessages(role);
  opts.admission.grantInvoke(role);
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
  const caughtAdmission: sfn.CatchProps = {
    outputs:
      '{% $merge([$states.input, {"workflow_failure": {"stage": "admission", "error": $states.errorOutput.Error}}]) %}',
  };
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
    aggregateRequest(injectsOutcomes(opts)),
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
    aggregateRequest(injectsOutcomes(opts), true),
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
      opts.reporting,
      consolidate,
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
  const invalidAdmission = new sfn.Fail(scope, `${id}InvalidAdmission`, {
    error: "invalid_admission_result",
  });
  admissionDecision.otherwise(invalidAdmission);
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
  admit.addCatch(reportPreparationFailure, caughtAdmission);
  const reportPrepared = reportThen(
    scope,
    `${id}ReportPrepared`,
    opts.reporting,
    map,
  );
  const reportRecovery = reportThen(
    scope,
    `${id}ReportRecovery`,
    opts.reporting,
    map,
  );
  admit.next(admissionDecision);
  const accepted = (next: sfn.IChainable) =>
    admissionDecision.when(
      sfn.Condition.jsonata(
        '{% $states.input.admission_result.decision = "accepted" %}',
      ),
      captureStart(
        scope,
        `${id}Prepare`,
        guardedPullFlow(
          scope,
          id,
          opts,
          "Prepare",
          opts.prepare,
          prepareRequest(),
          next,
          reportPreparationFailure,
        ),
      ),
    );
  const mode = new sfn.Choice(scope, `${id}RecoveryMode`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  if (opts.canaryRepository === undefined) {
    const preAgentLicense = new sfn.CustomState(scope, `${id}PreAgentLicense`, {
      stateJson: {
        Type: "Task",
        QueryLanguage: "JSONata",
        Resource: "arn:aws:states:::lambda:invoke",
        Arguments: {
          FunctionName: opts.admission.functionArn,
          Payload: `{% $merge([$sift($states.input, function($v, $k) {$k != "admission_result" and $k != "license_decision"}), {"mode": "pre_agent", "stage_started_at": $${id}PreAgentLicenseStartedAt, "execution_deadline": $fromMillis($toMillis($states.context.Execution.StartTime) + ${WORKFLOW_RUNTIME.timeout_seconds * 1000})}]) %}`,
        },
        Output:
          '{% $merge([$states.input, {"license_decision": $states.result.Payload.decision}]) %}',
        TimeoutSeconds: lambdaRemaining(`${id}PreAgentLicense`, 60),
        Retry: [LAMBDA_CAPACITY_RETRY, LAMBDA_INVOCATION_RETRY],
      },
    });
    (
      preAgentLicense as unknown as { queryLanguage: sfn.QueryLanguage }
    ).queryLanguage = sfn.QueryLanguage.JSONATA;
    preAgentLicense.addCatch(reportPreparationFailure, caughtAdmission);
    const preAgentLicenseChoice = new sfn.Choice(
      scope,
      `${id}PreAgentLicenseChoice`,
      { queryLanguage: sfn.QueryLanguage.JSONATA },
    );
    const recoveryLicenseChoice = new sfn.Choice(
      scope,
      `${id}RecoveryLicenseChoice`,
      { queryLanguage: sfn.QueryLanguage.JSONATA },
    );
    recoveryLicenseChoice.when(
      sfn.Condition.jsonata(
        "{% $exists($states.input.recovery.generation) and $states.input.recovery.generation > 0 %}",
      ),
      reportRecovery,
    );
    recoveryLicenseChoice.otherwise(reportPrepared);
    preAgentLicenseChoice.when(
      sfn.Condition.jsonata('{% $states.input.license_decision = "allowed" %}'),
      recoveryLicenseChoice,
    );
    preAgentLicenseChoice.when(
      sfn.Condition.jsonata(
        '{% $states.input.license_decision = "no_changes" %}',
      ),
      new sfn.Succeed(scope, `${id}PreAgentNoChanges`, {
        queryLanguage: sfn.QueryLanguage.JSONATA,
        outputs: '{% "no_changes" %}',
      }),
    );
    preAgentLicenseChoice.when(
      sfn.Condition.jsonata(
        '{% $states.input.license_decision = "license_blocked" %}',
      ),
      new sfn.Succeed(scope, `${id}LicenseBlocked`, {
        queryLanguage: sfn.QueryLanguage.JSONATA,
        outputs: '{% "license_blocked" %}',
      }),
    );
    preAgentLicenseChoice.otherwise(invalidAdmission);
    preAgentLicense.next(preAgentLicenseChoice);
    const preAgentEntry = captureStart(
      scope,
      `${id}PreAgentLicense`,
      preAgentLicense,
    );
    accepted(preAgentEntry);
    mode.when(
      sfn.Condition.jsonata(
        "{% $exists($states.input.recovery.generation) and $states.input.recovery.generation > 0 %}",
      ),
      preAgentEntry,
    );
  } else {
    accepted(reportPrepared);
    mode.when(
      sfn.Condition.jsonata(
        "{% $exists($states.input.recovery.generation) and $states.input.recovery.generation > 0 %}",
      ),
      reportRecovery,
    );
  }
  mode.otherwise(captureStart(scope, `${id}Admission`, admit));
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
    "reviewer_id": $states.context.Map.Item.Value.reviewer_id,
    "provider_attempt_id": $states.context.Map.Item.Value.provider_attempt_id,
 "reuse_native": $exists($states.context.Map.Item.Value.reuse_native) ? $states.context.Map.Item.Value.reuse_native : false,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "normalizer_agent": $states.input.stage_agents.normalization,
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
    true,
  );
  const reviewChoice = new sfn.Choice(scope, `${id}ReviewChoice`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
    const review = providerLaunchFlow(
      scope,
      `${id}${capitalize(provider)}`,
      opts,
      opts.reviewTasks[provider],
      reported,
    );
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
function captureStart(
  scope: Construct,
  id: string,
  task: sfn.State,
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
  return captureStart(scope, id, report);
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
    if (!opts.canaryRepository)
      throw new Error(`${id} requires tasks for every stage agent`);
    return guardedPullFlow(scope, id, opts, stage, fixtureTask, request, next);
  }
  const choice = new sfn.Choice(scope, `${id}${stage}Agent`, {
    queryLanguage: sfn.QueryLanguage.JSONATA,
  });
  const selected =
    stage === "Extract"
      ? "$states.input.normalizer_agent"
      : "$states.input.stage_agents.combination";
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

// prefix names each guarded stage in its retry probe, and in the state input
// that carries its caught failure and the verdict.
const GUARDED_STAGES = {
  // Preparation, with its launch retries, has 15 minutes from the first entry.
  // The task itself enforces the original execution hour (MAR_EXECUTION_DEADLINE),
  // so its failure is recorded at or after that hour and reports a timeout.
  Prepare: { prefix: "preparation", group: "prepareSg", seconds: 15 * 60 },
  Extract: { prefix: "extraction", group: "modelSg", seconds: 45 * 60 },
  Normalize: { prefix: "normalization", group: "modelSg", seconds: 45 * 60 },
  Finalize: { prefix: "finalization", group: "publishSg", seconds: 5 * 60 },
} as const;
type GuardedStage = keyof typeof GUARDED_STAGES;

// Only a trusted pre-start launch verdict (image pull, or transient secret or
// registry-auth initialization) admits another launch. Every guarded
// stage shares one policy: three launches, 15/30-second waits, and
// removal of the old failure before recovery. Started work is never retried.
function guardedPullFlow(
  scope: Construct,
  id: string,
  opts: MachineOpts,
  stage: GuardedStage,
  task: StageTask,
  request: string,
  next: sfn.IChainable,
  failureDestination?: sfn.IChainable,
): sfn.CustomState {
  if (!task.expectedImage)
    throw new Error(`${id} ${stage} is missing its pinned image identity`);
  const { prefix, group, seconds } = GUARDED_STAGES[stage];
  const failure = `${prefix}_failure`;
  const retry = `${prefix}_retry`;
  const cleared = `$sift($states.input, function($v, $k) {$k != "${failure}" and $k != "${retry}"})`;
  // Aggregate reporting derives failures from durable completion artifacts.
  // Branch normalization reporting still needs its caught ECS failure contract.
  const completed =
    stage === "Normalize"
      ? new sfn.Pass(scope, `${id}${stage}Complete`, {
          queryLanguage: sfn.QueryLanguage.JSONATA,
          outputs: `{% ${cleared} %}`,
        })
      : undefined;
  completed?.next(next);
  const exit = completed ?? next;
  const failedInput = failureDestination
    ? new sfn.Pass(scope, `${id}${stage}FailedInput`, {
        queryLanguage: sfn.QueryLanguage.JSONATA,
        // The failure report names why no prepared run exists. Later stages
        // leave durable records of their own failures.
        outputs:
          stage === "Prepare"
            ? `{% $merge([${cleared}, {"workflow_failure": {"stage": "prepare", "error": $states.input.${failure}.Error}}]) %}`
            : `{% ${cleared} %}`,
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
      opts[group],
      seconds,
      request,
      stage !== "Finalize",
      true,
      stage === "Prepare" ? `${id}Prepare` : undefined,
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
        outputs: `{% ${cleared} %}`,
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
  stage: GuardedStage,
  task: StageTask,
): sfn.Chain {
  const { prefix } = GUARDED_STAGES[stage];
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
            // Prepare's request carries no fixture outcome.
            ...(stage === "Prepare"
              ? {}
              : { fixture: injectsOutcomes(opts), skip_github: false }),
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
  return captureStart(scope, id, probe);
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
          reviewer_id: "{% $states.input.reviewer_id %}",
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
          fixture: false,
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
  return captureStart(scope, id, reconcile);
}

function reportThen(
  scope: Construct,
  id: string,
  queue: sqs.IQueue,
  next: sfn.IChainable,
  failed = false,
  retainResult = false,
  joinDecision?: "passed" | "blocked",
  branchOutcome = false,
): sfn.IChainable {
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

function stageDeadline(startId: string, seconds: number): string {
  return `$toMillis($${startId}StartedAt) + ${seconds * 1000}`;
}

export function ecsTask(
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
  // Names a start captured by captureStart, which every launch of the stage
  // shares: timeoutSeconds then runs from it, not from this launch.
  startId?: string,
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
              ...(startId
                ? [
                    {
                      // The task ends its own work before Step Functions does.
                      Name: "MAR_PREPARATION_DEADLINE",
                      Value: `{% $fromMillis(${stageDeadline(startId, timeoutSeconds - 5)}) %}`,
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
    TimeoutSeconds: startId
      ? // A redrive can enter the stage late in the original hour. Rounding that
        // bound up keeps a timeout at or after the hour, which reports need.
        `{% $max([1, $min([$floor((${stageDeadline(startId, timeoutSeconds)} - $millis()) / 1000), $ceil(($toMillis($states.context.Execution.StartTime) + 3600000 - $millis()) / 1000)])]) %}`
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
		"reviewer_id": $states.input.reviewer_id,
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
    "agent": $states.input.normalizer_agent,
 ${injected}
    "bucket": $states.input.bucket,
    "reviewer_id": $states.input.reviewer_id,
    "provider": $states.input.provider,
    "provider_attempt_id": $states.input.provider_attempt_id,
    "normalization_attempt_id": $states.input.normalization_attempt_id,
    "fixture": ${fixture}
  }) %}`;
}

function aggregateRequest(fixture: boolean, consolidate = false): string {
  return `{% $string({
    "run_id": $states.input.run_id,
    ${
      consolidate
        ? '"agent": $states.input.stage_agents.combination,'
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
    "skip_github": false
  }) %}`;
}
