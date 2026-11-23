import * as cdk from "aws-cdk-lib";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import { IConstruct } from "constructs";
import platformLogging from "./platform-logging.json";

const goLambdaOverrides: Record<
  string,
  Partial<typeof platformLogging.goLambda>
> = platformLogging.goLambdaOverrides;

export function applicationLogLevel(stack: cdk.Stack): string {
  const { Type, Default, AllowedValues, Description } =
    platformLogging.logLevel;
  return new cdk.CfnParameter(stack, "LogLevel", {
    type: Type,
    default: Default,
    allowedValues: AllowedValues,
    description: Description,
  }).valueAsString;
}

// The functions of the application and update stacks run MAR's Go images.
export function applyPlatformLogging(stack: cdk.Stack, level: string): void {
  cdk.Aspects.of(stack).add({
    visit(node: IConstruct) {
      if (node instanceof lambda.CfnFunction) {
        // On a managed runtime an application log level can also set the
        // language's root logger level, as it does for Python.
        if (node.packageType !== "Image")
          throw new Error(
            `${node.node.path} is not an image function; the shared Lambda logging settings are only for MAR's Go images`,
          );
        node.addPropertyOverride("Environment.Variables.MAR_LOG_LEVEL", level);
        // Set the leaves so an existing LogGroup reference survives.
        const functionId = node.node.scope?.node.id ?? "";
        for (const [name, value] of Object.entries({
          ...platformLogging.goLambda,
          ...goLambdaOverrides[functionId],
        }))
          node.addPropertyOverride(`LoggingConfig.${name}`, value);
      } else if (node instanceof ecs.ContainerDefinition) {
        node.addEnvironment("MAR_LOG_LEVEL", level);
      } else if (node instanceof sfn.CfnStateMachine) {
        if (node.loggingConfiguration !== undefined)
          throw new Error(
            `${node.node.path} declares its own Step Functions logging; remove it or change the shared setting in platform-logging.json`,
          );
        node.addPropertyOverride(
          "LoggingConfiguration",
          platformLogging.stepFunctions,
        );
      }
    },
  });
}
