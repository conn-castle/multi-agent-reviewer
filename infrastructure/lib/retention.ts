import * as cdk from "aws-cdk-lib";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as iam from "aws-cdk-lib/aws-iam";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as logs from "aws-cdk-lib/aws-logs";
import * as s3 from "aws-cdk-lib/aws-s3";

export const historyRetentionPrefixes = [
  "runs/",
  "ecs-stop-reports/",
  "deployments/",
  "review-archive/",
];

export function retentionPolicy(
  bucket: s3.IBucket,
  writers: { patterns: string[]; roles: iam.IRole[] }[],
) {
  const deny = {
    Effect: "Deny",
    Principal: "*",
    Action: "s3:PutObjectRetention",
  };
  return [
    ...writers.map(({ patterns, roles }) => ({
      ...deny,
      Resource: patterns.map((pattern) => bucket.arnForObjects(pattern)),
      Condition: {
        ArnNotEquals: { "aws:PrincipalArn": roles.map((role) => role.roleArn) },
      },
    })),
    {
      ...deny,
      NotResource: writers.flatMap(({ patterns }) =>
        patterns.map((pattern) => bucket.arnForObjects(pattern)),
      ),
    },
    {
      Effect: "Deny",
      Principal: "*",
      Action: ["s3:BypassGovernanceRetention", "s3:PutObjectLegalHold"],
      Resource: bucket.arnForObjects("*"),
    },
  ];
}

interface RetentionProps {
  bucket: s3.IBucket;
  repository: ecr.IRepository;
  digest: string;
  lifecycleTable: string;
  lifecycleKey: string;
  cutoff: string;
}

export function reviewRetention(scope: cdk.Stack, props: RetentionProps) {
  const logGroup = new logs.LogGroup(scope, "ReviewRetentionLogs", {
    retention: logs.RetentionDays.ONE_MONTH,
  });
  const role = new iam.Role(scope, "ReviewRetentionRole", {
    assumedBy: new iam.ServicePrincipal("lambda.amazonaws.com"),
    inlinePolicies: {
      Retention: new iam.PolicyDocument({
        statements: [
          new iam.PolicyStatement({
            actions: ["logs:CreateLogStream", "logs:PutLogEvents"],
            resources: [logGroup.logGroupArn],
          }),
          new iam.PolicyStatement({
            actions: ["s3:ListBucketVersions"],
            resources: [props.bucket.bucketArn],
            conditions: {
              StringEquals: { "s3:prefix": historyRetentionPrefixes },
            },
          }),
          new iam.PolicyStatement({
            actions: ["s3:GetObjectRetention"],
            resources: historyRetentionPrefixes.map((prefix) =>
              props.bucket.arnForObjects(prefix + "*"),
            ),
          }),
          new iam.PolicyStatement({
            actions: ["s3:PutObjectRetention"],
            resources: historyRetentionPrefixes.map((prefix) =>
              props.bucket.arnForObjects(prefix + "*"),
            ),
            conditions: {
              StringEquals: { "s3:object-lock-mode": "COMPLIANCE" },
              NumericLessThanEquals: {
                // The request still targets 90 days. Allow S3's day rounding
                // if the caller clock is slightly ahead.
                "s3:object-lock-remaining-retention-days": 91,
              },
            },
          }),
          new iam.PolicyStatement({
            actions: ["dynamodb:UpdateItem"],
            resources: [
              scope.formatArn({
                service: "dynamodb",
                resource: "table",
                resourceName: props.lifecycleTable,
              }),
            ],
            conditions: {
              "ForAllValues:StringEquals": {
                "dynamodb:LeadingKeys": [
                  "review-retention",
                  "review-retention-archive",
                ],
              },
            },
          }),
          new iam.PolicyStatement({
            actions: [
              "kms:Decrypt",
              "kms:Encrypt",
              "kms:GenerateDataKey",
              "kms:DescribeKey",
            ],
            resources: [props.lifecycleKey],
            conditions: {
              StringEquals: {
                "kms:ViaService": `dynamodb.${scope.region}.${scope.urlSuffix}`,
              },
            },
          }),
        ],
      }),
    },
  });
  const fn = new lambda.DockerImageFunction(scope, "ReviewRetention", {
    role,
    code: lambda.DockerImageCode.fromEcr(props.repository, {
      tagOrDigest: props.digest,
      entrypoint: ["/var/runtime/review-retention"],
    }),
    architecture: lambda.Architecture.X86_64,
    memorySize: 512,
    timeout: cdk.Duration.minutes(15),
    logGroup,
    environment: {
      MAR_BUCKET: props.bucket.bucketName,
      MAR_AWS_ACCOUNT: scope.account,
      MAR_LIFECYCLE_TABLE: props.lifecycleTable,
      MAR_REVIEW_RETENTION_CUTOFF: props.cutoff,
    },
  });
  (fn.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.digest),
  );
  new events.Rule(scope, "ReviewRetentionDaily", {
    schedule: events.Schedule.rate(cdk.Duration.days(1)),
    targets: [new targets.LambdaFunction(fn)],
  });
  return fn;
}
