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
    if (v["Fn::If"]) {
      const [cond, whenTrue, whenFalse] = v["Fn::If"];
      const branch = refs[`__cond:${cond}`] === "false" ? whenFalse : whenTrue;
      return literal(branch, refs);
    }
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

test("two-release bridge: R_bridge preserves .58/.59 upgrade safety and prepares R_final KMS retirement + zero-KMS fresh installs", () => {
  const { application, lifecycle } = synthRelease();
  const account = "111122223333";
  const region = "us-east-1";

  // 1. LegacyRecoveryKey parameter defaults to "true" so .58/.59 upgrades keep RecoveryKey & PreUpdateVault08CD257C for 1 bridge hop.
  expect(lifecycle.Parameters.LegacyRecoveryKey).toEqual({
    Type: "String",
    AllowedValues: ["true", "false"],
    Default: "true",
  });
  expect(lifecycle.Conditions.HasLegacyRecoveryKey).toEqual({
    "Fn::Equals": [{ Ref: "LegacyRecoveryKey" }, "true"],
  });
  expect(lifecycle.Conditions.NotLegacyRecoveryKey).toEqual({
    "Fn::Equals": [{ Ref: "LegacyRecoveryKey" }, "false"],
  });

  const legacyKeyId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("RecoveryKey") &&
      lifecycle.Resources[id].Type === "AWS::KMS::Key",
  )!;
  expect(lifecycle.Resources[legacyKeyId].Condition).toBe(
    "HasLegacyRecoveryKey",
  );
  expect(lifecycle.Resources.PreUpdateVault08CD257C.Condition).toBe(
    "HasLegacyRecoveryKey",
  );
  const vaultV2Id = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("PreUpdateVaultV2") &&
      lifecycle.Resources[id].Type === "AWS::Backup::BackupVault",
  )!;
  expect(lifecycle.Resources[vaultV2Id].Condition).toBe("NotLegacyRecoveryKey");
  expect(lifecycle.Resources[vaultV2Id].DeletionPolicy).toBe(
    "RetainExceptOnCreate",
  );
  expect(lifecycle.Resources[vaultV2Id].UpdateReplacePolicy).toBe("Retain");
  expect(
    lifecycle.Resources[vaultV2Id].Properties.EncryptionKeyArn,
  ).toBeUndefined();
  expect(lifecycle.Outputs.LifecycleKey.Condition).toBe("HasLegacyRecoveryKey");

  // Every policy referencing RecoveryKey stays unconditional (so DependsOn never skips keyless compute)
  // while gating Statement[0].Effect ("Allow" vs "Deny") and Resource via Fn::If(HasLegacyRecoveryKey, ...).
  const fnLegacyPolicyId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("LifecycleFunctionsLegacyKeyPolicy") &&
      lifecycle.Resources[id].Type === "AWS::IAM::Policy",
  )!;
  for (const fnId of ["ControlHTTP", "PhaseWorker", "Failure", "Replay"]) {
    expect(lifecycle.Resources[fnId].Condition).toBeUndefined();
    expect(lifecycle.Resources[fnId].DependsOn).toContain(fnLegacyPolicyId);
  }
  const evaluateIf = (value: any, conditions: Record<string, boolean>): any => {
    if (Array.isArray(value))
      return value.map((item) => evaluateIf(item, conditions));
    if (value && typeof value === "object") {
      if (Array.isArray(value["Fn::If"])) {
        const [condName, ifTrue, ifFalse] = value["Fn::If"];
        if (condName in conditions) {
          return evaluateIf(
            conditions[condName] ? ifTrue : ifFalse,
            conditions,
          );
        }
      }
      return Object.fromEntries(
        Object.entries(value).map(([k, v]) => [k, evaluateIf(v, conditions)]),
      );
    }
    return value;
  };

  for (const resource of Object.values<any>(lifecycle.Resources)) {
    if (
      resource.Type === "AWS::IAM::Policy" &&
      JSON.stringify(resource.Properties).includes(legacyKeyId)
    ) {
      expect(resource.Condition).toBeUndefined();
      for (const stmt of resource.Properties.PolicyDocument.Statement) {
        expect(stmt.Effect).toEqual({
          "Fn::If": ["HasLegacyRecoveryKey", "Allow", "Deny"],
        });
        expect(stmt.Resource["Fn::If"][0]).toBe("HasLegacyRecoveryKey");
      }
      const evaluatedStmts = evaluateIf(
        resource.Properties.PolicyDocument.Statement,
        {
          HasLegacyRecoveryKey: false,
        },
      );
      expect(
        evaluatedStmts.map((stmt: any) => ({
          Effect: stmt.Effect,
          Resource: literal(stmt.Resource),
        })),
      ).toEqual(
        evaluatedStmts.map(() => ({
          Effect: "Deny",
          Resource: expect.stringMatching(
            /:key\/00000000-0000-0000-0000-000000000000$/,
          ),
        })),
      );
    }
  }

  // Control DynamoDB table keeps RecoveryKey when HasLegacyRecoveryKey=true and switches to AWS-owned when false;
  // RecoveryCache S3 bucket uses S3-managed encryption.
  const controlTable = Object.values<any>(lifecycle.Resources).find(
    (r) => r.Type === "AWS::DynamoDB::Table",
  )!;
  expect(controlTable.Properties.SSESpecification).toEqual({
    "Fn::If": [
      "HasLegacyRecoveryKey",
      {
        KMSMasterKeyId: { "Fn::GetAtt": [legacyKeyId, "Arn"] },
        SSEEnabled: true,
        SSEType: "KMS",
      },
      { SSEEnabled: false },
    ],
  });
  const recoveryCache = Object.values<any>(lifecycle.Resources).find(
    (r) => r.Type === "AWS::S3::Bucket",
  )!;
  expect(
    recoveryCache.Properties.BucketEncryption.ServerSideEncryptionConfiguration,
  ).toEqual([{ ServerSideEncryptionByDefault: { SSEAlgorithm: "AES256" } }]);

  // 2. Application stack handles /multi-agent-reviewer/lifecycle/key == "none" via HasLifecycleKey,
  // with unconditional IAM policies so keyless compute DependsOn never skips resources.
  const keyParam = Object.keys(application.Parameters).find((id) =>
    id.includes("lifecyclekey"),
  )!;
  expect(application.Conditions.HasLifecycleKey).toEqual({
    "Fn::Not": [{ "Fn::Equals": [{ Ref: keyParam }, "none"] }],
  });
  const appPolicyIds = new Set<string>();
  for (const [id, resource] of Object.entries<any>(application.Resources)) {
    if (
      resource.Type === "AWS::IAM::Policy" &&
      JSON.stringify(resource.Properties).includes("kms:")
    ) {
      appPolicyIds.add(id);
      expect(resource.Condition).toBeUndefined();
      for (const stmt of resource.Properties.PolicyDocument.Statement) {
        expect(stmt.Effect).toEqual({
          "Fn::If": ["HasLifecycleKey", "Allow", "Deny"],
        });
        expect(stmt.Resource["Fn::If"][0]).toBe("HasLifecycleKey");
      }
      const evaluatedStmts = evaluateIf(
        resource.Properties.PolicyDocument.Statement,
        {
          HasLifecycleKey: false,
        },
      );
      expect(
        evaluatedStmts.map((stmt: any) => ({
          Effect: stmt.Effect,
          Resource: literal(stmt.Resource),
        })),
      ).toEqual(
        evaluatedStmts.map(() => ({
          Effect: "Deny",
          Resource: expect.stringMatching(
            /:key\/00000000-0000-0000-0000-000000000000$/,
          ),
        })),
      );
    }
  }
  expect(appPolicyIds.size).toBe(4);
  for (const [prefix, resourceType, policyPrefix] of [
    [
      "HistoryAccess",
      "Custom::HistoryReader",
      "HistoryReaderLifecycleKeyPolicy",
    ],
    [
      "LifecycleSQL",
      "AWS::ECS::TaskDefinition",
      "LifecycleSQLLifecycleKeyPolicy",
    ],
    [
      "ReviewRecorder",
      "AWS::Lambda::Function",
      "ReviewRecorderLifecycleKeyPolicy",
    ],
  ]) {
    const fnId = Object.keys(application.Resources).find(
      (id) =>
        id.startsWith(prefix) &&
        application.Resources[id].Type === resourceType,
    )!;
    const policyId = Object.keys(application.Resources).find((id) =>
      id.startsWith(policyPrefix),
    )!;
    expect(application.Resources[fnId].Condition).toBeUndefined();
    expect(application.Resources[fnId].DependsOn).toContain(policyId);
  }
  const dynamoPolicyId = Object.keys(application.Resources).find((id) =>
    id.startsWith("LifecycleKeyDynamoPolicy"),
  )!;
  for (const fnPrefix of ["Webhook", "Management"]) {
    const fnId = Object.keys(application.Resources).find(
      (id) =>
        id.startsWith(fnPrefix) &&
        application.Resources[id].Type === "AWS::Lambda::Function",
    )!;
    expect(application.Resources[fnId].Condition).toBeUndefined();
    expect(application.Resources[fnId].DependsOn).toContain(dynamoPolicyId);
  }

  // 3. R_bridge DeploymentRole allows creating/reading PreUpdateVaultV2 (mar-preupd-*),
  // restricts backup:DeleteBackupVault strictly to this stack's PreUpdateVaultV2, and permits DynamoDB/Backup KMS rollback actions.
  const deploymentRoleId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      lifecycle.Resources[id].Type === "AWS::IAM::Role",
  )!;
  const stackUuid = "61af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const stackRefs = {
    "AWS::StackId": `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewerLifecycle/${stackUuid}`,
  };
  const thisV2Vault = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupd-${stackUuid}`;
  const deployment = policiesFor(lifecycle.Resources, deploymentRoleId);
  const v2Vault = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupd-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  const otherVault = `arn:aws:backup:${region}:${account}:backup-vault:mar-other-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  for (const action of [
    "backup:CreateBackupVault",
    "backup:DescribeBackupVault",
    "backup:GetBackupVaultAccessPolicy",
    "backup:GetBackupVaultNotifications",
    "backup:ListTags",
    "backup:TagResource",
    "backup:UntagResource",
  ]) {
    expect(permits(deployment, action, v2Vault, {}, stackRefs)).toBe(true);
    expect(permits(deployment, action, otherVault, {}, stackRefs)).toBe(false);
  }
  expect(
    permits(deployment, "backup:DeleteBackupVault", thisV2Vault, {}, stackRefs),
  ).toBe(true);
  expect(
    permits(deployment, "backup:DeleteBackupVault", v2Vault, {}, stackRefs),
  ).toBe(false);
  const legacyVaultByName = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupdate-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  expect(
    permits(
      deployment,
      "backup:DeleteBackupVault",
      legacyVaultByName,
      {},
      stackRefs,
    ),
  ).toBe(false);
  for (const kmsAction of [
    "kms:CreateGrant",
    "kms:Encrypt",
    "kms:ReEncryptFrom",
    "kms:ReEncryptTo",
    "kms:GenerateDataKeyWithoutPlaintext",
  ]) {
    expect(
      permits(
        deployment,
        kmsAction,
        `arn:aws:kms:${region}:${account}:key/1234`,
        {
          "kms:ViaService": `dynamodb.${region}.amazonaws.com`,
        },
      ),
    ).toBe(true);
  }

  // 4. Verify .58 -> R_bridge resource mutations and alarm deletions are permitted by DeploymentRole.
  const controlId = Object.keys(lifecycle.Resources).find(
    (id) =>
      id.startsWith("Control") &&
      lifecycle.Resources[id].Type === "AWS::DynamoDB::Table",
  )!;
  const legacyVaultArn = `reference:PreUpdateVault08CD257C:BackupVaultArn`;
  for (const [action, resource] of [
    ["dynamodb:UpdateTable", `reference:${controlId}:Arn`],
    [
      "s3:PutEncryptionConfiguration",
      `reference:${Object.keys(lifecycle.Resources).find((id) => id.startsWith("RecoveryCache") && lifecycle.Resources[id].Type === "AWS::S3::Bucket")!}:Arn`,
    ],
    [
      "cloudwatch:DeleteAlarms",
      `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycle-AlarmFailureErrors7340BB18-1234`,
    ],
    ["backup:DescribeBackupVault", legacyVaultArn],
  ] as const) {
    expect(permits(deployment, action, resource)).toBe(true);
  }
});
