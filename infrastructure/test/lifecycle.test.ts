import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { releaseStacks } from "../lib/release";
import platformLogging from "../lib/platform-logging.json";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { resolve } from "node:path";

const synthRelease = (resumeCanaryRepository?: string) => {
  const app = new cdk.App({
    context: JSON.parse(readFileSync(resolve(__dirname, "../cdk.json"), "utf8"))
      .context,
  });
  if (resumeCanaryRepository)
    app.node.setContext("resumeCanaryRepository", resumeCanaryRepository);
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

function deploymentStatements(resources = template().Resources) {
  const role = Object.keys(resources).find(
    (id) =>
      id.startsWith("DeploymentRole") &&
      resources[id].Type === "AWS::IAM::Role",
  )!;
  return policiesFor(resources, role);
}

test("no release template contains null, which CloudFormation refuses", () => {
  const nulls = (value: any, path: string): string[] =>
    value === null
      ? [path]
      : typeof value === "object"
        ? Object.entries(value).flatMap(([key, child]) =>
            nulls(child, `${path}/${key}`),
          )
        : [];
  for (const [name, template] of Object.entries(release()))
    expect({ name, nulls: nulls(template, "") }).toEqual({ name, nulls: [] });
});

function projectBootstrap(application: any) {
  return JSON.parse(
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
}

test("release catalog defaults stay in CloudFormation and every deployed consumer uses its parameter", () => {
  const { application, lifecycle } = release();
  for (const t of [application, lifecycle])
    expect(t.Parameters.CatalogURL).toEqual({
      Type: "String",
      MinLength: 1,
      MaxLength: 160,
      Default: "https://multiagentreviewer.com/api/releases",
    });
  const controllers = Object.values(lifecycle.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Function",
  ) as any[];
  expect(controllers).toHaveLength(4);
  for (const controller of controllers)
    expect(controller.Properties.Environment.Variables.MAR_CATALOG_URL).toEqual(
      {
        Ref: "CatalogURL",
      },
    );
  const management = Object.entries(application.Resources).find(
    ([id, r]: any) =>
      id.startsWith("Management") && r.Type === "AWS::Lambda::Function",
  )![1] as any;
  expect(management.Properties.Environment.Variables.MAR_CATALOG_URL).toEqual({
    Ref: "CatalogURL",
  });
  // Exercise the same transformation used by release packaging, so bootstrap
  // accepts the override before completion starts using the management consumer.
  const bootstrap = projectBootstrap(application);
  expect(bootstrap.Parameters.CatalogURL).toEqual(
    application.Parameters.CatalogURL,
  );
});

test.each([false, true])(
  "every application and lifecycle consumer uses its stack's log level (canary: %s)",
  (canary) => {
    const { assets, application, lifecycle } = canary
      ? synthRelease("acme/canary")
      : release();
    expect(assets.Parameters.LogLevel).toBeUndefined();
    const level = { Ref: "LogLevel" };
    const bootstrap = projectBootstrap(application);
    for (const t of [application, lifecycle, bootstrap]) {
      expect(
        Object.keys(t.Parameters).filter((name) => /loglevel/i.test(name)),
      ).toEqual(["LogLevel"]);
      expect(t.Parameters.LogLevel).toMatchObject({
        Type: "String",
        Default: "INFO",
        AllowedValues: ["DEBUG", "INFO", "WARN", "ERROR"],
      });
      for (const [id, resource] of Object.entries<any>(t.Resources)) {
        const props = resource.Properties;
        if (resource.Type === "AWS::Lambda::Function") {
          expect({
            id,
            level: props.Environment.Variables.MAR_LOG_LEVEL,
          }).toEqual({ id, level });
          expect(props.LoggingConfig.ApplicationLogLevel).toBe("DEBUG");
        }
        if (resource.Type === "AWS::ECS::TaskDefinition") {
          for (const container of props.ContainerDefinitions)
            expect({
              id,
              levels: container.Environment?.filter(
                (v: any) => v.Name === "MAR_LOG_LEVEL",
              ),
            }).toEqual({
              id,
              levels: [{ Name: "MAR_LOG_LEVEL", Value: level }],
            });
        }
        if (resource.Type === "AWS::CodeBuild::Project")
          expect({
            id,
            levels: props.Environment.EnvironmentVariables?.filter(
              (v: any) => v.Name === "MAR_LOG_LEVEL",
            ),
          }).toEqual({ id, levels: [{ Name: "MAR_LOG_LEVEL", Value: level }] });

        if (resource.Type === "AWS::Lambda::Version" && t === lifecycle)
          expect(props.Description["Fn::Join"][1]).toContainEqual(level);
      }
    }
  },
);

test.each([false, true])(
  "bootstrap retains both endpoint log configurations (canary: %s)",
  (canary) => {
    const { application } = canary ? synthRelease("acme/canary") : release();
    const bootstrap = projectBootstrap(application);
    const template = Template.fromJSON(bootstrap);
    template.resourceCountIs("AWS::Lambda::Function", 2);
    template.resourceCountIs("AWS::Logs::LogGroup", 2);
    template.resourceCountIs("AWS::ECS::TaskDefinition", 0);
    template.resourceCountIs("AWS::StepFunctions::StateMachine", 0);

    const endpointFnIds = ["ManagementUrl", "WebhookUrl"].map((output) => {
      const urlId = application.Outputs[output].Value["Fn::GetAtt"][0];
      return application.Resources[urlId].Properties.TargetFunctionArn[
        "Fn::GetAtt"
      ][0];
    });
    const functions = template.findResources("AWS::Lambda::Function");
    expect(Object.keys(functions).sort()).toEqual(endpointFnIds.sort());
    for (const [id, resource] of Object.entries(functions)) {
      const fullConfig = application.Resources[id].Properties.LoggingConfig;
      expect(resource.Properties.PackageType).toBe("Zip");
      expect(resource.Properties.LoggingConfig).toEqual({
        LogFormat: "JSON",
        ApplicationLogLevel: "DEBUG",
        SystemLogLevel: "WARN",
        LogGroup: fullConfig.LogGroup,
      });
      expect(bootstrap.Resources[fullConfig.LogGroup.Ref]).toEqual(
        application.Resources[fullConfig.LogGroup.Ref],
      );
      expect(bootstrap.Resources[fullConfig.LogGroup.Ref].Type).toBe(
        "AWS::Logs::LogGroup",
      );
    }
  },
);

test("every update stack log group retains 30 days", () => {
  const groups = Template.fromJSON(release().lifecycle).findResources(
    "AWS::Logs::LogGroup",
  );
  expect(Object.keys(groups)).toHaveLength(5);
  for (const [id, group] of Object.entries(groups)) {
    expect({ id, retention: group.Properties?.RetentionInDays }).toEqual({
      id,
      retention: 30,
    });
  }
});

test("the update stack pins function and state machine logging", () => {
  const { assets, lifecycle } = release();
  const update = Template.fromJSON(lifecycle);
  update.resourceCountIs("AWS::ECS::TaskDefinition", 0);
  update.resourceCountIs("AWS::Logs::LogGroup", 5);

  const groups = Object.keys(update.findResources("AWS::Logs::LogGroup"));
  const functions = update.findResources("AWS::Lambda::Function");
  expect(Object.keys(functions).sort()).toEqual([
    "ControlHTTP",
    "Failure",
    "PhaseWorker",
    "Replay",
  ]);
  for (const [id, fn] of Object.entries(functions)) {
    const groupIds = groups.filter((group) =>
      new RegExp(`^${id}Logs[A-F0-9]{8}$`).test(group),
    );
    expect(groupIds).toHaveLength(1);
    // The controller is the management package that ControllerDigest names.
    expect(fn.Properties).toMatchObject({
      PackageType: "Zip",
      Runtime: "provided.al2023",
      Handler: "bootstrap",
      Architectures: ["x86_64"],
      Code: {
        S3Bucket: { Ref: "ArtifactsBucket" },
        S3ObjectStorageMode: "COPY",
      },
    });
    expect(
      literal(fn.Properties.Code.S3Key, {
        ControllerDigest: `sha256:${"a".repeat(64)}`,
      }),
    ).toBe(`lambda-code/${"a".repeat(64)}/management.zip`);
    expect(fn.Properties.LoggingConfig).toEqual({
      LogFormat: "JSON",
      ApplicationLogLevel: "DEBUG",
      SystemLogLevel: "WARN",
      LogGroup: { Ref: groupIds[0] },
    });
  }

  const machines = update.findResources("AWS::StepFunctions::StateMachine");
  expect(Object.keys(machines)).toEqual(["Workflow"]);
  for (const machine of Object.values(machines)) {
    expect(machine.Properties.LoggingConfiguration).toEqual({
      Level: "OFF",
      IncludeExecutionData: false,
    });
    const roleId = machine.Properties.RoleArn["Fn::GetAtt"][0];
    expect(
      JSON.stringify([
        lifecycle.Resources[roleId],
        ...policiesFor(lifecycle.Resources, roleId),
      ]),
    ).not.toMatch(/"logs:/i);
  }

  const assetsTemplate = Template.fromJSON(assets);
  assetsTemplate.resourceCountIs("AWS::ECS::TaskDefinition", 0);
  assetsTemplate.resourceCountIs("AWS::StepFunctions::StateMachine", 0);
  assetsTemplate.resourceCountIs("AWS::Logs::LogGroup", 0);
  // The CDK notification provider belongs to MarAssets, outside these stacks.
  const [notification] = Object.values(
    assetsTemplate.findResources("Custom::S3BucketNotifications"),
  );
  const handlerId = notification.Properties.ServiceToken["Fn::GetAtt"][0];
  const helpers = assetsTemplate.findResources("AWS::Lambda::Function");
  expect(Object.keys(helpers)).toEqual([handlerId]);
  expect(helpers[handlerId].Properties.LoggingConfig).toBeUndefined();
});

test("update resources retain data and the update page has one URL", () => {
  const t = template();
  for (const [id, r] of Object.entries(t.Resources) as [string, any][]) {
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
      expect(r.DeletionPolicy).toBe(
        id.startsWith("PreUpdateVaultV2") ? "RetainExceptOnCreate" : "Retain",
      );
    if (r.Type === "AWS::DynamoDB::Table")
      expect(r.Properties.TimeToLiveSpecification).toEqual({
        AttributeName: "expires",
        Enabled: true,
      });
    if (r.Type === "AWS::S3::Bucket") {
      expect(r.Properties.VersioningConfiguration.Status).toBe("Enabled");
      expect(r.Properties.LifecycleConfiguration).toEqual({
        Rules: [
          {
            Id: "ExpireOperationsCache",
            Status: "Enabled",
            Prefix: "operations/",
            ExpirationInDays: 30,
            NoncurrentVersionExpiration: { NoncurrentDays: 7 },
          },
          {
            Id: "RemoveExpiredOperationsDeleteMarkers",
            Status: "Enabled",
            Prefix: "operations/",
            ExpiredObjectDeleteMarker: true,
          },
        ],
      });
    }
  }
  const functions = Object.entries(t.Resources).filter(
    ([, r]: any) => r.Type === "AWS::Lambda::Function",
  );
  expect(functions).toHaveLength(4);
  expect(
    Object.values(t.Resources).filter(
      (r: any) => r.Type === "AWS::Lambda::Version",
    ),
  ).toHaveLength(4);
  expect(
    Object.values(t.Resources).filter(
      (r: any) => r.Type === "AWS::Lambda::Alias",
    ),
  ).toHaveLength(4);
  const urls = Object.values(t.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Url",
  ) as any[];
  expect(urls.map((r) => r.Properties.Qualifier)).toEqual(["active"]);
  for (const permission of Object.values(t.Resources).filter(
    (r: any) => r.Type === "AWS::Lambda::Permission",
  ) as any[])
    expect(permission.DependsOn?.length).toBeGreaterThan(0);
});

test("retained backup vault names are valid and distinct across same-name stack incarnations", () => {
  const resources = template().Resources;
  const vaults = Object.entries(resources)
    .filter(([, r]: any) => r.Type === "AWS::Backup::BackupVault")
    .sort(([a], [b]) => a.localeCompare(b));
  expect(vaults).toHaveLength(2);
  const [legacyEntry, v2Entry] = vaults as [string, any][];
  const [id, vault] = legacyEntry;
  const [v2Id, vaultV2] = v2Entry;
  expect(id).toBe("PreUpdateVault08CD257C");
  expect(vault.Condition).toBe("HasLegacyRecoveryKey");
  expect(vault.DeletionPolicy).toBe("Retain");
  expect(vault.UpdateReplacePolicy).toBe("Retain");
  const key = vault.Properties.EncryptionKeyArn["Fn::GetAtt"][0];
  expect(resources[key].Type).toBe("AWS::KMS::Key");
  expect(resources[key].Condition).toBe("HasLegacyRecoveryKey");
  expect(resources[key].DeletionPolicy).toBe("Retain");
  expect(resources[key].UpdateReplacePolicy).toBe("Retain");

  expect(v2Id).toMatch(/^PreUpdateVaultV2/);
  expect(vaultV2.Condition).toBe("NotLegacyRecoveryKey");
  expect(vaultV2.DeletionPolicy).toBe("RetainExceptOnCreate");
  expect(vaultV2.UpdateReplacePolicy).toBe("Retain");
  expect(vaultV2.Properties.EncryptionKeyArn).toBeUndefined();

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
  for (const candidate of [vault, vaultV2]) {
    const names = [
      "51af3dc0-c28b-11f0-b8e9-0affdf13ea79",
      "51af3dc0-c28b-11f0-b8e9-0affdf13ea80",
    ].map((uuid) =>
      evaluate(
        candidate.Properties.BackupVaultName,
        `arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewerLifecycle/${uuid}`,
      ),
    );
    for (const name of names) {
      expect(name).toMatch(/^[a-zA-Z0-9_-]{2,50}$/);
      expect(name.length).toBeLessThanOrEqual(50);
    }
    expect(names[0]).not.toBe(names[1]);
  }
});

test("update stack dependency graph is deployable and every event target uses the active alias", () => {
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
  for (const fn of ["ControlHTTP", "Failure"])
    expect(
      JSON.stringify(
        resources[fn].Properties.Environment.Variables.MAR_LIFECYCLE_MACHINE,
      ),
    ).not.toContain('"Ref":"Workflow"');
  const eventsPermissions = Object.values(resources).filter(
    (r: any) =>
      r.Type === "AWS::Lambda::Permission" &&
      r.Properties.Principal === "events.amazonaws.com",
  );
  expect(eventsPermissions).toHaveLength(6);
  for (const [ruleName, functionName] of [
    ["NativeTaskReceipts", "Failure"],
    ["NativeExecutionReceipts", "Failure"],
    ["UpdateStackEvents", "Failure"],
    ["UpdateBackupEvents", "Failure"],
    ["UpdateHistoryEvents", "Failure"],
    ["ReplaySchedule", "Replay"],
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

test("ended review work and stopped update executions are reported to the Failure function", () => {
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
  const executions = rules.find((r) =>
    r.Properties.EventPattern.source.includes("aws.states"),
  );
  expect(
    executions.Properties.EventPattern.detail.stateMachineArn,
  ).toContainEqual({ "Fn::GetAtt": ["Workflow", "Arn"] });
  expect(
    literal(
      resources.Failure.Properties.Environment.Variables.MAR_LIFECYCLE_MACHINE,
    ),
  ).toBe(
    "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle",
  );
});

// Evaluate the shipped templates, rather than inventing a machine namespace.
// These physical names use the CFN logical-ID naming contract already used by
// the app's completion broker and do not set/replace StateMachineName.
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
const permits = (
  statements: any[],
  action: string,
  resource: string,
  context: Record<string, string> = {},
  refs: Record<string, string> = {},
) => {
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
};
const resolveLegacyKey = (v: any, enabled: boolean): any => {
  if (Array.isArray(v)) return v.map((item) => resolveLegacyKey(item, enabled));
  if (v && typeof v === "object") {
    if (
      Array.isArray(v["Fn::If"]) &&
      v["Fn::If"][0] === "HasLegacyRecoveryKey"
    ) {
      return resolveLegacyKey(
        enabled ? v["Fn::If"][1] : v["Fn::If"][2],
        enabled,
      );
    }
    return Object.fromEntries(
      Object.entries(v).map(([k, val]) => [k, resolveLegacyKey(val, enabled)]),
    );
  }
  return v;
};

test("updates use an Assets role scoped to the active physical bucket", () => {
  const deployment = deploymentStatements();
  const owner = "111122223333";
  const bucketName = "marassets-artifacts82dd59a1-4ukiglzx4ptw";
  const bucket = `arn:aws:s3:::${bucketName}`;
  const writes = [
    "s3:PutBucketObjectLockConfiguration",
    "s3:PutLifecycleConfiguration",
  ];
  // Bucket provider read permissions also cover metadata whose properties
  // are unchanged or absent in the template.
  const reads = [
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
  ];
  const { application } = release();
  const [role] =
    application.Outputs.AssetsDeploymentRoleArn.Value["Fn::GetAtt"];
  expect(
    application.Resources[role].Properties.AssumeRolePolicyDocument.Statement,
  ).toEqual([
    {
      Effect: "Allow",
      Principal: { Service: "cloudformation.amazonaws.com" },
      Action: "sts:AssumeRole",
    },
  ]);
  const statements = policiesFor(application.Resources, role).map(
    (statement) => ({
      ...statement,
      Resource: literal(statement.Resource, { ArtifactsBucket: bucketName }),
    }),
  );
  const configuration = statements.filter((statement) =>
    actions(statement).some((action) => writes.includes(action)),
  );
  expect(configuration).toHaveLength(1);
  expect(configuration[0].Resource).toBe(bucket);
  expect(
    actions(configuration[0]).filter((action: string) =>
      writes.includes(action),
    ),
  ).toEqual(writes);
  const refs = { ArtifactsBucket: bucketName };
  const policy =
    application.Resources.ArtifactsPolicy.Properties.PolicyDocument.Statement;
  const physicalRole = `arn:aws:iam::${owner}:role/MultiAgentReviewer-AssetsDeploymentRole0A1B2C3D-abcd`;
  const secure = { "aws:SecureTransport": "true" };
  const assetContext = { ...secure, "aws:PrincipalArn": physicalRole };
  const installerContext = {
    ...secure,
    "aws:PrincipalArn": `arn:aws:iam::${owner}:role/MultiAgentReviewerInstallation`,
  };
  for (const action of [...writes, ...reads, "s3:PutBucketVersioning"]) {
    expect(
      permits([...statements, ...policy], action, bucket, assetContext, refs),
    ).toBe(true);
    expect(
      permits(
        statements,
        action,
        "arn:aws:s3:::marassets-artifacts82dd59a1-retained0001",
      ),
    ).toBe(false);
  }
  for (const action of ["s3:CreateBucket", "s3:DeleteBucket", ...writes]) {
    expect(permits(deployment, action, bucket)).toBe(false);
  }
  // ArtifactsPolicy is an application resource, so the application deployment
  // role updates it. The Assets service role cannot rewrite the bucket policy.
  expect(permits(statements, "s3:CreateBucket", bucket)).toBe(false);
  expect(permits(statements, "s3:PutBucketPolicy", bucket)).toBe(false);
  for (const action of ["s3:GetBucketPolicy", "s3:PutBucketPolicy"]) {
    expect(
      permits(
        [...deployment, ...policy],
        action,
        bucket,
        { ...secure, "aws:ResourceAccount": owner },
        refs,
      ),
    ).toBe(true);
  }
  // The starter grants s3:* to the installer. Check how the actual bucket
  // resource policy combines with that grant once the policy is installed.
  const installerGrant = { Effect: "Allow", Action: "s3:*", Resource: "*" };
  for (const action of ["s3:CreateBucket", ...writes, "s3:PutBucketPolicy"]) {
    expect(
      permits(
        [installerGrant, ...policy],
        action,
        bucket,
        installerContext,
        refs,
      ),
    ).toBe(true);
  }
  const templateObject = `${bucket}/releases/fixture/application.json`;
  expect(
    permits(
      [installerGrant, ...policy],
      "s3:PutObject",
      templateObject,
      installerContext,
      refs,
    ),
  ).toBe(true);
  const adminContext = {
    ...secure,
    "aws:PrincipalArn": `arn:aws:iam::${owner}:role/CustomerAdmin`,
  };
  for (const action of ["s3:DeleteObject", "s3:DeleteObjectVersion"]) {
    expect(
      permits(
        [installerGrant, ...policy],
        action,
        `${bucket}/runs/fixture/result.json`,
        adminContext,
        refs,
      ),
    ).toBe(true);
    for (const marRole of [
      physicalRole,
      `arn:aws:iam::${owner}:role/MultiAgentReviewer-ReviewTask-abcd`,
      `arn:aws:iam::${owner}:role/MultiAgentReviewerLifecycle-ReplayRole-abcd`,
      `arn:aws:iam::${owner}:role/MultiAgentReviewerLifecyc-PhaseWorkerRole-abcd`,
    ]) {
      expect(
        permits(
          [{ Effect: "Allow", Action: "s3:*", Resource: "*" }, ...policy],
          action,
          `${bucket}/runs/fixture/result.json`,
          { ...secure, "aws:PrincipalArn": marRole },
          refs,
        ),
      ).toBe(false);
    }
  }
  const workerRole =
    template().Resources.PhaseWorker.Properties.Role["Fn::GetAtt"][0];
  const worker = policiesFor(template().Resources, workerRole);
  expect(
    permits(worker, "iam:PassRole", physicalRole, {
      "iam:PassedToService": "cloudformation.amazonaws.com",
    }),
  ).toBe(true);
  expect(
    permits(worker, "iam:PassRole", physicalRole, {
      "iam:PassedToService": "lambda.amazonaws.com",
    }),
  ).toBe(false);

  const appResource = (service: string, resource: string) =>
    `arn:aws:${service}:us-east-1:${owner}:${resource}`;
  const renewalLambda = appResource(
    "lambda",
    "function:MultiAgentReviewer-ReviewRetention-a1b2",
  );
  const renewalRule = appResource(
    "events",
    "rule/MultiAgentReviewer-ReviewRetention-a1b2",
  );
  const renewalRole = `arn:aws:iam::${owner}:role/MultiAgentReviewer-ReviewRetentionRole-a1b2`;
  for (const action of [
    "CreateFunction",
    "UpdateFunctionCode",
    "UpdateFunctionConfiguration",
    "PutFunctionConcurrency",
    "AddPermission",
    "RemovePermission",
    "DeleteFunction",
  ]) {
    expect(permits(deployment, `lambda:${action}`, renewalLambda)).toBe(true);
  }
  for (const action of [
    "PutRule",
    "PutTargets",
    "RemoveTargets",
    "DeleteRule",
  ]) {
    expect(permits(deployment, `events:${action}`, renewalRule)).toBe(true);
  }
  for (const action of [
    "CreateRole",
    "PutRolePolicy",
    "DeleteRolePolicy",
    "PassRole",
    "DeleteRole",
  ]) {
    expect(permits(deployment, `iam:${action}`, renewalRole)).toBe(true);
  }
});

test("backups run with the configured backup role into the retained update vault", () => {
  const resources = template().Resources;
  const worker = resources.PhaseWorker.Properties;
  const env = worker.Environment.Variables;
  const resourceID = (prefix: string, type: string) =>
    Object.keys(resources).find(
      (id) => id.startsWith(prefix) && resources[id].Type === type,
    )!;
  const backupRole = resourceID("AWSBackupRole", "AWS::IAM::Role");
  const key = resourceID("RecoveryKey", "AWS::KMS::Key");
  const vault = "PreUpdateVault08CD257C";
  const vaultV2 = resourceID("PreUpdateVaultV2", "AWS::Backup::BackupVault");
  expect(backupRole).toBeDefined();
  expect(key).toBeDefined();
  expect(resources[vault]).toBeDefined();
  expect(vaultV2).toBeDefined();
  expect(env.MAR_BACKUP_ROLE).toEqual({
    "Fn::GetAtt": [backupRole, "Arn"],
  });
  // AWS Backup: roles other than the default must have AWSBackup in the name.
  // CloudFormation names a role <stack>-<logical ID>-<12 characters> and only
  // shortens it beyond IAM's 64 characters.
  const named = (stack: string, id: string, role: any) => {
    expect(role.Properties.RoleName).toBeUndefined();
    expect(id).toMatch(/^AWSBackup/);
    expect(stack.length + id.length + 14).toBeLessThanOrEqual(64);
  };
  named("MultiAgentReviewerLifecycle", backupRole, resources[backupRole]);
  const app = release().application.Resources;
  const selections = Object.values(app).filter(
    (r: any) => r.Type === "AWS::Backup::BackupSelection",
  ) as any[];
  expect(selections).toHaveLength(1);
  for (const { Properties } of selections) {
    const [role] = Properties.BackupSelection.IamRoleArn["Fn::GetAtt"];
    named("MultiAgentReviewer", role, app[role]);
  }
  expect(env.MAR_LIFECYCLE_KEY).toEqual({
    "Fn::If": ["HasLegacyRecoveryKey", { "Fn::GetAtt": [key, "Arn"] }, "none"],
  });
  expect(env.MAR_LIFECYCLE_VAULT).toEqual({
    "Fn::If": [
      "HasLegacyRecoveryKey",
      { "Fn::GetAtt": [vault, "BackupVaultName"] },
      { "Fn::GetAtt": [vaultV2, "BackupVaultName"] },
    ],
  });
  expect(resources[vault].Properties.EncryptionKeyArn).toEqual({
    "Fn::GetAtt": [key, "Arn"],
  });
  expect(resources[vaultV2].Properties.EncryptionKeyArn).toBeUndefined();
  const statements = policiesFor(resources, worker.Role["Fn::GetAtt"][0]);
  expect(
    statements.find((s: any) => actions(s).includes("backup:StartBackupJob"))
      .Resource,
  ).toEqual({
    "Fn::If": [
      "HasLegacyRecoveryKey",
      { "Fn::GetAtt": [vault, "BackupVaultArn"] },
      { "Fn::GetAtt": [vaultV2, "BackupVaultArn"] },
    ],
  });
  const pass = statements.find(
    (s: any) =>
      actions(s).includes("iam:PassRole") &&
      JSON.stringify(s.Resource).includes(backupRole),
  );
  expect(pass.Condition).toEqual({
    StringEquals: { "iam:PassedToService": "backup.amazonaws.com" },
  });
  // AWS Backup deletes recovery points after 30 days; nothing else can.
  const recoveryPoint =
    "arn:aws:backup:us-east-1:111122223333:recovery-point:copy";
  for (const action of [
    "backup:DeleteRecoveryPoint",
    "rds:DeleteDBClusterSnapshot",
    "dynamodb:DeleteBackup",
  ])
    expect(permits(statements, action, recoveryPoint)).toBe(false);
  // The only schedule left is replay of held review requests.
  expect(
    Object.keys(resources).filter(
      (id) =>
        resources[id].Type === "AWS::Events::Rule" &&
        resources[id].Properties.ScheduleExpression,
    ),
  ).toEqual([expect.stringMatching(/^ReplaySchedule/)]);
});

test("guarded deployment covers application and lifecycle IAM namespaces", () => {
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
    expect(permits(deployment, action, arn)).toBe(false);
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
    ])
      expect(permits(deployment, action, other)).toBe(false);
    // Updates change the lifecycle stack itself, last. CloudFormation
    // shortens the stack prefix of its longest role names (observed names).
    for (const lifecycleRole of [
      "MultiAgentReviewerLifecycle-PhaseWorkerRole-generated",
      "MultiAgentReviewerLifecyc-PhaseWorkerRole8D1F0A2B-LF2Eh6PoJ8TP",
      "MultiAgentReviewerLifecyc-BackupServiceRole3CD57978-2sIyyrCd2lnG",
      "MultiAgentReviewerLifecycle-ReplayRoleD94AFF0C-geaw4UOSxNE6",
    ])
      expect({
        lifecycleRole,
        allowed: permits(
          deployment,
          action,
          `arn:aws:iam::111122223333:role/${lifecycleRole}`,
        ),
      }).toEqual({ lifecycleRole, allowed: true });
    expect(
      permits(
        deployment,
        action,
        "arn:aws:iam::111122223333:role/MultiAgentReviewerLifecycOther-Role",
      ),
    ).toBe(false);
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
      "s3:TagResource",
      "s3:UntagResource",
    ],
    forbidden: ["s3:DeleteBucket", "s3:DeleteBucketLifecycle"],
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
      "ecr:PutLifecyclePolicy",
      "ecr:DeleteLifecyclePolicy",
      "ecr:GetRepositoryPolicy",
      "ecr:ListTagsForResource",
      "ecr:TagResource",
      "ecr:UntagResource",
    ],
    forbidden: ["ecr:DeleteRepository", "ecr:BatchDeleteImage"],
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
  {
    type: "AWS::IAM::Role",
    logicalId:
      "BucketNotificationsHandler050a0587b7544547bf325f094a3db834RoleB6FB88EC",
    arn: "arn:aws:iam::111122223333:role/MarAssets-BucketNotificationsHandler050a0587b754454-E40w3wCFULFl",
    unrelated: "arn:aws:iam::111122223333:role/MarAssets-Unrelated",
    actions: [
      "iam:GetRole",
      "iam:ListRolePolicies",
      "iam:GetRolePolicy",
      "iam:ListRoleTags",
      "iam:ListAttachedRolePolicies",
      "iam:TagRole",
      "iam:UntagRole",
    ],
    forbidden: [
      "iam:DeleteRole",
      "iam:PutRolePolicy",
      "iam:UpdateAssumeRolePolicy",
      "iam:PassRole",
    ],
  },
])(
  "$type assets tag updates have provider reads without unrelated access",
  ({ type, logicalId, arn, unrelated, actions: required, forbidden }) => {
    const { assets, application } = release();
    expect(assets.Resources[logicalId].Type).toBe(type);
    const role =
      application.Outputs.AssetsDeploymentRoleArn.Value["Fn::GetAtt"][0];
    const deployment = policiesFor(application.Resources, role).map(
      (statement) => ({
        ...statement,
        Resource: literal(statement.Resource, {
          ArtifactsBucket: "marassets-artifacts82dd59a1-4ukiglzx4ptw",
          ImageRepositoryName: "marassets-images2d38c313-hhbc6nnijfp4",
        }),
      }),
    );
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
        if (type !== "AWS::IAM::Role")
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

test("application deployment can manage the imported bucket policy and read only Lambda packages", () => {
  const deployment = deploymentStatements();
  const bucket = "arn:aws:s3:::marassets-artifacts82dd59a1-4ukiglzx4ptw";
  const sameAccount = { "aws:ResourceAccount": "111122223333" };
  const otherAccount = { "aws:ResourceAccount": "444455556666" };
  for (const action of [
    "s3:GetBucketPolicy",
    "s3:PutBucketPolicy",
    "s3:DeleteBucketPolicy",
  ]) {
    expect(permits(deployment, action, bucket, sameAccount)).toBe(true);
    expect(permits(deployment, action, bucket)).toBe(false);
    expect(permits(deployment, action, bucket, otherAccount)).toBe(false);
  }
  for (const action of [
    "s3:PutBucketNotification",
    "s3:PutBucketTagging",
    "s3:PutBucketVersioning",
  ])
    expect(permits(deployment, action, bucket)).toBe(false);
  const repository =
    "arn:aws:ecr:us-east-1:111122223333:repository/marassets-images2d38c313-hhbc6nnijfp4";
  for (const action of ["s3:GetObject", "s3:GetObjectVersion"])
    for (const [key, allowed] of [
      [`lambda-code/${"a".repeat(64)}/webhook.zip`, true],
      ["runs/run/result.json", false],
    ] as const)
      expect(
        permits(
          deployment,
          action,
          `${bucket}/${key}`,
          {},
          {
            ArtifactsBucket: bucket.slice("arn:aws:s3:::".length),
          },
        ),
      ).toBe(allowed);
  for (const action of [
    "ecr:SetRepositoryPolicy",
    "ecr:PutImage",
    "ecr:PutImageTagMutability",
    "ecr:TagResource",
  ])
    expect(permits(deployment, action, repository)).toBe(false);
});

// Current changed application resources and independent provider contracts.
// Physical IDs are observed examples; account/region match literal()'s fixture.
test.each([
  {
    type: "AWS::EC2::SecurityGroup",
    logicalId: "AuroraSgFE0A4948",
    arn: "arn:aws:ec2:us-east-1:111122223333:security-group/sg-0765673bb16c1325c",
    required: [
      "ec2:CreateTags",
      "ec2:DeleteTags",
      "ec2:AuthorizeSecurityGroupIngress",
      "ec2:RevokeSecurityGroupIngress",
      "ec2:AuthorizeSecurityGroupEgress",
      "ec2:RevokeSecurityGroupEgress",
      "ec2:DeleteSecurityGroup",
    ],
    restricted: [
      "ec2:DeleteTags",
      "ec2:AuthorizeSecurityGroupIngress",
      "ec2:RevokeSecurityGroupIngress",
      "ec2:AuthorizeSecurityGroupEgress",
      "ec2:RevokeSecurityGroupEgress",
      "ec2:DeleteSecurityGroup",
    ],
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
      "elasticfilesystem:PutFileSystemPolicy",
      "elasticfilesystem:DeleteTags",
    ],
    restricted: [
      "elasticfilesystem:TagResource",
      "elasticfilesystem:UntagResource",
      "elasticfilesystem:PutFileSystemPolicy",
      "elasticfilesystem:DeleteTags",
    ],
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
  expect(machines.length).toBeGreaterThanOrEqual(7);
  for (const [id, r] of machines as [string, any][]) {
    expect(r.Properties.StateMachineName).toBeUndefined();
    const name = `${id}-native`,
      machine = `arn:aws:states:us-east-1:111122223333:stateMachine:${name}`,
      execution = `arn:aws:states:us-east-1:111122223333:execution:${name}:run`;
    for (const fn of ["PhaseWorker", "Failure"]) {
      const role = resources[fn].Properties.Role["Fn::GetAtt"][0];
      const statements = policiesFor(resources, role);
      expect(permits(statements, "states:DescribeExecution", execution)).toBe(
        true,
      );
      expect(permits(statements, "states:GetExecutionHistory", execution)).toBe(
        false,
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
    expect(permits(worker, "states:StartExecution", machine)).toBe(false);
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
    if (
      Array.isArray(v["Fn::GetAtt"]) &&
      v["Fn::GetAtt"][1] === "Arn" &&
      ar[v["Fn::GetAtt"][0]]?.Type === "AWS::Lambda::Function"
    )
      return `arn:aws:lambda:${region}:${account}:function:${v["Fn::GetAtt"][0]}`;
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

const workflow = () =>
  (
    Object.values(template().Resources).find(
      (r: any) => r.Type === "AWS::StepFunctions::StateMachine",
    ) as any
  ).Properties;

// Every state of the definition, including those inside Parallel branches.
const allStates = (states: Record<string, any>): [string, any][] =>
  Object.entries(states).flatMap(([id, state]) => [
    [id, state] as [string, any],
    ...(state.Branches ?? []).flatMap((b: any) => allStates(b.States)),
  ]);

// Follows a step's done path: step, its Choice, the Choice's done target.
// Each Choice must go on only when the step reported done, and otherwise to
// the step's callback wait.
const donePath = (states: Record<string, any>, start: string) => {
  const order: string[] = [];
  let name = start;
  while (
    states[name] &&
    !["Succeed", "Fail", "Parallel"].includes(states[name].Type)
  ) {
    const state = states[name];
    if (state.Type === "Task")
      order.push(state.Parameters.Payload?.step ?? state.Resource);
    if (state.End) return { order, end: "End" };
    if (state.Type === "Choice") {
      expect({ name, choices: state.Choices }).toEqual({
        name,
        choices: [
          {
            Variable: "$.result.done",
            BooleanEquals: true,
            Next: expect.any(String),
          },
        ],
      });
      const wait = states[state.Default];
      expect({ name, wait: wait?.Resource }).toEqual({
        name,
        wait: "arn:aws:states:::lambda:invoke.waitForTaskToken",
      });
      expect(wait.Catch[0]).toMatchObject({
        ErrorEquals: ["States.Timeout"],
        Next: name.replace(/Done$/, ""),
      });
    }
    name =
      state.Type === "Choice" ? state.Choices[0].Next : (state.Next as string);
  }
  return { order, end: name };
};

test("the update workflow runs Prepare beside Pause and Back up, then Update, Check and Resume", () => {
  const d = workflow().Definition,
    states = d.States;
  expect(d.StartAt).toBe("Route");
  // Waiting steps stop 15 minutes after the update starts. Prepare's job has
  // its own queue and build limits, and Back up's branch waits for it after
  // the backups, failing at the 15-minute limit, which stops the job.
  // A 4-hour deadline keeps an update from staying running forever.
  expect(d.TimeoutSeconds).toBe(14400);
  expect(template().Resources.ApplyBuild.Properties.TimeoutInMinutes).toBe(15);
  expect(
    template().Resources.ApplyBuild.Properties.QueuedTimeoutInMinutes,
  ).toBe(5);
  expect(states.Route.Default).toBe("Start");
  // Run checks again starts at Check.
  expect(states.Route.Choices[0].Next).toBe("Check");
  const start = states.Start;
  expect(start.Type).toBe("Parallel");
  const [prepare, quiesce] = start.Branches;
  expect(donePath(prepare.States, prepare.StartAt)).toEqual({
    order: [
      "prepare",
      "arn:aws:states:::codebuild:startBuild.sync",
      "prepared",
    ],
    end: "End",
  });
  expect(donePath(quiesce.States, quiesce.StartAt)).toEqual({
    order: ["pause", "backup", "images"],
    end: "BackedUp",
  });
  expect(quiesce.States.BackedUp.Type).toBe("Succeed");
  // Update starts only after both branches: images prepared, backups complete.
  expect(start.Next).toBe("Apply");
  expect(start.Catch).toEqual([
    { ErrorEquals: ["States.ALL"], ResultPath: "$.error", Next: "Fail" },
  ]);
  for (const [id, state] of allStates(states))
    if (state.Next === "Apply" || state.Default === "Apply")
      expect(["Start", "ApplyWait"]).toContain(id);
  expect(donePath(states, "Apply")).toEqual({
    order: ["apply", "check", "resume"],
    end: "Updated",
  });
  expect(states.Updated.Type).toBe("Succeed");

  const branchStates = new Set(
    start.Branches.flatMap((b: any) => Object.keys(b.States)),
  );
  const waits = allStates(states).filter(([id]) => id.endsWith("Wait"));
  expect(waits.map(([id]) => id).sort()).toEqual(
    ["Apply", "Backup", "Check", "Fail", "Images", "Pause", "Resume"].map(
      (s) => s + "Wait",
    ),
  );
  for (const [id, state] of allStates(states)) {
    // No fixed-interval polling anywhere.
    expect({ id, type: state.Type }).not.toEqual({ id, type: "Wait" });
    if (state.Type !== "Task") continue;
    if (state.Parameters.Payload)
      expect(state.Parameters.FunctionName).toEqual({
        "Fn::Join": ["", [{ "Fn::GetAtt": ["PhaseWorker", "Arn"] }, ":active"]],
      });
    const failCatch = {
      ErrorEquals: ["States.ALL"],
      ResultPath: "$.error",
      Next: "Fail",
    };
    // Inside the branches, errors fail the Parallel state, which catches them.
    const catchesFail = !branchStates.has(id) && !id.startsWith("Fail");
    expect({
      id,
      catchesFail: (state.Catch ?? []).some(
        (c: any) => c.Next === "Fail" && c.ErrorEquals.includes("States.ALL"),
      ),
    }).toEqual({ id, catchesFail });
    if (catchesFail) expect(state.Catch.at(-1)).toEqual(failCatch);
  }
  // Each wait parks its task token until an AWS event, with the step's own
  // safety re-check as its timeout; a timeout looks at AWS again.
  for (const [id, wait] of waits) {
    const stepId = id.slice(0, -"Wait".length);
    const owner = allStates(states).find(([s]) => s === stepId)![1];
    expect(owner.ResultSelector).toEqual({
      "done.$": "$.Payload.done",
      "wait.$": "$.Payload.wait",
      "seq.$": "$.Payload.seq",
    });
    expect(owner.Next).toBe(`${stepId}Done`);
    expect(wait.Resource).toBe(
      "arn:aws:states:::lambda:invoke.waitForTaskToken",
    );
    expect(wait.Parameters.Payload).toEqual({
      "operation.$": "$$.Execution.Input.operation",
      "execution.$": "$$.Execution.Id",
      step: "wait",
      "token.$": "$$.Task.Token",
      "seq.$": "$.result.seq",
    });
    expect(wait.TimeoutSecondsPath).toBe("$.result.wait");
    expect(wait.TimeoutSeconds).toBeUndefined();
    expect(wait.HeartbeatSeconds).toBeUndefined();
    expect(wait.Catch[0]).toEqual({
      ErrorEquals: ["States.Timeout"],
      ResultPath: "$.recheck",
      Next: stepId,
    });
    expect(wait.Next).toBe(stepId);
  }
  expect(states.Fail.Parameters.Payload).toEqual({
    "operation.$": "$$.Execution.Input.operation",
    "execution.$": "$$.Execution.Id",
    step: "fail",
    "error.$": "$.error",
  });
  // Failure handling ends the execution only once it reports done.
  expect(donePath(states, "Fail")).toEqual({ order: ["fail"], end: "Failed" });
  expect(states.Failed.Type).toBe("Fail");
  expect(prepare.States.PrepareImages.Parameters).toEqual({
    ProjectName: { Ref: "ApplyBuild" },
    "EnvironmentVariablesOverride.$": "$.prepare.build",
  });
  // Only the build ID is kept, beside the earlier state rather than over it.
  expect(prepare.States.PrepareImages.ResultSelector).toEqual({
    "id.$": "$.Build.Id",
  });
  expect(prepare.States.PrepareImages.ResultPath).toBe("$.build");
});

test("the update's waits are ended by its stacks', backups' and database's events", () => {
  const resources = template().Resources;
  const rule = (id: string) =>
    Object.entries(resources).find(
      ([key, r]: [string, any]) =>
        key.startsWith(id) && r.Type === "AWS::Events::Rule",
    )![1] as any;
  const deepLiteral = (v: any): any =>
    v && typeof v === "object" && !Array.isArray(v) && !v.Ref && !v["Fn::Join"]
      ? Object.fromEntries(
          Object.entries(v).map(([k, x]) => [k, deepLiteral(x)]),
        )
      : Array.isArray(v)
        ? v.map(deepLiteral)
        : literal(v);
  expect(
    deepLiteral(rule("UpdateStackEvents").Properties.EventPattern),
  ).toEqual({
    source: ["aws.cloudformation"],
    "detail-type": ["CloudFormation Stack Status Change"],
    detail: {
      "stack-id": [
        "MarAssets",
        "MultiAgentReviewer",
        "MultiAgentReviewerLifecycle",
      ].map((name) => ({
        prefix: `arn:aws:cloudformation:us-east-1:111122223333:stack/${name}/`,
      })),
    },
  });
  const backups = rule("UpdateBackupEvents").Properties.EventPattern;
  expect(backups.source).toEqual(["aws.backup"]);
  expect(backups["detail-type"]).toEqual(["Backup Job State Change"]);
  // Only jobs in the update's own vault, under the name the worker uses.
  expect(backups.detail.backupVaultName).toEqual([
    resources.PhaseWorker.Properties.Environment.Variables.MAR_LIFECYCLE_VAULT,
  ]);
  expect(JSON.stringify(backups.detail.backupVaultName)).toContain(
    "PreUpdateVault",
  );
  expect(rule("UpdateHistoryEvents").Properties.EventPattern).toEqual({
    source: ["aws.rds"],
    "detail-type": ["RDS DB Cluster Event", "RDS DB Instance Event"],
    detail: { SourceIdentifier: [{ prefix: "multiagentreviewer-" }] },
  });
  // Ending a wait needs only SendTaskSuccess, which has no resource type.
  for (const fn of ["PhaseWorker", "Failure"]) {
    const statements = policiesFor(
      resources,
      resources[fn].Properties.Role["Fn::GetAtt"][0],
    );
    const tokens = statements.filter((s: any) =>
      actions(s).some((a: string) => a.startsWith("states:SendTask")),
    );
    expect(tokens).toHaveLength(1);
    expect(
      actions(tokens[0]).filter((a: string) => a.startsWith("states:")),
    ).toEqual(["states:SendTaskSuccess"]);
    expect(tokens[0].Resource).toBe("*");
  }
});

// The events in internal/lifecycleruntime/testdata/events, which the Failure
// function's own tests also use, go through the synthesized rules: each of the
// update's events reaches exactly its rule, and no other stack's, vault's,
// database's, workflow's or cluster's event reaches any.
test("the Failure function receives the update's events and no one else's", () => {
  const resources = template().Resources;
  const dir = resolve(
    __dirname,
    "../../internal/lifecycleruntime/testdata/events",
  );
  const expected: Record<string, { rule: string | null }> = JSON.parse(
    readFileSync(resolve(dir, "expected.json"), "utf8"),
  );
  const vault = "mar-preupdate-4bdb3220-e0a8-11f1-aec3-0e928ef0d7c3";
  const updateMachine =
    "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle";
  const workerVault =
    resources.PhaseWorker.Properties.Environment.Variables.MAR_LIFECYCLE_VAULT;
  // The installed names that synthesis leaves to CloudFormation: the vault
  // the worker backs up into, and the update workflow.
  const installed = (v: any): any => {
    if (Array.isArray(v)) return v.map(installed);
    if (v && typeof v === "object") {
      if (JSON.stringify(v) === JSON.stringify(workerVault)) return vault;
      if (v["Fn::GetAtt"]) {
        expect(resources[v["Fn::GetAtt"][0]].Type).toBe(
          "AWS::StepFunctions::StateMachine",
        );
        return updateMachine;
      }
      if (v.Ref || v["Fn::Join"]) return literal(v);
      return Object.fromEntries(
        Object.entries(v).map(([k, x]) => [k, installed(x)]),
      );
    }
    return v;
  };
  // EventBridge matching for the operators these rules use: a list matches
  // any of its values or prefixes; an object matches the event's field.
  const matches = (pattern: any, event: any): boolean =>
    Object.entries(pattern).every(([key, want]: [string, any]) => {
      const value = event?.[key];
      if (!Array.isArray(want))
        return value !== undefined && matches(want, value);
      return (Array.isArray(value) ? value : [value]).some((v) =>
        want.some((w: any) => {
          if (typeof w !== "object") return w === v;
          expect(Object.keys(w)).toEqual(["prefix"]);
          return typeof v === "string" && v.startsWith(w.prefix);
        }),
      );
    });
  const rules = Object.entries(resources)
    .filter(
      ([, r]: [string, any]) =>
        r.Type === "AWS::Events::Rule" && r.Properties.EventPattern,
    )
    .map(([id, r]: [string, any]) => ({
      id,
      pattern: installed(r.Properties.EventPattern),
    }));
  expect(rules.length).toBeGreaterThanOrEqual(5);
  for (const [name, want] of Object.entries(expected)) {
    const event = JSON.parse(
      readFileSync(resolve(dir, `${name}.json`), "utf8"),
    );
    const delivered = rules
      .filter((r) => matches(r.pattern, event))
      .map((r) => r.id);
    expect({ name, delivered }).toEqual({
      name,
      delivered: want.rule
        ? [expect.stringMatching(new RegExp(`^${want.rule}[0-9A-F]{8}$`))]
        : [],
    });
  }
});

test("the workflow can run the image preparation job and call only the step function", () => {
  const resources = template().Resources;
  const statements = policiesFor(
    resources,
    workflow().RoleArn["Fn::GetAtt"][0],
  );
  const project =
    "arn:aws:codebuild:us-east-1:111122223333:project/MultiAgentReviewerLifecycle";
  const literalProject = (s: any) =>
    [s.Resource]
      .flat()
      .some((r: any) => JSON.stringify(r).includes("ApplyBuild"));
  for (const action of [
    "codebuild:StartBuild",
    "codebuild:StopBuild",
    "codebuild:BatchGetBuilds",
  ])
    expect(
      statements.some(
        (s: any) => actions(s).includes(action) && literalProject(s),
      ),
    ).toBe(true);
  for (const action of [
    "events:PutTargets",
    "events:PutRule",
    "events:DescribeRule",
  ])
    expect(
      permits(
        statements,
        action,
        "arn:aws:events:us-east-1:111122223333:rule/StepFunctionsGetEventForCodeBuildStartBuildRule",
      ),
    ).toBe(true);
  const invokes = statements.filter((s: any) =>
    actions(s).includes("lambda:InvokeFunction"),
  );
  expect(invokes.map((s: any) => s.Resource)).toEqual([
    { "Fn::Join": ["", [{ "Fn::GetAtt": ["PhaseWorker", "Arn"] }, ":*"]] },
  ]);
  expect(
    permits(
      statements,
      "codebuild:StartBuild",
      project.replace("MultiAgentReviewerLifecycle", "Other"),
    ),
  ).toBe(false);
});

test("the update page can tell whether its update execution exists", () => {
  const resources = template().Resources;
  const page = policiesFor(
    resources,
    resources.ControlHTTP.Properties.Role["Fn::GetAtt"][0],
  );
  const execution =
    "arn:aws:states:us-east-1:111122223333:execution:MultiAgentReviewerLifecycle:run";
  expect(permits(page, "states:DescribeExecution", execution)).toBe(true);
  // Failure handling on the page and in the failure function reads the stacks.
  for (const fn of ["ControlHTTP", "Failure", "PhaseWorker"])
    for (const stack of [
      "MarAssets",
      "MultiAgentReviewer",
      "MultiAgentReviewerLifecycle",
    ])
      expect(
        permits(
          policiesFor(
            resources,
            resources[fn].Properties.Role["Fn::GetAtt"][0],
          ),
          "cloudformation:DescribeStacks",
          `arn:aws:cloudformation:us-east-1:111122223333:stack/${stack}/id`,
        ),
      ).toBe(true);
  // A failed update deletes its change sets wherever it is recorded.
  for (const fn of ["ControlHTTP", "Failure"]) {
    const role = policiesFor(
      resources,
      resources[fn].Properties.Role["Fn::GetAtt"][0],
    );
    for (const target of [
      "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/id",
      "arn:aws:cloudformation:us-east-1:111122223333:changeSet/mar-0123456789abcdef-1/id",
    ])
      expect(permits(role, "cloudformation:DeleteChangeSet", target)).toBe(
        true,
      );
    expect(
      permits(
        role,
        "cloudformation:DeleteChangeSet",
        "arn:aws:cloudformation:us-east-1:111122223333:stack/Other/id",
      ),
    ).toBe(false);
  }
  // When an update's execution ends, the Failure function and the update
  // page wait for that attempt's change sets to be created before finishing
  // the update and deleting them; only the update's stacks.
  const failureRole = policiesFor(
    resources,
    resources.Failure.Properties.Role["Fn::GetAtt"][0],
  );
  for (const [name, role] of [
    ["Failure", failureRole],
    ["ControlHTTP", page],
  ] as const)
    for (const [target, allowed] of [
      [
        "arn:aws:cloudformation:us-east-1:111122223333:stack/MarAssets/id",
        true,
      ],
      [
        "arn:aws:cloudformation:us-east-1:111122223333:changeSet/mar-0123456789abcdef-1/id",
        true,
      ],
      ["arn:aws:cloudformation:us-east-1:111122223333:stack/Other/id", false],
    ] as const)
      expect({
        name,
        target,
        allowed: permits(role, "cloudformation:DescribeChangeSet", target),
      }).toEqual({ name, target, allowed });
  expect(
    permits(
      page,
      "states:DescribeExecution",
      execution.replace("MultiAgentReviewerLifecycle", "Other"),
    ),
  ).toBe(false);
});

test("image preparation runs the release worker only after checking its SHA-256", () => {
  const resources = template().Resources;
  const build = resources.ApplyBuild.Properties;
  const commands = JSON.parse(build.Source.BuildSpec).phases.build.commands;
  const check = commands.findIndex((c: string) =>
    c.includes("sha256sum --check"),
  );
  const run = commands.findIndex((c: string) =>
    c.includes("MAR_BROWSER_PHASE=lifecycle"),
  );
  expect(commands[0]).toContain('"$MAR_WORKER_URL"');
  expect(commands[0]).toContain('--proto "=https"');
  expect(check).toBeGreaterThan(0);
  expect(run).toBeGreaterThan(check);
  const statements = policiesFor(resources, build.ServiceRole["Fn::GetAtt"][0]);
  const repository =
    "arn:aws:ecr:us-east-1:111122223333:repository/ImageRepositoryName-native";
  for (const action of [
    "ecr:PutImage",
    "ecr:CompleteLayerUpload",
    "ecr:BatchGetImage",
  ])
    expect(permits(statements, action, repository)).toBe(true);
  expect(
    permits(
      statements,
      "ecr:PutImage",
      repository.replace("ImageRepositoryName-native", "other"),
    ),
  ).toBe(false);
  expect(
    statements
      .flatMap(actions)
      .filter((a: string) => /^(s3|dynamodb|cloudformation):/.test(a)),
  ).toEqual(["s3:PutObject", "s3:GetObject"]);
  // Staging creates Lambda packages and never overwrites one.
  const conditional = { "s3:if-none-match": "*" };
  for (const [action, key, context, allowed] of [
    ["s3:PutObject", "lambda-code/a/webhook.zip", conditional, true],
    ["s3:PutObject", "lambda-code/a/webhook.zip", {}, false],
    ["s3:PutObject", "releases/a/application.json", conditional, false],
    ["s3:GetObject", "lambda-code/a/webhook.zip", {}, true],
    ["s3:GetObject", "runs/a/result.json", {}, false],
  ] as Array<[string, string, Record<string, string>, boolean]>)
    expect({
      action,
      key,
      allowed: permits(
        statements,
        action,
        `arn:aws:s3:::artifacts/${key}`,
        context,
        { ArtifactsBucket: "artifacts" },
      ),
    }).toEqual({ action, key, allowed });
  const applyBuildLogs = Object.entries(resources).filter(
    ([id, r]: [string, any]) =>
      id.startsWith("ApplyBuildLogs") && r.Type === "AWS::Logs::LogGroup",
  );
  expect(applyBuildLogs).toHaveLength(1);
  const [buildLogsId, buildLogs] = applyBuildLogs[0] as [string, any];
  expect(buildLogs.DeletionPolicy).toBe("Retain");
  expect(buildLogs.Properties.RetentionInDays).toBe(30);
  expect(build.LogsConfig).toEqual({
    CloudWatchLogs: {
      Status: "ENABLED",
      GroupName: { Ref: buildLogsId },
    },
  });
  const logPolicy = statements.find((s: any) =>
    actions(s).includes("logs:PutLogEvents"),
  );
  expect(logPolicy.Resource).toEqual({
    "Fn::GetAtt": [buildLogsId, "Arn"],
  });
});

test("each controller image publishes a new version and moves the active alias to it", () => {
  const resources = template().Resources;
  for (const fn of ["ControlHTTP", "PhaseWorker", "Failure", "Replay"]) {
    const version = resources[`${fn}InitialVersion`];
    expect(JSON.stringify(version.Properties.Description)).toContain(
      '{"Ref":"ControllerDigest"}',
    );
    expect(resources[`${fn}Active`].Properties.FunctionVersion).toEqual({
      "Fn::GetAtt": [`${fn}InitialVersion`, "Version"],
    });
    expect(JSON.stringify(resources[fn].Properties.Code)).toContain(
      "ControllerDigest",
    );
  }
});

// A published version snapshots the function's configuration, logging
// included, and CloudFormation replaces an AWS::Lambda::Version whose
// Description changes ("Update requires: Replacement",
// https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/aws-resource-lambda-version.html).
// So every logging setting in the description publishes a new version when it
// changes, even at an unchanged image digest, and the alias moves to it.
test("every controller's logging settings are part of its active version's description", () => {
  const tpl = template();
  const resources = tpl.Resources;
  const maxCatalogLength = tpl.Parameters.CatalogURL.MaxLength as number;
  expect(maxCatalogLength).toBe(160);
  const functions = Object.entries<any>(resources).filter(
    ([, r]) => r.Type === "AWS::Lambda::Function",
  );
  expect(functions.map(([id]) => id).sort()).toEqual([
    "ControlHTTP",
    "Failure",
    "PhaseWorker",
    "Replay",
  ]);
  for (const [id, fn] of functions) {
    const alias = resources[`${id}Active`];
    expect(alias.Properties).toEqual({
      Name: "active",
      FunctionName: { Ref: id },
      FunctionVersion: { "Fn::GetAtt": [`${id}InitialVersion`, "Version"] },
    });
    const version = resources[`${id}InitialVersion`];
    expect(version.Type).toBe("AWS::Lambda::Version");
    expect(version.Properties.FunctionName).toEqual({ Ref: id });
    const { LogGroup, ...settings } = fn.Properties.LoggingConfig;
    expect(LogGroup).toBeDefined();
    expect(Object.keys(settings).length).toBeGreaterThan(0);
    const description = JSON.stringify(version.Properties.Description);
    expect(description).toContain('{"Ref":"ControllerDigest"}');
    expect(description).toContain('{"Ref":"LogLevel"}');
    expect(description).toContain('{"Ref":"CatalogURL"}');
    expect(description).toMatch(/[a-f0-9]{12}/);
    // Resolved description with worst-case LogLevel and maxLength CatalogURL fits within Lambda Version's 256-char limit.
    const parts = version.Properties.Description["Fn::Join"][1] as unknown[];
    const worstCaseCatalog =
      "https://" + "a".repeat(maxCatalogLength - "https://".length);
    const resolved = parts
      .map((part) => {
        if (typeof part === "string") return part;
        const ref = (part as { Ref?: string }).Ref;
        if (ref === "ControllerDigest") return `sha256:${"a".repeat(64)}`;
        if (ref === "LogLevel") return "DEBUG";
        if (ref === "CatalogURL") return worstCaseCatalog;
        return String(part);
      })
      .join("");
    expect(resolved.length).toBeLessThanOrEqual(256);
  }
});

test("controller version description hash changes when config, env overrides, or log group changes", () => {
  const base = template().Resources;
  const desc = (res: Record<string, any>, id: string) =>
    JSON.stringify(res[`${id}InitialVersion`].Properties.Description);

  // Sanity: PhaseWorker has MAR_LIFECYCLE_REPLAY, MAR_BACKUP_ROLE, MAR_DEPLOYMENT_ROLE,
  // and ReplaySchedule runs once per day.
  expect(
    base.PhaseWorker.Properties.Environment.Variables.MAR_LIFECYCLE_REPLAY,
  ).toBeDefined();
  const replayRule = Object.values<any>(base).find(
    (r) => r.Type === "AWS::Events::Rule" && r.Properties.ScheduleExpression,
  );
  expect(replayRule.Properties.ScheduleExpression).toBe("rate(1 day)");

  // PhaseWorkerRole has ecs:RunTask, iam:PassRole for LifecycleSQL, s3:GetObject on initialization/*,
  // and lambda:InvokeFunction on Replay:active; ReplayRole can self-requeue.
  const workerStatements = policiesFor(
    base,
    base.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
  );
  expect(
    permits(
      workerStatements,
      "ecs:RunTask",
      "arn:aws:ecs:us-east-1:111122223333:task-definition/multi-agent-reviewer-lifecycle-sql:1",
      {
        "ecs:cluster":
          "arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-c",
      },
    ),
  ).toBe(true);
  expect(
    permits(
      workerStatements,
      "ecs:RunTask",
      "arn:aws:ecs:us-east-1:111122223333:task-definition/multi-agent-reviewer-review:1",
      {
        "ecs:cluster":
          "arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-c",
      },
    ),
  ).toBe(false);
  expect(
    permits(
      workerStatements,
      "iam:PassRole",
      "arn:aws:iam::111122223333:role/MultiAgentReviewer-LifecycleSQLTaskRole1234-abc",
      { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
    ),
  ).toBe(true);
  expect(
    permits(
      workerStatements,
      "iam:PassRole",
      "arn:aws:iam::111122223333:role/MultiAgentReviewer-LifecycleSQLExecutionRole1234-abc",
      { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
    ),
  ).toBe(true);
  const cacheBucketId = Object.keys(base).find(
    (id) =>
      id.startsWith("RecoveryCache") && base[id].Type === "AWS::S3::Bucket",
  )!;
  expect(
    permits(
      workerStatements,
      "s3:GetObject",
      `reference:${cacheBucketId}:Arn/initialization/migration-1.json`,
    ),
  ).toBe(true);
  const replayStatements = policiesFor(
    base,
    base.Replay.Properties.Role["Fn::GetAtt"][0],
  );
  expect(
    permits(
      replayStatements,
      "lambda:InvokeFunction",
      "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-Replay-abc:active",
    ),
  ).toBe(true);

  // Verify version descriptions differ across functions with distinct overrides
  // (e.g. PhaseWorker vs Replay) and contain a 12-hex config hash + CatalogURL.
  for (const id of ["ControlHTTP", "PhaseWorker", "Failure", "Replay"]) {
    expect(desc(base, id)).toMatch(/[a-f0-9]{12}/);
    expect(desc(base, id)).toContain('{"Ref":"CatalogURL"}');
  }
  expect(desc(base, "PhaseWorker")).not.toBe(desc(base, "Replay"));

  // Sensitivity: mutating timeout, env override, or logging setting changes the config hash.
  const synthWithMutation = (
    mutate: (fn: cdk.aws_lambda.CfnFunction) => void,
  ) => {
    const app = new cdk.App({
      context: JSON.parse(
        readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
      ).context,
    });
    releaseStacks(app);
    const lc = app.node.findChild("MultiAgentReviewerLifecycle") as cdk.Stack;
    const workerFn = lc.node.findChild(
      "PhaseWorker",
    ) as cdk.aws_lambda.CfnFunction;
    mutate(workerFn);
    return Template.fromStack(lc).toJSON().Resources;
  };
  const baseWorkerDesc = desc(base, "PhaseWorker");
  expect(
    desc(
      synthWithMutation((f) => {
        f.timeout = 841;
      }),
      "PhaseWorker",
    ),
  ).not.toBe(baseWorkerDesc);
  expect(
    desc(
      synthWithMutation((f) => {
        f.addPropertyOverride("Environment.Variables.MAR_BACKUP_ROLE", "other");
      }),
      "PhaseWorker",
    ),
  ).not.toBe(baseWorkerDesc);
  expect(
    desc(
      synthWithMutation((f) => {
        f.addPropertyOverride("LoggingConfig.LogGroup", "other-group");
      }),
      "PhaseWorker",
    ),
  ).not.toBe(baseWorkerDesc);
  const prevAppLogLevel = platformLogging.lambda.ApplicationLogLevel;
  platformLogging.lambda.ApplicationLogLevel = "INFO";
  try {
    expect(
      desc(
        synthWithMutation(() => {}),
        "PhaseWorker",
      ),
    ).not.toBe(baseWorkerDesc);
  } finally {
    platformLogging.lambda.ApplicationLogLevel = prevAppLogLevel;
  }
});

test("an update changes every stack, including the lifecycle stack itself", () => {
  const resources = template().Resources;
  const worker = policiesFor(
    resources,
    resources.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
  );
  for (const stack of [
    "MarAssets",
    "MultiAgentReviewer",
    "MultiAgentReviewerLifecycle",
  ]) {
    const arn = `arn:aws:cloudformation:us-east-1:111122223333:stack/${stack}/id`;
    for (const action of [
      "cloudformation:DescribeStacks",
      "cloudformation:CreateChangeSet",
      "cloudformation:ExecuteChangeSet",
    ])
      expect(permits(worker, action, arn)).toBe(true);
  }
  expect(
    permits(
      worker,
      "cloudformation:CreateChangeSet",
      "arn:aws:cloudformation:us-east-1:111122223333:stack/Other/id",
    ),
  ).toBe(false);
  const deployment = deploymentStatements();
  for (const [action, arn] of [
    [
      "states:UpdateStateMachine",
      "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle",
    ],
    [
      "lambda:UpdateFunctionCode",
      "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-PhaseWorker-abc",
    ],
    [
      "lambda:PublishVersion",
      "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-PhaseWorker-abc",
    ],
    [
      "lambda:UpdateAlias",
      "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-PhaseWorker-abc:active",
    ],
    [
      "codebuild:UpdateProject",
      "arn:aws:codebuild:us-east-1:111122223333:project/MultiAgentReviewerLifecycle",
    ],
    [
      "iam:PutRolePolicy",
      "arn:aws:iam::111122223333:role/MultiAgentReviewerLifecycle-WorkflowRole-abc",
    ],
    [
      "ssm:PutParameter",
      "arn:aws:ssm:us-east-1:111122223333:parameter/multi-agent-reviewer/lifecycle/outputs",
    ],
    [
      "events:PutRule",
      "arn:aws:events:us-east-1:111122223333:rule/MultiAgentReviewerLifecycle-ReplaySchedule-abc",
    ],
  ])
    expect({ action, allowed: permits(deployment, action, arn) }).toEqual({
      action,
      allowed: true,
    });
  // The update never reads the sign-in secrets kept beside its outputs.
  expect(
    permits(
      deployment,
      "ssm:GetParameter",
      "arn:aws:ssm:us-east-1:111122223333:parameter/multi-agent-reviewer/lifecycle/oauth",
    ),
  ).toBe(false);
});

test("the pause and check steps count reviews with the read-only history login", () => {
  const { application } = release();
  const resources = template().Resources;
  const worker = policiesFor(
    resources,
    resources.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
  );
  expect(
    permits(
      worker,
      "rds-data:ExecuteStatement",
      "arn:aws:rds:us-east-1:111122223333:cluster:multiagentreviewer-historyabc",
    ),
  ).toBe(true);
  const reader = Object.keys(application.Resources).find(
    (id) =>
      id.startsWith("HistoryReaderSecret") &&
      application.Resources[id].Type === "AWS::SecretsManager::Secret",
  )!;
  const secret =
    "arn:aws:secretsmanager:us-east-1:111122223333:secret:HistoryReaderSecret-abc";
  const stack =
    "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/id";
  expect(
    permits(worker, "secretsmanager:GetSecretValue", secret, {
      "aws:cloudformation:logical-id": reader,
      "aws:cloudformation:stack-id": stack,
    }),
  ).toBe(true);
  for (const other of Object.keys(application.Resources).filter(
    (id) =>
      id !== reader &&
      application.Resources[id].Type === "AWS::SecretsManager::Secret",
  ))
    expect(
      permits(worker, "secretsmanager:GetSecretValue", secret, {
        "aws:cloudformation:logical-id": other,
        "aws:cloudformation:stack-id": stack,
      }),
    ).toBe(false);
  const outputs = Object.values(application.Resources).find(
    (r: any) =>
      r.Type === "AWS::SSM::Parameter" &&
      r.Properties.Name === "/multi-agent-reviewer/hosted/outputs",
  ) as any;
  const value = JSON.stringify(outputs.Properties.Value);
  expect(value).toContain("historyCluster");
  expect(value).toContain("historyReaderSecret");
});

test("the update worker can read the templates it uploads for CloudFormation", () => {
  // CreateChangeSet fetches its versioned TemplateURL as the caller.
  const resources = template().Resources;
  const worker = policiesFor(
    resources,
    resources.PhaseWorker.Properties.Role["Fn::GetAtt"][0],
  );
  const cache = Object.keys(resources).find(
    (id) =>
      id.startsWith("RecoveryCache") &&
      resources[id].Type === "AWS::S3::Bucket",
  )!;
  const uploaded = `reference:${cache}:Arn/operations/0a1b2c3d/templates/assets.json`;
  for (const action of ["s3:PutObject", "s3:GetObject", "s3:GetObjectVersion"])
    expect({ action, allowed: permits(worker, action, uploaded) }).toEqual({
      action,
      allowed: true,
    });
  const sseDefault =
    resources[cache].Properties.BucketEncryption
      .ServerSideEncryptionConfiguration[0].ServerSideEncryptionByDefault;
  expect(sseDefault).toEqual({ SSEAlgorithm: "AES256" });
  const key = Object.keys(resources).find(
    (id) =>
      id.startsWith("RecoveryKey") && resources[id].Type === "AWS::KMS::Key",
  )!;
  expect(
    permits(
      resolveLegacyKey(worker, true),
      "kms:Decrypt",
      `reference:${key}:Arn`,
    ),
  ).toBe(true);
  expect(
    permits(
      resolveLegacyKey(worker, false),
      "kms:Decrypt",
      `reference:${key}:Arn`,
    ),
  ).toBe(false);
  expect(
    permits(
      worker,
      "s3:GetObject",
      `reference:${cache}:Arn/operations/0a1b2c3d/other.json`,
    ),
  ).toBe(false);
  for (const action of ["s3:ListBucket", "s3:ListBucketVersions"])
    expect({
      action,
      allowed: permits(worker, action, `reference:${cache}:Arn`),
    }).toEqual({ action, allowed: false });
});

test("the deployment role can create the application's credentials backup vault", () => {
  // The permissions CloudFormation publishes for creating and reading an
  // AWS::Backup::BackupVault. The policy, notification and lock settings it
  // can also write are left out: this vault sets none of them.
  const deployment = deploymentStatements();
  const vaults = "arn:aws:backup:us-east-1:111122223333:backup-vault:";
  for (const action of [
    "backup:CreateBackupVault",
    "backup:DescribeBackupVault",
    "backup:GetBackupVaultAccessPolicy",
    "backup:GetBackupVaultNotifications",
    "backup:TagResource",
    "backup:ListTags",
  ]) {
    expect({
      action,
      allowed: permits(
        deployment,
        action,
        `${vaults}mar-auth-0a1b2c3d-1111-2222-3333-444455556666`,
      ),
    }).toEqual({ action, allowed: true });
    expect(permits(deployment, action, `${vaults}other`)).toBe(false);
  }
  for (const action of ["backup-storage:Mount", "backup-storage:MountCapsule"])
    expect({ action, allowed: permits(deployment, action, "*") }).toEqual({
      action,
      allowed: true,
    });
  const key =
    "arn:aws:kms:us-east-1:111122223333:key/11111111-2222-3333-4444-555555555555";
  expect(permits(deployment, "kms:DescribeKey", key)).toBe(true);
  for (const action of [
    "kms:CreateGrant",
    "kms:GenerateDataKey",
    "kms:Decrypt",
    "kms:RetireGrant",
  ]) {
    const via = (service?: string) =>
      permits(
        deployment,
        action,
        key,
        service ? { "kms:ViaService": service } : {},
      );
    expect({ action, allowed: via("backup.us-east-1.amazonaws.com") }).toEqual({
      action,
      allowed: true,
    });
    expect(via("s3.us-east-1.amazonaws.com")).toBe(false);
    expect(via()).toBe(false);
  }
});

const generatedBucket = "marassets-artifacts82dd59a1-7o4rcrfjwqk0";
const assetsVaultName = (
  assets: any,
  vaultId: string,
  bucket = generatedBucket,
) =>
  literal(assets.Resources[vaultId].Properties.BackupVaultName, {
    [assets.Outputs.Bucket.Value.Ref]: bucket,
  });

test("retains the review-file backup vault and backup cleanup permissions", () => {
  const { assets } = release();
  const [vaultId] = assets.Outputs.ReviewBackupVaultName.Value["Fn::GetAtt"];
  const vault = assets.Resources[vaultId];
  const vaultName = assetsVaultName(assets, vaultId);
  expect({
    ...vault,
    Properties: {
      ...vault.Properties,
      BackupVaultName: vaultName,
    },
  }).toEqual({
    Type: "AWS::Backup::BackupVault",
    DeletionPolicy: "Retain",
    UpdateReplacePolicy: "Retain",
    Properties: {
      BackupVaultName: "mar-auth-s3-7o4rcrfjwqk0",
      BackupVaultTags: { Purpose: "MAR review files" },
    },
  });
  expect(vaultName).toMatch(/^[a-zA-Z0-9_-]{2,50}$/);
  const replacementBucket = "marassets-artifacts82dd59a1-4ukiglzx4ptw";
  expect(assetsVaultName(assets, vaultId, replacementBucket)).toBe(
    "mar-auth-s3-4ukiglzx4ptw",
  );
  expect(assets.Outputs.ReviewBackupVaultName.Value).toEqual({
    "Fn::GetAtt": [vaultId, "BackupVaultName"],
  });
  for (const [type, action, id] of [
    ["backup-plan", "DeleteBackupPlan", "0a1b2c3d-1111-2222-3333-444455556666"],
    [
      "backup-plan",
      "DeleteBackupSelection",
      "0a1b2c3d-1111-2222-3333-444455556666",
    ],
  ]) {
    expect(
      permits(
        deploymentStatements(),
        `backup:${action}`,
        `arn:aws:backup:us-east-1:111122223333:${type}:${id}`,
      ),
    ).toBe(true);
  }
});

test("the deployment role can read every setting CloudFormation reads when it updates the login table", () => {
  // The read permissions CloudFormation publishes for AWS::DynamoDB::Table.
  const deployment = deploymentStatements();
  const tables = "arn:aws:dynamodb:us-east-1:111122223333:table/";
  for (const action of [
    "dynamodb:DescribeTable",
    "dynamodb:DescribeContinuousBackups",
    "dynamodb:DescribeTimeToLive",
    "dynamodb:DescribeContributorInsights",
    "dynamodb:DescribeKinesisStreamingDestination",
    "dynamodb:GetResourcePolicy",
    "dynamodb:ListTagsOfResource",
  ]) {
    expect({
      action,
      allowed: permits(
        deployment,
        action,
        `${tables}MultiAgentReviewer-ManagementAuth4C693EE5-H8FQ91XKZDDU`,
      ),
    }).toEqual({ action, allowed: true });
    expect(permits(deployment, action, `${tables}Other`)).toBe(false);
  }
});

test("the deployment role reaches resources under the names CloudFormation gives them", () => {
  // Names observed in an installation. Reading each through the role, as
  // CloudFormation does to resolve an attribute, was refused before these
  // grants: the update functions read the pre-update vault's name, and the
  // stack name is shortened in long generated names.
  const deployment = deploymentStatements();
  const resources = template().Resources;
  const only = (type: string) => {
    const ids = Object.keys(resources).filter(
      (id) => resources[id].Type === type,
    );
    expect({ type, count: ids.length }).toEqual({ type, count: 1 });
    return ids[0];
  };
  const vaultIds = Object.keys(resources)
    .filter((id) => resources[id].Type === "AWS::Backup::BackupVault")
    .sort();
  expect(vaultIds).toHaveLength(2);
  const region = "us-east-1:111122223333";
  const cases: { arn: string; actions: string[]; unrelated: string }[] = [
    {
      // This stack's own legacy and V2 pre-update vaults, and no other pre-update vault.
      arn: `reference:${vaultIds[0]}:BackupVaultArn`,
      actions: [
        "backup:DescribeBackupVault",
        "backup:GetBackupVaultAccessPolicy",
        "backup:GetBackupVaultNotifications",
        "backup:ListTags",
        "backup:TagResource",
        "backup:UntagResource",
      ],
      unrelated: `arn:aws:backup:${region}:backup-vault:mar-preupdate-4bdb3220-e0a8-11f1-aec3-0e928ef0d7c3`,
    },
    {
      arn: `arn:aws:backup:${region}:backup-vault:mar-preupd-4bdb3220-e0a8-11f1-aec3-0e928ef0d7c3`,
      actions: [
        "backup:CreateBackupVault",
        "backup:DescribeBackupVault",
        "backup:GetBackupVaultAccessPolicy",
        "backup:GetBackupVaultNotifications",
        "backup:ListTags",
        "backup:TagResource",
        "backup:UntagResource",
      ],
      unrelated: `arn:aws:backup:${region}:backup-vault:mar-other-4bdb3220-e0a8-11f1-aec3-0e928ef0d7c3`,
    },
    {
      arn: `arn:aws:events:${region}:rule/MultiAgentReviewerLifecyc-NativeExecutionReceipts01-82udJAIEvDBE`,
      actions: [
        "events:DescribeRule",
        "events:PutRule",
        "events:PutTargets",
        "events:RemoveTargets",
        "events:TagResource",
        "events:UntagResource",
      ],
      unrelated: `arn:aws:events:${region}:rule/MultiAgentReviewerLifecycOther-Rule`,
    },
    {
      // The role's own overflow policy: a release must be able to change it.
      arn: "arn:aws:iam::111122223333:policy/MultiAgentReviewerLifecycle-DeploymentRoleOverflowPolicy1939BF90E-qtke8Sk2QkFx",
      actions: [
        "iam:GetPolicy",
        "iam:GetPolicyVersion",
        "iam:ListPolicyVersions",
        "iam:ListEntitiesForPolicy",
        "iam:CreatePolicyVersion",
        "iam:DeletePolicyVersion",
      ],
      // Only this role's overflow policies, not every policy of the stack.
      unrelated:
        "arn:aws:iam::111122223333:policy/MultiAgentReviewerLifecycle-OtherPolicy1A2B3C4D-AbCdEfGhIjKl",
    },
    {
      arn: `arn:aws:ssm:${region}:parameter/multi-agent-reviewer/lifecycle/cache`,
      actions: ["ssm:ListTagsForResource"],
      unrelated: `arn:aws:ssm:${region}:parameter/other/cache`,
    },
    {
      arn: `arn:aws:rds:${region}:subgrp:multiagentreviewer-historysubnetsd7de45d5-uo9ofrso9dvr`,
      actions: [
        "rds:ListTagsForResource",
        "rds:AddTagsToResource",
        "rds:RemoveTagsFromResource",
      ],
      unrelated: `arn:aws:rds:${region}:subgrp:other`,
    },
    {
      arn: `arn:aws:lambda:${region}:function:MultiAgentReviewerLifecyc-PhaseWorker0A1B2C3D-AbCdEfGhIjKl`,
      actions: ["lambda:GetFunction", "lambda:UpdateFunctionCode"],
      unrelated: `arn:aws:lambda:${region}:function:MultiAgentReviewerLifecycOther-Worker`,
    },
    {
      arn: `arn:aws:logs:${region}:log-group:MultiAgentReviewerLifecyc-BuildLogs0A1B2C3D-AbCdEfGhIjKl`,
      actions: ["logs:PutRetentionPolicy"],
      unrelated: `arn:aws:logs:${region}:log-group:MultiAgentReviewerLifecycOther-Logs`,
    },
    {
      arn: "arn:aws:iam::111122223333:role/MultiAgentReviewerLifecyc-PhaseWorkerRole8D1F0A2B-LF2Eh6PoJ8TP",
      actions: ["iam:UpdateRole", "iam:UpdateRoleDescription"],
      unrelated: "arn:aws:iam::111122223333:role/OtherApplication-Role",
    },
  ];
  for (const { arn, actions: required, unrelated } of cases)
    for (const action of required) {
      expect({ action, allowed: permits(deployment, action, arn) }).toEqual({
        action,
        allowed: true,
      });
      expect({
        action,
        unrelated,
        allowed: permits(deployment, action, unrelated),
      }).toEqual({ action, unrelated, allowed: false });
    }
  for (const action of ["backup:DeleteBackupVault", "backup:CreateBackupVault"])
    expect(permits(deployment, action, cases[0].arn)).toBe(false);
  const subnets = cases.find(({ arn }) => arn.includes(":subgrp:"))!.arn;
  for (const action of [
    "rds:DeleteDBSubnetGroup",
    "rds:ModifyDBSubnetGroup",
    "rds:ModifyDBCluster",
    "rds:ModifyDBInstance",
  ])
    expect(permits(deployment, action, subnets)).toBe(false);

  // The installation key is read in place, never changed.
  const key = `reference:${only("AWS::KMS::Key")}:Arn`;
  for (const action of [
    "kms:GetKeyPolicy",
    "kms:GetKeyRotationStatus",
    "kms:ListResourceTags",
  ]) {
    expect({
      action,
      allowed: permits(resolveLegacyKey(deployment, true), action, key),
    }).toEqual({
      action,
      allowed: true,
    });
    expect(permits(resolveLegacyKey(deployment, false), action, key)).toBe(
      false,
    );
  }
  for (const action of [
    "kms:PutKeyPolicy",
    "kms:TagResource",
    "kms:UntagResource",
    "kms:DisableKey",
    "kms:ScheduleKeyDeletion",
  ])
    expect(permits(resolveLegacyKey(deployment, true), action, key)).toBe(
      false,
    );

  // Stack-tag updates reach the rest of the application network and its
  // event source mappings, and only resources tagged with the application.
  const owned = {
    "aws:cloudformation:stack-id":
      "arn:aws:cloudformation:us-east-1:111122223333:stack/MultiAgentReviewer/99e44ec0-e0a8-11f1-9348-0affce9b68d1",
  };
  const foreign = {
    "aws:cloudformation:stack-id": owned["aws:cloudformation:stack-id"].replace(
      "MultiAgentReviewer/",
      "OtherApplication/",
    ),
  };
  for (const part of [
    "subnet/subnet-02231dde277d1b8ae",
    "route-table/rtb-0068b740ab0907ddb",
    "internet-gateway/igw-031d8cdc1b14df10c",
    "vpc-endpoint/vpce-0d387f302308d5ded",
  ]) {
    const arn = `arn:aws:ec2:${region}:${part}`;
    for (const action of ["ec2:CreateTags", "ec2:DeleteTags"]) {
      expect({
        part,
        action,
        allowed: permits(deployment, action, arn, owned),
      }).toEqual({ part, action, allowed: true });
      expect(permits(deployment, action, arn)).toBe(false);
      expect(permits(deployment, action, arn, foreign)).toBe(false);
    }
  }
  expect(
    permits(
      deployment,
      "ec2:DeleteSubnet",
      `arn:aws:ec2:${region}:subnet/subnet-02231dde277d1b8ae`,
      owned,
    ),
  ).toBe(false);
  const group = `arn:aws:ec2:${region}:security-group/sg-04177bddb9b82ac35`;
  for (const action of [
    "ec2:UpdateSecurityGroupRuleDescriptionsIngress",
    "ec2:UpdateSecurityGroupRuleDescriptionsEgress",
  ]) {
    expect({
      action,
      allowed: permits(deployment, action, group, owned),
    }).toEqual({ action, allowed: true });
    expect(permits(deployment, action, group)).toBe(false);
    expect(permits(deployment, action, group, foreign)).toBe(false);
  }
  const mapping = `arn:aws:lambda:${region}:event-source-mapping:5089ebd8-9b1d-401d-8d45-e32eb708c976`;
  for (const action of [
    "lambda:ListTags",
    "lambda:TagResource",
    "lambda:UntagResource",
  ]) {
    expect({
      action,
      allowed: permits(deployment, action, mapping, owned),
    }).toEqual({ action, allowed: true });
    expect(permits(deployment, action, mapping)).toBe(false);
    expect(permits(deployment, action, mapping, foreign)).toBe(false);
  }
  // A new mapping is tagged as it is created, before it carries any tag.
  const requested = "aws:RequestTag/aws:cloudformation:stack-id";
  expect(
    permits(deployment, "lambda:TagResource", mapping, {
      [requested]: owned["aws:cloudformation:stack-id"],
    }),
  ).toBe(true);
  expect(
    permits(deployment, "lambda:TagResource", mapping, {
      [requested]: foreign["aws:cloudformation:stack-id"],
    }),
  ).toBe(false);
  // Resource policies still cannot be created or modified; only deletion is
  // allowed so the bridge release can remove legacy resource policies.
  expect(permits(deployment, "logs:PutResourcePolicy", "*")).toBe(false);
  expect(permits(deployment, "logs:DeleteResourcePolicy", "*")).toBe(true);
});

test("settings have point-in-time recovery and saved CLI credentials are backed up daily for 30 days", () => {
  const { application } = release();
  const resources = application.Resources;
  const auth = Object.entries(resources).find(
    ([id, r]: any) =>
      id.startsWith("ManagementAuth") && r.Type === "AWS::DynamoDB::Table",
  )![1] as any;
  expect(auth.Properties.PointInTimeRecoverySpecification).toEqual({
    PointInTimeRecoveryEnabled: true,
  });
  const plans = Object.values(resources).filter(
    (r: any) => r.Type === "AWS::Backup::BackupPlan",
  ) as any[];
  expect(plans).toHaveLength(1);
  const [credentialPlan] = plans;
  const rules = credentialPlan.Properties.BackupPlan.BackupPlanRule;
  expect(rules).toHaveLength(1);
  expect(rules[0].Lifecycle).toEqual({ DeleteAfterDays: 30 });
  expect(rules[0].ScheduleExpression).toBe("cron(0 5 * * ? *)");
  const vault = resources[rules[0].TargetBackupVault["Fn::GetAtt"][0]];
  expect(vault.DeletionPolicy).toBe("Retain");
  const selections = Object.values(resources).filter(
    (r: any) => r.Type === "AWS::Backup::BackupSelection",
  ) as any[];
  expect(selections).toHaveLength(1);
  const [selection] = selections;
  const fs = Object.keys(resources).find(
    (id) =>
      id.startsWith("AuthFs") && resources[id].Type === "AWS::EFS::FileSystem",
  )!;
  expect(
    JSON.stringify(selection.Properties.BackupSelection.Resources),
  ).toContain(fs);
  expect(
    Object.values(resources).some(
      (r: any) =>
        r.Type === "AWS::ECS::TaskDefinition" &&
        JSON.stringify(r.Properties.ContainerDefinitions).includes(
          "lifecycle-efs",
        ),
    ),
  ).toBe(false);
});

test("Pause and the Failure function can list, describe and stop only review-cluster tasks", () => {
  const { application, lifecycle } = release();
  const clusterId = Object.keys(application.Resources).find(
    (id) => application.Resources[id].Type === "AWS::ECS::Cluster",
  )!;
  // The application cluster's CloudFormation-generated name and a task in it.
  const cluster = `arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-${clusterId}-fixture`;
  const task = `arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-${clusterId}-fixture/0f0e0d0c0b0a0908`;
  const foreignTasks = [
    "arn:aws:ecs:us-east-1:111122223333:task/OtherCluster/0f0e0d0c0b0a0908",
    task.replace("111122223333", "999999999999"),
  ];
  for (const mode of ["lifecycle-worker", "lifecycle-failure"]) {
    const fn = Object.values(lifecycle.Resources).find(
      (r: any) =>
        r.Type === "AWS::Lambda::Function" &&
        r.Properties.Environment?.Variables?.MAR_HANDLER_MODE === mode,
    ) as any;
    expect(fn).toBeDefined();
    const statements = policiesFor(
      lifecycle.Resources,
      fn.Properties.Role["Fn::GetAtt"][0],
    );
    expect(
      permits(statements, "ecs:ListTasks", "*", { "ecs:cluster": cluster }),
    ).toBe(true);
    // Account and cluster name are each enforced on their own.
    for (const other of [
      "arn:aws:ecs:us-east-1:111122223333:cluster/OtherCluster",
      cluster.replace("111122223333", "999999999999"),
    ])
      expect(
        permits(statements, "ecs:ListTasks", "*", { "ecs:cluster": other }),
      ).toBe(false);
    for (const action of ["ecs:DescribeTasks", "ecs:StopTask"])
      expect(permits(statements, action, task)).toBe(true);
    for (const foreign of foreignTasks)
      expect(permits(statements, "ecs:StopTask", foreign)).toBe(false);
    // The review cluster's name comes from the application's hosted outputs.
    expect(
      permits(
        statements,
        "ssm:GetParameter",
        "arn:aws:ssm:us-east-1:111122223333:parameter/multi-agent-reviewer/hosted/outputs",
      ),
    ).toBe(true);
  }
});

test("the artifacts bucket keeps Object Lock enabled without default retention and expires transient prefixes", () => {
  const { assets, application } = release();
  expect(assets.Outputs.Bucket.Value).toEqual({ Ref: "Artifacts82DD59A1" });
  expect(assets.Resources.Artifacts82DD59A1).toEqual({
    Type: "AWS::S3::Bucket",
    DeletionPolicy: "Retain",
    UpdateReplacePolicy: "Retain",
    Properties: {
      BucketEncryption: {
        ServerSideEncryptionConfiguration: [
          { ServerSideEncryptionByDefault: { SSEAlgorithm: "AES256" } },
        ],
      },
      ObjectLockEnabled: true,
      OwnershipControls: {
        Rules: [{ ObjectOwnership: "BucketOwnerEnforced" }],
      },
      PublicAccessBlockConfiguration: {
        BlockPublicAcls: true,
        IgnorePublicAcls: true,
        BlockPublicPolicy: true,
        RestrictPublicBuckets: true,
      },
      VersioningConfiguration: { Status: "Enabled" },
      LifecycleConfiguration: {
        Rules: [
          {
            Id: "ExpireCodeSnapshots",
            Status: "Enabled",
            Prefix: "snapshots/",
            ExpirationInDays: 14,
            NoncurrentVersionExpiration: { NoncurrentDays: 1 },
          },
          {
            Id: "RemoveExpiredSnapshotDeleteMarkers",
            Status: "Enabled",
            Prefix: "snapshots/",
            ExpiredObjectDeleteMarker: true,
          },
          {
            Id: "ExpireStatusQueue",
            Status: "Enabled",
            Prefix: "status-queue/",
            ExpirationInDays: 14,
            NoncurrentVersionExpiration: { NoncurrentDays: 1 },
          },
          {
            Id: "RemoveExpiredStatusQueueDeleteMarkers",
            Status: "Enabled",
            Prefix: "status-queue/",
            ExpiredObjectDeleteMarker: true,
          },
          {
            Id: "ExpireReleaseTemplates",
            Status: "Enabled",
            Prefix: "releases/",
            ExpirationInDays: 30,
            NoncurrentVersionExpiration: { NoncurrentDays: 7 },
          },
          {
            Id: "RemoveExpiredReleaseDeleteMarkers",
            Status: "Enabled",
            Prefix: "releases/",
            ExpiredObjectDeleteMarker: true,
          },
        ],
      },
    },
  });
  const ecrRepos = Object.values<any>(assets.Resources).filter(
    (r) => r.Type === "AWS::ECR::Repository",
  );
  expect(ecrRepos).toHaveLength(1);
  expect(
    JSON.parse(ecrRepos[0].Properties.LifecyclePolicy.LifecyclePolicyText),
  ).toEqual({
    rules: [
      {
        rulePriority: 1,
        selection: {
          tagStatus: "untagged",
          countType: "imageCountMoreThan",
          countNumber: 1,
        },
        action: { type: "expire" },
      },
    ],
  });
  expect(assets.Resources.ArtifactsNotificationsD4332B5E).toMatchObject({
    Type: "Custom::S3BucketNotifications",
    Properties: {
      BucketName: { Ref: "Artifacts82DD59A1" },
      NotificationConfiguration: { EventBridgeConfiguration: {} },
    },
  });
  expect(Buffer.byteLength(JSON.stringify(application))).toBeLessThan(
    1_000_000,
  );
});

test("ReviewRetention and per-object Object Lock grants are completely removed from the application", () => {
  const { application } = release();
  const resources = application.Resources;
  expect(
    Object.keys(resources).filter((id) => id.startsWith("ReviewRetention")),
  ).toEqual([]);
  expect(
    Object.values<any>(resources).filter(
      (r) => r.Type === "Custom::ReviewRetentionCutoff",
    ),
  ).toEqual([]);
  for (const [id, role] of Object.entries<any>(resources)) {
    if (role.Type !== "AWS::IAM::Role") continue;
    const inline = (role.Properties.Policies ?? []).flatMap(
      (p: any) => p.PolicyDocument.Statement,
    );
    const grants = [...inline, ...policiesFor(resources, id)].filter((s) =>
      actions(s).includes("s3:PutObjectRetention"),
    );
    expect(grants).toEqual([]);
  }
  const raw = JSON.stringify(application);
  expect(raw).not.toContain("MAR_SHORT_RETENTION_PREFIX");
  expect(raw).not.toContain("MAR_REVIEW_RETENTION_ACTIVATED");
  const [policy] = Object.entries<any>(resources).filter(([id]) =>
    id.startsWith("ArtifactsPolicy"),
  );
  expect(
    policy[1].Properties.PolicyDocument.Statement.map((s: any) => s.Sid),
  ).toEqual(["DenyInsecureTransport", "DenyArtifactDeletion"]);
});

test("lifecycle stack emits baseline CloudWatch alarms without SNS or explicit alarmName", () => {
  const { lifecycle } = release();
  const alarms = Object.entries<any>(lifecycle.Resources).filter(
    ([, r]) => r.Type === "AWS::CloudWatch::Alarm",
  );
  expect(alarms.map(([id]) => id.replace(/[A-F0-9]{8}$/, "")).sort()).toEqual([
    "AlarmWorkflowFailed",
  ]);
  for (const [, alarm] of alarms) {
    expect(alarm.Properties.AlarmName).toBeUndefined();
    expect(alarm.Properties.AlarmActions).toBeUndefined();
    expect(alarm.Properties.OKActions).toBeUndefined();
    expect(alarm.Properties.InsufficientDataActions).toBeUndefined();
    expect(alarm.Properties.EvaluationPeriods).toBe(1);
    expect(alarm.Properties.Threshold).toBe(1);
    expect(alarm.Properties.TreatMissingData).toBe("notBreaching");
  }
  expect(
    Object.values<any>(lifecycle.Resources).filter((r) =>
      r.Type.startsWith("AWS::SNS::"),
    ),
  ).toEqual([]);
});

test("functionUrlConcurrencyCap optionally caps ControlHTTP without setting ReservedConcurrentExecutions by default", () => {
  const { lifecycle: baseline } = release();
  expect(
    baseline.Resources.ControlHTTP.Properties.ReservedConcurrentExecutions,
  ).toBeUndefined();

  const cdkContext = JSON.parse(
    readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
  ).context;
  const app = new cdk.App({
    context: { ...cdkContext, functionUrlConcurrencyCap: "10" },
  });
  releaseStacks(app);
  const capped = Template.fromStack(
    app.node.findChild("MultiAgentReviewerLifecycle") as cdk.Stack,
  ).toJSON();
  expect(
    capped.Resources.ControlHTTP.Properties.ReservedConcurrentExecutions,
  ).toBe(10);

  for (const invalid of ["0", "-1", "1.5", "abc", "", true, null]) {
    const badApp = new cdk.App({
      context: { ...cdkContext, functionUrlConcurrencyCap: invalid },
    });
    expect(() => releaseStacks(badApp)).toThrow(
      "functionUrlConcurrencyCap must be a positive integer",
    );
  }
});
