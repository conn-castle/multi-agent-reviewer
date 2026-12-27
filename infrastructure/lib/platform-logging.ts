import * as cdk from "aws-cdk-lib";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import { IConstruct } from "constructs";
import { GO_FUNCTION } from "./lambda-code";
import platformLogging from "./platform-logging.json";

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

// The functions of the application and update stacks are MAR's Go executables.
export function applyPlatformLogging(stack: cdk.Stack, level: string): void {
  cdk.Aspects.of(stack).add({
    visit(node: IConstruct) {
      if (node instanceof lambda.CfnFunction) {
        // On Python, the profile's application level also sets the root
        // logger, admitting AWS SDK debug records. The setup functions cap it
        // in app-logging.py; a managed-runtime function here would not.
        if (
          node.packageType !== GO_FUNCTION.packageType ||
          node.runtime !== GO_FUNCTION.runtime
        )
          throw new Error(
            `${node.node.path} is not a ZIP function on ${GO_FUNCTION.runtime}; a language runtime needs its dependency loggers capped before it can use the shared Lambda logging profile`,
          );
        node.addPropertyOverride("Environment.Variables.MAR_LOG_LEVEL", level);
        // Set the leaves so an existing LogGroup reference survives.
        for (const [name, value] of Object.entries(platformLogging.lambda))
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
