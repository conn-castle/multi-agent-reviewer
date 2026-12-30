import * as cdk from "aws-cdk-lib";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as iam from "aws-cdk-lib/aws-iam";
import { Construct } from "constructs";
import type { StageTask } from "./tasks";

// What CloudFormation needs to read and update a bucket that already exists.
export const BUCKET_ACTIONS = [
  "s3:GetBucket*",
  // CFN's read handler discovers metadata, including absent settings.
  "s3:GetAccelerateConfiguration",
  "s3:GetLifecycleConfiguration",
  "s3:GetAnalyticsConfiguration",
  "s3:GetEncryptionConfiguration",
  "s3:GetInventoryConfiguration",
  "s3:GetMetricsConfiguration",
  "s3:GetReplicationConfiguration",
  "s3:GetIntelligentTieringConfiguration",
  "s3:ListTagsForResource",
  "s3:ListBucket",
  "s3:PutBucketTagging",
  "s3:TagResource",
  "s3:UntagResource",
  "s3:PutBucketVersioning",
  "s3:PutEncryptionConfiguration",
  "s3:PutBucketNotification",
  "s3:PutLifecycleConfiguration",
];

// What CloudFormation needs to read and tag a vault that already exists.
export const VAULT_ACCESS_ACTIONS = [
  "backup:DescribeBackupVault",
  "backup:GetBackupVaultAccessPolicy",
  "backup:GetBackupVaultNotifications",
  "backup:ListTags",
  "backup:TagResource",
  "backup:UntagResource",
];

// Keep the policy itself unconditional so DependsOn never skips resources
// (including Custom::HistoryReader) on installations without a key.
export function conditionalKeyPolicy(
  scope: Construct,
  id: string,
  props: {
    roles: iam.IRole[];
    keyArn: string;
    hasKey: cdk.CfnCondition;
    statements: Pick<iam.PolicyStatementProps, "actions" | "conditions">[];
    dependents?: cdk.CfnResource[];
  },
): iam.CfnPolicy {
  const policy = new iam.Policy(scope, id, {
    roles: props.roles,
    statements: props.statements.map(
      (statement) =>
        new iam.PolicyStatement({ ...statement, resources: [props.keyArn] }),
    ),
  });
  const resource = policy.node.defaultChild as iam.CfnPolicy;
  const nilKeyArn = cdk.Stack.of(scope).formatArn({
    service: "kms",
    resource: "key",
    resourceName: "00000000-0000-0000-0000-000000000000",
  });
  props.statements.forEach((_, index) => {
    const path = `PolicyDocument.Statement.${index}`;
    resource.addPropertyOverride(
      `${path}.Effect`,
      cdk.Fn.conditionIf(props.hasKey.logicalId, "Allow", "Deny"),
    );
    resource.addPropertyOverride(
      `${path}.Resource`,
      cdk.Fn.conditionIf(props.hasKey.logicalId, props.keyArn, nilKeyArn),
    );
  });
  for (const dependent of props.dependents ?? [])
    dependent.addResourceDependency(resource);
  return resource;
}

export function dynamoKeyStatement(region: string) {
  return {
    actions: [
      "kms:Decrypt",
      "kms:Encrypt",
      "kms:GenerateDataKey",
      "kms:DescribeKey",
    ],
    conditions: {
      StringEquals: { "kms:ViaService": `dynamodb.${region}.amazonaws.com` },
    },
  };
}

export function grantEcsRunTaskSync(
  role: iam.Role,
  cluster: ecs.ICluster,
  tasks: StageTask[],
): void {
  for (const task of tasks) task.definition.grantRun(role);
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
      resources: [
        role.stack.formatArn({
          service: "events",
          resource: "rule",
          resourceName: "StepFunctionsGetEventsForECSTaskRule",
        }),
      ],
    }),
  );
  role.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["ecs:DescribeTasks", "ecs:StopTask"],
      resources: ["*"],
      conditions: { ArnEquals: { "ecs:cluster": cluster.clusterArn } },
    }),
  );
}
