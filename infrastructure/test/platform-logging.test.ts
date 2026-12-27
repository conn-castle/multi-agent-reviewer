import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as logs from "aws-cdk-lib/aws-logs";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import { GoFunction } from "../lib/lambda-code";
import { applyPlatformLogging } from "../lib/platform-logging";

// A state machine added to either stack later gets the shared setting, and one
// that declares its own logging is refused rather than silently switched off.
const stackWith = (logging?: (scope: cdk.Stack) => sfn.LogOptions) => {
  const stack = new cdk.Stack(new cdk.App(), "Probe");
  applyPlatformLogging(stack, "INFO");
  new sfn.StateMachine(stack, "Declared", {
    definitionBody: sfn.DefinitionBody.fromChainable(new sfn.Pass(stack, "Go")),
    logs: logging?.(stack),
  });
  return stack;
};

test("a state machine without its own logging gets logging off", () => {
  const machines = Template.fromStack(stackWith()).findResources(
    "AWS::StepFunctions::StateMachine",
  );
  expect(Object.values(machines)).toHaveLength(1);
  for (const machine of Object.values(machines))
    expect(machine.Properties.LoggingConfiguration).toEqual({
      Level: "OFF",
      IncludeExecutionData: false,
    });
});

test("a state machine that declares its own logging fails synthesis", () => {
  const stack = stackWith((scope) => ({
    destination: new logs.LogGroup(scope, "Executions"),
    level: sfn.LogLevel.ALL,
  }));
  expect(() => Template.fromStack(stack)).toThrow(
    "Probe/Declared/Resource declares its own Step Functions logging",
  );
});

test("a function on a language runtime fails synthesis", () => {
  const stack = new cdk.Stack(new cdk.App(), "Probe");
  applyPlatformLogging(stack, "INFO");
  new lambda.Function(stack, "Managed", {
    runtime: lambda.Runtime.PYTHON_3_13,
    handler: "index.handler",
    code: lambda.Code.fromInline("def handler(event, context): pass"),
  });
  expect(() => Template.fromStack(stack)).toThrow(
    "Probe/Managed/Resource is not a ZIP function on provided.al2023",
  );
});

test("each function has system WARN and keeps its log group", () => {
  const stack = new cdk.Stack(new cdk.App(), "Probe");
  applyPlatformLogging(stack, "INFO");
  const bucket = s3.Bucket.fromBucketName(stack, "Artifacts", "mar-artifacts");
  const checks = ["ReviewRecorder", "OtherFunction"].map((id) => {
    const logGroup = new logs.LogGroup(stack, `${id}Logs`);
    const groupId = stack.getLogicalId(
      logGroup.node.defaultChild as logs.CfnLogGroup,
    );
    const fn = new GoFunction(stack, id, {
      code: lambda.Code.fromBucket(bucket, "lambda-code/code.zip"),
      logGroup,
    });
    const logicalId = stack.getLogicalId(
      fn.node.defaultChild as lambda.CfnFunction,
    );
    return { logicalId, groupId };
  });
  const functions = Template.fromStack(stack).findResources(
    "AWS::Lambda::Function",
  );
  for (const { logicalId, groupId } of checks) {
    expect(functions[logicalId].Properties.LoggingConfig).toEqual({
      LogFormat: "JSON",
      ApplicationLogLevel: "DEBUG",
      SystemLogLevel: "WARN",
      LogGroup: { Ref: groupId },
    });
  }
});
