import * as lambda from "aws-cdk-lib/aws-lambda";
import * as s3 from "aws-cdk-lib/aws-s3";
import { Construct } from "constructs";

// MAR's Lambda deployment packages, each built from cmd/<name>. The release
// worker carries them and stages them in the artifacts bucket under their
// SHA-256 before CloudFormation creates or updates a function
// (internal/install/lambda_code.go).
export const LAMBDA_PACKAGES = [
  "management",
  "webhook",
  "review-status",
  "review-recorder",
] as const;
export type LambdaPackage = (typeof LAMBDA_PACKAGES)[number];

// Outside every expiration rule of the bucket: CloudFormation reads the
// previous release's package again when an update rolls back.
export const LAMBDA_CODE_PREFIX = "lambda-code/";

export function lambdaCodeKey(name: LambdaPackage, sha256: string): string {
  return `${LAMBDA_CODE_PREFIX}${sha256}/${name}.zip`;
}

export function lambdaCode(
  bucket: s3.IBucket,
  sha256: Record<LambdaPackage, string>,
): Record<LambdaPackage, lambda.Code> {
  const code = (name: LambdaPackage) =>
    lambda.Code.fromBucket(bucket, lambdaCodeKey(name, sha256[name]));
  return {
    management: code("management"),
    webhook: code("webhook"),
    "review-status": code("review-status"),
    "review-recorder": code("review-recorder"),
  };
}

// Lambda keeps its own copy of the package (COPY), so the function needs no
// access to the bucket and has no image cache that AWS reclaims when idle.
export const GO_FUNCTION = {
  packageType: "Zip",
  runtime: "provided.al2023",
  handler: "bootstrap",
  architectures: ["x86_64"],
} as const;

/** A MAR function: a Go executable on Lambda's OS-only runtime. */
export class GoFunction extends lambda.Function {
  constructor(
    scope: Construct,
    id: string,
    props: Omit<
      lambda.FunctionProps,
      "runtime" | "handler" | "architecture" | "vpc"
    >,
  ) {
    super(scope, id, {
      ...props,
      runtime: lambda.Runtime.PROVIDED_AL2023,
      handler: GO_FUNCTION.handler,
      architecture: lambda.Architecture.X86_64,
    });
    const fn = this.node.defaultChild as lambda.CfnFunction;
    fn.packageType = GO_FUNCTION.packageType;
    fn.addPropertyOverride("Code.S3ObjectStorageMode", "COPY");
  }
}
