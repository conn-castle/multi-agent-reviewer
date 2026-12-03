import * as cdk from "aws-cdk-lib";
import * as dynamodb from "aws-cdk-lib/aws-dynamodb";
import * as ec2 from "aws-cdk-lib/aws-ec2";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as ecs from "aws-cdk-lib/aws-ecs";
import * as efs from "aws-cdk-lib/aws-efs";
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as iam from "aws-cdk-lib/aws-iam";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as logs from "aws-cdk-lib/aws-logs";
import * as rds from "aws-cdk-lib/aws-rds";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as scheduler from "aws-cdk-lib/aws-scheduler";
import * as secretsmanager from "aws-cdk-lib/aws-secretsmanager";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import * as ssm from "aws-cdk-lib/aws-ssm";
import { createAuthTable, createHistoryReaderSecret } from "./storage";
import type { ImageTarget } from "./stack";
import {
  CONSOLIDATE_RESULT,
  DEPLOYMENT_PARAMETER,
  NORMALIZE_RESULT,
  PREPARE_RESULT,
  PUBLISH_EXACT_OBJECTS,
  REVIEW_RESULT,
  StageTask,
  capitalize,
  createLifecycleSQL,
  githubIdString,
  grantCreateOnly,
  grantExactListing,
  grantReadOnly,
  providerStage,
} from "./tasks";
import { WORKFLOW_RUNTIME, ecsTask } from "./workflow";

export interface ManagementProps {
  vpc: ec2.Vpc;
  modelSg: ec2.ISecurityGroup;
  publishSg: ec2.ISecurityGroup;
  bucket: s3.IBucket;
  authFs: efs.FileSystem;
  accessPoints: Record<
    "codex" | "antigravity" | "grok" | "muse",
    efs.AccessPoint
  >;
  aurora: rds.DatabaseCluster;
  githubKey: ssm.IStringParameter;
  claudeToken: ssm.IStringParameter;
  repository: ecr.IRepository;
  cluster: ecs.Cluster;
  providerImages: Record<
    "codex" | "claude" | "antigravity" | "grok" | "muse",
    ecs.ContainerImage
  >;
  trustedImage: ecs.ContainerImage;
  authTasks: Record<string, StageTask>;
  reporting: lambda.DockerImageFunction;
  admission: lambda.DockerImageFunction;
  reviewMachine: sfn.StateMachine;
  reportedMachines: sfn.StateMachine[];
  imageDigests: Record<ImageTarget, string>;
  githubAppId: number;
  githubInstallationId: number;
  githubPrivateKeyParameterName: string;
  droppedCapabilities: readonly string[];
  functionUrlConcurrencyCap?: number;
}

export interface ManagementResources {
  connectionMachines: Record<string, sfn.StateMachine>;
  authTable: dynamodb.Table;
  authorizer: lambda.DockerImageFunction;
  historyReaderSecret: secretsmanager.Secret;
  lifecycleTable: string;
  lifecycleCache: string;
  lifecycleKey: string;
  hasLifecycleKey: cdk.CfnCondition;
  lifecycleSQL: StageTask;
  lifecycleSQLBinding: {
    Cluster: string;
    Definition: string;
    Subnets: string[];
    SecurityGroups: string[];
  };
  historyReaderProvisioner: lambda.DockerImageFunction;
  historyReader: cdk.CustomResource;
  management: lambda.DockerImageFunction;
  catalogTasks: StageTask[];
  catalogMachine: sfn.StateMachine;
}

