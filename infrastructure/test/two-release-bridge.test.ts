import {
  literal,
  permits,
  policiesFor,
  expectPermitsOnly,
  deploymentPolicies,
  resourceId,
} from "./iam";
import { release } from "./synth";

const account = "111122223333";
const region = "us-east-1";

let deployment: ReturnType<typeof deploymentPolicies>;
beforeAll(() => {
  deployment = deploymentPolicies(release().lifecycle.Resources);
});
test("two-release bridge: AssetsDeploymentRole and DeploymentRole allow every R2 addition and R1 deletion without forbidden broad grants", () => {
  const { application, lifecycle } = release();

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

  expectPermitsOnly(
    assetsDeployment,
    ["s3:PutBucketObjectLockConfiguration", "s3:PutLifecycleConfiguration"],
    {
      allow: [artifactsBucket],
      deny: ["arn:aws:s3:::other-bucket"],
      refs: assetsRefs,
    },
  );
  expectPermitsOnly(
    assetsDeployment,
    [
      "ecr:GetLifecyclePolicy",
      "ecr:PutLifecyclePolicy",
      "ecr:DeleteLifecyclePolicy",
    ],
    { allow: [imagesRepo], deny: [otherRepo], refs: assetsRefs },
  );
  const cacheBucketId = resourceId(
    lifecycle.Resources,
    "AWS::S3::Bucket",
    "RecoveryCache",
  );
  const cacheBucketArn = `reference:${cacheBucketId}:Arn`;

  // lifecycle.test.ts covers ReviewRetention Lambda, EventBridge and IAM cleanup
  // and the logs:DeleteResourcePolicy permission for legacy resource policies.
  expectPermitsOnly(deployment, ["logs:DeleteLogGroup"], {
    allow: [
      `arn:aws:logs:${region}:${account}:log-group:/aws/lambda/MultiAgentReviewer-ReviewRetention-a1b2`,
    ],
  });
  expectPermitsOnly(deployment, ["states:DeleteStateMachine"], {
    allow: [
      `arn:aws:states:${region}:${account}:stateMachine:FixtureMachine12345678-a1b2`,
    ],
  });
  const appStackId = `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewer/a1b2`;
  const testSgArn = `arn:aws:ec2:${region}:${account}:security-group/sg-0123456789abcdef0`;
  expectPermitsOnly(deployment, ["ec2:DeleteSecurityGroup"], {
    allow: [[testSgArn, { "aws:cloudformation:stack-id": appStackId }]],
    deny: [
      testSgArn,
      [
        testSgArn,
        {
          "aws:cloudformation:stack-id": appStackId.replace(
            "MultiAgentReviewer",
            "OtherApplication",
          ),
        },
      ],
    ],
  });
  expectPermitsOnly(deployment, ["ecs:DeregisterTaskDefinition"], {
    allow: [
      `arn:aws:ecs:${region}:${account}:task-definition/MultiAgentReviewer-FixtureTask:1`,
    ],
  });

  // 2. PhaseWorkerRole updates for R2 (e.g., adding ecs:RunTask + iam:PassRole)
  expectPermitsOnly(
    deployment,
    [
      "iam:PutRolePolicy",
      "iam:GetRolePolicy",
      "iam:DeleteRolePolicy",
      "iam:PassRole",
    ],
    {
      allow: [
        `arn:aws:iam::${account}:role/MultiAgentReviewerLifecycle-PhaseWorkerRole-a1b2`,
        `arn:aws:iam::${account}:role/MultiAgentReviewerLifecyc-PhaseWorkerRole-a1b2`,
      ],
    },
  );

  // 3. New R2 additions in DeploymentRole
  const licenseParam = `arn:aws:ssm:${region}:${account}:parameter/multi-agent-reviewer/license/key/attempt-1`;
  const otherParam = `arn:aws:ssm:${region}:${account}:parameter/other/license/key/attempt-1`;
  expectPermitsOnly(
    deployment,
    [
      "ssm:GetParameter",
      "ssm:GetParameters",
      "ssm:PutParameter",
      "ssm:DeleteParameter",
      "ssm:AddTagsToResource",
      "ssm:RemoveTagsFromResource",
      "ssm:ListTagsForResource",
    ],
    { allow: [licenseParam], deny: [otherParam] },
  );

  expectPermitsOnly(deployment, ["s3:PutLifecycleConfiguration"], {
    allow: [cacheBucketArn],
    deny: ["arn:aws:s3:::other-bucket"],
  });
  expect(permits(deployment, "cloudwatch:DescribeAlarms", "*")).toBe(true);

  const otherAlarm = `arn:aws:cloudwatch:${region}:${account}:alarm:OtherApp-Alarm`;
  expectPermitsOnly(
    deployment,
    [
      "cloudwatch:PutMetricAlarm",
      "cloudwatch:DeleteAlarms",
      "cloudwatch:TagResource",
      "cloudwatch:ListTagsForResource",
      "cloudwatch:UntagResource",
    ],
    {
      allow: [
        `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewer-Webhook5xx`,
        `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecycle-UpdateFail`,
        `arn:aws:cloudwatch:${region}:${account}:alarm:MultiAgentReviewerLifecyc-UpdateFail`,
      ],
      deny: [otherAlarm],
    },
  );
  // 4. Forbidden services/actions remain absent
  for (const statements of [deployment, assetsDeployment]) {
    expectPermitsOnly(statements, ["dynamodb:CreateTable"], {
      deny: [
        `arn:aws:dynamodb:${region}:${account}:table/MultiAgentReviewer-New`,
      ],
    });
    expectPermitsOnly(
      statements,
      ["sns:CreateTopic", "sns:Publish", "sns:Subscribe"],
      { deny: [`arn:aws:sns:${region}:${account}:MultiAgentReviewer-Alerts`] },
    );
  }
});

