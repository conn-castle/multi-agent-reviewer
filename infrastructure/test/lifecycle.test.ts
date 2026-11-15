import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { releaseStacks } from "../lib/release";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { resolve } from "node:path";

const synthRelease = () => {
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
};
let releaseTemplates: ReturnType<typeof synthRelease>;
beforeAll(() => {
  releaseTemplates = synthRelease();
});
const release = () => releaseTemplates;
const template = () => release().lifecycle;
const actions = (s: any) => [s.Action].flat();
function policiesFor(resources: any, role: string) {
  return Object.values(resources)
    .filter(
      (r: any) =>
        ["AWS::IAM::Policy", "AWS::IAM::ManagedPolicy"].includes(r.Type) &&
        r.Properties.Roles?.some((v: any) => v.Ref === role),
    )
    .flatMap((r: any) => r.Properties.PolicyDocument.Statement);
}

function deploymentStatements() {
  const resources = template().Resources;
  const role = Object.keys(resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      resources[id].Type === "AWS::IAM::Role",
  )!;
  return policiesFor(resources, role);
}

test("release catalog defaults stay in CloudFormation and every deployed consumer uses its parameter", () => {
  const { application, lifecycle } = release();
  for (const t of [application, lifecycle])
    expect(t.Parameters.CatalogURL).toEqual({
      Type: "String",
      MinLength: 1,
      Default: "https://multiagentreviewer.com/api/releases",
    });
  const controllers = Object.values(lifecycle.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Function",
  ) as any[];
  expect(controllers).toHaveLength(6);
  for (const controller of controllers)
    expect(controller.Properties.Environment.Variables.MAR_CATALOG_URL).toEqual(
      {
        Ref: "CatalogURL",
      },
    );
  expect(
    lifecycle.Resources.ApplyBuild.Properties.Environment.EnvironmentVariables,
  ).toContainEqual({ Name: "MAR_CATALOG_URL", Value: { Ref: "CatalogURL" } });
  const management = Object.entries(application.Resources).find(
    ([id, r]: any) =>
      id.startsWith("Management") && r.Type === "AWS::Lambda::Function",
  )![1] as any;
  expect(management.Properties.Environment.Variables.MAR_CATALOG_URL).toEqual({
    Ref: "CatalogURL",
  });
  // Exercise the same transformation used by release packaging, so bootstrap
  // accepts the override before completion starts using the management consumer.
  const bootstrap = JSON.parse(
    execFileSync(
      process.execPath,
      [
        "--input-type=module",
        "-e",
        `import { readFileSync } from "node:fs";
const { bootstrapTemplate } = await import(process.argv[1]);
process.stdout.write(JSON.stringify(bootstrapTemplate(JSON.parse(readFileSync(0, "utf8")))));`,
        resolve(__dirname, "../../scripts/browser-bootstrap.mjs"),
      ],
      { input: JSON.stringify(application), encoding: "utf8", timeout: 30000 },
    ),
  );
  expect(bootstrap.Parameters.CatalogURL).toEqual(
    application.Parameters.CatalogURL,
  );
});

test("independent recovery resources retain data and have no unconditional backup expiry", () => {
  const t = template();
  for (const r of Object.values(t.Resources) as any[]) {
    if (
      [
        "AWS::DynamoDB::Table",
        "AWS::S3::Bucket",
        "AWS::KMS::Key",
        "AWS::Backup::BackupVault",
        "AWS::Lambda::Function",
        "AWS::Lambda::Version",
        "AWS::Lambda::Alias",
      ].includes(r.Type)
    )
      expect(r.DeletionPolicy).toBe("Retain");
    if (r.Type === "AWS::DynamoDB::Table")
      expect(r.Properties.TimeToLiveSpecification).toBeUndefined();
    if (r.Type === "AWS::S3::Bucket") {
      expect(r.Properties.VersioningConfiguration.Status).toBe("Enabled");
      expect(r.Properties.LifecycleConfiguration).toBeUndefined();
    }
  }
  const functions = Object.entries(t.Resources).filter(
    ([, r]: any) => r.Type === "AWS::Lambda::Function",
  );
  expect(functions).toHaveLength(6);
  expect(
    Object.values(t.Resources).filter(
      (r: any) => r.Type === "AWS::Lambda::Version",
    ),
  ).toHaveLength(6);
  expect(
    Object.values(t.Resources).filter(
      (r: any) => r.Type === "AWS::Lambda::Alias",
    ),
  ).toHaveLength(12);
  const urls = Object.values(t.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Url",
  ) as any[];
  expect(urls.map((r) => r.Properties.Qualifier).sort()).toEqual([
    "active",
    "recovery",
  ]);
  for (const permission of Object.values(t.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Permission",
  ) as any[])
    expect(permission.DependsOn?.length).toBeGreaterThan(0);
});

test("retained backup vault names are valid and distinct across same-name stack incarnations", () => {
  const resources = template().Resources;
  const vaults = Object.entries(resources).filter(
    ([, r]: any) => r.Type === "AWS::Backup::BackupVault",
  );
  expect(vaults).toHaveLength(1);
  const [id, vault] = vaults[0] as [string, any];
  expect(id).toBe("PreUpdateVault08CD257C");
  expect(vault.DeletionPolicy).toBe("Retain");
  expect(vault.UpdateReplacePolicy).toBe("Retain");
  const key = vault.Properties.EncryptionKeyArn["Fn::GetAtt"][0];
  expect(resources[key].Type).toBe("AWS::KMS::Key");
  expect(resources[key].DeletionPolicy).toBe("Retain");
  expect(resources[key].UpdateReplacePolicy).toBe("Retain");

  // Interpret the synthesized intrinsics with CFN semantics; do not reconstruct
  // the naming algorithm in the assertion. These UUIDs share every early part.
  const evaluate = (value: any, stackId: string): any => {
    if (typeof value === "string" || typeof value === "number") return value;
    if (value.Ref === "AWS::StackId") return stackId;
    if (value["Fn::Join"]) {
      const [delimiter, parts] = value["Fn::Join"];
      return parts.map((part: any) => evaluate(part, stackId)).join(delimiter);
    }
    if (value["Fn::Split"]) {
      const [delimiter, source] = value["Fn::Split"];
      return evaluate(source, stackId).split(delimiter);
    }
    if (value["Fn::Select"]) {
      const [index, source] = value["Fn::Select"];
      return evaluate(source, stackId)[Number(index)];
    }
    throw Error(`Unsupported vault name expression: ${JSON.stringify(value)}`);
  };
  const names = [
    "51af3dc0-c28b-11f0-b8e9-0affdf13ea79",
    "51af3dc0-c28b-11f0-b8e9-0affdf13ea80",
  ].map((uuid) =>
    evaluate(
      vault.Properties.BackupVaultName,
      `arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/${uuid}`,
    ),
  );
  for (const name of names) {
    expect(name).toMatch(/^[a-zA-Z0-9_-]{2,50}$/);
    expect(name.length).toBeLessThanOrEqual(50);
  }
  expect(names[0]).not.toBe(names[1]);
});

