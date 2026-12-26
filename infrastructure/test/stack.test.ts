import * as cdk from "aws-cdk-lib";
import { Match, Template } from "aws-cdk-lib/assertions";
import {
  DROPPED_CAPABILITIES,
  KEPT_CAPABILITIES,
  ReviewerStack,
  IMAGE_TARGETS,
  ImageTarget,
} from "../lib/stack";
import { imageParameter, releaseStacks } from "../lib/release";
import jsonata from "jsonata";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

// Synthesize with the context release synthesis reads from cdk.json, so the
// asserted IAM documents are the shipped (minimized) ones.
const shippedContext = JSON.parse(
  readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
).context as Record<string, unknown>;

function shippedApp(): cdk.App {
  return new cdk.App({ context: shippedContext });
}

const releaseImages = {
  imageRepositoryName: "mar-images",
  imageDigests: Object.fromEntries(
    IMAGE_TARGETS.map((target) => [target, `sha256:${"a".repeat(64)}`]),
  ) as Record<ImageTarget, string>,
};
const completionTestImages = {
  ...releaseImages,
  imageRepositoryName: "marassets-images2d38c313-9bbqcxrwvtjx",
  imageDigests: Object.fromEntries(
    IMAGE_TARGETS.map((target, index) => [
      target,
      `sha256:${(index + 1).toString(16).repeat(64)}`,
    ]),
  ) as Record<ImageTarget, string>,
};

let defaultTemplateJson: ReturnType<Template["toJSON"]> | undefined;

function synth(): Template {
  if (defaultTemplateJson === undefined) {
    const app = shippedApp();
    const stack = new ReviewerStack(app, "Test", {
      ...releaseImages,
      env: { account: "333344445555", region: "us-east-1" },
      githubAppId: 4697897,
      githubInstallationId: 156094796,
      githubPrivateKeyParameterName:
        "/multi-agent-reviewer/github-app/conn-castle/private-key",
      artifactBucketName: "mar-v3-development-artifacts-333344445555",
    });
    defaultTemplateJson = Template.fromStack(stack).toJSON();
  }
  return Template.fromJSON(structuredClone(defaultTemplateJson));
}

function codexStageTask(states: Record<string, any>, name: string): any {
  const state = states[name];
  if (state.Type !== "Choice") return state;
  const route = state.Choices.find((item: any) =>
    item.Condition.endsWith("= 'codex' %}"),
  );
  if (!route) throw new Error(`No Codex stage route in ${name}`);
  return states[route.Next];
}

test("webhook operational logs remain available for 30 days", () => {
  const resources = synth().toJSON().Resources;
  const webhookLogs = Object.entries(resources).filter(
    ([id, resource]) =>
      id.startsWith("WebhookLogs") &&
      (resource as any).Type === "AWS::Logs::LogGroup",
  );
  expect(webhookLogs).toHaveLength(1);
  expect((webhookLogs[0][1] as any).Properties.RetentionInDays).toBe(30);
});

test("review task starts refresh canonical Checks across every stage without task-side reporting", async () => {
  const template = synthCanary();
  const rules = template.findResources("AWS::Events::Rule");
  const started = Object.entries(rules).find(([id]) =>
    id.startsWith("ReviewStatusTaskStarted"),
  )![1].Properties;
  expect(started.EventPattern.source).toEqual(["aws.ecs"]);
  expect(started.EventPattern["detail-type"]).toEqual([
    "ECS Task State Change",
  ]);
  expect(started.EventPattern.detail.lastStatus).toEqual(["RUNNING"]);
  expect(started.EventPattern.detail.desiredStatus).toEqual(["RUNNING"]);
  expect(started.EventPattern.detail.clusterArn).toHaveLength(1);
  const groups = JSON.stringify(started.EventPattern.detail.group);
  expect(groups).toContain("ReviewMachine");
  expect(groups).toContain("ResumeCanaryMachine");
  expect(groups).not.toContain("FixtureMachine");
  expect(groups).not.toContain("Connection");
  expect(started.EventPattern.detail.group).toHaveLength(2);
  for (const group of started.EventPattern.detail.group)
    expect(Object.keys(group)).toEqual(["prefix"]);
  const target = started.Targets[0];
  const queueId = Object.keys(template.findResources("AWS::SQS::Queue")).find(
    (id) => /^ReviewStatusQueue[A-F0-9]{8}$/.test(id),
  )!;
  expect(target.Arn).toEqual({ "Fn::GetAtt": [queueId, "Arn"] });
  expect(target.SqsParameters).toEqual({ MessageGroupId: "review-status" });
  expect(Object.values(target.InputTransformer.InputPathsMap)).toEqual(
    expect.arrayContaining(["$.detail.group", "$.id"]),
  );
  const execution =
    "arn:aws:states:us-east-1:333344445555:execution:review:run";
  let transformed = target.InputTransformer.InputTemplate;
  for (const [key, path] of Object.entries(
    target.InputTransformer.InputPathsMap,
  ))
    transformed = transformed.replace(
      `<${key}>`,
      JSON.stringify(path === "$.id" ? "event-1" : execution),
    );
  expect(JSON.parse(transformed)).toEqual({
    version: 1,
    kind: "refresh",
    event_id: "event-1",
    event: { execution_arn: execution },
  });
  expect(target.RetryPolicy).toEqual({
    MaximumRetryAttempts: 3,
    MaximumEventAgeInSeconds: 3600,
  });

  const commands = new Set<string>();
  for (const machine of Object.values(
    template.findResources("AWS::StepFunctions::StateMachine"),
  )) {
    const definition = JSON.parse(binding(machine.Properties.DefinitionString));
    walkStates(definition, (_name, state) => {
      if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") return;
      const args = state.Arguments as any;
      expect(args.Group).toBe("{% $states.context.Execution.Id %}");
      const request = args.Overrides.ContainerOverrides[0].Environment.find(
        (env: any) => env.Name === "MAR_CLOUD_REQUEST",
      );
      expect(request).toBeDefined();
      commands.add(JSON.stringify(args.TaskDefinition));
    });
  }
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  for (const prefix of [
    "PrepareTask",
    "ExtractTask",
    "NormalizeTask",
    "FinalizeTask",
    "CodexReviewTask",
    "ClaudeReviewTask",
    "AntigravityReviewTask",
    "GrokReviewTask",
    "MuseReviewTask",
  ]) {
    const id = Object.keys(tasks).find((id) => id.startsWith(prefix))!;
    expect(id).toBeDefined();
    expect([...commands].some((value) => value.includes(id))).toBe(true);
  }
});

test("release parameters match required installer inputs and the optional catalog setting", () => {
  // Mirrors releaseParameters in internal/install/install_test.go;
  // install.DecodeBundle refuses a release template missing any of these.
  const installerParameters = [
    "ReleaseID",
    "ArtifactsBucket",
    "ImageRepositoryName",
    "TrustedDigest",
    "CodexDigest",
    "ClaudeDigest",
    "AntigravityDigest",
    "GrokDigest",
    "MuseDigest",
    "WebhookDigest",
    "ReviewStatusDigest",
    "ManagementDigest",
    "GitHubAppId",
    "GitHubInstallationId",
  ].sort();
  const template = Template.fromStack(
    releaseStacks(shippedApp()).reviewer,
  ).toJSON();
  expect(
    Object.entries(template.Parameters)
      .filter(([, p]: any) => !p.Type.startsWith("AWS::SSM::Parameter::Value"))
      .map(([k]) => k)
      .sort(),
  ).toEqual(
    [
      ...installerParameters,
      "CatalogURL",
      "HistoryDeletionProtection",
      "LogLevel",
    ].sort(),
  );
  const bindings = Object.values(template.Parameters).filter((p: any) =>
    p.Type.startsWith("AWS::SSM::Parameter::Value"),
  ) as any[];
  expect(bindings.map((p) => p.Default).sort()).toEqual(
    ["cache", "key", "replay", "url"].map(
      (k) => "/multi-agent-reviewer/lifecycle/" + k,
    ),
  );
});

test("release templates need no development account or local Docker assets", () => {
  const stacks = releaseStacks(shippedApp());
  const template = Template.fromStack(stacks.reviewer).toJSON();
  for (const serialized of [
    JSON.stringify(template),
    JSON.stringify(Template.fromStack(stacks.assets).toJSON()),
  ]) {
    for (const forbidden of [
      "333344445555",
      "mar-v3-development",
      "hnb659fds",
      "aws:asset:path",
    ]) {
      expect(serialized).not.toContain(forbidden);
    }
  }
  expect(template.Parameters.GitHubAppId.Default).toBe(0);
  expect(template.Parameters.GitHubInstallationId.Default).toBe(0);
  let webhookUrls = 0;
  let webhookPermissions = 0;
  for (const [id, resource] of Object.entries(template.Resources) as Array<
    [
      string,
      {
        Type: string;
        Condition?: string;
      },
    ]
  >) {
    if (!id.startsWith("Webhook")) continue;
    if (resource.Type === "AWS::Lambda::Url") {
      expect(resource.Condition).toBeUndefined();
      webhookUrls++;
    }
    if (resource.Type === "AWS::Lambda::Permission") {
      expect(resource.Condition).toBeUndefined();
      webhookPermissions++;
    }
  }
  expect(webhookUrls).toBeGreaterThan(0);
  expect(webhookPermissions).toBeGreaterThan(0);
  const assets = Template.fromStack(stacks.assets);
  assets.resourceCountIs("AWS::S3::Bucket", 1);
  assets.resourceCountIs("AWS::ECR::Repository", 1);
  assets.hasResourceProperties("AWS::S3::Bucket", {
    VersioningConfiguration: { Status: "Enabled" },
    BucketEncryption: {
      ServerSideEncryptionConfiguration: [
        { ServerSideEncryptionByDefault: { SSEAlgorithm: "AES256" } },
      ],
    },
    PublicAccessBlockConfiguration: {
      BlockPublicAcls: true,
      BlockPublicPolicy: true,
      IgnorePublicAcls: true,
      RestrictPublicBuckets: true,
    },
    OwnershipControls: {
      Rules: [{ ObjectOwnership: "BucketOwnerEnforced" }],
    },
  });
  assets.hasResourceProperties("AWS::ECR::Repository", {
    ImageScanningConfiguration: { ScanOnPush: true },
  });
  // Artifacts and release images outlive the asset stack.
  for (const type of ["AWS::S3::Bucket", "AWS::ECR::Repository"]) {
    for (const resource of Object.values(assets.findResources(type))) {
      expect(resource.DeletionPolicy).toBe("Retain");
      expect(resource.UpdateReplacePolicy).toBe("Retain");
    }
  }
  assets.hasResourceProperties("AWS::ECR::Repository", {
    ImageTagMutability: "IMMUTABLE",
    RepositoryPolicyText: {
      Statement: [
        Match.objectLike({
          Effect: "Allow",
          Principal: { Service: "lambda.amazonaws.com" },
          Action: ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"],
          Condition: {
            ArnLike: {
              "aws:SourceArn": {
                "Fn::Join": [
                  "",
                  [
                    "arn:",
                    { Ref: "AWS::Partition" },
                    ":lambda:",
                    { Ref: "AWS::Region" },
                    ":",
                    { Ref: "AWS::AccountId" },
                    ":function:*",
                  ],
                ],
              },
            },
          },
        }),
      ],
    },
  });
});

test("release GitHub ID parameters remain CloudFormation references in runtime environment", () => {
  const { reviewer } = releaseStacks(shippedApp());
  const template = Template.fromStack(reviewer).toJSON();
  const appIds: unknown[] = [];
  const installationIds: unknown[] = [];
  const visit = (node: unknown) => {
    if (!node || typeof node !== "object") return;
    if (Array.isArray(node)) {
      for (const item of node) {
        if (
          item &&
          typeof item === "object" &&
          "Name" in item &&
          "Value" in item
        ) {
          const env = item as { Name: string; Value: unknown };
          if (env.Name === "MAR_GITHUB_APP_ID") appIds.push(env.Value);
          if (env.Name === "MAR_GITHUB_INSTALLATION_ID")
            installationIds.push(env.Value);
        }
        visit(item);
      }
      return;
    }
    const rec = node as Record<string, unknown>;
    if (rec.MAR_GITHUB_APP_ID !== undefined) appIds.push(rec.MAR_GITHUB_APP_ID);
    if (rec.MAR_GITHUB_INSTALLATION_ID !== undefined)
      installationIds.push(rec.MAR_GITHUB_INSTALLATION_ID);
    for (const value of Object.values(rec)) visit(value);
  };
  visit(template.Resources);
  expect(appIds.length).toBeGreaterThan(0);
  expect(installationIds.length).toBeGreaterThan(0);
  for (const value of appIds) {
    expect(value).toEqual({ Ref: "GitHubAppId" });
  }
  for (const value of installationIds) {
    expect(value).toEqual({ Ref: "GitHubInstallationId" });
  }
});

test("release HostedOutputs serializes GitHub IDs as CloudFormation references", () => {
  const { reviewer } = releaseStacks(shippedApp());
  const template = Template.fromStack(reviewer);
  const params = template.findResources("AWS::SSM::Parameter");
  const hosted = Object.values(params).find((resource) => {
    const name = (resource.Properties as { Name?: string }).Name;
    return name === "/multi-agent-reviewer/hosted/outputs";
  });
  if (!hosted) {
    throw new Error("missing HostedOutputs parameter");
  }
  const serialized = JSON.stringify(
    (hosted.Properties as { Value?: unknown }).Value,
  );
  expect(serialized).toContain('"Ref":"GitHubAppId"');
  expect(serialized).toContain('"Ref":"GitHubInstallationId"');
  expect(serialized).not.toContain("${Token[");
});

test("release ECS and Lambda images pull by parameterized digest, never by tag", () => {
  const { reviewer } = releaseStacks(shippedApp());
  const template = Template.fromStack(reviewer);
  const seen = new Set<string>();
  const assertDigest = (uri: { "Fn::Join": [string, unknown[]] }) => {
    const [separator, parts] = uri["Fn::Join"];
    expect(separator).toBe("");
    expect(parts.slice(-3, -1)).toEqual([{ Ref: "ImageRepositoryName" }, "@"]);
    const parameter = (parts.at(-1) as { Ref: string }).Ref;
    expect(IMAGE_TARGETS.map(imageParameter)).toContain(parameter);
    seen.add(parameter);
  };
  for (const [, task] of Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  )) {
    for (const container of task.Properties.ContainerDefinitions) {
      assertDigest(container.Image);
    }
    // Custom digest binding must retain ECR access on the execution role.
    const roleID = task.Properties.ExecutionRoleArn["Fn::GetAtt"][0];
    for (const action of [
      "ecr:BatchGetImage",
      "ecr:GetDownloadUrlForLayer",
      "ecr:GetAuthorizationToken",
    ]) {
      const policies = Object.values(
        template.findResources("AWS::IAM::Policy"),
      ).filter((policy) =>
        policy.Properties.Roles.some(
          (role: { Ref: string }) => role.Ref === roleID,
        ),
      );
      expect(
        policies.some((policy) =>
          policy.Properties.PolicyDocument.Statement.some(
            (statement: { Effect: string; Action: string | string[] }) =>
              statement.Effect === "Allow" &&
              [statement.Action].flat().includes(action),
          ),
        ),
      ).toBe(true);
    }
  }
  const functions = Object.values(
    template.findResources("AWS::Lambda::Function"),
  );
  expect(functions).toHaveLength(13);
  for (const fn of functions) assertDigest(fn.Properties.Code.ImageUri);
  expect([...seen].sort()).toEqual(IMAGE_TARGETS.map(imageParameter).sort());
});

function flatten(value: unknown): string {
  if (typeof value === "string") {
    return value;
  }
  if (Array.isArray(value)) {
    return value.map(flatten).join("");
  }
  if (value && typeof value === "object") {
    const obj = value as Record<string, unknown>;
    if (Array.isArray(obj["Fn::Join"])) {
      const parts = obj["Fn::Join"] as [string, unknown[]];
      return (parts[1] ?? []).map(flatten).join(parts[0] ?? "");
    }
    if (obj.Ref || obj["Fn::GetAtt"] || obj["Fn::Sub"]) {
      return "TOKEN";
    }
    return JSON.stringify(value);
  }
  return String(value);
}

// Preserve intrinsic identities: the generic flatten helper's TOKEN would hide
// a wrong task-definition, function, or cluster reference.
function binding(value: unknown): string {
  if (typeof value === "string") return value;
  if (value && typeof value === "object") {
    const join = (value as Record<string, unknown>)["Fn::Join"] as
      | [string, unknown[]]
      | undefined;
    if (join) return join[1].map(binding).join(join[0]);
  }
  return encodeURIComponent(JSON.stringify(value));
}

function completionRelease(canary: boolean): Template {
  const app = shippedApp();
  if (canary) app.node.setContext("resumeCanaryRepository", "acme/canary");
  return Template.fromStack(releaseStacks(app).reviewer);
}

function completionBindings(
  resources: Record<string, any>,
  partition: string,
  region: string,
  urlSuffix: string,
) {
  const account = "123456789012";
  const cluster = `arn:${partition}:ecs:${region}:${account}:cluster/${"c".repeat(96)}`;
  const stack = `arn:${partition}:cloudformation:${region}:${account}:stack/${"s".repeat(128)}/a10ca680-74aa-11ed-afa5-12a87EXAMPLE`;
  const taskPrefix = `arn:${partition}:ecs:${region}:${account}:task-definition/`;
  const executionPrefix = `arn:${partition}:states:${region}:${account}:execution:`;
  const revision = "2147483647";
  const resolveValue = (value: any): any => {
    if (value === null || typeof value !== "object") return value;
    if (Array.isArray(value)) return value.map(resolveValue);
    if (value.Ref) {
      const name = value.Ref;
      const constants: Record<string, string> = {
        "AWS::Partition": partition,
        "AWS::Region": region,
        "AWS::AccountId": account,
        "AWS::URLSuffix": urlSuffix,
        "AWS::StackId": stack,
        ArtifactsBucket: "a".repeat(63),
        ImageRepositoryName: "marassets-images2d38c313-9bbqcxrwvtjx",
        LogLevel: "DEBUG",
      };
      if (constants[name]) return constants[name];
      if (resources[name]?.Type === "AWS::ECS::TaskDefinition") {
        return `${taskPrefix}${resources[name].Properties.Family}:${revision}`;
      }
      const image = IMAGE_TARGETS.findIndex(
        (target) => imageParameter(target) === name,
      );
      if (image !== -1) {
        return `sha256:${image.toString(16).repeat(64)}`;
      }
      throw new Error(`Unresolved completion Ref ${name}`);
    }
    if (value["Fn::Join"])
      return value["Fn::Join"][1].map(resolveValue).join(value["Fn::Join"][0]);
    if (value["Fn::Split"])
      return resolveValue(value["Fn::Split"][1]).split(value["Fn::Split"][0]);
    if (value["Fn::Select"])
      return resolveValue(value["Fn::Select"][1])[value["Fn::Select"][0]];
    if (value["Fn::GetAtt"]) {
      const [name, attribute] = value["Fn::GetAtt"];
      if (resources[name]?.Type === "AWS::ECS::Cluster" && attribute === "Arn")
        return cluster;
      throw new Error(`Unresolved environment binding ${name}.${attribute}`);
    }
    return Object.fromEntries(
      Object.entries(value).map(([key, node]) => [key, resolveValue(node)]),
    );
  };
  return {
    cluster,
    stack,
    taskPrefix,
    executionPrefix,
    revision,
    resolveValue,
  };
}

test("completion broker environments fit Lambda's 4 KB configuration limit", () => {
  for (const canary of [false, true]) {
    const template = completionRelease(canary);
    const functions = Object.values(
      template.findResources("AWS::Lambda::Function"),
    ).filter((fn) =>
      ["ecs-completion", "ecs-stopped"].includes(
        fn.Properties.Environment.Variables.MAR_HANDLER_MODE,
      ),
    );
    expect(functions).toHaveLength(2);
    for (const [partition, region, urlSuffix] of [
      ["aws", "ap-southeast-7", "amazonaws.com"],
      ["aws-cn", "cn-northwest-1", "amazonaws.com.cn"],
      ["aws-us-gov", "us-gov-west-1", "amazonaws.com"],
    ]) {
      const { taskPrefix, revision, resolveValue } = completionBindings(
        template.toJSON().Resources,
        partition,
        region,
        urlSuffix,
      );
      for (const fn of functions) {
        const variables: Record<string, string> = resolveValue(
          fn.Properties.Environment.Variables,
        );
        const bytes = Object.entries(variables).reduce(
          (sum, [key, value]) =>
            sum + Buffer.byteLength(key) + Buffer.byteLength(value),
          0,
        );
        expect(bytes).toBeLessThanOrEqual(4096);
        const config = JSON.parse(variables.MAR_COMPLETION_DEFINITIONS);
        expect(config.prefix).toBe(taskPrefix);
        expect(config.definitions).toHaveLength(canary ? 18 : 15);
        expect(new Set(config.images).size).toBe(canary ? 6 : 5);
        for (const definition of config.definitions) {
          expect(definition.name).toMatch(
            new RegExp(`^[A-Za-z0-9_-]+:${revision}$`),
          );
          expect(config.images[definition.image]).toMatch(
            variables.MAR_HANDLER_MODE === "ecs-stopped"
              ? /^sha256:[0-9a-f]{64}$/
              : /@sha256:[0-9a-f]{64}$/,
          );
        }
        if (variables.MAR_HANDLER_MODE === "ecs-stopped") {
          expect(variables.MAR_STOP_ONLY_TASKS).toBeDefined();
        } else {
          expect(variables.MAR_STOP_ONLY_TASKS).toBeUndefined();
        }
      }
    }
  }
});

function machineDefinitions(template: Template): string[] {
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  return Object.values(machines).map((resource) =>
    flatten(
      (
        resource.Properties as {
          DefinitionString?: unknown;
          Definition?: unknown;
        }
      ).DefinitionString ?? resource.Properties.Definition,
    ),
  );
}

function parseDefinition(text: string): Record<string, unknown> {
  return JSON.parse(text) as Record<string, unknown>;
}

function walkStates(
  root: Record<string, unknown>,
  visit: (name: string, state: Record<string, unknown>) => void,
): void {
  const states = root.States as
    | Record<string, Record<string, unknown>>
    | undefined;
  if (!states) {
    return;
  }
  for (const [name, state] of Object.entries(states)) {
    visit(name, state);
    if (state.ItemProcessor && typeof state.ItemProcessor === "object") {
      walkStates(state.ItemProcessor as Record<string, unknown>, visit);
    }
    if (state.Iterator && typeof state.Iterator === "object") {
      walkStates(state.Iterator as Record<string, unknown>, visit);
    }
  }
}

function actionsOf(statement: Record<string, unknown>): string[] {
  const action = statement.Action;
  return (Array.isArray(action) ? action : [action]).map(String);
}

function resourcesOf(statement: Record<string, unknown>): string[] {
  const resource = statement.Resource;
  if (resource === undefined) {
    return [];
  }
  return (Array.isArray(resource) ? resource : [resource]).map((item) =>
    JSON.stringify(item),
  );
}

