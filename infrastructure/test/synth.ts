import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { context as shippedContext } from "../cdk.json";
import { releaseStacks } from "../lib/release";

// Synthesize with the cdk.json context and flags release packaging uses, so
// assertions cover the shipped (minimized) templates.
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

// Default release templates are shared within a suite. Treat them as read-only.
let defaultRelease: ReturnType<typeof synthRelease>;
let canaryRelease: ReturnType<typeof synthRelease>;
export function release(canary = false) {
  if (canary)
    return (canaryRelease ??= synthRelease({
      resumeCanaryRepository: "acme/canary",
    }));
  return (defaultRelease ??= synthRelease());
}
