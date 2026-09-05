#!/usr/bin/env node
import * as cdk from "aws-cdk-lib";
import { ReviewerStack } from "../lib/stack";

const app = new cdk.App();
const account = String(app.node.getContext("account"));
const region = String(app.node.getContext("region"));
new ReviewerStack(app, "MultiAgentReviewer", {
  env: { account, region },
  githubAppId: Number(app.node.getContext("githubAppId")),
  githubInstallationId: Number(app.node.getContext("githubInstallationId")),
  githubPrivateKeyParameterName: String(
    app.node.getContext("githubPrivateKeyParameterName"),
  ),
  artifactBucketName: String(app.node.getContext("artifactBucketName")),
});
