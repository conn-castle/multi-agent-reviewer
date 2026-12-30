import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { releaseStacks } from "../lib/release";

// Synthesize with the cdk.json context and flags release packaging uses, so
// assertions cover the shipped (minimized) templates.
const shippedContext = JSON.parse(
  readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
).context;

export const shippedApp = (context: Record<string, unknown> = {}) =>
  new cdk.App({
    analyticsReporting: false,
    context: {
      ...shippedContext,
      "aws:cdk:enable-path-metadata": false,
      "aws:cdk:enable-asset-metadata": false,
      ...context,
    },
  });

export function synthRelease(context?: Record<string, unknown>) {
  const app = shippedApp(context);
  const { assets, reviewer } = releaseStacks(app);
  return {
    assets: Template.fromStack(assets).toJSON(),
    application: Template.fromStack(reviewer).toJSON(),
    lifecycle: Template.fromStack(
      app.node.findChild("MultiAgentReviewerLifecycle") as cdk.Stack,
    ).toJSON(),
  };
}
