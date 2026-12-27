import * as cdk from "aws-cdk-lib";
import * as cloudwatch from "aws-cdk-lib/aws-cloudwatch";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as iam from "aws-cdk-lib/aws-iam";
import * as ssm from "aws-cdk-lib/aws-ssm";
import { Construct } from "constructs";
import {
  GoFunction,
  LAMBDA_PACKAGES,
  type LambdaPackage,
  lambdaCode,
} from "./lambda-code";
import { createManagement, wireManagementOutputs } from "./management";
import { createNetwork } from "./network";
import { applicationLogLevel, applyPlatformLogging } from "./platform-logging";
import { parseFunctionUrlConcurrencyCap } from "./release";
import { createArtifactsPolicy, createStorage } from "./storage";
import { createTasks } from "./tasks";
import { createStopOnlyRulesAndRecorder, createWorkflow } from "./workflow";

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
  // SHA-256 of each Lambda package staged in the artifacts bucket.
  lambdaCodeSHA256: Record<LambdaPackage, string>;
  // Recovery qualification, opt-in for development: when set (owner/name), a
  // resume-canary workflow serves only that repository. It is absent unless a
  // synthesis sets the resumeCanaryRepository context; release packaging sets
  // none.
  resumeCanaryRepository?: string;
  functionUrlConcurrencyCap?: number;
}

export const IMAGE_TARGETS = [
  "trusted",
  "codex",
  "claude",
  "antigravity",
  "grok",
  "muse",
] as const;
export type ImageTarget = (typeof IMAGE_TARGETS)[number];

function requirePositiveInteger(name: string, value: number): number {
  if (cdk.Token.isUnresolved(value)) return value;
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new Error(`${name} must be a positive integer`);
  }
  return value;
}