// Object key patterns an Allow grants for one action, independent of how
// policy minimization merged the statements.
function objectPatterns(
  statements: Array<Record<string, unknown>>,
  action: string,
): string[] {
  return statements
    .filter((s) => s.Effect === "Allow" && actionsOf(s).includes(action))
    .flatMap((s) => [s.Resource].flat())
    .map(flatten)
    .map((resource) => resource.replace(/^.*?:::[^/]+\//, ""))
    .sort();
}

// The s3:prefix patterns of each Allow s3:ListBucket statement, which must
// target only the bucket itself.
function listPrefixes(statements: Array<Record<string, unknown>>): string[][] {
  return statements
    .filter(
      (s) => s.Effect === "Allow" && actionsOf(s).includes("s3:ListBucket"),
    )
    .map((s) => {
      expect(actionsOf(s)).toEqual(["s3:ListBucket"]);
      expect([s.Resource].flat().map(flatten)).toEqual([
        expect.not.stringContaining("/"),
      ]);
      const condition = s.Condition as {
        StringLike: { "s3:prefix": string | string[] };
      };
      expect(Object.keys(condition)).toEqual(["StringLike"]);
      expect(Object.keys(condition.StringLike)).toEqual(["s3:prefix"]);
      return [condition.StringLike["s3:prefix"]].flat().sort();
    });
}

function taskRoleId(resource: Record<string, unknown>): string {
  const arn = (resource.Properties as { TaskRoleArn: Record<string, string[]> })
    .TaskRoleArn;
  return arn["Fn::GetAtt"][0];
}

function statementsForRole(
  template: Template,
  roleId: string,
): Array<Record<string, unknown>> {
  const policies = {
    ...template.findResources("AWS::IAM::Policy"),
    ...template.findResources("AWS::IAM::ManagedPolicy"),
  };
  const statements: Array<Record<string, unknown>> = [];
  for (const resource of Object.values(policies)) {
    const properties = resource.Properties as {
      Roles?: unknown[];
      PolicyDocument: { Statement: Array<Record<string, unknown>> };
    };
    if (JSON.stringify(properties.Roles ?? []).includes(`"Ref":"${roleId}"`)) {
      statements.push(...properties.PolicyDocument.Statement);
    }
  }
  return statements;
}

test("synthesizes without NAT, ECS service, or load balancer", () => {
  const template = synth();
  template.resourceCountIs("AWS::EC2::NatGateway", 0);
  template.resourceCountIs("AWS::ECS::Service", 0);
  template.resourceCountIs("AWS::ElasticLoadBalancingV2::LoadBalancer", 0);
  template.resourceCountIs("AWS::ElasticLoadBalancing::LoadBalancer", 0);
});

test("webhook scales to zero and durably accepts requests for replay", () => {
  const template = synth();
  template.resourceCountIs("AWS::Lambda::Function", 13);
  template.resourceCountIs("AWS::Lambda::Url", 2);
  template.hasResourceProperties("AWS::Lambda::Url", { AuthType: "NONE" });
  template.hasResourceProperties("AWS::Lambda::Function", {
    PackageType: "Image",
    MemorySize: 128,
    Timeout: 8,
    Environment: {
      Variables: Match.objectLike({
        MAR_WEBHOOK_SECRET_PARAMETER:
          "/multi-agent-reviewer/github-app/webhook-secret",
      }),
    },
    VpcConfig: Match.absent(),
  });
  const policies = template.findResources("AWS::IAM::Policy");
  const webhookPolicies = Object.entries(policies).filter(([id]) =>
    id.startsWith("WebhookServiceRole"),
  );
  expect(webhookPolicies.length).toBeGreaterThan(0);
  const text = JSON.stringify(webhookPolicies);
  expect(text).toContain("webhook-secret");
  for (const forbidden of [
    "s3:DeleteObject",
    "s3:PutObject",
    "s3:ListBucket",
    "states:StartExecution",
    "ecs:",
    "secretsmanager:",
    "elasticfilesystem:",
    "states:StopExecution",
  ]) {
    expect(text).not.toContain(forbidden);
  }
  const statements = webhookPolicies.flatMap(
    ([, policy]) => policy.Properties.PolicyDocument.Statement,
  );
  expect(objectPatterns(statements, "s3:GetObject")).toEqual([
    "runs/*/execution-input.json",
  ]);
  template.resourceCountIs("AWS::Lambda::Alias", 0);
  const functions = template.findResources("AWS::Lambda::Function");
  const logicalId = (prefix: string, type: string) =>
    Object.entries(template.findResources(type)).find(([id]) =>
      id.startsWith(prefix),
    )![0];
  const [, webhook] = Object.entries(functions).find(([id]) =>
    id.startsWith("Webhook"),
  )!;
  const env = webhook.Properties.Environment.Variables;
  expect(env.MAR_BUCKET).toBe("mar-v3-development-artifacts-333344445555");
  expect(env.MAR_DEPLOYMENT_PARAMETER).toBeUndefined();
  expect(env.MAR_STATE_MACHINE_ARN).toBeUndefined();
  expect(env.MAR_AUTH_TABLE).toBeUndefined();
  const table = logicalId("ManagementAuth", "AWS::DynamoDB::Table");
  expect(env.MAR_LIFECYCLE_TABLE).toBe("MultiAgentReviewerLifecycle");
  for (const fn of Object.values(functions)) {
    expect(fn.Properties.Architectures).toEqual(["x86_64"]);
  }
  const dynamo = webhookPolicies
    .flatMap(([, policy]) => policy.Properties.PolicyDocument.Statement)
    .filter((statement: any) =>
      actionsOf(statement).some((action) => action.startsWith("dynamodb:")),
    );
  expect(
    dynamo.filter((statement: any) =>
      JSON.stringify(statement.Resource).includes(`"${table}"`),
    ),
  ).toEqual([]);
});

test("management uses fixed review read/start boundaries and cannot run arbitrary native tasks", () => {
  const { reviewer } = releaseStacks(shippedApp());
  const template = Template.fromStack(reviewer);
  const raw = template.toJSON();
  template.hasResourceProperties("AWS::DynamoDB::Table", {
    BillingMode: "PAY_PER_REQUEST",
    KeySchema: [
      { AttributeName: "pk", KeyType: "HASH" },
      { AttributeName: "sk", KeyType: "RANGE" },
    ],
    TimeToLiveSpecification: { AttributeName: "expires", Enabled: true },
    SSESpecification: { SSEEnabled: true },
  });
  const entries = Object.entries(raw.Resources) as Array<
    [
      string,
      { Type: string; Condition?: string; Properties: Record<string, unknown> },
    ]
  >;
  const urls = entries.filter(
    ([id, r]) => id.startsWith("Management") && r.Type === "AWS::Lambda::Url",
  );
  expect(urls).toHaveLength(1);
  expect(urls[0][1].Condition).toBeUndefined();
  expect(urls[0][1].Properties.AuthType).toBe("NONE");
  const managementRole = entries.find(
    ([id, r]) =>
      id.startsWith("ManagementServiceRole") && r.Type === "AWS::IAM::Role",
  )![0];
  const policies = entries.filter(
    ([, r]) =>
      (r.Type === "AWS::IAM::Policy" || r.Type === "AWS::IAM::ManagedPolicy") &&
      (r.Properties.Roles as Array<{ Ref: string }>).some(
        (role) => role.Ref === managementRole,
      ),
  );
  const text = JSON.stringify(policies);
  expect(text).toContain("/multi-agent-reviewer/management/oauth");
  expect(text).toContain("ssm:GetParameters");
  expect(text).toContain("dynamodb:DeleteItem");
  expect(text).toContain("github-app/onboarding/*/request");
  expect(text).toContain("github-app/onboarding/*/result");
  for (const forbidden of [
    "ssm:GetParameterHistory",
    "ssm:DescribeParameters",
    "setup-token",
    "ecs:RunTask",
    "dynamodb:Scan",
  ])
    expect(text).not.toContain(forbidden);
  const historyReads = policies
    .flatMap(
      ([, r]) =>
        (
          r.Properties.PolicyDocument as {
            Statement: Record<string, unknown>[];
          }
        ).Statement,
    )
    .filter((s) => actionsOf(s).some((a) => a.startsWith("rds-data:")));
  expect(historyReads.flatMap(actionsOf)).toEqual([
    "rds-data:ExecuteStatement",
  ]);
  expect(resourcesOf(historyReads[0])).toEqual([
    expect.stringContaining('"History'),
  ]);
  template.hasResourceProperties("AWS::RDS::DBCluster", {
    EnableHttpEndpoint: true,
    PubliclyAccessible: Match.absent(),
  });
  expect(raw.Outputs.ManagementUrl).toBeDefined();
  expect(raw.Outputs.WebhookUrl).toBeDefined();
  const statements = policies.flatMap(
    ([, r]) =>
      (r.Properties.PolicyDocument as { Statement: Record<string, unknown>[] })
        .Statement,
  );
  const onboardingGets = statements.filter(
    (s) =>
      actionsOf(s).includes("ssm:GetParameter") &&
      JSON.stringify(s.Resource).includes("github-app/onboarding"),
  );
  const privateKeyGets = statements.filter(
    (s) =>
      actionsOf(s).includes("ssm:GetParameter") &&
      JSON.stringify(s.Resource).includes("github-app/private-key"),
  );
  expect(privateKeyGets).toHaveLength(1);
  // Initial setup and callback recovery must both read the conversion result;
  // a missing parameter is normal, but an IAM denial makes setup unavailable.
  for (const marker of [
    "request",
    "result",
    "complete",
    "ready",
    "failed",
    "conversion",
  ])
    expect(JSON.stringify(onboardingGets)).toContain(
      `github-app/onboarding/*/${marker}`,
    );
  expect(JSON.stringify(onboardingGets)).not.toContain('onboarding/*"');
  const onboardingPuts = statements.filter((s) =>
    actionsOf(s).includes("ssm:PutParameter"),
  );
  expect(JSON.stringify(onboardingPuts)).toContain("*/result");
  expect(JSON.stringify(onboardingPuts)).toContain(
    "github-app/onboarding/*/conversion",
  );
  const conversionPermissions = statements.filter((s) =>
    JSON.stringify(s.Resource).includes("onboarding/*/conversion"),
  );
  expect(conversionPermissions.flatMap(actionsOf).sort()).toEqual([
    "ssm:GetParameter",
    "ssm:PutParameter",
  ]);
  expect(JSON.stringify(conversionPermissions)).not.toContain("parameter/*");
  expect(JSON.stringify(onboardingPuts)).not.toContain("private-key");
  const start = policies
    .flatMap(
      ([, r]) =>
        (
          r.Properties.PolicyDocument as {
            Statement: Record<string, unknown>[];
          }
        ).Statement,
    )
    .filter((s) => actionsOf(s).includes("states:StartExecution"))
    .flatMap((s) => [s.Resource].flat());
  expect(start.map((resource) => JSON.stringify(resource)).sort()).toEqual(
    [
      "AntigravityConnection",
      "ClaudeConnection",
      "CodexConnection",
      "GrokConnection",
      "ModelCatalogMachine",
      "MuseConnection",
      "ReviewMachine",
    ].map((name) => expect.stringContaining(`"${name}`)),
  );
  expect(text).toContain("auth-handoff/ui-codex/*/checkpoint");
  expect(text).not.toContain("iam:PassRole");
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
    expect(text).toContain(`auth-handoff/ui-${provider}/*/result`);
    expect(JSON.stringify(onboardingPuts)).not.toContain(
      `auth-handoff/ui-${provider}/*/result`,
    );
  }
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"])
    expect(text).toContain(`auth-handoff/ui-${provider}/*/checkpoint`);
  for (const provider of ["claude", "antigravity"])
    expect(JSON.stringify(onboardingPuts)).toContain(
      `auth-handoff/ui-${provider}/*/response`,
    );
  expect(JSON.stringify(start)).not.toContain("FixtureMachine");
  expect(JSON.stringify(start)).not.toContain("ResumeCanaryMachine");
  // After the final browser-installation update replaces bootstrap, the
  // installation page still reads installer progress and workflow state. A
  // missing grant would end the wizard before AWS reports completion.
  const setupStatements = statements.filter((s) =>
    JSON.stringify(s.Resource).includes("multi-agent-reviewer/setup/"),
  );
  expect(setupStatements.flatMap(actionsOf)).toEqual(
    setupStatements.map(() => "ssm:GetParameter"),
  );
  for (const key of [
    "progress",
    "complete",
    "attempt",
    "identity",
    "selection",
    "onboarding",
    "workflow",
    "execution",
  ])
    expect(JSON.stringify(setupStatements)).toContain(
      `multi-agent-reviewer/setup/${key}"`,
    );
  for (const secret of ["download-authorization", "control", "setup/*"])
    expect(JSON.stringify(setupStatements)).not.toContain(secret);
  for (const [action, resource] of [
    ["states:ListExecutions", ":stateMachine:MultiAgentReviewerInstaller"],
    ["states:DescribeExecution", ":execution:MultiAgentReviewerInstaller:*"],
  ])
    expect(
      JSON.stringify(statements.filter((s) => actionsOf(s).includes(action))),
    ).toContain(resource);
  expect(JSON.stringify(start)).not.toContain("Installer");
  // The internet-facing console can never touch review-progress admission
  // claims in the shared table, whatever its allowed actions.
  const table = entries.find(([, r]) => r.Type === "AWS::DynamoDB::Table")![0];
  const tableStatements = statements.filter((s) =>
    JSON.stringify(s.Resource).includes(`"${table}"`),
  );
  expect(tableStatements.filter((s) => s.Effect === "Deny")).toEqual([
    {
      Effect: "Deny",
      Action: [
        "dynamodb:DeleteItem",
        "dynamodb:PutItem",
        "dynamodb:TransactWriteItems",
        "dynamodb:UpdateItem",
      ],
      Resource: { "Fn::GetAtt": [table, "Arn"] },
      Condition: {
        "ForAnyValue:StringEquals": {
          "dynamodb:LeadingKeys": ["review-progress"],
        },
      },
    },
  ]);
  // No function environment reference to its own URL: deployable dependency graph.
  const fn = entries.find(
    ([id, r]) =>
      id.startsWith("Management") && r.Type === "AWS::Lambda::Function",
  )!;
  expect(JSON.stringify(fn[1].Properties.Environment)).not.toContain(
    urls[0][0],
  );
});

test.each(["Codex", "Claude", "Antigravity", "Grok", "Muse"])(
  "%s connection runs only native auth with bounded duration and no model retries",
  (provider) => {
    const template = synth();
    const def = machineDefinitions(template).find((d) =>
      d.includes(`${provider}ConnectionLogin`),
    );
    expect(def).toBeDefined();
    const parsed = parseDefinition(def!);
    expect(parsed.TimeoutSeconds).toBe(1200);
    const states = parsed.States as Record<string, Record<string, unknown>>;
    expect(Object.keys(states)).toHaveLength(1);
    const task = Object.values(states)[0];
    expect(task.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
    expect(task.TimeoutSeconds).toBe(1200);
    expect(task.Retry).toBeUndefined();
    const machine = Object.entries(
      template.findResources("AWS::StepFunctions::StateMachine"),
    ).find(([id]) => id.startsWith(`${provider}Connection`))![1];
    const rawDefinition = JSON.stringify(machine.Properties.DefinitionString);
    expect(rawDefinition).toContain(`${provider}AuthTask`);
    expect(rawDefinition).not.toContain("ReviewTask");
    const role = Object.keys(template.findResources("AWS::IAM::Role")).find(
      (k) => k.startsWith(`${provider}ConnectionRole`),
    )!;
    const statements = statementsForRole(template, role);
    const runs = statements.filter((s) => actionsOf(s).includes("ecs:RunTask"));
    expect(runs).toHaveLength(1);
    expect(JSON.stringify(runs[0].Resource)).toContain(`${provider}AuthTask`);
    expect(JSON.stringify(statements)).not.toContain("ssm:GetParameter");
  },
);

test("management reads history only as a provisioned read-only role, never with the master secret", () => {
  const { reviewer } = releaseStacks(shippedApp());
  const template = Template.fromStack(reviewer);
  const raw = template.toJSON();
  const resources = raw.Resources as Record<string, any>;
  const idOf = (predicate: (r: any) => boolean) => {
    const ids = Object.keys(resources).filter((id) => predicate(resources[id]));
    expect(ids).toHaveLength(1);
    return ids[0];
  };
  const secret = (user: string) =>
    idOf(
      (r) =>
        r.Type === "AWS::SecretsManager::Secret" &&
        r.Properties.GenerateSecretString?.SecretStringTemplate ===
          JSON.stringify({ username: user }),
    );
  const master = secret("mar");
  const reader = secret("mar_history_reader");
  const attachment = idOf(
    (r) => r.Type === "AWS::SecretsManager::SecretTargetAttachment",
  );
  const cluster = idOf((r) => r.Type === "AWS::RDS::DBCluster");
  const writer = idOf((r) => r.Type === "AWS::RDS::DBInstance");
  const fn = (mode?: string) =>
    idOf(
      (r) =>
        r.Type === "AWS::Lambda::Function" &&
        (mode
          ? r.Properties.Environment?.Variables?.MAR_HANDLER_MODE === mode
          : r.Properties.Environment?.Variables?.MAR_HISTORY_SECRET_ARN !==
            undefined),
    );
  const management = fn();
  const provisioner = fn("lifecycle-schema-provision");
  // No password is ever a template value: both secrets are generated.
  for (const id of [master, reader]) {
    expect(resources[id].Properties.SecretString).toBeUndefined();
    expect(
      resources[id].Properties.GenerateSecretString.GenerateStringKey,
    ).toBe("password");
    expect(resources[id].DeletionPolicy).toBe("Retain");
  }
  // Management holds only the reader secret.
  const managementEnv = resources[management].Properties.Environment.Variables;
  expect(managementEnv.MAR_HISTORY_SECRET_ARN).toEqual({ Ref: reader });
  const roleOf = (id: string) => resources[id].Properties.Role["Fn::GetAtt"][0];
  const managementPolicy = JSON.stringify(
    statementsForRole(template, roleOf(management)),
  );
  expect(managementPolicy).toContain(`"Ref":"${reader}"`);
  for (const forbidden of [master, attachment])
    expect(managementPolicy).not.toContain(`"${forbidden}"`);
  expect(JSON.stringify(managementEnv)).not.toContain(attachment);
  // The private provisioner: same management image, no URL, exact grants.
  expect(resources[provisioner].Properties.Code.ImageUri).toEqual(
    resources[management].Properties.Code.ImageUri,
  );
  expect(resources[provisioner].Properties.Timeout).toBe(600);
  for (const url of Object.values(resources).filter(
    (r) => r.Type === "AWS::Lambda::Url",
  ))
    expect(JSON.stringify(url)).not.toContain(provisioner);
  const statements = statementsForRole(template, roleOf(provisioner));
  expect(
    statements
      .flatMap(actionsOf)
      .filter(
        (a) =>
          a.startsWith("rds-data:") || a === "secretsmanager:GetSecretValue",
      ),
  ).toEqual([]);
  const provisionerActions = statements.flatMap(actionsOf);
  expect(provisionerActions).toEqual(
    expect.arrayContaining(["dynamodb:GetItem", "dynamodb:TransactWriteItems"]),
  );
  expect(provisionerActions).not.toContain("dynamodb:Query");
  const runs = statements.filter((s) => actionsOf(s).includes("ecs:RunTask"));
  expect(runs).toHaveLength(1);
  expect(JSON.stringify(runs[0])).toContain("LifecycleSQL");
  expect(JSON.stringify(runs[0].Condition)).toContain("ecs:cluster");
  const sql = Object.entries(resources).find(
    ([id, r]) =>
      id.startsWith("LifecycleSQL") && r.Type === "AWS::ECS::TaskDefinition",
  )!;
  const secrets = sql[1].Properties.ContainerDefinitions[0].Secrets;
  expect(secrets.map((v: any) => v.Name).sort()).toEqual([
    "MAR_DATABASE_SECRET",
    "MAR_HISTORY_READER_SECRET",
  ]);
  expect(JSON.stringify(sql[1])).not.toContain("EFSVolumeConfiguration");
  // The custom resource runs before management on install and every update.
  const provisioning = idOf((r) => r.Type === "Custom::HistoryReader");
  const custom = resources[provisioning];
  expect(custom.Properties.ServiceToken).toEqual({
    "Fn::GetAtt": [provisioner, "Arn"],
  });
  expect(custom.Properties.ServiceTimeout).toBe("900");
  // Re-provisioning is triggered by property changes only: the management
  // image digest, reader secret ARN and provisioning version.
  expect(Object.keys(custom.Properties).sort()).toEqual([
    "Cluster",
    "ManagementImage",
    "ReaderSecret",
    "SQLTask",
    "ServiceTimeout",
    "ServiceToken",
    "Version",
  ]);
  expect(custom.Properties.ReaderSecret).toEqual({ Ref: reader });
  expect(JSON.stringify(custom.Properties.ManagementImage)).toEqual(
    JSON.stringify(
      resources[management].Properties.Code.ImageUri["Fn::Join"][1].at(-1),
    ),
  );
  const historyKeyPolicy = idOf(
    (r) =>
      (r.Type === "AWS::IAM::Policy" &&
        r.Properties?.PolicyName?.startsWith(
          "HistoryReaderLifecycleKeyPolicy",
        )) ||
      (r.Type === "AWS::IAM::Policy" &&
        JSON.stringify(r.Properties?.PolicyDocument ?? {}).includes(
          "kms:Decrypt",
        ) &&
        !JSON.stringify(r.Properties?.PolicyDocument ?? {}).includes(
          "kms:ViaService",
        ) &&
        JSON.stringify(r.Properties?.Roles ?? []).includes(
          roleOf(provisioner),
        )),
  );
  const sqlKeyPolicy = idOf(
    (r) =>
      r.Type === "AWS::IAM::Policy" &&
      JSON.stringify(r.Properties?.PolicyDocument ?? {}).includes(
        "kms:GenerateDataKey",
      ) &&
      !JSON.stringify(r.Properties?.PolicyDocument ?? {}).includes(
        "kms:ViaService",
      ) &&
      JSON.stringify(r.Properties?.Roles ?? []).includes("LifecycleSQL"),
  );
  expect(custom.DependsOn).toEqual(
    expect.arrayContaining([
      cluster,
      writer,
      roleOf(provisioner),
      historyKeyPolicy,
    ]),
  );
  expect(sql[1].DependsOn).toEqual(expect.arrayContaining([sqlKeyPolicy]));
  expect(resources[management].DependsOn).toEqual(
    expect.arrayContaining([provisioning]),
  );
  // CloudFormation sends Delete on stack removal; the handler's Delete is a
  // no-op (internal/lifecycle/provision.go), so the role and data remain.
  expect(custom.DeletionPolicy).toBe("Delete");
});

test("Claude login writes its canonical token without reading tokens or mounting EFS", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  const task = Object.entries(tasks).find(([id]) =>
    id.startsWith("ClaudeAuthTask"),
  )![1];
  const text = JSON.stringify(task);
  expect(text).not.toContain("EFSVolumeConfiguration");
  expect(text).not.toContain("CLAUDE_CODE_OAUTH_TOKEN");
  const role = Object.keys(template.findResources("AWS::IAM::Role")).find(
    (id) => id.startsWith("ClaudeAuthTaskTaskRole"),
  )!;
  const statements = statementsForRole(template, role);
  const token = statements.filter((s) =>
    JSON.stringify(s.Resource).includes("claude/setup-token"),
  );
  expect(token).toHaveLength(1);
  expect(actionsOf(token[0])).toEqual([
    "ssm:DeleteParameter",
    "ssm:PutParameter",
  ]);
});

test("admission skips finish before Fargate and accepted work carries a verified handoff", () => {
  const template = synth();
  const live = parseDefinition(
    machineDefinitions(template).find((text) =>
      text.includes("AdmissionDecision"),
    )!,
  );
  const states = live.States as Record<string, Record<string, any>>;
  const mode = states[String(live.StartAt)];
  expect(mode.Type).toBe("Choice");
  const admission = states[states[mode.Default].Next];
  expect(admission.Resource).toBe("arn:aws:states:::lambda:invoke");
  expect(admission.Output).toContain("$states.result.Payload.handoff");
  const decision = states[admission.Next];
  expect(decision.Type).toBe("Choice");
  for (const choice of decision.Choices) {
    const next = states[choice.Next];
    if (choice.Condition.includes('"accepted"')) {
      expect(next.Type).toBe("Pass");
      const preparation = states[next.Next];
      expect(preparation.Resource).toBe("arn:aws:states:::lambda:invoke");
      expect(preparation.Arguments.Payload.request).toContain(
        '"admission": $exists($states.input.admission)',
      );
      const preAgentBudget = states[preparation.Next];
      expect(preAgentBudget.Type).toBe("Pass");
      const preAgent = states[preAgentBudget.Next];
      expect(preAgent.Resource).toBe("arn:aws:states:::lambda:invoke");
      const preAgentChoice = states[preAgent.Next];
      expect(preAgentChoice.Type).toBe("Choice");
      const recoveryChoice = states[preAgentChoice.Choices[0].Next];
      expect(recoveryChoice.Type).toBe("Choice");
      const report = states[recoveryChoice.Default];
      expect(report.Resource).toBe(
        "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
      );
      expect(states[report.Next].Type).toBe("Map");
    } else {
      expect(next.Type).toBe("Succeed");
      expect(next.Next).toBeUndefined();
    }
  }
  const noChange = decision.Choices.find((choice: any) =>
    choice.Condition.includes('"no_changes"'),
  );
  expect(noChange).toBeDefined();
  expect(states[noChange.Next]).toMatchObject({
    Type: "Succeed",
    Output: '{% "no_changes" %}',
  });
  expect(states[decision.Default].Type).toBe("Fail");
  // Any admission failure, including an exhausted Lambda retry, is reported
  // and ends the execution as prepare_failed; only Lambda service errors retry.
  expect(admission.Catch).toEqual([
    {
      ErrorEquals: ["States.ALL"],
      Next: expect.stringMatching(/ReportPreparationFailure$/),
      Output: expect.stringContaining('"stage": "admission"'),
    },
  ]);
  const report = states[admission.Catch[0].Next];
  expect(report.Resource).toBe(
    "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
  );
  expect(admission.Catch[0].Output).toContain("$states.errorOutput.Error");
  expect(reportEvent(report).workflow_failure).toBe(
    "{% $exists($states.input.workflow_failure) ? $states.input.workflow_failure : null %}",
  );
  const prepare = states[states[decision.Choices[0].Next].Next];
  const failedPreparation = prepare.Catch.find((c: any) =>
    c.ErrorEquals.includes("States.ALL"),
  );
  expect(failedPreparation.Output).toContain('"stage": "prepare"');
  expect(failedPreparation.Output).toContain("$states.errorOutput.Error");
  expect(failedPreparation.Next).toBe(admission.Catch[0].Next);
  expect(states[report.Next]).toMatchObject({
    Type: "Fail",
    Error: "prepare_failed",
  });
  expect(JSON.stringify(admission.Retry)).not.toContain("States.ALL");
  template.hasResourceProperties("AWS::Lambda::Function", {
    Environment: {
      Variables: Match.objectLike({
        MAR_HANDLER_MODE: "admission",
        MAR_REVIEW_PROGRESS_TABLE: Match.anyValue(),
      }),
    },
    VpcConfig: Match.absent(),
  });
  // Admission writes only its own decision, the reporting head, and the
  // preparation result, and reads those plus the stored input and snapshot.
  const [, fn] = Object.entries(
    template.findResources("AWS::Lambda::Function"),
  ).find(([id]) => id.startsWith("ReviewAdmission"))!;
  const statements = statementsForRole(
    template,
    fn.Properties.Role["Fn::GetAtt"][0],
  );
  const writes = [
    "runs/*/admission.json",
    "runs/*/license-block/*.json",
    "runs/*/license-status.json",
  ].sort();
  expect(objectPatterns(statements, "s3:PutObject")).toEqual(writes);
  expect(objectPatterns(statements, "s3:GetObject")).toEqual(
    [
      ...writes,
      "runs/*/execution-input.json",
      "runs/*/recovery/*/execution-input.json",
      "runs/*/prepare/result.json.gz",
      "deployments/*.json",
    ].sort(),
  );
  expect(listPrefixes(statements)).toEqual([
    [
      "runs/*/admission.json",
      "runs/*/license-status.json",
      "runs/*/prepare/result.json.gz",
    ],
  ]);
});

test("reporting payloads evaluate with and without a caught workflow failure", async () => {
  for (const definition of machineDefinitions(synth()).filter((text) =>
    text.includes("ReportPreparationFailure"),
  )) {
    const states = parseDefinition(definition).States as Record<string, any>;
    const reports = Object.entries(states)
      .filter(
        ([name, state]) =>
          name.includes("Report") && reportEvent(state)?.workflow_failure,
      )
      .map(([, state]) => state);
    expect(reports.length).toBeGreaterThan(0);
    for (const report of reports) {
      const expression = reportEvent(report).workflow_failure;
      const evaluate = (input: Record<string, unknown>) =>
        jsonata(expression.slice(2, -2)).evaluate({}, { states: { input } });
      expect(await evaluate({ run_id: "example" })).toBeNull();
      expect(
        await evaluate({
          workflow_failure: { stage: "prepare", error: "AdmissionFailed" },
        }),
      ).toEqual({
        stage: "prepare",
        error: "AdmissionFailed",
      });
    }
  }
});

test("status reporting is isolated, event-driven, and cannot fail a review", async () => {
  const template = synth();
  template.hasResourceProperties("AWS::Lambda::Function", {
    MemorySize: 256,
    Timeout: 90,
    ReservedConcurrentExecutions: Match.absent(),
    VpcConfig: Match.absent(),
    Environment: {
      Variables: Match.objectLike({
        MAR_GITHUB_PRIVATE_KEY_PARAMETER:
          "/multi-agent-reviewer/github-app/conn-castle/private-key",
      }),
    },
  });
  template.hasResourceProperties("AWS::Events::Rule", {
    EventPattern: {
      source: ["aws.states"],
      "detail-type": ["Step Functions Execution Status Change"],
      detail: {
        stateMachineArn: Match.anyValue(),
        status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
      },
    },
    ScheduleExpression: Match.absent(),
  });
  // Terminal event delivery remains bounded to an hour; the asynchronous
  // reporter never replays application errors. Safe dependency helpers retry.
  const reportingId = Object.keys(
    template.findResources("AWS::Lambda::Function"),
  ).find((id) => id.startsWith("ReviewStatus"))!;
  const [, rule] = Object.entries(
    template.findResources("AWS::Events::Rule"),
  ).find(([id]) => id.startsWith("ReviewStatusTerminal"))!;
  expect(rule.Properties.Targets).toHaveLength(1);
  const queueId = Object.keys(template.findResources("AWS::SQS::Queue")).find(
    (id) => /^ReviewStatusQueue[A-F0-9]{8}$/.test(id),
  )!;
  expect(rule.Properties.Targets[0].Arn).toEqual({
    "Fn::GetAtt": [queueId, "Arn"],
  });
  expect(rule.Properties.Targets[0].RetryPolicy).toEqual({
    MaximumRetryAttempts: 3,
    MaximumEventAgeInSeconds: 3600,
  });
  expect(
    Object.values(
      template.findResources("AWS::Lambda::EventInvokeConfig"),
    ).filter(
      (resource) =>
        JSON.stringify(resource.Properties.FunctionName) ===
        JSON.stringify({ Ref: reportingId }),
    ),
  ).toHaveLength(0);
  const policies = JSON.stringify(
    Object.entries(template.findResources("AWS::IAM::Policy")).filter(([id]) =>
      id.startsWith("ReviewStatus"),
    ),
  );
  expect(policies).toContain("states:DescribeExecution");
  expect(policies).toContain("states:GetExecutionHistory");
  expect(policies).toContain("/result.json.gz");
  const reportingStatements = Object.entries(
    template.findResources("AWS::IAM::Policy"),
  )
    .filter(([id]) => id.startsWith("ReviewStatus"))
    .flatMap(([, resource]) => resource.Properties.PolicyDocument.Statement);
  // Listing is conditioned to exactly the keys reporting reads, so absence
  // probes work without enumerating other objects in the bucket.
  const reportingReads = objectPatterns(reportingStatements, "s3:GetObject");
  expect(reportingReads).toEqual(
    [
      "status-queue/*",
      "deployments/*.json",
      "ecs-stop-reports/*.json",
      "runs/*/execution-input.json",
      "runs/*/recovery/*/execution-input.json",
      "snapshots/*/*.tar.gz",
      "runs/*/admission.json",
      "runs/*/license-block/*.json",
      "runs/*/license-status.json",
      "runs/*/prepare/result.json.gz",
      "runs/*/review/*/*/*/result.json.gz",
      "runs/*/review/*/*/*/evidence/launch/*.json",
      "runs/*/normalize/*/*/result.json.gz",
      "runs/*/normalize/*/*/launch-evidence",
      "runs/*/consolidate/*/result.json.gz",
    ].sort(),
  );
  expect(listPrefixes(reportingStatements)).toEqual([
    ["status-queue/*"],

    reportingReads.filter(
      (p) =>
        ![
          "status-queue/*",
          "deployments/*.json",

          "runs/*/execution-input.json",
          "runs/*/recovery/*/execution-input.json",
        ].includes(p),
    ),
  ]);
  expect(
    objectPatterns(reportingStatements, "s3:GetObjectVersion"),
  ).not.toContain("ecs-stop-reports/*.json");
  const reportingWrites = objectPatterns(reportingStatements, "s3:PutObject");
  // The dedicated Normalize status function writes launch failures.
  expect(reportingWrites).toEqual([
    "deployments/*",
    "runs/*/recovery/*",

    "status-queue/*",
  ]);
  for (const forbidden of ["secretsmanager:", "elasticfilesystem:"])
    expect(policies).not.toContain(forbidden);

  const live = parseDefinition(
    machineDefinitions(template).find((text) =>
      text.includes("AdmissionDecision"),
    )!,
  );
  const states = live.States as Record<string, Record<string, unknown>>;
  const checkReporting = (all: Record<string, Record<string, unknown>>) => {
    for (const [name, state] of Object.entries(all)) {
      if (
        ![
          "arn:aws:states:::lambda:invoke",
          "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
        ].includes(String(state.Resource))
      )
        continue;
      if (name.includes("Reconcile")) {
        expect(state.Output).toContain('"reconciliation"');
        continue;
      }
      if (
        name.endsWith("Admission") ||
        name.endsWith("Prepare") ||
        name.endsWith("PreAgentLicense")
      )
        continue;
      if (name.endsWith("ReportExtraction")) {
        expect(state.Output).toContain('"extraction_status"');
        expect(state.Retry).toEqual([
          lambdaCapacityRetry,
          lambdaInvocationRetry,
        ]);
        expect(state.Catch).toEqual([
          expect.objectContaining({
            ErrorEquals: ["States.ALL"],
            Next: state.Next,
            Output: expect.stringContaining('"extraction_report_error"'),
          }),
        ]);
        continue;
      }
      if (
        /ExtractRetryProbe|NormalizeRetryProbe|FinalizeRetryProbe/.test(name)
      ) {
        expect(state.Output).toContain(
          name.includes("Extract")
            ? '"extraction_retry"'
            : name.includes("Normalize")
              ? '"normalization_retry"'
              : '"finalization_retry"',
        );
        expect(state.Catch).toEqual([
          expect.objectContaining({
            ErrorEquals: ["States.ALL"],
            Output: "{% $states.input %}",
          }),
        ]);
        continue;
      }
      if (name.endsWith("ReportProvider")) {
        // The only result kept is this branch's verified native outcome;
        // a failed report keeps the input and the branch extracts.
        expect(state.Output).toContain('"native_outcome"');
        expect(reportEvent(state).provider_branch).toBeDefined();
      } else {
        expect(state.Output).toBe(
          name.endsWith("ReportComplete")
            ? '{% $merge([$states.input, {"review_result": $states.result}]) %}'
            : "{% $states.input %}",
        );
      }
      const catches = state.Catch as Array<Record<string, unknown>>;
      expect(catches).toEqual(
        expect.arrayContaining([
          expect.objectContaining({
            ErrorEquals: ["States.ALL"],
            Next: state.Next,
            Output: "{% $states.input %}",
          }),
        ]),
      );
      expect(state.Retry).toBeUndefined();
    }
  };
  checkReporting(states);
  expect(Object.values(states)).toEqual(
    expect.arrayContaining([
      expect.objectContaining({ Type: "Fail", Error: "prepare_failed" }),
      expect.objectContaining({
        Type: "Succeed",
        Output: expect.stringContaining('"orchestration": "completed"'),
      }),
    ]),
  );
  const map = Object.values(states).find((state) => state.Type === "Map")!;
  const branches = (
    map.ItemProcessor as { States: Record<string, Record<string, unknown>> }
  ).States;
  checkReporting(branches);
  for (const [name, state] of Object.entries(branches)) {
    if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") continue;
    const next = branches[String(state.Next)];
    if (/Extract(?:Retry\d)?$/.test(name)) {
      expect(String(state.Next)).toMatch(/ReportExtractionBudget$/);
      continue;
    }
    expect(next.Type).toBe("Pass");
    expect(branches[String(next.Next)].Resource).toBe(
      "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
    );
  }
});

test("extraction reports use independent capacity without Check authority", () => {
  const template = synth();
  const functions = template.findResources("AWS::Lambda::Function");
  const checkId = Object.keys(functions).find((id) =>
    /^ReviewStatus[A-F0-9]{8}$/.test(id),
  )!;
  const extractionId = Object.keys(functions).find((id) =>
    /^ExtractionStatus[A-F0-9]{8}$/.test(id),
  )!;
  expect(
    functions[checkId].Properties.ReservedConcurrentExecutions,
  ).toBeUndefined();
  expect(
    functions[extractionId].Properties.ReservedConcurrentExecutions,
  ).toBeUndefined();
  expect(functions[extractionId].Properties.Environment.Variables).toEqual({
    MAR_HANDLER_MODE: "extraction",
    MAR_LIFECYCLE_TABLE: "MultiAgentReviewerLifecycle",
    MAR_EXECUTION_PREFIX: expect.any(Object),
    MAR_BUCKET: "mar-v3-development-artifacts-333344445555",
    MAR_LOG_LEVEL: expect.any(Object),
  });
  expect(functions[extractionId].Properties.Code).toEqual(
    functions[checkId].Properties.Code,
  );

  const extractionRole =
    functions[extractionId].Properties.Role["Fn::GetAtt"][0];
  const policies = statementsForRole(template, extractionRole);
  const actions = policies.flatMap(actionsOf);
  expect(actions).toContain("states:DescribeExecution");
  expect(actions).not.toContain("states:GetExecutionHistory");
  for (const forbidden of [
    "ssm:",
    "lambda:",
    "ecs:",
    "ecr:",
    "states:StartExecution",
  ]) {
    expect(actions.join(" ")).not.toContain(forbidden);
  }
  for (const s of policies.filter((s) =>
    actionsOf(s).some((a) => a.startsWith("dynamodb:")),
  ))
    expect(JSON.stringify(s.Resource)).toContain("MultiAgentReviewerLifecycle");
  expect(objectPatterns(policies, "s3:PutObject")).toEqual([
    "runs/*/normalize/*/*/launch-evidence",
    "runs/*/normalize/*/*/result.json.gz",
  ]);
  expect(objectPatterns(policies, "s3:AbortMultipartUpload")).toEqual([]);

  for (const candidate of [template, synthCanary()]) {
    const machines = candidate.findResources(
      "AWS::StepFunctions::StateMachine",
    );
    for (const [name, machine] of Object.entries(machines)) {
      if (!/^(ReviewMachine|ResumeCanaryMachine)/.test(name)) continue;
      const parts = machine.Properties.DefinitionString["Fn::Join"][1];
      const uses = parts.flatMap((part: unknown, index: number) =>
        JSON.stringify(part).includes(extractionId) ? [index] : [],
      );
      expect(uses).toHaveLength(name.startsWith("ReviewMachine") ? 23 : 7);
      for (const index of uses) {
        expect(parts[index - 1]).toMatch(
          /ReportExtraction|ExtractRetryProbe|NormalizeRetryProbe|FinalizeRetryProbe/,
        );
      }
    }
  }
});

test("join reports both decisions without changing the handoff or blocking on telemetry failure", () => {
  let checked = 0;
  for (const definition of machineDefinitions(synthCanary()).filter((text) =>
    text.includes("MachinePrepare"),
  )) {
    const states = parseDefinition(definition).States as Record<string, any>;
    checked++;
    const gate = Object.entries(states).find(([name]) =>
      name.endsWith("ReconciliationGate"),
    )![1];
    for (const [target, decision] of [
      [gate.Choices[0].Next, "passed"],
      [gate.Default, "blocked"],
    ]) {
      const report = states[target];
      expect(report.Type).toBe("Task");
      expect(report.Resource).toBe(
        "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
      );
      expect(reportEvent(report).join).toEqual({
        decision,
        results: "{% $states.input.provider_results %}",
      });
      expect(reportEvent(report).execution_arn).toBe(
        "{% $states.context.Execution.Id %}",
      );
      expect(reportEvent(report).fixture_join).toBeUndefined();
      expect(report.Output).toBe("{% $states.input %}");
      expect(report.Catch[0].Next).toBe(report.Next);
      expect(report.Catch[0].Output).toBe("{% $states.input %}");
      if (decision === "passed")
        expect(codexStageTask(states, report.Next).Resource).toBe(
          "arn:aws:states:::ecs:runTask.sync",
        );
      else
        expect(states[report.Next].Error).toBe(
          "provider_reconciliation_failed",
        );
    }
  }
  expect(checked).toBe(2);
});

// Runs the Go bridge that decodes payloads with the real reporting API types.
// raw, when given, is passed verbatim instead of the JSON encoding of input.
function reportContract(args: string[], input: unknown, raw?: string): unknown {
  return JSON.parse(
    execFileSync(
      "go",
      ["run", "./infrastructure/test/reportcontract/main.go", ...args],
      {
        cwd: resolve(__dirname, "../.."),
        input: raw ?? JSON.stringify(input),
        encoding: "utf8",
      },
    ),
  );
}

test("join evaluates real boundary inputs and preserves Normalize handoff", async () => {
  const definition = machineDefinitions(synth()).find((text) =>
    text.includes("AdmissionDecision"),
  )!;
  const states = parseDefinition(definition).States as Record<string, any>;
  const gate = Object.entries(states).find(([name]) =>
    name.endsWith("ReconciliationGate"),
  )![1];
  const evaluate = (expression: string, input: unknown) =>
    jsonata(expression.slice(2, -2)).evaluate({}, { states: { input } });
  const branch = (
    extraction: unknown,
    reconciliation: unknown = "recorded",
    i = 0,
    extra: Record<string, unknown> = {},
  ) => ({
    reviewer_id: `claude-${i}`,
    provider: "claude",
    provider_attempt_id: `attempt-${i}`,
    reconciliation,
    extraction,
    ...extra,
  });
  const recorded = branch("recorded");
  // Outcomes are hand-authored from the boundary contract, not computed from
  // the condition under test. Only native reconciliation gates: a failed
  // extraction passes, and grouping then commits the failed aggregate that
  // blocks publication. Failed natives skip extraction.
  const cases: [string, unknown, number, boolean][] = [
    ["one recorded", [recorded], 1, true],
    [
      "every typed extraction status",
      [
        recorded,
        branch("failed", "recorded", 1),
        branch("skipped_native_failure", "recorded", 2),
        branch("recorded", "recorded", 3),
      ],
      4,
      true,
    ],
    [
      "unreconciled native",
      [
        recorded,
        branch("skipped_native_failure", "unreconciled", 1, {
          unreconciled_error: "States.Timeout",
        }),
      ],
      2,
      false,
    ],
    ["missing result", [recorded], 2, false],
    ["extra result", [recorded, recorded, recorded], 2, false],
    ["retry native", [recorded, branch("recorded", "retry")], 2, false],
    [
      "incorrect native field",
      [
        recorded,
        { ...recorded, reconciliation: undefined, native: "recorded" },
      ],
      2,
      false,
    ],
    ["bare boolean results", [true, true], 2, false],
    ["null result", [recorded, null], 2, false],
    ["string result", [recorded, "recorded"], 2, false],
    ["nested result", [recorded, [recorded]], 2, false],
    ["empty", [], 0, false],
    ["absent", undefined, 2, false],
    ["scalar object", recorded, 1, false],
    ["scalar string", "recorded", 1, false],
    ["forty instances", Array(40).fill(recorded), 40, true],
  ];
  let contracted = 0;
  for (const [name, results, count, passed] of cases) {
    const input = {
      run_id: "join-boundary",
      repository: "acme/widgets",
      pull_number: 7,
      bucket: "artifacts",
      provider_results: results,
      providers: Array.from({ length: count }, (_, i) => ({
        provider: "claude",
        reviewer_id: `claude-${i}`,
        provider_attempt_id: `attempt-${i}`,
      })),
      stored_input: { size_bytes: 42, sha256: "a".repeat(64) },
      normalization_attempt_id: "normalize-attempt",
      stage_agents: { normalization: "codex", combination: "codex" },
    };
    const actual = await evaluate(gate.Choices[0].Condition, input);
    expect({ name, passed: actual }).toEqual({ name, passed });
    // Non-array cases test the gate only. A Map produces an array; malformed
    // task payloads are rejected by the typed Lambda input, not coerced into
    // missing results. The reference engine is not an AWS task evaluator.
    if (!Array.isArray(results)) continue;
    const report = states[actual ? gate.Choices[0].Next : gate.Default];
    expect(reportEvent(report).join.decision).toBe(
      passed ? "passed" : "blocked",
    );
    expect(await evaluate(report.Output, input)).toEqual(input);
    expect(await evaluate(report.Catch[0].Output, input)).toEqual(input);
    expect(await evaluate(reportEvent(report).join.results, input)).toEqual(
      results,
    );
    // One passed and one blocked payload cross the real Go reporting types.
    if (
      name === "every typed extraction status" ||
      name === "unreconciled native"
    ) {
      const payload = plain(
        await evaluateField(reportEvent(report), {
          input,
          context: {
            Execution: { Id: EXECUTION, StartTime: "2026-10-11T11:00:00.000Z" },
          },
        }),
      );
      expect(reportContract(["join"], payload)).toEqual({
        execution_arn: EXECUTION,
        failed: !passed,
        decision: passed ? "passed" : "blocked",
        results,
      });
      contracted++;
    }
    if (passed) {
      expect(codexStageTask(states, report.Next).Resource).toBe(
        "arn:aws:states:::ecs:runTask.sync",
      );
      const request = codexStageTask(
        states,
        report.Next,
      ).Arguments.Overrides.ContainerOverrides[0].Environment.find(
        (item: any) => item.Name === "MAR_CLOUD_REQUEST",
      ).Value;
      for (const stored of [true, false]) {
        const control = {
          ...input,
          stored_input: stored ? input.stored_input : undefined,
        };
        expect(JSON.parse(await evaluate(request, control))).toEqual({
          run_id: input.run_id,
          agent: "codex",
          repository: input.repository,
          pull_number: 7,
          bucket: input.bucket,
          normalization_attempt_id: input.normalization_attempt_id,
          providers: stored ? null : input.providers,
          stored_input: stored ? input.stored_input : null,
          stored_input_path: "",
          fixture: false,
          skip_github: false,
        });
      }
    } else
      expect(states[report.Next].Error).toBe("provider_reconciliation_failed");
  }
  expect(contracted).toBe(2);
}, 60000);

type Failure = { Error: string; Cause?: string };
type TaskOutcome = { result: unknown } | { error: Failure };
interface BranchCall {
  state: string;
  kind:
    | "review"
    | "extract"
    | "normalize"
    | "finalize"
    | "reporting"
    | "reconciler";
  // Zero-based count of earlier calls of the same kind in this branch.
  index: number;
  args: any;
  input: any;
}

const EXECUTION = "arn:aws:states:us-east-1:333344445555:execution:m:e1";

function plain(value: unknown): unknown {
  return value === undefined ? undefined : JSON.parse(JSON.stringify(value));
}

async function evaluateField(
  value: unknown,
  states: Record<string, unknown>,
  variables: Record<string, unknown> = {},
): Promise<unknown> {
  if (typeof value === "string") {
    return value.startsWith("{%") && value.endsWith("%}")
      ? jsonata(value.slice(2, -2)).evaluate({}, { states, ...variables })
      : value;
  }
  if (Array.isArray(value)) {
    return Promise.all(
      value.map((item) => evaluateField(item, states, variables)),
    );
  }
  if (value && typeof value === "object") {
    const out: Record<string, unknown> = {};
    for (const [key, item] of Object.entries(value)) {
      out[key] = await evaluateField(item, states, variables);
    }
    return out;
  }
  return value;
}

function boundMachines(template: Template): Record<string, any> {
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  const find = (prefix: string) => {
    const entry = Object.entries(machines).find(([id]) =>
      id.startsWith(prefix),
    );
    return entry
      ? JSON.parse(binding(entry[1].Properties.DefinitionString))
      : undefined;
  };
  const canary = find("ResumeCanaryMachine");
  return {
    live: find("ReviewMachine")!,
    ...(canary ? { canary } : {}),
  };
}

// Identifies each Task by its bound resource, so a state that invokes the
// wrong function or task definition is classified as what it really targets.
function reportEvent(state: any): any {
  return state.Arguments?.MessageBody?.event ?? state.Arguments?.Payload;
}

function kindOf(state: any, args: any): BranchCall["kind"] {
  if (
    state.Resource === "arn:aws:states:::sqs:sendMessage.waitForTaskToken" &&
    String(args.QueueUrl).includes("ReviewStatusQueue")
  )
    return "reporting";
  const target = decodeURIComponent(
    String(args.FunctionName ?? args.TaskDefinition),
  );
  if (state.Resource === "arn:aws:states:::lambda:invoke") {
    if (
      target.includes('"ReviewStatus') ||
      target.includes('"ExtractionStatus')
    )
      return "reporting";
    if (target.includes('"LaunchReconciliation')) return "reconciler";
  }
  if (state.Resource === "arn:aws:states:::ecs:runTask.sync") {
    if (/"(Fixture)?ExtractTask/.test(target)) return "extract";
    if (/"(Fixture)?NormalizeTask/.test(target)) return "normalize";
    if (/"(Fixture)?FinalizeTask/.test(target)) return "finalize";
    if (/ReviewTask|LaunchFailedTask/.test(target)) return "review";
  }
  throw new Error(`unexpected task target ${target}`);
}

// Minimal interpreter for the Map item processor: evaluates the synthesized
// JSONata exactly and follows Choice/Catch transitions. Retries are modelled
// as the final outcome a responder returns after them.
async function runBranch(
  definition: Record<string, any>,
  execution: Record<string, unknown>,
  item: Record<string, unknown>,
  respond: (call: BranchCall) => TaskOutcome,
): Promise<{ result: any; calls: BranchCall[] }> {
  const map = Object.values(definition.States as Record<string, any>).find(
    (state) => state.Type === "Map",
  );
  const processor = map.ItemProcessor;
  const context = {
    Execution: { Id: EXECUTION, StartTime: "2026-10-11T11:00:00.000Z" },
    Map: { Item: { Value: item, Index: 0 } },
    // Retries are modelled as the final outcome, so each call is a first try.
    State: { RetryCount: 0 },
  };
  let input = plain(
    await evaluateField(map.ItemSelector, { input: execution, context }),
  );
  return runStateGraph(processor, context, input, respond);
}

// Shared interpreter for synthesized branch and aggregate control flow.
async function runStateGraph(
  processor: Record<string, any>,
  context: Record<string, any>,
  input: any,
  respond: (call: BranchCall) => TaskOutcome,
): Promise<{ result: any; calls: BranchCall[]; visited: string[] }> {
  const calls: BranchCall[] = [];
  context.Execution = {
    StartTime: "2026-10-11T11:00:00.000Z",
    ...context.Execution,
  };
  const variables: Record<string, unknown> = {};
  let name: string = processor.StartAt;
  const visited: string[] = [];
  for (let step = 0; step < 50; step++) {
    visited.push(name);
    const state = processor.States[name];
    if (state.Type === "Fail")
      return {
        result: { orchestration: "failed", error: state.Error },
        calls,
        visited,
      };
    if (state.Type === "Succeed")
      return {
        result: plain(
          await evaluateField(state.Output ?? "{% $states.input %}", {
            input,
            context,
          }),
        ),
        calls,
        visited,
      };
    context.State = {
      ...context.State,
      EnteredTime: "2026-10-11T12:00:00.000Z",
    };
    context.Task = { Token: "test-callback-token" };
    const states = { input, context };
    if (state.Type === "Choice") {
      let next: string | undefined = state.Default;
      for (const choice of state.Choices) {
        if (await evaluateField(choice.Condition, states)) {
          next = choice.Next;
          break;
        }
      }
      if (!next) throw new Error(`${name}: no choice matched`);
      name = next;
      continue;
    }
    if (state.Type === "Wait") {
      name = state.Next;
      continue;
    }
    if (state.Type === "Pass") {
      Object.assign(
        variables,
        await evaluateField(state.Assign ?? {}, states, variables),
      );
      input = plain(
        await evaluateField(state.Output ?? "{% $states.input %}", states),
      );
    } else if (state.Type === "Task") {
      const args: any = plain(
        await evaluateField(state.Arguments, states, variables),
      );
      const kind = kindOf(state, args);
      // Responders model the underlying Go report operation. SQS completion
      // carries its raw Result, whereas Lambda wraps extraction results in Payload.
      const queued =
        state.Resource === "arn:aws:states:::sqs:sendMessage.waitForTaskToken";
      if (queued) args.Payload = args.MessageBody.event;
      const index = calls.filter((call) => call.kind === kind).length;
      const call = { state: name, kind, index, args, input: plain(input) };
      calls.push(call);
      const outcome = respond(call);
      if ("error" in outcome) {
        const handler = (state.Catch ?? []).find((c: any) =>
          c.ErrorEquals.includes("States.ALL"),
        );
        if (!handler)
          throw new Error(`${name}: ${outcome.error.Error} uncaught`);
        input = plain(
          await evaluateField(handler.Output, {
            ...states,
            errorOutput: outcome.error,
          }),
        );
        name = handler.Next;
        continue;
      }
      input = plain(
        await evaluateField(state.Output ?? "{% $states.result %}", {
          ...states,
          result: queued
            ? ((outcome.result as any)?.Payload ?? outcome.result)
            : outcome.result,
        }),
      );
    } else {
      throw new Error(`${name}: unsupported state type ${state.Type}`);
    }
    if (state.End) return { result: input, calls, visited };
    name = state.Next;
  }
  throw new Error("branch did not finish");
}

function cloudRequest(args: any): unknown {
  return JSON.parse(
    args.Overrides.ContainerOverrides[0].Environment.find(
      (item: any) => item.Name === "MAR_CLOUD_REQUEST",
    ).Value,
  );
}

test("each branch extracts after its own review and maps every outcome to a typed result", async () => {
  const machines = boundMachines(synthCanary());
  const item = {
    provider: "claude",
    reviewer_id: "claude-medium",
    provider_attempt_id: "a0000000000000001",
  };
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    stage_agents: { normalization: "codex", combination: "codex" },
    providers: [item],
  };
  const identity = {
    reviewer_id: "claude-medium",
    provider: "claude",
    provider_attempt_id: "a0000000000000001",
  };
  const taskArn = "arn:aws:ecs:us-east-1:333344445555:task/c/0123abcd";
  const derived = (
    extraction: unknown,
    overrides: Record<string, unknown> = {},
  ): TaskOutcome => ({
    result: {
      Payload: {
        run_id: "r0000000000000001",
        branch: {
          ...identity,
          reconciliation: "recorded",
          extraction,
          ...overrides,
        },
      },
    },
  });
  const containerFailure = {
    Error: "States.TaskFailed",
    Cause: JSON.stringify({
      TaskArn: taskArn,
      StopCode: "EssentialContainerExited",
    }),
  };
  // Expected results are authored from the branch contract: only the trusted
  // reader's typed status for this branch survives; every other outcome is an
  // explicit failure.
  // The provider report's verified native outcome for this branch.
  const native = (
    outcome: string,
    overrides: Record<string, unknown> = {},
  ): TaskOutcome => ({
    result: {
      Payload: {
        run_id: "r0000000000000001",
        native: { ...identity, outcome, ...overrides },
      },
    },
  });
  const scenarios: Array<{
    name: string;
    responses: Partial<Record<BranchCall["kind"] | "progress", TaskOutcome>>;
    reconciliation: string;
    extraction: string;
    extracted: boolean;
    reported?: boolean;
    failure?: Failure;
    unreconciledError?: string;
  }> = [
    {
      name: "verified native failure reports its skip without a task",
      responses: {
        progress: native("failed"),
        reporting: derived("skipped_native_failure"),
      },
      reconciliation: "recorded",
      extraction: "skipped_native_failure",
      extracted: false,
      reported: true,
    },
    {
      name: "reconciled launch failure reports its skip without a task",
      responses: {
        review: { error: { Error: "States.TaskFailed", Cause: "pull" } },
        reconciler: {
          result: { Payload: { status: "recorded", launch_attempt: 0 } },
        },
        progress: native("failed"),
        reporting: derived("skipped_native_failure"),
      },
      reconciliation: "recorded",
      extraction: "skipped_native_failure",
      extracted: false,
      reported: true,
    },
    {
      name: "skip report unavailable after retries",
      responses: {
        progress: native("failed"),
        reporting: { error: { Error: "ReportFailed.service" } },
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: false,
      reported: true,
    },
    {
      name: "verified native success extracts",
      responses: {
        progress: native("success"),
        reporting: derived("recorded"),
      },
      reconciliation: "recorded",
      extraction: "recorded",
      extracted: true,
    },
    {
      name: "failure verified for another attempt still extracts",
      responses: {
        progress: native("failed", { provider_attempt_id: "a2" }),
        reporting: derived("skipped_native_failure"),
      },
      reconciliation: "recorded",
      extraction: "skipped_native_failure",
      extracted: true,
    },
    {
      name: "untyped native outcome still extracts",
      responses: {
        progress: native("skipped"),
        reporting: derived("recorded"),
      },
      reconciliation: "recorded",
      extraction: "recorded",
      extracted: true,
    },
    {
      name: "verified extraction",
      responses: { reporting: derived("recorded") },
      reconciliation: "recorded",
      extraction: "recorded",
      extracted: true,
    },
    {
      name: "committed failed extraction exits zero",
      responses: { reporting: derived("failed") },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "failed native skipped by extraction stage",
      responses: { reporting: derived("skipped_native_failure") },
      reconciliation: "recorded",
      extraction: "skipped_native_failure",
      extracted: true,
    },
    {
      name: "untyped reporting status",
      responses: { reporting: derived(true) },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "missing reporting branch",
      responses: { reporting: { result: { Payload: {} } } },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "status reported for another reviewer",
      responses: {
        reporting: derived("recorded", { reviewer_id: "claude-high" }),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "status reported for another attempt",
      responses: {
        reporting: derived("recorded", { provider_attempt_id: "a2" }),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "status reported with unreconciled native",
      responses: {
        reporting: derived("recorded", { reconciliation: "unreconciled" }),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "extraction launch failure",
      responses: {
        extract: {
          error: { Error: "ECS.AmazonECSException", Cause: "capacity" },
        },
        reporting: derived("failed"),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
      failure: { Error: "ECS.AmazonECSException", Cause: "capacity" },
    },
    {
      name: "extraction container failed before committing",
      responses: {
        extract: { error: containerFailure },
        reporting: derived("failed"),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
      failure: containerFailure,
    },
    {
      name: "extraction deadline",
      responses: {
        extract: { error: { Error: "States.Timeout" } },
        reporting: derived("failed"),
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
      failure: { Error: "States.Timeout" },
    },
    {
      name: "reporting unavailable after retries",
      responses: {
        reporting: { error: { Error: "Lambda.TooManyRequestsException" } },
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
    },
    {
      name: "caught failure and reporting unavailable",
      responses: {
        extract: { error: containerFailure },
        reporting: { error: { Error: "Lambda.Unknown" } },
      },
      reconciliation: "recorded",
      extraction: "failed",
      extracted: true,
      failure: containerFailure,
    },
    {
      name: "native launch failure reconciled as failed attempt",
      responses: {
        review: { error: { Error: "States.TaskFailed", Cause: "pull" } },
        reconciler: {
          result: { Payload: { status: "recorded", launch_attempt: 0 } },
        },
        reporting: derived("skipped_native_failure"),
      },
      reconciliation: "recorded",
      extraction: "skipped_native_failure",
      extracted: true,
    },
    {
      name: "unreconciled native",
      responses: {
        review: { error: { Error: "States.TaskFailed", Cause: "pull" } },
        reconciler: { error: { Error: "Lambda.Unknown", Cause: "secret" } },
      },
      reconciliation: "unreconciled",
      extraction: "skipped_native_failure",
      extracted: false,
      unreconciledError: "Lambda.Unknown",
    },
    {
      name: "progress report failure does not affect extraction",
      responses: {
        progress: { error: { Error: "Lambda.Unknown" } },
        reporting: derived("recorded"),
      },
      reconciliation: "recorded",
      extraction: "recorded",
      extracted: true,
    },
  ];
  let simulated = 0;
  for (const [machine, definition] of Object.entries(machines)) {
    const fixture = machine === "canary";
    for (const scenario of scenarios) {
      const { result, calls } = await runBranch(
        definition,
        execution,
        item,
        (call) => {
          if (call.kind === "reporting" && !call.args.Payload.extraction) {
            return scenario.responses.progress ?? { result: { Payload: {} } };
          }
          return scenario.responses[call.kind] ?? { result: {} };
        },
      );
      const label = `${machine}: ${scenario.name}`;
      const extracted = scenario.extracted;
      const reporting = scenario.responses.reporting;
      const reportError =
        reporting && "error" in reporting ? reporting.error.Error : undefined;
      // Exact typed branch fields; raw causes never enter Map output.
      expect({ label, result }).toEqual({
        label,
        result: {
          ...identity,
          reconciliation: scenario.reconciliation,
          extraction: scenario.extraction,
          ...(reportError ? { extraction_report_error: reportError } : {}),
          ...(scenario.unreconciledError
            ? { unreconciled_error: scenario.unreconciledError }
            : {}),
        },
      });
      const extracts = calls.filter((call) => call.kind === "extract");
      expect({ label, extracts: extracts.length }).toEqual({
        label,
        extracts: extracted ? 1 : 0,
      });
      const reports = calls.filter(
        (call) =>
          call.kind === "reporting" &&
          call.args.Payload.extraction &&
          !call.args.Payload.extraction.retry_probe,
      );
      const reported = extracted || scenario.reported === true;
      expect({ label, reports: reports.length }).toEqual({
        label,
        reports: reported ? 1 : 0,
      });
      // The Check update names this branch whenever the machine reports.
      for (const call of calls.filter(
        (call) => call.kind === "reporting" && !call.args.Payload.extraction,
      )) {
        expect(call.args.Payload.provider_branch).toEqual(identity);
      }
      if (!extracted) {
        if (reported) {
          expect(reports[0].args.Payload.extraction.task_failure).toBeNull();
        }
        continue;
      }
      expect(cloudRequest(extracts[0].args)).toEqual({
        agent: "codex",
        run_id: "r0000000000000001",
        bucket: "mar-artifacts",
        ...identity,
        normalization_attempt_id: "n0000000000000001",
        fixture,
        ...(fixture ? { product_outcome: "success" } : {}),
      });
      // The unmodified Step Functions error reaches the reporter; run, bucket
      // and attempt come from the execution input, not the payload.
      expect(reports[0].args.Payload).toEqual({
        execution_arn: EXECUTION,
        extraction: {
          ...identity,
          task_failure: scenario.failure
            ? {
                error: scenario.failure.Error,
                cause: scenario.failure.Cause ?? "",
              }
            : null,
        },
        // A first try, so every ReportFailed rerun remains.
        stage_started_at: "2026-10-11T12:00:00.000Z",
        execution_deadline: "2026-10-11T12:00:00.000Z",
      });
      // Extraction failures never reach the native launch reconciler.
      const afterReview = calls.slice(calls.indexOf(extracts[0]));
      expect(afterReview.some((call) => call.kind === "reconciler")).toBe(
        false,
      );
      expect(
        calls.some(
          (call) => call.kind === "reporting" && !call.args.Payload.extraction,
        ),
      ).toBe(true);
      simulated++;
    }
  }
  expect(simulated).toBe(2 * scenarios.filter((s) => s.extracted).length);
});

test("Normalize shares bounded pre-start pull recovery and fails closed", async () => {
  for (const [machine, definition] of Object.entries(
    boundMachines(synthCanary()),
  )) {
    for (const scenario of [
      "recovers",
      "exhausts",
      "started model",
      "probe unavailable",
      "invalid verdict",
    ]) {
      const execution = {
        run_id: "r000000000000001",
        bucket: "mar-artifacts",
        repository: "acme/widgets",
        pull_number: 7,
        normalization_attempt_id: "n000000000000001",
        stage_agents: { normalization: "codex", combination: "codex" },
        providers: [
          {
            provider: "claude",
            reviewer_id: "claude-low",
            provider_attempt_id: "a000000000000001",
          },
        ],
        ...(machine === "live"
          ? { stored_input: { size_bytes: 100, sha256: "a".repeat(64) } }
          : {}),
      };
      const states = definition.States as Record<string, any>;
      const start = Object.keys(states).find((name) =>
        name.endsWith("Normalize"),
      )!;
      let aggregateCommitted = false;
      const nativeCalls: BranchCall[] = [];
      let failureCause = "";
      const { result, calls, visited } = await runStateGraph(
        { ...definition, StartAt: start },
        {
          Execution: { Id: EXECUTION, StartTime: "2026-10-11T11:00:00.000Z" },
          State: { RetryCount: 0 },
        },
        execution,
        (call) => {
          if (call.kind === "normalize") {
            nativeCalls.push(call);
            // A full successful native invocation happens only after a proven
            // pre-start failure. A failure of started model work stays terminal.
            if (scenario === "recovers" && call.index === 1) {
              aggregateCommitted = true;
              return { result: {} };
            }
            const pinnedImage =
              states[
                `${machine === "live" ? "ReviewMachine" : "ResumeCanaryMachine"}NormalizeRetryProbe1`
              ].Arguments.Payload.normalization.task.image;
            failureCause = JSON.stringify({
              TaskArn:
                "arn:aws:ecs:us-east-1:333344445555:task/review/0123456789abcdef0123456789abcdef",
              ClusterArn: call.args.Cluster,
              TaskDefinitionArn: call.args.TaskDefinition,
              CreatedAt: 1789184759913,
              StoppedAt: 1789184824142,
              StopCode: "TaskFailedToStart",
              StoppedReason: "CannotPullContainerError: manifest unavailable",
              ...(scenario === "started model"
                ? { StartedAt: 1789184801158 }
                : {}),
              Containers: [
                { Name: "host", Image: pinnedImage, LastStatus: "STOPPED" },
              ],
              Overrides: call.args.Overrides,
            });
            return {
              error: { Error: "States.TaskFailed", Cause: failureCause },
            };
          }
          if (call.kind === "reporting" && call.args.Payload.normalization) {
            const decoded = reportContract(["normalization"], {
              event: call.args.Payload,
              execution,
            }) as any;
            expect(decoded.event.normalization.task_failure.error).toBe(
              "States.TaskFailed",
            );
            expect(decoded.event.normalization.task_failure.cause).toBe(
              failureCause,
            );
            expect(decoded.event.normalization.fixture).toBe(
              machine !== "live",
            );
            expect(decoded.event.normalization.skip_github).toBe(
              machine === "fixture",
            );
            expect(decoded.event.normalization.task.task_definition_arn).toBe(
              nativeCalls[0].args.TaskDefinition,
            );
            if (scenario === "probe unavailable")
              return { error: { Error: "Lambda.ServiceException" } };
            return {
              result: {
                Payload: {
                  normalization_retry:
                    scenario === "invalid verdict"
                      ? "true"
                      : decoded.result.normalization_retry,
                },
              },
            };
          }
          if (call.kind === "finalize") {
            expect(JSON.stringify(call.args)).not.toMatch(
              /normalization_failure|normalization_retry|CannotPullContainerError/,
            );
            return aggregateCommitted
              ? { result: {} }
              : {
                  error: {
                    Error: "States.TaskFailed",
                    Cause:
                      "normalization completion manifest was not committed",
                  },
                };
          }
          return { result: { Payload: {} } };
        },
      );
      const launches = calls.filter((c) => c.kind === "normalize");
      expect(launches).toHaveLength(
        scenario === "recovers" ? 2 : scenario === "exhausts" ? 3 : 1,
      );
      const waits = visited.filter((name) =>
        /NormalizeRetryWait\d+$/.test(name),
      );
      expect(waits.map((name) => states[name].Seconds)).toEqual(
        scenario === "recovers"
          ? [15]
          : scenario === "exhausts"
            ? [15, 30]
            : [],
      );
      // Recovered input carries no stale failure into the next task or status;
      // all launched native aggregate inputs remain the original exact input.
      const expectedRequest = {
        agent: "codex",
        run_id: execution.run_id,
        bucket: execution.bucket,
        repository: execution.repository,
        pull_number: 7,
        normalization_attempt_id: execution.normalization_attempt_id,
        providers: machine === "live" ? null : execution.providers,
        stored_input:
          machine === "live"
            ? { size_bytes: 100, sha256: "a".repeat(64) }
            : null,
        stored_input_path: "",
        fixture: machine !== "live",
        skip_github: false,
      };
      for (const launch of launches) {
        expect(cloudRequest(launch.args)).toEqual(expectedRequest);
        expect(
          states[launch.state].Retry.flatMap((r: any) => r.ErrorEquals),
        ).not.toContain("States.TaskFailed");
      }
      expect(calls.filter((c) => c.kind === "finalize")).toHaveLength(1);
      expect(visited.some((name) => name.endsWith("NormalizeComplete"))).toBe(
        true,
      );
      expect(result.orchestration).toBe(
        scenario === "recovers" ? "completed" : "failed",
      );
      if (scenario !== "recovers")
        expect(result.error).toBe("finalizer_failed");
      // Inspect the actual synthesized retry-input projection, not a duplicate
      // cleanup implementation: both stale fields must be removed.
      const clean = Object.values(states).find(
        (state: any) =>
          state.Type === "Pass" &&
          String(state.Output).includes('"normalization_failure"') &&
          String(state.Output).includes("$sift"),
      ) as any;
      expect(
        await evaluateField(clean.Output, {
          input: {
            ...execution,
            normalization_failure: { Error: "old" },
            normalization_retry: true,
          },
        }),
      ).toEqual(execution);
    }
  }
}, 60000);

test("Finalize retries only proven pre-start pulls and preserves publication routing", async () => {
  const template = synthCanary("acme/canary", completionTestImages);
  const machines = boundMachines(template);
  const taskDefinitions = template.findResources("AWS::ECS::TaskDefinition");
  for (const [machine, definition] of Object.entries(machines)) {
    const fixture = machine !== "live";
    const skipGitHub = false;
    const states = definition.States as Record<string, any>;
    const start = Object.keys(states).find((name) =>
      name.endsWith("Finalize"),
    )!;
    const prefix = start.slice(0, -"Finalize".length);
    const probe = states[`${prefix}FinalizeRetryProbe1`];
    const expectedImage = probe.Arguments.Payload.finalization.task.image;
    const taskDefinition = Object.entries(taskDefinitions).find(([id]) =>
      id.startsWith(skipGitHub ? "FixtureFinalizeTask" : "FinalizeTask"),
    )![1];
    expect(expectedImage).toBe(
      binding(taskDefinition.Properties.ContainerDefinitions[0].Image),
    );
    expect(probe.Arguments.Payload.finalization.task.task_definition_arn).toBe(
      states[start].Arguments.TaskDefinition,
    );
    // Role and network are those of the actual finalizer, never a model task.
    expect(JSON.stringify(taskDefinition.Properties.TaskRoleArn)).toContain(
      skipGitHub ? "FixtureFinalizeTask" : "FinalizeTask",
    );
    for (const scenario of [
      "success",
      "recovers",
      "third succeeds",
      "exhausts",
      "started",
      "probe unavailable",
      "invalid verdict",
      "foreign request",
      "application failure",
      "ambiguous ECS unknown",
      "ambiguous ECS server",
    ]) {
      const execution = {
        run_id: "r000000000000001",
        bucket: "mar-artifacts",
        repository: "acme/canary",
        pull_number: 7,
        normalization_attempt_id: "n000000000000001",
        providers: [
          {
            provider: "claude",
            reviewer_id: "claude-low",
            provider_attempt_id: "a000000000000001",
            ...(fixture ? { product_outcome: "success" } : {}),
          },
        ],
        ...(fixture
          ? {}
          : {
              stored_input: { size_bytes: 100, sha256: "a".repeat(64) },
              stored_input_path: "recovery/1/execution-input.json",
            }),
      };
      let launched = 0;
      let published = false;
      let failureCause = "";
      const { result, calls, visited } = await runStateGraph(
        { ...definition, StartAt: start },
        { Execution: { Id: EXECUTION }, State: { RetryCount: 0 } },
        execution,
        (call) => {
          if (call.kind === "finalize") {
            launched++;
            expect(JSON.stringify(call.args)).not.toMatch(
              /finalization_failure|finalization_retry|CannotPullContainerError/,
            );
            if (
              scenario === "success" ||
              (scenario === "recovers" && launched === 2) ||
              (scenario === "third succeeds" && launched === 3)
            ) {
              published = true;
              return { result: {} };
            }
            const overrides = structuredClone(call.args.Overrides);
            if (scenario === "foreign request") {
              const env = overrides.ContainerOverrides[0].Environment.find(
                (e: any) => e.Name === "MAR_CLOUD_REQUEST",
              );
              env.Value = JSON.stringify({
                ...JSON.parse(env.Value),
                normalization_attempt_id: "foreignnorm00001",
              });
            }
            failureCause = JSON.stringify({
              TaskArn:
                "arn:aws:ecs:us-east-1:333344445555:task/review/0123456789abcdef0123456789abcdef",
              ClusterArn: call.args.Cluster,
              TaskDefinitionArn: call.args.TaskDefinition,
              CreatedAt: 1789184759913,
              StoppedAt: 1789184824142,
              StopCode:
                scenario === "application failure"
                  ? "EssentialContainerExited"
                  : "TaskFailedToStart",
              StoppedReason: "CannotPullContainerError: manifest unavailable",
              ...(scenario === "started" ? { StartedAt: 1789184801158 } : {}),
              Containers: [
                { Name: "host", Image: expectedImage, LastStatus: "STOPPED" },
              ],
              Overrides: overrides,
            });
            return {
              error: {
                Error:
                  scenario === "ambiguous ECS unknown"
                    ? "AmazonECS.Unknown"
                    : scenario === "ambiguous ECS server"
                      ? "ECS.ServerException"
                      : "States.TaskFailed",
                Cause: failureCause,
              },
            };
          }
          if (call.kind === "reporting" && call.args.Payload.finalization) {
            const decoded = reportContract(["finalization"], {
              event: call.args.Payload,
              execution,
            }) as any;
            expect(decoded.event.finalization.task_failure.cause).toBe(
              failureCause,
            );
            expect(decoded.event.finalization.fixture).toBe(fixture);
            expect(decoded.event.finalization.skip_github).toBe(skipGitHub);
            expect(decoded.result.status).toBeUndefined();
            expect(published).toBe(false);
            if (scenario === "probe unavailable")
              return { error: { Error: "Lambda.ServiceException" } };
            return {
              result: {
                Payload: {
                  finalization_retry:
                    scenario === "invalid verdict"
                      ? "true"
                      : decoded.result.finalization_retry,
                },
              },
            };
          }
          expect(call.kind).toBe("reporting");
          expect(call.args.Payload.failed === true).toBe(!published);
          expect(call.input).not.toHaveProperty("finalization_failure");
          expect(call.input).not.toHaveProperty("finalization_retry");
          return { result: { Payload: {} } };
        },
      );
      const recovered = ["success", "recovers", "third succeeds"].includes(
        scenario,
      );
      const launches = calls.filter((call) => call.kind === "finalize");
      expect(launches).toHaveLength(
        scenario === "recovers"
          ? 2
          : ["exhausts", "third succeeds"].includes(scenario)
            ? 3
            : 1,
      );
      expect(
        visited
          .filter((name) => /FinalizeRetryWait\d$/.test(name))
          .map((name) => states[name].Seconds),
      ).toEqual(
        launches.length === 3 ? [15, 30] : launches.length === 2 ? [15] : [],
      );
      if (machine !== "fixture")
        expect(visited.some((name) => name.endsWith("ReportComplete"))).toBe(
          recovered,
        );
      // A previously committed normalization manifest cannot make any failed
      // finalizer route through ReportComplete or publish success.
      if (machine !== "fixture")
        expect(visited.some((name) => name.endsWith("ReportFailure"))).toBe(
          !recovered,
        );
      expect(result.orchestration).toBe(recovered ? "completed" : "failed");
      for (const launch of launches) {
        expect(cloudRequest(launch.args)).toEqual(
          cloudRequest(launches[0].args),
        );
        expect(cloudRequest(launch.args)).toEqual({
          run_id: execution.run_id,
          bucket: execution.bucket,
          repository: execution.repository,
          pull_number: 7,
          normalization_attempt_id: execution.normalization_attempt_id,
          stored_input: fixture ? null : execution.stored_input,
          stored_input_path: fixture ? "" : execution.stored_input_path,
          providers: fixture ? execution.providers : null,
          fixture,
          skip_github: skipGitHub,
          redrive_count: 0,
        });
        expect(launch.args.TaskDefinition).toBe(
          launches[0].args.TaskDefinition,
        );
        expect(states[launch.state].TimeoutSeconds).toBe(300);
        expect(
          launch.args.NetworkConfiguration.AwsvpcConfiguration.SecurityGroups,
        ).toEqual(
          states[start].Arguments.NetworkConfiguration.AwsvpcConfiguration
            .SecurityGroups,
        );
        expect(JSON.stringify(launch.args.NetworkConfiguration)).toContain(
          "FinalizerSg",
        );
        expect(
          launch.args.Overrides.ContainerOverrides[0].Environment.find(
            (e: any) => e.Name === "MAR_EXECUTION_DEADLINE",
          ).Value,
        ).toBe("2026-10-11T12:00:00.000Z");
        expect(states[launch.state].Retry).toBeUndefined();
      }
      expect(
        calls.some((c) => ["review", "extract", "normalize"].includes(c.kind)),
      ).toBe(false);
    }
  }
}, 90000);

test("a proven pre-start extraction pull retries without retaining the old failure", async () => {
  const identity = {
    provider: "claude",
    reviewer_id: "claude-low",
    provider_attempt_id: "a0000000000000001",
  };
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    stage_agents: { normalization: "codex", combination: "codex" },
    providers: [identity],
  };
  for (const definition of Object.values(boundMachines(synthCanary()))) {
    for (const recover of [true, false]) {
      const { result, calls } = await runBranch(
        definition,
        execution,
        identity,
        (call) => {
          if (call.kind === "extract" && (call.index === 0 || !recover)) {
            return {
              error: {
                Error: "States.TaskFailed",
                Cause: `pre-start-${call.index}`,
              },
            };
          }
          if (
            call.kind === "reporting" &&
            call.args.Payload.extraction?.retry_probe
          ) {
            reportContract([], call.args.Payload);
            return { result: { Payload: { extraction_retry: true } } };
          }
          if (call.kind === "reporting" && call.args.Payload.extraction) {
            return {
              result: {
                Payload: {
                  branch: {
                    ...identity,
                    reconciliation: "recorded",
                    extraction: recover ? "recorded" : "failed",
                  },
                },
              },
            };
          }
          return { result: {} };
        },
      );
      expect(calls.filter((call) => call.kind === "extract")).toHaveLength(
        recover ? 2 : 3,
      );
      expect(
        calls.filter(
          (call) =>
            call.kind === "reporting" &&
            call.args.Payload.extraction?.retry_probe,
        ),
      ).toHaveLength(recover ? 1 : 2);
      const reports = calls.filter((call) =>
        call.state.endsWith("ReportExtraction"),
      );
      expect(reports).toHaveLength(1);
      expect(reports[0].args.Payload.extraction.task_failure).toEqual(
        recover ? null : { error: "States.TaskFailed", cause: "pre-start-2" },
      );
      expect(result).toEqual({
        ...identity,
        reconciliation: "recorded",
        extraction: recover ? "recorded" : "failed",
      });
    }
  }
});

test("relaunch loop is bounded by the launch-attempt contract and names each unreconciled cause", async () => {
  const schema = JSON.parse(
    readFileSync(
      resolve(
        __dirname,
        "../../schemas/provider-launch-evidence.v1.schema.json",
      ),
      "utf8",
    ),
  );
  const launches = schema.properties.launch_attempt.maximum + 1;
  const machines = boundMachines(synthCanary());
  for (const definition of Object.values(machines)) {
    const map = Object.values(definition.States as Record<string, any>).find(
      (state) => state.Type === "Map",
    );
    const names = Object.keys(map.ItemProcessor.States);
    for (const provider of ["Codex", "Claude", "Antigravity", "Grok", "Muse"]) {
      for (const kind of ["Review", "Reconcile"]) {
        const pattern = new RegExp(`Machine${provider}${kind}\\d+$`);
        expect({
          provider,
          kind,
          count: names.filter((name) => pattern.test(name)).length,
        }).toEqual({ provider, kind, count: launches });
      }
    }
  }
  const item = {
    provider: "claude",
    reviewer_id: "claude-medium",
    provider_attempt_id: "a0000000000000001",
  };
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    stage_agents: { normalization: "codex", combination: "codex" },
    providers: [item],
  };
  const retry = (next: number): TaskOutcome => ({
    result: { Payload: { status: "retry", launch_attempt: next } },
  });
  const recorded = (attempt: number): TaskOutcome => ({
    result: { Payload: { status: "recorded", launch_attempt: attempt } },
  });
  // Expected routes are authored from the reconciler contract: "retry" relaunches
  // with the next attempt, "recorded" proceeds to extraction, and anything
  // else, including retry on the last attempt, is unreconciled.
  const scenarios: Array<{
    name: string;
    failedLaunches: number;
    reconciler: TaskOutcome[];
    reviews: number;
    result: Record<string, unknown>;
  }> = [
    {
      name: "relaunch succeeds",
      failedLaunches: 1,
      reconciler: [retry(1)],
      reviews: 2,
      result: { reconciliation: "recorded", extraction: "recorded" },
    },
    {
      name: "failed attempt recorded on the last launch",
      failedLaunches: launches,
      reconciler: [retry(1), retry(2), recorded(2)],
      reviews: launches,
      result: { reconciliation: "recorded", extraction: "recorded" },
    },
    {
      name: "retry on the last launch",
      failedLaunches: launches,
      reconciler: [retry(1), retry(2), retry(3)],
      reviews: launches,
      result: {
        reconciliation: "unreconciled",
        extraction: "skipped_native_failure",
        unreconciled_error: "InvalidReconciliationResult",
      },
    },
    {
      name: "unknown reconciler status",
      failedLaunches: 1,
      reconciler: [{ result: { Payload: { status: "bogus" } } }],
      reviews: 1,
      result: {
        reconciliation: "unreconciled",
        extraction: "skipped_native_failure",
        unreconciled_error: "InvalidReconciliationResult",
      },
    },
    {
      name: "transient failure after retries on a relaunch",
      failedLaunches: 2,
      reconciler: [
        retry(1),
        { error: { Error: "ReconciliationTransient", Cause: "storage" } },
      ],
      reviews: 2,
      result: {
        reconciliation: "unreconciled",
        extraction: "skipped_native_failure",
        unreconciled_error: "ReconciliationTransient",
      },
    },
    {
      name: "reconciler deadline",
      failedLaunches: 1,
      reconciler: [{ error: { Error: "States.Timeout" } }],
      reviews: 1,
      result: {
        reconciliation: "unreconciled",
        extraction: "skipped_native_failure",
        unreconciled_error: "States.Timeout",
      },
    },
  ];
  for (const [machine, definition] of Object.entries(machines)) {
    for (const scenario of scenarios) {
      const label = `${machine}: ${scenario.name}`;
      const { result, calls } = await runBranch(
        definition,
        execution,
        item,
        (call) => {
          if (call.kind === "review")
            return call.index < scenario.failedLaunches
              ? { error: { Error: "States.TaskFailed", Cause: "pull" } }
              : { result: {} };
          if (call.kind === "reconciler")
            return scenario.reconciler[call.index];
          if (call.kind === "reporting" && call.args.Payload.extraction)
            return {
              result: {
                Payload: {
                  branch: {
                    ...item,
                    reconciliation: "recorded",
                    extraction: "recorded",
                  },
                },
              },
            };
          return { result: { Payload: {} } };
        },
      );
      expect({ label, result }).toEqual({
        label,
        result: { ...item, ...scenario.result },
      });
      const reviews = calls.filter((call) => call.kind === "review");
      const reconciles = calls.filter((call) => call.kind === "reconciler");
      expect({ label, reviews: reviews.length }).toEqual({
        label,
        reviews: scenario.reviews,
      });
      // Every relaunch is a distinct state with an identical review request,
      // and each reconciler call names its own zero-based launch attempt.
      expect(new Set(reviews.map((call) => call.state)).size).toBe(
        reviews.length,
      );
      for (const review of reviews)
        expect(cloudRequest(review.args)).toEqual(
          cloudRequest(reviews[0].args),
        );
      expect(
        reconciles.map((call) => call.args.Payload.launch_attempt),
      ).toEqual(scenario.reconciler.map((_, attempt) => attempt));
      expect(calls.filter((call) => call.kind === "extract").length).toBe(
        scenario.result.reconciliation === "recorded" ? 1 : 0,
      );
    }
    // A provider without a launch flow is unreconciled without any task call.
    const { result, calls } = await runBranch(
      definition,
      { ...execution, providers: [{ ...item, provider: "unknown" }] },
      { ...item, provider: "unknown" },
      () => {
        throw new Error("unexpected task call");
      },
    );
    expect(calls).toEqual([]);
    expect(result).toEqual({
      ...item,
      provider: "unknown",
      reconciliation: "unreconciled",
      extraction: "skipped_native_failure",
      unreconciled_error: "unknown_provider",
    });
  }
});

test("fixture uncommitted outcome reaches the provider_reconciliation_failed terminal error", async () => {
  const fixture = boundMachines(synthCanary()).canary;
  const top = fixture.States as Record<string, any>;
  const map = Object.values(top).find((state) => state.Type === "Map");
  const providers = ["codex", "claude", "antigravity", "grok", "muse"].map(
    (provider, i) => ({
      provider,
      reviewer_id: provider,
      provider_attempt_id: `a000000000000000${i}`,
      product_outcome: provider === "grok" ? "uncommitted" : "success",
    }),
  );
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    providers,
  };
  // Follows the join gate through its non-blocking reporting task.
  const afterGate = async (input: unknown) => {
    let name: string = map.Next;
    while (top[name].Type === "Choice") {
      const state = top[name];
      let next = state.Default;
      for (const choice of state.Choices)
        if (await evaluateField(choice.Condition, { input })) {
          next = choice.Next;
          break;
        }
      name = next;
    }
    const report = top[name];
    expect(report.Type).toBe("Task");
    expect(reportEvent(report).fixture_join).toBeUndefined();
    return top[report.Next];
  };
  for (const uncommitted of [true, false]) {
    const results = [];
    for (const item of providers) {
      const failing = uncommitted && item.product_outcome === "uncommitted";
      const { result, calls } = await runBranch(
        fixture,
        execution,
        item,
        (call) => {
          if (call.kind === "review") {
            expect(cloudRequest(call.args)).toMatchObject({
              product_outcome: item.product_outcome,
              fixture: true,
            });
            // The fixture review exits non-zero without committing a manifest.
            return failing
              ? { error: { Error: "States.TaskFailed", Cause: "exit 1" } }
              : { result: {} };
          }
          // The reconciler's classified failure for a started task that
          // committed no completion manifest.
          if (call.kind === "reconciler")
            return {
              error: { Error: "reconciliationFailure", Cause: "no manifest" },
            };
          if (call.kind === "reporting")
            return {
              result: {
                Payload: {
                  branch: {
                    reviewer_id: item.reviewer_id,
                    provider: item.provider,
                    provider_attempt_id: item.provider_attempt_id,
                    reconciliation: "recorded",
                    extraction: "recorded",
                  },
                },
              },
            };
          return { result: {} };
        },
      );
      expect(calls.some((call) => call.kind === "reconciler")).toBe(failing);
      results.push(result);
    }
    const joined = plain(
      await evaluateField(map.Output, { input: execution, result: results }),
    );
    const terminal = await afterGate(joined);
    if (uncommitted) {
      expect(results[3]).toMatchObject({
        reconciliation: "unreconciled",
        unreconciled_error: "reconciliationFailure",
      });
      expect(terminal).toMatchObject({
        Type: "Fail",
        Error: "provider_reconciliation_failed",
      });
    } else {
      // Without the injected outcome the same run reaches grouping.
      expect(terminal.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
      expect(binding(terminal.Arguments.TaskDefinition)).toContain(
        "FixtureNormalizeTask",
      );
    }
  }
});

test("synthesized extraction handoff round-trips the actual Go reporting API", async () => {
  const item = {
    provider: "claude",
    reviewer_id: "claude-medium",
    provider_attempt_id: "a0000000000000001",
  };
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    stage_agents: { normalization: "codex", combination: "codex" },
    providers: [item],
  };
  for (const [machine, definition] of Object.entries(
    boundMachines(synthCanary()),
  )) {
    // A Go-verified committed native failure skips the extraction task on
    // both live and canary machines; the extraction report still decodes as usual.
    const { calls } = await runBranch(definition, execution, item, (call) => {
      if (call.kind === "reporting" && !call.args.Payload.extraction)
        return {
          result: {
            Payload: reportContract(["provider", "failed"], call.args.Payload),
          },
        };
      if (call.kind === "reporting")
        return {
          result: { Payload: reportContract([], call.args.Payload) },
        };
      return { result: {} };
    });
    expect({
      machine,
      extracts: calls.filter((call) => call.kind === "extract").length,
    }).toEqual({ machine, extracts: 0 });
    for (const failed of [false, true]) {
      let serializedBranch: unknown;
      let decoded: any;
      const { result } = await runBranch(
        definition,
        execution,
        item,
        (call) => {
          if (call.kind === "extract" && failed)
            return { error: { Error: "States.Timeout", Cause: "deadline" } };
          if (call.kind === "reporting" && call.args.Payload.extraction) {
            // The whole Payload decodes strictly as the reporting event.
            decoded = reportContract([], call.args.Payload);
            serializedBranch = decoded.branch;
            return { result: { Payload: { branch: serializedBranch } } };
          }
          return { result: {} };
        },
      );
      expect(serializedBranch).toEqual({
        ...item,
        reconciliation: "recorded",
        extraction: failed ? "failed" : "recorded",
      });
      expect(result).toEqual(serializedBranch);
      expect(decoded.execution_arn).toBe(EXECUTION);
      expect(decoded.stage_started_at).toBe("2026-10-11T12:00:00.000Z");
    }
  }
}, 60000);

test("siblings finish independently and the join admits failed extraction to grouping", async () => {
  const machines = boundMachines(synthCanary());
  for (const definition of Object.values(machines)) {
    const top = definition.States as Record<string, any>;
    const [mapName, map] = Object.entries(top).find(
      ([, state]) => state.Type === "Map",
    )!;
    expect(map.MaxConcurrency).toBe(40);
    // Extraction runs inside each branch, so no branch waits for siblings
    // before extracting; only grouping waits for the whole Map.
    const branchStates = map.ItemProcessor.States as Record<string, any>;
    const extracts = Object.entries(branchStates).filter(([name]) =>
      name.endsWith("Extract"),
    );
    expect(extracts).toHaveLength(
      Object.keys(top).some((name) => name.endsWith("CanaryTarget")) ? 1 : 5,
    );
    for (const [name, state] of Object.entries(top)) {
      if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") continue;
      expect(name).not.toMatch(/Extract$/);
    }
    // Any uncaught branch failure would fail the Map and cancel siblings.
    for (const [name, state] of Object.entries(branchStates)) {
      if (state.Type !== "Task") continue;
      expect({
        name,
        caught: (state.Catch ?? []).some((c: any) =>
          c.ErrorEquals.includes("States.ALL"),
        ),
      }).toEqual({ name, caught: true });
    }
    const providers = ["codex", "claude", "grok", "antigravity"].map(
      (provider, i) => ({
        provider,
        reviewer_id: `${provider}-high`,
        provider_attempt_id: `a000000000000000${i}`,
      }),
    );
    const execution = {
      run_id: "r0000000000000001",
      bucket: "mar-artifacts",
      repository: "acme/widgets",
      pull_number: 7,
      normalization_attempt_id: "n0000000000000001",
      stage_agents: { normalization: "codex", combination: "codex" },
      providers,
    };
    const statuses: Record<string, unknown> = {
      codex: "recorded",
      claude: "failed",
      grok: "skipped_native_failure",
      antigravity: "recorded",
    };
    const results = [];
    for (const item of providers) {
      const { result } = await runBranch(definition, execution, item, (call) =>
        call.kind === "reporting" && call.args.Payload.extraction
          ? {
              result: {
                Payload: {
                  branch: {
                    reviewer_id: item.reviewer_id,
                    provider: item.provider,
                    provider_attempt_id: item.provider_attempt_id,
                    reconciliation: "recorded",
                    extraction: statuses[item.provider],
                  },
                },
              },
            }
          : { result: { Payload: {} } },
      );
      results.push(result);
    }
    expect(results.map((result) => result.extraction)).toEqual([
      "recorded",
      "failed",
      "skipped_native_failure",
      "recorded",
    ]);
    const joined = { ...execution, provider_results: results };
    const outputs = await evaluateField(map.Output, {
      input: execution,
      result: results,
    });
    expect(plain(outputs)).toEqual(joined);
    const gate = top[map.Next];
    expect(gate.Type).toBe("Choice");
    expect(
      await evaluateField(gate.Choices[0].Condition, { input: joined }),
    ).toBe(true);
    const unreconciled = {
      ...joined,
      provider_results: [
        ...results.slice(0, 3),
        {
          ...results[3],
          reconciliation: "unreconciled",
          extraction: "skipped_native_failure",
        },
      ],
    };
    expect(
      await evaluateField(gate.Choices[0].Condition, { input: unreconciled }),
    ).toBe(false);
    expect(mapName).toMatch(/Providers$/);
  }
});

test("extraction, grouping, and reporting get only stage-scoped artifact and credential access", () => {
  const template = synthCanary();
  const tasks = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  );
  const task = (prefix: string) =>
    tasks.find(([id]) => id.startsWith(prefix))![1];
  const access = (prefix: string) => {
    const statements = statementsForRole(template, taskRoleId(task(prefix)));
    return {
      reads: objectPatterns(statements, "s3:GetObject"),
      writes: objectPatterns(statements, "s3:PutObject"),
    };
  };
  const native = [
    "runs/*/review/*/*/*/result.json.gz",
    "runs/*/review/*/*/*/evidence/launch/*.json",
  ];
  const extraction = [
    "runs/*/normalize/*/*/launch-evidence",
    "runs/*/normalize/*/*/result.json.gz",
  ];
  const consolidate = ["runs/*/consolidate/*/result.json.gz"];
  const normalizeCommits = ["runs/*/normalize/*/*/result.json.gz"];
  for (const prefix of ["ExtractTask", "FixtureExtractTask"]) {
    expect(access(prefix)).toEqual({
      reads: [
        ...native,
        ...normalizeCommits,
        "runs/*/prepare/result.json.gz",
      ].sort(),
      writes: [
        ...(prefix === "ExtractTask"
          ? ["runs/*/normalize/*/*/output/??????.gz"]
          : []),
        "runs/*/normalize/*/*/result.json.gz",
      ],
    });
  }
  for (const prefix of ["NormalizeTask", "FixtureNormalizeTask"]) {
    expect(access(prefix)).toEqual({
      reads: [
        "runs/*/recovery/*/execution-input.json",
        "deployments/*.json",
        "runs/*/execution-input.json",
        ...native,
        ...extraction,
        ...consolidate,
        "runs/*/prepare/result.json.gz",
      ].sort(),
      writes: [
        ...(prefix === "NormalizeTask"
          ? ["runs/*/consolidate/*/output/??????.gz"]
          : []),
        "runs/*/consolidate/*/result.json.gz",
      ],
    });
  }
  // Native reviewers never see or write normalizer artifacts.
  for (const [id, resource] of tasks) {
    if (!/ReviewTask/.test(id)) continue;
    const statements = JSON.stringify(
      statementsForRole(template, taskRoleId(resource)),
    );
    expect({
      id,
      extraction: statements.includes("runs/*/normalize/"),
    }).toEqual({
      id,
      extraction: false,
    });
  }
  // Extraction shares the normalizer image and model credentials, nothing more.
  const container = (prefix: string) =>
    task(prefix).Properties.ContainerDefinitions[0];
  const volumes = (prefix: string) => task(prefix).Properties.Volumes;
  expect(binding(container("ExtractTask").Image)).toBe(
    binding(container("NormalizeTask").Image),
  );
  expect(container("ExtractTask").Command).toEqual(["cloud-stage", "extract"]);
  expect(container("FixtureExtractTask").Command).toEqual([
    "cloud-stage",
    "extract",
  ]);
  expect(volumes("ExtractTask")).toEqual(volumes("NormalizeTask"));
  expect(JSON.stringify(volumes("ExtractTask"))).toContain("AuthFsCodex");
  expect(JSON.stringify(volumes("ExtractTask"))).toContain(
    "EFSVolumeConfiguration",
  );
  for (const prefix of ["ExtractTask", "FixtureExtractTask"]) {
    expect(container(prefix).Secrets).toBeUndefined();
    expect(container(prefix).Environment).toEqual([
      { Name: "MAR_TASK_TYPE", Value: prefix },
      ...(prefix === "ExtractTask"
        ? [{ Name: "MAR_STAGE_AGENT", Value: "codex" }]
        : []),
      { Name: "MAR_LIFECYCLE_TABLE", Value: "MultiAgentReviewerLifecycle" },
      { Name: "MAR_LOG_LEVEL", Value: expect.any(Object) },
    ]);
  }
  expect(JSON.stringify(volumes("FixtureExtractTask"))).not.toContain(
    "EFSVolumeConfiguration",
  );
  expect(binding(container("FixtureExtractTask").Image)).toBe(
    binding(container("FixtureNormalizeTask").Image),
  );
  expect(task("ExtractTask").Properties.TaskRoleArn).not.toEqual(
    task("NormalizeTask").Properties.TaskRoleArn,
  );

  // Both workflows may invoke reporting for extraction status, and reporting
  // may describe executions of both, never other workflows.
  const machines = Object.entries(
    template.findResources("AWS::StepFunctions::StateMachine"),
  );
  const reportingLogicalId = Object.keys(
    template.findResources("AWS::Lambda::Function"),
  ).find((id) => id.startsWith("ReviewStatus"))!;
  for (const prefix of ["ReviewMachine", "ResumeCanaryMachine"]) {
    const [, machine] = machines.find(([id]) => id.startsWith(prefix))!;
    const role = machine.Properties.RoleArn["Fn::GetAtt"][0];
    const invokes = statementsForRole(template, role)
      .filter((s) => actionsOf(s).includes("lambda:InvokeFunction"))
      .flatMap((s) => [s.Resource].flat())
      .map(binding)
      .join(" ");
    expect(decodeURIComponent(invokes)).not.toContain(
      `"${reportingLogicalId}"`,
    );
    const sends = statementsForRole(template, role).filter((s) =>
      actionsOf(s).includes("sqs:SendMessage"),
    );
    expect(JSON.stringify(sends)).toContain("ReviewStatusQueue");
  }
  const describe = Object.entries(template.findResources("AWS::IAM::Policy"))
    .filter(([id]) => id.startsWith("ReviewStatusExecutionRead"))
    .flatMap(([, policy]) => policy.Properties.PolicyDocument.Statement)
    .filter((s) => actionsOf(s).includes("states:DescribeExecution"));
  expect(describe).toHaveLength(1);
  const described = decodeURIComponent(
    [describe[0].Resource].flat().map(binding).join(" "),
  );
  expect(described).toContain("ReviewMachine");
  expect(described).toContain("ResumeCanaryMachine");
  expect(described).not.toContain("FixtureMachine");
  expect(described).not.toContain("Connection");
});

const lambdaCapacityRetry = {
  ErrorEquals: ["Lambda.TooManyRequestsException"],
  IntervalSeconds: 1,
  BackoffRate: 2,
  MaxDelaySeconds: 10,
  JitterStrategy: "FULL",
  MaxAttempts: 12,
};

const lambdaInvocationRetry = {
  ErrorEquals: [
    "Lambda.ServiceException",
    "Lambda.AWSLambdaException",
    "Lambda.SdkClientException",
  ],
  IntervalSeconds: 1,
  BackoffRate: 2,
  MaxDelaySeconds: 2,
  JitterStrategy: "FULL",
  MaxAttempts: 2,
};

test("all hosted reviews share a one-hour ceiling and independent parallel stage budgets", async () => {
  const template = synthCanary();
  for (const resource of Object.values(
    template.findResources("AWS::StepFunctions::StateMachine"),
  )) {
    const definition = JSON.parse(
      binding(resource.Properties.DefinitionString),
    );
    if (!JSON.stringify(definition).includes("MachinePrepare")) continue;
    expect(definition.TimeoutSeconds).toBe(3600);
    const map = Object.values(definition.States as Record<string, any>).find(
      (s) => s.Type === "Map",
    ) as any;
    expect(map.MaxConcurrency).toBe(40);
    expect(map.TimeoutSeconds).toBeUndefined();
    // Every branch shares the execution ceiling. Native stage maxima stay
    // unchanged even though their sequential sum can exceed that ceiling.
    walkStates(definition, (_name, state) => {
      if (state.Resource === "arn:aws:states:::ecs:runTask.sync") {
        expect(JSON.stringify(state.Retry ?? [])).not.toContain(
          "States.TaskFailed",
        );
      }
    });
    const checkScope = async (states: Record<string, any>) => {
      for (const [name, task] of Object.entries(states)) {
        if (task.Resource !== "arn:aws:states:::lambda:invoke") continue;
        expect(task.Retry).toEqual([
          lambdaCapacityRetry,
          lambdaInvocationRetry,
        ]);
        const capture = states[`${name}Budget`];
        expect(capture.Type).toBe("Pass");
        expect(capture.Next).toBe(name);
        const entered = "2026-10-11T12:00:00.000Z";
        const untrusted = {
          stage_started_at: "2099-01-01T00:00:00Z",
          execution_deadline: "2099-01-01T00:00:00Z",
        };
        const variables = (await evaluateField(capture.Assign, {
          input: untrusted,
          context: { State: { EnteredTime: entered } },
        })) as Record<string, unknown>;
        for (const retryCount of [0, 1, 2]) {
          const payload = (await evaluateField(
            task.Arguments.Payload,
            {
              input: {
                ...untrusted,
                launch_failure: { Error: "ECS.ServerException" },
              },
              context: {
                State: {
                  RetryCount: retryCount,
                  EnteredTime: "2026-10-11T12:00:20.000Z",
                },
                Execution: {
                  Id: EXECUTION,
                  StartTime: "2026-10-11T11:00:00.000Z",
                },
              },
            },
            variables,
          )) as any;
          expect(payload.stage_started_at).toBe(entered);
          expect(payload.execution_deadline).toBe("2026-10-11T12:00:00.000Z");
          expect(payload.execution_started_at).toBeUndefined();
          if (name.endsWith("Prepare")) {
            const decoded = reportContract(["trusted"], payload) as any;
            expect(Date.parse(decoded.stage_started_at)).toBe(
              Date.parse(entered),
            );
            expect({ ...decoded, stage_started_at: entered }).toEqual(payload);
          }
          expect(payload.retries_remaining).toBeUndefined();
        }
      }
    };
    await checkScope(definition.States);
    await checkScope(map.ItemProcessor.States);
    const branchTasks = Object.values(
      map.ItemProcessor.States as Record<string, any>,
    ).filter((s) => s.Resource === "arn:aws:states:::ecs:runTask.sync");
    expect(branchTasks.length).toBeGreaterThan(0);
    for (const task of branchTasks) expect(task.TimeoutSeconds).toBe(2700);
  }
});

test("launch reconciliation is isolated, bounded, and owns only diagnostic artifacts", async () => {
  const template = synth();
  const functions = template.findResources("AWS::Lambda::Function");
  const entry = Object.entries(functions).find(([id]) =>
    id.startsWith("LaunchReconciliation"),
  );
  if (!entry) throw new Error("missing launch reconciliation function");
  const [id, fn] = entry;
  expect(fn.Properties.Environment.Variables).toEqual(
    expect.objectContaining({
      MAR_HANDLER_MODE: "reconcile-launch",
      MAR_RECONCILER_IDENTITY: expect.anything(),
    }),
  );
  expect(fn.Properties.ReservedConcurrentExecutions).toBeUndefined();
  const policies = JSON.stringify(
    Object.entries(template.findResources("AWS::IAM::Policy")).filter(
      ([policyID]) => policyID.startsWith("LaunchReconciliation"),
    ),
  );
  const reconciliationStatements = Object.entries(
    template.findResources("AWS::IAM::Policy"),
  )
    .filter(([policyID]) => policyID.startsWith("LaunchReconciliation"))
    .flatMap(([, policy]) => policy.Properties.PolicyDocument.Statement);
  const listStatements = reconciliationStatements.filter((statement) =>
    actionsOf(statement).includes("s3:ListBucket"),
  );
  expect(listStatements).toHaveLength(1);
  const writes = reconciliationStatements.filter((statement) =>
    actionsOf(statement).includes("s3:PutObject"),
  );
  expect(writes).toHaveLength(1);
  expect(
    writes[0].Resource.map(flatten)
      .map((resource: string) => resource.slice(resource.indexOf("runs/")))
      .sort(),
  ).toEqual([
    "runs/*/review/*/*/*/evidence/launch/*.json",
    "runs/*/review/*/*/*/evidence/reconciliation-failures/*.json",
    "runs/*/review/*/*/*/result.json.gz",
  ]);
  expect(listStatements[0].Condition).toEqual({
    StringLike: {
      "s3:prefix": [
        "runs/*/prepare/result.json.gz",
        "runs/*/review/*/*/*/result.json.gz",
        "runs/*/review/*/*/*/evidence/launch/*.json",
      ],
    },
  });
  for (const required of [
    "s3:GetObject",
    "s3:PutObject",
    "s3:ListBucket",
    "ecr:DescribeImages",
    "/evidence/launch/",
    "/result.json.gz",
    "s3:prefix",
  ])
    expect(policies).toContain(required);
  for (const forbidden of [
    "ssm:",
    "secretsmanager:",
    "elasticfilesystem:",
    "states:GetExecutionHistory",
    "github",
  ])
    expect(policies.toLowerCase()).not.toContain(forbidden.toLowerCase());
  expect(JSON.stringify(fn.Properties.Code.ImageUri)).toContain(
    `@sha256:${"a".repeat(64)}`,
  );
  expect(id).toContain("LaunchReconciliation");

  for (const definition of machineDefinitions(template).filter((text) =>
    text.includes("MachinePrepare"),
  )) {
    const parsed = parseDefinition(definition);
    const top = parsed.States as Record<string, Record<string, unknown>>;
    const map = Object.values(top).find((state) => state.Type === "Map")!;
    expect(map.Output).toContain('"provider_results"');
    expect(JSON.stringify(top)).toContain("provider_reconciliation_failed");
    expect(JSON.stringify(top)).toContain("reconciliation.status = 'recorded'");
    const branches = (
      map.ItemProcessor as { States: Record<string, Record<string, unknown>> }
    ).States;
    const reconciles = Object.values(branches).filter(
      (state) =>
        state.Resource === "arn:aws:states:::lambda:invoke" &&
        JSON.stringify(state.Arguments).includes("expected_task_definition"),
    );
    expect(reconciles.length).toBeGreaterThan(0);
    for (const state of reconciles) {
      const payload = (state.Arguments as { Payload: Record<string, unknown> })
        .Payload;
      expect(payload.error).toContain("launch_failure.Error");
      expect(payload.cause).toContain("launch_failure.Cause");
      expect(payload.execution_arn).toContain("Execution.Id");
      expect(payload.expected_image).toBeDefined();
      expect(payload.image_digest).toBeDefined();
      expect(payload.expected_execution_role).toBeDefined();
      expect(state.Output).toContain('"reconciliation"');
      expect(state.Output).toContain("$sift");
      expect(state.Output).not.toMatch(
        /\$merge\(\[\$states\.input,\s*\{\s*"reconciliation"/,
      );
      expect(state.Retry).toEqual([lambdaCapacityRetry, lambdaInvocationRetry]);
      expect(JSON.stringify(state.Catch)).toContain("$states.errorOutput");
      expect(JSON.stringify(state.Catch)).toContain("reconciliation_failure");
      expect(JSON.stringify(state.Catch)).toContain("$sift");
    }
  }
});

test("every reconciler is bound to its paired ECS task and actual container image", () => {
  const template = synthCanary();
  const tasks = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  );
  let pairs = 0;
  for (const machine of Object.values(
    template.findResources("AWS::StepFunctions::StateMachine"),
  )) {
    const definition = JSON.parse(binding(machine.Properties.DefinitionString));
    const roleID = machine.Properties.RoleArn["Fn::GetAtt"][0];
    const statements = Object.values(template.findResources("AWS::IAM::Policy"))
      .filter((policy) =>
        policy.Properties.Roles.some(
          (role: { Ref?: string }) => role.Ref === roleID,
        ),
      )
      .flatMap((policy) => policy.Properties.PolicyDocument.Statement);
    const allowed = (action: string) =>
      statements
        .filter(
          (statement) =>
            statement.Effect === "Allow" &&
            actionsOf(statement).includes(action),
        )
        .flatMap((statement) =>
          Array.isArray(statement.Resource)
            ? statement.Resource
            : [statement.Resource],
        )
        .map(binding);
    walkStates(definition, (_name, state) => {
      if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") return;
      const args = state.Arguments as { TaskDefinition: string };
      expect(allowed("ecs:RunTask")).toContain(args.TaskDefinition);
      const task = tasks.find(
        ([id]) => binding({ Ref: id }) === args.TaskDefinition,
      );
      expect(task).toBeDefined();
      for (const role of [
        task![1].Properties.TaskRoleArn,
        task![1].Properties.ExecutionRoleArn,
      ]) {
        expect(allowed("iam:PassRole")).toContain(binding(role));
      }
    });
    walkStates(definition, (_name, state) => {
      if (state.Type !== "Map") return;
      const branches = (state.ItemProcessor as { States: Record<string, any> })
        .States;
      for (const [name, reconciliation] of Object.entries(branches)) {
        const payload = reconciliation.Arguments?.Payload;
        if (!payload?.expected_task_definition) continue;
        const sources = Object.values(branches).filter(
          (branch) =>
            branch.Resource === "arn:aws:states:::ecs:runTask.sync" &&
            branch.Catch?.some(
              (caught: { Next: string }) => caught.Next === `${name}Budget`,
            ),
        );
        expect(sources).toHaveLength(1);
        const actual = sources[0].Arguments;
        expect(payload.expected_task_definition).toEqual(actual.TaskDefinition);
        expect(payload.expected_cluster).toEqual(actual.Cluster);
        const task = tasks.find(
          ([id]) => binding({ Ref: id }) === actual.TaskDefinition,
        );
        expect(task).toBeDefined();
        expect(payload.expected_image).toEqual(
          binding(task![1].Properties.ContainerDefinitions[0].Image),
        );
        expect(payload.expected_execution_role).toEqual(
          binding(task![1].Properties.ExecutionRoleArn),
        );
        pairs++;
      }
    });
  }
  expect(pairs).toBe(30);
});

test("history, database credentials, and provider auth survive stack removal or replacement", () => {
  const template = synth();
  for (const type of [
    "AWS::RDS::DBCluster",
    "AWS::RDS::DBInstance",
    "AWS::SecretsManager::Secret",
    "AWS::SecretsManager::SecretTargetAttachment",
  ]) {
    const resources = Object.values(template.findResources(type));
    // The master and history-reader secrets are both retained.
    expect(resources).toHaveLength(
      type === "AWS::SecretsManager::Secret" ? 2 : 1,
    );
    for (const resource of resources) {
      expect(resource.DeletionPolicy).toBe("Retain");
      expect(resource.UpdateReplacePolicy).toBe("Retain");
    }
  }
  for (const type of ["AWS::EFS::FileSystem", "AWS::DynamoDB::Table"]) {
    const resources = Object.values(template.findResources(type));
    expect(resources).toHaveLength(1);
    for (const resource of resources) {
      expect(resource.DeletionPolicy).toBe("Retain");
      expect(resource.UpdateReplacePolicy).toBe("Retain");
    }
  }
  const json = template.toJSON();
  expect(json.Parameters.HistoryDeletionProtection).toEqual({
    Type: "String",
    AllowedValues: ["true", "false"],
    Default: "true",
  });
  expect(json.Conditions.ProtectHistory).toEqual({
    "Fn::Equals": [{ Ref: "HistoryDeletionProtection" }, "true"],
  });
  template.hasResourceProperties("AWS::RDS::DBCluster", {
    DeletionProtection: { "Fn::If": ["ProtectHistory", true, false] },
  });
});

test("Aurora is one private serverless v2 writer with min 0 and five-minute pause", () => {
  const template = synth();
  template.hasResourceProperties("AWS::RDS::DBCluster", {
    StorageEncrypted: true,
    Engine: "aurora-postgresql",
    EngineVersion: "16.13",
    BackupRetentionPeriod: 7,
    ServerlessV2ScalingConfiguration: {
      MinCapacity: 0,
      MaxCapacity: 1,
      SecondsUntilAutoPause: 300,
    },
  });
  template.hasResourceProperties("AWS::RDS::DBInstance", {
    PubliclyAccessible: false,
  });
  template.resourceCountIs("AWS::RDS::DBInstance", 1);
});

test("task definitions use documented CPU, memory, disk, and architecture", () => {
  const template = synth();
  template.hasResourceProperties("AWS::ECS::TaskDefinition", {
    Cpu: "1024",
    Memory: "2048",
    RuntimePlatform: {
      CpuArchitecture: "X86_64",
      OperatingSystemFamily: "LINUX",
    },
  });
  template.hasResourceProperties("AWS::ECS::TaskDefinition", {
    Cpu: "1024",
    Memory: "4096",
  });
  template.hasResourceProperties("AWS::ECS::TaskDefinition", {
    Cpu: "512",
    Memory: "2048",
  });
  template.hasResourceProperties("AWS::ECS::TaskDefinition", {
    Cpu: "256",
    Memory: "512",
  });
});

test("every task definition is read-only, init-managed, x86_64 with task-local scratch", () => {
  const template = synth();
  const tasks = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  );
  expect(tasks.length).toBeGreaterThan(0);
  for (const [id, task] of tasks) {
    const props = task.Properties;
    expect({ id, platform: props.RuntimePlatform }).toEqual({
      id,
      platform: { CpuArchitecture: "X86_64", OperatingSystemFamily: "LINUX" },
    });
    // Scratch is task-local storage: no host path and no EFS.
    for (const name of ["work", "tmp"]) {
      expect({
        id,
        volume: props.Volumes.find((v: any) => v.Name === name),
      }).toEqual({ id, volume: { Name: name } });
    }
    const [container] = props.ContainerDefinitions;
    expect(props.ContainerDefinitions).toHaveLength(1);
    // Stable task identity lets resource logs aggregate across revisions.
    expect(container.Environment).toContainEqual({
      Name: "MAR_TASK_TYPE",
      Value: id.slice(0, -8),
    });
    expect({
      id,
      readonly: container.ReadonlyRootFilesystem,
      init: container.LinuxParameters.InitProcessEnabled,
    }).toEqual({ id, readonly: true, init: true });
    expect(container.MountPoints).toEqual(
      expect.arrayContaining([
        { ContainerPath: "/work", SourceVolume: "work", ReadOnly: false },
        { ContainerPath: "/tmp", SourceVolume: "tmp", ReadOnly: false },
      ]),
    );
  }
});

test("Claude review runs at 1 vCPU and 4 GiB without EFS or provider auth", () => {
  const template = synth();
  const [, task] = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  ).find(([id]) => id.startsWith("ClaudeReviewTask"))!;
  expect(task.Properties.Cpu).toBe("1024");
  expect(task.Properties.Memory).toBe("4096");
  const text = JSON.stringify(task);
  expect(text).not.toContain("EFSVolumeConfiguration");
  expect(text).not.toContain("/var/lib/mar/auth");
  expect(
    JSON.stringify(statementsForRole(template, taskRoleId(task))),
  ).not.toContain("elasticfilesystem:");
});

test("task security groups have no inbound access", () => {
  const template = synth();
  const groups = template.findResources("AWS::EC2::SecurityGroup");
  const taskGroupIds: string[] = [];
  for (const [id, resource] of Object.entries(groups)) {
    const ingress = (resource.Properties as { SecurityGroupIngress?: unknown })
      .SecurityGroupIngress;
    const desc = String(
      (resource.Properties as { GroupDescription?: string }).GroupDescription ??
        "",
    );
    if (desc.includes("EFS") || desc.includes("Aurora")) {
      continue;
    }
    taskGroupIds.push(id);
    if (Array.isArray(ingress) && ingress.length > 0) {
      throw new Error(`${id} has inbound rules`);
    }
  }
  const standalone = template.findResources("AWS::EC2::SecurityGroupIngress");
  for (const [id, resource] of Object.entries(standalone)) {
    const group = JSON.stringify(resource.Properties?.GroupId ?? "");
    for (const taskGroup of taskGroupIds) {
      if (group.includes(taskGroup)) {
        throw new Error(`${id} targets task security group ${taskGroup}`);
      }
    }
  }
});

test("management alone stores license keys; every task is denied direct and recursive licensing reads", () => {
  const template = synth();
  const role = Object.keys(template.findResources("AWS::IAM::Role")).find(
    (id) => id.startsWith("ManagementServiceRole"),
  )!;
  const grants = statementsForRole(template, role).filter(
    (statement) =>
      statement.Effect === "Allow" &&
      JSON.stringify(statement.Resource).includes(
        "multi-agent-reviewer/license/",
      ),
  );
  expect(grants).toHaveLength(1);
  expect(actionsOf(grants[0]).sort()).toEqual([
    "ssm:DeleteParameter",
    "ssm:GetParameter",
    "ssm:PutParameter",
  ]);
  for (const [id, task] of Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  )) {
    const statements = statementsForRole(template, taskRoleId(task));
    const direct = statements.some(
      (statement) =>
        statement.Effect === "Deny" &&
        actionsOf(statement).includes("ssm:GetParameter") &&
        actionsOf(statement).includes("ssm:GetParameters") &&
        JSON.stringify(statement.Resource).includes(
          "multi-agent-reviewer/license/",
        ),
    );
    const recursive = statements.some(
      (statement) =>
        statement.Effect === "Deny" &&
        actionsOf(statement).includes("ssm:GetParametersByPath") &&
        JSON.stringify(statement.Resource).includes('"*"'),
    );
    if (!direct || !recursive)
      throw new Error(`${id} can read private licensing credentials`);
  }
});

test("every task role is denied artifact deletion", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  for (const [id, resource] of Object.entries(tasks)) {
    const statements = statementsForRole(template, taskRoleId(resource));
    const denied = statements.some(
      (statement) =>
        statement.Effect === "Deny" &&
        actionsOf(statement).includes("s3:DeleteObject") &&
        actionsOf(statement).includes("s3:DeleteObjectVersion"),
    );
    if (!denied) {
      throw new Error(`${id} can delete artifacts`);
    }
  }
});

test("container tasks cannot persist review progress", () => {
  const template = synth();
  for (const resource of Object.values(
    template.findResources("AWS::ECS::TaskDefinition"),
  )) {
    expect(
      JSON.stringify(resource.Properties?.ContainerDefinitions),
    ).not.toContain("MAR_REVIEW_PROGRESS_TABLE");
    const grants = statementsForRole(template, taskRoleId(resource)).filter(
      (s) => JSON.stringify(s).includes("review-progress"),
    );
    expect(grants).toHaveLength(0);
  }
});
test("trusted reporting can checkpoint failed workflows without granting providers access", () => {
  const template = synth();
  const reporting = Object.entries(
    template.findResources("AWS::Lambda::Function"),
  ).find(([id]) => id.startsWith("ReviewStatus"))!;
  expect(
    reporting[1].Properties.Environment.Variables.MAR_REVIEW_PROGRESS_TABLE,
  ).toBeDefined();
  const policy = Object.entries(
    template.findResources("AWS::IAM::Policy"),
  ).filter(([id]) => id.startsWith("ReviewStatusServiceRole"));
  const statements = policy
    .flatMap(([, resource]) => resource.Properties.PolicyDocument.Statement)
    .filter((statement: any) =>
      JSON.stringify(statement).includes("review-progress"),
    );
  expect(statements).toHaveLength(1);
  expect(statements[0].Condition).toEqual({
    "ForAllValues:StringEquals": {
      "dynamodb:LeadingKeys": ["review-progress"],
    },
  });
});

test("provider, normalizer, and trusted task authority stays separated", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  const native = [
    "runs/*/review/*/*/*/result.json.gz",
    "runs/*/review/*/*/*/evidence/launch/*.json",
  ];
  const extractionOwn = ["runs/*/normalize/*/*/result.json.gz"].sort();
  const prepareCommit = ["runs/*/prepare/result.json.gz"];
  const prepareWrites = [
    "runs/*/prepare/result.json.gz",
    "snapshots/*/*.tar.gz",
  ];
  const extractionProbes = [...prepareCommit, ...native].sort();
  const groupingProbes = [
    ...prepareCommit,
    ...native,
    ...extractionOwn,
    "runs/*/normalize/*/*/launch-evidence",
  ].sort();
  const groupingOwn = ["runs/*/consolidate/*/result.json.gz"];
  const finalizeProbes = [
    ...prepareCommit,
    "runs/*/review/*/*/*/result.json.gz",
    "runs/*/normalize/*/*/result.json.gz",
    ...groupingOwn,
  ].sort();
  const byText = (lists: string[][]) =>
    [...lists].sort((a, b) => a.join().localeCompare(b.join()));
  // The exact-key listing each stage's code probes to prove an object absent
  // instead of reading a 403: Prepare's verified-write recovery and the
  // loaders' absence checks. Inputs read only by digest get no listing.
  // Completion reloads each task's own result through exact-key probes.
  const listings: Array<[RegExp, string[][]]> = [
    [/^(Fixture)?PrepareTask/, [prepareWrites]],
    [/^(Fixture)?FinalizeTask/, [finalizeProbes]],
    [
      /^(Fixture|Claude|Antigravity|Grok|Muse)?ExtractTask/,
      [extractionProbes, extractionOwn],
    ],
    [
      /^(Fixture|Claude|Antigravity|Grok|Muse)?NormalizeTask/,
      [groupingProbes, groupingOwn],
    ],
    [
      /^FixtureReviewTask/,
      [[...prepareCommit, "snapshots/*/*.tar.gz"], [...native].sort()],
    ],
    ...["codex", "claude", "antigravity", "grok", "muse"].map(
      (provider): [RegExp, string[][]] => [
        new RegExp(
          `^${provider[0].toUpperCase()}${provider.slice(1)}ReviewTask`,
        ),
        [
          [...prepareCommit, "snapshots/*/*.tar.gz"],
          native
            .map((p) =>
              p.replace("runs/*/review/*/", `runs/*/review/${provider}/`),
            )
            .sort(),
        ],
      ],
    ),
  ];
  for (const [id, resource] of Object.entries(tasks)) {
    const container = (
      resource.Properties as {
        ContainerDefinitions: Array<{
          Secrets?: Array<{ Name: string }>;
        }>;
      }
    ).ContainerDefinitions[0];
    const secretNames = (container.Secrets ?? []).map((secret) => secret.Name);
    if (id.startsWith("LifecycleSQL")) {
      expect(secretNames.sort()).toEqual([
        "MAR_DATABASE_SECRET",
        "MAR_HISTORY_READER_SECRET",
      ]);
      expect(JSON.stringify(resource)).not.toContain("EFSVolumeConfiguration");
      continue;
    }
    const isPrepare = id.startsWith("PrepareTask");
    const isFinalize = id.startsWith("FinalizeTask");
    const isFixtureFinalize = id.startsWith("FixtureFinalizeTask");
    const isClaude = /^Claude(?:Review|Extract|Normalize|Catalog)Task/.test(id);
    expect(secretNames.includes("MAR_GITHUB_APP_PRIVATE_KEY")).toBe(
      isPrepare || isFinalize,
    );
    expect(secretNames.includes("MAR_DATABASE_SECRET")).toBe(
      isFinalize || isFixtureFinalize,
    );
    expect(secretNames.includes("CLAUDE_CODE_OAUTH_TOKEN")).toBe(isClaude);

    const statements = statementsForRole(template, taskRoleId(resource));
    const puts = statements
      .filter((statement) => actionsOf(statement).includes("s3:PutObject"))
      .flatMap(resourcesOf)
      .join(" ");
    const reads = statements
      .filter((statement) =>
        actionsOf(statement).some((action) =>
          action.startsWith("s3:GetObject"),
        ),
      )
      .flatMap(resourcesOf)
      .join(" ");
    const bucketLevelActions = statements
      .flatMap(actionsOf)
      .filter(
        (action) =>
          action.startsWith("s3:GetBucket") || action.startsWith("s3:List"),
      );
    // Prepare's write and reconciliation permissions cover the result and snapshots.
    const verified = /^(Fixture)?PrepareTask/.test(id)
      ? prepareWrites
      : undefined;
    expect({ id, lists: byText(listPrefixes(statements)) }).toEqual({
      id,
      lists: byText(listings.find(([pattern]) => pattern.test(id))?.[1] ?? []),
    });
    expect({
      id,
      bucketLevel: bucketLevelActions.filter(
        (action) => action !== "s3:ListBucket",
      ),
    }).toEqual({ id, bucketLevel: [] });
    if (verified) {
      expect(objectPatterns(statements, "s3:PutObject")).toEqual(
        [...verified].sort(),
      );
      expect(objectPatterns(statements, "s3:AbortMultipartUpload")).toEqual(
        objectPatterns(statements, "s3:PutObject"),
      );
      expect(objectPatterns(statements, "s3:GetObject")).toEqual(
        [
          ...verified,
          "runs/*/execution-input.json",
          ...(isPrepare ? ["runs/*/admission.json", "deployments/*.json"] : []),
        ].sort(),
      );
    }
    for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
      if (
        id.startsWith(
          `${provider[0].toUpperCase()}${provider.slice(1)}ReviewTask`,
        )
      ) {
        expect(objectPatterns(statements, "s3:PutObject")).toEqual([
          `runs/*/review/${provider}/*/*/output/*.gz`,
          `runs/*/review/${provider}/*/*/result.json.gz`,
        ]);
        const scopedReviewReads = [
          `runs/*/review/${provider}/*/*/evidence/launch/*.json`,
          `runs/*/review/${provider}/*/*/result.json.gz`,
        ];
        expect(
          objectPatterns(statements, "s3:GetObject").filter((path) =>
            path.startsWith("runs/*/review/"),
          ),
        ).toEqual(scopedReviewReads);
        expect(
          listPrefixes(statements)
            .flat()
            .filter((path) => path.startsWith("runs/*/review/")),
        ).toEqual(scopedReviewReads);
        expect(reads).toContain("prepare/result.json.gz");
        expect(reads).toContain("snapshots/");
        expect(reads).toContain("runs/*/review/");
      }
    }
    if (id.startsWith("NormalizeTask")) {
      expect(puts).toContain("consolidate/");
      expect(reads).toContain("prepare/result.json.gz");
      expect(reads).toContain("runs/*/review/");
    }
    if (id.startsWith("FixtureReviewTask")) {
      expect(objectPatterns(statements, "s3:PutObject")).toEqual([
        "runs/*/review/*/*/*/result.json.gz",
      ]);
      expect(reads).toContain("prepare/result.json.gz");
      expect(reads).toContain("snapshots/");
      expect(reads).toContain("runs/*/review/");
      expect(secretNames).toEqual([]);
    }
    if (id.startsWith("FixtureNormalizeTask")) {
      expect(puts).toContain("consolidate/");
      expect(reads).toContain("runs/*/review/");
      expect(secretNames).toEqual([]);
    }
    if (isFinalize || isFixtureFinalize) {
      expect(objectPatterns(statements, "s3:PutObject")).toEqual([
        "runs/*/publish/*-*/result.json",
      ]);
      expect(objectPatterns(statements, "s3:AbortMultipartUpload")).toEqual([]);
      expect(objectPatterns(statements, "s3:GetObject")).toEqual(
        isFinalize ? ["deployments/*.json", "runs/*"] : ["runs/*"],
      );
    }
    if (isFixtureFinalize) {
      expect(secretNames).toEqual(["MAR_DATABASE_SECRET"]);
    }
  }
});

// IAM wildcard match: "*" spans any characters, including "/".
function iamMatches(pattern: string, key: string): boolean {
  const escaped = pattern
    .split("*")
    .map((part) => part.replace(/[.+?^${}()|[\]\\]/g, "\\$&"))
    .join(".*");
  return new RegExp(`^${escaped}$`).test(key);
}

test("S3 key grants match the keys the Go code reads and probes", () => {
  const template = synth();
  // Keys built by the production Go path builders.
  const keys = reportContract(["keys"], {}) as Record<string, string>;
  const native = ["review_result", "review_launch_evidence"];
  const extraction = ["normalize_result", "normalize_launch_evidence"];
  const prepareCommit = ["prepare_result"];
  const prepared = ["snapshot", ...prepareCommit];
  const consolidateCommits = ["consolidate_result"];
  const normalizeCommits = ["normalize_result"];
  const publishProbes = [
    ...prepareCommit,
    "review_result",
    ...normalizeCommits,
    ...consolidateCommits,
  ];
  // reads: every key the role's code reads. probes: every key it lists by
  // exact prefix (artifacts.ExactObjectExists, ProbeExists, Absent, and
  // PutVerified recovery). Inputs read only by digest are never probed.
  const roles: Record<string, { reads: string[]; probes: string[] }> = {
    Management: {
      reads: [
        ...prepareCommit,
        "stored_input",
        "recovery_input",
        "review_result",
        ...normalizeCommits,
        ...consolidateCommits,
        "deployment",
      ],
      probes: [...publishProbes],
    },
    PrepareLambda: {
      reads: [...prepared, "stored_input", "admission", "deployment"],
      probes: prepared,
    },
    PrepareTask: {
      reads: [...prepared, "stored_input", "admission", "deployment"],
      probes: prepared,
    },
    ExtractTask: {
      reads: [...prepareCommit, ...native, ...normalizeCommits],
      probes: [...prepareCommit, ...native, ...normalizeCommits],
    },
    NormalizeTask: {
      reads: [
        "recovery_input",
        ...prepareCommit,
        "stored_input",
        "deployment",
        ...native,
        ...extraction,
        ...consolidateCommits,
      ],
      probes: [
        ...prepareCommit,
        ...native,
        ...extraction,
        ...consolidateCommits,
      ],
    },
    FinalizeTask: {
      reads: [
        ...prepareCommit,
        "stored_input",
        "deployment",
        "recovery_input",
        "review_result",
        ...normalizeCommits,
        ...consolidateCommits,
        "publish_result",
      ],
      probes: [...publishProbes],
    },
    ReviewStatus: {
      reads: [
        "deployment",
        "stored_input",
        "recovery_input",
        "snapshot",
        "admission",
        "license_block",
        "license_status",
        ...prepareCommit,
        ...native,
        ...extraction,
        ...consolidateCommits,
      ],
      probes: [
        "snapshot",
        "admission",
        "license_block",
        "license_status",
        ...prepareCommit,
        ...native,
        ...extraction,
        ...consolidateCommits,
      ],
    },
    ExtractionStatus: {
      reads: [...prepareCommit, ...native, ...extraction],
      probes: [...prepareCommit, ...native, ...extraction],
    },
    LaunchReconciliation: {
      reads: [...prepareCommit, "review_result", "review_launch_evidence"],
      probes: [...prepareCommit, "review_result", "review_launch_evidence"],
    },
    ReviewAdmission: {
      reads: [
        "admission",
        "stored_input",
        "recovery_input",
        ...prepareCommit,
        "license_block",
        "license_status",
        "deployment",
      ],
      probes: ["admission", ...prepareCommit, "license_status"],
    },
    Webhook: {
      reads: ["stored_input"],
      probes: [],
    },
  };
  roles.ECSCompletion = {
    reads: [
      ...prepareCommit,
      "stored_input",
      "recovery_input",
      "deployment",
      ...native,
      ...extraction.filter((key) => key !== "normalize_launch_evidence"),
      ...consolidateCommits,
    ],
    probes: [
      ...prepareCommit,
      ...native,
      ...extraction.filter((key) => key !== "normalize_launch_evidence"),
      ...consolidateCommits,
    ],
  };
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"])
    roles[`${provider[0].toUpperCase()}${provider.slice(1)}ReviewTask`] = {
      reads: [...prepareCommit, "snapshot"],
      probes: [...prepareCommit, "snapshot"],
    };
  for (const agent of ["Claude", "Antigravity", "Grok", "Muse"]) {
    roles[`${agent}ExtractTask`] = structuredClone(roles.ExtractTask);
    roles[`${agent}NormalizeTask`] = structuredClone(roles.NormalizeTask);
  }
  const roleIds: Record<string, string> = {};
  for (const [id, task] of Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  ))
    roleIds[id.replace(/[0-9A-F]{8}$/, "")] = taskRoleId(task);
  for (const [id, fn] of Object.entries(
    template.findResources("AWS::Lambda::Function"),
  ))
    roleIds[id.replace(/[0-9A-F]{8}$/, "")] =
      fn.Properties.Role["Fn::GetAtt"][0];
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
    const own = native.map((key) => {
      const name = `${provider}_${key}`;
      keys[name] = keys[key].replace(
        "/review/codex/codex/",
        `/review/${provider}/fast-reviewer/`,
      );
      return name;
    });
    const role =
      roles[`${provider[0].toUpperCase()}${provider.slice(1)}ReviewTask`];
    role.reads.push(...own);
    role.probes.push(...own);
  }
  keys.queue_claim = "status-queue/" + "a".repeat(64) + "/claim.json";
  keys.queue_result = "status-queue/" + "a".repeat(64) + "/result.json";
  roles.ReviewStatus.reads.push("queue_claim", "queue_result", "stop_report");
  roles.ReviewStatus.probes.push("queue_claim", "queue_result", "stop_report");
  for (const [name, want] of Object.entries(roles)) {
    for (const key of [...want.reads, ...want.probes])
      expect({ name, key, known: key in keys }).toEqual({
        name,
        key,
        known: true,
      });
    const statements = statementsForRole(template, roleIds[name]);
    const gets = objectPatterns(statements, "s3:GetObject");
    const lists = listPrefixes(statements).flat();
    for (const key of want.reads)
      expect({
        name,
        key,
        readable: gets.some((p) => iamMatches(p, keys[key])),
      }).toEqual({ name, key, readable: true });
    for (const key of want.probes)
      expect({
        name,
        key,
        listable: lists.some((p) => iamMatches(p, keys[key])),
      }).toEqual({ name, key, listable: true });
    // No listing grant outlives the probe it served.
    for (const pattern of lists)
      expect({
        name,
        pattern,
        probed: want.probes.some((key) => iamMatches(pattern, keys[key])),
      }).toEqual({ name, pattern, probed: true });
  }
  // The Assets service role has a separate bucket-level CloudFormation
  // contract, covered in lifecycle.test.ts. Every runtime role is modeled above.
  const [assetsDeploymentRole] =
    template.toJSON().Outputs.AssetsDeploymentRoleArn.Value["Fn::GetAtt"];
  const listing = Object.values(template.findResources("AWS::IAM::Policy"))
    .filter((policy) =>
      policy.Properties.PolicyDocument.Statement.some((statement: any) =>
        actionsOf(statement).includes("s3:ListBucket"),
      ),
    )
    .flatMap((policy) => policy.Properties.Roles.map((role: any) => role.Ref));
  const modeled = [
    ...Object.keys(roles).map((name) => roleIds[name]),
    assetsDeploymentRole,
  ];
  for (const role of listing) expect(modeled).toContain(role);
});

test("rejects non-positive GitHub identifiers", () => {
  const props = {
    ...releaseImages,
    env: { account: "333344445555", region: "us-east-1" },
    githubPrivateKeyParameterName:
      "/multi-agent-reviewer/github-app/conn-castle/private-key",
    artifactBucketName: "mar-v3-development-artifacts-333344445555",
  };
  expect(
    () =>
      new ReviewerStack(new cdk.App(), "BadAppId", {
        ...props,
        githubAppId: Number("not-a-number"),
        githubInstallationId: 156094796,
      }),
  ).toThrow(/githubAppId must be a positive integer/);
  expect(
    () =>
      new ReviewerStack(new cdk.App(), "BadInstallation", {
        ...props,
        githubAppId: 4697897,
        githubInstallationId: 0,
      }),
  ).toThrow(/githubInstallationId must be a positive integer/);
});

test("artifact bucket policy denies object deletion and insecure transport", () => {
  const template = synth();
  template.resourceCountIs("AWS::S3::BucketPolicy", 1);
  const bucketArn = {
    "Fn::Join": [
      "",
      [
        "arn:",
        { Ref: "AWS::Partition" },
        ":s3:::mar-v3-development-artifacts-333344445555",
      ],
    ],
  };
  const objectsArn = {
    "Fn::Join": [
      "",
      [
        "arn:",
        { Ref: "AWS::Partition" },
        ":s3:::mar-v3-development-artifacts-333344445555/*",
      ],
    ],
  };
  const roleArn = (pattern: string) => ({
    "Fn::Join": [
      "",
      ["arn:", { Ref: "AWS::Partition" }, `:iam::333344445555:role/${pattern}`],
    ],
  });
  // Keep the existing transport and scoped object deletion denies intact.
  const [policy] = Object.values(
    template.findResources("AWS::S3::BucketPolicy"),
  );
  // Deliberately CloudFormation's default Delete: the policy leaves with the
  // stack, while the retained, versioned bucket keeps the data. A retained
  // deny-all policy would block an intentional wipe after uninstall.
  expect(policy.DeletionPolicy).toBeUndefined();
  expect(policy.UpdateReplacePolicy).toBeUndefined();
  expect(policy.Properties).toEqual({
    Bucket: "mar-v3-development-artifacts-333344445555",
    PolicyDocument: {
      Version: "2012-10-17",
      Statement: [
        {
          Sid: "DenyInsecureTransport",
          Effect: "Deny",
          Principal: "*",
          Action: "s3:*",
          Resource: [bucketArn, objectsArn],
          Condition: { Bool: { "aws:SecureTransport": "false" } },
        },
        {
          Sid: "DenyArtifactDeletion",
          Effect: "Deny",
          Principal: "*",
          Action: ["s3:DeleteObject", "s3:DeleteObjectVersion"],
          Resource: objectsArn,
          Condition: {
            ArnLike: {
              "aws:PrincipalArn": [
                "Test-*",
                "MultiAgentReviewer-*",
                "MultiAgentReviewerLifecycle-*",
                "MultiAgentReviewerLifecyc-*",
              ].map(roleArn),
            },
          },
        },
      ],
    },
  });
});

test("only model tasks reach EFS and only the finalizer reaches Aurora", () => {
  const template = synth();
  const groups = Object.keys(template.findResources("AWS::EC2::SecurityGroup"));
  const group = (prefix: string) => {
    const id = groups.find((candidate) => candidate.startsWith(prefix));
    if (!id) throw new Error(`missing ${prefix}`);
    return { "Fn::GetAtt": [id, "GroupId"] };
  };
  const ingress = Object.values(
    template.findResources("AWS::EC2::SecurityGroupIngress"),
  ).map((resource) => {
    const { Description: _description, ...rule } = resource.Properties;
    return rule;
  });
  expect(ingress).toEqual([
    {
      IpProtocol: "tcp",
      FromPort: 2049,
      ToPort: 2049,
      GroupId: group("EfsSg"),
      SourceSecurityGroupId: group("ModelSg"),
    },
    {
      IpProtocol: "tcp",
      FromPort: 5432,
      ToPort: 5432,
      GroupId: group("AuroraSg"),
      SourceSecurityGroupId: group("FinalizerSg"),
    },
  ]);
  for (const resource of Object.values(
    template.findResources("AWS::EC2::SecurityGroup"),
  ))
    expect(resource.Properties.SecurityGroupIngress).toBeUndefined();
});

test("log groups keep their documented retention", () => {
  const template = synth();
  const tasks = Object.keys(template.findResources("AWS::ECS::TaskDefinition"));
  // Task log groups are named after their task definition.
  // Task groups are deleted with the stack; service groups are retained.
  const removalPolicies: Array<[RegExp, string]> = [
    [/^Webhook/, "Retain"],
    [/^ReviewStatus/, "Retain"],
    [/^ReviewRecorder/, "Retain"],
    [/^ExtractionStatus/, "Retain"],
    [/^ReviewAuthorizer/, "Retain"],
    [/^Management/, "Retain"],
    [/^ModelCatalogResult/, "Retain"],
    [/^HistoryReaderProvisioner/, "Retain"],
    [/^ReviewAdmission/, "Retain"],
    [/^PrepareLambda/, "Retain"],
    [/^LaunchReconciliation/, "Retain"],
    [/^ECSCompletion|^ECSStoppedEvidence/, "Retain"],
    [/Task|^LifecycleSQL/, "Delete"],
  ];
  const groups = Object.entries(template.findResources("AWS::Logs::LogGroup"));
  expect(groups).toHaveLength(tasks.length + 13);
  for (const [id, resource] of groups) {
    const rule = removalPolicies.find(([pattern]) => pattern.test(id));
    expect({
      id,
      days: resource.Properties.RetentionInDays,
      deletion: resource.DeletionPolicy,
      replacement: resource.UpdateReplacePolicy,
    }).toEqual({
      id,
      days: 30,
      deletion: rule?.[1],
      replacement: rule?.[1],
    });
  }
  // Every task definition writes to its own group (deleted with the stack).
  for (const task of tasks) {
    const prefix = task.replace(/[0-9A-F]{8}$/, "");
    expect(groups.some(([id]) => id.startsWith(`${prefix}Logs`))).toBe(true);
  }
});

test.each([false, true])(
  "the application pins platform logging (canary: %s)",
  (canary) => {
    const template = canary ? synthCanary() : synth();
    const groups = template.findResources("AWS::Logs::LogGroup");
    expect(Object.keys(groups)).toHaveLength(canary ? 44 : 41);
    const logGroup = (construct: string) => {
      const matches = Object.keys(groups).filter((id) =>
        new RegExp(`^${construct}Logs[A-F0-9]{8}$`).test(id),
      );
      expect(matches).toHaveLength(1);
      return { Ref: matches[0] };
    };
    const tasks = template.findResources("AWS::ECS::TaskDefinition");
    expect(Object.keys(tasks)).toHaveLength(canary ? 31 : 28);
    for (const [id, task] of Object.entries(tasks)) {
      const construct = id.replace(/[A-F0-9]{8}$/, "");
      if (construct === "LifecycleSQL") {
        expect(task.Properties.Family).toBe(
          "multi-agent-reviewer-lifecycle-sql",
        );
      } else {
        expect(task.Properties.Family).toMatch(
          new RegExp(`^Test${construct}[A-F0-9]{8}$`),
        );
      }
      expect(task.Properties.ContainerDefinitions.length).toBeGreaterThan(0);
      for (const container of task.Properties.ContainerDefinitions) {
        expect({
          task: id,
          container: container.Name,
          logging: container.LogConfiguration,
        }).toEqual({
          task: id,
          container: container.Name,
          logging: {
            LogDriver: "awslogs",
            Options: {
              "awslogs-group": logGroup(construct),
              "awslogs-region": "us-east-1",
              "awslogs-stream-prefix": construct.toLowerCase(),
              mode: "non-blocking",
              "max-buffer-size": "10485760b",
            },
          },
        });
      }
    }
    const functions = template.findResources("AWS::Lambda::Function");
    expect(Object.keys(functions)).toHaveLength(13);
    for (const [id, fn] of Object.entries(functions)) {
      // The application stack runs Go images.
      expect(fn.Properties.PackageType).toBe("Image");
      expect(fn.Properties.Runtime).toBeUndefined();
      const construct = id.replace(/[A-F0-9]{8}$/, "");
      expect(fn.Properties.LoggingConfig).toEqual({
        LogFormat: "JSON",
        ApplicationLogLevel: "DEBUG",
        SystemLogLevel: "WARN",
        LogGroup: logGroup(construct),
      });
    }
    const machines = template.findResources("AWS::StepFunctions::StateMachine");
    const roles = template.findResources("AWS::IAM::Role");
    expect(Object.keys(machines)).toHaveLength(canary ? 8 : 7);
    for (const machine of Object.values(machines)) {
      expect(machine.Properties.LoggingConfiguration).toEqual({
        Level: "OFF",
        IncludeExecutionData: false,
      });
      const roleId = machine.Properties.RoleArn["Fn::GetAtt"][0];
      expect(
        JSON.stringify([roles[roleId], ...statementsForRole(template, roleId)]),
      ).not.toMatch(/"logs:/i);
    }
  },
);

test("management outputs and the S3 gateway endpoint match their consumers", () => {
  const template = synth();
  const parameter = Object.values(
    template.findResources("AWS::SSM::Parameter"),
  ).find(
    (resource) =>
      resource.Properties.Name === "/multi-agent-reviewer/management/outputs",
  )!;
  // internal/management reads its origin from url; the key set is the
  // documented deployment-outputs contract.
  expect(
    Object.keys(JSON.parse(flatten(parameter.Properties.Value))).sort(),
  ).toEqual(["url", "webhook_url"]);
  template.resourceCountIs("AWS::EC2::VPCEndpoint", 1);
  const [endpoint] = Object.values(
    template.findResources("AWS::EC2::VPCEndpoint"),
  );
  expect(endpoint.Properties.VpcEndpointType).toBe("Gateway");
  expect(flatten(endpoint.Properties.ServiceName)).toBe(
    "com.amazonaws.TOKEN.s3",
  );
});

test("EFS has isolated provider access points and refuses anonymous NFS clients", () => {
  const template = synth();
  template.resourceCountIs("AWS::EFS::AccessPoint", 4);
  template.hasResourceProperties("AWS::EFS::FileSystem", { Encrypted: true });
  // Without a file-system policy EFS admits any NFS client that reaches a
  // mount target. The policy grants the wildcard principal no ClientMount, so
  // a mount needs the access-point-scoped ClientMount from a task role.
  const [fs] = Object.values(template.findResources("AWS::EFS::FileSystem"));
  const policy = fs.Properties.FileSystemPolicy;
  expect(policy).toBeDefined();
  const wildcard = (policy.Statement as Array<Record<string, any>>).filter(
    (statement) =>
      statement.Principal === "*" ||
      JSON.stringify(statement.Principal) === JSON.stringify({ AWS: "*" }),
  );
  expect(wildcard.length).toBeGreaterThan(0);
  for (const statement of wildcard) {
    expect(actionsOf(statement)).not.toContain("elasticfilesystem:ClientMount");
    expect(actionsOf(statement)).not.toContain("elasticfilesystem:*");
  }
  const [fsId] = Object.keys(template.findResources("AWS::EFS::FileSystem"));
  const accessPointIds = Object.keys(
    template.findResources("AWS::EFS::AccessPoint"),
  );
  // Every EFS mount authenticates with IAM through an access point over TLS,
  // and its task role holds the only ClientMount that access point accepts:
  // on this file system, conditioned to that access point. Tasks without a
  // mount hold no EFS client grant.
  const mounted: Record<string, string> = {};
  for (const [id, task] of Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  )) {
    const volumes = (task.Properties.Volumes ?? []).filter(
      (volume: Record<string, any>) => volume.EFSVolumeConfiguration,
    );
    const grants = statementsForRole(template, taskRoleId(task)).filter(
      (statement) =>
        actionsOf(statement).some((action) =>
          action.startsWith("elasticfilesystem:"),
        ),
    );
    if (volumes.length === 0) {
      expect({ id, grants }).toEqual({ id, grants: [] });
      continue;
    }
    expect({ id, volumes: volumes.length }).toEqual({ id, volumes: 1 });
    const efs = volumes[0].EFSVolumeConfiguration;
    expect(efs.FilesystemId).toEqual({ Ref: fsId });
    expect(efs.TransitEncryption).toBe("ENABLED");
    expect(efs.AuthorizationConfig.IAM).toBe("ENABLED");
    const accessPoint = efs.AuthorizationConfig.AccessPointId.Ref as string;
    expect(accessPointIds).toContain(accessPoint);
    expect({ id, grants: grants.length }).toEqual({ id, grants: 1 });
    const [grant] = grants;
    expect(grant.Effect).toBe("Allow");
    expect(actionsOf(grant).sort()).toEqual([
      "elasticfilesystem:ClientMount",
      "elasticfilesystem:ClientWrite",
    ]);
    expect(grant.Resource).toEqual({ "Fn::GetAtt": [fsId, "Arn"] });
    const condition = grant.Condition as {
      StringEquals: Record<string, unknown>;
    };
    expect(Object.keys(condition)).toEqual(["StringEquals"]);
    expect(Object.keys(condition.StringEquals)).toEqual([
      "elasticfilesystem:AccessPointArn",
    ]);
    const arn = JSON.stringify(
      condition.StringEquals["elasticfilesystem:AccessPointArn"],
    );
    expect(arn).toContain(":access-point/");
    for (const other of accessPointIds)
      expect({ id, other, named: arn.includes(`{"Ref":"${other}"}`) }).toEqual({
        id,
        other,
        named: other === accessPoint,
      });
    mounted[id.replace(/[0-9A-F]{8}$/, "")] = accessPoint.replace(
      /[0-9A-F]{8}$/,
      "",
    );
  }
  // Exactly the non-Claude review and auth tasks mount their own provider's
  // directory; extraction and grouping use the Codex normalizer credentials.
  expect(mounted).toEqual({
    CodexCatalogTask: "AuthFsCodex",
    AntigravityCatalogTask: "AuthFsAntigravity",
    GrokCatalogTask: "AuthFsGrok",
    MuseCatalogTask: "AuthFsMuse",
    CodexReviewTask: "AuthFsCodex",
    AntigravityReviewTask: "AuthFsAntigravity",
    GrokReviewTask: "AuthFsGrok",
    MuseReviewTask: "AuthFsMuse",
    CodexAuthTask: "AuthFsCodex",
    AntigravityAuthTask: "AuthFsAntigravity",
    GrokAuthTask: "AuthFsGrok",
    MuseAuthTask: "AuthFsMuse",
    ExtractTask: "AuthFsCodex",
    NormalizeTask: "AuthFsCodex",
    AntigravityExtractTask: "AuthFsAntigravity",
    AntigravityNormalizeTask: "AuthFsAntigravity",
    GrokExtractTask: "AuthFsGrok",
    GrokNormalizeTask: "AuthFsGrok",
    MuseExtractTask: "AuthFsMuse",
    MuseNormalizeTask: "AuthFsMuse",
  });
});

test("provider auth mounts one provider-specific shared EFS directory", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  let mounts = 0;
  for (const [id, resource] of Object.entries(tasks)) {
    const container = (
      resource.Properties as {
        ContainerDefinitions: Array<{
          MountPoints?: Array<{
            ContainerPath?: string;
            SourceVolume?: string;
          }>;
        }>;
      }
    ).ContainerDefinitions[0];
    for (const mount of container.MountPoints ?? []) {
      if (mount.SourceVolume === "auth") {
        mounts += 1;
        expect(mount.ContainerPath).toBe("/var/lib/mar/auth");
        expect(id.startsWith("Fixture")).toBe(false);
      }
    }
  }
  expect(mounts).toBeGreaterThan(0);
});

