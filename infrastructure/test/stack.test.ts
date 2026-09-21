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

const releaseImages = {
  imageRepositoryName: "mar-images",
  imageDigests: Object.fromEntries(
    IMAGE_TARGETS.map((target) => [target, `sha256:${"a".repeat(64)}`]),
  ) as Record<ImageTarget, string>,
};

function synth(): Template {
  const app = new cdk.App();
  const stack = new ReviewerStack(app, "Test", {
    ...releaseImages,
    env: { account: "333344445555", region: "us-east-1" },
    githubAppId: 4697897,
    githubInstallationId: 156094796,
    githubPrivateKeyParameterName:
      "/multi-agent-reviewer/github-app/conn-castle/private-key",
    artifactBucketName: "mar-v3-development-artifacts-333344445555",
  });
  return Template.fromStack(stack);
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

test("auth timing preserves only scoped lifecycle metadata, never auth payloads", () => {
  const template = synth();
  const resources = template.toJSON().Resources;
  const timingLog = Object.entries(resources).find(([id]) =>
    id.startsWith("AuthTimingLogs"),
  )!;
  expect((timingLog[1] as any).Properties.RetentionInDays).toBe(14);
  const rules = Object.entries(resources).filter(
    ([id, resource]) =>
      (resource as any).Type === "AWS::Events::Rule" &&
      /Auth(Task|Workflow)Timing/.test(id),
  );
  expect(rules).toHaveLength(2);
  for (const [id, resource] of rules) {
    const props = (resource as any).Properties;
    const target = props.Targets[0];
    const targetArn = JSON.stringify(target.Arn);
    expect(targetArn).toContain(":log-group:");
    expect(targetArn).toContain(JSON.stringify({ Ref: timingLog[0] }));
    expect(targetArn).not.toContain("*");
    expect(target.Input).toBeUndefined();
    expect(target.InputPath).toBeUndefined();
    const paths = Object.values(target.InputTransformer.InputPathsMap);
    expect(paths).toContain("$.time");
    expect(paths.every((path) => typeof path === "string")).toBe(true);
    if (id.startsWith("AuthTaskTiming")) {
      expect(props.EventPattern.source).toEqual(["aws.ecs"]);
      expect(props.EventPattern.detail.lastStatus).toEqual([
        "RUNNING",
        "STOPPED",
      ]);
      expect(props.EventPattern.detail.clusterArn).toHaveLength(1);
      const definitions = props.EventPattern.detail.taskDefinitionArn;
      expect(definitions).toHaveLength(4);
      for (const ref of definitions) {
        const task = resources[ref.Ref];
        expect(task.Type).toBe("AWS::ECS::TaskDefinition");
        expect(task.Properties.ContainerDefinitions[0].Command).toEqual([
          "cloud-stage",
          "auth",
        ]);
      }
      expect(paths.sort()).toEqual(
        [
          "$.time",
          "$.detail.taskArn",
          "$.detail.taskDefinitionArn",
          "$.detail.lastStatus",
          "$.detail.createdAt",
          "$.detail.pullStartedAt",
          "$.detail.pullStoppedAt",
          "$.detail.startedAt",
          "$.detail.stoppedAt",
          "$.detail.availabilityZone",
          "$.detail.cpu",
          "$.detail.memory",
          "$.detail.platformVersion",
          "$.detail.containers[0].imageDigest",
          "$.detail.stopCode",
        ].sort(),
      );
    } else {
      expect(props.EventPattern.source).toEqual(["aws.states"]);
      expect(props.EventPattern.detail.stateMachineArn).toHaveLength(4);
      expect(paths.sort()).toEqual(
        [
          "$.time",
          "$.detail.executionArn",
          "$.detail.status",
          "$.detail.startDate",
          "$.detail.stopDate",
        ].sort(),
      );
    }
    const body = JSON.parse(
      target.InputTransformer.InputTemplate.replace(
        "<eventTime>",
        '"<eventTime>"',
      ),
    );
    expect(typeof body.message).toBe("string");
    expect(body.timestamp).toBe("<eventTime>");
    expect(body.message).not.toMatch(
      /aws.events.event|overrides|checkpoint|response/,
    );
  }
  const policy = Object.entries(resources).find(([id]) =>
    id.startsWith("AuthTimingPolicy"),
  )![1] as any;
  const fragments = policy.Properties.PolicyDocument["Fn::Join"][1];
  expect(fragments.filter((part: unknown) => typeof part !== "string")).toEqual(
    [{ "Fn::GetAtt": [timingLog[0], "Arn"] }],
  );
  const statement = JSON.parse(
    fragments
      .map((part: unknown) =>
        typeof part === "string" ? part : "timing-log-arn",
      )
      .join(""),
  ).Statement[0];
  expect(statement.Action).toEqual([
    "logs:CreateLogStream",
    "logs:PutLogEvents",
  ]);
  expect(statement.Resource).toBe("timing-log-arn");
  expect(statement.Principal.Service).toEqual([
    "events.amazonaws.com",
    "delivery.logs.amazonaws.com",
  ]);
  expect(statement.Condition).toEqual({
    StringEquals: { "aws:SourceAccount": "333344445555" },
  });
});

test("release templates need no development account or local Docker assets", () => {
  const app = new cdk.App();
  const stacks = releaseStacks(app);
  const template = Template.fromStack(stacks.reviewer).toJSON();
  const serialized = JSON.stringify(template);
  for (const forbidden of [
    "333344445555",
    "mar-v3-development",
    "hnb659fds",
    "aws:asset:path",
  ]) {
    expect(serialized).not.toContain(forbidden);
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
  });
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
  const { reviewer } = releaseStacks(new cdk.App());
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
  const { reviewer } = releaseStacks(new cdk.App());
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
  const { reviewer } = releaseStacks(new cdk.App());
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
  for (const [taskID, task] of Object.entries(
    template.findResources("AWS::ECS::TaskDefinition"),
  )) {
    for (const container of task.Properties.ContainerDefinitions) {
      if (taskID.startsWith("FixtureLaunchFailedTask")) {
        expect(JSON.stringify(container.Image)).toContain(
          `sha256:${"0".repeat(64)}`,
        );
      } else {
        assertDigest(container.Image);
      }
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
  expect(functions).toHaveLength(5);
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

function taskRoleId(resource: Record<string, unknown>): string {
  const arn = (resource.Properties as { TaskRoleArn: Record<string, string[]> })
    .TaskRoleArn;
  return arn["Fn::GetAtt"][0];
}

function statementsForRole(
  template: Template,
  roleId: string,
): Array<Record<string, unknown>> {
  const policies = template.findResources("AWS::IAM::Policy");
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

test("webhook scales to zero with descriptor-only S3 access and live workflow start", () => {
  const template = synth();
  template.resourceCountIs("AWS::Lambda::Function", 5);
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
  expect(text).toContain("states:StartExecution");
  expect(text).toContain("webhook-secret");
  for (const forbidden of [
    "s3:DeleteObject",
    "ecs:",
    "secretsmanager:",
    "elasticfilesystem:",
    "states:StopExecution",
  ]) {
    expect(text).not.toContain(forbidden);
  }
  expect(text).toContain("s3:PutObject");
  expect(text).toContain("runs/*/execution-input.json");
  const reads = webhookPolicies.flatMap(([, policy]) =>
    policy.Properties.PolicyDocument.Statement.filter((statement: any) =>
      actionsOf(statement).includes("s3:GetObject"),
    ),
  );
  expect(reads).toHaveLength(1);
  const lists = webhookPolicies.flatMap(([, policy]) =>
    policy.Properties.PolicyDocument.Statement.filter((statement: any) =>
      actionsOf(statement).includes("s3:ListBucket"),
    ),
  );
  expect(lists).toHaveLength(1);
  expect(lists[0].Condition).toEqual({
    StringLike: { "s3:prefix": "runs/*/execution-input.json" },
  });
  const resources = Array.isArray(reads[0].Resource)
    ? reads[0].Resource
    : [reads[0].Resource];
  expect(resources).toHaveLength(2);
  expect(JSON.stringify(resources[0])).toMatch(
    /\/runs\/\*\/execution-input\.json"/,
  );
  expect(JSON.stringify(resources[1])).toContain("/deployments/*.json");
  template.resourceCountIs("AWS::Lambda::Alias", 0);
});

test("management is limited to sign-in, repository checks and provider connections", () => {
  const { reviewer } = releaseStacks(new cdk.App());
  const template = Template.fromStack(reviewer);
  const raw = template.toJSON();
  template.hasResourceProperties("AWS::DynamoDB::Table", {
    BillingMode: "PAY_PER_REQUEST",
    KeySchema: [
      { AttributeName: "pk", KeyType: "HASH" },
      { AttributeName: "sk", KeyType: "RANGE" },
    ],
    TimeToLiveSpecification: { AttributeName: "expires", Enabled: true },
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
  const policies = entries.filter(
    ([id, r]) => id.startsWith("Management") && r.Type === "AWS::IAM::Policy",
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
  for (const marker of ["request", "result", "complete", "ready", "failed"])
    expect(JSON.stringify(onboardingGets)).toContain(
      `github-app/onboarding/*/${marker}`,
    );
  expect(JSON.stringify(onboardingGets)).not.toContain('onboarding/*"');
  const onboardingPuts = statements.filter((s) =>
    actionsOf(s).includes("ssm:PutParameter"),
  );
  expect(JSON.stringify(onboardingPuts)).toContain("*/result");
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
    .filter((s) => actionsOf(s).includes("states:StartExecution"));
  expect(start).toHaveLength(4);
  expect(JSON.stringify(start[0].Resource)).toContain("CodexConnection");
  expect(JSON.stringify(start[0].Resource)).not.toContain("ReviewMachine");
  expect(text).toContain("auth-handoff/ui-codex/*/checkpoint");
  expect(text).not.toContain("iam:PassRole");
  for (const provider of ["codex", "claude", "antigravity", "grok"]) {
    expect(text).toContain(`auth-handoff/ui-${provider}/*/result`);
    expect(JSON.stringify(onboardingPuts)).not.toContain(
      `auth-handoff/ui-${provider}/*/result`,
    );
  }
  for (const provider of ["codex", "claude", "antigravity", "grok"])
    expect(text).toContain(`auth-handoff/ui-${provider}/*/checkpoint`);
  for (const provider of ["claude", "antigravity"])
    expect(JSON.stringify(onboardingPuts)).toContain(
      `auth-handoff/ui-${provider}/*/response`,
    );
  expect(JSON.stringify(start)).not.toContain("ReviewMachine");
  // No function environment reference to its own URL: deployable dependency graph.
  const fn = entries.find(
    ([id, r]) =>
      id.startsWith("Management") && r.Type === "AWS::Lambda::Function",
  )!;
  expect(JSON.stringify(fn[1].Properties.Environment)).not.toContain(
    urls[0][0],
  );
});

test.each(["Codex", "Claude", "Antigravity", "Grok"])(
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
  expect(actionsOf(token[0])).toEqual(["ssm:PutParameter"]);
});

test("admission skips finish before Fargate and accepted work carries a verified handoff", () => {
  const template = synth();
  const live = parseDefinition(
    machineDefinitions(template).find((text) =>
      text.includes("AdmissionDecision"),
    )!,
  );
  const states = live.States as Record<string, Record<string, any>>;
  const admission = states[String(live.StartAt)];
  expect(admission.Resource).toBe("arn:aws:states:::lambda:invoke");
  expect(admission.Output).toContain("$states.result.Payload.handoff");
  const decision = states[admission.Next];
  expect(decision.Type).toBe("Choice");
  for (const choice of decision.Choices) {
    const next = states[choice.Next];
    if (choice.Condition.includes('"accepted"')) {
      expect(next.Resource).toBe("arn:aws:states:::ecs:runTask.sync");
      const request =
        next.Arguments.Overrides.ContainerOverrides[0].Environment.find(
          (entry: { Name: string }) => entry.Name === "MAR_CLOUD_REQUEST",
        );
      expect(request.Value).toContain(
        '"admission": $exists($states.input.admission)',
      );
      const report = states[next.Next];
      expect(report.Resource).toBe("arn:aws:states:::lambda:invoke");
      expect(states[report.Next].Type).toBe("Map");
    } else {
      expect(next.Type).toBe("Succeed");
      expect(next.Next).toBeUndefined();
    }
  }
  expect(states[decision.Default].Type).toBe("Fail");
  template.hasResourceProperties("AWS::Lambda::Function", {
    Environment: {
      Variables: Match.objectLike({
        MAR_HANDLER_MODE: "admission",
        MAR_REVIEW_PROGRESS_TABLE: Match.anyValue(),
      }),
    },
    VpcConfig: Match.absent(),
  });
});

test("status reporting is isolated, event-driven, and cannot fail a review", () => {
  const template = synth();
  template.hasResourceProperties("AWS::Lambda::Function", {
    MemorySize: 256,
    Timeout: 90,
    ReservedConcurrentExecutions: 1,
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
  const policies = JSON.stringify(
    Object.entries(template.findResources("AWS::IAM::Policy")).filter(([id]) =>
      id.startsWith("ReviewStatus"),
    ),
  );
  expect(policies).toContain("states:DescribeExecution");
  expect(policies).toContain("states:GetExecutionHistory");
  expect(policies).toContain("/manifest.json");
  expect(policies).toContain("/head.json");
  const reportingWrites = Object.entries(
    template.findResources("AWS::IAM::Policy"),
  )
    .filter(([id]) => id.startsWith("ReviewStatus"))
    .flatMap(([, resource]) => resource.Properties.PolicyDocument.Statement)
    .filter((statement) => actionsOf(statement).includes("s3:PutObject"));
  expect(reportingWrites).toHaveLength(1);
  expect(JSON.stringify(reportingWrites[0].Resource)).toContain(
    "runs/*/status/*",
  );
  for (const forbidden of [
    "native-output",
    "normalized-output",
    "ecs:",
    "states:StartExecution",
    "secretsmanager:",
    "elasticfilesystem:",
  ])
    expect(policies).not.toContain(forbidden);

  const live = parseDefinition(
    machineDefinitions(template).find((text) =>
      text.includes("AdmissionDecision"),
    )!,
  );
  const states = live.States as Record<string, Record<string, unknown>>;
  const checkReporting = (all: Record<string, Record<string, unknown>>) => {
    for (const [name, state] of Object.entries(all)) {
      if (state.Resource !== "arn:aws:states:::lambda:invoke") continue;
      if (name.includes("Reconcile")) {
        expect(state.Output).toContain('"reconciliation"');
        continue;
      }
      if (name.endsWith("Admission")) continue;
      expect(state.Output).toBe(
        name.endsWith("ReportComplete")
          ? '{% $merge([$states.input, {"review_result": $states.result.Payload}]) %}'
          : "{% $states.input %}",
      );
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
      expect(JSON.stringify(state.Retry)).not.toContain("States.ALL");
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
  for (const state of Object.values(branches)) {
    if (state.Resource !== "arn:aws:states:::ecs:runTask.sync") continue;
    const next = branches[String(state.Next)];
    expect(next.Type).toBe("Pass");
    expect(branches[String(next.Next)].Resource).toBe(
      "arn:aws:states:::lambda:invoke",
    );
  }
  const fixture = machineDefinitions(template).find(
    (text) => !text.includes("AdmissionDecision"),
  )!;
  expect(fixture).toContain("Reconcile");
  expect(fixture).not.toContain("ReportProvider");
});

test("join reports both decisions without changing the handoff or blocking on telemetry failure", () => {
  let checked = 0;
  for (const definition of machineDefinitions(synth()).filter((text) =>
    text.includes("MachinePrepare"),
  )) {
    const states = parseDefinition(definition).States as Record<string, any>;
    if (!Object.keys(states).some((name) => name.endsWith("Admission")))
      continue;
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
      expect(report.Resource).toBe("arn:aws:states:::lambda:invoke");
      expect(report.Arguments.Payload.join).toEqual({
        decision,
        results: "{% $states.input.provider_results %}",
      });
      expect(report.Arguments.Payload.execution_arn).toBe(
        "{% $states.context.Execution.Id %}",
      );
      expect(report.Output).toBe("{% $states.input %}");
      expect(report.Catch[0].Next).toBe(report.Next);
      expect(report.Catch[0].Output).toBe("{% $states.input %}");
      if (decision === "passed")
        expect(states[report.Next].Resource).toBe(
          "arn:aws:states:::ecs:runTask.sync",
        );
      else
        expect(states[report.Next].Error).toBe(
          "provider_reconciliation_failed",
        );
    }
  }
  expect(checked).toBe(1);
});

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
  // Outcomes are hand-authored from the boundary contract, not computed from
  // the condition under test. Failed reviewers with recorded manifests are true.
  const cases: [string, unknown, number, boolean][] = [
    ["one recorded", [true], 1, true],
    [
      "all recorded including failed reviewer",
      [true, true, true, true],
      4,
      true,
    ],
    ["unreconciled", [true, false], 2, false],
    ["missing result", [true], 2, false],
    ["extra recorded result", [true, true, true], 2, false],
    ["extra unrecorded result", [true, true, false], 2, false],
    ["null result", [true, null], 2, false],
    ["string result", [true, "true"], 2, false],
    ["object result", [true, { recorded: true }], 2, false],
    ["empty", [], 0, false],
    ["absent", undefined, 2, false],
    ["scalar true", true, 1, false],
    ["scalar string", "true", 1, false],
    ["twenty instances", Array(20).fill(true), 20, true],
  ];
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
    };
    const actual = await evaluate(gate.Choices[0].Condition, input);
    expect({ name, passed: actual }).toEqual({ name, passed });
    // Non-array cases test the gate only. A Map produces an array; malformed
    // task payloads are rejected by the typed Lambda input, not coerced into
    // missing results. The reference engine is not an AWS task evaluator.
    if (!Array.isArray(results)) continue;
    const report = states[actual ? gate.Choices[0].Next : gate.Default];
    expect(report.Arguments.Payload.join.decision).toBe(
      passed ? "passed" : "blocked",
    );
    expect(await evaluate(report.Output, input)).toEqual(input);
    expect(await evaluate(report.Catch[0].Output, input)).toEqual(input);
    expect(
      await evaluate(report.Arguments.Payload.join.results, input),
    ).toEqual(results);
    if (passed) {
      expect(states[report.Next].Resource).toBe(
        "arn:aws:states:::ecs:runTask.sync",
      );
      const request = states[
        report.Next
      ].Arguments.Overrides.ContainerOverrides[0].Environment.find(
        (item: any) => item.Name === "MAR_CLOUD_REQUEST",
      ).Value;
      for (const stored of [true, false]) {
        const control = {
          ...input,
          stored_input: stored ? input.stored_input : undefined,
        };
        expect(JSON.parse(await evaluate(request, control))).toEqual({
          run_id: input.run_id,
          repository: input.repository,
          pull_number: 7,
          bucket: input.bucket,
          normalization_attempt_id: input.normalization_attempt_id,
          providers: stored ? null : input.providers,
          stored_input: stored ? input.stored_input : null,
          fixture: false,
          skip_github: false,
        });
      }
    } else
      expect(states[report.Next].Error).toBe("provider_reconciliation_failed");
  }
});

test("launch reconciliation is isolated, bounded, and owns only diagnostic artifacts", () => {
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
    writes[0].Resource.map(flatten).map((resource: string) =>
      resource.slice(resource.indexOf("runs/")),
    ),
  ).toEqual([
    "runs/*/providers/*/review/*/manifest.json",
    "runs/*/providers/*/review/*/evidence/launch/*.json",
    "runs/*/providers/*/review/*/evidence/reconciliation-failures/*.json",
  ]);
  expect(listStatements[0].Condition).toEqual({
    StringLike: {
      "s3:prefix": [
        "runs/*/run-manifest.json",
        "runs/*/providers/*/review/*/manifest.json",
        "runs/*/providers/*/review/*/evidence/launch/*.json",
      ],
    },
  });
  for (const required of [
    "s3:GetObject",
    "s3:PutObject",
    "s3:ListBucket",
    "ecr:DescribeImages",
    "/evidence/launch/",
    "/manifest.json",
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
      expect(JSON.stringify(state.Retry)).toContain("States.TaskFailed");
      expect(JSON.stringify(state.Catch)).toContain("$states.errorOutput");
      expect(JSON.stringify(state.Catch)).toContain("reconciliation_failure");
      expect(JSON.stringify(state.Catch)).toContain("$sift");
    }
  }
});

test("every reconciler is bound to its paired ECS task and actual container image", () => {
  const template = synth();
  // Preserve intrinsic identities: the generic flatten helper's TOKEN would
  // hide a wrong task-definition or cluster reference.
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
              (caught: { Next: string }) => caught.Next === name,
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
  expect(pairs).toBe(36);
});

test("history, database credentials, and provider auth survive stack removal or replacement", () => {
  const template = synth();
  for (const type of [
    "AWS::RDS::DBCluster",
    "AWS::SecretsManager::Secret",
    "AWS::EFS::FileSystem",
  ]) {
    const resources = Object.values(template.findResources(type));
    expect(resources).toHaveLength(1);
    for (const resource of resources) {
      expect(resource.DeletionPolicy).toBe("Retain");
      expect(resource.UpdateReplacePolicy).toBe("Retain");
    }
  }
  template.hasResourceProperties("AWS::RDS::DBCluster", {
    DeletionProtection: true,
  });
});

test("Aurora is one private serverless v2 writer with min 0 and five-minute pause", () => {
  const template = synth();
  template.hasResourceProperties("AWS::RDS::DBCluster", {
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
  for (const [id, resource] of Object.entries(tasks)) {
    const container = (
      resource.Properties as {
        ContainerDefinitions: Array<{
          Secrets?: Array<{ Name: string }>;
        }>;
      }
    ).ContainerDefinitions[0];
    const secretNames = (container.Secrets ?? []).map((secret) => secret.Name);
    const isPrepare = id.startsWith("PrepareTask");
    const isFinalize = id.startsWith("FinalizeTask");
    const isFixtureFinalize = id.startsWith("FixtureFinalizeTask");
    const isClaude = id.startsWith("ClaudeReviewTask");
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
    expect(bucketLevelActions).toEqual([]);
    for (const provider of ["codex", "claude", "antigravity", "grok"]) {
      if (
        id.startsWith(
          `${provider[0].toUpperCase()}${provider.slice(1)}ReviewTask`,
        )
      ) {
        expect(puts).toContain(`providers/${provider}/review/`);
        expect(puts).not.toContain("normalization/");
        expect(reads).toContain("run-manifest.json");
        expect(reads).toContain("checkout.tar.gz");
        expect(reads).not.toContain("diff.patch");
        expect(reads).not.toContain("context/");
        expect(reads).not.toContain("providers/");
        expect(reads).not.toContain("normalization/");
      }
    }
    if (id.startsWith("NormalizeTask")) {
      expect(puts).toContain("normalization/");
      expect(puts).not.toContain("providers/");
      expect(reads).toContain("run-manifest.json");
      expect(reads).toContain("diff.patch");
      expect(reads).toContain("providers/");
      expect(reads).not.toContain("checkout.tar.gz");
      expect(reads).not.toContain("context/");
    }
    if (id.startsWith("FixtureReviewTask")) {
      expect(puts).toContain("providers/*/review/");
      expect(reads).toContain("run-manifest.json");
      expect(reads).toContain("checkout.tar.gz");
      expect(reads).not.toContain("diff.patch");
      expect(reads).not.toContain("context/");
      expect(reads).not.toContain("providers/");
      expect(secretNames).toEqual([]);
    }
    if (id.startsWith("FixtureNormalizeTask")) {
      expect(puts).toContain("normalization/");
      expect(reads).toContain("providers/");
      expect(reads).not.toContain("checkout.tar.gz");
      expect(secretNames).toEqual([]);
    }
    if (isFixtureFinalize) {
      expect(puts).toContain("runs/*/finalization/timing/*");
      expect(puts).not.toContain("providers/");
      expect(puts).not.toContain("normalization/");
      expect(reads).toContain("runs/");
      expect(secretNames).toEqual(["MAR_DATABASE_SECRET"]);
    }
    if (id.startsWith("PrepareTask")) {
      expect(reads).not.toContain("review-heads/*");
      expect(reads).toContain("runs/*/execution-input.json");
      expect(reads).not.toContain("run-manifest.json");
    }
    if (id.startsWith("FixturePrepareTask")) {
      expect(reads).toContain("runs/*/execution-input.json");
    }
  }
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

test("artifact bucket policy denies object deletion", () => {
  const template = synth();
  template.hasResourceProperties("AWS::S3::BucketPolicy", {
    PolicyDocument: {
      Statement: Match.arrayWith([
        Match.objectLike({
          Effect: "Deny",
          Principal: "*",
          Action: Match.arrayWith([
            "s3:DeleteObject",
            "s3:DeleteObjectVersion",
          ]),
        }),
      ]),
    },
  });
});

test("EFS has isolated provider access points", () => {
  const template = synth();
  template.resourceCountIs("AWS::EFS::AccessPoint", 3);
  template.hasResourceProperties("AWS::EFS::FileSystem", { Encrypted: true });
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
  template.resourceCountIs("AWS::StepFunctions::StateMachine", 6);
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  for (const resource of Object.values(machines)) {
    expect(resource.Properties.StateMachineType).toBe("STANDARD");
  }
  const reviewDefinitions = machineDefinitions(template).filter((def) =>
    def.includes("MachinePrepare"),
  );
  expect(reviewDefinitions).toHaveLength(2);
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
    "finalize",
    "grok",
    "normalize",
    "prepare",
  ]);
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
  expect(snapshot.functions.reporting.reserved_concurrency).toBe(1);
  expect(snapshot.workflow).toEqual({
    timeout_seconds: 10800,
    provider_concurrency: 40,
    platform_version: "LATEST",
  });
  // Conservative expansion of every unresolved token to 150 characters keeps
  // the current deployment inside Standard SSM's 4 KiB document limit.
  expect(
    Buffer.byteLength(value.replaceAll("TOKEN", "x".repeat(150))),
  ).toBeLessThan(4096);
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
  for (const prefix of ["Webhook", "ReviewAdmission"]) {
    const [, fn] = Object.entries(functions).find(([id]) =>
      id.startsWith(prefix),
    )!;
    const role = fn.Properties.Role["Fn::GetAtt"][0];
    const grants = statementsForRole(template, role).filter(
      (s) =>
        s.Effect === "Allow" &&
        resourcesOf(s).some((r) => r.includes("/deployments/*.json")),
    );
    expect(grants.some((s) => actionsOf(s).includes("s3:GetObject"))).toBe(
      true,
    );
    expect(grants.some((s) => actionsOf(s).includes("s3:PutObject"))).toBe(
      prefix === "Webhook",
    );
    if (prefix === "Webhook") {
      expect(fn.Properties.Environment.Variables.MAR_DEPLOYMENT_PARAMETER).toBe(
        parameter.Properties.Name,
      );
      expect(
        statementsForRole(template, role).some(
          (s) =>
            actionsOf(s).includes("ssm:GetParameter") &&
            JSON.stringify(s.Resource).includes("DeploymentSnapshot"),
        ),
      ).toBe(true);
    }
  }
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  for (const prefix of ["PrepareTask", "NormalizeTask", "FinalizeTask"]) {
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
    "fixtureStateMachineArn",
    "githubAppId",
    "githubInstallationId",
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
  ]);
  for (const task of Object.values(auth)) {
    expect(Object.keys(task).sort()).toEqual([
      "securityGroups",
      "subnets",
      "taskDefinition",
    ]);
  }
});

test("credential-free fixture machine uses only fixture stage tasks", () => {
  const template = synth();
  const tasks = template.findResources("AWS::ECS::TaskDefinition");
  const taskId = (prefix: string): string => {
    const found = Object.keys(tasks).find((id) => id.startsWith(prefix));
    if (!found) throw new Error(`missing ${prefix}`);
    return found;
  };
  const machines = template.findResources("AWS::StepFunctions::StateMachine");
  const fixture = Object.entries(machines).find(([id]) =>
    id.startsWith("FixtureMachine"),
  )?.[1];
  if (!fixture) throw new Error("missing fixture machine");
  const definition = JSON.stringify(fixture.Properties.DefinitionString);
  for (const prefix of [
    "FixturePrepareTask",
    "FixtureReviewTask",
    "FixtureNormalizeTask",
    "FixtureFinalizeTask",
  ]) {
    expect(definition).toContain(taskId(prefix));
  }
  for (const prefix of [
    "PrepareTask",
    "CodexReviewTask",
    "ClaudeReviewTask",
    "AntigravityReviewTask",
    "GrokReviewTask",
    "NormalizeTask",
    "FinalizeTask",
  ]) {
    expect(definition).not.toContain(taskId(prefix));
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
        expect(selector).not.toContain("normalization_attempt_id");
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
        if (isLaunchReconcile) {
          expect(state.Retry).toBeUndefined();
        } else {
          expect(errors).toContain("ECS.AmazonECSException");
          expect(errors).toContain("ECS.ServerException");
          expect(errors).toContain("AmazonECS.Unknown");
        }
        const isFinalizer = name.includes("Finalize");
        if (isFinalizer) {
          expect(errors).toContain("States.TaskFailed");
        } else {
          expect(errors).not.toContain("States.TaskFailed");
        }
        for (const caught of catches) {
          if (caught.Output?.includes("launch_failure")) {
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

test("workflow controls fixture mode and leaves deadline headroom", () => {
  const template = synth();
  for (const def of machineDefinitions(template).filter((def) =>
    def.includes("MachinePrepare"),
  )) {
    const parsed = parseDefinition(def);
    expect(parsed.TimeoutSeconds).toBe(3 * 60 * 60);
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
        expect(state.TimeoutSeconds).toBe(15 * 60);
      } else if (name.includes("Normalize") || name.includes("Finalize")) {
        expect(request).not.toContain("$states.input.settings");
        expect(request).toContain(`"fixture": ${fixtureMachine}`);
        expect(request).toContain(`"skip_github": ${fixtureMachine}`);
        expect(request).not.toContain("$states.input.fixture");
        expect(request).not.toContain("$states.input.skip_github");
        expect(state.TimeoutSeconds).toBe(
          name.includes("Finalize") ? 5 * 60 : 45 * 60,
        );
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