export class ReviewerStack extends cdk.Stack {
  constructor(scope: Construct, id: string, props: ReviewerStackProps) {
    super(scope, id, props);
    applyPlatformLogging(this, applicationLogLevel(this));
    const catalogURL = new cdk.CfnParameter(this, "CatalogURL", {
      type: "String",
      minLength: 1,
      maxLength: 160,
      default: "https://multiagentreviewer.com/api/releases",
    });
    const historyDeletionProtection = new cdk.CfnParameter(
      this,
      "HistoryDeletionProtection",
      {
        type: "String",
        allowedValues: ["true", "false"],
        default: "true",
      },
    );
    const protectHistory = new cdk.CfnCondition(this, "ProtectHistory", {
      expression: cdk.Fn.conditionEquals(
        historyDeletionProtection.valueAsString,
        "true",
      ),
    });
    requirePositiveInteger("githubAppId", props.githubAppId);
    requirePositiveInteger("githubInstallationId", props.githubInstallationId);
    const functionUrlConcurrencyCap =
      props.functionUrlConcurrencyCap !== undefined
        ? requirePositiveInteger(
            "functionUrlConcurrencyCap",
            props.functionUrlConcurrencyCap,
          )
        : parseFunctionUrlConcurrencyCap(
            this.node.tryGetContext("functionUrlConcurrencyCap"),
          );
    const canaryRepository = props.resumeCanaryRepository;
    if (
      canaryRepository !== undefined &&
      !/^[A-Za-z0-9-]+\/[A-Za-z0-9._-]+$/.test(canaryRepository)
    ) {
      throw new Error("resumeCanaryRepository must be owner/name");
    }

    const { vpc, prepareSg, modelSg, publishSg, efsSg, auroraSg } =
      createNetwork(this);

    const {
      bucket,
      authFs,
      accessPoints,
      aurora,
      githubKey,
      claudeToken,
      repository,
    } = createStorage(this, {
      artifactBucketName: props.artifactBucketName,
      imageRepositoryName: props.imageRepositoryName,
      githubPrivateKeyParameterName: props.githubPrivateKeyParameterName,
      imageTargets: IMAGE_TARGETS,
      imageDigests: props.imageDigests,
      vpc,
      efsSg,
      auroraSg,
      protectHistory,
    });

    for (const name of LAMBDA_PACKAGES) {
      const sha256 = props.lambdaCodeSHA256[name];
      if (
        !cdk.Token.isUnresolved(sha256) &&
        !/^[a-f0-9]{64}$/.test(sha256 ?? "")
      )
        throw new Error(`invalid Lambda package SHA-256 for ${name}`);
    }
    const code = lambdaCode(bucket, props.lambdaCodeSHA256);

    const tasks = createTasks(this, {
      vpc,
      prepareSg,
      modelSg,
      publishSg,
      bucket,
      authFs,
      accessPoints,
      aurora,
      githubKey,
      claudeToken,
      repository,
      imageDigests: props.imageDigests,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      canaryRepository,
      droppedCapabilities: DROPPED_CAPABILITIES,
    });

    const workflow = createWorkflow(this, {
      vpc,
      prepareSg,
      modelSg,
      publishSg,
      bucket,
      githubKey,
      repository,
      cluster: tasks.cluster,
      taskImages: tasks.taskImages,
      prepareTask: tasks.prepareTask,
      reviewTasks: tasks.reviewTasks,
      normalizationTasks: tasks.normalizationTasks,
      consolidationTasks: tasks.consolidationTasks,
      normalizationTask: tasks.normalizationTask,
      consolidationTask: tasks.consolidationTask,
      canaryTasks: tasks.canaryTasks,
      publishTask: tasks.publishTask,
      imageRepositoryName: props.imageRepositoryName,
      imageDigests: props.imageDigests,
      lambdaCode: code,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      githubPrivateKeyParameterName: props.githubPrivateKeyParameterName,
      canaryRepository,
      functionUrlConcurrencyCap,
    });

    const mgmt = createManagement(this, {
      vpc,
      modelSg,
      publishSg,
      bucket,
      authFs,
      accessPoints,
      aurora,
      githubKey,
      claudeToken,
      repository,
      cluster: tasks.cluster,
      providerImages: tasks.providerImages,
      trustedImage: tasks.trustedImage,
      authTasks: tasks.authTasks,
      reporting: workflow.reporting,
      admission: workflow.admission,
      reviewMachine: workflow.reviewMachine,
      reportedMachines: workflow.reportedMachines,
      imageDigests: props.imageDigests,
      lambdaCode: code,
      managementCodeSHA256: props.lambdaCodeSHA256.management,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
      githubPrivateKeyParameterName: props.githubPrivateKeyParameterName,
      droppedCapabilities: DROPPED_CAPABILITIES,
      functionUrlConcurrencyCap,
    });
    mgmt.authorizer.grantInvoke(workflow.webhook);
    workflow.webhook.addEnvironment(
      "MAR_REVIEW_AUTHORIZER",
      mgmt.authorizer.functionArn,
    );

    const { recorder, dlq: recorderDLQ } = createStopOnlyRulesAndRecorder(
      this,
      {
        cluster: tasks.cluster,
        bucket,
        recorderCode: code["review-recorder"],
        stoppedObserver: workflow.stoppedObserver,
        historyReader: mgmt.historyReader,
        prepareTask: tasks.prepareTask,
        publishTask: tasks.publishTask,
        reportedMachines: workflow.reportedMachines,
        catalogTasks: mgmt.catalogTasks,
        catalogMachine: mgmt.catalogMachine,
        authTasks: tasks.authTasks,
        connectionMachines: mgmt.connectionMachines,
        lifecycleSQL: mgmt.lifecycleSQL,
        nativeStages: workflow.nativeStages,
        completionPrefixes: workflow.completionPrefixes,
        lifecycleTable: mgmt.lifecycleTable,
        lifecycleKey: mgmt.lifecycleKey,
        hasLifecycleKey: mgmt.hasLifecycleKey,
      },
    );

    createArtifactsPolicy(this, bucket, props.artifactBucketName);

    wireManagementOutputs(this, {
      vpc,
      bucket,
      aurora,
      repository,
      cluster: tasks.cluster,
      taskImages: tasks.taskImages,
      prepareTask: tasks.prepareTask,
      reviewTasks: tasks.reviewTasks,
      normalizationTasks: tasks.normalizationTasks,
      consolidationTasks: tasks.consolidationTasks,
      normalizationTask: tasks.normalizationTask,
      consolidationTask: tasks.consolidationTask,
      canaryTasks: tasks.canaryTasks,
      publishTask: tasks.publishTask,
      authTasks: tasks.authTasks,
      webhook: workflow.webhook,
      webhookUrl: workflow.webhookUrl,
      admission: workflow.admission,
      reporting: workflow.reporting,
      reconciliation: workflow.reconciliation,
      recorder,
      reviewMachine: workflow.reviewMachine,
      canaryMachine: workflow.canaryMachine,
      canaryRepository,
      connectionMachines: mgmt.connectionMachines,
      authTable: mgmt.authTable,
      historyReaderSecret: mgmt.historyReaderSecret,
      lifecycleTable: mgmt.lifecycleTable,
      lifecycleSQLBinding: mgmt.lifecycleSQLBinding,
      management: mgmt.management,
      catalogMachine: mgmt.catalogMachine,
      artifactBucketName: props.artifactBucketName,
      imageDigests: props.imageDigests,
      githubAppId: props.githubAppId,
      githubInstallationId: props.githubInstallationId,
    });

    const dynamoKeyRoles: iam.IRole[] = [];
    const dynamoKeyTargets: Construct[] = [];
    for (const child of this.node.findAll()) {
      if (
        child instanceof GoFunction &&
        child !== mgmt.authorizer &&
        child !== recorder
      ) {
        child.addEnvironment("MAR_LIFECYCLE_TABLE", mgmt.lifecycleTable);
        if (child === mgmt.management) {
          child.addEnvironment(
            "MAR_LIFECYCLE_URL",
            ssm.StringParameter.valueForStringParameter(
              this,
              "/multi-agent-reviewer/lifecycle/url",
            ),
          );
          child.addEnvironment("MAR_CATALOG_URL", catalogURL.valueAsString);
        }
        if (
          child === mgmt.management ||
          child === workflow.webhook ||
          child === workflow.reporting
        )
          child.addEnvironment(
            "MAR_LIFECYCLE_REPLAY",
            ssm.StringParameter.valueForStringParameter(
              this,
              "/multi-agent-reviewer/lifecycle/replay",
            ),
          );
        if (child.role) {
          dynamoKeyRoles.push(child.role);
          dynamoKeyTargets.push(child);
        }
        child.addToRolePolicy(
          new iam.PolicyStatement({
            actions: [
              "dynamodb:GetItem",
              ...(child === mgmt.historyReaderProvisioner
                ? []
                : ["dynamodb:Query"]),
              "dynamodb:ConditionCheckItem",
            ],
            resources: [
              this.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: mgmt.lifecycleTable,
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
                resourceName: mgmt.lifecycleTable,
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
          mgmt.lifecycleTable,
        );
        dynamoKeyRoles.push(child.taskRole);
        dynamoKeyTargets.push(child);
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
                resourceName: mgmt.lifecycleTable,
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
                resourceName: mgmt.lifecycleTable,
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
    const dynamoKeyPolicy = new iam.Policy(this, "LifecycleKeyDynamoPolicy", {
      roles: dynamoKeyRoles,
      statements: [
        new iam.PolicyStatement({
          actions: [
            "kms:Decrypt",
            "kms:Encrypt",
            "kms:GenerateDataKey",
            "kms:DescribeKey",
          ],
          resources: [mgmt.lifecycleKey],
          conditions: {
            StringEquals: {
              "kms:ViaService": `dynamodb.${this.region}.amazonaws.com`,
            },
          },
        }),
      ],
    });
    const dynamoKeyCfnPolicy = dynamoKeyPolicy.node
      .defaultChild as iam.CfnPolicy;
    const nilKmsKeyArn = this.formatArn({
      service: "kms",
      resource: "key",
      resourceName: "00000000-0000-0000-0000-000000000000",
    });
    dynamoKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Effect",
      cdk.Fn.conditionIf(mgmt.hasLifecycleKey.logicalId, "Allow", "Deny"),
    );
    dynamoKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Resource",
      cdk.Fn.conditionIf(
        mgmt.hasLifecycleKey.logicalId,
        mgmt.lifecycleKey,
        nilKmsKeyArn,
      ),
    );
    for (const target of dynamoKeyTargets) {
      (target.node.defaultChild as cdk.CfnResource).addResourceDependency(
        dynamoKeyCfnPolicy,
      );
    }
    for (const caller of [
      mgmt.management,
      workflow.webhook,
      workflow.reporting,
    ])
      caller.addToRolePolicy(
        new iam.PolicyStatement({
          actions: ["lambda:InvokeFunction"],
          // CloudFormation may truncate the stack-name prefix of the
          // generated replay function name; grant both forms it can take.
          resources: [
            "MultiAgentReviewerLifecycle-Replay*",
            "MultiAgentReviewerLifecyc-Replay*",
          ].map((resourceName) =>
            this.formatArn({
              service: "lambda",
              resource: "function",
              resourceName,
              arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
            }),
          ),
        }),
      );
    new cdk.CfnOutput(this, "HostedOutputsParameter", {
      value: "/multi-agent-reviewer/hosted/outputs",
    });

    const alarmDefaults = {
      evaluationPeriods: 1,
      threshold: 1,
      comparisonOperator:
        cloudwatch.ComparisonOperator.GREATER_THAN_OR_EQUAL_TO_THRESHOLD,
      treatMissingData: cloudwatch.TreatMissingData.NOT_BREACHING,
    };
    for (const [alarmId, queue] of [
      ["AlarmReviewRecorderDLQ", recorderDLQ],
      ["AlarmReviewStatusDLQ", workflow.statusDLQ],
    ] as const) {
      new cloudwatch.Alarm(this, alarmId, {
        ...alarmDefaults,
        metric: queue.metricApproximateNumberOfMessagesVisible({
          period: cdk.Duration.minutes(5),
          statistic: "Maximum",
        }),
      });
    }
    for (const [alarmId, fn] of [
      ["AlarmWebhookErrors", workflow.webhook],
      ["AlarmReviewStatusErrors", workflow.reporting],
      ["AlarmReviewAdmissionErrors", workflow.admission],
      ["AlarmManagementErrors", mgmt.management],
      ["AlarmReviewRecorderErrors", recorder],
    ] as const) {
      new cloudwatch.Alarm(this, alarmId, {
        ...alarmDefaults,
        metric: fn.metricErrors({
          period: cdk.Duration.minutes(5),
          statistic: "Sum",
        }),
      });
    }
    new cloudwatch.Alarm(this, "AlarmReviewMachineFailed", {
      ...alarmDefaults,
      metric: workflow.reviewMachine.metricFailed({
        period: cdk.Duration.minutes(5),
        statistic: "Sum",
      }),
    });
    new cloudwatch.Alarm(this, "AlarmReviewMachineTimedOut", {
      ...alarmDefaults,
      metric: workflow.reviewMachine.metricTimedOut({
        period: cdk.Duration.minutes(5),
        statistic: "Sum",
      }),
    });
  }
}
