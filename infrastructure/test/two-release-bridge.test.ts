import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { releaseStacks } from "../lib/release";

function synthRelease() {
  const app = new cdk.App({
    context: JSON.parse(readFileSync(resolve(__dirname, "../cdk.json"), "utf8"))
      .context,
  });
  const { assets, reviewer } = releaseStacks(app);
  return {
    assets: Template.fromStack(assets).toJSON(),
    application: Template.fromStack(reviewer).toJSON(),
    lifecycle: Template.fromStack(
      app.node.findChild("MultiAgentReviewerLifecycle") as cdk.Stack,
    ).toJSON(),
  };
}

const actions = (s: any) => [s.Action].flat();

function literal(v: any, refs: Record<string, string> = {}): any {
  if (Array.isArray(v)) return v.map((child) => literal(child, refs));
  if (v && typeof v === "object") {
    if (v.Ref)
      return (
        refs[v.Ref] ??
        (
          {
            "AWS::Partition": "aws",
            "AWS::Region": "us-east-1",
            "AWS::AccountId": "111122223333",
          } as any
        )[v.Ref] ??
        `${v.Ref}-native`
      );
    if (v["Fn::GetAtt"]) return `reference:${v["Fn::GetAtt"].join(":")}`;
    if (v["Fn::Join"])
      return literal(v["Fn::Join"][1], refs).join(v["Fn::Join"][0]);
    if (v["Fn::Split"])
      return literal(v["Fn::Split"][1], refs).split(v["Fn::Split"][0]);
    if (v["Fn::Select"])
      return literal(v["Fn::Select"][1], refs)[Number(v["Fn::Select"][0])];
  }
  return v;
}