test("Step Functions Standard Map has bounded concurrency 40 and no copied provider branches", () => {
  const template = synth();
  template.resourceCountIs("AWS::StepFunctions::StateMachine", 7);
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  for (const resource of Object.values(machines)) {
    expect(resource.Properties.StateMachineType).toBe("STANDARD");
  }
  const reviewDefinitions = machineDefinitions(template).filter((def) =>
    def.includes("MachinePrepare"),
  );
  expect(reviewDefinitions).toHaveLength(1);
  for (const def of reviewDefinitions) {
    const parsed = parseDefinition(def);
    let maps = 0;
    walkStates(parsed, (_name, state) => {
      if (state.Type === "Map") {
        maps += 1;
        expect(state.MaxConcurrency).toBe(40);
      }
    });
    expect(maps).toBe(1);
  }
});

test("deployment snapshot derives configured runtime identities and scopes read/write authority", () => {
  const template = synth();
  const parameter = Object.values(
    template.findResources("AWS::SSM::Parameter"),
  ).find(
    (resource) =>
      resource.Properties.Name === "/multi-agent-reviewer/hosted/deployment",
  )!;
  const value = flatten(parameter.Properties.Value);
  const snapshot = JSON.parse(value);
  expect(snapshot.schema_version).toBe(1);
  expect(snapshot.images).toEqual(releaseImages.imageDigests);
  expect(Object.keys(snapshot.tasks).sort()).toEqual([
    "antigravity",
    "claude",
    "codex",
    "extract",
    "extract-antigravity",
    "extract-claude",
    "extract-grok",
    "extract-muse",
    "finalize",
    "grok",
    "muse",
    "normalize",
    "normalize-antigravity",
    "normalize-claude",
    "normalize-grok",
    "normalize-muse",
    "prepare",
  ]);
  expect(snapshot.tasks.extract).toMatchObject({
    image: "codex",
    cpu: 512,
    memory_mib: 2048,
    timeout_seconds: 2700,
  });
  expect(snapshot.tasks.normalize).toMatchObject({
    image: "codex",
    timeout_seconds: 2700,
  });
  expect(snapshot.tasks.claude).toMatchObject({
    image: "claude",
    cpu: 1024,
    memory_mib: 4096,
    timeout_seconds: 2700,
  });
  expect(snapshot.tasks.prepare.timeout_seconds).toBe(900);
  expect(snapshot.functions.webhook).toEqual({
    memory_mib: 128,
    timeout_seconds: 8,
  });
  expect(snapshot.workflow).toEqual({
    timeout_seconds: 3600,
    provider_concurrency: 40,
    platform_version: "LATEST",
  });
  // Conservative expansion of every unresolved token to 150 characters keeps
  // the current deployment inside the explicitly selected Advanced 8 KiB limit.
  expect(
    Buffer.byteLength(value.replaceAll("TOKEN", "x".repeat(150))),
  ).toBeLessThan(8192);
  expect(parameter.Properties.Tier).toBe("Advanced");
  for (const forbidden of [
    "environment",
    "secret",
    "private-key",
    "OAUTH_TOKEN",
    "PolicyDocument",
  ]) {
    expect(value).not.toContain(forbidden);
  }
  const functions = template.findResources("AWS::Lambda::Function");
  const [, admission] = Object.entries(functions).find(([id]) =>
    id.startsWith("ReviewAdmission"),
  )!;
  const role = admission.Properties.Role["Fn::GetAtt"][0];
  const grants = statementsForRole(template, role).filter(
    (s) =>
      s.Effect === "Allow" &&
      resourcesOf(s).some((r) => r.includes("/deployments/*.json")),
  );
  expect(grants.some((s) => actionsOf(s).includes("s3:GetObject"))).toBe(true);
  expect(grants.some((s) => actionsOf(s).includes("s3:PutObject"))).toBe(false);
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  for (const prefix of ["PrepareTask", "NormalizeTask"]) {
    const [, task] = Object.entries(tasks).find(([id]) =>
      id.startsWith(prefix),
    )!;
    const grants = statementsForRole(template, taskRoleId(task)).filter(
      (s) =>
        s.Effect === "Allow" &&
        resourcesOf(s).some((r) => r.includes("/deployments/*.json")),
    );
    expect(grants.some((s) => actionsOf(s).includes("s3:GetObject"))).toBe(
      true,
    );
    expect(grants.some((s) => actionsOf(s).includes("s3:PutObject"))).toBe(
      false,
    );
  }
  const [, extract] = Object.entries(tasks).find(([id]) =>
    id.startsWith("ExtractTask"),
  )!;
  expect(
    JSON.stringify(statementsForRole(template, taskRoleId(extract))),
  ).not.toContain("deployments/");
});