export function createManagement(
  scope: cdk.Stack,
  props: ManagementProps,
): ManagementResources {
  // A durable execution owns native login after the browser request ends.
  // Each workflow can run only its provider's authentication task.
  const connectionMachines: Record<string, sfn.StateMachine> = {};
  for (const provider of ["codex", "claude", "antigravity", "grok", "muse"]) {
    const connectionRole = new iam.Role(
      scope,
      `${capitalize(provider)}ConnectionRole`,
      {
        assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
      },
    );
    props.authTasks[provider].definition.grantRun(connectionRole);
    connectionRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
        resources: [
          scope.formatArn({
            service: "events",
            resource: "rule",
            resourceName: "StepFunctionsGetEventsForECSTaskRule",
          }),
        ],
      }),
    );
    connectionRole.addToPrincipalPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:DescribeTasks", "ecs:StopTask"],
        resources: ["*"],
        conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
      }),
    );
    const connectionTask = ecsTask(
      scope,
      `${capitalize(provider)}ConnectionLogin`,
      props.cluster,
      props.vpc,
      props.authTasks[provider],
      props.modelSg,
      20 * 60,
      "{% $string($states.input) %}",
      false,
      false,
    );
    connectionMachines[provider] = new sfn.StateMachine(
      scope,
      `${capitalize(provider)}Connection`,
      {
        stateMachineType: sfn.StateMachineType.STANDARD,
        role: connectionRole,
        definitionBody: sfn.DefinitionBody.fromChainable(connectionTask),
        queryLanguage: sfn.QueryLanguage.JSONATA,
        timeout: cdk.Duration.minutes(20),
      },
    );
  }

  const authTable = createAuthTable(scope);
  props.reporting.addEnvironment(
    "MAR_REVIEW_PROGRESS_TABLE",
    authTable.tableName,
  );
  props.reporting.addToRolePolicy(
    new iam.PolicyStatement({
      actions: [
        "dynamodb:GetItem",
        "dynamodb:PutItem",
        "dynamodb:TransactWriteItems",
      ],
      resources: [authTable.tableArn],
      conditions: {
        "ForAllValues:StringEquals": {
          "dynamodb:LeadingKeys": ["review-progress"],
        },
      },
    }),
  );
  props.admission.addEnvironment(
    "MAR_REVIEW_PROGRESS_TABLE",
    authTable.tableName,
  );
  props.admission.addEnvironment("MAR_AUTH_TABLE", authTable.tableName);
  props.admission.addToRolePolicy(
    new iam.PolicyStatement({
      actions: [
        "dynamodb:GetItem",
        "dynamodb:PutItem",
        "dynamodb:TransactWriteItems",
      ],
      resources: [authTable.tableArn],
      conditions: {
        "ForAllValues:StringEquals": {
          "dynamodb:LeadingKeys": ["review-progress"],
        },
      },
    }),
  );
  props.admission.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["dynamodb:GetItem", "dynamodb:PutItem"],
      resources: [authTable.tableArn],
      conditions: {
        "ForAllValues:StringEquals": {
          "dynamodb:LeadingKeys": ["licensing"],
        },
      },
    }),
  );
  props.admission.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      resources: [
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: "multi-agent-reviewer/license/key/*",
        }),
      ],
    }),
  );
  const authorizer = new lambda.DockerImageFunction(scope, "ReviewAuthorizer", {
    code: lambda.DockerImageCode.fromEcr(props.repository, {
      tagOrDigest: props.imageDigests.management,
    }),
    architecture: lambda.Architecture.X86_64,
    memorySize: 128,
    timeout: cdk.Duration.seconds(15),
    environment: {
      MAR_HANDLER_MODE: "authorize-review",
      MAR_AUTH_TABLE: authTable.tableName,
    },
    logGroup: new logs.LogGroup(scope, "ReviewAuthorizerLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  (authorizer.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.imageDigests.management),
  );
  authorizer.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameters"],
      resources: ["oauth", "outputs"].map((name) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/management/${name}`,
        }),
      ),
    }),
  );
  authorizer.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["dynamodb:GetItem"],
      resources: [authTable.tableArn],
      conditions: {
        "ForAllValues:StringLike": { "dynamodb:LeadingKeys": ["grants:*"] },
      },
    }),
  );
  authorizer.grantInvoke(props.reporting);
  props.reporting.addEnvironment(
    "MAR_RESUME_AUTHORIZER",
    authorizer.functionArn,
  );
  props.reporting.addEnvironment("MAR_CLUSTER_ARN", props.cluster.clusterArn);

  new iam.Policy(scope, "ReviewResumeStart", {
    roles: [props.reporting.role!],
    statements: [
      new iam.PolicyStatement({
        actions: ["states:StartExecution"],
        resources: props.reportedMachines.map(
          (machine) => machine.stateMachineArn,
        ),
      }),
    ],
  });
  props.reporting.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ecs:ListTasks", "ecs:DescribeTasks"],
      resources: ["*"],
      conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
    }),
  );
  grantCreateOnly(props.bucket, props.reporting.role!, "runs/*/recovery/");
  grantCreateOnly(props.bucket, props.reporting.role!, "deployments/");
  // Management reads history as a login role that can SELECT MAR's tables
  // but cannot modify review history or create tables or schemas. This
  // deployment-time custom resource creates or converges that role through
  // the Data API, using the master secret by ARN, before the management
  // function is created or updated. CloudFormation runs it on creation and
  // whenever its properties change: the management image digest, the reader
  // secret ARN or the provisioning version. An update that changes none of
  // them does not run it, so it never re-syncs a manually changed reader
  // password. Secrets Manager generates that password; it never appears in
  // the template. Delete is a no-op; both secrets are retained.
  const historyReaderSecret = createHistoryReaderSecret(scope);
  const lifecycleTable = "MultiAgentReviewerLifecycle";
  const lifecycleCache = ssm.StringParameter.valueForStringParameter(
    scope,
    "/multi-agent-reviewer/lifecycle/cache",
  );
  const lifecycleKey = ssm.StringParameter.valueForStringParameter(
    scope,
    "/multi-agent-reviewer/lifecycle/key",
  );
  const hasLifecycleKey = new cdk.CfnCondition(scope, "HasLifecycleKey", {
    expression: cdk.Fn.conditionNot(
      cdk.Fn.conditionEquals(lifecycleKey, "none"),
    ),
  });
  const activeLifecycleKey = cdk.Fn.conditionIf(
    hasLifecycleKey.logicalId,
    lifecycleKey,
    "none",
  ).toString();
  const { lifecycleSQL, lifecycleSQLBinding } = createLifecycleSQL(scope, {
    trustedImage: props.trustedImage,
    publishSg: props.publishSg,
    aurora: props.aurora,
    historyReaderSecret,
    lifecycleTable,
    lifecycleCache,
    lifecycleKey,
    activeLifecycleKey,
    hasLifecycleKey,
    cluster: props.cluster,
    vpc: props.vpc,
    droppedCapabilities: props.droppedCapabilities,
  });
  const historyReaderProvisioner = new lambda.DockerImageFunction(
    scope,
    "HistoryReaderProvisioner",
    {
      code: lambda.DockerImageCode.fromEcr(props.repository, {
        tagOrDigest: props.imageDigests.management,
      }),
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      // Aurora Serverless v2 may resume from zero capacity first.
      timeout: cdk.Duration.minutes(10),
      environment: {
        MAR_HANDLER_MODE: "lifecycle-schema-provision",
        MAR_LIFECYCLE_TABLE: lifecycleTable,
        MAR_LIFECYCLE_CACHE: lifecycleCache,
        MAR_LIFECYCLE_KEY: activeLifecycleKey,
        MAR_AWS_ACCOUNT: scope.account,
      },
      logGroup: new logs.LogGroup(scope, "HistoryReaderProvisionerLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    },
  );
  (
    historyReaderProvisioner.node.defaultChild as lambda.CfnFunction
  ).addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.imageDigests.management),
  );
  const historyReader = new cdk.CustomResource(scope, "HistoryReader", {
    serviceToken: historyReaderProvisioner.functionArn,
    resourceType: "Custom::HistoryReader",
    serviceTimeout: cdk.Duration.minutes(15),
    properties: {
      Cluster: props.aurora.clusterArn,
      ReaderSecret: historyReaderSecret.secretArn,
      ManagementImage: props.imageDigests.management,
      // Increment when the provisioning SQL changes, so every installation
      // converges even if a release reuses the management image.
      Version: "3",
      SQLTask: cdk.Stack.of(scope).toJsonString(lifecycleSQLBinding),
    },
  });
  // The writer instance and the provisioner's IAM policy must exist first.
  historyReader.node.addDependency(
    props.aurora,
    historyReaderProvisioner,
    lifecycleSQL.definition,
  );
  new cdk.CfnOutput(scope, "LifecycleSchemaReceipt", {
    value: historyReader.getAttString("SchemaReceipt"),
  });
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ecs:ListTasks"],
      resources: ["*"],
      conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
    }),
  );
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["dynamodb:PutItem", "dynamodb:UpdateItem"],
      resources: [
        scope.formatArn({
          service: "dynamodb",
          resource: "table",
          resourceName: lifecycleTable,
        }),
      ],
      conditions: {
        "ForAllValues:StringEquals": {
          "dynamodb:LeadingKeys": ["lifecycle-provision"],
        },
      },
    }),
  );
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ecs:RunTask", "ecs:DescribeTasks"],
      conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
      resources: [
        lifecycleSQL.definition.taskDefinitionArn,
        scope.formatArn({
          service: "ecs",
          resource: "task",
          resourceName: `${props.cluster.clusterName}/*`,
        }),
      ],
    }),
  );
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["iam:PassRole"],
      resources: [
        lifecycleSQL.definition.taskRole.roleArn,
        lifecycleSQL.definition.executionRole!.roleArn,
      ],
      conditions: {
        StringEquals: { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
      },
    }),
  );
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["dynamodb:GetItem", "dynamodb:TransactWriteItems"],
      resources: [
        scope.formatArn({
          service: "dynamodb",
          resource: "table",
          resourceName: lifecycleTable,
        }),
      ],
    }),
  );
  historyReaderProvisioner.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["s3:GetObject"],
      resources: [
        `arn:${scope.partition}:s3:::${lifecycleCache}/initialization/*`,
      ],
    }),
  );
  const historyReaderKeyPolicy = new iam.Policy(
    scope,
    "HistoryReaderLifecycleKeyPolicy",
    {
      roles: [historyReaderProvisioner.role!],
      statements: [
        new iam.PolicyStatement({
          actions: ["kms:Decrypt"],
          resources: [lifecycleKey],
        }),
      ],
    },
  );
  const historyReaderKeyCfnPolicy = historyReaderKeyPolicy.node
    .defaultChild as iam.CfnPolicy;
  const nilKmsKeyArn = scope.formatArn({
    service: "kms",
    resource: "key",
    resourceName: "00000000-0000-0000-0000-000000000000",
  });
  historyReaderKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Effect",
    cdk.Fn.conditionIf(hasLifecycleKey.logicalId, "Allow", "Deny"),
  );
  historyReaderKeyCfnPolicy.addPropertyOverride(
    "PolicyDocument.Statement.0.Resource",
    cdk.Fn.conditionIf(hasLifecycleKey.logicalId, lifecycleKey, nilKmsKeyArn),
  );
  // Keep HistoryReaderLifecycleKeyPolicy unconditional (conditioning only its KMS
  // statement) so keyless installs never skip Custom::HistoryReader via DependsOn.
  (historyReader.node.defaultChild as cdk.CfnResource).addResourceDependency(
    historyReaderKeyCfnPolicy,
  );
  const management = new lambda.DockerImageFunction(scope, "Management", {
    code: lambda.DockerImageCode.fromEcr(props.repository, {
      tagOrDigest: props.imageDigests.management,
    }),
    architecture: lambda.Architecture.X86_64,
    memorySize: 128,
    timeout: cdk.Duration.seconds(30),
    ...(props.functionUrlConcurrencyCap !== undefined
      ? { reservedConcurrentExecutions: props.functionUrlConcurrencyCap }
      : {}),
    environment: {
      MAR_AUTH_TABLE: authTable.tableName,
      MAR_REVIEW_MACHINE: props.reviewMachine.stateMachineArn,
      MAR_REVIEW_BUCKET: props.bucket.bucketName,
      MAR_HISTORY_CLUSTER_ARN: props.aurora.clusterArn,
      MAR_HISTORY_SECRET_ARN: historyReaderSecret.secretArn,
      MAR_GITHUB_PRIVATE_KEY_PARAMETER: props.githubPrivateKeyParameterName,
      ...Object.fromEntries(
        Object.entries(connectionMachines).map(([provider, machine]) => [
          `MAR_${provider.toUpperCase()}_AUTH_MACHINE`,
          machine.stateMachineArn,
        ]),
      ),
      MAR_GITHUB_APP_ID: githubIdString(props.githubAppId),
      MAR_GITHUB_INSTALLATION_ID: githubIdString(props.githubInstallationId),
    },
    logGroup: new logs.LogGroup(scope, "ManagementLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
    }),
  });
  (management.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.imageDigests.management),
  );
  authTable.grant(
    management,
    "dynamodb:GetItem",
    "dynamodb:PutItem",
    "dynamodb:DeleteItem",
    "dynamodb:Query",
    "dynamodb:TransactWriteItems",
  );
  // The HTTP API issues only fixed, bounded history SELECTs, as a database
  // role that cannot write. Aurora stays private; the console needs neither
  // a VPC route nor a public database.
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["rds-data:ExecuteStatement"],
      resources: [props.aurora.clusterArn],
    }),
  );
  historyReaderSecret.grantRead(management);
  // Create or update the management function only after the reader is
  // provisioned. Only the function depends on it: the Function URL must
  // stay identical to the bootstrap stack's permanent endpoint.
  (management.node.defaultChild as lambda.CfnFunction).addResourceDependency(
    historyReader.node.defaultChild as cdk.CfnResource,
  );
  props.reviewMachine.grantStartExecution(management);
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["states:ListExecutions"],
      resources: [props.reviewMachine.stateMachineArn],
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["states:DescribeExecution"],
      resources: [
        scope.formatArn({
          service: "states",
          resource: "execution",
          resourceName: `${props.reviewMachine.stateMachineName}:*`,
          arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
        }),
      ],
    }),
  );
  grantReadOnly(props.bucket, management.role!, [
    PREPARE_RESULT,
    "runs/*/execution-input.json",
    "runs/*/recovery/*/execution-input.json",
    REVIEW_RESULT,
    NORMALIZE_RESULT,
    CONSOLIDATE_RESULT,
    "deployments/*.json",
  ]);
  grantExactListing(props.bucket, management.role!, PUBLISH_EXACT_OBJECTS);
  grantCreateOnly(
    props.bucket,
    management.role!,
    "runs/*/execution-input.json",
  );
  grantCreateOnly(props.bucket, management.role!, "deployments/");
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      resources: [
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: "multi-agent-reviewer/hosted/outputs",
        }),
      ],
    }),
  );
  // The internet-facing console never uses review-progress admission claims.
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter", "ssm:PutParameter", "ssm:DeleteParameter"],
      resources: [
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: "multi-agent-reviewer/license/*",
        }),
      ],
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      effect: iam.Effect.DENY,
      actions: [
        "dynamodb:PutItem",
        "dynamodb:UpdateItem",
        "dynamodb:DeleteItem",
        "dynamodb:TransactWriteItems",
      ],
      resources: [authTable.tableArn],
      conditions: {
        "ForAnyValue:StringEquals": {
          "dynamodb:LeadingKeys": ["review-progress"],
        },
      },
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter", "ssm:GetParameters"],
      resources: ["oauth", "outputs"].map((name) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/management/${name}`,
        }),
      ),
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      // Callback recovery reads the saved conversion result before retrying
      // GitHub's one-time manifest code, including on the initial setup page.
      resources: [
        "request",
        "result",
        "complete",
        "ready",
        "failed",
        "conversion",
      ].map((name) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/github-app/onboarding/*/${name}`,
        }),
      ),
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:PutParameter"],
      resources: ["result", "complete", "conversion"].map((name) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/github-app/onboarding/*/${name}`,
        }),
      ),
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      resources: [props.githubKey.parameterArn],
    }),
  );
  // A browser installation's final update replaces the bootstrap function
  // before the installer reports completion. Its installation page keeps
  // reporting that progress from these reads; setup writes and workflow
  // starts remain bootstrap-only.
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      resources: [
        "progress",
        "complete",
        "attempt",
        "identity",
        "selection",
        "onboarding",
        "workflow",
        "execution",
      ].map((name) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/setup/${name}`,
        }),
      ),
    }),
  );
  const installers = ["MultiAgentReviewerInstaller"];
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["states:ListExecutions"],
      resources: installers.map((name) =>
        scope.formatArn({
          service: "states",
          resource: "stateMachine",
          resourceName: name,
          arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
        }),
      ),
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["states:DescribeExecution"],
      resources: installers.map((name) =>
        scope.formatArn({
          service: "states",
          resource: "execution",
          resourceName: `${name}:*`,
          arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
        }),
      ),
    }),
  );
  for (const connectionMachine of Object.values(connectionMachines)) {
    connectionMachine.grantStartExecution(management);
    management.addToRolePolicy(
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: [
          scope.formatArn({
            service: "states",
            resource: "execution",
            resourceName: `${connectionMachine.stateMachineName}:*`,
            arnFormat: cdk.ArnFormat.COLON_RESOURCE_NAME,
          }),
        ],
      }),
    );
  }
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter", "ssm:DeleteParameter"],
      resources: ["codex", "claude", "antigravity", "grok", "muse"].flatMap(
        (provider) =>
          ["checkpoint", "response", "result"].map((name) =>
            scope.formatArn({
              service: "ssm",
              resource: "parameter",
              resourceName: `multi-agent-reviewer/auth-handoff/ui-${provider}/*/${name}`,
            }),
          ),
      ),
    }),
  );
  management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:PutParameter"],
      resources: ["claude", "antigravity"].map((provider) =>
        scope.formatArn({
          service: "ssm",
          resource: "parameter",
          resourceName: `multi-agent-reviewer/auth-handoff/ui-${provider}/*/response`,
        }),
      ),
    }),
  );
  // Metadata discovery shares management admission, so release maintenance
  // requires operators to pause Management as well as Webhook, covering HTTP
  // and scheduled refresh starts. No inference is performed.
  const catalogResult = new lambda.DockerImageFunction(
    scope,
    "ModelCatalogResult",
    {
      code: lambda.DockerImageCode.fromEcr(props.repository, {
        tagOrDigest: props.imageDigests.management,
      }),
      architecture: lambda.Architecture.X86_64,
      memorySize: 128,
      timeout: cdk.Duration.seconds(20),
      environment: {
        MAR_HANDLER_MODE: "model-catalog-result",
        MAR_AUTH_TABLE: authTable.tableName,
      },
      logGroup: new logs.LogGroup(scope, "ModelCatalogResultLogs", {
        retention: logs.RetentionDays.ONE_MONTH,
      }),
    },
  );
  (catalogResult.node.defaultChild as lambda.CfnFunction).addPropertyOverride(
    "Code.ImageUri",
    props.repository.repositoryUriForDigest(props.imageDigests.management),
  );
  const catalogRole = new iam.Role(scope, "ModelCatalogRole", {
    assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
  });
  catalogResult.grantInvoke(catalogRole);
  const catalogStates: Record<string, unknown> = {
    ChooseProvider: {
      Type: "Choice",
      Choices: [],
      Default: "InvalidProvider",
    },
    InvalidProvider: { Type: "Fail", Error: "InvalidCatalogProvider" },
    RecordFailure: {
      Type: "Task",
      Resource: "arn:aws:states:::lambda:invoke",
      Arguments: {
        FunctionName: catalogResult.functionArn,
        Payload: "{% $states.input %}",
      },
      Retry: [
        {
          ErrorEquals: [
            "Lambda.ServiceException",
            "Lambda.AWSLambdaException",
            "Lambda.SdkClientException",
            "Lambda.TooManyRequestsException",
            "States.TaskFailed",
          ],
          IntervalSeconds: 2,
          MaxAttempts: 3,
          BackoffRate: 2,
        },
      ],
      End: true,
    },
  };
  const catalogTasks: StageTask[] = [];
  for (const provider of [
    "codex",
    "claude",
    "antigravity",
    "grok",
    "muse",
  ] as const) {
    const task = providerStage(
      scope,
      `${capitalize(provider)}CatalogTask`,
      {
        cpu: 512,
        memory: 2048,
        image: props.providerImages[provider],
        command: ["cloud-stage", "catalog"],
        stageAgent: provider,
        securityGroup: props.modelSg,
        authFs: provider === "claude" ? undefined : props.authFs,
        accessPoint:
          provider === "claude" ? undefined : props.accessPoints[provider],
        claudeToken: provider === "claude" ? props.claudeToken : undefined,
      },
      props.droppedCapabilities,
    );
    catalogTasks.push(task);
    task.definition.defaultContainer!.addEnvironment(
      "MAR_AUTH_TABLE",
      authTable.tableName,
    );
    task.definition.defaultContainer!.addEnvironment(
      "MAR_CATALOG_IMAGE_DIGEST",
      props.imageDigests[provider],
    );
    task.definition.grantRun(catalogRole);
    const grantCatalog = (
      role: iam.IGrantable,
      actions: string[],
      keys: string[],
    ) =>
      role.grantPrincipal.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions,
          resources: [authTable.tableArn],
          conditions: {
            "ForAllValues:StringEquals": { "dynamodb:LeadingKeys": keys },
          },
        }),
      );
    for (const principal of [task.definition.taskRole, catalogResult]) {
      grantCatalog(
        principal,
        ["dynamodb:GetItem"],
        [`model-catalog:${provider}`, `connection:${provider}`],
      );
      grantCatalog(
        principal,
        ["dynamodb:PutItem"],
        [`model-catalog:${provider}`],
      );
      grantCatalog(
        principal,
        ["dynamodb:ConditionCheckItem"],
        [`connection:${provider}`],
      );
    }
    const state = `Discover${capitalize(provider)}`;
    (catalogStates.ChooseProvider as { Choices: unknown[] }).Choices.push({
      Condition: `{% $states.input.provider = '${provider}' %}`,
      Next: state,
    });
    catalogStates[state] = {
      Type: "Task",
      Resource: "arn:aws:states:::ecs:runTask.sync",
      TimeoutSeconds: 600,
      Arguments: {
        Cluster: props.cluster.clusterArn,
        TaskDefinition: task.definition.taskDefinitionArn,
        Group: "{% $states.context.Execution.Id %}",
        LaunchType: "FARGATE",
        PlatformVersion: "LATEST",
        NetworkConfiguration: {
          AwsvpcConfiguration: {
            Subnets: props.vpc.publicSubnets.map((subnet) => subnet.subnetId),
            SecurityGroups: [props.modelSg.securityGroupId],
            AssignPublicIp: "ENABLED",
          },
        },
        Overrides: {
          ContainerOverrides: [
            {
              Name: "host",
              Environment: [
                {
                  Name: "MAR_CLOUD_REQUEST",
                  Value: "{% $string($states.input) %}",
                },
                {
                  Name: "MAR_EXECUTION_DEADLINE",
                  Value: "{% $fromMillis($states.input.expires * 1000) %}",
                },
                {
                  Name: "MAR_LIFECYCLE_PARENT",
                  Value: "{% $states.context.Execution.Id %}",
                },
              ],
            },
          ],
        },
      },
      Catch: [
        {
          ErrorEquals: ["States.ALL"],
          Output: "{% $states.input %}",
          Next: "RecordFailure",
        },
      ],
      End: true,
    };
  }
  catalogRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
      resources: [
        scope.formatArn({
          service: "events",
          resource: "rule",
          resourceName: "StepFunctionsGetEventsForECSTaskRule",
        }),
      ],
    }),
  );
  catalogRole.addToPrincipalPolicy(
    new iam.PolicyStatement({
      actions: ["ecs:DescribeTasks", "ecs:StopTask"],
      resources: ["*"],
      conditions: { ArnEquals: { "ecs:cluster": props.cluster.clusterArn } },
    }),
  );
  const catalogMachine = new sfn.StateMachine(scope, "ModelCatalogMachine", {
    role: catalogRole,
    stateMachineType: sfn.StateMachineType.STANDARD,
    definitionBody: sfn.DefinitionBody.fromString(
      cdk.Stack.of(scope).toJsonString({
        QueryLanguage: "JSONata",
        StartAt: "ChooseProvider",
        States: catalogStates,
      }),
    ),
    timeout: cdk.Duration.minutes(12),
  });

  return {
    connectionMachines,
    authTable,
    authorizer,
    historyReaderSecret,
    lifecycleTable,
    lifecycleCache,
    lifecycleKey,
    hasLifecycleKey,
    lifecycleSQL,
    lifecycleSQLBinding,
    historyReaderProvisioner,
    historyReader,
    management,
    catalogTasks,
    catalogMachine,
  };
}

export function wireManagementOutputs(
  scope: cdk.Stack,
  props: {
    vpc: ec2.Vpc;
    bucket: s3.IBucket;
    aurora: rds.DatabaseCluster;
    repository: ecr.IRepository;
    cluster: ecs.Cluster;
    taskImages: Map<ecs.TaskDefinition, ImageTarget>;
    prepareTask: StageTask;
    reviewTasks: Record<string, StageTask>;
    normalizationTasks: Record<string, StageTask>;
    consolidationTasks: Record<string, StageTask>;
    normalizationTask: StageTask;
    consolidationTask: StageTask;
    canaryTasks?: {
      review: StageTask;
      normalization: StageTask;
      consolidation: StageTask;
    };
    publishTask: StageTask;
    authTasks: Record<string, StageTask>;
    webhook: lambda.DockerImageFunction;
    webhookUrl: lambda.FunctionUrl;
    admission: lambda.DockerImageFunction;
    reporting: lambda.DockerImageFunction;
    reconciliation: lambda.DockerImageFunction;
    prepareLambda: lambda.DockerImageFunction;
    recorder: lambda.DockerImageFunction;
    reviewMachine: sfn.StateMachine;
    canaryMachine?: sfn.StateMachine;
    canaryRepository?: string;
    connectionMachines: Record<string, sfn.StateMachine>;
    authTable: dynamodb.Table;
    historyReaderSecret: secretsmanager.Secret;
    lifecycleTable: string;
    lifecycleSQLBinding: {
      Cluster: string;
      Definition: string;
      Subnets: string[];
      SecurityGroups: string[];
    };
    management: lambda.DockerImageFunction;
    catalogMachine: sfn.StateMachine;
    artifactBucketName: string;
    imageDigests: Record<ImageTarget, string>;
    githubAppId: number;
    githubInstallationId: number;
  },
): void {
  props.catalogMachine.grantStartExecution(props.management);
  props.management.addEnvironment(
    "MAR_CATALOG_MACHINE",
    props.catalogMachine.stateMachineArn,
  );
  props.management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["dynamodb:ConditionCheckItem"],
      resources: [props.authTable.tableArn],
      conditions: {
        "ForAllValues:StringLike": {
          "dynamodb:LeadingKeys": ["connection:*"],
        },
      },
    }),
  );
  const refreshInput = events.RuleTargetInput.fromObject({
    operation: "catalog_refresh",
  });
  new events.Rule(scope, "ModelCatalogConnected", {
    eventPattern: {
      source: ["aws.states"],
      detailType: ["Step Functions Execution Status Change"],
      detail: {
        status: ["SUCCEEDED"],
        stateMachineArn: Object.values(props.connectionMachines).map(
          (machine) => machine.stateMachineArn,
        ),
      },
    },
    targets: [
      new targets.LambdaFunction(props.management, { event: refreshInput }),
    ],
  });
  new events.Rule(scope, "ModelCatalogDeployed", {
    eventPattern: {
      source: ["aws.cloudformation"],
      detailType: ["CloudFormation Stack Status Change"],
      detail: {
        "stack-id": [scope.stackId],
        "status-details": { status: ["CREATE_COMPLETE", "UPDATE_COMPLETE"] },
      },
    },
    targets: [
      new targets.LambdaFunction(props.management, { event: refreshInput }),
    ],
  });
  const scheduleRole = new iam.Role(scope, "ModelCatalogScheduleRole", {
    assumedBy: new iam.ServicePrincipal("scheduler.amazonaws.com"),
  });
  props.management.grantInvoke(scheduleRole);
  new scheduler.CfnSchedule(scope, "ModelCatalogDaily", {
    scheduleExpression: "rate(1 day)",
    flexibleTimeWindow: { mode: "FLEXIBLE", maximumWindowInMinutes: 15 },
    target: {
      arn: props.management.functionArn,
      roleArn: scheduleRole.roleArn,
      input: JSON.stringify({ operation: "catalog_refresh" }),
      retryPolicy: {
        maximumEventAgeInSeconds: 3600,
        maximumRetryAttempts: 3,
      },
    },
  });
  new scheduler.CfnSchedule(scope, "LifecycleMetadataDaily", {
    scheduleExpression: "rate(1 day)",
    flexibleTimeWindow: { mode: "FLEXIBLE", maximumWindowInMinutes: 15 },
    target: {
      arn: props.management.functionArn,
      roleArn: scheduleRole.roleArn,
      input: JSON.stringify({ operation: "lifecycle_metadata" }),
      retryPolicy: {
        maximumEventAgeInSeconds: 3600,
        maximumRetryAttempts: 3,
      },
    },
  });
  const managementURL = props.management.addFunctionUrl({
    authType: lambda.FunctionUrlAuthType.NONE,
  });
  // No URL -> function environment reference: it would create a dependency cycle.
  // Runtime and CLI read this trusted URL directly from deployment outputs.
  new ssm.StringParameter(scope, "ManagementOutputs", {
    parameterName: "/multi-agent-reviewer/management/outputs",
    stringValue: JSON.stringify({
      url: managementURL.url,
      webhook_url: props.webhookUrl.url,
    }),
  });
  new cdk.CfnOutput(scope, "ManagementUrl", { value: managementURL.url });
  new cdk.CfnOutput(scope, "ManagementAuthTable", {
    value: props.authTable.tableName,
  });
  props.reporting.addEnvironment("MAR_MANAGEMENT_URL", managementURL.url);

  // Retain only explicit non-secret runtime properties from their canonical
  // constructs. Webhook and CLI freeze this snapshot before scheduling;
  // it does not claim that mutable workflow routing or LATEST is pinned.
  const deployment = {
    schema_version: 1,
    image_repository: props.repository.repositoryUri,
    images: props.imageDigests,
    tasks: Object.fromEntries(
      Object.entries({
        prepare: props.prepareTask,
        extract: props.normalizationTask,
        normalize: props.consolidationTask,
        ...Object.fromEntries(
          Object.entries(props.normalizationTasks)
            .filter(([agent]) => agent !== "codex")
            .map(([agent, task]) => [`extract-${agent}`, task]),
        ),
        ...Object.fromEntries(
          Object.entries(props.consolidationTasks)
            .filter(([agent]) => agent !== "codex")
            .map(([agent, task]) => [`normalize-${agent}`, task]),
        ),
        finalize: props.publishTask,
        ...props.reviewTasks,
      }).map(([name, task]) => [
        name,
        {
          definition: task.definition.taskDefinitionArn,
          image: props.taskImages.get(task.definition),
          cpu: task.definition.cpu,
          memory_mib: task.definition.memoryMiB,
          timeout_seconds: task.timeoutSeconds,
        },
      ]),
    ),
    functions: Object.fromEntries(
      Object.entries({
        webhook: props.webhook,
        admission: props.admission,
        reporting: props.reporting,
        reconciliation: props.reconciliation,
        prepare: props.prepareLambda,
        // Listed so a reader of stored reviews can tell that the deployment
        // a review started under included the recorder.
        recorder: props.recorder,
      }).map(([name, fn]) => {
        const resource = fn.node.defaultChild as lambda.CfnFunction;
        return [
          name,
          {
            memory_mib: resource.memorySize,
            timeout_seconds: resource.timeout,
          },
        ];
      }),
    ),
    workflow: WORKFLOW_RUNTIME,
  };
  const deploymentParameter = new ssm.StringParameter(
    scope,
    "DeploymentSnapshot",
    {
      parameterName: DEPLOYMENT_PARAMETER,
      tier: ssm.ParameterTier.ADVANCED,
      stringValue: JSON.stringify(deployment),
    },
  );
  deploymentParameter.grantRead(props.reporting);
  props.management.addToRolePolicy(
    new iam.PolicyStatement({
      actions: ["ssm:GetParameter"],
      resources: [deploymentParameter.parameterArn],
    }),
  );
  grantReadOnly(props.bucket, props.admission.role!, ["deployments/*.json"]);
  for (const task of [
    props.prepareTask,
    ...Object.values(props.consolidationTasks),
    props.publishTask,
  ]) {
    grantReadOnly(props.bucket, task.definition.taskRole, [
      "deployments/*.json",
    ]);
  }

  if (props.canaryTasks) {
    for (const task of [
      props.canaryTasks.review,
      props.canaryTasks.normalization,
      props.canaryTasks.consolidation,
    ]) {
      task.definition.taskRole.addToPrincipalPolicy(
        new iam.PolicyStatement({
          actions: ["ecs:DescribeTasks"],
          conditions: {
            ArnEquals: { "ecs:cluster": props.cluster.clusterArn },
          },
          resources: [
            scope.formatArn({
              service: "ecs",
              resource: "task",
              resourceName: `${props.cluster.clusterName}/*`,
            }),
          ],
        }),
      );
    }
  }
  const outputs = {
    historyCluster: props.aurora.clusterArn,
    historyReaderSecret: props.historyReaderSecret.secretArn,
    lifecycleSQL: props.lifecycleSQLBinding,
    lifecycleReplayFunction: props.management.functionArn,
    lifecycleTable: props.lifecycleTable,
    deploymentParameter: deploymentParameter.parameterName,
    settingsTable: props.authTable.tableName,
    githubAppId: githubIdString(props.githubAppId),
    githubInstallationId: githubIdString(props.githubInstallationId),
    stateMachineArn: props.reviewMachine.stateMachineArn,
    lifecycleStatusFunction: props.reporting.functionArn,
    ...(props.canaryMachine
      ? {
          resumeCanaryStateMachineArn: props.canaryMachine.stateMachineArn,
          resumeCanaryRepository: props.canaryRepository,
        }
      : {}),
    clusterName: props.cluster.clusterName,
    bucket: props.artifactBucketName,
    claudeSetupTokenParameter: "/multi-agent-reviewer/claude/setup-token",
    authHandoffPrefix: "/multi-agent-reviewer/auth-handoff",
    auth: Object.fromEntries(
      Object.entries(props.authTasks).map(([provider, task]) => [
        provider,
        {
          taskDefinition: task.definition.taskDefinitionArn,
          subnets: props.vpc.publicSubnets.map((subnet) => subnet.subnetId),
          securityGroups: [task.securityGroup.securityGroupId],
        },
      ]),
    ),
  };
  new ssm.StringParameter(scope, "HostedOutputs", {
    parameterName: "/multi-agent-reviewer/hosted/outputs",
    stringValue: JSON.stringify(outputs),
  });

  new cdk.CfnOutput(scope, "StateMachineArn", {
    value: props.reviewMachine.stateMachineArn,
  });
  new cdk.CfnOutput(scope, "ClusterName", { value: props.cluster.clusterName });
}
