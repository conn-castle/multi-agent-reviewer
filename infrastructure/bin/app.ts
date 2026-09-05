#!/usr/bin/env node
import * as cdk from "aws-cdk-lib";
import { ReviewerStack } from "../lib/stack";

function requiredNumber(app: cdk.App, key: string): number {
  const value = Number(app.node.getContext(key));
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new Error(`context ${key} must be a positive integer`);
  }
  return value;
}

const app = new cdk.App();
const account = String(app.node.getContext("account"));
const region = String(app.node.getContext("region"));
new ReviewerStack(app, "MultiAgentReviewer", {
  env: { account, region },
  githubAppId: requiredNumber(app, "githubAppId"),
  githubInstallationId: requiredNumber(app, "githubInstallationId"),
  githubPrivateKeyParameterName: String(
    app.node.getContext("githubPrivateKeyParameterName"),
  ),
  artifactBucketName: String(app.node.getContext("artifactBucketName")),
});