// Resolves the intrinsics CloudFormation would substitute at deploy time with
// realistic values, so a Go decoder sees the shape it reads in production.
// An unhandled intrinsic fails the test rather than decoding a placeholder.
function deployedValue(
  template: Record<string, any>,
  parameters: Record<string, string>,
  value: unknown,
): string {
  const pseudo: Record<string, string> = {
    "AWS::AccountId": "333344445555",
    "AWS::Region": "us-east-1",
    "AWS::Partition": "aws",
    "AWS::URLSuffix": "amazonaws.com",
  };
  const ref = (id: string): string => {
    if (pseudo[id]) return pseudo[id];
    if (template.Parameters?.[id]) {
      if (
        parameters[id] === undefined &&
        template.Parameters[id].Type.startsWith("AWS::SSM::Parameter::Value")
      )
        return template.Parameters[id].Default;
      if (parameters[id] === undefined) throw new Error(`no value for ${id}`);
      return parameters[id];
    }
    const resource = template.Resources[id];
    switch (resource?.Type) {
      case "AWS::ECS::TaskDefinition":
        return `arn:aws:ecs:us-east-1:333344445555:task-definition/${id}:1`;
      case "AWS::StepFunctions::StateMachine":
        return `arn:aws:states:us-east-1:333344445555:stateMachine:${id}`;
      case "AWS::SSM::Parameter":
        return resource.Properties.Name;
      case "AWS::DynamoDB::Table":
      case "AWS::ECS::Cluster":
      case "AWS::RDS::DBCluster":
        return id;
      case "AWS::SecretsManager::Secret":
        return `arn:aws:secretsmanager:us-east-1:333344445555:secret:${id}-abcdef`;
      case "AWS::EC2::Subnet":
        return `subnet-${id.toLowerCase()}`;
      default:
        throw new Error(`unresolved Ref ${id}`);
    }
  };
  const visit = (node: unknown): string => {
    if (typeof node === "string") return node;
    const obj = node as Record<string, any>;
    if (obj?.["Fn::Join"]) {
      const [separator, parts] = obj["Fn::Join"];
      return parts.map(visit).join(separator);
    }
    if (obj?.Ref) return ref(obj.Ref);
    const getAtt = obj?.["Fn::GetAtt"];
    if (getAtt?.[1] === "GroupId") return `sg-${getAtt[0].toLowerCase()}`;
    if (
      getAtt?.[1] === "Arn" &&
      template.Resources[getAtt[0]]?.Type === "AWS::ECS::Cluster"
    )
      return `arn:aws:ecs:us-east-1:333344445555:cluster/${getAtt[0]}`;
    if (
      getAtt?.[1] === "Arn" &&
      template.Resources[getAtt[0]]?.Type === "AWS::Lambda::Function"
    )
      return `arn:aws:lambda:us-east-1:333344445555:function:${getAtt[0]}`;
    throw new Error(`unresolved intrinsic ${JSON.stringify(node)}`);
  };
  return visit(value);
}