test("shipped lifecycle dependency graph is deployable and workflows retain legacy and immutable source routes", () => {
  const t = template();
  const resources = t.Resources as Record<string, any>;
  const dependencies = (value: any): string[] => {
    if (!value || typeof value !== "object") return [];
    if (Array.isArray(value)) return value.flatMap(dependencies);
    let refs: string[] = [];
    if (value.Ref && resources[value.Ref]) refs.push(value.Ref);
    if (value["Fn::GetAtt"] && resources[value["Fn::GetAtt"][0]])
      refs.push(value["Fn::GetAtt"][0]);
    return [...refs, ...Object.values(value).flatMap(dependencies)];
  };
  const visiting = new Set<string>(),
    visited = new Set<string>();
  const visit = (id: string) => {
    if (visited.has(id)) return;
    if (visiting.has(id))
      throw Error(
        "Circular CloudFormation dependency: " + [...visiting, id].join(" -> "),
      );
    visiting.add(id);
    const r = resources[id];
    for (const target of [...dependencies(r), ...[r.DependsOn ?? []].flat()])
      if (resources[target]) visit(target);
    visiting.delete(id);
    visited.add(id);
  };
  for (const id of Object.keys(resources)) visit(id);
  const workflow = Object.values(resources).find(
    (r: any) => r.Type === "AWS::StepFunctions::StateMachine",
  ) as any;
  expect(JSON.stringify(workflow.Properties)).toContain(":active");
  const worker = resources.PhaseWorker;
  expect(
    JSON.stringify(
      worker.Properties.Environment.Variables.MAR_LIFECYCLE_MACHINE,
    ),
  ).not.toContain('"Ref":"Workflow"');
  const eventsPermissions = Object.values(resources).filter(
    (r: any) =>
      r.Type === "AWS::Lambda::Permission" &&
      r.Properties.Principal === "events.amazonaws.com",
  );
  expect(eventsPermissions).toHaveLength(4);
  for (const [ruleName, functionName] of [
    ["NativeTaskReceipts", "Failure"],
    ["NativeExecutionReceipts", "Failure"],
    ["ReplaySchedule", "Replay"],
    ["ExpirySchedule", "Expiry"],
  ]) {
    const [ruleId, rule] = Object.entries(resources).find(
      ([id, r]) => id.startsWith(ruleName) && r.Type === "AWS::Events::Rule",
    )!;
    const permissions = eventsPermissions.filter(
      (r: any) =>
        JSON.stringify(r.Properties.SourceArn) ===
        JSON.stringify({ "Fn::GetAtt": [ruleId, "Arn"] }),
    ) as any[];
    expect(permissions).toHaveLength(1);
    expect(permissions[0].Properties.Action).toBe("lambda:InvokeFunction");
    expect(permissions[0].DependsOn).toContain(`${functionName}Active`);
    expect(permissions[0].Properties.FunctionName).toEqual(
      rule.Properties.Targets[0].Arn,
    );
    expect(permissions[0].Properties.FunctionName).toEqual({
      "Fn::Join": ["", [{ "Fn::GetAtt": [functionName, "Arn"] }, ":active"]],
    });
  }
});

test("controller code rollout is versioned and credential-copy access stays separated", () => {
  const t = template(),
    r = t.Resources;
  const workerRole = r.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
    httpRole = r.ControlHTTP.Properties.Role["Fn::GetAtt"][0];
  const worker = policiesFor(r, workerRole),
    http = policiesFor(r, httpRole);
  for (const action of [
    "lambda:PublishVersion",
    "lambda:UpdateFunctionCode",
    "lambda:UpdateAlias",
    "lambda:InvokeFunction",
  ])
    expect(worker.some((s) => actions(s).includes(action))).toBe(true);
  expect(worker.flatMap(actions)).not.toContain(
    "lambda:UpdateFunctionConfiguration",
  );
  for (const statements of [worker, http]) {
    expect(statements.flatMap(actions)).not.toContain(
      "ssm:GetParameterHistory",
    );
    expect(
      statements.some(
        (s) =>
          s.Effect === "Deny" &&
          actions(s).includes("s3:GetObject") &&
          JSON.stringify(s.Resource).includes("configuration.json"),
      ),
    ).toBe(true);
  }
  const getParameters = worker.filter((s) =>
    actions(s).includes("ssm:GetParameter"),
  );
  expect(JSON.stringify(getParameters)).not.toContain("github-app/");
  expect(
    worker.some(
      (s) =>
        actions(s).includes("iam:PassRole") &&
        JSON.stringify(s.Condition).includes("cloudformation.amazonaws.com"),
    ),
  ).toBe(true);
  const role = Object.keys(r).find(
    (id) => id.startsWith("DeploymentRole") && r[id].Type === "AWS::IAM::Role",
  )!;
  const deployment = policiesFor(r, role);
  expect(
    deployment.some(
      (s) =>
        actions(s).some((a) => ["s3:GetObject", "s3:GetObject*"].includes(a)) &&
        JSON.stringify(s.Resource).includes("templates/*"),
    ),
  ).toBe(true);
  expect(deployment.flatMap(actions)).not.toContain("AdministratorAccess");
});

test("HTTP held-fix proof has only exact controller and outputs reads", () => {
  const r = template().Resources;
  const role = r.ControlHTTP.Properties.Role["Fn::GetAtt"][0];
  const statements = policiesFor(r, role);
  const reads = statements.filter((s) =>
    actions(s).some((a) =>
      ["lambda:GetAlias", "lambda:GetFunction"].includes(a),
    ),
  );
  expect(reads).toHaveLength(1);
  expect(reads[0].Action).toEqual(["lambda:GetAlias", "lambda:GetFunction"]);
  expect(reads[0].Resource).toHaveLength(12);
  expect(reads[0].Resource).toEqual(
    expect.arrayContaining(
      [
        "ControlHTTP",
        "PhaseWorker",
        "Failure",
        "Expiry",
        "Replay",
        "ConfigurationCopy",
      ].flatMap((id) => [
        { "Fn::GetAtt": [id, "Arn"] },
        { "Fn::Join": ["", [{ "Fn::GetAtt": [id, "Arn"] }, ":*"]] },
      ]),
    ),
  );
  const outputs = statements.filter(
    (s) =>
      actions(s).includes("ssm:GetParameter") &&
      JSON.stringify(s.Resource).includes("lifecycle/outputs"),
  );
  expect(outputs).toHaveLength(1);
  expect(JSON.stringify(outputs[0].Resource)).toContain(
    "parameter/multi-agent-reviewer/lifecycle/outputs",
  );
  expect(JSON.stringify(outputs[0].Resource)).not.toContain("*");
  for (const action of [
    "lambda:UpdateFunctionCode",
    "lambda:UpdateAlias",
    "lambda:PublishVersion",
    "lambda:InvokeFunction",
    "cloudformation:CreateChangeSet",
    "cloudformation:ExecuteChangeSet",
    "cloudformation:UpdateStack",
    "backup:DescribeBackupJob",
    "codebuild:StartBuild",
    "codebuild:BatchGetBuilds",
    "ecs:RunTask",
    "ecs:DescribeTasks",
    "rds:DescribeDBClusterSnapshots",
  ])
    expect(statements.flatMap(actions)).not.toContain(action);
  const builder = Object.keys(r).find(
    (id) => id.startsWith("ApplyBuildRole") && r[id].Type === "AWS::IAM::Role",
  )!;
  expect(policiesFor(r, builder).flatMap(actions)).not.toContain(
    "lambda:GetFunction",
  );
  expect(policiesFor(r, builder).flatMap(actions)).not.toContain(
    "lambda:GetAlias",
  );
});

