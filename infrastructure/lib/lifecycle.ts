import * as cdk from "aws-cdk-lib";
import * as iam from "aws-cdk-lib/aws-iam";
import * as lambda from "aws-cdk-lib/aws-lambda";
import * as dynamodb from "aws-cdk-lib/aws-dynamodb";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as kms from "aws-cdk-lib/aws-kms";
import * as backup from "aws-cdk-lib/aws-backup";
import * as logs from "aws-cdk-lib/aws-logs";
import * as sfn from "aws-cdk-lib/aws-stepfunctions";
import * as codebuild from "aws-cdk-lib/aws-codebuild";
import * as events from "aws-cdk-lib/aws-events";
import * as targets from "aws-cdk-lib/aws-events-targets";
import * as ssm from "aws-cdk-lib/aws-ssm";

// Independent of setup/application deletion and application image updates. There
// is deliberately no lifecycle/TTL expiry on backups, objects or control records.
export class LifecycleStack extends cdk.Stack {
  constructor(app: cdk.App, application: cdk.Stack) {
    super(app, "MultiAgentReviewerLifecycle", {
      synthesizer: new cdk.BootstraplessSynthesizer(),
    });
    const repository = new cdk.CfnParameter(this, "ImageRepositoryName", {
      type: "String",
      minLength: 1,
    });
    const digest = new cdk.CfnParameter(this, "ControllerDigest", {
      type: "String",
      allowedPattern: "sha256:[a-f0-9]{64}",
    });
    const catalogURL = new cdk.CfnParameter(this, "CatalogURL", {
      type: "String",
      minLength: 1,
      default: "https://multiagentreviewer.com/api/releases",
    });
    const key = new kms.Key(this, "RecoveryKey", {
      enableKeyRotation: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const table = new dynamodb.Table(this, "Control", {
      tableName: "MultiAgentReviewerLifecycle",
      partitionKey: { name: "pk", type: dynamodb.AttributeType.STRING },
      sortKey: { name: "sk", type: dynamodb.AttributeType.STRING },
      billingMode: dynamodb.BillingMode.PAY_PER_REQUEST,
      encryption: dynamodb.TableEncryption.CUSTOMER_MANAGED,
      encryptionKey: key,
      pointInTimeRecoverySpecification: { pointInTimeRecoveryEnabled: true },
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const cache = new s3.Bucket(this, "RecoveryCache", {
      encryption: s3.BucketEncryption.KMS,
      encryptionKey: key,
      versioned: true,
      blockPublicAccess: s3.BlockPublicAccess.BLOCK_ALL,
      enforceSSL: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
      objectOwnership: s3.ObjectOwnership.BUCKET_OWNER_ENFORCED,
    });
    const vault = new backup.BackupVault(this, "PreUpdateVault", {
      // Retained vaults must not collide when the same stack name is reinstalled.
      // The full stack UUID plus this prefix fits Backup's 50-character limit.
      backupVaultName: cdk.Fn.join("", [
        "mar-preupdate-",
        cdk.Fn.select(2, cdk.Fn.split("/", this.stackId)),
      ]),
      encryptionKey: key,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const arn = (service: string, resource: string) =>
      `arn:${this.partition}:${service}:${service === "iam" ? "" : this.region}:${this.account}:${resource}`;
    // Match CloudFormation's existing generated names; explicit names would
    // replace installed machines. No cross-stack Ref/export dependency is added.
    const appMachines = application.node
      .findAll()
      .filter(
        (node): node is sfn.CfnStateMachine =>
          node instanceof sfn.CfnStateMachine,
      );
    const machineNames = appMachines.map(
      (node) =>
        application.resolve(node.stateMachineName) ||
        `${application.resolve(node.logicalId)}-*`,
    );
    const machineArns = machineNames.map((name) =>
      arn("states", `stateMachine:${name}`),
    );
    const executionArns = machineNames.map((name) =>
      arn("states", `execution:${name}:*`),
    );
    const stackArns = ["MarAssets", "MultiAgentReviewer"].map((name) =>
      arn("cloudformation", `stack/${name}/*`),
    );
    const applicationStackArn = arn(
      "cloudformation",
      `stack/${application.stackName}/*`,
    );
    const appTables = arn(
      "dynamodb",
      "table/MultiAgentReviewer-ManagementAuth*",
    );
    const parameter = (path: string) =>
      arn("ssm", `parameter/multi-agent-reviewer/${path}`);
    const image = `${this.account}.dkr.ecr.${this.region}.amazonaws.com/${repository.valueAsString}@${digest.valueAsString}`;
    const env = {
      MAR_LIFECYCLE_TABLE: table.tableName,
      MAR_LIFECYCLE_CACHE: cache.bucketName,
      MAR_LIFECYCLE_KEY: key.keyArn,
      MAR_LIFECYCLE_VAULT: vault.backupVaultName,
      MAR_AWS_ACCOUNT: this.account,
      MAR_CATALOG_URL: catalogURL.valueAsString,
    };
    const fn = (id: string, mode: string, seconds: number) => {
      const role = new iam.Role(this, `${id}Role`, {
        assumedBy: new iam.ServicePrincipal("lambda.amazonaws.com"),
        managedPolicies: [
          iam.ManagedPolicy.fromAwsManagedPolicyName(
            "service-role/AWSLambdaBasicExecutionRole",
          ),
        ],
      });
      const log = new logs.LogGroup(this, `${id}Logs`, {
        retention: logs.RetentionDays.THREE_MONTHS,
        removalPolicy: cdk.RemovalPolicy.RETAIN,
      });
      const f = new lambda.CfnFunction(this, id, {
        packageType: "Image",
        code: { imageUri: image },
        role: role.roleArn,
        architectures: ["x86_64"],
        memorySize: 512,
        timeout: seconds,
        environment: { variables: { ...env, MAR_HANDLER_MODE: mode } },
        loggingConfig: { logGroup: log.logGroupName },
      });
      table.grantReadWriteData(role);
      key.grantEncryptDecrypt(role);
      f.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      const version = new lambda.CfnVersion(this, `${id}InitialVersion`, {
        functionName: f.ref,
        description: "Initial verified lifecycle controller",
      });
      version.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      const active = new lambda.CfnAlias(this, `${id}Active`, {
        functionName: f.ref,
        functionVersion: version.attrVersion,
        name: "active",
      });
      const recovery = new lambda.CfnAlias(this, `${id}Recovery`, {
        functionName: f.ref,
        functionVersion: version.attrVersion,
        name: "recovery",
      });
      active.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      recovery.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      return { f, role, active, recovery, arn: `${f.attrArn}:active` };
    };
    const http = fn("ControlHTTP", "lifecycle-http", 30),
      worker = fn("PhaseWorker", "lifecycle-worker", 840),
      failure = fn("Failure", "lifecycle-failure", 840),
      expiry = fn("Expiry", "lifecycle-expiry", 300),
      replay = fn("Replay", "lifecycle-replay", 300),
      config = fn("ConfigurationCopy", "lifecycle-configuration", 840);
    http.f.addPropertyOverride(
      "Environment.Variables.MAR_LIFECYCLE_EXECUTION_ROUTING",
      "v1",
    );
    const machineRole = new iam.Role(this, "WorkflowRole", {
      assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
    });
    for (const f of [worker, failure])
      machineRole.addToPolicy(
        new iam.PolicyStatement({
          actions: ["lambda:InvokeFunction"],
          resources: [`${f.f.attrArn}:*`],
        }),
      );
    const definition = {
      StartAt: "Route",
      TimeoutSeconds: 86400,
      States: {
        Route: {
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
        },
        InvalidRouting: { Type: "Fail", Error: "InvalidExecutionRouting" },
        Tick: {
          Type: "Task",
          Resource: "arn:aws:states:::lambda:invoke",
          Parameters: {
            FunctionName: worker.arn,
            Payload: {
              "operation.$": "$.operation",
              "execution.$": "$$.Execution.Id",
            },
          },
          ResultSelector: {
            "operation.$": "$.Payload.operation",
            "done.$": "$.Payload.done",
            "failed.$": "$.Payload.failed",
          },
          ResultPath: "$",
          Next: "Outcome",
          Catch: [
            {
              ErrorEquals: ["States.ALL"],
              ResultPath: "$.failure",
              Next: "RecordFailure",
            },
          ],
        },
        PinnedTick: {
          Type: "Task",
          Resource: "arn:aws:states:::lambda:invoke",
          Parameters: {
            "FunctionName.$": "$$.Execution.Input.worker",
            Payload: {
              "operation.$": "$.operation",
              "execution.$": "$$.Execution.Id",
            },
          },
          ResultSelector: {
            "operation.$": "$.Payload.operation",
            "done.$": "$.Payload.done",
            "failed.$": "$.Payload.failed",
          },
          ResultPath: "$",
          Next: "Outcome",
          Catch: [
            {
              ErrorEquals: ["States.ALL"],
              ResultPath: "$.failure",
              Next: "PinnedRecordFailure",
            },
          ],
        },
        Outcome: {
          Type: "Choice",
          Choices: [
            { Variable: "$.done", BooleanEquals: true, Next: "Finished" },
            { Variable: "$.failed", BooleanEquals: true, Next: "Finished" },
          ],
          Default: "Wait",
        },
        Wait: { Type: "Wait", Seconds: 60, Next: "Route" },
        RecordFailure: {
          Type: "Task",
          Resource: "arn:aws:states:::lambda:invoke",
          Parameters: {
            FunctionName: failure.arn,
            Payload: {
              "operation.$": "$.operation",
              "execution.$": "$$.Execution.Id",
            },
          },
          Next: "Finished",
        },
        PinnedRecordFailure: {
          Type: "Task",
          Resource: "arn:aws:states:::lambda:invoke",
          Parameters: {
            "FunctionName.$": "$$.Execution.Input.failure",
            Payload: {
              "operation.$": "$.operation",
              "execution.$": "$$.Execution.Id",
            },
          },
          Next: "Finished",
        },
        Finished: { Type: "Succeed" },
      },
    };
    const machine = new sfn.CfnStateMachine(this, "Workflow", {
      stateMachineName: "MultiAgentReviewerLifecycle",
      stateMachineType: "STANDARD",
      roleArn: machineRole.roleArn,
      definition,
    });
    const controllerResources = [
      http,
      worker,
      failure,
      expiry,
      replay,
      config,
    ].flatMap((f) => [f.f.attrArn, `${f.f.attrArn}:*`]);
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "lambda:GetFunction",
          "lambda:GetFunctionConfiguration",
          "lambda:UpdateFunctionCode",
          "lambda:PublishVersion",
          "lambda:ListVersionsByFunction",
          "lambda:GetAlias",
          "lambda:UpdateAlias",
          "lambda:InvokeFunction",
        ],
        resources: controllerResources,
      }),
    );
    const executions = arn("states", "execution:MultiAgentReviewerLifecycle:*");
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:GetAlias", "lambda:GetFunction"],
        resources: controllerResources,
      }),
    );
    for (const f of [http, worker, replay, expiry, failure]) {
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["states:StartExecution"],
          resources: [machine.attrArn],
        }),
      );
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution", "states:GetExecutionHistory"],
          resources: [executions, ...executionArns],
        }),
      );
      f.f.addPropertyOverride(
        "Environment.Variables.MAR_LIFECYCLE_MACHINE",
        arn("states", "stateMachine:MultiAgentReviewerLifecycle"),
      );
    }
    for (const [id, source, detailType, detail] of [
      [
        "NativeTaskReceipts",
        "aws.ecs",
        "ECS Task State Change",
        {
          lastStatus: ["STOPPED"],
          clusterArn: [{ prefix: arn("ecs", "cluster/MultiAgentReviewer-") }],
        },
      ],
      [
        "NativeExecutionReceipts",
        "aws.states",
        "Step Functions Execution Status Change",
        {
          status: ["SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"],
          stateMachineArn: [
            ...machineNames.map((name) => ({
              prefix: arn("states", `stateMachine:${name.replace(/\*$/, "")}`),
            })),
            machine.attrArn,
            arn("states", "stateMachine:MultiAgentReviewerInstaller"),
          ],
        },
      ],
    ] as const) {
      new events.Rule(this, id, {
        eventPattern: { source: [source], detailType: [detailType], detail },
      }).addTarget(
        new targets.LambdaFunction(
          lambda.Function.fromFunctionAttributes(this, id + "Target", {
            functionArn: failure.arn,
            sameEnvironment: true,
          }),
        ),
      );
      for (const child of this.node.findAll())
        if (
          child instanceof lambda.CfnPermission &&
          child.node.path.includes(id + "Target")
        )
          child.addResourceDependency(failure.active);
    }
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["states:StartExecution"],
        resources: [
          ...appMachines
            .filter((node) => node.node.path.includes("/FixtureMachine/"))
            .map((node) =>
              arn(
                "states",
                `stateMachine:${application.resolve(node.stateMachineName) || `${application.resolve(node.logicalId)}-*`}`,
              ),
            ),
        ],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject", "s3:GetObjectVersion"],
        resources: ["arn:aws:s3:::marassets-*/runs/*"],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: ["arn:aws:s3:::marassets-*/ecs-stopped/*.json"],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:ListBucket"],
        resources: ["arn:aws:s3:::marassets-*"],
        conditions: { StringLike: { "s3:prefix": "ecs-stopped/*.json" } },
      }),
    );
    const endpoint = (
      name: string,
      qualifier: string,
      alias: lambda.CfnAlias,
    ) => {
      const url = new lambda.CfnUrl(this, name, {
        targetFunctionArn: http.f.attrArn,
        qualifier,
        authType: "NONE",
      });
      url.addResourceDependency(alias);
      const urlPermission = new lambda.CfnPermission(
        this,
        `${name}URLPermission`,
        {
          action: "lambda:InvokeFunctionUrl",
          principal: "*",
          functionName: `${http.f.attrArn}:${qualifier}`,
          functionUrlAuthType: "NONE",
        },
      );
      const invokePermission = new lambda.CfnPermission(
        this,
        `${name}InvokePermission`,
        {
          action: "lambda:InvokeFunction",
          principal: "*",
          functionName: `${http.f.attrArn}:${qualifier}`,
          invokedViaFunctionUrl: true,
        },
      );
      urlPermission.addResourceDependency(alias);
      invokePermission.addResourceDependency(alias);
      return url;
    };
    const url = endpoint("ControlURL", "active", http.active);
    const recoveryURL = endpoint("RecoveryURL", "recovery", http.recovery);
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [
          parameter("lifecycle/oauth"),
          parameter("management/oauth"),
          parameter("lifecycle/outputs"),
        ],
      }),
    );
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:GetItem"],
        resources: [appTables],
        conditions: {
          "ForAllValues:StringLike": { "dynamodb:LeadingKeys": ["grants:*"] },
        },
      }),
    );
    cache.grantReadWrite(http.role, "releases/*");
    // Held-source proof reads these canonical objects and their inline metadata
    // with GetObject; it needs no operation writes, listing or version reads.
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [
          "operations/*/plan-*-inspected.json",
          "operations/*/resume-plan-*-inspected.json",
          "operations/*/source.json",
        ].map((key) => cache.arnForObjects(key)),
      }),
    );
    for (const f of [http, worker])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: [
            "cloudformation:DescribeStacks",
            "cloudformation:ListStackResources",
            "cloudformation:GetTemplate",
          ],
          resources: stackArns,
        }),
      );
    const backupRole = new iam.Role(this, "BackupServiceRole", {
      assumedBy: new iam.ServicePrincipal("backup.amazonaws.com"),
      managedPolicies: [
        iam.ManagedPolicy.fromAwsManagedPolicyName(
          "service-role/AWSBackupServiceRolePolicyForBackup",
        ),
        iam.ManagedPolicy.fromAwsManagedPolicyName(
          "AWSBackupServiceRolePolicyForS3Backup",
        ),
      ],
    });
    // AWS Backup's service policies require discovery/Create wildcards; service
    // role cannot be assumed by the public controller and is passed only to Backup.
    key.grantEncryptDecrypt(backupRole);
    backupRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["kms:CreateGrant", "kms:DescribeKey"],
        resources: [key.keyArn],
        conditions: { Bool: { "kms:GrantIsForAWSResource": "true" } },
      }),
    );
    worker.f.addPropertyOverride(
      "Environment.Variables.MAR_BACKUP_ROLE",
      backupRole.roleArn,
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [backupRole.roleArn],
        conditions: {
          StringEquals: { "iam:PassedToService": "backup.amazonaws.com" },
        },
      }),
    );
    for (const f of [worker, expiry]) {
      cache.grantReadWrite(f.role, "operations/*");
      cache.grantRead(f.role, "releases/*");
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: [
            "backup:StartBackupJob",
            "backup:DescribeBackupJob",
            "backup:DescribeRecoveryPoint",
            "backup:ListTags",
            "backup:DeleteRecoveryPoint",
          ],
          resources: [
            vault.backupVaultArn,
            arn("backup", "recovery-point:*"),
            arn("elasticfilesystem", "file-system/*"),
            "arn:aws:s3:::marassets-*",
          ],
          conditions: { StringEquals: { "aws:RequestedRegion": this.region } },
        }),
      );
      // DescribeBackupJob has no resource-level authorization.
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["backup:DescribeBackupJob"],
          resources: ["*"],
        }),
      );
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: [
            "rds:CreateDBClusterSnapshot",
            "rds:DescribeDBClusterSnapshots",
            "rds:ListTagsForResource",
            "rds:AddTagsToResource",
            "rds:DeleteDBClusterSnapshot",
          ],
          resources: [
            arn("rds", "cluster:multiagentreviewer-*"),
            arn("rds", "cluster-snapshot:mar-*"),
          ],
        }),
      );
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: [
            "dynamodb:CreateBackup",
            "dynamodb:ListBackups",
            "dynamodb:DescribeBackup",
            "dynamodb:DeleteBackup",
          ],
          resources: [appTables, `${appTables}/backup/*`],
        }),
      );
    }
    expiry.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:ListBucketVersions"],
        resources: [cache.bucketArn],
        conditions: { StringLike: { "s3:prefix": "operations/*/backups/*/" } },
      }),
    );
    expiry.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:DeleteObjectVersion"],
        resources: [cache.arnForObjects("operations/*/backups/*/*")],
      }),
    );
    const buildRole = new iam.Role(this, "ApplyBuildRole", {
      assumedBy: new iam.ServicePrincipal("codebuild.amazonaws.com"),
    });
    cache.grantRead(buildRole, "releases/*");
    cache.grantRead(buildRole, "operations/*");
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject"],
        resources: [
          cache.arnForObjects("operations/*/build/*"),
          cache.arnForObjects("operations/*/backups/*/inventory/*"),
          cache.arnForObjects("operations/*/backups/*/durable-dynamodb.json"),
        ],
        // Cache.Write already uses IfNoneMatch: "*"; enforce immutability here too.
        conditions: { Null: { "s3:if-none-match": "false" } },
      }),
    );
    key.grantEncryptDecrypt(buildRole);
    table.grantReadData(buildRole);
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "cloudformation:DescribeStacks",
          "cloudformation:ListStackResources",
        ],
        resources: stackArns,
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:PutItem", "dynamodb:UpdateItem"],
        resources: [table.tableArn],
        conditions: {
          "ForAllValues:StringEquals": {
            "dynamodb:LeadingKeys": ["lifecycle-inventory"],
          },
        },
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ecr:GetAuthorizationToken",
          "ecr-public:GetAuthorizationToken",
          "sts:GetServiceBearerToken",
        ],
        resources: ["*"],
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ecr:BatchGetImage",
          "ecr:GetDownloadUrlForLayer",
          "ecr:BatchCheckLayerAvailability",
          "ecr:InitiateLayerUpload",
          "ecr:UploadLayerPart",
          "ecr:CompleteLayerUpload",
          "ecr:PutImage",
        ],
        resources: [arn("ecr", `repository/${repository.valueAsString}`)],
      }),
    );
    const build = new codebuild.CfnProject(this, "ApplyBuild", {
      name: "MultiAgentReviewerLifecycle",
      serviceRole: buildRole.roleArn,
      timeoutInMinutes: 30,
      queuedTimeoutInMinutes: 30,
      concurrentBuildLimit: 1,
      artifacts: { type: "NO_ARTIFACTS" },
      environment: {
        type: "LINUX_CONTAINER",
        computeType: "BUILD_GENERAL1_SMALL",
        image: "aws/codebuild/standard:7.0",
        privilegedMode: false,
        environmentVariables: Object.entries(env).map(([name, value]) => ({
          name,
          value,
        })),
      },
      source: {
        type: "NO_SOURCE",
        buildSpec: JSON.stringify({
          version: "0.2",
          phases: {
            build: {
              commands: [
                'aws s3api get-object --bucket "$MAR_LIFECYCLE_CACHE" --key "$MAR_WORKER_KEY" /tmp/mar-worker >/dev/null',
                "printf '%s  /tmp/mar-worker\\n' \"$MAR_WORKER_SHA256\" | sha256sum --check --status",
                "chmod 500 /tmp/mar-worker",
                "MAR_BROWSER_PHASE=lifecycle /tmp/mar-worker",
              ],
            },
          },
        }),
      },
    });
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "codebuild:StartBuild",
          "codebuild:StopBuild",
          "codebuild:BatchGetBuilds",
          "codebuild:ListBuildsForProject",
        ],
        resources: [build.attrArn],
      }),
    );
    worker.f.addPropertyOverride(
      "Environment.Variables.MAR_LIFECYCLE_BUILD",
      build.ref,
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "cloudformation:CreateChangeSet",
          "cloudformation:DescribeChangeSet",
          "cloudformation:DeleteChangeSet",
          "cloudformation:ExecuteChangeSet",
        ],
        resources: [...stackArns, arn("cloudformation", "changeSet/mar-*/*")],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:ListTasks"],
        resources: ["*"],
        conditions: {
          ArnLike: {
            "ecs:cluster": arn("ecs", "cluster/MultiAgentReviewer-*"),
          },
        },
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ecs:RunTask",
          "ecs:DescribeTasks",
          "ecs:DescribeTaskDefinition",
        ],
        resources: [
          arn("ecs", "task-definition/multi-agent-reviewer-lifecycle-sql:*"),
          arn("ecs", "task-definition/multi-agent-reviewer-lifecycle-efs:*"),
          arn("ecs", "task/*/*"),
          arn("ecs", "cluster/MultiAgentReviewer-*"),
        ],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [
          arn("iam", "role/MultiAgentReviewer-LifecycleSQL*"),
          arn("iam", "role/MultiAgentReviewer-LifecycleEFS*"),
        ],
        conditions: {
          StringEquals: { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
        },
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:InvokeFunction"],
        resources: [config.arn],
      }),
    );
    worker.f.addPropertyOverride(
      "Environment.Variables.MAR_CONFIGURATION_FUNCTION",
      config.arn,
    );
    config.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameterHistory"],
        resources: [
          parameter("github-app/*"),
          parameter("management/oauth"),
          parameter("license/*"),
          parameter("auth/*"),
          parameter("claude/*"),
          parameter("codex/*"),
          parameter("antigravity/*"),
          parameter("grok/*"),
          parameter("muse/*"),
          parameter("model-catalog/*"),
        ],
      }),
    );
    // Existing generated application secrets grant this exact role access with
    // resource policies in the app template. No name assumption/replacement.
    config.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["kms:Decrypt"],
        resources: [arn("kms", "key/*")],
        conditions: {
          StringEquals: {
            "kms:CallerAccount": this.account,
            "kms:ViaService": [`ssm.${this.region}.amazonaws.com`],
          },
          StringLike: { "kms:EncryptionContext:PARAMETER_ARN": parameter("*") },
        },
      }),
    );
    cache.grantRead(config.role, "operations/*/source.json");
    cache.grantReadWrite(config.role, "operations/*/configuration.json");
    for (const f of [worker, replay])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["ssm:GetParameter", "ssm:DescribeParameters"],
          resources: [
            parameter("hosted/*"),
            parameter("management/outputs"),
            parameter("lifecycle/outputs"),
          ],
        }),
      );
    replay.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:InvokeFunction"],
        resources: [
          arn("lambda", "function:MultiAgentReviewer-Management*"),
          arn("lambda", "function:MultiAgentReviewer-ReviewStatus*"),
        ],
      }),
    );
    // Discovery APIs below have no resource-level authorization. Reads of
    // values stay separate in the configuration-copy role.
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ssm:DescribeParameters",
          "rds:DescribeDBClusterSnapshots",
          "dynamodb:ListBackups",
        ],
        resources: ["*"],
      }),
    );
    for (const role of [worker.role, config.role])
      role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["ssm:GetParameter"],
          resources: [parameter("hosted/*")],
        }),
      );
    cache.grantReadWrite(worker.role, "releases/*");
    for (const role of [buildRole, replay.role])
      role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["dynamodb:GetItem", "dynamodb:Scan"],
          resources: [appTables],
        }),
      );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:ListBucketVersions", "s3:GetBucketVersioning"],
        resources: ["arn:aws:s3:::marassets-*"],
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObjectVersion", "s3:GetObject"],
        resources: ["arn:aws:s3:::marassets-*/*"],
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "logs:CreateLogGroup",
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ],
        resources: [
          arn("logs", "log-group:/aws/codebuild/MultiAgentReviewerLifecycle:*"),
        ],
      }),
    );
    // The application/build/controller never reads encrypted credential copies.
    for (const role of [worker.role, buildRole, http.role, replay.role])
      role.addToPolicy(
        new iam.PolicyStatement({
          effect: iam.Effect.DENY,
          actions: ["s3:GetObject", "s3:GetObjectVersion"],
          resources: [cache.arnForObjects("operations/*/configuration.json")],
        }),
      );
    const deploymentRole = new iam.Role(this, "DeploymentRole", {
      assumedBy: new iam.ServicePrincipal("cloudformation.amazonaws.com"),
      description:
        "Recurring guarded updates of the existing MAR application and assets only",
    });
    cache.grantRead(deploymentRole, "operations/*/templates/*");
    const allow = (actions: string[], resources: string[]) =>
      deploymentRole.addToPolicy(
        new iam.PolicyStatement({ actions, resources }),
      );
    allow(
      [
        "iam:GetRole",
        "iam:CreateRole",
        "iam:DeleteRole",
        "iam:UpdateAssumeRolePolicy",
        "iam:PutRolePolicy",
        "iam:DeleteRolePolicy",
        "iam:GetRolePolicy",
        "iam:ListRolePolicies",
        "iam:ListRoleTags",
        "iam:ListAttachedRolePolicies",
        "iam:AttachRolePolicy",
        "iam:DetachRolePolicy",
        "iam:TagRole",
        "iam:UntagRole",
        "iam:PassRole",
      ],
      [
        arn("iam", "role/MultiAgentReviewer-*"),
        arn("iam", "role/MarAssets-BucketNotificationsHandler*"),
      ],
    );
    allow(
      [
        "iam:CreatePolicy",
        "iam:DeletePolicy",
        "iam:GetPolicy",
        "iam:GetPolicyVersion",
        "iam:ListPolicyVersions",
        "iam:CreatePolicyVersion",
        "iam:DeletePolicyVersion",
        "iam:ListEntitiesForPolicy",
      ],
      [arn("iam", "policy/MultiAgentReviewer-*")],
    );
    allow(
      [
        "ssm:GetParameter",
        "ssm:GetParameters",
        "ssm:PutParameter",
        "ssm:DeleteParameter",
        "ssm:AddTagsToResource",
        "ssm:RemoveTagsFromResource",
      ],
      [
        parameter("hosted/*"),
        parameter("management/outputs"),
        parameter("lifecycle/cache"),
        parameter("lifecycle/key"),
        parameter("lifecycle/url"),
        parameter("lifecycle/replay"),
      ],
    );
    allow(
      ["ssm:GetParameter", "ssm:GetParameters"],
      [parameter("lifecycle/configuration-role")],
    );
    allow(["lambda:*"], [arn("lambda", "function:MultiAgentReviewer-*")]);
    // Stack-tag updates also read/tag the assets notification handler.
    allow(
      [
        "lambda:GetFunction",
        "lambda:GetFunctionCodeSigningConfig",
        "lambda:GetFunctionRecursionConfig",
        "lambda:GetRuntimeManagementConfig",
        "lambda:GetFunctionScalingConfig",
        "lambda:ListTags",
        "lambda:TagResource",
        "lambda:UntagResource",
      ],
      [arn("lambda", "function:MarAssets-BucketNotificationsHandler*")],
    );
    // CreateEventSourceMapping has no resource-level IAM support. The native
    // FunctionArn condition restricts creation to the actual app namespace.
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:CreateEventSourceMapping"],
        resources: ["*"],
        conditions: {
          ArnLike: {
            "lambda:FunctionArn": arn(
              "lambda",
              "function:MultiAgentReviewer-*",
            ),
          },
        },
      }),
    );
    // Mapping UUIDs are service-generated. FunctionArn scopes mutations to
    // application functions; it cannot grant access to other installed apps.
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "lambda:UpdateEventSourceMapping",
          "lambda:DeleteEventSourceMapping",
          "lambda:GetEventSourceMapping",
        ],
        resources: [arn("lambda", "event-source-mapping:*")],
        conditions: {
          ArnLike: {
            "lambda:FunctionArn": arn(
              "lambda",
              "function:MultiAgentReviewer-*",
            ),
          },
        },
      }),
    );
    allow(["states:*"], [...machineArns, ...executionArns]);
    allow(
      ["ecs:*"],
      [
        arn("ecs", "cluster/MultiAgentReviewer-*"),
        arn("ecs", "task-definition/multi-agent-reviewer-*:*"),
        arn("ecs", "task-definition/MultiAgentReviewer*:*"),
        arn("ecs", "task/MultiAgentReviewer-*/*"),
      ],
    );
    allow(["sqs:*"], [arn("sqs", "MultiAgentReviewer-*")]);
    allow(
      [
        "scheduler:GetSchedule",
        "scheduler:CreateSchedule",
        "scheduler:UpdateSchedule",
        "scheduler:DeleteSchedule",
      ],
      [arn("scheduler", "schedule/default/MultiAgentReviewer-*")],
    );
    allow(["events:*"], [arn("events", "rule/MultiAgentReviewer-*")]);
    allow(
      ["logs:*"],
      [
        arn("logs", "log-group:/aws/lambda/MultiAgentReviewer-*"),
        arn("logs", "log-group:/aws/ecs/MultiAgentReviewer-*"),
        arn("logs", "log-group:MultiAgentReviewer-*"),
      ],
    );
    allow(
      [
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
        "s3:PutBucketPolicy",
        "s3:DeleteBucketPolicy",
        "s3:PutBucketTagging",
        "s3:PutBucketVersioning",
        "s3:PutEncryptionConfiguration",
        "s3:PutBucketNotification",
      ],
      ["arn:aws:s3:::marassets-*"],
    );
    allow(
      [
        "ecr:DescribeRepositories",
        "ecr:GetLifecyclePolicy",
        "ecr:GetRepositoryPolicy",
        "ecr:SetRepositoryPolicy",
        "ecr:PutImageScanningConfiguration",
        "ecr:PutImageTagMutability",
        "ecr:TagResource",
        "ecr:UntagResource",
        "ecr:ListTagsForResource",
      ],
      [arn("ecr", "repository/marassets-*")],
    );
    allow(
      [
        "dynamodb:DescribeTable",
        "dynamodb:UpdateTable",
        "dynamodb:DescribeContinuousBackups",
        "dynamodb:UpdateContinuousBackups",
        "dynamodb:DescribeTimeToLive",
        "dynamodb:UpdateTimeToLive",
        "dynamodb:ListTagsOfResource",
        "dynamodb:TagResource",
        "dynamodb:UntagResource",
      ],
      [appTables],
    );
    allow(
      [
        "rds:Describe*",
        "ec2:Describe*",
        "ecs:RegisterTaskDefinition",
        "ecs:DeregisterTaskDefinition",
        "ecs:List*",
        "events:List*",
        "logs:DescribeLogGroups",
        "logs:DescribeIndexPolicies",
        "logs:DescribeResourcePolicies",
        "ecs:DescribeTaskDefinition",
      ],
      ["*"],
    );
    // Preserve the existing EC2 mutation scope within this account and region.
    allow(
      [
        "ec2:CreateSecurityGroup",
        "ec2:CreateTags",
        "ec2:AuthorizeSecurityGroupIngress",
        "ec2:RevokeSecurityGroupIngress",
        "ec2:AuthorizeSecurityGroupEgress",
        "ec2:RevokeSecurityGroupEgress",
        "ec2:DeleteSecurityGroup",
      ],
      [arn("ec2", "security-group/*"), arn("ec2", "vpc/*")],
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ec2:DeleteTags"],
        resources: [arn("ec2", "security-group/*"), arn("ec2", "vpc/*")],
        conditions: {
          StringLike: {
            "ec2:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    allow(
      [
        "rds:ModifyDBCluster",
        "rds:ModifyDBInstance",
        "rds:AddTagsToResource",
        "rds:RemoveTagsFromResource",
      ],
      [
        arn("rds", "cluster:multiagentreviewer-*"),
        arn("rds", "db:multiagentreviewer-*"),
      ],
    );
    allow(
      [
        "elasticfilesystem:Describe*",
        "elasticfilesystem:ListTagsForResource",
        "elasticfilesystem:TagResource",
        "elasticfilesystem:UntagResource",
        "elasticfilesystem:PutFileSystemPolicy",
      ],
      [arn("elasticfilesystem", "file-system/*")],
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["elasticfilesystem:DeleteTags"],
        resources: [arn("elasticfilesystem", "file-system/*")],
        conditions: {
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    allow(
      [
        "elasticfilesystem:DescribeAccessPoints",
        "elasticfilesystem:ListTagsForResource",
      ],
      [arn("elasticfilesystem", "access-point/*")],
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "elasticfilesystem:TagResource",
          "elasticfilesystem:UntagResource",
        ],
        resources: [arn("elasticfilesystem", "access-point/*")],
        conditions: {
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "secretsmanager:DescribeSecret",
          "secretsmanager:GetResourcePolicy",
          "secretsmanager:PutResourcePolicy",
          "secretsmanager:DeleteResourcePolicy",
          "secretsmanager:TagResource",
          "secretsmanager:UntagResource",
        ],
        // Generated secret names can truncate their logical ID. CloudFormation's
        // immutable ownership tags identify the resources without guessing names.
        resources: [arn("secretsmanager", "secret:*")],
        conditions: {
          StringEquals: {
            "aws:ResourceTag/aws:cloudformation:logical-id": application.node
              .findAll()
              .filter(
                (node) =>
                  node instanceof cdk.CfnResource &&
                  node.cfnResourceType === "AWS::SecretsManager::Secret",
              )
              .map((node) =>
                application.resolve((node as cdk.CfnResource).logicalId),
              ),
          },
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [deploymentRole.roleArn],
        conditions: {
          StringEquals: {
            "iam:PassedToService": "cloudformation.amazonaws.com",
          },
        },
      }),
    );
    worker.f.addPropertyOverride(
      "Environment.Variables.MAR_DEPLOYMENT_ROLE",
      deploymentRole.roleArn,
    );
    for (const [id, f, minutes] of [
      ["ReplaySchedule", replay, 1],
      ["ExpirySchedule", expiry, 60],
    ] as const) {
      const rule = new events.Rule(this, id, {
        schedule: events.Schedule.rate(cdk.Duration.minutes(minutes)),
      });
      const imported = lambda.Function.fromFunctionAttributes(
        this,
        `${id}Target`,
        { functionArn: f.arn, sameEnvironment: true },
      );
      rule.addTarget(new targets.LambdaFunction(imported));
      for (const child of this.node.findAll())
        if (child instanceof lambda.CfnPermission)
          if (
            child.principal === "events.amazonaws.com" &&
            child.node.path.includes(id)
          )
            child.addResourceDependency(f.active);
    }
    for (const [name, value] of Object.entries({
      cache: cache.bucketName,
      key: key.keyArn,
      url: url.attrFunctionUrl,
      replay: replay.arn,
      "configuration-role": config.role.roleArn,
    }))
      new ssm.StringParameter(this, `Output${name}`, {
        parameterName: `/multi-agent-reviewer/lifecycle/${name}`,
        stringValue: value,
      });
    new ssm.StringParameter(this, "Outputs", {
      parameterName: "/multi-agent-reviewer/lifecycle/outputs",
      stringValue: cdk.Stack.of(this).toJsonString({
        url: url.attrFunctionUrl,
        table: table.tableName,
        cache: cache.bucketName,
        key: key.keyArn,
        vault: vault.backupVaultName,
        machine: machine.attrArn,
        controllerDigest: digest.valueAsString,
        recoveryURL: recoveryURL.attrFunctionUrl,
        controllers: Object.fromEntries(
          [http, worker, failure, expiry, replay, config].map((f) => [
            f.f.node.id,
            f.f.attrArn,
          ]),
        ),
        replay: replay.arn,
      }),
    });
    new cdk.CfnOutput(this, "LifecycleUrl", { value: url.attrFunctionUrl });
    new cdk.CfnOutput(this, "LifecycleTable", { value: table.tableName });
    new cdk.CfnOutput(this, "LifecycleCache", { value: cache.bucketName });
    new cdk.CfnOutput(this, "LifecycleKey", { value: key.keyArn });
  }
}