// The shipped release template's HostedOutputs and deployment snapshot, as
// the installer deploys them, decoded by the real Go consumers.
function releaseParameterValue(name: string): string {
  const template = Template.fromStack(
    releaseStacks(shippedApp()).reviewer,
  ).toJSON();
  const parameter = Object.values(
    template.Resources as Record<string, any>,
  ).find(
    (resource) =>
      resource.Type === "AWS::SSM::Parameter" &&
      resource.Properties.Name === name,
  );
  return deployedValue(
    template,
    {
      ArtifactsBucket: "mar-artifacts-example",
      ImageRepositoryName: "mar-images",
      GitHubAppId: "4697897",
      GitHubInstallationId: "156094796",
      ...Object.fromEntries(
        IMAGE_TARGETS.map((target) => [
          imageParameter(target),
          `sha256:${"a".repeat(64)}`,
        ]),
      ),
    },
    parameter.Properties.Value,
  );
}

test("deployed HostedOutputs decode through hosted.LoadOutputs", () => {
  const decoded = reportContract(
    ["outputs"],
    undefined,
    releaseParameterValue("/multi-agent-reviewer/hosted/outputs"),
  ) as Record<string, any>;
  expect(decoded).toMatchObject({
    deploymentParameter: "/multi-agent-reviewer/hosted/deployment",
    settingsTable: expect.stringMatching(/^ManagementAuth/),
    githubAppId: 4697897,
    githubInstallationId: 156094796,
    bucket: "mar-artifacts-example",
    stateMachineArn: expect.stringMatching(
      /^arn:aws:states:us-east-1:333344445555:stateMachine:ReviewMachine/,
    ),
    clusterName: expect.stringMatching(/^Cluster/),
    claudeSetupTokenParameter: "/multi-agent-reviewer/claude/setup-token",
    authHandoffPrefix: "/multi-agent-reviewer/auth-handoff",
  });
  // The update's pause and check steps read these from the same parameter.
  const history = JSON.parse(
    releaseParameterValue("/multi-agent-reviewer/hosted/outputs"),
  );
  expect(history.historyCluster).toMatch(
    /^arn:aws:rds:us-east-1:333344445555:cluster:History/,
  );
  expect(history.historyReaderSecret).toMatch(
    /^arn:aws:secretsmanager:.*:secret:HistoryReaderSecret/,
  );
  expect(Object.keys(decoded.auth).sort()).toEqual([
    "antigravity",
    "claude",
    "codex",
    "grok",
    "muse",
  ]);
  for (const [provider, task] of Object.entries(decoded.auth) as Array<
    [string, Record<string, any>]
  >) {
    expect(task.taskDefinition).toMatch(
      new RegExp(
        `:task-definition/${provider[0].toUpperCase()}${provider.slice(1)}AuthTask`,
      ),
    );
    expect(task.subnets).toHaveLength(2);
    expect(task.securityGroups).toHaveLength(1);
  }
});