test("native terminal receipts use private EventBridge targets and helper cannot mutate control", () => {
  const resources = template().Resources;
  const rules = Object.values(resources).filter(
    (r: any) =>
      r.Type === "AWS::Events::Rule" &&
      (r.Properties.EventPattern?.source ?? []).some((v: string) =>
        ["aws.ecs", "aws.states"].includes(v),
      ),
  ) as any[];
  expect(rules).toHaveLength(2);
  for (const rule of rules) {
    expect(JSON.stringify(rule.Properties.Targets)).toContain("Failure");
    expect(JSON.stringify(rule.Properties.Targets)).toContain(":active");
  }
  const role = Object.keys(resources).find(
    (id) =>
      id.startsWith("ApplyBuildRole") &&
      resources[id].Type === "AWS::IAM::Role",
  )!;
  const writes = policiesFor(resources, role).filter((s: any) =>
    actions(s).some((a: string) =>
      [
        "dynamodb:PutItem",
        "dynamodb:UpdateItem",
        "dynamodb:DeleteItem",
      ].includes(a),
    ),
  );
  expect(writes).toHaveLength(1);
  expect(writes[0].Condition).toEqual({
    "ForAllValues:StringEquals": {
      "dynamodb:LeadingKeys": ["lifecycle-inventory"],
    },
  });
  const workflow = Object.values(resources).find(
    (r: any) => r.Type === "AWS::StepFunctions::StateMachine",
  ) as any;
  expect(workflow.Properties.Definition.States.Wait.Seconds).toBe(60);
  // At most 1,440 polls/day, well below SFN's 25,000-event history ceiling.
  expect(workflow.Properties.Definition.TimeoutSeconds).toBe(86400);
});

