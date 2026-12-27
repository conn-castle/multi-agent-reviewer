import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { releaseStacks } from "../lib/release";

const productionContext = JSON.parse(
  readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
).context;

// Fingerprints of every non-recorder resource, synthesized with the release
// packaging flags and parameters and sorted by logical ID. They include
// the IAM grants for Prepare, Review, Normalize, Consolidate, and Publish results.
// Regenerate them only for an intended change outside the recorder.
const baseline = {
  default: "ab0707ee47a35c0dca15cf4fd39c9cdcb2d911cc5c9245bd96d11ad564feb977",
  canary: "e1703c808dabbb6b0446da7330c81f157bc381dfff8e1e5eefeeeadd9c2a1e60",
};

function synth(canary: boolean) {
  const app = new cdk.App({
    analyticsReporting: false,
    context: {
      ...productionContext,
      "aws:cdk:enable-path-metadata": false,
      "aws:cdk:enable-asset-metadata": false,
      ...(canary ? { resumeCanaryRepository: "owner/name" } : {}),
    },
  });
  return Template.fromStack(releaseStacks(app).reviewer).toJSON();
}

test.each([false, true])(
  "recorder routing is isolated from the rest of the application (canary=%s)",
  (canary) => {
    const { Resources: resources } = synth(canary);
    const ids = Object.keys(resources).sort();
    const existing = ids
      .filter((id) => !id.startsWith("ReviewRecorder"))
      .map((id) => [id, resources[id]]);
    // Keep the recorder isolation comparison against the resource baseline.
    // The installation-wide environment setting is verified independently
    // against every synthesized function and task in lifecycle.test.ts.
    const recorders = ids.filter(
      (id) =>
        id.startsWith("ReviewRecorder") &&
        resources[id].Type === "AWS::Lambda::Function",
    );
    expect(recorders).toHaveLength(1);
    // Work on a copy so later assertions see the synthesized template.
    const compared = structuredClone(existing);
    for (const [, resource] of compared) {
      if (resource.Type === "AWS::Lambda::Function") {
        delete resource.Properties.Environment?.Variables?.MAR_LOG_LEVEL;
      } else if (resource.Type === "AWS::ECS::TaskDefinition") {
        for (const container of resource.Properties.ContainerDefinitions)
          container.Environment = container.Environment.filter(
            (variable: { Name: string }) => variable.Name !== "MAR_LOG_LEVEL",
          );
      }
    }
    const record = compared
      .map(([, resource]) => resource)
      .find(
        (resource: any) =>
          resource.Properties?.Name ===
          "/multi-agent-reviewer/hosted/deployment",
      ) as any;
    const pieces: unknown[] = record?.Properties?.Value?.["Fn::Join"]?.[1];
    expect(pieces).toBeDefined();
    const snapshot = JSON.parse(
      pieces
        .map((piece, i) => (typeof piece === "string" ? piece : `@@${i}@@`))
        .join(""),
    );
    expect(snapshot.functions.recorder).toStrictEqual({
      memory_mib: resources[recorders[0]].Properties.MemorySize,
      timeout_seconds: resources[recorders[0]].Properties.Timeout,
    });
    delete snapshot.functions.recorder;
    record.Properties.Value["Fn::Join"][1] = JSON.stringify(snapshot)
      .split(/@@(\d+)@@/)
      .map((part, i) => (i % 2 ? pieces[Number(part)] : part))
      .filter((part) => part !== "");
    expect(
      createHash("sha256").update(JSON.stringify(compared)).digest("hex"),
    ).toBe(baseline[canary ? "canary" : "default"]);
    const added = ids.filter((id) => id.startsWith("ReviewRecorder"));
    expect(added).toHaveLength(11);
    const get = (prefix: string, type: string) => {
      const found = added.filter(
        (id) => id.startsWith(prefix) && resources[id].Type === type,
      );
      expect(found).toHaveLength(1);
      return [found[0], resources[found[0]]] as const;
    };
    const [queueID, queue] = get("ReviewRecorderQueue", "AWS::SQS::Queue");
    const [dlqID, dlq] = get("ReviewRecorderDLQ", "AWS::SQS::Queue");
    const arn = (id: string) => ({ "Fn::GetAtt": [id, "Arn"] });
    expect(queue).toEqual({
      Type: "AWS::SQS::Queue",
      DeletionPolicy: "Retain",
      UpdateReplacePolicy: "Retain",
      Properties: {
        VisibilityTimeout: 900,
        MessageRetentionPeriod: 604800,
        SqsManagedSseEnabled: true,
        RedrivePolicy: { maxReceiveCount: 40, deadLetterTargetArn: arn(dlqID) },
      },
    });
    expect(dlq).toEqual({
      Type: "AWS::SQS::Queue",
      DeletionPolicy: "Retain",
      UpdateReplacePolicy: "Retain",
      Properties: {
        MessageRetentionPeriod: 1209600,
        SqsManagedSseEnabled: true,
      },
    });
    const [fnID, fn] = get("ReviewRecorder", "AWS::Lambda::Function");
    const [logID, log] = get("ReviewRecorderLogs", "AWS::Logs::LogGroup");
    expect(log.Properties.RetentionInDays).toBe(30);
    expect(fn.Properties).toMatchObject({
      Architectures: ["x86_64"],
      PackageType: "Zip",
      LoggingConfig: {
        LogGroup: { Ref: logID },
        LogFormat: "JSON",
        ApplicationLogLevel: "DEBUG",
        SystemLogLevel: "WARN",
      },
      Environment: {
        Variables: {
          MAR_RECORDER_MAX_RECEIVE_COUNT: String(
            queue.Properties.RedrivePolicy.maxReceiveCount,
          ),
        },
      },
      MemorySize: 512,
      Timeout: 120,
    });
    expect(fn.Properties).not.toHaveProperty("ReservedConcurrentExecutions");
    expect(JSON.stringify(fn.Properties.Code)).toContain("ReviewRecorderCode");
    const [, mapping] = get(
      "ReviewRecorderQueue",
      "AWS::Lambda::EventSourceMapping",
    );
    expect(mapping.Properties).toEqual({
      BatchSize: 1,
      EventSourceArn: arn(queueID),
      FunctionName: { Ref: fnID },
      FunctionResponseTypes: ["ReportBatchItemFailures"],
      MaximumBatchingWindowInSeconds: 0,
      ScalingConfig: { MaximumConcurrency: 2 },
    });

    const [stopID, stop] = get("ReviewRecorderECSStopped", "AWS::Events::Rule");
    const [endID, end] = get(
      "ReviewRecorderExecutionEnded",
      "AWS::Events::Rule",
    );
    for (const rule of [stop, end]) {
      expect(rule.Properties.Targets).toEqual([
        {
          Arn: arn(queueID),
          DeadLetterConfig: { Arn: arn(dlqID) },
          Id: "RecorderQueue",
        },
      ]);
    }
    const machineIds = [
      "ReviewMachine",
      ...(canary ? ["ResumeCanaryMachine"] : []),
    ].map((prefix) =>
      ids.find(
        (id) =>
          id.startsWith(prefix) &&
          resources[id].Type === "AWS::StepFunctions::StateMachine",
      ),
    );
    const stopPattern = stop.Properties.EventPattern;
    expect(stopPattern).toMatchObject({
      source: ["aws.ecs"],
      "detail-type": ["ECS Task State Change"],
      detail: {
        clusterArn: [fn.Properties.Environment.Variables.MAR_CLUSTER_ARN],
        lastStatus: ["STOPPED"],
        desiredStatus: ["STOPPED"],
      },
    });
    expect(Object.keys(stopPattern.detail).sort()).toEqual([
      "clusterArn",
      "desiredStatus",
      "group",
      "lastStatus",
    ]);
    expect(stopPattern.detail.group).toHaveLength(machineIds.length);
    for (const machine of machineIds)
      expect(JSON.stringify(stopPattern.detail.group)).toContain(
        `:execution:${machine}-`,
      );
    expect(end.Properties.EventPattern).toEqual({
      source: ["aws.states"],
      "detail-type": ["Step Functions Execution Status Change"],
      detail: {
        stateMachineArn: machineIds.map((id) => ({ Ref: id })),
        status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
      },
    });

    for (const [prefix, id] of [
      ["ReviewRecorderQueue", queueID],
      ["ReviewRecorderDLQ", dlqID],
    ]) {
      const [, policy] = get(prefix, "AWS::SQS::QueuePolicy");
      expect(policy.Properties.PolicyDocument.Statement).toEqual([
        {
          Action: "sqs:*",
          Condition: { Bool: { "aws:SecureTransport": "false" } },
          Effect: "Deny",
          Principal: { AWS: "*" },
          Resource: arn(id),
        },
        {
          Action: "sqs:SendMessage",
          Condition: {
            ArnEquals: { "aws:SourceArn": [arn(stopID), arn(endID)] },
          },
          Effect: "Allow",
          Principal: { Service: "events.amazonaws.com" },
          Resource: arn(id),
        },
      ]);
    }
    const [, role] = get("ReviewRecorderRole", "AWS::IAM::Role");
    const statements = role.Properties.Policies[0].PolicyDocument.Statement;
    expect(
      statements.flatMap((s: { Action: string | string[] }) => s.Action).sort(),
    ).toEqual(
      [
        "s3:GetObject",
        "s3:ListBucket",
        "s3:PutObject",
        "logs:CreateLogStream",
        "logs:PutLogEvents",
        "sqs:DeleteMessage",
        "sqs:GetQueueAttributes",
        "sqs:ReceiveMessage",
        "states:DescribeExecution",
        "states:GetExecutionHistory",
        "dynamodb:ConditionCheckItem",
        "dynamodb:DeleteItem",
        "dynamodb:GetItem",
        "dynamodb:PutItem",
      ].sort(),
    );
    const [keyPolicyId, keyPolicy] = get(
      "ReviewRecorderLifecycleKeyPolicy",
      "AWS::IAM::Policy",
    );
    expect(fn.DependsOn).toContain(keyPolicyId);
    expect(keyPolicy.Condition).toBeUndefined();
    expect(keyPolicy.Properties.PolicyDocument.Statement).toEqual([
      expect.objectContaining({
        Effect: { "Fn::If": ["HasLifecycleKey", "Allow", "Deny"] },
      }),
    ]);
    expect(
      keyPolicy.Properties.PolicyDocument.Statement.flatMap(
        (s: { Action: string | string[] }) => s.Action,
      ).sort(),
    ).toEqual(
      [
        "kms:Decrypt",
        "kms:Encrypt",
        "kms:GenerateDataKey",
        "kms:DescribeKey",
      ].sort(),
    );
    expect(statements).toContainEqual(
      expect.objectContaining({
        Action: "s3:PutObject",
        Condition: { StringEquals: { "s3:if-none-match": "*" } },
      }),
    );
    expect(statements).toContainEqual(
      expect.objectContaining({
        Action: "s3:ListBucket",
        Condition: {
          StringLike: {
            "s3:prefix": [
              "runs/*/execution-end/0-*.json",
              "runs/*/prepare/description.json",
            ],
          },
        },
      }),
    );
    for (const action of ["s3:GetObject", "s3:PutObject"]) {
      const grant = statements.find(
        (s: { Action: string }) => s.Action === action,
      );
      expect(
        grant.Resource.map((arn: { "Fn::Join": [string, unknown[]] }) =>
          arn["Fn::Join"][1].at(-1),
        ),
      ).toEqual([
        "/ecs-stop-reports/*.json",
        "/runs/*/execution-end/*.json",
        // The recorder reads the pull request that Prepare described.
        ...(action === "s3:GetObject"
          ? ["/runs/*/prepare/description.json"]
          : []),
      ]);
    }
    const namespaceParts =
      fn.Properties.Environment.Variables.MAR_RECORDER_NAMESPACE["Fn::Join"][1];
    const namespace = JSON.parse(
      namespaceParts
        .map((p: string | { Ref: string }) =>
          typeof p === "string" ? p : p.Ref,
        )
        .join(""),
    );
    expect(namespace.machines).toEqual(machineIds);
    expect(Object.keys(namespace.families)).toHaveLength(canary ? 20 : 17);
    for (const family of ids
      .filter((id) => resources[id].Type === "AWS::ECS::TaskDefinition")
      .map((id) => resources[id].Properties.Family)) {
      if (
        /ReviewTask|ExtractTask|NormalizeTask|PrepareTask|FinalizeTask/.test(
          family,
        )
      )
        expect(namespace.families[family]).toBe(canary ? 3 : 1);
      else expect(namespace.families[family]).toBeUndefined();
    }
  },
);