test("deployed snapshot decodes and validates through deployment.Decode", () => {
  const decoded = reportContract(
    ["deployment"],
    undefined,
    releaseParameterValue("/multi-agent-reviewer/hosted/deployment"),
  ) as Record<string, any>;
  expect(decoded.schema_version).toBe(1);
  expect(decoded.image_repository).toBe(
    "333344445555.dkr.ecr.us-east-1.amazonaws.com/mar-images",
  );
  expect(decoded.tasks.claude).toMatchObject({
    definition: expect.stringMatching(/:task-definition\/ClaudeReviewTask/),
    image: "claude",
    cpu: 1024,
    memory_mib: 4096,
  });
  expect(Object.keys(decoded.functions).sort()).toEqual([
    "admission",
    "prepare",
    "reconciliation",
    "recorder",
    "reporting",
    "webhook",
  ]);
  // The record says whether the deployment included the recorder.
  expect(decoded.functions.recorder).toEqual({
    memory_mib: 512,
    timeout_seconds: 120,
  });
  expect(decoded.workflow.provider_concurrency).toBe(40);
});

test("HostedOutputs JSON keys match the starter contract", () => {
  const template = synth();
  const params = template.findResources("AWS::SSM::Parameter");
  const hosted = Object.values(params).find((resource) => {
    const name = (resource.Properties as { Name?: string }).Name;
    return name === "/multi-agent-reviewer/hosted/outputs";
  });
  if (!hosted) {
    throw new Error("missing HostedOutputs parameter");
  }
  const parsed = JSON.parse(
    flatten((hosted.Properties as { Value?: unknown }).Value),
  ) as Record<string, unknown>;
  expect(Object.keys(parsed).sort()).toEqual([
    "auth",
    "authHandoffPrefix",
    "bucket",
    "claudeSetupTokenParameter",
    "clusterName",
    "deploymentParameter",
    "githubAppId",
    "githubInstallationId",
    "historyCluster",
    "historyReaderSecret",
    "lifecycleReplayFunction",
    "lifecycleSQL",
    "lifecycleStatusFunction",
    "lifecycleTable",
    "settingsTable",
    "stateMachineArn",
  ]);
  expect(parsed.authHandoffPrefix).toBe("/multi-agent-reviewer/auth-handoff");
  expect(parsed.claudeSetupTokenParameter).toBe(
    "/multi-agent-reviewer/claude/setup-token",
  );
  expect(parsed.githubAppId).toBe("4697897");
  expect(parsed.githubInstallationId).toBe("156094796");
  const auth = parsed.auth as Record<string, Record<string, unknown>>;
  expect(Object.keys(auth).sort()).toEqual([
    "antigravity",
    "claude",
    "codex",
    "grok",
    "muse",
  ]);
  for (const task of Object.values(auth)) {
    expect(Object.keys(task).sort()).toEqual([
      "securityGroups",
      "subnets",
      "taskDefinition",
    ]);
  }
});

test("dropped capabilities match DROPPED_CAPABILITIES and never add SYS_PTRACE", () => {
  expect(DROPPED_CAPABILITIES).not.toContain("SYS_PTRACE");
  expect(KEPT_CAPABILITIES).not.toContain("SYS_PTRACE");
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  expect(Object.keys(tasks).length).toBeGreaterThan(0);
  for (const [id, resource] of Object.entries(tasks)) {
    const defs = (
      resource.Properties as {
        ContainerDefinitions: Array<{
          LinuxParameters?: {
            Capabilities?: { Drop?: string[]; Add?: string[] };
          };
        }>;
      }
    ).ContainerDefinitions;
    for (const container of defs) {
      const drop = [
        ...(container.LinuxParameters?.Capabilities?.Drop ?? []),
      ].sort();
      const add = container.LinuxParameters?.Capabilities?.Add ?? [];
      expect(drop).toEqual([...DROPPED_CAPABILITIES].sort());
      expect(add).not.toContain("SYS_PTRACE");
      for (const kept of KEPT_CAPABILITIES) {
        expect(drop).not.toContain(kept);
      }
      if (drop.length === 0) {
        throw new Error(`${id} dropped no capabilities`);
      }
    }
  }
});

test("Map item selector and ECS tasks preserve branch input with exact JSONata", () => {
  const template = synth();
  for (const def of machineDefinitions(template).filter((def) =>
    def.includes("MachinePrepare"),
  )) {
    expect(def).toContain("$states.context.Map.Item.Value");
    expect(def).not.toContain("$states.context.Value");
    const parsed = parseDefinition(def);
    let ecsTasks = 0;
    let mapSelectors = 0;
    walkStates(parsed, (name, state) => {
      if (state.Type === "Map") {
        mapSelectors += 1;
        const selector = JSON.stringify(
          state.ItemSelector ?? state.Parameters ?? "",
        );
        expect(selector).toContain("$states.context.Map.Item.Value.provider");
        expect(selector).toContain(
          "$states.context.Map.Item.Value.provider_attempt_id",
        );
        expect(selector).toContain(
          '\\"normalization_attempt_id\\": $states.input.normalization_attempt_id',
        );
        expect(selector).not.toContain("$states.context.Value.provider");
        expect(state.Output).toContain('"provider_results"');
        if (selector.includes('\\"product_outcome\\": \\"\\"')) {
          expect(selector).not.toContain(
            "$states.context.Map.Item.Value.product_outcome",
          );
          expect(selector).toContain('\\"fixture\\": false');
        } else {
          expect(selector).toContain(
            "$states.context.Map.Item.Value.product_outcome",
          );
          expect(selector).toContain(': \\"success\\"');
          expect(selector).toContain('\\"fixture\\": true');
        }
      }
      if (
        state.Type === "Task" &&
        String(state.Resource).includes("ecs:runTask.sync")
      ) {
        ecsTasks += 1;
        expect(state.Output).toBe("{% $states.input %}");
        const network =
          ((
            (state.Arguments as Record<string, unknown>)
              ?.NetworkConfiguration as Record<string, unknown>
          )?.AwsvpcConfiguration as Record<string, unknown>) ?? {};
        expect(network.AssignPublicIp).toBe("ENABLED");
        const retries =
          (state.Retry as Array<{ ErrorEquals?: string[] }>) ?? [];
        const errors = retries.flatMap((item) => item.ErrorEquals ?? []);
        const catches = (state.Catch as Array<{ Output?: string }>) ?? [];
        const isLaunchReconcile = catches.some((caught) =>
          caught.Output?.includes("launch_failure"),
        );
        if (isLaunchReconcile || name.includes("Finalize")) {
          expect(state.Retry).toBeUndefined();
        } else {
          expect(errors).toContain("ECS.AmazonECSException");
          expect(errors).toContain("ECS.ServerException");
          expect(errors).toContain("AmazonECS.Unknown");
        }
        expect(errors).not.toContain("States.TaskFailed");
        for (const caught of catches) {
          if (
            caught.Output?.includes("launch_failure") ||
            caught.Output?.includes("extraction_failure") ||
            caught.Output?.includes("normalization_failure") ||
            caught.Output?.includes("finalization_failure") ||
            caught.Output?.includes("workflow_failure")
          ) {
            expect(caught.Output).toContain("$states.errorOutput");
          } else {
            expect(caught.Output).toBe("{% $states.input %}");
          }
        }
      }
    });
    expect(mapSelectors).toBe(1);
    expect(ecsTasks).toBeGreaterThanOrEqual(7);
  }
});

test("workflow controls fixture mode and bounds elapsed review time", () => {
  const template = synth();
  for (const def of machineDefinitions(template).filter((def) =>
    def.includes("MachinePrepare"),
  )) {
    const parsed = parseDefinition(def);
    expect(parsed.TimeoutSeconds).toBe(60 * 60);
    const fixtureMachine = def.includes("FixtureMachinePrepare");
    walkStates(parsed, (name, state) => {
      if (
        state.Type !== "Task" ||
        !String(state.Resource).includes("ecs:runTask.sync")
      ) {
        return;
      }
      const overrides = (state.Arguments as Record<string, unknown>)
        .Overrides as {
        ContainerOverrides: Array<{
          Environment: Array<{ Name: string; Value: string }>;
        }>;
      };
      const request = overrides.ContainerOverrides[0].Environment.find(
        (item) => item.Name === "MAR_CLOUD_REQUEST",
      )?.Value;
      expect(request).toBeDefined();
      if (name.includes("Prepare")) {
        expect(request).toContain('"run_id": $states.input.run_id');
        expect(request).toContain(
          '"providers": $exists($states.input.stored_input) ? null : $states.input.providers',
        );
        expect(request).toContain(
          '"stored_input": $exists($states.input.stored_input) ? $states.input.stored_input : null',
        );
        expect(request).toContain(
          '"settings": $exists($states.input.settings) ? $states.input.settings : null',
        );
        expect(request).not.toContain("$string($states.input.settings)");
        expect(request).not.toBe("{% $string($states.input) %}");
        expect(request).not.toContain("fixture");
        expect(request).not.toContain("skip_github");
        expect(state.TimeoutSeconds).toContain("900000");
        expect(state.TimeoutSeconds).toContain("PrepareStartedAt");
      } else if (name.includes("Normalize") || name.includes("Finalize")) {
        if (name.includes("Normalize")) {
          expect(request).toContain(
            '"agent": $states.input.stage_agents.combination',
          );
          expect(request).not.toContain('"settings":');
        } else expect(request).not.toContain("$states.input.settings");
        expect(request).toContain(`"fixture": ${fixtureMachine}`);
        expect(request).toContain(`"skip_github": ${fixtureMachine}`);
        expect(request).not.toContain("$states.input.fixture");
        expect(request).not.toContain("$states.input.skip_github");
        expect(state.TimeoutSeconds).toBe(
          name.includes("Finalize") ? 5 * 60 : 45 * 60,
        );
      } else if (/Extract(?:Retry\d)?$/.test(name)) {
        expect(request).toContain(`"fixture": ${fixtureMachine}`);
        if (fixtureMachine) expect(request).toContain('"product_outcome":');
        else expect(request).not.toContain('"product_outcome":');
        for (const forbidden of [
          "repository",
          "pull_number",
          "providers",
          "stored_input",
          "reconciliation",
        ]) {
          expect(request).not.toContain(`"${forbidden}":`);
        }
        expect(state.TimeoutSeconds).toBe(45 * 60);
      } else {
        expect(request).not.toBe("{% $string($states.input) %}");
        for (const field of [
          "run_id",
          "repository",
          "pull_number",
          "bucket",
          "provider",
          "provider_attempt_id",
          "product_outcome",
          "fixture",
        ]) {
          expect(request).toContain(`"${field}":`);
        }
        for (const forbidden of [
          "launch_failure",
          "launch_attempt",
          "reconciliation",
          "provider_results",
        ]) {
          expect(request).not.toContain(`"${forbidden}":`);
        }
        expect(state.TimeoutSeconds).toBe(45 * 60);
      }
    });
  }
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  for (const resource of Object.values(tasks)) {
    const containers = (
      resource.Properties as {
        ContainerDefinitions: Array<{ StopTimeout?: number }>;
      }
    ).ContainerDefinitions;
    for (const container of containers) {
      expect(container.StopTimeout).toBe(120);
    }
  }
});

test("RunTask is scoped to task definitions and EventBridge to the managed ECS sync rule", () => {
  const template = synth();
  const policies = template.findResources("AWS::IAM::Policy");
  let sawManagedRule = false;
  let sawClusterCondition = false;
  for (const resource of Object.values(policies)) {
    const statements = (
      resource.Properties as {
        PolicyDocument: { Statement: Array<Record<string, unknown>> };
      }
    ).PolicyDocument.Statement;
    for (const statement of statements) {
      const actions = actionsOf(statement);
      const resources = resourcesOf(statement);
      if (actions.includes("ecs:RunTask")) {
        for (const resourceJson of resources) {
          expect(resourceJson).not.toBe('"*"');
        }
      }
      if (
        actions.includes("events:PutRule") ||
        actions.includes("events:PutTargets")
      ) {
        expect(resources.join(" ")).toContain(
          "StepFunctionsGetEventsForECSTaskRule",
        );
        sawManagedRule = true;
      }
      if (
        actions.includes("ecs:DescribeTasks") ||
        actions.includes("ecs:StopTask")
      ) {
        const condition = JSON.stringify(statement.Condition ?? {});
        expect(condition).toContain("ecs:cluster");
        sawClusterCondition = true;
      }
    }
  }
  expect(sawManagedRule).toBe(true);
  expect(sawClusterCondition).toBe(true);
});

test("Aurora and EFS use isolated subnets and tasks assign a public IP", () => {
  const template = synth();
  const subnets = template.findResources("AWS::EC2::Subnet");
  const isolated: string[] = [];
  const pub: string[] = [];
  for (const [id, resource] of Object.entries(subnets)) {
    const tags =
      (resource.Properties as { Tags?: Array<{ Key: string; Value: string }> })
        .Tags ?? [];
    const subnetType = tags.find(
      (tag) => tag.Key === "aws-cdk:subnet-type",
    )?.Value;
    if (subnetType === "Isolated") {
      isolated.push(id);
      expect(
        (resource.Properties as { MapPublicIpOnLaunch?: boolean })
          .MapPublicIpOnLaunch,
      ).toBeFalsy();
    }
    if (subnetType === "Public") {
      pub.push(id);
      expect(
        (resource.Properties as { MapPublicIpOnLaunch?: boolean })
          .MapPublicIpOnLaunch,
      ).toBe(true);
    }
  }
  expect(isolated.length).toBeGreaterThan(0);
  expect(pub.length).toBeGreaterThan(0);

  const dbGroups = template.findResources("AWS::RDS::DBSubnetGroup");
  for (const resource of Object.values(dbGroups)) {
    const ids = (
      (resource.Properties as { SubnetIds: unknown[] }).SubnetIds ?? []
    ).map((item) => JSON.stringify(item));
    expect(ids.join(" ")).toContain("Isolated");
    expect(ids.join(" ")).not.toContain("Public");
  }
  const mounts = template.findResources("AWS::EFS::MountTarget");
  expect(Object.keys(mounts).length).toBeGreaterThan(0);
  for (const resource of Object.values(mounts)) {
    expect(JSON.stringify(resource.Properties.SubnetId)).toContain("Isolated");
  }
  for (const def of machineDefinitions(template)) {
    expect(def).toContain('"AssignPublicIp":"ENABLED"');
  }
});

test("each task definition has a distinct task role", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  const roles = new Set<string>();
  for (const [id, resource] of Object.entries(tasks)) {
    const role = JSON.stringify(
      (resource.Properties as { TaskRoleArn: unknown }).TaskRoleArn,
    );
    if (roles.has(role)) {
      throw new Error(`${id} reuses a task role`);
    }
    roles.add(role);
  }
  expect(roles.size).toBe(Object.keys(tasks).length);
});

test("release interruption can inventory every workflow and the dedicated cluster", () => {
  const template = synth();
  const workflows = template.findResources("AWS::StepFunctions::StateMachine");
  expect(Object.keys(workflows).sort()).toEqual(
    [
      "ReviewMachine",
      "ModelCatalogMachine",
      "CodexConnection",
      "ClaudeConnection",
      "AntigravityConnection",
      "GrokConnection",
      "MuseConnection",
    ]
      .sort()
      .map((name) => expect.stringMatching(new RegExp(`^${name}[A-F0-9]{8}$`))),
  );
  for (const workflow of Object.values(workflows)) {
    expect(workflow.Properties.StateMachineType).toBe("STANDARD");
  }
  const clusters = Object.keys(template.findResources("AWS::ECS::Cluster"));
  expect(clusters).toEqual([expect.stringMatching(/^Cluster[A-F0-9]{8}$/)]);
  const reporters = Object.keys(
    template.findResources("AWS::Lambda::Function"),
  ).filter((id) => /^ReviewStatus[A-F0-9]{8}$/.test(id));
  expect(reporters).toHaveLength(1);
  template.resourceCountIs("AWS::ECS::Service", 0);
});

test("recovery skips admission and retained native work but schedules every extraction", async () => {
  const live = boundMachines(synth()).live;
  const top = live.States;
  const mode = top[live.StartAt];
  const recover = { recovery: { generation: 1 } };
  expect(
    await evaluateField(mode.Choices[0].Condition, { input: recover }),
  ).toBe(true);
  expect(await evaluateField(mode.Choices[0].Condition, { input: {} })).toBe(
    false,
  );
  expect(top[top[mode.Default].Next].Resource).toBe(
    "arn:aws:states:::lambda:invoke",
  );
  const preAgentBudget = top[mode.Choices[0].Next];
  expect(preAgentBudget.Type).toBe("Pass");
  const preAgent = top[preAgentBudget.Next];
  expect(preAgent.Resource).toBe("arn:aws:states:::lambda:invoke");
  const preAgentChoice = top[preAgent.Next];
  const recoveryChoice = top[preAgentChoice.Choices[0].Next];
  const recoveryReport = top[recoveryChoice.Choices[0].Next];
  const map = top[recoveryReport.Next];
  expect(map.Type).toBe("Map");
  const branch = map.ItemProcessor;
  const choice = branch.States[branch.StartAt];
  for (const reuse_native of [true, false]) {
    const reuse = await evaluateField(choice.Choices[0].Condition, {
      input: { reuse_native },
    });
    expect(reuse).toBe(reuse_native);
    const next = branch.States[reuse ? choice.Choices[0].Next : choice.Default];
    if (reuse) {
      expect(
        codexStageTask(
          branch.States,
          reuse ? choice.Choices[0].Next : choice.Default,
        ).Resource,
      ).toBe("arn:aws:states:::ecs:runTask.sync");
      expect(
        JSON.stringify(
          codexStageTask(
            branch.States,
            reuse ? choice.Choices[0].Next : choice.Default,
          ).Arguments,
        ),
      ).toContain("ExtractTask");
    } else {
      expect(next.Type).toBe("Choice");
      expect(next.Choices).toHaveLength(5);
    }
  }
  const normalize = Object.values(top).find(
    (s: any) =>
      s.Resource === "arn:aws:states:::ecs:runTask.sync" &&
      JSON.stringify(s.Arguments).includes("NormalizeTask"),
  ) as any;
  const request =
    normalize.Arguments.Overrides.ContainerOverrides[0].Environment.find(
      (v: any) => v.Name === "MAR_CLOUD_REQUEST",
    ).Value;
  const input = {
    run_id: "abcdefghijklmnop",
    repository: "acme/widget",
    pull_number: 7,
    bucket: "test-artifacts",
    normalization_attempt_id: "normalattempt001",
    stored_input: { size_bytes: 100, sha256: "a".repeat(64) },
    stored_input_path: "recovery/3/execution-input.json",
  };
  const decoded = JSON.parse(
    (await evaluateField(request, { input })) as string,
  );
  expect(decoded.stored_input_path).toBe("recovery/3/execution-input.json");
  expect(decoded.stored_input).toEqual(input.stored_input);
});

test("paid resume authorization has no public URL and keeps OAuth out of webhook and reporter", () => {
  const template = synth();
  const functions = Object.entries(
    template.findResources("AWS::Lambda::Function"),
  );
  const [authorizerID, authorizer] = functions.find(([id]) =>
    id.startsWith("ReviewAuthorizer"),
  )!;
  expect(authorizer.Properties.Environment.Variables.MAR_HANDLER_MODE).toBe(
    "authorize-review",
  );
  const policies = statementsForRole(
    template,
    authorizer.Properties.Role["Fn::GetAtt"][0],
  );
  const text = JSON.stringify(policies);
  expect(text).toContain("management/oauth");
  expect(text).toContain("grants:*");
  for (const forbidden of ["states:", "ecs:", "s3:", "dynamodb:PutItem"]) {
    expect(text).not.toContain(forbidden);
  }
  expect(
    JSON.stringify(template.findResources("AWS::Lambda::Url")),
  ).not.toContain(authorizerID);
  for (const prefix of ["Webhook", "ReviewStatus"]) {
    const [, fn] = functions.find(([id]) => id.startsWith(prefix))!;
    const access = JSON.stringify(
      statementsForRole(template, fn.Properties.Role["Fn::GetAtt"][0]),
    );
    expect(access).not.toContain("management/oauth");
    expect(access).toContain(authorizerID);
    if (prefix === "Webhook") {
      expect(fn.Properties.Environment.Variables.MAR_REVIEW_AUTHORIZER).toEqual(
        { "Fn::GetAtt": [authorizerID, "Arn"] },
      );
    }
    if (prefix === "ReviewStatus")
      expect(fn.Properties.ReservedConcurrentExecutions).toBeUndefined();
  }
});

function synthCanary(
  repository = "acme/canary",
  images = releaseImages,
  stackName = "Test",
): Template {
  const stack = new ReviewerStack(shippedApp(), stackName, {
    ...images,
    env: { account: "333344445555", region: "us-east-1" },
    githubAppId: 4697897,
    githubInstallationId: 156094796,
    githubPrivateKeyParameterName:
      "/multi-agent-reviewer/github-app/conn-castle/private-key",
    artifactBucketName: "mar-v3-development-artifacts-333344445555",
    resumeCanaryRepository: repository,
  });
  return Template.fromStack(stack);
}

function canaryMachine(template: Template): Record<string, any> {
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  const [, machine] = Object.entries(machines).find(([id]) =>
    id.startsWith("ResumeCanaryMachine"),
  )!;
  return JSON.parse(binding(machine.Properties.DefinitionString));
}

test("the default synthesis has no resume canary and rejects an invalid target", () => {
  for (const template of [synth()]) {
    expect(
      Object.keys(
        template.findResources("AWS::StepFunctions::StateMachine"),
      ).some((id) => id.startsWith("ResumeCanaryMachine")),
    ).toBe(false);
  }
  expect(() => synthCanary("not a repository")).toThrow(
    "resumeCanaryRepository must be owner/name",
  );
});

// The resume canary is the only recovery qualification path that reaches
// GitHub: live admission, preparation, reporting, recovery and publication,
// fixture review/extraction/grouping tasks without provider credentials, and
// no start path from the webhook.
test("resume canary is operator-only, credential-free and reports like the live workflow", () => {
  const template = synthCanary();
  const resources = template.toJSON().Resources as Record<string, any>;
  const [canaryId] = Object.entries(resources).find(
    ([id, r]) =>
      id.startsWith("ResumeCanaryMachine") &&
      r.Type === "AWS::StepFunctions::StateMachine",
  )!;
  const [liveId] = Object.entries(resources).find(
    ([id, r]) =>
      id.startsWith("ReviewMachine") &&
      r.Type === "AWS::StepFunctions::StateMachine",
  )!;
  const definition = JSON.stringify(
    resources[canaryId].Properties.DefinitionString,
  );
  const taskDefinitions = [
    ...definition.matchAll(/"Ref":"([A-Za-z]+Task[A-F0-9]{8})"/g),
  ].map((match) => match[1]);
  expect(taskDefinitions.length).toBeGreaterThan(4);
  for (const task of taskDefinitions) {
    if (/Review|Extract|Normalize/.test(task)) {
      expect(task).toMatch(/^Fixture/);
    }
  }
  expect(taskDefinitions.some((t) => t.startsWith("PrepareTask"))).toBe(true);
  expect(taskDefinitions.some((t) => t.startsWith("FinalizeTask"))).toBe(true);
  expect(definition).toContain("FinalizeTask");
  expect(definition).not.toContain("FixtureFinalizeTask");
  const startGrants = (role: string) =>
    Object.values(resources)
      .filter(
        (r) =>
          (r.Type === "AWS::IAM::Policy" &&
            JSON.stringify(r.Properties.Roles).includes(role)) ||
          false,
      )
      .flatMap((r) => r.Properties.PolicyDocument.Statement)
      .filter((st: any) =>
        JSON.stringify(st.Action).includes("states:StartExecution"),
      )
      .map((st: any) => JSON.stringify(st.Resource));
  const webhookRole = Object.keys(resources).find((id) =>
    /^WebhookServiceRole[A-F0-9]{8}$/.test(id),
  )!;
  const reportingRole = Object.keys(resources).find((id) =>
    /^ReviewStatusServiceRole[A-F0-9]{8}$/.test(id),
  )!;
  expect(startGrants(webhookRole)).toEqual([]);
  // Recovery starts on the original workflow, so reporting may start both.
  expect(startGrants(reportingRole).join()).toContain(liveId);
  expect(startGrants(reportingRole).join()).toContain(canaryId);
  const rule = Object.entries(resources).find(([id]) =>
    id.startsWith("ReviewStatusTerminal"),
  )![1];
  expect(JSON.stringify(rule.Properties.EventPattern)).toContain(canaryId);
  const outputs = Object.entries(resources).find(([id]) =>
    id.startsWith("HostedOutputs"),
  )![1];
  const value = JSON.stringify(outputs.Properties.Value);
  expect(value).toContain("resumeCanaryStateMachineArn");
  expect(value).toContain('\\"resumeCanaryRepository\\":\\"acme/canary\\"');
});

test("resume canary grouping can verify retained deployment and recovery inputs", () => {
  const template = synthCanary();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  const [, grouping] = Object.entries(tasks).find(([id]) =>
    id.startsWith("FixtureNormalizeTask"),
  )!;
  const statements = statementsForRole(template, taskRoleId(grouping));
  // The deployed original attempt failed reading its frozen deployment;
  // recovery also verifies its own immutable execution input before grouping.
  for (const pattern of [
    "deployments/*.json",
    "runs/*/execution-input.json",
    "runs/*/recovery/*/execution-input.json",
  ]) {
    expect(objectPatterns(statements, "s3:GetObject")).toContain(pattern);
    expect(objectPatterns(statements, "s3:PutObject")).not.toContain(pattern);
  }
  expect(objectPatterns(statements, "s3:PutObject")).toEqual([
    "runs/*/consolidate/*/result.json.gz",
  ]);
});

