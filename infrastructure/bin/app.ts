#!/usr/bin/env node
import * as cdk from "aws-cdk-lib";
import { releaseStacks } from "../lib/release";

const app = new cdk.App();
releaseStacks(app);
app.synth();
