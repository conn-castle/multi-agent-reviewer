import * as cdk from "aws-cdk-lib";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as events from "aws-cdk-lib/aws-events";
import * as iam from "aws-cdk-lib/aws-iam";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as logs from "aws-cdk-lib/aws-logs";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import * as sqs from "aws-cdk-lib/aws-sqs";

interface RecorderProps {
  bucket: s3.IBucket;
  repository: ecr.IRepository;
  digest: string;
  clusterArn: string;
  groupPrefixes: string[];
  machines: sfn.StateMachine[];
  families: Record<string, number>;
  lifecycleTable: string;
  lifecycleKey: string;
  hasLifecycleKey: cdk.CfnCondition;
}

export function reviewRecorder(scope: cdk.Stack, props: RecorderProps) {
  const dlq = new sqs.Queue(scope, "ReviewRecorderDLQ", {
    retentionPeriod: cdk.Duration.days(14),
    encryption: sqs.QueueEncryption.SQS_MANAGED,
    enforceSSL: true,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  const maxReceiveCount = 40;
  const queue = new sqs.Queue(scope, "ReviewRecorderQueue", {
    visibilityTimeout: cdk.Duration.minutes(15),
    retentionPeriod: cdk.Duration.days(7),
    deadLetterQueue: { queue: dlq, maxReceiveCount },
    encryption: sqs.QueueEncryption.SQS_MANAGED,
    enforceSSL: true,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  const logGroup = new logs.LogGroup(scope, "ReviewRecorderLogs", {
    retention: logs.RetentionDays.ONE_MONTH,
  });
  const table = scope.formatArn({
    service: "dynamodb",
    resource: "table",
    resourceName: props.lifecycleTable,
  });
  const keys = (...partitions: string[]) => ({
    "ForAllValues:StringEquals": { "dynamodb:LeadingKeys": partitions },
  });
  const prefixes = ["ecs-stop-reports/*.json", "runs/*/execution-end/*.json"];
  const evidence = prefixes.map((prefix) => props.bucket.arnForObjects(prefix));
  const role = new iam.Role(scope, "ReviewRecorderRole", {
    assumedBy: new iam.ServicePrincipal("lambda.amazonaws.com"),
    inlinePolicies: {
      Recorder: new iam.PolicyDocument({
        statements: [
          new iam.PolicyStatement({
            actions: [
              "sqs:ReceiveMessage",
              "sqs:DeleteMessage",
              "sqs:GetQueueAttributes",
            ],
            resources: [queue.queueArn],
          }),
          new iam.PolicyStatement({
            actions: ["logs:CreateLogStream", "logs:PutLogEvents"],
            resources: [logGroup.logGroupArn],
          }),
          new iam.PolicyStatement({
            actions: ["s3:GetObject"],
            resources: evidence,
          }),
          new iam.PolicyStatement({
            actions: ["s3:ListBucket"],
            resources: [props.bucket.bucketArn],
            conditions: {
              StringLike: { "s3:prefix": "runs/*/execution-end/0-*.json" },
            },
          }),
          new iam.PolicyStatement({
            actions: ["s3:PutObject"],
            resources: evidence,
            conditions: { StringEquals: { "s3:if-none-match": "*" } },
          }),
          new iam.PolicyStatement({
            actions: ["states:DescribeExecution", "states:GetExecutionHistory"],
            resources: props.machines.map((machine) =>
              scope.formatArn({
                service: "states",
                resource: "execution",
                resourceName: `${machine.stateMachineName}:*`,
                arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
              }),
            ),
          }),
          new iam.PolicyStatement({
            actions: ["dynamodb:GetItem"],
            resources: [table],
            conditions: keys("lifecycle", "lifecycle-writer"),
          }),
          new iam.PolicyStatement({
            actions: ["dynamodb:ConditionCheckItem"],
            resources: [table],
            conditions: keys("lifecycle"),
          }),
          new iam.PolicyStatement({
            actions: ["dynamodb:PutItem", "dynamodb:DeleteItem"],
            resources: [table],
            conditions: keys("lifecycle-writer"),
          }),
        ],
      }),
    },
  });
  // AWS does not document the minimum for item writes; match the other lifecycle writers.
  // https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/encryption.usagenotes.html
  const recorderKeyPolicy = new iam.Policy(
    scope,
    "ReviewRecorderLifecycleKeyPolicy",
    {
      roles: [role],
      statements: [
        new iam.PolicyStatement({
          actions: [
            "kms:Decrypt",
            "kms:Encrypt",
            "kms:GenerateDataKey",
            "kms:DescribeKey",
          ],
          resources: [props.lifecycleKey],
          conditions: {
            StringEquals: {
              "kms:ViaService": `dynamodb.${scope.region}.amazonaws.com`,
            },
          },
        }),
      ],
    },
  );
  const recorderKeyCfnPolicy = recorderKeyPolicy.node
    .defaultChild as iam.CfnPolicy;
  const nilKmsKeyArn = scope.formatArn({
    service: "kms",
    resource: "key",
    resourceName: "00000000-0000-0000-0000-000000000000",
  });
  recorderKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Effect",
    cdk.Fn.conditionIf(props.hasLifecycleKey.logicalId, "Allow", "Deny"),
  );
  recorderKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Resource",
    cdk.Fn.conditionIf(
      props.hasLifecycleKey.logicalId,
      props.lifecycleKey,
      nilKmsKeyArn,
    ),
  );
  const recorder = new lambda.DockerImageFunction(scope, "ReviewRecorder", {
    role,
    code: lambda.DockerImageCode.fromEcr(props.repository, {
      tagOrDigest: props.digest,
      entrypoint: ["/var/runtime/review-recorder"],
    }),
    architecture: lambda.Architecture.X86_64,
    memorySize: 512,
    timeout: cdk.Duration.seconds(120),
    logGroup,
    environment: {
      MAR_BUCKET: props.bucket.bucketName,
      MAR_CLUSTER_ARN: props.clusterArn,
      MAR_LIFECYCLE_TABLE: props.lifecycleTable,
      MAR_RECORDER_QUEUE_ARN: queue.queueArn,
      MAR_RECORDER_MAX_RECEIVE_COUNT: String(maxReceiveCount),
      MAR_RECORDER_NAMESPACE: scope.toJsonString({
        machines: props.machines.map((machine) => machine.stateMachineArn),
        families: props.families,
      }),
    },
  });
  const recorderFn = recorder.node.defaultChild as lambda.CfnFunction;
  recorderFn.addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.digest),
  );
  recorderFn.addResourceDependency(recorderKeyCfnPolicy);
  new lambda.CfnEventSourceMapping(scope, "ReviewRecorderQueueMapping", {
    functionName: recorder.functionName,
    eventSourceArn: queue.queueArn,
    batchSize: 1,
    maximumBatchingWindowInSeconds: 0,
    scalingConfig: { maximumConcurrency: 2 },
    functionResponseTypes: ["ReportBatchItemFailures"],
  });

  const stopRule = new events.Rule(scope, "ReviewRecorderECSStopped", {
    eventPattern: {
      source: ["aws.ecs"],
      detailType: ["ECS Task State Change"],
      detail: {
        clusterArn: [props.clusterArn],
        group: props.groupPrefixes.map((prefix) => ({ prefix })),
        lastStatus: ["STOPPED"],
        desiredStatus: ["STOPPED"],
      },
    },
  });
  const endRule = new events.Rule(scope, "ReviewRecorderExecutionEnded", {
    eventPattern: {
      source: ["aws.states"],
      detailType: ["Step Functions Execution Status Change"],
      detail: {
        stateMachineArn: props.machines.map(
          (machine) => machine.stateMachineArn,
        ),
        status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
      },
    },
  });
  for (const rule of [stopRule, endRule]) {
    const target: events.CfnRule.TargetProperty = {
      arn: queue.queueArn,
      id: "RecorderQueue",
      deadLetterConfig: { arn: dlq.queueArn },
    };
    (rule.node.defaultChild as events.CfnRule).targets = [target];
  }
  for (const destination of [queue, dlq]) {
    destination.addToResourcePolicy(
      new iam.PolicyStatement({
        actions: ["sqs:SendMessage"],
        resources: [destination.queueArn],
        principals: [new iam.ServicePrincipal("events.amazonaws.com")],
        conditions: {
          ArnEquals: { "aws:SourceArn": [stopRule.ruleArn, endRule.ruleArn] },
        },
      }),
    );
  }
  // Stable outputs identify the CloudWatch metric dimensions even after
  // CloudFormation gives the queues and rules new physical names.
  new cdk.CfnOutput(scope, "ReviewRecorderDLQName", { value: dlq.queueName });
  new cdk.CfnOutput(scope, "ReviewRecorderECSRuleName", {
    value: stopRule.ruleName,
  });
  new cdk.CfnOutput(scope, "ReviewRecorderExecutionRuleName", {
    value: endRule.ruleName,
  });
  return { recorder, dlq };
}