test("resume canary accepts only its repository and manual or recovery input", async () => {
  const definition = canaryMachine(synthCanary("Acme/Canary"));
  const target = definition.States[definition.StartAt];
  const accepts = async (input: Record<string, unknown>) =>
    evaluateField(target.Choices[0].Condition, { input });
  expect(await accepts({ repository: "acme/canary", automatic: false })).toBe(
    true,
  );
  expect(
    await accepts({ repository: "ACME/canary", recovery: { generation: 1 } }),
  ).toBe(true);
  expect(await accepts({ repository: "acme/other", automatic: false })).toBe(
    false,
  );
  expect(await accepts({ repository: "acme/canary", automatic: true })).toBe(
    false,
  );
  expect(definition.States[target.Default]).toEqual({
    Type: "Fail",
    Error: "resume_canary_target_rejected",
  });
  expect(definition.States[target.Choices[0].Next].Type).toBe("Choice");
});

// The original attempt carries the injected Codex usage limit and extraction
// usage limits into fixture tasks; every recovery generation gets success, and
// a reused native review extracts again with success.
test("resume canary injects its usage limit into the original attempt only", async () => {
  const definition = canaryMachine(synthCanary());
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/canary",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
  };
  const codex = {
    provider: "codex",
    reviewer_id: "codex",
    provider_attempt_id: "a0000000000000001",
    product_outcome: "usage_limit",
  };
  const claude = {
    provider: "claude",
    reviewer_id: "claude",
    provider_attempt_id: "a0000000000000002",
    product_outcome: "extraction_usage_limit",
  };
  const requests = async (
    item: Record<string, unknown>,
    input: Record<string, unknown>,
  ) => {
    const { calls } = await runBranch(definition, input, item, () => ({
      result: {},
    }));
    return calls
      .filter((call) => call.kind === "review" || call.kind === "extract")
      .map((call) => ({ kind: call.kind, request: cloudRequest(call.args) }));
  };
  const original = { ...execution, providers: [codex, claude] };
  expect(await requests(codex, original)).toEqual([
    {
      kind: "review",
      request: expect.objectContaining({
        product_outcome: "usage_limit",
        fixture: true,
      }),
    },
    {
      kind: "extract",
      request: expect.objectContaining({
        product_outcome: "usage_limit",
        fixture: true,
      }),
    },
  ]);
  const recovery = {
    ...original,
    recovery: { generation: 1 },
    providers: [codex, { ...claude, reuse_native: true }],
  };
  expect(await requests(codex, recovery)).toEqual([
    {
      kind: "review",
      request: expect.objectContaining({ product_outcome: "success" }),
    },
    {
      kind: "extract",
      request: expect.objectContaining({ product_outcome: "success" }),
    },
  ]);
  expect(await requests({ ...claude, reuse_native: true }, recovery)).toEqual([
    {
      kind: "extract",
      request: expect.objectContaining({ product_outcome: "success" }),
    },
  ]);
  // The canary's finalizer publishes; the fixture workflow's never does.
  const finalizeRequest = async (machine: Record<string, any>) => {
    const finalize = Object.values(machine.States as Record<string, any>).find(
      (s) => JSON.stringify(s.Arguments ?? {}).includes("FinalizeTask"),
    );
    const value =
      finalize.Arguments.Overrides.ContainerOverrides[0].Environment.find(
        (e: any) => e.Name === "MAR_CLOUD_REQUEST",
      ).Value;
    return JSON.parse(
      (await evaluateField(value, { input: original })) as string,
    );
  };
  expect(await finalizeRequest(definition)).toMatchObject({
    fixture: true,
    skip_github: false,
  });
  const machines = boundMachines(synthCanary());
  expect(await finalizeRequest(machines.canary)).toMatchObject({
    fixture: true,
    skip_github: false,
  });
  expect(await finalizeRequest(machines.live)).toMatchObject({
    fixture: false,
    skip_github: false,
    redrive_count: 0,
  });
});

test("redrive cannot renew original execution bounds or alter immutable ECS requests", async () => {
  const template = synthCanary();
  const original = "2026-10-11T10:00:00.000Z";
  const redrive = "2026-10-11T12:00:00.000Z";
  const malicious = {
    execution_deadline: "2099-01-01T00:00:00Z",
    stage_started_at: redrive,
  };
  const context = {
    Execution: {
      Id: EXECUTION,
      StartTime: original,
      RedriveTime: redrive,
      RedriveCount: 1,
    },
    State: { EnteredTime: redrive, RetryCount: 0 },
  };
  for (const resource of Object.values(
    template.findResources("AWS::StepFunctions::StateMachine"),
  )) {
    const definition = JSON.parse(
      binding(resource.Properties.DefinitionString),
    );
    if (definition.StartAt === "ChooseProvider") continue; // Catalog uses its immutable claim expiry, tested separately.
    const review = JSON.stringify(definition).includes("MachinePrepare");
    const check = async (states: Record<string, any>) => {
      for (const [name, task] of Object.entries(states)) {
        if (task.Resource === "arn:aws:states:::lambda:invoke") {
          const variables = (await evaluateField(
            states[`${name}Budget`].Assign,
            { input: malicious, context },
          )) as Record<string, unknown>;
          const payload = (await evaluateField(
            task.Arguments.Payload,
            { input: malicious, context },
            variables,
          )) as any;
          if (name.endsWith("Prepare")) {
            expect(payload.execution_deadline).toBe("2026-10-11T11:00:00.000Z");
            expect(payload.execution_started_at).toBeUndefined();
            expect(payload.redrive_count).toBe(1);
          } else {
            expect(payload.execution_deadline).toBe("2026-10-11T11:00:00.000Z");
          }
          expect(payload.stage_started_at).toBe(redrive);
          expect(
            task.Catch.some((c: any) => c.ErrorEquals.includes("States.ALL")),
          ).toBe(true);
        }
        if (task.Resource === "arn:aws:states:::ecs:runTask.sync") {
          const env =
            task.Arguments.Overrides.ContainerOverrides[0].Environment;
          const bound = env.find(
            (v: any) => v.Name === "MAR_EXECUTION_DEADLINE",
          );
          if (!review) {
            expect(bound).toBeUndefined();
            continue;
          }
          expect(
            await evaluateField(bound.Value, { input: malicious, context }),
          ).toBe("2026-10-11T11:00:00.000Z");
          const request = env.find(
            (v: any) => v.Name === "MAR_CLOUD_REQUEST",
          ).Value;
          expect(request).not.toContain("execution_deadline");
          if (/(Publish|Finalize)(Retry[23])?$/.test(name)) {
            const evaluated = JSON.parse(
              (await evaluateField(request, {
                input: malicious,
                context,
              })) as string,
            );
            expect(evaluated.redrive_count).toBe(1);
          }
          if (task.Catch)
            expect(JSON.stringify(task.Catch)).toContain("States.ALL");
        }
        if (task.Type === "Map") await check(task.ItemProcessor.States);
      }
    };
    await check(definition.States);
  }
});

test("expired branches retain local catches and do not run extraction or abort siblings", async () => {
  const item = {
    provider: "claude",
    reviewer_id: "claude-medium",
    provider_attempt_id: "a0000000000000001",
  };
  const execution = {
    run_id: "r0000000000000001",
    bucket: "mar-artifacts",
    repository: "acme/widgets",
    pull_number: 7,
    normalization_attempt_id: "n0000000000000001",
    providers: [item],
  };
  for (const definition of Object.values(boundMachines(synthCanary()))) {
    const { result, calls } = await runBranch(
      definition,
      execution,
      item,
      (call) => {
        if (call.kind === "review")
          return {
            error: {
              Error: "States.TaskFailed",
              Cause: "host exited before work",
            },
          };
        if (call.kind === "extract")
          throw new Error("expired branch started extraction");
        return { error: { Error: "ExecutionDeadline.timed_out" } };
      },
    );
    expect(result.reconciliation).toBe("unreconciled");
    expect(result.unreconciled_error).toBe("ExecutionDeadline.timed_out");
    expect(result.orchestration).toBeUndefined(); // returns the Map item, no uncaught Fail
    expect(calls.some((c) => c.kind === "extract")).toBe(false);
  }
});

test("preparation Lambda and capacity fallback share original identity and budget in every topology", async () => {
  const machines = Object.values(boundMachines(synthCanary()));
  const started = "2026-10-11T12:00:00.000Z";
  const executionStart = "2026-10-11T11:15:00.000Z";
  for (const machine of machines) {
    const states = machine.States;
    const [name, task] = Object.entries<any>(states).find(([name]) =>
      name.endsWith("Prepare"),
    )!;
    const budget = states[`${name}Budget`];
    expect(budget.Next).toBe(name);
    const variable = Object.keys(budget.Assign)[0];
    const capture = await evaluateField(budget.Assign[variable], {
      context: { State: { EnteredTime: started } },
    });
    expect(capture).toBe(started);
    expect(task.Resource).toBe("arn:aws:states:::lambda:invoke");
    expect(task.Retry).toEqual([lambdaCapacityRetry, lambdaInvocationRetry]);
    const capacity = task.Catch.find((c: any) =>
      c.ErrorEquals.includes("PrepareCapacity"),
    );
    expect(capacity).toBeDefined();
    const fallback = states[capacity.Next];
    expect(fallback.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
    const env = fallback.Arguments.Overrides.ContainerOverrides[0].Environment;
    expect(env.find((e: any) => e.Name === "MAR_CLOUD_REQUEST").Value).toBe(
      task.Arguments.Payload.request,
    );
    expect(
      fallback.Retry.every(
        (r: any) => !r.ErrorEquals.includes("States.TaskFailed"),
      ),
    ).toBe(true);
    const calc = async (expression: string, elapsed: number) => {
      const parsed = jsonata(expression.slice(2, -2));
      parsed.registerFunction(
        "millis",
        () => Date.parse(started) + elapsed * 1000,
      );
      return parsed.evaluate(
        {},
        {
          [variable]: capture,
          states: { context: { Execution: { StartTime: executionStart } } },
        },
      );
    };
    expect(await calc(task.TimeoutSeconds, 0)).toBe(900);
    expect(await calc(task.TimeoutSeconds, 3)).toBe(897);
    expect(await calc(fallback.TimeoutSeconds, 60)).toBe(840);
    // The fallback host's immutable commit bound is five seconds before the
    // same original physical envelope; fallback does not create a new stage.
    expect(
      await calc(
        env.find((e: any) => e.Name === "MAR_PREPARATION_DEADLINE").Value,
        60,
      ),
    ).toBe("2026-10-11T12:14:55.000Z");
    const runCap = jsonata(task.TimeoutSeconds.slice(2, -2));
    runCap.registerFunction("millis", () => Date.parse(started));
    expect(
      await runCap.evaluate(
        {},
        {
          [variable]: capture,
          states: {
            context: { Execution: { StartTime: "2026-10-11T11:02:00.000Z" } },
          },
        },
      ),
    ).toBe(120);
    expect(task.Arguments.Payload.execution_deadline).toBe(
      "{% $fromMillis($toMillis($states.context.Execution.StartTime) + 3600000) %}",
    );
    expect(task.Arguments.Payload.stage_started_at).toBe(`{% $${variable} %}`);
  }
});

test("every Prepare discards the Lambda response before the report and Map", async () => {
  const machines = Object.values(boundMachines(synthCanary()));
  expect(machines).toHaveLength(2);
  const payload = {
    run_id: "abcdefghijklmnop",
    stage: "prepare",
    status: "recorded",
    classification: "success",
  };
  // The Go runtime HTML-escapes each of these characters as six bytes.
  const maximum = {
    ...payload,
    review_description: {
      schema_version: "review-description.v1",
      source: "github_preparation",
      observed_at: "2026-11-22T12:00:00Z",
      run_manifest: {
        path: "run-manifest.json",
        size_bytes: 700,
        sha256: "a".repeat(64),
      },
      title: "<".repeat(1024),
      author_id: 2 ** 53,
      author_login: "&".repeat(100),
      head_ref: ">".repeat(1024),
      base_ref: ">".repeat(1024),
      head_repository: "<".repeat(250),
      base_repository: "<".repeat(250),
      unavailable: {},
    },
  };
  const provider = {
    provider: "codex",
    provider_attempt_id: "pppppppppppppppp",
  };
  const input = {
    run_id: payload.run_id,
    repository: "acme/widget",
    bucket: "review-artifacts",
    pull_number: 7,
    normalization_attempt_id: "nnnnnnnnnnnnnnnn",
    providers: [provider],
    padding: "x".repeat(255 * 1024),
  };
  const encoded = JSON.stringify(input);
  expect(Buffer.byteLength(encoded)).toBeLessThan(256 * 1024);
  const context = {
    Execution: { Id: EXECUTION, StartTime: "2026-11-22T12:00:00Z" },
    Task: { Token: "token" },
    Map: { Item: { Value: provider } },
  };
  const compare = (left: unknown, right: unknown) =>
    expect(JSON.stringify(left)).toBe(JSON.stringify(right));
  for (const { States: states } of machines) {
    const name = Object.keys(states).find((key) =>
      key.endsWith("MachinePrepare"),
    )!;
    const prepare = states[name];
    expect(prepare).toBeDefined();
    for (const field of [
      "Assign",
      "ResultSelector",
      "ResultPath",
      "OutputPath",
    ])
      expect(prepare[field]).toBeUndefined();

    const env = (Payload: unknown) => ({ Payload, StatusCode: 200 });
    const bareInput = await evaluateField(prepare.Output, {
      context,
      input,
      result: env(payload),
    });
    const enrichedInput = await evaluateField(prepare.Output, {
      context,
      input,
      result: env(maximum),
    });
    compare(bareInput, input);
    compare(enrichedInput, input);
    const capacity = prepare.Catch.find((c: any) =>
      c.ErrorEquals.includes("PrepareCapacity"),
    );
    compare(
      await evaluateField(capacity.Output, {
        context,
        input,
        errorOutput: { Error: "PrepareCapacity" },
      }),
      input,
    );
    const fallback = states[capacity.Next];
    compare(
      await evaluateField(fallback.Output, {
        context,
        input,
        result: { Tasks: [{ TaskArn: "fixture" }] },
      }),
      input,
    );
    expect(fallback.Next).toBe(prepare.Next);

    const next = states[prepare.Next];
    let map = next;
    let bareMapInput = bareInput;
    let enrichedMapInput = enrichedInput;
    if (next.Type === "Pass") {
      expect(prepare.Next).toBe(
        name.replace(/Prepare$/, "PreAgentLicenseBudget"),
      );
      const preAgent = states[next.Next];
      expect(preAgent.Resource).toBe("arn:aws:states:::lambda:invoke");
      const preAgentChoice = states[preAgent.Next];
      const recoveryChoice = states[preAgentChoice.Choices[0].Next];
      const report = states[recoveryChoice.Default];
      expect(report.Resource).toBe(
        "arn:aws:states:::sqs:sendMessage.waitForTaskToken",
      );
      bareMapInput = await evaluateField(preAgent.Output, {
        context,
        input: bareInput,
        result: env({ decision: "allowed" }),
      });
      enrichedMapInput = await evaluateField(preAgent.Output, {
        context,
        input: enrichedInput,
        result: env({ decision: "allowed" }),
      });
      bareMapInput = await evaluateField(report.Output, {
        context,
        input: bareMapInput,
      });
      enrichedMapInput = await evaluateField(report.Output, {
        context,
        input: enrichedMapInput,
      });
      // Strip license_decision for input equality comparison after verifying it was added.
      const bareRecord = bareMapInput as Record<string, unknown>;
      const enrichedRecord = enrichedMapInput as Record<string, unknown>;
      expect(bareRecord.license_decision).toBe("allowed");
      expect(enrichedRecord.license_decision).toBe("allowed");
      delete bareRecord.license_decision;
      delete enrichedRecord.license_decision;
      map = states[report.Next];
    } else if (next.Type === "Task") {
      expect(prepare.Next).toBe(name.replace(/Prepare$/, "ReportPrepared"));
      compare(
        await evaluateField(next.Arguments, { context, input: bareInput }),
        await evaluateField(next.Arguments, { context, input: enrichedInput }),
      );
      bareMapInput = await evaluateField(next.Output, {
        context,
        input: bareInput,
      });
      enrichedMapInput = await evaluateField(next.Output, {
        context,
        input: enrichedInput,
      });
      map = states[next.Next];
    }
    expect(map.Type).toBe("Map");
    compare(bareMapInput, input);
    compare(enrichedMapInput, input);
    for (const field of ["Items", "ItemSelector"]) {
      expect(map[field]).toBeDefined();
      compare(
        await evaluateField(map[field], { context, input: bareMapInput }),
        await evaluateField(map[field], { context, input: enrichedMapInput }),
      );
    }
  }
});

test("preparation Lambda reuses trusted digest with no VPC, database or provider authority", () => {
  const template = synth();
  const functions = template.findResources("AWS::Lambda::Function");
  const preparations = Object.entries(functions).filter(([id]) =>
    /^PrepareLambda/.test(id),
  );
  expect(preparations).toHaveLength(1);
  for (const [, resource] of preparations) {
    const p = resource.Properties;
    expect(p.VpcConfig).toBeUndefined();
    expect(p.MemorySize).toBe(2048);
    expect(p.Timeout).toBe(895);
    expect(p.EphemeralStorage.Size).toBe(10240);
    expect(p.ImageConfig.EntryPoint).toEqual(["/opt/mar/trusted-stage"]);
    expect(JSON.stringify(p.Code.ImageUri)).toContain(
      releaseImages.imageDigests.trusted,
    );
    const roleId = p.Role["Fn::GetAtt"][0];
    const policies = Object.values(
      template.findResources("AWS::IAM::Policy"),
    ).filter((policy: any) =>
      policy.Properties.Roles.some((r: any) => r.Ref === roleId),
    );
    expect(policies.length).toBeGreaterThan(0);
    const text = JSON.stringify(policies);
    expect(text).toContain("states:DescribeExecution");
    expect(text).not.toMatch(
      /states:(?:SendTask|StartExecution|StopExecution)|secretsmanager:|elasticfilesystem:/,
    );
    expect(p.Environment.Variables.MAR_DATABASE_SECRET_ARN).toBeUndefined();
    expect(
      p.Environment.Variables.MAR_GITHUB_PRIVATE_KEY_PARAMETER,
    ).toBeDefined();
  }
});

test("finalization retains the trusted ECS sync path and IPv4 network", () => {
  const template = synthCanary();
  template.resourceCountIs("AWS::EC2::NatGateway", 0);
  template.resourceCountIs("AWS::EC2::EgressOnlyInternetGateway", 0);
  template.resourceCountIs("AWS::EC2::VPCCidrBlock", 0);
  const functions = template.findResources("AWS::Lambda::Function");
  expect(
    Object.keys(functions).some((id) => /Finalize|Publisher/.test(id)),
  ).toBe(false);
  for (const [, machine] of Object.entries(boundMachines(template))) {
    const finalize = Object.values(machine.States as Record<string, any>).find(
      (s) =>
        s.Resource === "arn:aws:states:::ecs:runTask.sync" &&
        JSON.stringify(s.Arguments).includes("FinalizeTask"),
    )!;
    expect(finalize).toBeDefined();
    expect(finalize.TimeoutSeconds).toBe(300);
    expect(finalize.Arguments.TaskDefinition).toContain("FinalizeTask");
    expect(
      finalize.Arguments.NetworkConfiguration.AwsvpcConfiguration
        .AssignPublicIp,
    ).toBe("ENABLED");
    expect(
      JSON.stringify(
        finalize.Arguments.NetworkConfiguration.AwsvpcConfiguration.Subnets,
      ),
    ).toContain("Public");
    const env = finalize.Arguments.Overrides.ContainerOverrides[0].Environment;
    expect(env.some((e: any) => e.Name.startsWith("MAR_ECS_COMPLETION_"))).toBe(
      false,
    );
    expect(
      env.find((e: any) => e.Name === "MAR_EXECUTION_DEADLINE").Value,
    ).toBe(
      "{% $fromMillis($toMillis($states.context.Execution.StartTime) + 3600000) %}",
    );
  }
});

test("native normal fixture and canary stages retain sync with root-only completion identity", () => {
  const template = synthCanary(
    "acme/canary",
    completionTestImages,
    "MultiAgentReviewer",
  );
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  const taskDefinitions = template.findResources("AWS::ECS::TaskDefinition");
  const broker = Object.entries(
    template.findResources("AWS::Lambda::Function"),
  ).find(([id]) => id.startsWith("ECSCompletion"))!;
  expect(broker[1].Properties.Environment.Variables.MAR_HANDLER_MODE).toBe(
    "ecs-completion",
  );
  const pinConfig = JSON.parse(
    binding(
      broker[1].Properties.Environment.Variables.MAR_COMPLETION_DEFINITIONS,
    ),
  );
  expect(pinConfig.version).toBe(1);
  expect(pinConfig.definitions).toHaveLength(18);
  expect(pinConfig.images).toHaveLength(6);
  expect(new Set(pinConfig.images).size).toBe(6);
  let callbacks = 0;
  for (const [machineID, machine] of Object.entries(machines)) {
    if (!/^(ReviewMachine|ResumeCanaryMachine)/.test(machineID)) continue;
    const graph = JSON.parse(binding(machine.Properties.DefinitionString));
    walkStates(graph, (_name, state) => {
      if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") return;
      const args = state.Arguments as any;
      const taskID = Object.keys(taskDefinitions).find((id) =>
        args.TaskDefinition.includes(id),
      )!;
      expect(taskID).toBeTruthy();
      const task = taskDefinitions[taskID].Properties;
      const host = task.ContainerDefinitions.find(
        (c: any) => c.Name === "host",
      );
      const env = args.Overrides.ContainerOverrides[0].Environment;
      const native = ["review", "extract", "normalize"].includes(
        host.Command[1],
      );
      expect(env.some((e: any) => e.Name === "MAR_ECS_COMPLETION_TOKEN")).toBe(
        native,
      );
      if (!native) return;
      callbacks++;
      expect(args.Group).toBe("{% $states.context.Execution.Id %}");
      expect(state.Catch).toBeDefined();
      expect(
        env.find((e: any) => e.Name === "MAR_ECS_COMPLETION_TOKEN").Value,
      ).toBe("{% $states.context.Task.Token %}");
      expect(
        env.find((e: any) => e.Name === "MAR_ECS_COMPLETION_BROKER").Value,
      ).toContain(broker[0]);
      expect(
        env.find((e: any) => e.Name === "MAR_ECS_COMPLETION_DEADLINE").Value,
      ).toContain("Execution.StartTime");
      const pin = pinConfig.definitions.find((entry: any) =>
        entry.name.includes(taskID),
      );
      expect(pin).toBeDefined();
      expect(pin.stage).toBe(host.Command[1]);
      expect(pinConfig.images[pin.image]).toBe(binding(host.Image));
      expect(host.Environment ?? []).not.toEqual(
        expect.arrayContaining([
          expect.objectContaining({ Name: "MAR_ECS_COMPLETION_TOKEN" }),
        ]),
      );
      expect(state.Output).toBe("{% $states.input %}");
    });
  }
  expect(callbacks).toBeGreaterThan(20);
});

test("completion namespaces match CloudFormation unnamed state machines across all consumers", () => {
  for (const [template, count] of [
    [synth(), 1],
    [synthCanary(), 2],
  ] as const) {
    const machines = Object.entries(
      template.findResources("AWS::StepFunctions::StateMachine"),
    ).filter(([id]) =>
      /^(ReviewMachine|ResumeCanaryMachine)[0-9A-F]{8}$/.test(id),
    );
    expect(machines).toHaveLength(count);
    // Deployed ReviewMachine49B6703C-j2EExb6HMc0p and the independent
    // ProbeMachine-DjBV44bWYnAB prove the LogicalId-random CFN format.
    const expected = machines
      .map(([id, machine]) => {
        expect(machine.Properties.StateMachineName).toBeUndefined();
        return `arn:${binding({ Ref: "AWS::Partition" })}:states:us-east-1:333344445555:execution:${id}-`;
      })
      .sort();
    const functions = Object.entries(
      template.findResources("AWS::Lambda::Function"),
    );
    const broker = functions.find(([id]) =>
      /^ECSCompletion[0-9A-F]{8}$/.test(id),
    )![1];
    const observer = functions.find(([id]) =>
      /^ECSStoppedEvidence[0-9A-F]{8}$/.test(id),
    )![1];
    const canaryPrefix = expected.find((prefix) =>
      prefix.includes(":execution:ResumeCanaryMachine"),
    );
    expect(
      canaryPrefix === undefined
        ? broker.Properties.Environment.Variables
            .MAR_COMPLETION_CANARY_EXECUTION
        : binding(
            broker.Properties.Environment.Variables
              .MAR_COMPLETION_CANARY_EXECUTION,
          ),
    ).toBe(canaryPrefix);
    expect(
      observer.Properties.Environment.Variables.MAR_COMPLETION_CANARY_EXECUTION,
    ).toBeUndefined();
    expect(broker.Properties.Environment.Variables.MAR_BUCKET).toBeDefined();
    expect(
      observer.Properties.Environment.Variables.MAR_BUCKET,
    ).toBeUndefined();
    const observerActions = statementsForRole(
      template,
      observer.Properties.Role["Fn::GetAtt"][0],
    ).flatMap(actionsOf);
    expect(observerActions.filter((a) => a.startsWith("s3:"))).toEqual([]);

    for (const fn of [broker, observer]) {
      const prefixes: string[] = JSON.parse(
        binding(fn.Properties.Environment.Variables.MAR_COMPLETION_EXECUTIONS),
      );
      expect(prefixes.sort()).toEqual(expected);
      for (const prefix of prefixes) {
        expect(prefix).toMatch(
          /:execution:(ReviewMachine|ResumeCanaryMachine)[0-9A-F]{8}-$/,
        );
        expect(prefix).not.toContain(":execution:Test-");
        expect(prefix).not.toContain(":execution:MultiAgentReviewer-");
      }
    }
    const brokerRole = broker.Properties.Role["Fn::GetAtt"][0];
    const grants = statementsForRole(template, brokerRole).filter((statement) =>
      actionsOf(statement).includes("states:DescribeExecution"),
    );
    expect(grants).toHaveLength(1);
    expect([grants[0].Resource].flat().map(binding).sort()).toEqual(
      expected.map((prefix) => `${prefix}*:*`),
    );
    const rules = Object.entries(
      template.findResources("AWS::Events::Rule"),
    ).filter(([id]) => id.startsWith("ECSStoppedEvidenceRule"));
    expect(rules).toHaveLength(2);
    for (const [, rule] of rules) {
      expect(
        rule.Properties.EventPattern.detail.group
          .map((group: { prefix: unknown }) => binding(group.prefix))
          .sort(),
      ).toEqual(expected);
    }
  }
});

test("paid native roles can invoke only the broker and cannot write retained stop proof", () => {
  const template = synthCanary();
  const resources = template.toJSON().Resources as Record<string, any>;
  const policies = Object.values(template.findResources("AWS::IAM::Policy"));
  const nativeRoleIds = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  )
    .filter(
      ([id]) =>
        /ReviewTask|ExtractTask|NormalizeTask/.test(id) &&
        !id.startsWith("Fixture"),
    )
    .map(([, r]) => r.Properties.TaskRoleArn["Fn::GetAtt"][0]);
  for (const role of nativeRoleIds) {
    const statements = policies
      .filter((p) => JSON.stringify(p.Properties.Roles).includes(role))
      .flatMap((p) => p.Properties.PolicyDocument.Statement);
    const allows = statements.filter((s: any) => s.Effect === "Allow");
    const actions = allows.flatMap((s: any) => [s.Action].flat());
    expect(
      actions.some(
        (a: string) => a.startsWith("states:") || a === "ecs:DescribeTasks",
      ),
    ).toBe(false);
    const invokes = allows.filter((s: any) =>
      [s.Action].flat().includes("lambda:InvokeFunction"),
    );
    expect(invokes).toHaveLength(1);
    expect(JSON.stringify(invokes[0].Resource)).toContain("ECSCompletion");
    expect(JSON.stringify(invokes[0].Resource)).not.toContain(
      "ECSStoppedEvidence",
    );
    expect(
      JSON.stringify(
        allows.filter((s: any) => [s.Action].flat().includes("s3:PutObject")),
      ),
    ).not.toContain("ecs-stop-reports/");
  }
  const observer = Object.entries(resources).find(
    ([id, r]) =>
      id.startsWith("ECSStoppedEvidence") && r.Type === "AWS::Lambda::Function",
  )!;
  expect(observer[1].Properties.Environment.Variables.MAR_HANDLER_MODE).toBe(
    "ecs-stopped",
  );
  const rules = Object.entries(resources).filter(
    ([id, r]) =>
      id.startsWith("ECSStoppedEvidenceRule") && r.Type === "AWS::Events::Rule",
  );
  expect(rules).toHaveLength(2);
  const families: unknown[] = [];
  for (const [, rule] of rules) {
    expect(rule.Properties.EventPattern.detail.lastStatus).toEqual(["STOPPED"]);
    expect(rule.Properties.EventPattern.detail.group).toHaveLength(2);
    families.push(...rule.Properties.EventPattern.detail.taskDefinitionArn);
    expect(JSON.stringify(rule.Properties.Targets)).toContain(observer[0]);
  }
  expect(families).toHaveLength(18);
  expect(new Set(families.map(binding)).size).toBe(18);
  const stopFamilies = JSON.stringify(families);
  expect(stopFamilies).not.toContain("PrepareTask");
  expect(stopFamilies).not.toContain("FinalizeTask");
  expect(stopFamilies).not.toContain("FixtureLaunchFailedTask");
  const observerRole = observer[1].Properties.Role["Fn::GetAtt"][0];
  const observerStatements = policies
    .filter((p) => JSON.stringify(p.Properties.Roles).includes(observerRole))
    .flatMap((p) => p.Properties.PolicyDocument.Statement);
  expect(
    observerStatements
      .flatMap((s: any) => [s.Action].flat())
      .some((a: string) => a.startsWith("states:") || a === "ecs:RunTask"),
  ).toBe(false);
});

test("native completion uses the original run hour when a late stage has less time", async () => {
  const machine = canaryMachine(synthCanary());
  const expressions: string[] = [];
  walkStates(machine, (_name, state) => {
    if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") return;
    const env = (state.Arguments as any).Overrides.ContainerOverrides[0]
      .Environment;
    const value = env.find(
      (e: any) => e.Name === "MAR_ECS_COMPLETION_DEADLINE",
    )?.Value;
    if (value) expressions.push(value);
  });
  expect(expressions.length).toBeGreaterThan(0);
  for (const expression of new Set(expressions)) {
    const evaluator = jsonata(expression.slice(2, -2).trim());
    evaluator.assign("states", {
      context: {
        Execution: { StartTime: "2026-10-11T00:00:00Z" },
        State: { EnteredTime: "2026-10-11T00:59:00Z" },
      },
    });
    expect(await evaluator.evaluate({})).toBe("2026-10-11T01:00:00.000Z");
  }
});