// Evaluate the shipped templates, rather than inventing a machine namespace.
// These physical names use the CFN logical-ID naming contract already used by
// the app's completion broker and do not set/replace StateMachineName.
function literal(v: any): any {
  if (Array.isArray(v)) return v.map(literal);
  if (v && typeof v === "object") {
    if (v.Ref)
      return (
        (
          {
            "AWS::Partition": "aws",
            "AWS::Region": "us-east-1",
            "AWS::AccountId": "111122223333",
          } as any
        )[v.Ref] ?? `${v.Ref}-native`
      );
    if (v["Fn::GetAtt"]) return `reference:${v["Fn::GetAtt"].join(":")}`;
    if (v["Fn::Join"]) return literal(v["Fn::Join"][1]).join(v["Fn::Join"][0]);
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
const permits = (
  statements: any[],
  action: string,
  resource: string,
  context: Record<string, string> = {},
) => {
  const matching = (s: any) =>
    actions(s).some((a: string) => matches(a, action)) &&
    [s.Resource].flat().some((p) => matches(literal(p), resource)) &&
    Object.entries(s.Condition ?? {}).every(([operator, conditions]) =>
      Object.entries(conditions as Record<string, unknown>).every(
        ([key, expected]) => {
          const value = context[key.replace(/^(?:aws|ec2):ResourceTag\//, "")];
          if (operator === "Null")
            return (value === undefined) === (expected === "true");
          if (value === undefined) return false;
          const allowed = [expected].flat().map(literal);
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
};

test("HTTP held-fix proof reads accepted plans and original inventory without operation writes or recovery-copy access", () => {
  const resources = template().Resources;
  const statements = policiesFor(
    resources,
    resources.ControlHTTP.Properties.Role["Fn::GetAtt"][0],
  );
  const env = resources.ControlHTTP.Properties.Environment.Variables;
  const bucket = literal({
    "Fn::GetAtt": [env.MAR_LIFECYCLE_CACHE.Ref, "Arn"],
  });
  const operation = "a".repeat(64);
  const object = (key: string) => `${bucket}/${key}`;
  // Real Cache.Read inputs: accepted initial/resume plans and sourceKey's
  // canonical original inventory. Metadata is returned by the same GetObject.
  const needed = [
    `operations/${operation}/plan-1-inspected.json`,
    `operations/${operation}/plan-12-inspected.json`,
    `operations/${operation}/resume-plan-3-inspected.json`,
    `operations/${operation}/resume-plan-42-inspected.json`,
    `operations/${operation}/source.json`,
    `operations/${"b".repeat(64)}/source.json`,
  ];
  for (const key of needed)
    expect({
      key,
      allowed: permits(statements, "s3:GetObject", object(key)),
    }).toEqual({ key, allowed: true });
  const unrelated = [
    `operations/${operation}/plan-1-prepared.json`,
    `operations/${operation}/resume-plan-3-prepared.json`,
    `operations/${operation}/source-replacement.json`,
    `operations/${operation}/configuration.json`,
    `operations/${operation}/backups/backup.json`,
    `operations/${operation}/backups/backup/configuration.json`,
    `operations/${operation}/backups/backup/inventory/0.json`,
    `operations/${operation}/build/prepare-trusted/1/1.json`,
    `operations/${operation}/sql/baseline/1.json`,
    `operations/${operation}/templates/plan-1-app.json`,
    `operations/${operation}/verification-1.json`,
    "unrelated/source.json",
  ];
  for (const key of unrelated)
    expect({
      key,
      allowed: permits(statements, "s3:GetObject", object(key)),
    }).toEqual({ key, allowed: false });
  for (const key of [...needed, ...unrelated])
    for (const action of [
      "s3:PutObject",
      "s3:DeleteObject",
      "s3:DeleteObjectVersion",
      "s3:PutObjectAcl",
      "s3:PutObjectTagging",
      "s3:PutObjectRetention",
      "s3:PutObjectLegalHold",
    ])
      expect({
        key,
        action,
        allowed: permits(statements, action, object(key)),
      }).toEqual({ key, action, allowed: false });
  expect(
    statements.some(
      (s) =>
        s.Effect === "Deny" &&
        actions(s).includes("s3:GetObject") &&
        [s.Resource]
          .flat()
          .some((resource) =>
            matches(
              literal(resource),
              object(`operations/${operation}/configuration.json`),
            ),
          ),
    ),
  ).toBe(true);
});

test("build helpers can write their outputs but cannot overwrite other lifecycle producers", () => {
  const resources = template().Resources;
  const project = Object.values(resources).find(
    (r: any) => r.Type === "AWS::CodeBuild::Project",
  ) as any;
  const statements = policiesFor(
    resources,
    project.Properties.ServiceRole["Fn::GetAtt"][0],
  );
  const env = resources.PhaseWorker.Properties.Environment.Variables;
  const bucket = literal({
    "Fn::GetAtt": [env.MAR_LIFECYCLE_CACHE.Ref, "Arn"],
  });
  const object = (key: string) => `${bucket}/${key}`;
  // Paths produced by RunBuild, runPrepare and inventoryBatch.
  const outputs = [
    "operations/op/build/image-management/1.json",
    "operations/op/build/prepare-management/1/1.json",
    "operations/op/build/prepare-management/1/1/failure.json",
    "operations/op/build/prepare-management/1/1/resumed.json",
    "operations/op/build/verify-storage-/1.json",
    "operations/op/build/verify-storage-1/1.json",
    "operations/op/build/inventory-0/1.json",
    "operations/op/backups/backup/durable-dynamodb.json",
    "operations/op/backups/backup/inventory/0.json",
  ];
  const conditionalPut = { "s3:if-none-match": "*" };
  for (const key of outputs) {
    expect({
      key,
      allowed: permits(statements, "s3:PutObject", object(key), conditionalPut),
    }).toEqual({ key, allowed: true });
    expect({
      key,
      allowedWithoutHeader: permits(statements, "s3:PutObject", object(key)),
    }).toEqual({ key, allowedWithoutHeader: false });
  }
  const protectedObjects = [
    "operations/op/sql/baseline/1.json",
    "operations/op/source.json",
    "operations/op/plan-1-prepared.json",
    "operations/op/resume-plan-1-inspected.json",
    "operations/op/templates/resume-1-app.json",
    "operations/op/configuration.json",
    "operations/op/backups/backup.json",
    "operations/op/backups/backup/configuration.json",
    "operations/op/verification-1.json",
    "releases/release/worker",
  ];
  expect(
    protectedObjects.map((key) => ({
      key,
      allowed: permits(statements, "s3:PutObject", object(key), conditionalPut),
      allowedWithoutHeader: permits(statements, "s3:PutObject", object(key)),
    })),
  ).toEqual(
    protectedObjects.map((key) => ({
      key,
      allowed: false,
      allowedWithoutHeader: false,
    })),
  );
  for (const key of [...outputs, ...protectedObjects])
    for (const action of [
      "s3:DeleteObject",
      "s3:DeleteObjectVersion",
      "s3:PutObjectTagging",
      "s3:PutObjectVersionTagging",
      "s3:PutObjectRetention",
      "s3:PutObjectLegalHold",
      "s3:PutObjectAcl",
      "s3:AbortMultipartUpload",
    ])
      expect({
        key,
        action,
        allowed: permits(statements, action, object(key), conditionalPut),
      }).toEqual({ key, action, allowed: false });
  for (const key of [
    ...outputs,
    "operations/op/source.json",
    "releases/release/worker",
  ])
    for (const action of ["s3:GetObject", "s3:GetObjectVersion"])
      expect(permits(statements, action, object(key))).toBe(true);
  for (const key of [
    "operations/op/configuration.json",
    "operations/op/backups/backup/configuration.json",
  ])
    for (const action of ["s3:GetObject", "s3:GetObjectVersion"])
      expect(permits(statements, action, object(key))).toBe(false);
  expect(permits(statements, "s3:ListBucket", bucket)).toBe(true);
  for (const action of ["kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey"])
    expect(permits(statements, action, literal(env.MAR_LIFECYCLE_KEY))).toBe(
      true,
    );
  const stack =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/native";
  for (const action of [
    "cloudformation:DescribeStacks",
    "cloudformation:ListStackResources",
  ])
    expect(permits(statements, action, stack)).toBe(true);
  expect(permits(statements, "cloudformation:UpdateStack", stack)).toBe(false);
});

test("phase worker verifies recovery points using its configured backup role and vault recovery key", () => {
  const resources = template().Resources;
  const worker = resources.PhaseWorker.Properties;
  const env = worker.Environment.Variables;
  const resourceID = (prefix: string, type: string) =>
    Object.keys(resources).find(
      (id) => id.startsWith(prefix) && resources[id].Type === type,
    )!;
  const backupRole = resourceID("BackupServiceRole", "AWS::IAM::Role");
  const key = resourceID("RecoveryKey", "AWS::KMS::Key");
  const vault = resourceID("PreUpdateVault", "AWS::Backup::BackupVault");
  expect(backupRole).toBeDefined();
  expect(key).toBeDefined();
  expect(vault).toBeDefined();
  expect(env.MAR_BACKUP_ROLE).toEqual({
    "Fn::GetAtt": [backupRole, "Arn"],
  });
  expect(env.MAR_LIFECYCLE_KEY).toEqual({ "Fn::GetAtt": [key, "Arn"] });
  expect(env.MAR_LIFECYCLE_VAULT).toEqual({
    "Fn::GetAtt": [vault, "BackupVaultName"],
  });
  expect(resources[vault].Properties.EncryptionKeyArn).toEqual(
    env.MAR_LIFECYCLE_KEY,
  );
  const statements = policiesFor(resources, worker.Role["Fn::GetAtt"][0]);
  expect(
    permits(
      statements,
      "backup:DescribeRecoveryPoint",
      "arn:aws:backup:us-east-1:111122223333:recovery-point:copy",
      { "aws:RequestedRegion": "us-east-1" },
    ),
  ).toBe(true);
});

test("guarded deployment covers the notification role and application IAM namespace", () => {
  const { assets, application } = release();
  const deployment = deploymentStatements();
  const notifications = Object.values(assets.Resources).find(
    (r: any) => r.Type === "Custom::S3BucketNotifications",
  ) as any;
  expect(notifications).toBeDefined();
  const handlerID = notifications.Properties.ServiceToken["Fn::GetAtt"][0];
  const handler = assets.Resources[handlerID];
  const notificationRole = handler.Properties.Role["Fn::GetAtt"][0];
  // Additional asset role/function classes need an explicit permission review.
  expect(
    Object.keys(assets.Resources).filter(
      (id) => assets.Resources[id].Type === "AWS::IAM::Role",
    ),
  ).toEqual([notificationRole]);
  expect(
    Object.keys(assets.Resources).filter(
      (id) => assets.Resources[id].Type === "AWS::Lambda::Function",
    ),
  ).toEqual([handlerID]);
  for (const role of Object.values(application.Resources) as any[])
    if (
      role.Type === "AWS::IAM::Role" &&
      role.Properties.RoleName !== undefined
    )
      expect(literal(role.Properties.RoleName)).toMatch(/^MultiAgentReviewer-/);
  expect(notificationRole).toBe(
    "BucketNotificationsHandler050a0587b7544547bf325f094a3db834RoleB6FB88EC",
  );
  expect(assets.Resources[notificationRole].Type).toBe("AWS::IAM::Role");
  expect(
    assets.Resources[notificationRole].Properties.RoleName,
  ).toBeUndefined();
  // Observed installed physical name: do not reimplement CFN's truncation rules.
  const arn =
    "arn:aws:iam::111122223333:role/MarAssets-BucketNotificationsHandler050a0587b754454-E40w3wCFULFl";
  const applicationRole =
    application.Resources.AntigravityAuthTaskExecutionRole247B6FB9;
  expect(applicationRole.Type).toBe("AWS::IAM::Role");
  expect(applicationRole.Properties.RoleName).toBeUndefined();
  // Independent role lifecycle requirements, including native read/tag contracts.
  for (const action of [
    "iam:ListRoleTags",
    "iam:TagRole",
    "iam:GetRole",
    "iam:CreateRole",
    "iam:DeleteRole",
    "iam:UpdateAssumeRolePolicy",
    "iam:PutRolePolicy",
    "iam:DeleteRolePolicy",
    "iam:GetRolePolicy",
    "iam:ListRolePolicies",
    "iam:ListAttachedRolePolicies",
    "iam:AttachRolePolicy",
    "iam:DetachRolePolicy",
    "iam:UntagRole",
    "iam:PassRole",
  ]) {
    expect({ action, allowed: permits(deployment, action, arn) }).toEqual({
      action,
      allowed: true,
    });
    // Preserve the existing application namespace contract.
    expect(
      permits(
        deployment,
        action,
        "arn:aws:iam::111122223333:role/MultiAgentReviewer-AntigravityAuthTaskExecutionRole-yUTC8wyFwi11",
      ),
    ).toBe(true);
    for (const other of [
      arn.replace("111122223333", "444455556666"),
      "arn:aws:iam::111122223333:role/OtherApplication-generated",
      "arn:aws:iam::111122223333:role/MarAssets-OtherResource-generated",
      "arn:aws:iam::111122223333:role/MarAssetsUnrelated-generated",
      "arn:aws:iam::111122223333:role/MultiAgentReviewerLifecycle-generated",
    ])
      expect(permits(deployment, action, other)).toBe(false);
  }
});

// Independent AWS provider read/tag contracts, checked against real release
// resources and observed installed names. Read handlers receive identifiers, not
// necessarily the template's optional properties, so absent settings need reads:
// https://docs.aws.amazon.com/cloudformation-cli/latest/userguide/resource-type-test-contract.html
// AWS::Lambda::Function's Tags documentation also requires all three tag APIs.
test.each([
  {
    type: "AWS::S3::Bucket",
    logicalId: "Artifacts82DD59A1",
    arn: "arn:aws:s3:::marassets-artifacts82dd59a1-4ukiglzx4ptw",
    unrelated: "arn:aws:s3:::other-application-artifacts",
    actions: [
      "s3:GetAccelerateConfiguration",
      "s3:GetLifecycleConfiguration",
      "s3:GetBucketPublicAccessBlock",
      "s3:GetAnalyticsConfiguration",
      "s3:GetBucketCORS",
      "s3:GetEncryptionConfiguration",
      "s3:GetInventoryConfiguration",
      "s3:GetBucketLogging",
      "s3:GetMetricsConfiguration",
      "s3:GetBucketNotification",
      "s3:GetBucketVersioning",
      "s3:GetReplicationConfiguration",
      "s3:GetBucketWebsite",
      "s3:GetBucketObjectLockConfiguration",
      "s3:GetBucketTagging",
      "s3:ListTagsForResource",
      "s3:GetBucketAbac",
      "s3:GetBucketOwnershipControls",
      "s3:GetIntelligentTieringConfiguration",
      "s3:GetBucketMetadataTableConfiguration",
      "s3:GetBucketDefaultStorageClass",
      "s3:ListBucket",
      "s3:PutBucketTagging",
    ],
    forbidden: [
      "s3:PutLifecycleConfiguration",
      "s3:DeleteBucket",
      "s3:DeleteBucketLifecycle",
    ],
  },
  {
    type: "AWS::ECR::Repository",
    logicalId: "Images2D38C313",
    arn: "arn:aws:ecr:us-east-1:111122223333:repository/marassets-images2d38c313-hhbc6nnijfp4",
    unrelated:
      "arn:aws:ecr:us-east-1:111122223333:repository/other-application-images",
    actions: [
      "ecr:DescribeRepositories",
      "ecr:GetLifecyclePolicy",
      "ecr:GetRepositoryPolicy",
      "ecr:ListTagsForResource",
      "ecr:TagResource",
      "ecr:UntagResource",
    ],
    forbidden: [
      "ecr:PutLifecyclePolicy",
      "ecr:DeleteLifecyclePolicy",
      "ecr:DeleteRepository",
      "ecr:BatchDeleteImage",
    ],
  },
  {
    type: "AWS::Lambda::Function",
    logicalId:
      "BucketNotificationsHandler050a0587b7544547bf325f094a3db8347ECC3691",
    arn: "arn:aws:lambda:us-east-1:111122223333:function:MarAssets-BucketNotificationsHandler050a0587b75445-eZpMKbH9TdKk",
    unrelated:
      "arn:aws:lambda:us-east-1:111122223333:function:MarAssets-Unrelated",
    actions: [
      "lambda:GetFunction",
      "lambda:GetFunctionCodeSigningConfig",
      "lambda:GetFunctionRecursionConfig",
      "lambda:GetRuntimeManagementConfig",
      "lambda:GetFunctionScalingConfig",
      "lambda:ListTags",
      "lambda:TagResource",
      "lambda:UntagResource",
    ],
    forbidden: [
      "lambda:UpdateFunctionCode",
      "lambda:UpdateFunctionConfiguration",
      "lambda:DeleteFunction",
    ],
  },
])(
  "$type assets tag updates have provider reads without unrelated access",
  ({ type, logicalId, arn, unrelated, actions: required, forbidden }) => {
    const { assets } = release();
    expect(assets.Resources[logicalId].Type).toBe(type);
    const deployment = deploymentStatements();
    for (const action of required) {
      expect({
        type,
        action,
        allowed: permits(deployment, action, arn),
      }).toEqual({ type, action, allowed: true });
      expect(permits(deployment, action, unrelated)).toBe(false);
      if (type !== "AWS::S3::Bucket") {
        expect(
          permits(
            deployment,
            action,
            arn.replace("111122223333", "444455556666"),
          ),
        ).toBe(false);
        expect(
          permits(deployment, action, arn.replace("us-east-1", "us-west-2")),
        ).toBe(false);
      }
    }
    for (const action of forbidden)
      expect(permits(deployment, action, arn)).toBe(false);
    if (type === "AWS::S3::Bucket") {
      for (const action of [
        "s3:GetObject",
        "s3:GetObjectVersion",
        "s3:PutObject",
        "s3:DeleteObject",
      ])
        expect(
          permits(deployment, action, `${arn}/history/retained.json`),
        ).toBe(false);
    }
  },
);

// Current changed application resources and independent provider contracts.
// Physical IDs are observed examples; account/region match literal()'s fixture.
test.each([
  {
    type: "AWS::EC2::SecurityGroup",
    logicalId: "AuroraSgFE0A4948",
    arn: "arn:aws:ec2:us-east-1:111122223333:security-group/sg-0765673bb16c1325c",
    required: ["ec2:CreateTags", "ec2:DeleteTags"],
    restricted: ["ec2:DeleteTags"],
    forbidden: ["ec2:DeleteVpc"],
  },
  {
    type: "AWS::EFS::AccessPoint",
    logicalId: "AuthFsAntigravity032DDFA0",
    arn: "arn:aws:elasticfilesystem:us-east-1:111122223333:access-point/fsap-09e0d6504a9d3037f",
    required: [
      "elasticfilesystem:DescribeAccessPoints",
      "elasticfilesystem:ListTagsForResource",
      "elasticfilesystem:TagResource",
      "elasticfilesystem:UntagResource",
    ],
    restricted: [
      "elasticfilesystem:TagResource",
      "elasticfilesystem:UntagResource",
    ],
    forbidden: [
      "elasticfilesystem:CreateAccessPoint",
      "elasticfilesystem:DeleteAccessPoint",
      "elasticfilesystem:ClientMount",
      "elasticfilesystem:ClientWrite",
      "elasticfilesystem:ClientRootAccess",
      "elasticfilesystem:DeleteTags",
    ],
  },
  {
    type: "AWS::EFS::FileSystem",
    logicalId: "AuthFs34580688",
    arn: "arn:aws:elasticfilesystem:us-east-1:111122223333:file-system/fs-0ce7a461e75d76e22",
    required: [
      "elasticfilesystem:DescribeBackupPolicy",
      "elasticfilesystem:DescribeFileSystemPolicy",
      "elasticfilesystem:DescribeFileSystems",
      "elasticfilesystem:DescribeLifecycleConfiguration",
      "elasticfilesystem:DescribeReplicationConfigurations",
      "elasticfilesystem:TagResource",
      "elasticfilesystem:ListTagsForResource",
      "elasticfilesystem:UntagResource",
      "elasticfilesystem:DeleteTags",
    ],
    restricted: ["elasticfilesystem:DeleteTags"],
    forbidden: [
      "elasticfilesystem:DeleteFileSystem",
      "elasticfilesystem:ClientMount",
      "elasticfilesystem:ClientWrite",
      "elasticfilesystem:ClientRootAccess",
    ],
  },
])(
  "$type application metadata satisfies current read/tag contracts",
  ({ type, logicalId, arn, required, restricted, forbidden }) => {
    const { application } = release();
    expect(application.Resources[logicalId].Type).toBe(type);
    const deployment = deploymentStatements();
    const stack =
      "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/native-stack-id";
    const owned = { "aws:cloudformation:stack-id": stack };
    for (const action of required) {
      expect({
        type,
        action,
        allowed: permits(deployment, action, arn, owned),
      }).toEqual({ type, action, allowed: true });
      expect(
        permits(
          deployment,
          action,
          arn.replace("111122223333", "444455556666"),
          owned,
        ),
      ).toBe(false);
      expect(
        permits(
          deployment,
          action,
          arn.replace("us-east-1", "us-west-2"),
          owned,
        ),
      ).toBe(false);
      expect(permits(deployment, action, "*")).toBe(false);
    }
    for (const action of restricted) {
      expect(permits(deployment, action, arn)).toBe(false);
      for (const foreignStack of [
        stack.replace("MultiAgentReviewer/", "OtherApplication/"),
        stack.replace("MultiAgentReviewer/", "MultiAgentReviewerUnrelated/"),
        stack.replace("111122223333", "444455556666"),
        stack.replace("us-east-1", "us-west-2"),
      ])
        expect(
          permits(deployment, action, arn, {
            "aws:cloudformation:stack-id": foreignStack,
          }),
        ).toBe(false);
    }
    if (type === "AWS::EFS::FileSystem")
      for (const action of [
        "elasticfilesystem:TagResource",
        "elasticfilesystem:UntagResource",
      ])
        expect(permits(deployment, action, arn)).toBe(true); // Pre-existing grants stay unchanged.
    for (const action of forbidden)
      expect(permits(deployment, action, arn, owned)).toBe(false);
    if (type === "AWS::EC2::SecurityGroup") {
      expect(
        permits(
          deployment,
          "ec2:DeleteTags",
          "arn:aws:ec2:us-east-1:111122223333:vpc/vpc-06387dafad063def3",
          owned,
        ),
      ).toBe(true);
      expect(
        permits(
          deployment,
          "ec2:DeleteTags",
          "arn:aws:ec2:us-east-1:111122223333:vpc/vpc-06387dafad063def3",
        ),
      ).toBe(false);
      expect(
        permits(
          deployment,
          "ec2:DeleteTags",
          "arn:aws:ec2:us-east-1:111122223333:vpc/vpc-06387dafad063def3",
          {
            "aws:cloudformation:stack-id": stack.replace(
              "MultiAgentReviewer/",
              "OtherApplication/",
            ),
          },
        ),
      ).toBe(false);
      expect(
        permits(
          deployment,
          "ec2:DeleteTags",
          "arn:aws:ec2:us-east-1:111122223333:subnet/subnet-0123456789abcdef0",
        ),
      ).toBe(false);
    }
  },
);

test("guarded deployment permits global deregistration and preserves scoped permanent deletion", () => {
  const deployment = deploymentStatements();
  expect(permits(deployment, "ecs:DeregisterTaskDefinition", "*")).toBe(true);
  expect(permits(deployment, "ecs:DeleteTaskDefinitions", "*")).toBe(false);
  const task =
    "arn:aws:ecs:us-east-1:111122223333:task-definition/multi-agent-reviewer-worker:1";
  expect(permits(deployment, "ecs:DeleteTaskDefinitions", task)).toBe(true);
  expect(
    permits(
      deployment,
      "ecs:DeleteTaskDefinitions",
      task.replace("multi-agent-reviewer-", "other-application-"),
    ),
  ).toBe(false);
});

test("unscopable deployment reads use explicit read-only exceptions", () => {
  const { application } = release();
  expect(application.Resources.AntigravityAuthTask91139B77.Type).toBe(
    "AWS::ECS::TaskDefinition",
  );
  expect(application.Resources.AntigravityAuthTaskLogs96B88B0A.Type).toBe(
    "AWS::Logs::LogGroup",
  );
  const deployment = deploymentStatements();
  // Current AWS SAR has no resource types for these three API actions.
  // DescribeSecurityGroups was already a global read; do not broaden it again.
  for (const action of [
    "logs:DescribeIndexPolicies",
    "logs:DescribeResourcePolicies",
    "ecs:DescribeTaskDefinition",
    "ec2:DescribeSecurityGroups",
  ])
    expect({ action, allowed: permits(deployment, action, "*") }).toEqual({
      action,
      allowed: true,
    });
  for (const action of [
    "ec2:DeleteTags",
    "iam:ListRoleTags",
    "elasticfilesystem:TagResource",
    "elasticfilesystem:DeleteTags",
    "elasticfilesystem:DeleteFileSystem",
    "kms:DescribeKey",
    "kms:Decrypt",
  ])
    expect(permits(deployment, action, "*")).toBe(false);
});

test("every actual application machine is covered by native observers, receipt events and guarded deployment", () => {
  const { application, lifecycle } = release();
  const resources = lifecycle.Resources;
  const deploymentRole = Object.keys(resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      resources[id].Type === "AWS::IAM::Role",
  )!;
  const deployment = policiesFor(resources, deploymentRole);
  const rule = Object.entries(resources).find(
    ([id, r]: any) =>
      id.startsWith("NativeExecutionReceipts") &&
      r.Type === "AWS::Events::Rule",
  )![1] as any;
  const prefixes = rule.Properties.EventPattern.detail.stateMachineArn
    .filter((p: any) => p.prefix)
    .map((p: any) => literal(p.prefix));
  const machines = Object.entries(application.Resources).filter(
    ([, r]: any) => r.Type === "AWS::StepFunctions::StateMachine",
  );
  expect(machines.length).toBeGreaterThanOrEqual(8);
  for (const [id, r] of machines as [string, any][]) {
    expect(r.Properties.StateMachineName).toBeUndefined();
    const name = `${id}-native`,
      machine = `arn:aws:states:us-east-1:111122223333:stateMachine:${name}`,
      execution = `arn:aws:states:us-east-1:111122223333:execution:${name}:run`;
    for (const fn of [
      "ControlHTTP",
      "PhaseWorker",
      "Failure",
      "Replay",
      "Expiry",
    ]) {
      const role = resources[fn].Properties.Role["Fn::GetAtt"][0];
      for (const action of [
        "states:DescribeExecution",
        "states:GetExecutionHistory",
      ])
        expect(permits(policiesFor(resources, role), action, execution)).toBe(
          true,
        );
    }
    expect(prefixes.some((prefix: string) => machine.startsWith(prefix))).toBe(
      true,
    );
    expect(permits(deployment, "states:UpdateStateMachine", machine)).toBe(
      true,
    );
    const worker = policiesFor(
      resources,
      resources.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
    );
    expect(permits(worker, "states:StartExecution", machine)).toBe(
      id.startsWith("FixtureMachine"),
    );
  }
  expect(
    permits(
      deployment,
      "states:UpdateStateMachine",
      "arn:aws:states:us-east-1:111122223333:stateMachine:OtherApp-native",
    ),
  ).toBe(false);
  for (const [id, r] of Object.entries(application.Resources) as [
    string,
    any,
  ][]) {
    if (r.Type === "AWS::SecretsManager::Secret") {
      const arn = `arn:aws:secretsmanager:us-east-1:111122223333:secret:${id}-native-abcdef`;
      const tags = {
        "aws:cloudformation:logical-id": id,
        "aws:cloudformation:stack-id":
          "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/native-stack-id",
      };
      // A real generated Aurora name uses only this prefix of its 71-character
      // logical ID. Permission must not depend on an untruncated physical name.
      const physicalArns = [arn];
      if (id.startsWith("MultiAgentReviewerHistorySecret"))
        physicalArns.unshift(
          "arn:aws:secretsmanager:us-east-1:111122223333:secret:MultiAgentReviewerHistorySe-abc123DEF456-abcdef",
        );
      for (const action of [
        "secretsmanager:GetResourcePolicy",
        "secretsmanager:PutResourcePolicy",
        "secretsmanager:DeleteResourcePolicy",
      ])
        for (const physicalArn of physicalArns) {
          expect(permits(deployment, action, physicalArn, tags)).toBe(true);
          expect(permits(deployment, action, physicalArn)).toBe(false);
          expect(
            permits(deployment, action, physicalArn, {
              ...tags,
              "aws:cloudformation:logical-id": "UnrelatedSecret",
            }),
          ).toBe(false);
          expect(
            permits(deployment, action, physicalArn, {
              ...tags,
              "aws:cloudformation:stack-id":
                "arn:aws:cloudformation:us-east-1:111122223333:stack/OtherApp/native-stack-id",
            }),
          ).toBe(false);
        }
      expect(
        permits(deployment, "secretsmanager:GetSecretValue", arn, tags),
      ).toBe(false);
    }
  }
  const mapping = deployment.filter((s) =>
    actions(s).includes("lambda:CreateEventSourceMapping"),
  );
  expect(mapping).toHaveLength(1);
  expect(literal(mapping[0].Condition.ArnLike["lambda:FunctionArn"])).toBe(
    "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewer-*",
  );
});

test("both application replay callers authorize the synthesized Replay active alias in this installation only", () => {
  const { application, lifecycle } = release();
  const lr = lifecycle.Resources as Record<string, any>;
  const ar = application.Resources as Record<string, any>;
  const [replayID, replay] = Object.entries(lr).find(
    ([, r]) =>
      r.Type === "AWS::Lambda::Function" &&
      r.Properties.Environment.Variables.MAR_HANDLER_MODE ===
        "lifecycle-replay",
  )!;
  const alias = Object.values(lr).find(
    (r: any) =>
      r.Type === "AWS::Lambda::Alias" &&
      r.Properties.FunctionName.Ref === replayID &&
      r.Properties.Name === "active",
  ) as any;
  expect(alias).toBeDefined();
  // CloudFormation supplies this physical name when FunctionName is omitted.
  const functionName =
    replay.Properties.FunctionName ??
    `MultiAgentReviewerLifecycle-${replayID}-generated`;
  const account = "111122223333",
    region = "us-east-1";
  const resolveArn = (v: any): string => {
    if (typeof v === "string") return v;
    if (v.Ref)
      return (
        (
          {
            "AWS::Partition": "aws",
            "AWS::Region": region,
            "AWS::AccountId": account,
          } as Record<string, string>
        )[v.Ref] ?? v.Ref
      );
    if (v["Fn::Join"])
      return v["Fn::Join"][1].map(resolveArn).join(v["Fn::Join"][0]);
    throw Error(`Unsupported ARN expression: ${JSON.stringify(v)}`);
  };
  const arn = `arn:aws:lambda:${region}:${account}:function:${functionName}`;
  for (const mode of ["management", "webhook"]) {
    const caller = Object.entries(ar).find(
      ([id, r]) =>
        r.Type === "AWS::Lambda::Function" &&
        id.startsWith(mode === "management" ? "Management" : "Webhook"),
    )?.[1] as any;
    expect(caller).toBeDefined();
    const role = caller.Properties.Role["Fn::GetAtt"][0];
    const grants = policiesFor(ar, role).filter(
      (s: any) =>
        s.Effect === "Allow" && actions(s).includes("lambda:InvokeFunction"),
    );
    const allows = (candidate: string) =>
      grants.some((s: any) =>
        [s.Resource].flat().some((resource: any) => {
          const pattern = resolveArn(resource)
            .split("*")
            .map((part) => part.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
            .join(".*");
          return new RegExp(`^${pattern}$`).test(candidate);
        }),
      );
    expect(allows(arn)).toBe(true);
    expect(allows(`${arn}:${alias.Properties.Name}`)).toBe(true);
    for (const foreign of [
      arn.replace(account, "999999999999"),
      arn.replace(region, "eu-west-1"),
      arn.replace(functionName, "UnrelatedFunction"),
    ]) {
      expect(allows(foreign)).toBe(false);
      expect(allows(`${foreign}:active`)).toBe(false);
    }
  }
});

test("helper response-loss discovery authorizes ListTasks only for bound application clusters", () => {
  const { application, lifecycle } = release();
  const clusterId = Object.keys(application.Resources).find(
    (id) => application.Resources[id].Type === "AWS::ECS::Cluster",
  )!;
  // Derive the authorized destination from the actual application cluster,
  // independently of the policy under test and using CFN's generated name.
  const clusterARN = `arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-${clusterId}-fixture`;
  for (const [resources, mode] of [
    [lifecycle.Resources, "lifecycle-worker"],
    [application.Resources, "lifecycle-schema-provision"],
  ] as const) {
    const fn = Object.values(resources).find(
      (r: any) =>
        r.Type === "AWS::Lambda::Function" &&
        r.Properties.Environment?.Variables?.MAR_HANDLER_MODE === mode,
    ) as any;
    expect(fn).toBeDefined();
    const statements = policiesFor(
      resources,
      fn.Properties.Role["Fn::GetAtt"][0],
    );
    const list = statements.filter((s: any) =>
      actions(s).includes("ecs:ListTasks"),
    );
    expect(list).toHaveLength(1);
    expect(list[0].Resource).toBe("*");
    const own =
      mode === "lifecycle-worker"
        ? clusterARN
        : literal({ "Fn::GetAtt": [clusterId, "Arn"] });
    expect(permits(list, "ecs:ListTasks", "*", { "ecs:cluster": own })).toBe(
      true,
    );
    expect(
      permits(list, "ecs:ListTasks", "*", {
        "ecs:cluster": "arn:aws:ecs:us-east-1:999999999999:cluster/foreign",
      }),
    ).toBe(false);
    expect(permits(list, "ecs:ListTasks", "*")).toBe(false);
  }
});

test("workflow routes from original execution context with exact two-function IAM", () => {
  const r = template().Resources;
  const workflow = Object.values(r).find(
    (v: any) => v.Type === "AWS::StepFunctions::StateMachine",
  ) as any;
  const d = workflow.Properties.Definition,
    s = d.States;
  expect(d.StartAt).toBe("Route");
  expect(s.Route).toEqual({
    Type: "Choice",
    Choices: [
      {
        And: [
          { Variable: "$$.Execution.Input.worker", IsPresent: false },
          { Variable: "$$.Execution.Input.failure", IsPresent: false },
        ],
        Next: "Tick",
      },
      {
        And: [
          { Variable: "$$.Execution.Input.worker", IsPresent: true },
          { Variable: "$$.Execution.Input.failure", IsPresent: true },
        ],
        Next: "PinnedTick",
      },
    ],
    Default: "InvalidRouting",
  });
  expect(s.InvalidRouting.Type).toBe("Fail");
  expect(s.Wait.Next).toBe("Route");
  for (const [tick, failure, pinned] of [
    ["Tick", "RecordFailure", false],
    ["PinnedTick", "PinnedRecordFailure", true],
  ] as const) {
    expect(s[tick].Catch).toEqual([
      { ErrorEquals: ["States.ALL"], ResultPath: "$.failure", Next: failure },
    ]);
    expect(s[tick].ResultPath).toBe("$");
    expect(s[tick].Next).toBe("Outcome");
    expect(s[tick].ResultSelector).toEqual({
      "operation.$": "$.Payload.operation",
      "done.$": "$.Payload.done",
      "failed.$": "$.Payload.failed",
    });
    for (const [state, fn, field] of [
      [tick, "PhaseWorker", "worker"],
      [failure, "Failure", "failure"],
    ]) {
      expect(s[state].Parameters.Payload).toEqual({
        "operation.$": "$.operation",
        "execution.$": "$$.Execution.Id",
      });
      if (pinned)
        expect(s[state].Parameters).toEqual({
          "FunctionName.$": `$$.Execution.Input.${field}`,
          Payload: s[state].Parameters.Payload,
        });
      else
        expect(s[state].Parameters.FunctionName).toEqual({
          "Fn::Join": ["", [{ "Fn::GetAtt": [fn, "Arn"] }, ":active"]],
        });
    }
  }
  const role = workflow.Properties.RoleArn["Fn::GetAtt"][0];
  const invokes = policiesFor(r, role).filter((s) =>
    actions(s).includes("lambda:InvokeFunction"),
  );
  expect(invokes).toHaveLength(1);
  expect([invokes[0].Resource].flat()).toHaveLength(2);
  expect([invokes[0].Resource].flat()).toEqual(
    expect.arrayContaining(
      ["Failure", "PhaseWorker"].map((fn) => ({
        "Fn::Join": ["", [{ "Fn::GetAtt": [fn, "Arn"] }, ":*"]],
      })),
    ),
  );
  expect(
    r.ControlHTTP.Properties.Environment.Variables
      .MAR_LIFECYCLE_EXECUTION_ROUTING,
  ).toBe("v1");
  for (const fn of ["Replay", "Expiry"]) {
    const role = r[fn].Properties.Role["Fn::GetAtt"][0];
    expect(policiesFor(r, role).flatMap(actions)).not.toContain(
      "lambda:GetFunction",
    );
    expect(
      r[fn].Properties.Environment.Variables.MAR_LIFECYCLE_EXECUTION_ROUTING,
    ).toBeUndefined();
  }
  // Every existing background target and its invoke permission remains active.
  for (const resource of Object.values(r) as any[]) {
    if (resource.Type === "AWS::Events::Rule")
      for (const target of resource.Properties.Targets ?? [])
        expect(JSON.stringify(target.Arn)).toContain(":active");
    if (
      resource.Type === "AWS::Lambda::Permission" &&
      resource.Properties.Principal === "events.amazonaws.com"
    )
      expect(JSON.stringify(resource.Properties.FunctionName)).toContain(
        ":active",
      );
  }
});

test("workflow drain can read protected stop proof without granting writes or unrelated listing", () => {
  const resources = template().Resources as Record<string, any>;
  const worker = Object.values(resources).find(
    (r) =>
      r.Type === "AWS::Lambda::Function" &&
      r.Properties.Environment.Variables.MAR_HANDLER_MODE ===
        "lifecycle-worker",
  )!;
  const statements = policiesFor(
    resources,
    worker.Properties.Role["Fn::GetAtt"][0],
  );
  const stopGrants = statements.filter(
    (s: any) =>
      s.Effect === "Allow" &&
      JSON.stringify(s.Resource).includes("ecs-stopped/"),
  );
  expect(stopGrants).toHaveLength(1);
  expect(actions(stopGrants[0])).toEqual(["s3:GetObject"]);
  expect([stopGrants[0].Resource].flat()).toEqual([
    "arn:aws:s3:::marassets-*/ecs-stopped/*.json",
  ]);
  const listing = statements.filter(
    (s: any) =>
      s.Effect === "Allow" &&
      actions(s).includes("s3:ListBucket") &&
      [s.Resource].flat().includes("arn:aws:s3:::marassets-*"),
  );
  expect(listing).toHaveLength(1);
  expect(listing[0].Condition).toEqual({
    StringLike: { "s3:prefix": "ecs-stopped/*.json" },
  });
});