const matches = (pattern: string, value: string) =>
  new RegExp(
    "^" +
      pattern
        .split("*")
        .map((p) => p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
        .join(".*") +
      "$",
  ).test(value);

function permits(
  statements: any[],
  action: string,
  resource: string,
  context: Record<string, string> = {},
  refs: Record<string, string> = {},
) {
  const matching = (s: any) =>
    actions(s).some((a: string) => matches(a, action)) &&
    [s.Resource ?? s.NotResource]
      .flat()
      .some((p) => matches(literal(p, refs), resource)) ===
      (s.Resource !== undefined) &&
    Object.entries(s.Condition ?? {}).every(([operator, conditions]) =>
      Object.entries(conditions as Record<string, unknown>).every(
        ([key, expected]) => {
          const value = context[key.replace(/^(?:aws|ec2):ResourceTag\//, "")];
          if (operator === "Null")
            return (value === undefined) === (expected === "true");
          const allowed = [expected].flat().map((item) => literal(item, refs));
          if (operator === "ArnNotEquals") return !allowed.includes(value);
          if (value === undefined) return false;
          if (operator === "Bool")
            return allowed.some((item) => String(item) === value);
          if (operator === "NumericLessThanEquals")
            return allowed.some((item) => Number(value) <= Number(item));
          if (
            ["StringEquals", "ArnEquals", "ForAllValues:StringEquals"].includes(
              operator,
            )
          )
            return allowed.includes(value);
          if (["StringLike", "ArnLike"].includes(operator))
            return allowed.some((pattern) => matches(pattern, value));
          throw new Error(`Unsupported IAM test condition: ${operator}`);
        },
      ),
    );
  return (
    !statements.some((s) => s.Effect === "Deny" && matching(s)) &&
    statements.some((s) => s.Effect === "Allow" && matching(s))
  );
}

function policiesFor(resources: any, role: string) {
  return Object.values(resources)
    .filter(
      (r: any) =>
        ["AWS::IAM::Policy", "AWS::IAM::ManagedPolicy"].includes(r.Type) &&
        r.Properties.Roles?.some((v: any) => v.Ref === role),
    )
    .flatMap((r: any) => r.Properties.PolicyDocument.Statement);
}

test("two-release bridge: AssetsDeploymentRole and DeploymentRole allow every R2 addition and R1 deletion without forbidden broad grants", () => {
  const { application, lifecycle } = synthRelease();
  const account = "111122223333";
  const region = "us-east-1";

  const [assetsRole] =
    application.Outputs.AssetsDeploymentRoleArn.Value["Fn::GetAtt"];
  const assetsDeployment = policiesFor(application.Resources, assetsRole);
  const assetsRefs = {
    ArtifactsBucket: "marassets-artifacts82dd59a1-4ukiglzx4ptw",
    ImageRepositoryName: "marassets-images12345678-abcd",
  };
  const artifactsBucket = `arn:aws:s3:::${assetsRefs.ArtifactsBucket}`;
  const imagesRepo = `arn:aws:ecr:${region}:${account}:repository/${assetsRefs.ImageRepositoryName}`;
  const otherRepo = `arn:aws:ecr:${region}:${account}:repository/other-app-repo`;

  for (const action of [
    "s3:PutBucketObjectLockConfiguration",
    "s3:PutLifecycleConfiguration",
  ]) {
    expect(
      permits(assetsDeployment, action, artifactsBucket, {}, assetsRefs),
    ).toBe(true);
    expect(
      permits(
        assetsDeployment,
        action,
        "arn:aws:s3:::other-bucket",
        {},
        assetsRefs,
      ),
    ).toBe(false);
  }
  for (const action of [
    "ecr:GetLifecyclePolicy",
    "ecr:PutLifecyclePolicy",
    "ecr:DeleteLifecyclePolicy",
  ]) {
    expect(permits(assetsDeployment, action, imagesRepo, {}, assetsRefs)).toBe(
      true,
    );
    expect(permits(assetsDeployment, action, otherRepo, {}, assetsRefs)).toBe(
      false,
    );
  }

  const deploymentRoleId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      lifecycle.Resources[id].Type === "AWS::IAM::Role",
  )!;
  const deployment = policiesFor(lifecycle.Resources, deploymentRoleId);
  const cacheBucketId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("RecoveryCache") &&
      lifecycle.Resources[id].Type === "AWS::S3::Bucket",
  )!;
  const cacheBucketArn = `reference:${cacheBucketId}:Arn`;

  // 1. Retained R1 cleanup permissions required for R2 deletions
  expect(
    permits(
      deployment,
      "lambda:DeleteFunction",
      `arn:aws:lambda:${region}:${account}:function:MultiAgentReviewer-ReviewRetention-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "events:RemoveTargets",
      `arn:aws:events:${region}:${account}:rule/MultiAgentReviewer-ReviewRetention-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "events:DeleteRule",
      `arn:aws:events:${region}:${account}:rule/MultiAgentReviewer-ReviewRetention-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "iam:DeleteRolePolicy",
      `arn:aws:iam::${account}:role/MultiAgentReviewer-ReviewRetentionRole-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "iam:DeleteRole",
      `arn:aws:iam::${account}:role/MultiAgentReviewer-ReviewRetentionRole-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "logs:DeleteLogGroup",
      `arn:aws:logs:${region}:${account}:log-group:/aws/lambda/MultiAgentReviewer-ReviewRetention-a1b2`,
    ),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "states:DeleteStateMachine",
      `arn:aws:states:${region}:${account}:stateMachine:FixtureMachine12345678-a1b2`,
    ),
  ).toBe(true);
  const appStackId = `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewer/a1b2`;
  const testSgArn = `arn:aws:ec2:${region}:${account}:security-group/sg-0123456789abcdef0`;
  expect(
    permits(deployment, "ec2:DeleteSecurityGroup", testSgArn, {
      "aws:cloudformation:stack-id": appStackId,
    }),
  ).toBe(true);
  expect(permits(deployment, "ec2:DeleteSecurityGroup", testSgArn)).toBe(false);
  expect(
    permits(deployment, "ec2:DeleteSecurityGroup", testSgArn, {
      "aws:cloudformation:stack-id": `arn:aws:cloudformation:${region}:${account}:stack/OtherApplication/a1b2`,
    }),
  ).toBe(false);
  expect(
    permits(
      deployment,
      "ecs:DeregisterTaskDefinition",
      `arn:aws:ecs:${region}:${account}:task-definition/MultiAgentReviewer-FixtureTask:1`,
    ),
  ).toBe(true);

  // 2. PhaseWorkerRole updates for R2 (e.g., adding ecs:RunTask + iam:PassRole)
  for (const workerRoleArn of [
    `arn:aws:iam::${account}:role/MultiAgentReviewerLifecycle-PhaseWorkerRole-a1b2`,
    `arn:aws:iam::${account}:role/MultiAgentReviewerLifecyc-PhaseWorkerRole-a1b2`,
  ]) {
    for (const action of [
      "iam:PutRolePolicy",
      "iam:GetRolePolicy",
      "iam:DeleteRolePolicy",
      "iam:PassRole",
    ]) {
      expect(permits(deployment, action, workerRoleArn)).toBe(true);
    }
  }

  // 3. New R2 additions in DeploymentRole
  const licenseParam = `arn:aws:ssm:${region}:${account}:parameter/multi-agent-reviewer/license/key/attempt-1`;
  const otherParam = `arn:aws:ssm:${region}:${account}:parameter/other/license/key/attempt-1`;
  for (const action of [
    "ssm:GetParameter",
    "ssm:GetParameters",
    "ssm:PutParameter",
    "ssm:DeleteParameter",
    "ssm:AddTagsToResource",
    "ssm:RemoveTagsFromResource",
    "ssm:ListTagsForResource",
  ]) {
    expect(permits(deployment, action, licenseParam)).toBe(true);
    expect(permits(deployment, action, otherParam)).toBe(false);
  }

  expect(
    permits(deployment, "s3:PutLifecycleConfiguration", cacheBucketArn),
  ).toBe(true);
  expect(
    permits(
      deployment,
      "s3:PutLifecycleConfiguration",
      "arn:aws:s3:::other-bucket",
    ),
  ).toBe(false);

  expect(permits(deployment, "logs:DeleteResourcePolicy", "*")).toBe(true);
  expect(permits(deployment, "cloudwatch:DescribeAlarms", "*")).toBe(true);

  for (const alarmArn of [
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewer-Webhook5xx`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycle-UpdateFail`,
    `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecyc-UpdateFail`,
  ]) {
    for (const action of [
      "cloudwatch:PutMetricAlarm",
      "cloudwatch:DeleteAlarms",
      "cloudwatch:TagResource",
      "cloudwatch:ListTagsForResource",
      "cloudwatch:UntagResource",
    ]) {
      expect(permits(deployment, action, alarmArn)).toBe(true);
    }
  }
  const otherAlarm = `arn:aws:cloudwatch:${region}:${account}:alarm:OtherApp-Alarm`;
  for (const action of [
    "cloudwatch:PutMetricAlarm",
    "cloudwatch:DeleteAlarms",
    "cloudwatch:TagResource",
    "cloudwatch:ListTagsForResource",
    "cloudwatch:UntagResource",
  ]) {
    expect(permits(deployment, action, otherAlarm)).toBe(false);
  }

  // 4. Forbidden services/actions remain absent
  for (const [action, resource] of [
    [
      "dynamodb:CreateTable",
      `arn:aws:dynamodb:${region}:${account}:table/MultiAgentReviewer-New`,
    ],
    [
      "sns:CreateTopic",
      `arn:aws:sns:${region}:${account}:MultiAgentReviewer-Alerts`,
    ],
    [
      "sns:Publish",
      `arn:aws:sns:${region}:${account}:MultiAgentReviewer-Alerts`,
    ],
    [
      "sns:Subscribe",
      `arn:aws:sns:${region}:${account}:MultiAgentReviewer-Alerts`,
    ],
  ]) {
    expect(permits(deployment, action, resource)).toBe(false);
    expect(permits(assetsDeployment, action, resource)).toBe(false);
  }
});

test("two-release bridge: History RDS and secret resources keep Retain policies so MultiAgentReviewer updates never trigger secretsmanager:GetSecretValue", () => {
  const { application, lifecycle } = synthRelease();
  const account = "111122223333";
  const region = "us-east-1";
  const appStackId = `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewer/a1b2`;

  const deploymentRoleId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      lifecycle.Resources[id].Type === "AWS::IAM::Role",
  )!;
  const deployment = policiesFor(lifecycle.Resources, deploymentRoleId);

  const expectedCounts: Record<string, number> = {
    "AWS::RDS::DBCluster": 1,
    "AWS::RDS::DBInstance": 1,
    "AWS::RDS::DBSubnetGroup": 1,
    "AWS::SecretsManager::Secret": 2,
    "AWS::SecretsManager::SecretTargetAttachment": 1,
  };
  const optionalTypes = new Set([
    "AWS::RDS::DBClusterParameterGroup",
    "AWS::RDS::DBParameterGroup",
  ]);

  const seenCounts: Record<string, number> = {};
  for (const [id, resource] of Object.entries<any>(application.Resources)) {
    const type: string = resource.Type;
    if (!(type in expectedCounts) && !optionalTypes.has(type)) continue;

    seenCounts[type] = (seenCounts[type] ?? 0) + 1;
    expect(resource.DeletionPolicy).toBe("Retain");
    expect(resource.UpdateReplacePolicy).toBe("Retain");

    if (type === "AWS::SecretsManager::Secret") {
      const tags = {
        "aws:cloudformation:logical-id": id,
        "aws:cloudformation:stack-id": appStackId,
      };
      const arns = [
        `arn:aws:secretsmanager:${region}:${account}:secret:${id}-abcdef`,
      ];
      if (id.startsWith("MultiAgentReviewerHistorySecret")) {
        arns.push(
          `arn:aws:secretsmanager:${region}:${account}:secret:MultiAgentReviewerHistorySe-abc123DEF456-abcdef`,
        );
      }
      for (const secretArn of arns) {
        expect(
          permits(deployment, "secretsmanager:GetSecretValue", secretArn, tags),
        ).toBe(false);
      }
    }
  }

  for (const [type, count] of Object.entries(expectedCounts)) {
    expect(seenCounts[type]).toBe(count);
  }
});
