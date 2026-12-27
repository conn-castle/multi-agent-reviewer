import { createHash } from "node:crypto";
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
import * as cloudwatch from "aws-cdk-lib/aws-cloudwatch";
import { GO_FUNCTION, LAMBDA_CODE_PREFIX, lambdaCodeKey } from "./lambda-code";
import { applicationLogLevel, applyPlatformLogging } from "./platform-logging";
import { parseFunctionUrlConcurrencyCap } from "./release";

// The update system: the update page, the six-step workflow and the pre-update
// backup vault. Updates change this stack last, with the same change-set rules.
export class LifecycleStack extends cdk.Stack {
  constructor(
    app: cdk.App,
    application: cdk.Stack,
    props?: { functionUrlConcurrencyCap?: number },
  ) {
    super(app, "MultiAgentReviewerLifecycle", {
      synthesizer: new cdk.BootstraplessSynthesizer(),
    });
    const functionUrlConcurrencyCap = parseFunctionUrlConcurrencyCap(
      props?.functionUrlConcurrencyCap ??
        app.node.tryGetContext("functionUrlConcurrencyCap"),
    );
    const logLevel = applicationLogLevel(this);
    applyPlatformLogging(this, logLevel);
    const repository = new cdk.CfnParameter(this, "ImageRepositoryName", {
      type: "String",
      minLength: 1,
    });
    const artifactsBucket = new cdk.CfnParameter(this, "ArtifactsBucket", {
      type: "String",
      minLength: 1,
    });
    // The management Lambda package of the release that serves updates.
    const digest = new cdk.CfnParameter(this, "ControllerDigest", {
      type: "String",
      allowedPattern: "sha256:[a-f0-9]{64}",
    });
    const catalogURL = new cdk.CfnParameter(this, "CatalogURL", {
      type: "String",
      minLength: 1,
      maxLength: 160,
      default: "https://multiagentreviewer.com/api/releases",
    });
    const legacyRecoveryKey = new cdk.CfnParameter(this, "LegacyRecoveryKey", {
      type: "String",
      allowedValues: ["true", "false"],
      default: "true",
    });
    const hasLegacyRecoveryKey = new cdk.CfnCondition(
      this,
      "HasLegacyRecoveryKey",
      {
        expression: cdk.Fn.conditionEquals(
          legacyRecoveryKey.valueAsString,
          "true",
        ),
      },
    );
    const notLegacyRecoveryKey = new cdk.CfnCondition(
      this,
      "NotLegacyRecoveryKey",
      {
        expression: cdk.Fn.conditionEquals(
          legacyRecoveryKey.valueAsString,
          "false",
        ),
      },
    );
    const key = new kms.Key(this, "RecoveryKey", {
      enableKeyRotation: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    (key.node.defaultChild as kms.CfnKey).cfnOptions.condition =
      hasLegacyRecoveryKey;
    const table = new dynamodb.Table(this, "Control", {
      tableName: "MultiAgentReviewerLifecycle",
      partitionKey: { name: "pk", type: dynamodb.AttributeType.STRING },
      sortKey: { name: "sk", type: dynamodb.AttributeType.STRING },
      billingMode: dynamodb.BillingMode.PAY_PER_REQUEST,
      encryption: dynamodb.TableEncryption.DEFAULT,
      pointInTimeRecoverySpecification: { pointInTimeRecoveryEnabled: true },
      timeToLiveAttribute: "expires",
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    // Legacy stacks stay on RecoveryKey during the bridge release so rollback
    // never needs DynamoDB KMS permissions absent on older deployment roles;
    // fresh installs (LegacyRecoveryKey=false) use AWS-owned encryption ($0/mo).
    (table.node.defaultChild as dynamodb.CfnTable).addPropertyOverride(
      "SSESpecification",
      cdk.Fn.conditionIf(
        hasLegacyRecoveryKey.logicalId,
        {
          KMSMasterKeyId: key.keyArn,
          SSEEnabled: true,
          SSEType: "KMS",
        },
        { SSEEnabled: false },
      ),
    );
    const cache = new s3.Bucket(this, "RecoveryCache", {
      encryption: s3.BucketEncryption.S3_MANAGED,
      versioned: true,
      lifecycleRules: [
        {
          id: "ExpireOperationsCache",
          prefix: "operations/",
          expiration: cdk.Duration.days(30),
          noncurrentVersionExpiration: cdk.Duration.days(7),
        },
        {
          id: "RemoveExpiredOperationsDeleteMarkers",
          prefix: "operations/",
          expiredObjectDeleteMarker: true,
        },
      ],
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
    (vault.node.defaultChild as backup.CfnBackupVault).cfnOptions.condition =
      hasLegacyRecoveryKey;
    const vaultV2 = new backup.BackupVault(this, "PreUpdateVaultV2", {
      // Fresh installs use AWS-managed vault encryption under a distinct prefix
      // so two-release upgrades from legacy RecoveryKey stacks never collide.
      backupVaultName: cdk.Fn.join("", [
        "mar-preupd-",
        cdk.Fn.select(2, cdk.Fn.split("/", this.stackId)),
      ]),
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const vaultV2Cfn = vaultV2.node.defaultChild as backup.CfnBackupVault;
    vaultV2Cfn.cfnOptions.condition = notLegacyRecoveryKey;
    // Retain on normal deletion/retirement, but allow rollback cleanup if
    // initial creation of PreUpdateVaultV2 fails later in the same update.
    vaultV2Cfn.cfnOptions.deletionPolicy =
      cdk.CfnDeletionPolicy.RETAIN_EXCEPT_ON_CREATE;
    const activeLifecycleKey = cdk.Fn.conditionIf(
      hasLegacyRecoveryKey.logicalId,
      key.keyArn,
      "none",
    ).toString();
    const activeVaultName = cdk.Fn.conditionIf(
      hasLegacyRecoveryKey.logicalId,
      vault.backupVaultName,
      vaultV2.backupVaultName,
    ).toString();
    const activeVaultArn = cdk.Fn.conditionIf(
      hasLegacyRecoveryKey.logicalId,
      vault.backupVaultArn,
      vaultV2.backupVaultArn,
    ).toString();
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
    const stackNames = [
      "MarAssets",
      "MultiAgentReviewer",
      "MultiAgentReviewerLifecycle",
    ];
    const stackArns = stackNames.map((name) =>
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
    // Generated secret names can truncate their logical ID. CloudFormation's
    // immutable ownership tags identify the resources without guessing names.
    const secretIds = (match: (path: string) => boolean) =>
      application.node
        .findAll()
        .filter(
          (node) =>
            node instanceof cdk.CfnResource &&
            node.cfnResourceType === "AWS::SecretsManager::Secret" &&
            match(node.node.path),
        )
        .map((node) =>
          application.resolve((node as cdk.CfnResource).logicalId),
        );
    const parameter = (path: string) =>
      arn("ssm", `parameter/multi-agent-reviewer/${path}`);
    const lambdaCodeObjects = `arn:${this.partition}:s3:::${artifactsBucket.valueAsString}/${LAMBDA_CODE_PREFIX}*`;
    const env = {
      MAR_LIFECYCLE_TABLE: table.tableName,
      MAR_LIFECYCLE_CACHE: cache.bucketName,
      MAR_LIFECYCLE_KEY: activeLifecycleKey,
      MAR_LIFECYCLE_VAULT: activeVaultName,
      MAR_AWS_ACCOUNT: this.account,
      MAR_CATALOG_URL: catalogURL.valueAsString,
    };
    const versions: Array<{
      f: lambda.CfnFunction;
      version: lambda.CfnVersion;
    }> = [];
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
        retention: logs.RetentionDays.ONE_MONTH,
        removalPolicy: cdk.RemovalPolicy.RETAIN,
      });
      const f = new lambda.CfnFunction(this, id, {
        ...GO_FUNCTION,
        architectures: [...GO_FUNCTION.architectures],
        code: {
          s3Bucket: artifactsBucket.valueAsString,
          s3Key: lambdaCodeKey(
            "management",
            cdk.Fn.select(1, cdk.Fn.split(":", digest.valueAsString)),
          ),
        },
        role: role.roleArn,
        memorySize: 512,
        timeout: seconds,
        ...(id === "ControlHTTP" && functionUrlConcurrencyCap !== undefined
          ? { reservedConcurrentExecutions: functionUrlConcurrencyCap }
          : {}),
        environment: { variables: { ...env, MAR_HANDLER_MODE: mode } },
        loggingConfig: { logGroup: log.logGroupName },
      });
      f.addPropertyOverride("Code.S3ObjectStorageMode", "COPY");
      table.grantReadWriteData(role);
      f.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      // Published versions snapshot configuration and logging settings via the
      // aspect below. Changing Description replaces the version when any change.
      const version = new lambda.CfnVersion(this, `${id}InitialVersion`, {
        functionName: f.ref,
        description: digest.valueAsString,
      });
      version.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      const active = new lambda.CfnAlias(this, `${id}Active`, {
        functionName: f.ref,
        functionVersion: version.attrVersion,
        name: "active",
      });
      active.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN);
      versions.push({ f, version });
      return { f, role, active, arn: `${f.attrArn}:active` };
    };
    const http = fn("ControlHTTP", "lifecycle-http", 30),
      worker = fn("PhaseWorker", "lifecycle-worker", 840),
      failure = fn("Failure", "lifecycle-failure", 840),
      replay = fn("Replay", "lifecycle-replay", 300);
    const fnLegacyKeyPolicy = new iam.Policy(
      this,
      "LifecycleFunctionsLegacyKeyPolicy",
      {
        roles: [http.role, worker.role, failure.role, replay.role],
        statements: [
          new iam.PolicyStatement({
            actions: [
              "kms:Decrypt",
              "kms:Encrypt",
              "kms:ReEncrypt*",
              "kms:GenerateDataKey*",
              "kms:DescribeKey",
            ],
            resources: [key.keyArn],
          }),
        ],
      },
    );
    const fnLegacyKeyCfnPolicy = fnLegacyKeyPolicy.node
      .defaultChild as iam.CfnPolicy;
    const nilKmsKeyArn = arn("kms", "key/00000000-0000-0000-0000-000000000000");
    fnLegacyKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Effect",
      cdk.Fn.conditionIf(hasLegacyRecoveryKey.logicalId, "Allow", "Deny"),
    );
    fnLegacyKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Resource",
      cdk.Fn.conditionIf(
        hasLegacyRecoveryKey.logicalId,
        key.keyArn,
        nilKmsKeyArn,
      ),
    );
    for (const fnItem of [http, worker, failure, replay]) {
      fnItem.f.addResourceDependency(fnLegacyKeyCfnPolicy);
    }
    const machineArn = arn(
      "states",
      "stateMachine:MultiAgentReviewerLifecycle",
    );
    for (const f of [http, failure])
      f.f.addPropertyOverride(
        "Environment.Variables.MAR_LIFECYCLE_MACHINE",
        machineArn,
      );

    // Release preparation runs the target release's worker, verified against
    // the SHA-256 in the release catalog, with the first-install image loop.
    const buildLogs = new logs.LogGroup(this, "ApplyBuildLogs", {
      retention: logs.RetentionDays.ONE_MONTH,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    });
    const buildRole = new iam.Role(this, "ApplyBuildRole", {
      assumedBy: new iam.ServicePrincipal("codebuild.amazonaws.com"),
    });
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
    // The same job stages the release's Lambda packages: create only, and read
    // back an object that already exists to verify it.
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:PutObject"],
        resources: [lambdaCodeObjects],
        conditions: { Null: { "s3:if-none-match": "false" } },
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [lambdaCodeObjects],
      }),
    );
    buildRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "logs:CreateLogGroup",
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ],
        resources: [buildLogs.logGroupArn],
      }),
    );
    const build = new codebuild.CfnProject(this, "ApplyBuild", {
      name: "MultiAgentReviewerLifecycle",
      serviceRole: buildRole.roleArn,
      // Prepare stops 15 minutes after the update starts (update.go waitLimit).
      timeoutInMinutes: 15,
      // CodeBuild's minimum; Pause then enforces the 15-minute limit.
      queuedTimeoutInMinutes: 5,
      concurrentBuildLimit: 1,
      artifacts: { type: "NO_ARTIFACTS" },
      logsConfig: {
        cloudWatchLogs: {
          status: "ENABLED",
          groupName: buildLogs.logGroupName,
        },
      },
      environment: {
        type: "LINUX_CONTAINER",
        computeType: "BUILD_GENERAL1_SMALL",
        image: "aws/codebuild/standard:7.0",
        privilegedMode: false,
        environmentVariables: [{ name: "MAR_LOG_LEVEL", value: logLevel }],
      },
      source: {
        type: "NO_SOURCE",
        buildSpec: JSON.stringify({
          version: "0.2",
          phases: {
            build: {
              commands: [
                'curl --fail --silent --show-error --location --proto "=https" --max-filesize "$MAR_WORKER_BYTES" --output /tmp/mar-worker "$MAR_WORKER_URL"',
                "printf '%s  /tmp/mar-worker\\n' \"$MAR_WORKER_SHA256\" | sha256sum --check --status",
                "chmod 500 /tmp/mar-worker",
                "MAR_BROWSER_PHASE=lifecycle /tmp/mar-worker",
              ],
            },
          },
        }),
      },
    });

    // Six steps; Prepare runs beside Pause and Back up. A step's Lambda call
    // returns done=false while it waits on AWS. The workflow then parks a task
    // token (step "wait") until the Failure function, which receives the AWS
    // events below, ends the wait (Waiter in internal/lifecycle/signals.go).
    // Each wait also ends after the step's own safety re-check interval
    // (TimeoutSecondsPath), for an event that is lost or late. Any error runs
    // the fail step, which reopens or keeps reviews paused depending on the
    // step.
    const lambdaRetry = [
      {
        ErrorEquals: [
          "Lambda.ServiceException",
          "Lambda.AWSLambdaException",
          "Lambda.SdkClientException",
          "Lambda.TooManyRequestsException",
        ],
        IntervalSeconds: 2,
        MaxAttempts: 6,
        BackoffRate: 2,
      },
    ];
    const call = (name: string, extra: Record<string, string> = {}) => ({
      FunctionName: worker.arn,
      Payload: {
        "operation.$": "$$.Execution.Input.operation",
        "execution.$": "$$.Execution.Id",
        step: name,
        ...extra,
      },
    });
    const step = (name: string, extra: Record<string, string> = {}) => ({
      Type: "Task",
      Resource: "arn:aws:states:::lambda:invoke",
      Parameters: call(name, extra),
      Retry: lambdaRetry,
    });
    const caught = {
      Catch: [
        { ErrorEquals: ["States.ALL"], ResultPath: "$.error", Next: "Fail" },
      ],
    };
    // Inside the parallel start, errors fail the Parallel state, which runs
    // the fail step; a branch cannot catch to a state outside it.
    const waited = (
      state: string,
      name: string,
      next: string,
      onError: { Catch?: object[] } = caught,
      extra: Record<string, string> = {},
    ) => ({
      [state]: {
        ...step(name, extra),
        ...onError,
        ResultSelector: {
          "done.$": "$.Payload.done",
          "wait.$": "$.Payload.wait",
          "seq.$": "$.Payload.seq",
        },
        ResultPath: "$.result",
        Next: `${state}Done`,
      },
      [`${state}Done`]: {
        Type: "Choice",
        Choices: [
          { Variable: "$.result.done", BooleanEquals: true, Next: next },
        ],
        Default: `${state}Wait`,
      },
      [`${state}Wait`]: {
        Type: "Task",
        Resource: "arn:aws:states:::lambda:invoke.waitForTaskToken",
        Parameters: call("wait", {
          "token.$": "$$.Task.Token",
          "seq.$": "$.result.seq",
        }),
        TimeoutSecondsPath: "$.result.wait",
        Retry: lambdaRetry,
        Catch: [
          // The safety re-check: look at AWS again, then wait again.
          {
            ErrorEquals: ["States.Timeout"],
            ResultPath: "$.recheck",
            Next: state,
          },
          ...(onError.Catch ?? []),
        ],
        ResultPath: "$.woken",
        Next: state,
      },
    });
    const definition = {
      // So an update cannot stay running forever. 4 hours is far beyond a
      // normal update; if it fires, even during Apply, the outcome is recorded
      // from the stacks with a message telling the owner what to do.
      TimeoutSeconds: 14400,
      StartAt: "Route",
      States: {
        Route: {
          Type: "Choice",
          Choices: [
            {
              And: [
                { Variable: "$.checks", IsPresent: true },
                { Variable: "$.checks", BooleanEquals: true },
              ],
              Next: "Check",
            },
          ],
          Default: "Start",
        },
        // Prepare changes nothing in use, so it runs beside Pause and Back up.
        // Update starts only after both branches finish: the images are
        // prepared and both backups are complete.
        Start: {
          Type: "Parallel",
          Branches: [
            {
              StartAt: "Prepare",
              States: {
                Prepare: {
                  ...step("prepare"),
                  ResultSelector: { "build.$": "$.Payload.build" },
                  ResultPath: "$.prepare",
                  Next: "PrepareImages",
                },
                PrepareImages: {
                  Type: "Task",
                  Resource: "arn:aws:states:::codebuild:startBuild.sync",
                  Parameters: {
                    ProjectName: build.ref,
                    "EnvironmentVariablesOverride.$": "$.prepare.build",
                  },
                  // CloudFormation refuses a template that contains null, so
                  // the build result cannot be discarded with ResultPath: null.
                  ResultSelector: { "id.$": "$.Build.Id" },
                  ResultPath: "$.build",
                  Next: "Prepared",
                },
                Prepared: {
                  ...step("prepared"),
                  ResultSelector: { "done.$": "$.Payload.done" },
                  ResultPath: "$.result",
                  End: true,
                },
              },
            },
            {
              StartAt: "Pause",
              States: {
                ...waited("Pause", "pause", "Backup", {}),
                ...waited("Backup", "backup", "Images", {}),
                // Reviews are paused, so the image job counts against the
                // 15-minute limit. Past it this step fails, which fails the
                // Parallel state; Step Functions then stops the job.
                ...waited("Images", "images", "BackedUp", {}),
                BackedUp: { Type: "Succeed" },
              },
            },
          ],
          ResultSelector: { "build.$": "$[0].build.id" },
          ResultPath: "$.start",
          ...caught,
          Next: "Apply",
        },
        ...waited("Apply", "apply", "Check"),
        ...waited("Check", "check", "Resume"),
        ...waited("Resume", "resume", "Updated"),
        Updated: { Type: "Succeed" },
        ...waited("Fail", "fail", "Failed", {}, { "error.$": "$.error" }),
        Failed: { Type: "Fail", Error: "UpdateFailed" },
      },
    };
    const machineRole = new iam.Role(this, "WorkflowRole", {
      assumedBy: new iam.ServicePrincipal("states.amazonaws.com"),
    });
    machineRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:InvokeFunction"],
        resources: [`${worker.f.attrArn}:*`],
      }),
    );
    machineRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "codebuild:StartBuild",
          "codebuild:StopBuild",
          "codebuild:BatchGetBuilds",
          "codebuild:BatchGetReports",
        ],
        resources: [build.attrArn],
      }),
    );
    machineRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["events:PutTargets", "events:PutRule", "events:DescribeRule"],
        resources: [
          arn("events", "rule/StepFunctionsGetEventForCodeBuildStartBuildRule"),
        ],
      }),
    );
    const machine = new sfn.CfnStateMachine(this, "Workflow", {
      stateMachineName: "MultiAgentReviewerLifecycle",
      stateMachineType: "STANDARD",
      roleArn: machineRole.roleArn,
      definition,
    });
    machine.node.addDependency(machineRole);
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["states:StartExecution"],
        resources: [machine.attrArn],
      }),
    );
    // The page records an update whose execution never started.
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["states:DescribeExecution"],
        resources: [arn("states", "execution:MultiAgentReviewerLifecycle:*")],
      }),
    );
    for (const f of [worker, failure])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["states:DescribeExecution"],
          resources: [
            arn("states", "execution:MultiAgentReviewerLifecycle:*"),
            ...executionArns,
          ],
        }),
      );

    // Ended review workflows and tasks, and update executions that end without
    // running their fail step, are reported to the Failure function. It also
    // ends the update workflow's current wait on these and on the events of
    // what the update waits for: its three stacks, its backup jobs and the
    // review history database resuming. Every wait has a safety re-check, so
    // a lost event only delays the update.
    for (const [id, source, detailType, detail] of [
      [
        "NativeTaskReceipts",
        "aws.ecs",
        ["ECS Task State Change"],
        {
          lastStatus: ["STOPPED"],
          clusterArn: [{ prefix: arn("ecs", "cluster/MultiAgentReviewer-") }],
        },
      ],
      [
        "NativeExecutionReceipts",
        "aws.states",
        ["Step Functions Execution Status Change"],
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
      [
        "UpdateStackEvents",
        "aws.cloudformation",
        ["CloudFormation Stack Status Change"],
        {
          "stack-id": stackNames.map((name) => ({
            prefix: arn("cloudformation", `stack/${name}/`),
          })),
        },
      ],
      [
        "UpdateBackupEvents",
        "aws.backup",
        ["Backup Job State Change"],
        { backupVaultName: [activeVaultName] },
      ],
      [
        "UpdateHistoryEvents",
        "aws.rds",
        ["RDS DB Cluster Event", "RDS DB Instance Event"],
        { SourceIdentifier: [{ prefix: "multiagentreviewer-" }] },
      ],
    ] as const) {
      new events.Rule(this, id, {
        eventPattern: {
          source: [source],
          detailType: [...detailType],
          detail: detail as Record<string, unknown>,
        },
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

    // The step that waits, and the Failure function on an event, end the
    // update workflow's wait. Task-token actions have no resource type; the
    // token itself names the waiting execution.
    for (const f of [worker, failure])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["states:SendTaskSuccess"],
          resources: ["*"],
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
        actions: ["ecs:DescribeTasks"],
        resources: [arn("ecs", "task/*/*")],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:RunTask"],
        resources: [
          arn("ecs", "task-definition/multi-agent-reviewer-lifecycle-sql:*"),
        ],
        conditions: {
          ArnLike: {
            "ecs:cluster": arn("ecs", "cluster/MultiAgentReviewer-*"),
          },
        },
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [
          arn("iam", "role/MultiAgentReviewer-LifecycleSQLTaskRole*"),
          arn("iam", "role/MultiAgentReviewer-LifecycleSQLExecutionRole*"),
        ],
        conditions: {
          StringEquals: { "iam:PassedToService": "ecs-tasks.amazonaws.com" },
        },
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject"],
        resources: [cache.arnForObjects("initialization/*")],
      }),
    );
    worker.f.addPropertyOverride(
      "Environment.Variables.MAR_LIFECYCLE_REPLAY",
      replay.arn,
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:InvokeFunction"],
        resources: [replay.arn],
      }),
    );
    // Pause (worker) and the Failure function on an event close a workflow's
    // or sign-in task's registration from AWS's current answer: the workflow's
    // status (states:DescribeExecution, above), the review cluster's tasks
    // (the cluster's name is in the hosted outputs parameter), and a stop of
    // each task that an ended workflow left running.
    const reviewTasks = arn("ecs", "task/MultiAgentReviewer-*/*");
    failure.role.addToPolicy(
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
    failure.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ecs:DescribeTasks"],
        resources: [reviewTasks],
      }),
    );
    failure.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [parameter("hosted/outputs")],
      }),
    );
    for (const f of [worker, failure])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["ecs:StopTask"],
          resources: [reviewTasks],
        }),
      );

    const url = new lambda.CfnUrl(this, "ControlURL", {
      targetFunctionArn: http.f.attrArn,
      qualifier: "active",
      authType: "NONE",
    });
    url.addResourceDependency(http.active);
    for (const [suffix, extra] of [
      [
        "URLPermission",
        { action: "lambda:InvokeFunctionUrl", functionUrlAuthType: "NONE" },
      ],
      [
        "InvokePermission",
        { action: "lambda:InvokeFunction", invokedViaFunctionUrl: true },
      ],
    ] as const)
      new lambda.CfnPermission(this, `ControlURL${suffix}`, {
        principal: "*",
        functionName: `${http.f.attrArn}:active`,
        ...extra,
      }).addResourceDependency(http.active);
    http.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ssm:GetParameter"],
        resources: [
          parameter("lifecycle/oauth"),
          parameter("management/oauth"),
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

    // Pre-update backups: AWS Backup copies review history and settings into
    // the retained vault and deletes each recovery point after 30 days.
    // AWS Backup requires AWSBackup in the name of a non-default role. The
    // generated name (stack, logical ID, suffix) fits IAM's 64 characters
    // unshortened, and an explicit name would need CAPABILITY_NAMED_IAM.
    const backupRole = new iam.Role(this, "AWSBackupRole", {
      assumedBy: new iam.ServicePrincipal("backup.amazonaws.com"),
      managedPolicies: [
        iam.ManagedPolicy.fromAwsManagedPolicyName(
          "service-role/AWSBackupServiceRolePolicyForBackup",
        ),
      ],
    });
    const backupLegacyKeyPolicy = new iam.Policy(
      this,
      "AWSBackupRoleLegacyKeyPolicy",
      {
        roles: [backupRole],
        statements: [
          new iam.PolicyStatement({
            actions: [
              "kms:Decrypt",
              "kms:Encrypt",
              "kms:ReEncrypt*",
              "kms:GenerateDataKey*",
              "kms:DescribeKey",
            ],
            resources: [key.keyArn],
          }),
          new iam.PolicyStatement({
            actions: ["kms:CreateGrant", "kms:DescribeKey"],
            resources: [key.keyArn],
            conditions: { Bool: { "kms:GrantIsForAWSResource": "true" } },
          }),
        ],
      },
    );
    const backupLegacyKeyCfnPolicy = backupLegacyKeyPolicy.node
      .defaultChild as iam.CfnPolicy;
    for (const stmtIdx of [0, 1]) {
      backupLegacyKeyCfnPolicy.addPropertyOverride(
        `PolicyDocument.Statement.${stmtIdx}.Effect`,
        cdk.Fn.conditionIf(hasLegacyRecoveryKey.logicalId, "Allow", "Deny"),
      );
      backupLegacyKeyCfnPolicy.addPropertyOverride(
        `PolicyDocument.Statement.${stmtIdx}.Resource`,
        cdk.Fn.conditionIf(
          hasLegacyRecoveryKey.logicalId,
          key.keyArn,
          nilKmsKeyArn,
        ),
      );
    }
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
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["backup:StartBackupJob"],
        resources: [activeVaultArn],
      }),
    );
    // DescribeBackupJob has no resource-level authorization.
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["backup:DescribeBackupJob"],
        resources: ["*"],
      }),
    );

    // The pause and check steps count saved reviews with the read-only login.
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["rds-data:ExecuteStatement"],
        resources: [arn("rds", "cluster:multiagentreviewer-*")],
      }),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["secretsmanager:GetSecretValue"],
        resources: [arn("secretsmanager", "secret:*")],
        conditions: {
          StringEquals: {
            "aws:ResourceTag/aws:cloudformation:logical-id": secretIds((path) =>
              path.includes("/HistoryReaderSecret/"),
            ),
          },
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );

    // Every path that ends a failed update decides it from the stacks.
    for (const f of [worker, failure, http])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["cloudformation:DescribeStacks"],
          resources: stackArns,
        }),
      );
    const changeSets = [
      ...stackArns,
      arn("cloudformation", "changeSet/mar-*/*"),
    ];
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "cloudformation:CreateChangeSet",
          "cloudformation:DescribeChangeSet",
          "cloudformation:ExecuteChangeSet",
        ],
        resources: changeSets,
      }),
    );
    // When an update's execution ends, the Failure function and the update
    // page do not finish the update while its change sets are still being
    // created; once created, they delete them.
    for (const f of [failure, http])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["cloudformation:DescribeChangeSet"],
          resources: changeSets,
        }),
      );
    // Every path that ends a failed update deletes its change sets.
    for (const f of [worker, failure, http])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["cloudformation:DeleteChangeSet"],
          resources: changeSets,
        }),
      );
    cache.grantPut(worker.role, "operations/*/templates/*");
    // CreateChangeSet fetches its versioned TemplateURL with the caller's own
    // permissions, so the worker must be able to read back what it uploads.
    // Objects only: the worker cannot list the cache.
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["s3:GetObject", "s3:GetObjectVersion"],
        resources: [cache.arnForObjects("operations/*/templates/*")],
      }),
    );
    for (const f of [worker, replay])
      f.role.addToPolicy(
        new iam.PolicyStatement({
          actions: ["ssm:GetParameter"],
          resources: [parameter("hosted/*"), parameter("management/outputs")],
        }),
      );
    replay.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:InvokeFunction"],
        resources: [
          arn("lambda", "function:MultiAgentReviewer-Management*"),
          arn("lambda", "function:MultiAgentReviewer-ReviewStatus*"),
          arn("lambda", "function:MultiAgentReviewerLifecycle-Replay*"),
          arn("lambda", "function:MultiAgentReviewerLifecyc-Replay*"),
        ],
      }),
    );
    replay.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["dynamodb:GetItem"],
        resources: [appTables],
      }),
    );
    const deploymentRole = new iam.Role(this, "DeploymentRole", {
      assumedBy: new iam.ServicePrincipal("cloudformation.amazonaws.com"),
      description:
        "MAR updates of the existing application and lifecycle stacks",
    });
    cache.grantRead(deploymentRole, "operations/*/templates/*");
    // Generated names start with the stack name, which CloudFormation shortens
    // when the name would be too long.
    const lifecycleNames = (service: string, kind: string) => [
      arn(service, `${kind}MultiAgentReviewerLifecycle-*`),
      arn(service, `${kind}MultiAgentReviewerLifecyc-*`),
    ];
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
        "iam:UpdateRole",
        "iam:UpdateRoleDescription",
        "iam:PassRole",
      ],
      [
        arn("iam", "role/MultiAgentReviewer-*"),
        ...lifecycleNames("iam", "role/"),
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
      [
        arn("iam", "policy/MultiAgentReviewer-*"),
        // This role's own overflow policies, so a release can change the role.
        arn(
          "iam",
          "policy/MultiAgentReviewerLifecycle-DeploymentRoleOverflowPolicy*",
        ),
      ],
    );
    allow(
      [
        "ssm:GetParameter",
        "ssm:GetParameters",
        "ssm:PutParameter",
        "ssm:DeleteParameter",
        "ssm:AddTagsToResource",
        "ssm:RemoveTagsFromResource",
        "ssm:ListTagsForResource",
      ],
      [
        parameter("hosted/*"),
        parameter("license/*"),
        parameter("management/outputs"),
        parameter("lifecycle/outputs"),
        parameter("lifecycle/cache"),
        parameter("lifecycle/key"),
        parameter("lifecycle/url"),
        parameter("lifecycle/replay"),
      ],
    );
    allow(
      ["lambda:*"],
      [
        arn("lambda", "function:MultiAgentReviewer-*"),
        ...lifecycleNames("lambda", "function:"),
      ],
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
    // The tag actions do not support the FunctionArn condition. CloudFormation
    // tags each mapping with its stack, which scopes them to the application's.
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "lambda:ListTags",
          "lambda:TagResource",
          "lambda:UntagResource",
        ],
        resources: [arn("lambda", "event-source-mapping:*")],
        conditions: {
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["lambda:TagResource"],
        resources: [arn("lambda", "event-source-mapping:*")],
        conditions: {
          StringLike: {
            "aws:RequestTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    allow(["states:*"], [...machineArns, ...executionArns, machineArn]);
    allow(
      ["states:DeleteStateMachine"],
      [arn("states", "stateMachine:FixtureMachine*-*")],
    );
    allow(
      ["codebuild:BatchGetProjects", "codebuild:UpdateProject"],
      [arn("codebuild", "project/MultiAgentReviewerLifecycle")],
    );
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
    // What CloudFormation needs to read and tag a vault that already exists.
    const vaultAccess = [
      "backup:DescribeBackupVault",
      "backup:GetBackupVaultAccessPolicy",
      "backup:GetBackupVaultNotifications",
      "backup:ListTags",
      "backup:TagResource",
      "backup:UntagResource",
    ];
    // The application's daily credentials backup plan, its vault, and the V2
    // pre-update vault created during two-release KMS retirement.
    allow(
      [
        "backup:GetBackupPlan",
        "backup:CreateBackupPlan",
        "backup:UpdateBackupPlan",
        "backup:DeleteBackupPlan",
        "backup:GetBackupSelection",
        "backup:CreateBackupSelection",
        "backup:DeleteBackupSelection",
        "backup:CreateBackupVault",
        ...vaultAccess,
      ],
      [
        arn("backup", "backup-plan:*"),
        arn("backup", "backup-vault:mar-auth-*"),
        arn("backup", "backup-vault:mar-preupd-*"),
      ],
    );
    // Permit rollback cleanup of only this stack's PreUpdateVaultV2
    // (derived deterministically from stack UUID so DeploymentRole never
    // references conditional PreUpdateVaultV2 when HasLegacyRecoveryKey=true)
    // while keeping DeleteBackupVault denied elsewhere.
    allow(
      ["backup:DeleteBackupVault"],
      [
        arn(
          "backup",
          cdk.Fn.join("", [
            "backup-vault:mar-preupd-",
            cdk.Fn.select(2, cdk.Fn.split("/", this.stackId)),
          ]),
        ),
      ],
    );
    // This stack's pre-update vault: the update functions use its name, which
    // CloudFormation reads from the vault whenever it updates them.
    allow(vaultAccess, [activeVaultArn]);
    // CloudFormation's AWS::Backup::BackupVault and DynamoDB Table handlers also need these.
    // backup-storage actions have no resource-level form. Key use is allowed
    // only through AWS Backup and DynamoDB; reading key metadata is not conditioned, as in
    // AWS's own AWSBackupFullAccess policy.
    allow(["backup-storage:Mount", "backup-storage:MountCapsule"], ["*"]);
    allow(["kms:DescribeKey"], [arn("kms", "key/*")]);
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "kms:CreateGrant",
          "kms:Encrypt",
          "kms:Decrypt",
          "kms:ReEncrypt*",
          "kms:GenerateDataKey",
          "kms:GenerateDataKeyWithoutPlaintext",
          "kms:RetireGrant",
        ],
        resources: [arn("kms", "key/*")],
        conditions: {
          StringEquals: {
            "kms:ViaService": [
              `backup.${this.region}.amazonaws.com`,
              `dynamodb.${this.region}.amazonaws.com`,
            ],
          },
        },
      }),
    );
    allow(
      [
        "scheduler:GetSchedule",
        "scheduler:CreateSchedule",
        "scheduler:UpdateSchedule",
        "scheduler:DeleteSchedule",
      ],
      [arn("scheduler", "schedule/default/MultiAgentReviewer-*")],
    );
    allow(
      ["events:*"],
      [
        arn("events", "rule/MultiAgentReviewer-*"),
        ...lifecycleNames("events", "rule/"),
      ],
    );
    allow(
      ["logs:*"],
      [
        arn("logs", "log-group:/aws/lambda/MultiAgentReviewer-*"),
        arn("logs", "log-group:/aws/ecs/MultiAgentReviewer-*"),
        arn("logs", "log-group:MultiAgentReviewer-*"),
        ...lifecycleNames("logs", "log-group:"),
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
        "s3:TagResource",
        "s3:UntagResource",
        "s3:PutBucketVersioning",
        "s3:PutEncryptionConfiguration",
        "s3:PutBucketNotification",
        "s3:PutLifecycleConfiguration",
      ],
      [cache.bucketArn],
    );
    // The application owns the policy on the imported artifacts bucket.
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "s3:GetBucketPolicy",
          "s3:PutBucketPolicy",
          "s3:DeleteBucketPolicy",
        ],
        resources: ["arn:aws:s3:::marassets-artifacts*"],
        conditions: {
          StringEquals: { "aws:ResourceAccount": this.account },
        },
      }),
    );
    // Lambda copies each function's package while CloudFormation creates,
    // updates or rolls back the function.
    allow(["s3:GetObject", "s3:GetObjectVersion"], [lambdaCodeObjects]);
    allow(
      [
        "dynamodb:DescribeTable",
        "dynamodb:UpdateTable",
        "dynamodb:DescribeContinuousBackups",
        "dynamodb:UpdateContinuousBackups",
        // Read by CloudFormation's AWS::DynamoDB::Table handler.
        "dynamodb:DescribeContributorInsights",
        "dynamodb:DescribeKinesisStreamingDestination",
        "dynamodb:GetResourcePolicy",
        "dynamodb:DescribeTimeToLive",
        "dynamodb:UpdateTimeToLive",
        "dynamodb:ListTagsOfResource",
        "dynamodb:TagResource",
        "dynamodb:UntagResource",
      ],
      [appTables, table.tableArn],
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
        "logs:DeleteResourcePolicy",
        "ecs:DescribeTaskDefinition",
        "cloudwatch:DescribeAlarms",
      ],
      ["*"],
    );
    allow(
      [
        "cloudwatch:PutMetricAlarm",
        "cloudwatch:DeleteAlarms",
        "cloudwatch:TagResource",
        "cloudwatch:ListTagsForResource",
        "cloudwatch:UntagResource",
      ],
      [
        arn("cloudwatch", "alarm:MultiAgentReviewer-*"),
        ...lifecycleNames("cloudwatch", "alarm:"),
      ],
    );
    // Preserve the existing EC2 creation/tagging scope within this account and region.
    allow(
      ["ec2:CreateSecurityGroup", "ec2:CreateTags"],
      [arn("ec2", "security-group/*"), arn("ec2", "vpc/*")],
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ec2:AuthorizeSecurityGroupIngress",
          "ec2:RevokeSecurityGroupIngress",
          "ec2:AuthorizeSecurityGroupEgress",
          "ec2:RevokeSecurityGroupEgress",
          "ec2:DeleteSecurityGroup",
        ],
        resources: [arn("ec2", "security-group/*")],
        conditions: {
          StringLike: {
            "ec2:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    // Stack-tag updates also reach the rest of the application network, and
    // rule descriptions can change. Only resources CloudFormation already
    // tagged with the application stack match; security groups and the VPC
    // keep the unconditioned CreateTags above.
    const network = [
      arn("ec2", "subnet/*"),
      arn("ec2", "route-table/*"),
      arn("ec2", "internet-gateway/*"),
      arn("ec2", "vpc-endpoint/*"),
    ];
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: ["ec2:CreateTags"],
        resources: network,
        conditions: {
          StringLike: {
            "ec2:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "ec2:DeleteTags",
          "ec2:UpdateSecurityGroupRuleDescriptionsIngress",
          "ec2:UpdateSecurityGroupRuleDescriptionsEgress",
        ],
        resources: [
          arn("ec2", "security-group/*"),
          arn("ec2", "vpc/*"),
          ...network,
        ],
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
        "rds:ListTagsForResource",
      ],
      [
        arn("rds", "cluster:multiagentreviewer-*"),
        arn("rds", "db:multiagentreviewer-*"),
      ],
    );
    // The database's subnet group is only read and tagged.
    allow(
      [
        "rds:AddTagsToResource",
        "rds:RemoveTagsFromResource",
        "rds:ListTagsForResource",
      ],
      [arn("rds", "subgrp:multiagentreviewer-*")],
    );
    allow(
      ["elasticfilesystem:Describe*", "elasticfilesystem:ListTagsForResource"],
      [arn("elasticfilesystem", "file-system/*")],
    );
    deploymentRole.addToPolicy(
      new iam.PolicyStatement({
        actions: [
          "elasticfilesystem:TagResource",
          "elasticfilesystem:UntagResource",
          "elasticfilesystem:PutFileSystemPolicy",
          "elasticfilesystem:DeleteTags",
        ],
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
        resources: [arn("secretsmanager", "secret:*")],
        conditions: {
          StringEquals: {
            "aws:ResourceTag/aws:cloudformation:logical-id": secretIds(
              () => true,
            ),
          },
          StringLike: {
            "aws:ResourceTag/aws:cloudformation:stack-id": applicationStackArn,
          },
        },
      }),
    );
    // CloudFormation's AWS::KMS::Key handler reads these. The role cannot
    // change the key's policy, tags or state.
    const deploymentLegacyKeyPolicy = new iam.Policy(
      this,
      "DeploymentRoleLegacyKeyPolicy",
      {
        roles: [deploymentRole],
        statements: [
          new iam.PolicyStatement({
            actions: [
              "kms:GetKeyPolicy",
              "kms:GetKeyRotationStatus",
              "kms:ListResourceTags",
            ],
            resources: [key.keyArn],
          }),
        ],
      },
    );
    const deploymentLegacyKeyCfnPolicy = deploymentLegacyKeyPolicy.node
      .defaultChild as iam.CfnPolicy;
    deploymentLegacyKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Effect",
      cdk.Fn.conditionIf(hasLegacyRecoveryKey.logicalId, "Allow", "Deny"),
    );
    deploymentLegacyKeyCfnPolicy.addPropertyOverride(
      "PolicyDocument.Statement.0.Resource",
      cdk.Fn.conditionIf(
        hasLegacyRecoveryKey.logicalId,
        key.keyArn,
        nilKmsKeyArn,
      ),
    );
    worker.role.addToPolicy(
      new iam.PolicyStatement({
        actions: ["iam:PassRole"],
        resources: [
          deploymentRole.roleArn,
          arn("iam", "role/MultiAgentReviewer-AssetsDeploymentRole*"),
        ],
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
    const canonicalize = (value: unknown): unknown => {
      if (Array.isArray(value)) return value.map(canonicalize);
      if (value && typeof value === "object") {
        return Object.fromEntries(
          Object.entries(value as Record<string, unknown>)
            .filter(([, v]) => v !== undefined)
            .sort(([a], [b]) => a.localeCompare(b))
            .map(([k, v]) => [k, canonicalize(v)]),
        );
      }
      return value;
    };
    const versionMap = new Map(versions.map(({ f, version }) => [f, version]));
    cdk.Aspects.of(this).add({
      visit: (node) => {
        if (!(node instanceof lambda.CfnFunction)) return;
        const version = versionMap.get(node);
        if (!version) return;
        const resolved = this.resolve(
          (
            node as unknown as { _toCloudFormation(): unknown }
          )._toCloudFormation(),
        ) as {
          Resources?: Record<string, { Properties?: Record<string, unknown> }>;
        };
        const props =
          Object.values(resolved.Resources ?? {})[0]?.Properties ?? {};
        const config = canonicalize({
          Architectures: props.Architectures,
          Code: props.Code,
          Environment: props.Environment,
          Handler: props.Handler,
          LoggingConfig: props.LoggingConfig,
          MemorySize: props.MemorySize,
          PackageType: props.PackageType,
          Role: props.Role,
          Runtime: props.Runtime,
          Timeout: props.Timeout,
        });
        const cfgHash = createHash("sha256")
          .update(JSON.stringify(config))
          .digest("hex")
          .slice(0, 12);
        version.description = `${digest.valueAsString} ${logLevel} ${cfgHash} ${catalogURL.valueAsString}`;
      },
    });
    const rule = new events.Rule(this, "ReplaySchedule", {
      schedule: events.Schedule.rate(cdk.Duration.days(1)),
    });
    rule.addTarget(
      new targets.LambdaFunction(
        lambda.Function.fromFunctionAttributes(this, "ReplayScheduleTarget", {
          functionArn: replay.arn,
          sameEnvironment: true,
        }),
      ),
    );
    for (const child of this.node.findAll())
      if (
        child instanceof lambda.CfnPermission &&
        child.node.path.includes("ReplaySchedule")
      )
        child.addResourceDependency(replay.active);
    for (const [name, value] of Object.entries({
      cache: cache.bucketName,
      key: activeLifecycleKey,
      url: url.attrFunctionUrl,
      replay: replay.arn,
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
        key: activeLifecycleKey,
        vault: activeVaultName,
        machine: machine.attrArn,
        controllerDigest: digest.valueAsString,
        replay: replay.arn,
      }),
    });
    new cdk.CfnOutput(this, "LifecycleUrl", { value: url.attrFunctionUrl });
    new cdk.CfnOutput(this, "LifecycleTable", { value: table.tableName });
    new cdk.CfnOutput(this, "LifecycleCache", { value: cache.bucketName });
    const lifecycleKeyOutput = new cdk.CfnOutput(this, "LifecycleKey", {
      value: key.keyArn,
    });
    lifecycleKeyOutput.condition = hasLegacyRecoveryKey;

    new cloudwatch.Alarm(this, "AlarmWorkflowFailed", {
      metric: new cloudwatch.Metric({
        namespace: "AWS/States",
        metricName: "ExecutionsFailed",
        dimensionsMap: { StateMachineArn: machine.attrArn },
        period: cdk.Duration.minutes(5),
        statistic: "Sum",
      }),
      evaluationPeriods: 1,
      threshold: 1,
      comparisonOperator:
        cloudwatch.ComparisonOperator.GREATER_THAN_OR_EQUAL_TO_THRESHOLD,
      treatMissingData: cloudwatch.TreatMissingData.NOT_BREACHING,
    });
  }
}