test("two-release bridge: History RDS and secret resources keep Retain policies so MultiAgentReviewer updates never trigger secretsmanager:GetSecretValue", () => {
  const { application } = release();
  const appStackId = `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewer/a1b2`;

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
      for (const arn of arns)
        expectPermitsOnly(deployment, ["secretsmanager:GetSecretValue"], {
          deny: [[arn, tags]],
        });
    }
  }

  for (const [type, count] of Object.entries(expectedCounts)) {
    expect(seenCounts[type]).toBe(count);
  }
});

test("two-release bridge: R_bridge preserves .58/.59 upgrade safety and prepares R_final KMS retirement + zero-KMS fresh installs", () => {
  const { application, lifecycle } = release();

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

  const legacyKeyId = resourceId(
    lifecycle.Resources,
    "AWS::KMS::Key",
    "RecoveryKey",
  );
  expect(lifecycle.Resources[legacyKeyId].Condition).toBe(
    "HasLegacyRecoveryKey",
  );
  expect(lifecycle.Resources.PreUpdateVault08CD257C.Condition).toBe(
    "HasLegacyRecoveryKey",
  );
  const vaultV2Id = resourceId(
    lifecycle.Resources,
    "AWS::Backup::BackupVault",
    "PreUpdateVaultV2",
  );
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
  const fnLegacyPolicyId = resourceId(
    lifecycle.Resources,
    "AWS::IAM::Policy",
    "LifecycleFunctionsLegacyKeyPolicy",
  );
  for (const fnId of ["ControlHTTP", "PhaseWorker", "Failure", "Replay"]) {
    expect(lifecycle.Resources[fnId].Condition).toBeUndefined();
    expect(lifecycle.Resources[fnId].DependsOn).toContain(fnLegacyPolicyId);
  }
  function keyPolicies(
    resources: Record<string, any>,
    needle: string,
    condition: string,
  ) {
    const ids = [];
    const disabled = { ["__cond:" + condition]: "false" };
    for (const [id, resource] of Object.entries(resources)) {
      if (
        resource.Type !== "AWS::IAM::Policy" ||
        !JSON.stringify(resource.Properties).includes(needle)
      )
        continue;
      ids.push(id);
      expect(resource.Condition).toBeUndefined();
      for (const stmt of resource.Properties.PolicyDocument.Statement) {
        expect(stmt.Effect).toEqual({ "Fn::If": [condition, "Allow", "Deny"] });
        expect(stmt.Resource["Fn::If"][0]).toBe(condition);
        expect(literal(stmt.Effect, disabled)).toBe("Deny");
        expect(literal(stmt.Resource, disabled)).toMatch(
          /:key\/00000000-0000-0000-0000-000000000000$/,
        );
      }
    }
    return ids;
  }
  expect(
    keyPolicies(lifecycle.Resources, legacyKeyId, "HasLegacyRecoveryKey"),
  ).toContain(fnLegacyPolicyId);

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
  expect(
    keyPolicies(application.Resources, "kms:", "HasLifecycleKey"),
  ).toHaveLength(4);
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
    const fnId = resourceId(application.Resources, resourceType, prefix);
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
    const fnId = resourceId(
      application.Resources,
      "AWS::Lambda::Function",
      fnPrefix,
    );
    expect(application.Resources[fnId].Condition).toBeUndefined();
    expect(application.Resources[fnId].DependsOn).toContain(dynamoPolicyId);
  }

  // 3. R_bridge DeploymentRole allows creating/reading PreUpdateVaultV2 (mar-preupd-*),
  // restricts backup:DeleteBackupVault strictly to this stack's PreUpdateVaultV2, and permits DynamoDB/Backup KMS rollback actions.
  const stackUuid = "61af3dc0-c28b-11f0-b8e9-0affdf13ea79";
  const stackRefs = {
    "AWS::StackId": `arn:aws:cloudformation:${region}:${account}:stack/MultiAgentReviewerLifecycle/${stackUuid}`,
  };
  const thisV2Vault = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupd-${stackUuid}`;
  const v2Vault = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupd-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  const otherVault = `arn:aws:backup:${region}:${account}:backup-vault:mar-other-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  expectPermitsOnly(
    deployment,
    [
      "backup:CreateBackupVault",
      "backup:DescribeBackupVault",
      "backup:GetBackupVaultAccessPolicy",
      "backup:GetBackupVaultNotifications",
      "backup:ListTags",
      "backup:TagResource",
      "backup:UntagResource",
    ],
    { allow: [v2Vault], deny: [otherVault], refs: stackRefs },
  );
  const legacyVaultByName = `arn:aws:backup:${region}:${account}:backup-vault:mar-preupdate-51af3dc0-c28b-11f0-b8e9-0affdf13ea79`;
  expectPermitsOnly(deployment, ["backup:DeleteBackupVault"], {
    allow: [thisV2Vault],
    deny: [v2Vault, legacyVaultByName],
    refs: stackRefs,
  });
  expectPermitsOnly(
    deployment,
    [
      "kms:CreateGrant",
      "kms:Encrypt",
      "kms:ReEncryptFrom",
      "kms:ReEncryptTo",
      "kms:GenerateDataKeyWithoutPlaintext",
    ],
    {
      allow: [
        [
          `arn:aws:kms:${region}:${account}:key/1234`,
          {
            "kms:ViaService": `dynamodb.${region}.amazonaws.com`,
          },
        ],
      ],
    },
  );
  // 4. Verify .58 -> R_bridge resource mutations and alarm deletions are permitted by DeploymentRole.
  const controlId = resourceId(
    lifecycle.Resources,
    "AWS::DynamoDB::Table",
    "Control",
  );
  const legacyVaultArn = `reference:PreUpdateVault08CD257C:BackupVaultArn`;
  for (const [action, resource] of [
    ["dynamodb:UpdateTable", `reference:${controlId}:Arn`],
    [
      "s3:PutEncryptionConfiguration",
      `reference:${resourceId(lifecycle.Resources, "AWS::S3::Bucket", "RecoveryCache")}:Arn`,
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