test("independent stage agents route frozen selections to their own native tasks", async () => {
  const definition = boundMachines(synth()).live;
  const top = definition.States as Record<string, any>;
  const map = Object.values(top).find(
    (state: any) => state.Type === "Map",
  ) as any;
  const branch = map.ItemProcessor.States as Record<string, any>;
  const extraction = Object.values(branch).find(
    (state: any) =>
      state.Type === "Choice" && state.Default.endsWith("ExtractAgentInvalid"),
  ) as any;
  const combination = Object.values(top).find(
    (state: any) =>
      state.Type === "Choice" &&
      state.Default.endsWith("NormalizeAgentInvalid"),
  ) as any;
  const chosen = async (
    choice: any,
    states: Record<string, any>,
    input: any,
  ) => {
    for (const route of choice.Choices) {
      if (await evaluateField(route.Condition, { input }))
        return states[route.Next];
    }
    return states[choice.Default];
  };
  for (const normalizer of ["codex", "claude", "antigravity", "grok", "muse"]) {
    for (const combiner of ["codex", "claude", "antigravity", "grok", "muse"]) {
      const execution = {
        run_id: "r0000000000000001",
        bucket: "mar-artifacts",
        normalization_attempt_id: "n0000000000000001",
        stage_agents: {
          normalization: normalizer,
          combination: combiner,
        },
      };
      const input = await evaluateField(map.ItemSelector, {
        input: execution,
        context: {
          Map: {
            Item: {
              Value: {
                provider: "grok",
                reviewer_id: "grok-review",
                provider_attempt_id: "a0000000000000001",
              },
            },
          },
        },
      });
      const extract = await chosen(extraction, branch, input);
      const combine = await chosen(combination, top, execution);
      expect(extract.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
      expect(combine.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
      const expected =
        normalizer === "codex"
          ? "ExtractTask"
          : `${normalizer[0].toUpperCase()}${normalizer.slice(1)}ExtractTask`;
      expect(JSON.stringify(extract.Arguments.TaskDefinition)).toContain(
        expected,
      );
      const expectedCombiner =
        combiner === "codex"
          ? "NormalizeTask"
          : `${combiner[0].toUpperCase()}${combiner.slice(1)}NormalizeTask`;
      expect(
        decodeURIComponent(String(combine.Arguments.TaskDefinition)),
      ).toContain(expectedCombiner);
      expect(
        (
          cloudRequest(
            await evaluateField(combine.Arguments, { input: execution }),
          ) as { agent: string }
        ).agent,
      ).toBe(combiner);
      const payload = cloudRequest(
        await evaluateField(extract.Arguments, { input }),
      ) as { agent: string; provider: string };
      expect(payload.agent).toBe(normalizer);
      expect(payload.provider).toBe("grok");
    }
  }
  expect(
    (await chosen(extraction, branch, { normalizer_agent: "unsupported" }))
      .Error,
  ).toBe("invalid_stage_agent");
  expect(
    (
      await chosen(combination, top, {
        stage_agents: { combination: "unsupported" },
      })
    ).Error,
  ).toBe("invalid_stage_agent");
});

test("native stop patterns retain every family once within EventBridge's 2 KB quota", () => {
  const template = synthCanary(
    "acme/canary",
    completionTestImages,
    "MultiAgentReviewer",
  ).toJSON();
  const resources = template.Resources;
  const resolvePattern = (value: any): any => {
    if (value === null || typeof value !== "object") return value;
    if (Array.isArray(value)) return value.map(resolvePattern);
    if (value.Ref) {
      const constants: Record<string, string> = {
        "AWS::Partition": "aws",
        "AWS::Region": "us-east-1",
        "AWS::AccountId": "333344445555",
      };
      if (constants[value.Ref]) return constants[value.Ref];
      throw new Error(`Unresolved pattern Ref ${value.Ref}`);
    }
    if (value["Fn::Join"])
      return value["Fn::Join"][1]
        .map(resolvePattern)
        .join(value["Fn::Join"][0]);
    if (value["Fn::GetAtt"]) {
      const [name, attribute] = value["Fn::GetAtt"];
      if (resources[name]?.Type === "AWS::ECS::Cluster" && attribute === "Arn")
        return `arn:aws:ecs:us-east-1:333344445555:cluster/${"c".repeat(64)}`;
      throw new Error(`Unresolved pattern attribute ${name}.${attribute}`);
    }
    return Object.fromEntries(
      Object.entries(value).map(([key, node]) => [key, resolvePattern(node)]),
    );
  };
  const rules = Object.entries(resources).filter(
    ([id, r]: [string, any]) =>
      id.startsWith("ECSStoppedEvidenceRule") && r.Type === "AWS::Events::Rule",
  ) as [string, any][];
  expect(rules).toHaveLength(2);
  const actual: string[] = [];
  for (const [, rule] of rules) {
    const pattern = resolvePattern(rule.Properties.EventPattern);
    expect(Buffer.byteLength(JSON.stringify(pattern))).toBeLessThanOrEqual(
      2048,
    );
    expect(pattern.detail.desiredStatus).toEqual(["STOPPED"]);
    expect(pattern.detail.lastStatus).toEqual(["STOPPED"]);
    expect(pattern.detail.group).toHaveLength(2);
    actual.push(
      ...pattern.detail.taskDefinitionArn.map(
        (entry: { prefix: string }) => entry.prefix,
      ),
    );
  }
  const expected = Object.entries(resources)
    .filter(
      ([id, r]: [string, any]) =>
        r.Type === "AWS::ECS::TaskDefinition" &&
        /ReviewTask|ExtractTask|NormalizeTask/.test(id),
    )
    .map(
      ([, r]: [string, any]) =>
        `arn:aws:ecs:us-east-1:333344445555:task-definition/${r.Properties.Family}:`,
    );
  expect(actual.sort()).toEqual(expected.sort());
  expect(new Set(actual).size).toBe(expected.length);
});

test("all task families have one narrow STOPPED route and only native tasks are completion definitions", () => {
  for (const canary of [false, true]) {
    const template = completionRelease(canary);
    const resources = template.toJSON().Resources;
    const { cluster, stack, taskPrefix, executionPrefix, resolveValue } =
      completionBindings(
        resources,
        "aws-us-gov",
        "us-gov-west-1",
        "amazonaws.com",
      );
    const [[observerID, observer]] = Object.entries(
      template.findResources("AWS::Lambda::Function"),
    ).filter(
      ([, fn]) =>
        fn.Properties.Environment.Variables.MAR_HANDLER_MODE === "ecs-stopped",
    );
    const observerARN = { "Fn::GetAtt": [observerID, "Arn"] };
    const rules = Object.entries(
      template.findResources("AWS::Events::Rule"),
    ).filter(([, rule]) =>
      (rule.Properties.Targets ?? []).some(
        (target: any) => binding(target.Arn) === binding(observerARN),
      ),
    );
    const routes = new Map<string, unknown[]>();
    for (const [id, rule] of rules) {
      const { Targets, EventPattern, State } = rule.Properties;
      expect(State).toBe("ENABLED");
      expect(Targets).toEqual([
        {
          Arn: observerARN,
          Id: "Target0",
          RetryPolicy: {
            MaximumEventAgeInSeconds: 86400,
            MaximumRetryAttempts: 3,
          },
        },
      ]);
      const pattern = resolveValue(EventPattern);
      expect(Buffer.byteLength(JSON.stringify(pattern))).toBeLessThanOrEqual(
        2048,
      );
      expect(pattern).toEqual({
        source: ["aws.ecs"],
        "detail-type": ["ECS Task State Change"],
        detail: {
          clusterArn: [cluster],
          lastStatus: ["STOPPED"],
          desiredStatus: ["STOPPED"],
          taskDefinitionArn: expect.any(Array),
          group: expect.any(Array),
        },
      });
      const { taskDefinitionArn: families, group } = pattern.detail;
      expect(families.length).toBeGreaterThan(0);
      for (const entry of families) {
        expect(entry).toEqual({ prefix: expect.stringMatching(/:$/) });
        expect(routes.has(entry.prefix)).toBe(false);
        routes.set(entry.prefix, group);
      }
      if (id.startsWith("ECSStopOnly")) {
        expect(rule.DependsOn).toContain(observerID);
      }
    }
    const permissions = Object.values(
      template.findResources("AWS::Lambda::Permission"),
    )
      .map((permission) => permission.Properties)
      .filter(
        (permission) =>
          binding(permission.FunctionName) === binding(observerARN),
      );
    expect(permissions).toHaveLength(rules.length);
    for (const [id] of rules) {
      expect(permissions).toContainEqual({
        Action: "lambda:InvokeFunction",
        FunctionName: observerARN,
        Principal: "events.amazonaws.com",
        SourceArn: { "Fn::GetAtt": [id, "Arn"] },
      });
    }

    const taskDefinitions = template.findResources("AWS::ECS::TaskDefinition");
    expect(Object.keys(taskDefinitions)).toHaveLength(canary ? 31 : 28);
    expect([...routes.keys()].sort()).toEqual(
      Object.values(taskDefinitions)
        .map(({ Properties }) => `${taskPrefix}${Properties.Family}:`)
        .sort(),
    );
    const machines = Object.keys(
      template.findResources("AWS::StepFunctions::StateMachine"),
    );
    const machineGroup = (name: string) => {
      const id = machines.find((id) =>
        new RegExp(`^${name}[0-9A-F]{8}$`).test(id),
      );
      expect(id).toBeDefined();
      return { prefix: `${executionPrefix}${id}-` };
    };
    const live = [machineGroup("ReviewMachine")];
    if (canary) live.push(machineGroup("ResumeCanaryMachine"));
    const configured = JSON.parse(
      resolveValue(
        observer.Properties.Environment.Variables.MAR_STOP_ONLY_TASKS,
      ),
    );
    const allowed = new Map<string, unknown[]>();
    for (const { families, machines } of configured.workflows) {
      for (const name of families) {
        const family = configured.prefix + name;
        expect(allowed.has(family)).toBe(false);
        allowed.set(
          family,
          machines.map((id: string) => ({
            prefix: `${executionPrefix}${id}-`,
          })),
        );
      }
    }
    for (const [id, name] of Object.entries(configured.auth)) {
      const family = configured.prefix + name;
      expect(allowed.has(family)).toBe(false);
      allowed.set(family, [
        { prefix: `${executionPrefix}${id}-` },
        `family:${family}`,
      ]);
    }
    expect(allowed.has(configured.sql.family)).toBe(false);
    allowed.set(configured.sql.family, [configured.sql.stack]);
    expect(allowed.size).toBe(13);
    const native = JSON.parse(
      resolveValue(
        observer.Properties.Environment.Variables.MAR_COMPLETION_DEFINITIONS,
      ),
    ).definitions.map(({ name }: { name: string }) => name.split(":")[0]);
    const expectedNative: string[] = [];
    for (const [id, task] of Object.entries(taskDefinitions)) {
      const family = task.Properties.Family;
      const prefix = `${taskPrefix}${family}:`;
      const auth = id.match(/^(Codex|Claude|Antigravity|Grok|Muse)AuthTask/);
      let expected;
      if (/^(Prepare|Finalize)Task/.test(id)) {
        expected = live;
      } else if (auth) {
        expected = [machineGroup(`${auth[1]}Connection`), `family:${family}`];
      } else if (/CatalogTask/.test(id)) {
        expected = [machineGroup("ModelCatalogMachine")];
      } else if (id.startsWith("LifecycleSQL")) {
        expect(family).toBe("multi-agent-reviewer-lifecycle-sql");
        expected = [stack];
        const [ruleID] = rules.find(([, rule]) =>
          resolveValue(
            rule.Properties.EventPattern.detail.taskDefinitionArn,
          ).some((match: { prefix: string }) => match.prefix === prefix),
        )!;
        const [[permissionID]] = Object.entries(
          template.findResources("AWS::Lambda::Permission"),
        ).filter(
          ([, permission]) =>
            binding(permission.Properties.SourceArn) ===
            binding({ "Fn::GetAtt": [ruleID, "Arn"] }),
        );
        const [provisioner] = Object.values(
          template.findResources("Custom::HistoryReader"),
        );
        expect(provisioner.DependsOn).toEqual(
          expect.arrayContaining([ruleID, permissionID]),
        );
      } else {
        expect(id).toMatch(/(Review|Extract|Normalize)Task/);
        expectedNative.push(family);
        expect(routes.get(prefix)).toEqual(live);
        expect(allowed.has(family)).toBe(false);
        continue;
      }
      expect(routes.get(prefix)).toEqual(expected);
      expect(allowed.get(family)).toEqual(expected);
      const statements = statementsForRole(template, taskRoleId(task));
      expect(statements.flatMap(actionsOf)).not.toContain(
        "lambda:InvokeFunction",
      );
    }
    expect(native.sort()).toEqual(expectedNative.sort());
    const observerStatements = statementsForRole(
      template,
      observer.Properties.Role["Fn::GetAtt"][0],
    );
    expect(objectPatterns(observerStatements, "s3:PutObject")).toEqual([]);
    expect(objectPatterns(observerStatements, "s3:GetObject")).toEqual([]);
    expect(listPrefixes(observerStatements)).toEqual([]);
    expect(
      observerStatements
        .flatMap(actionsOf)
        .filter(
          (action) =>
            action.startsWith("states:") || action === "lambda:InvokeFunction",
        ),
    ).toEqual([]);
  }
});

// The STOPPED observer refuses to start on an allowlist that
// DecodeStopOnlyTasks (internal/ecscompletion/config.go) rejects, so every
// check made there is repeated here; change both together.
test("the synthesized stop-only allowlist satisfies the observer's decoder", () => {
  const machine = /^[A-Za-z0-9_-]{1,80}$/;
  const family = /^[A-Za-z0-9_-]{1,255}$/;
  const keys = (value: unknown) => {
    expect(value).toEqual(expect.any(Object));
    expect(Array.isArray(value)).toBe(false);
    return Object.keys(value as object).sort();
  };
  for (const canary of [false, true]) {
    const template = completionRelease(canary);
    const [observer] = Object.values(
      template.findResources("AWS::Lambda::Function"),
    ).filter(
      (fn) =>
        fn.Properties.Environment.Variables.MAR_HANDLER_MODE === "ecs-stopped",
    );
    for (const [partition, region, urlSuffix] of [
      ["aws", "ap-southeast-7", "amazonaws.com"],
      ["aws-cn", "cn-northwest-1", "amazonaws.com.cn"],
      ["aws-us-gov", "us-gov-west-1", "amazonaws.com"],
    ]) {
      const { cluster, resolveValue } = completionBindings(
        template.toJSON().Resources,
        partition,
        region,
        urlSuffix,
      );
      const body: string = resolveValue(
        observer.Properties.Environment.Variables.MAR_STOP_ONLY_TASKS,
      );
      expect(Buffer.byteLength(body)).toBeLessThanOrEqual(4096);
      const config = JSON.parse(body);
      expect(keys(config)).toEqual(["auth", "prefix", "sql", "workflows"]);
      expect(config.prefix).toEqual(expect.any(String));
      const arns: string[] = [];
      const add = (name: unknown, prefixed: boolean) => {
        expect(name).toEqual(expect.any(String));
        expect(name).not.toBe("");
        const full = prefixed ? config.prefix + name : (name as string);
        expect(full).toMatch(family);
        arns.push(full);
      };
      expect(config.workflows.length).toBeGreaterThan(0);
      for (const workflow of config.workflows) {
        expect(keys(workflow)).toEqual(["families", "machines"]);
        expect(workflow.families.length).toBeGreaterThan(0);
        expect(workflow.machines.length).toBeGreaterThan(0);
        for (const id of workflow.machines) expect(id).toMatch(machine);
        for (const name of workflow.families) add(name, true);
      }
      expect(keys(config.auth).length).toBeGreaterThan(0);
      for (const [id, name] of Object.entries(config.auth)) {
        expect(id).toMatch(machine);
        add(name, true);
      }
      expect(keys(config.sql)).toEqual(["family", "stack"]);
      add(config.sql.family, false);
      expect(new Set(arns).size).toBe(arns.length);
      const stackPrefix =
        cluster.split(":cluster/")[0].replace(":ecs:", ":cloudformation:") +
        ":stack/";
      expect(config.sql.stack.startsWith(stackPrefix)).toBe(true);
      expect(config.sql.stack.length).toBeGreaterThan(stackPrefix.length);
    }
  }
});

test("model catalogs discover metadata with isolated provider authority and fixed claim deadlines", async () => {
  const template = synth();
  const tasks = Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  ).filter(([id]) => /CatalogTask[0-9A-F]{8}$/.test(id));
  expect(tasks).toHaveLength(5);
  for (const [id, task] of tasks) {
    const host = task.Properties.ContainerDefinitions[0];
    expect(host.Command).toEqual(["cloud-stage", "catalog"]);
    expect(host.Environment).toContainEqual(
      expect.objectContaining({ Name: "MAR_CATALOG_IMAGE_DIGEST" }),
    );
    const provider = host.Environment.find(
      (env: any) => env.Name === "MAR_STAGE_AGENT",
    ).Value;
    const statements = statementsForRole(template, taskRoleId(task));
    expect(objectPatterns(statements, "s3:GetObject")).toEqual([]);
    expect(objectPatterns(statements, "s3:PutObject")).toEqual([]);
    const writes = statements.filter(
      (statement) =>
        actionsOf(statement).includes("dynamodb:PutItem") &&
        !JSON.stringify(statement.Resource).includes(
          "MultiAgentReviewerLifecycle",
        ),
    );
    expect(writes).toHaveLength(1);
    expect(writes[0].Condition).toEqual({
      "ForAllValues:StringEquals": {
        "dynamodb:LeadingKeys": [`model-catalog:${provider}`],
      },
    });
    const checks = statements.filter(
      (statement) =>
        actionsOf(statement).includes("dynamodb:ConditionCheckItem") &&
        !JSON.stringify(statement.Resource).includes(
          "MultiAgentReviewerLifecycle",
        ),
    );
    expect(checks).toHaveLength(1);
    expect(checks[0].Condition).toEqual({
      "ForAllValues:StringEquals": {
        "dynamodb:LeadingKeys": [`connection:${provider}`],
      },
    });
    expect(id.startsWith("Claude")).toBe(provider === "claude");
  }
  const resource = Object.entries(
    template.findResources("AWS::StepFunctions::StateMachine"),
  ).find(([id]) => id.startsWith("ModelCatalogMachine"))![1];
  const definition = JSON.parse(binding(resource.Properties.DefinitionString));
  expect(definition.States.ChooseProvider.Choices).toHaveLength(5);
  for (const state of Object.values(definition.States) as any[]) {
    if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") continue;
    expect(state.TimeoutSeconds).toBe(600);
    expect(state.Catch).toEqual([
      {
        ErrorEquals: ["States.ALL"],
        Output: "{% $states.input %}",
        Next: "RecordFailure",
      },
    ]);
    const env = state.Arguments.Overrides.ContainerOverrides[0].Environment;
    const bound = env.find((v: any) => v.Name === "MAR_EXECUTION_DEADLINE");
    expect(
      await evaluateField(bound.Value, {
        input: { expires: 1800000600 },
        context: { Execution: { RedriveTime: "2099-01-01T00:00:00Z" } },
      }),
    ).toBe("2027-01-15T08:10:00.000Z");
    expect(env.some((v: any) => v.Name === "MAR_ECS_COMPLETION_TOKEN")).toBe(
      false,
    );
  }
  template.hasResourceProperties("AWS::Scheduler::Schedule", {
    ScheduleExpression: "rate(1 day)",
    Target: Match.objectLike({ Input: '{"operation":"catalog_refresh"}' }),
  });
  template.hasResourceProperties("AWS::Scheduler::Schedule", {
    ScheduleExpression: "rate(1 day)",
    Target: Match.objectLike({ Input: '{"operation":"lifecycle_metadata"}' }),
  });
  expect(
    Buffer.byteLength(JSON.stringify(template.toJSON()), "utf8"),
  ).toBeLessThan(1_048_576);
  template.hasResourceProperties("AWS::Events::Rule", {
    EventPattern: Match.objectLike({
      source: ["aws.cloudformation"],
      detail: Match.objectLike({
        "status-details": { status: ["CREATE_COMPLETE", "UPDATE_COMPLETE"] },
      }),
    }),
  });
});

test("one private FIFO status writer needs no positive Lambda reservation or direct bypass", async () => {
  const template = synth();
  const queues = template.findResources("AWS::SQS::Queue");
  const [queueId, queue] = Object.entries(queues).find(([id]) =>
    /^ReviewStatusQueue[A-F0-9]{8}$/.test(id),
  )!;
  const [dlqId, dlq] = Object.entries(queues).find(([id]) =>
    /^ReviewStatusDLQ[A-F0-9]{8}$/.test(id),
  )!;
  expect(queue.Properties).toMatchObject({
    FifoQueue: true,
    ContentBasedDeduplication: true,
    SqsManagedSseEnabled: true,
    VisibilityTimeout: 540,
    MessageRetentionPeriod: 86400,
    RedrivePolicy: {
      deadLetterTargetArn: { "Fn::GetAtt": [dlqId, "Arn"] },
      maxReceiveCount: 10,
    },
  });
  expect(queue.DeletionPolicy).toBe("Retain");
  expect(dlq.Properties.MessageRetentionPeriod).toBe(14 * 86400);
  const functions = template.findResources("AWS::Lambda::Function");
  for (const fn of Object.values(functions))
    expect(fn.Properties.ReservedConcurrentExecutions).toBeUndefined();
  const [reporterId, reporter] = Object.entries(functions).find(([id]) =>
    /^ReviewStatus[A-F0-9]{8}$/.test(id),
  )!;
  template.hasResourceProperties("AWS::Lambda::EventSourceMapping", {
    BatchSize: 1,
    EventSourceArn: { "Fn::GetAtt": [queueId, "Arn"] },
    FunctionName: { Ref: reporterId },
    ScalingConfig: { MaximumConcurrency: 2 },
  });
  const role = reporter.Properties.Role["Fn::GetAtt"][0];
  const statements = statementsForRole(template, role);
  for (const action of [
    "states:SendTaskHeartbeat",
    "states:SendTaskSuccess",
    "states:SendTaskFailure",
  ])
    expect(statements.filter((s) => actionsOf(s).includes(action))).toEqual(
      expect.arrayContaining([expect.objectContaining({ Resource: "*" })]),
    );
  expect(
    JSON.stringify(template.findResources("AWS::Lambda::Permission")),
  ).not.toContain(reporterId);
  const webhook = Object.entries(functions).find(([id]) =>
    /^Webhook[A-F0-9]{8}$/.test(id),
  )![1];
  expect(
    webhook.Properties.Environment.Variables.MAR_REPORT_FUNCTION,
  ).toBeUndefined();
  expect(webhook.Properties.Environment.Variables.MAR_STATUS_QUEUE_URL).toEqual(
    { Ref: queueId },
  );
  const webhookStatements = statementsForRole(
    template,
    webhook.Properties.Role["Fn::GetAtt"][0],
  );
  expect(webhookStatements.flatMap(actionsOf)).toContain("sqs:SendMessage");
  expect(
    JSON.stringify(
      webhookStatements.filter((s) =>
        actionsOf(s).includes("lambda:InvokeFunction"),
      ),
    ),
  ).not.toContain(reporterId);
  let reports = 0;
  for (const definition of Object.values(boundMachines(synthCanary())))
    walkStates(definition, (_name, state) => {
      if (
        state.Resource !== "arn:aws:states:::sqs:sendMessage.waitForTaskToken"
      )
        return;
      reports++;
      const args = state.Arguments as any;
      expect(args.MessageGroupId).toBe("review-status");
      expect(args.MessageBody).toMatchObject({
        version: 1,
        kind: "workflow",
        task_token: "{% $states.context.Task.Token %}",
      });
      expect(args.MessageDeduplicationId).toBeUndefined();
      expect(args.MessageBody.event.stage_started_at).toBeUndefined();
      expect(state.HeartbeatSeconds).toBeUndefined();
      expect(String(state.TimeoutSeconds)).toContain("1200");
      expect(String(state.TimeoutSeconds)).toContain("Execution.StartTime");
      expect(state.Retry).toBeUndefined();
      expect(JSON.stringify(state.Output)).not.toContain("result.Payload");
    });
  expect(reports).toBeGreaterThan(5);
});

test("short Lambda retries consume their original stage and hour budgets", async () => {
  const live = boundMachines(synth()).live;
  let checked = 0;
  const now = Date.parse("2026-10-11T12:00:00.000Z");
  const states = {
    context: {
      Execution: { StartTime: new Date(now - 3540_000).toISOString() },
    },
  };
  walkStates(live, () => {});
  const scopes = [
    live.States,
    ...Object.values(live.States as Record<string, any>)
      .filter((s) => s.Type === "Map")
      .map((s) => s.ItemProcessor.States),
  ];
  for (const scope of scopes)
    for (const [name, task] of Object.entries(scope) as Array<[string, any]>) {
      if (
        task.Resource !== "arn:aws:states:::lambda:invoke" ||
        name.endsWith("Prepare")
      )
        continue;
      const expr = jsonata(task.TimeoutSeconds.slice(2, -2));
      expr.registerFunction("millis", () => now);
      const variable = `${name}StartedAt`;
      const first = await expr.evaluate(
        {},
        { states, [variable]: new Date(now - 10_000).toISOString() },
      );
      const later = await expr.evaluate(
        {},
        { states, [variable]: new Date(now - 25_000).toISOString() },
      );
      expect(first).toBeGreaterThan(0);
      expect(first).toBeLessThanOrEqual(60);
      expect(later).toBeLessThanOrEqual(first);
      // Early in the hour, the task must leave the handler time to retain and
      // return its outcome after the original work budget, including on retry.
      const workSeconds =
        name.endsWith("Admission") || name.endsWith("PreAgentLicense")
          ? 60
          : name.includes("Reconcile")
            ? 30
            : 90;
      const early = await expr.evaluate(
        {},
        {
          states: {
            context: {
              Execution: { StartTime: new Date(now - 600_000).toISOString() },
            },
          },
          [variable]: new Date(now - 10_000).toISOString(),
        },
      );
      expect(early).toBeGreaterThan(workSeconds - 10);
      expect(early).toBeLessThanOrEqual(workSeconds);
      checked++;
    }
  expect(checked).toBeGreaterThan(10);
});

test("application lifecycle writes cannot change update control and no secret has a resource policy", () => {
  const template = synth();
  const resources = template.toJSON().Resources;
  for (const resource of Object.values(resources) as any[]) {
    if (
      !["AWS::Lambda::Function", "AWS::ECS::TaskDefinition"].includes(
        resource.Type,
      )
    )
      continue;
    const role =
      resource.Type === "AWS::Lambda::Function"
        ? resource.Properties.Role?.["Fn::GetAtt"]?.[0]
        : resource.Properties.TaskRoleArn?.["Fn::GetAtt"]?.[0];
    if (!role) continue;
    const writes = statementsForRole(template, role).filter(
      (s: any) =>
        JSON.stringify(s.Resource).includes("MultiAgentReviewerLifecycle") &&
        actionsOf(s).some((a) =>
          [
            "dynamodb:PutItem",
            "dynamodb:UpdateItem",
            "dynamodb:DeleteItem",
          ].includes(a),
        ),
    );
    for (const statement of writes) {
      const keys = (statement as any).Condition?.[
        "ForAllValues:StringEquals"
      ]?.["dynamodb:LeadingKeys"];
      expect(Array.isArray(keys)).toBe(true);
      expect(keys).not.toContain("lifecycle");
      expect(
        keys.every((key: string) =>
          [
            "lifecycle-writer",
            "lifecycle-intent",
            "lifecycle-delivery",
            "lifecycle-availability",
            "lifecycle-status",
            "lifecycle-provision",
          ].includes(key),
        ),
      ).toBe(true);
    }
  }
  const secretPolicies = Object.values(resources).filter(
    (r: any) => r.Type === "AWS::SecretsManager::ResourcePolicy",
  ) as any[];
  expect(secretPolicies).toHaveLength(0);
  const provisioner = Object.values(resources).find(
    (r: any) =>
      r.Type === "AWS::Lambda::Function" &&
      r.Properties.Environment?.Variables?.MAR_HANDLER_MODE ===
        "lifecycle-schema-provision",
  ) as any;
  const statements = statementsForRole(
    template,
    provisioner.Properties.Role["Fn::GetAtt"][0],
  );
  const lists = statements.filter((s: any) =>
    actionsOf(s).includes("ecs:ListTasks"),
  );
  expect(lists.length).toBeGreaterThan(0);
  const cluster = Object.keys(resources).find(
    (id) => resources[id].Type === "AWS::ECS::Cluster",
  )!;
  expect(
    lists.some(
      (s: any) =>
        s.Resource === "*" &&
        JSON.stringify(s.Condition?.ArnEquals?.["ecs:cluster"]) ===
          JSON.stringify({ "Fn::GetAtt": [cluster, "Arn"] }),
    ),
  ).toBe(true);
  const mappings = Object.values(resources).filter(
    (r: any) => r.Type === "AWS::Lambda::EventSourceMapping",
  ) as any[];
  expect(
    mappings.some((r: any) =>
      JSON.stringify(r.Properties.EventSourceArn).includes("ReviewStatusDLQ"),
    ),
  ).toBe(true);
});

test("ReviewStatus distinguishes the live workflow from the optional canary", () => {
  const defaultTemplate = synth();
  const defaultFunctions = defaultTemplate.findResources(
    "AWS::Lambda::Function",
  );
  const defaultStatus = Object.entries(defaultFunctions).find(([id]) =>
    /^ReviewStatus[A-F0-9]{8}$/.test(id),
  )![1];
  const defaultReviewMachineId = Object.keys(
    defaultTemplate.findResources("AWS::StepFunctions::StateMachine"),
  ).find((id) => /^ReviewMachine[A-F0-9]{8}$/.test(id))!;
  expect(
    defaultStatus.Properties.Environment.Variables.MAR_STATE_MACHINE_ARN,
  ).toEqual({ Ref: defaultReviewMachineId });

  expect(
    defaultStatus.Properties.Environment.Variables.MAR_CANARY_MACHINE_ARN,
  ).toBeUndefined();

  const canaryTemplate = synthCanary();
  const canaryFunctions = canaryTemplate.findResources("AWS::Lambda::Function");
  const canaryStatus = Object.entries(canaryFunctions).find(([id]) =>
    /^ReviewStatus[A-F0-9]{8}$/.test(id),
  )![1];
  expect(
    canaryStatus.Properties.Environment.Variables.MAR_STATE_MACHINE_ARN,
  ).toEqual({ Ref: defaultReviewMachineId });
  expect(
    canaryStatus.Properties.Environment.Variables.MAR_CANARY_MACHINE_ARN,
  ).toEqual({
    Ref: expect.stringMatching(/^ResumeCanaryMachine[A-F0-9]{8}$/),
  });
});

test("application stack emits baseline CloudWatch alarms without SNS, alarmName, or ReviewRecorder prefix", () => {
  const template = synth();
  const alarms = Object.entries(
    template.findResources("AWS::CloudWatch::Alarm"),
  );
  expect(alarms.map(([id]) => id.replace(/[A-F0-9]{8}$/, "")).sort()).toEqual([
    "AlarmManagementErrors",
    "AlarmReviewAdmissionErrors",
    "AlarmReviewMachineFailed",
    "AlarmReviewMachineTimedOut",
    "AlarmReviewRecorderDLQ",
    "AlarmReviewRecorderErrors",
    "AlarmReviewStatusDLQ",
    "AlarmReviewStatusErrors",
    "AlarmWebhookErrors",
  ]);
  for (const [id, alarm] of alarms) {
    expect(id.startsWith("ReviewRecorder")).toBe(false);
    expect(alarm.Properties.AlarmName).toBeUndefined();
    expect(alarm.Properties.AlarmActions).toBeUndefined();
    expect(alarm.Properties.OKActions).toBeUndefined();
    expect(alarm.Properties.InsufficientDataActions).toBeUndefined();
    expect(alarm.Properties.EvaluationPeriods).toBe(1);
    expect(alarm.Properties.Threshold).toBe(1);
    expect(alarm.Properties.TreatMissingData).toBe("notBreaching");
  }
  expect(template.findResources("AWS::SNS::Topic")).toEqual({});
});

test("functionUrlConcurrencyCap optionally caps Webhook and Management without setting ReservedConcurrentExecutions by default", () => {
  const baseline = synth();
  const baselineFunctions = baseline.findResources("AWS::Lambda::Function");
  for (const prefix of ["Webhook", "Management"]) {
    const [, fn] = Object.entries(baselineFunctions).find(([id]) =>
      id.startsWith(prefix),
    )!;
    expect(fn.Properties.ReservedConcurrentExecutions).toBeUndefined();
  }

  const app = new cdk.App({
    context: {
      ...JSON.parse(readFileSync(resolve(__dirname, "../cdk.json"), "utf8"))
        .context,
      functionUrlConcurrencyCap: "10",
    },
  });
  const capped = Template.fromStack(releaseStacks(app).reviewer).toJSON();
  for (const prefix of ["Webhook", "Management"]) {
    const [, fn] = Object.entries<any>(capped.Resources).find(
      ([id, r]) => id.startsWith(prefix) && r.Type === "AWS::Lambda::Function",
    )!;
    expect(fn.Properties.ReservedConcurrentExecutions).toBe(10);
  }

  for (const invalid of [0, -1, 1.5]) {
    const badApp = new cdk.App();
    expect(
      () =>
        new ReviewerStack(badApp, "Test", {
          ...releaseImages,
          githubAppId: 4697897,
          githubInstallationId: 156094796,
          githubPrivateKeyParameterName:
            "/multi-agent-reviewer/github-app/conn-castle/private-key",
          artifactBucketName: "mar-v3-development-artifacts-333344445555",
          functionUrlConcurrencyCap: invalid,
        }),
    ).toThrow("functionUrlConcurrencyCap must be a positive integer");
  }
});

test("ReviewAdmission gets least-privilege licensing IAM while ReviewStatus, Webhook, PrepareLambda, and ECS tasks stay isolated", () => {
  const template = synth();
  const functions = template.findResources("AWS::Lambda::Function");
  const authTable = Object.keys(
    template.findResources("AWS::DynamoDB::Table"),
  ).find((id) => id.startsWith("ManagementAuth"))!;
  const [, admission] = Object.entries(functions).find(([id]) =>
    id.startsWith("ReviewAdmission"),
  )!;
  expect(admission.Properties.Environment.Variables.MAR_AUTH_TABLE).toEqual({
    Ref: authTable,
  });
  const admissionRole = admission.Properties.Role["Fn::GetAtt"][0];
  const admissionStatements = statementsForRole(template, admissionRole);
  const licenseSSM = admissionStatements.filter(
    (s) =>
      s.Effect === "Allow" &&
      JSON.stringify(s.Resource).includes("multi-agent-reviewer/license/"),
  );
  expect(licenseSSM).toHaveLength(1);
  expect(actionsOf(licenseSSM[0])).toEqual(["ssm:GetParameter"]);
  expect(JSON.stringify(licenseSSM[0].Resource)).toContain(
    "multi-agent-reviewer/license/key/*",
  );
  const licenseDynamo = admissionStatements.filter(
    (s) =>
      s.Effect === "Allow" &&
      JSON.stringify(s.Condition ?? {}).includes('"licensing"'),
  );
  expect(licenseDynamo).toHaveLength(1);
  expect(actionsOf(licenseDynamo[0]).sort()).toEqual([
    "dynamodb:GetItem",
    "dynamodb:PutItem",
  ]);
  expect(JSON.stringify(licenseDynamo[0].Resource)).toContain(authTable);

  for (const prefix of ["ReviewStatus", "Webhook", "PrepareLambda"]) {
    const [, fn] = Object.entries(functions).find(([id]) =>
      id.startsWith(prefix),
    )!;
    const roleStatements = statementsForRole(
      template,
      fn.Properties.Role["Fn::GetAtt"][0],
    );
    const text = JSON.stringify(roleStatements);
    expect(text).not.toContain("multi-agent-reviewer/license/");
    if (prefix === "ReviewStatus") {
      expect(
        fn.Properties.Environment.Variables.MAR_AUTH_TABLE,
      ).toBeUndefined();
      const authStatements = roleStatements.filter((s) =>
        JSON.stringify(s.Resource).includes(authTable),
      );
      expect(authStatements).toHaveLength(1);
      expect(JSON.stringify(authStatements[0].Condition)).toContain(
        '"review-progress"',
      );
      expect(JSON.stringify(authStatements[0].Condition)).not.toContain(
        '"licensing"',
      );
      // A skipped review-limit Check saves a manual request and wakes replay.
      expect(
        fn.Properties.Environment.Variables.MAR_LIFECYCLE_REPLAY,
      ).toBeDefined();
      expect(text).toContain("MultiAgentReviewerLifecycle-Replay*");
      expect(text).toContain("MultiAgentReviewerLifecyc-Replay*");
    }
  }
});

test("ReviewMachine routes Prepare and RecoveryMode through PreAgentLicense while ResumeCanaryMachine skips it", async () => {
  const canaryTemplate = synthCanary();
  const { live, canary } = boundMachines(canaryTemplate);
  expect(canary).toBeDefined();

  const liveStates = live.States;
  expect(liveStates.ReviewMachinePreAgentLicense).toBeDefined();
  expect(liveStates.ReviewMachinePreAgentLicenseChoice).toBeDefined();
  expect(liveStates.ReviewMachineRecoveryLicenseChoice).toBeDefined();
  expect(liveStates.ReviewMachinePreAgentNoChanges).toMatchObject({
    Type: "Succeed",
    Output: '{% "no_changes" %}',
  });
  expect(liveStates.ReviewMachineLicenseBlocked).toMatchObject({
    Type: "Succeed",
    Output: '{% "license_blocked" %}',
  });

  const preAgent = liveStates.ReviewMachinePreAgentLicense;
  expect(preAgent.Resource).toBe("arn:aws:states:::lambda:invoke");
  expect(preAgent.Arguments.Payload).toContain('"mode": "pre_agent"');
  expect(preAgent.Catch).toEqual([
    {
      ErrorEquals: ["States.ALL"],
      Next: "ReviewMachineReportPreparationFailure",
      Output: expect.stringContaining('"stage": "admission"'),
    },
  ]);

  const choice = liveStates.ReviewMachinePreAgentLicenseChoice;
  expect(choice.Default).toBe("ReviewMachineInvalidAdmission");
  for (const [decision, expectedNext] of [
    ["allowed", "ReviewMachineRecoveryLicenseChoice"],
    ["no_changes", "ReviewMachinePreAgentNoChanges"],
    ["license_blocked", "ReviewMachineLicenseBlocked"],
  ]) {
    const matched = choice.Choices.find(
      (c: any) => c.Condition && c.Condition.includes(`"${decision}"`),
    );
    expect(matched?.Next).toBe(expectedNext);
  }
  const recoveryChoice = liveStates.ReviewMachineRecoveryLicenseChoice;
  expect(recoveryChoice.Default).toBe("ReviewMachineReportPrepared");
  expect(recoveryChoice.Choices[0].Next).toBe("ReviewMachineReportRecovery");
  expect(
    await evaluateField(recoveryChoice.Choices[0].Condition, {
      input: { recovery: { generation: 1 } },
    }),
  ).toBe(true);
  expect(
    await evaluateField(recoveryChoice.Choices[0].Condition, { input: {} }),
  ).toBe(false);

  const canaryJSON = JSON.stringify(canary);
  expect(canaryJSON).not.toContain("PreAgentLicense");
  expect(canaryJSON).not.toContain("license_blocked");
});
