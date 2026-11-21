import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as logs from "aws-cdk-lib/aws-logs";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import { applyPlatformLogging } from "../lib/platform-logging";

// A state machine added to either stack later gets the shared setting, and one
// that declares its own logging is refused rather than silently switched off.
const stackWith = (logging?: (scope: cdk.Stack) => sfn.LogOptions) => {
  const stack = new cdk.Stack(new cdk.App(), "Probe");
  applyPlatformLogging(stack);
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

test("a function that is not an image fails synthesis", () => {
  const stack = new cdk.Stack(new cdk.App(), "Probe");
  applyPlatformLogging(stack);
  new lambda.Function(stack, "Managed", {
    runtime: lambda.Runtime.PYTHON_3_13,
    handler: "index.handler",
    code: lambda.Code.fromInline("def handler(event, context): pass"),
  });
  expect(() => Template.fromStack(stack)).toThrow(
    "Probe/Managed/Resource is not an image function",
  );
});
