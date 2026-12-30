import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';
import { pathToFileURL } from 'node:url';

const platformLogging = createRequire(import.meta.url)('../infrastructure/lib/platform-logging.json');

function applyPlatformLogging(resources, level) {
  for (const resource of Object.values(resources)) {
    if (resource.Type === 'AWS::Lambda::Function') {
      resource.Properties.Environment ??= { Variables: {} };
      resource.Properties.Environment.Variables.MAR_LOG_LEVEL = level;
      resource.Properties.LoggingConfig = {
        ...resource.Properties.LoggingConfig,
        ...platformLogging.lambda,
      };
    } else if (resource.Type === 'AWS::CodeBuild::Project') {
      (resource.Properties.Environment.EnvironmentVariables ??= []).push({ Name: 'MAR_LOG_LEVEL', Value: level, Type: 'PLAINTEXT' });
    } else if (resource.Type === 'AWS::StepFunctions::StateMachine') {
      // A declared configuration is kept, and the packaging test, which
      // requires the shared setting on every state machine, then fails.
      resource.Properties.LoggingConfiguration ??= { ...platformLogging.stepFunctions };
    }
  }
}

export function browserStarter() {
  const asset = name => fs.readFileSync(new URL(`../internal/browserinstall/assets/${name}`, import.meta.url), 'utf8');
  const ref = name => ({ Ref: name });
  const sub = expr => ({ 'Fn::Sub': expr });
  const get = (id, attr) => ({ 'Fn::GetAtt': [id, attr] });
  const installerName = 'MultiAgentReviewerInstaller';
  // Recovery preconditions: docs/browser-installation.md#aws-execution-and-recovery.
  const fields = {
    AdminID: ['GitHub administrator user ID', 'Set by MAR from the GitHub account you confirmed. This account controls your installation dashboard. Changing this value selects a different administrator.'],
    ExpectedAWSAccount: ['Destination AWS account ID', 'The 12-digit AWS account selected in MAR. This installation must run in that account. MAR supports one installation per AWS account across all regions.'],
    InstallationID: ['Installation identifier', 'Set by MAR to connect this installation to your saved setup. Leave unchanged.'],
    DownloadToken: ['Temporary download authorization', 'Valid for 8 hours after Continue to AWS. If it expires, open ContinueSetup and Renew download access through your normal MAR sign-in. Resume the existing installation. Leave unchanged and keep private; this is not an AWS or provider credential.'],
    SetupToken: ['Temporary setup authorization', 'Valid for 24 hours from control creation. ContinueSetup is available before installation completes. If access expires, confirm no installation execution is running, renew setup access through the Workflow output, then reopen ContinueSetup. Download renewal is separate and does not extend setup access. Leave unchanged and keep private; GitHub sign-in is still required.'],
    ReleaseID: ['Software release identifier', 'Identifies the exact software release selected by MAR. Leave unchanged.'],
    WorkerSHA256: ['Installer verification checksum', 'Verifies the downloaded installation program before AWS runs it. Leave unchanged.'],
    ReleaseSHA256: ['Release verification checksum', 'Verifies the downloaded software release before installation. Leave unchanged.'],
  };
  const parameters = Object.fromEntries(Object.entries(fields).map(([name, [, description]]) => [name, {
    Type: 'String',
    Description: description,
    ...(name.endsWith('Token') ? { AllowedPattern: '[A-Za-z0-9_-]{43}', ConstraintDescription: 'Use the temporary authorization supplied by MAR. Return to your saved installation to retry if it expired.' } : name==='ExpectedAWSAccount' ? { AllowedPattern: '[0-9]{12}', ConstraintDescription: 'Use the 12-digit destination account ID selected in MAR.' } : name==='InstallationID' ? { AllowedPattern: '[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}', ConstraintDescription: 'Keep the installation identifier supplied by MAR.' } : name==='AdminID' ? { AllowedPattern: '[1-9][0-9]{0,15}', ConstraintDescription: 'Use the numeric GitHub user ID from the administrator you confirmed in MAR.' } : { AllowedPattern: '[a-f0-9]{64}', ConstraintDescription: 'Keep the release verification value supplied by MAR.' }),
  }]));
  parameters.LogLevel = { ...platformLogging.logLevel };
  const environment = {
    MAR_INSTALLATION_ID: ref('InstallationID'), MAR_EXPECTED_ACCOUNT: ref('ExpectedAWSAccount'), MAR_INITIAL_ADMIN_ID: ref('AdminID'),
    MAR_RELEASE_ID: ref('ReleaseID'), MAR_DOWNLOAD_TOKEN: ref('DownloadToken'), MAR_SETUP_TOKEN: ref('SetupToken'),
    MAR_INSTALL_CACHE_BUCKET: ref('InstallerCache'), MAR_WORKER_SHA256: ref('WorkerSHA256'), MAR_RELEASE_SHA256: ref('ReleaseSHA256'), MAR_BROWSER_PHASE: 'bootstrap',
  };
  const buildspec = JSON.stringify({ version: '0.2', phases: { build: { commands: [
    'set +x', "python3 - <<'MAR_WORKER'\n"+asset('app-logging.py')+'\n'+asset('download-worker.py')+'\nMAR_WORKER',
  ] } } });
  const lambdaRetry = [{ ErrorEquals: ['Lambda.ClientExecutionTimeoutException', 'Lambda.ServiceException', 'Lambda.AWSLambdaException', 'Lambda.SdkClientException', 'Lambda.TooManyRequestsException'], IntervalSeconds: 2, BackoffRate: 2, MaxAttempts: 3, MaxDelaySeconds: 8 }];
  const lambdaTask = (operation, next, extra = {}) => ({ Type: 'Task', Resource: 'arn:aws:states:::lambda:invoke', TimeoutSeconds: 55, Retry: lambdaRetry,
    Parameters: { FunctionName: '${ControlArn}', Payload: { operation, 'state.$': '$' } }, OutputPath: '$.Payload', Next: next, ...extra });
  const definition = { StartAt: 'Prepare', TimeoutSeconds: 32400, States: {
    Prepare: { Type: 'Task', Resource: 'arn:aws:states:::lambda:invoke', TimeoutSeconds: 55, Retry: lambdaRetry,
      Parameters: { FunctionName: '${ControlArn}', Payload: { operation: 'prepare', 'input.$': '$', 'execution.$': '$$.Execution.Id' } }, OutputPath: '$.Payload', Next: 'ChoosePhase' },
    ChoosePhase: { Type: 'Choice', Choices: [{ Variable: '$.phase', StringEquals: 'bootstrap', Next: 'VerifyAdministrator' }], Default: 'RunBuild' },
    VerifyAdministrator: lambdaTask('verify', 'VerificationResult'),
    VerificationResult: { Type: 'Choice', Choices: [
      { Variable: '$.verification.status', StringEquals: 'ready', Next: 'RunBuild' },
      { Variable: '$.verification.status', StringEquals: 'waiting', Next: 'WaitForProfile' },
    ], Default: 'InstallationPaused' },
    WaitForProfile: { Type: 'Wait', TimestampPath: '$.verification.retry_at', Next: 'VerifyAdministrator' },
    RunBuild: { Type: 'Task', QueryLanguage: 'JSONata', TimeoutSeconds: 2880, Resource: 'arn:aws:states:::codebuild:startBuild.sync',
      Arguments: { ProjectName: installerName, EnvironmentVariablesOverride: "{% $append($states.input.env, {'Name':'MAR_INSTALL_DEADLINE','Value':$fromMillis($toMillis($states.context.State.EnteredTime)+2760000),'Type':'PLAINTEXT'}) %}" },
      Output: '{% $states.input %}', Catch: [{ ErrorEquals: ['States.ALL'], Output: "{% $merge([$states.input, {'build_error': $states.errorOutput.Error in ['CodeBuild.AccountLimitExceededException','CodeBuild.ResourceNotFoundException','CodeBuild.InvalidInputException','CodeBuild.AWSCodeBuildException','CodeBuild.AccessDeniedException','States.Timeout','States.TaskFailed'] ? $states.errorOutput.Error : 'BuildStartFailed'}]) %}", Next: 'BuildFailure' }], Next: 'VerifyOutcome' },
    VerifyOutcome: lambdaTask('outcome', 'OutcomeResult'),
    OutcomeResult: { Type: 'Choice', Choices: [{ Variable: '$.status', StringEquals: 'ready', Next: 'BuildSucceeded' }], Default: 'InstallationPaused' },
    BuildFailure: lambdaTask('failure', 'InstallationPaused'),
    BuildSucceeded: { Type: 'Succeed' },
    InstallationPaused: { Type: 'Fail', Error: 'InstallationPaused', Cause: 'Installation is paused. Open ContinueSetup for actionable progress and Resume. Existing AWS work is retained.' },
  }};
  const machineArn = sub('arn:${AWS::Partition}:states:${AWS::Region}:${AWS::AccountId}:stateMachine:MultiAgentReviewerInstaller');
  const executionArn = sub('arn:${AWS::Partition}:states:${AWS::Region}:${AWS::AccountId}:execution:MultiAgentReviewerInstaller:*');
  const controlEnvironment = { MAR_EXPECTED_ACCOUNT: ref('ExpectedAWSAccount'), MAR_INSTALL_WORKFLOW: machineArn, MAR_INSTALLATION_ID: ref('InstallationID'), MAR_RELEASE_ID: ref('ReleaseID'), MAR_INITIAL_ADMIN_ID: ref('AdminID'), MAR_SETUP_TOKEN: ref('SetupToken'), MAR_DOWNLOAD_TOKEN: ref('DownloadToken') };
  const { MAR_DOWNLOAD_TOKEN: _downloadToken, ...progressEnvironment } = controlEnvironment;
  const { MAR_SETUP_TOKEN: _setupToken, ...taskEnvironment } = controlEnvironment;
  const setupArn = key => sub(`arn:\${AWS::Partition}:ssm:\${AWS::Region}:\${AWS::AccountId}:parameter/multi-agent-reviewer/setup/${key}`);
  const lambdaRole = (statements, roleName) => ({ Type: 'AWS::IAM::Role', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: {
    ...(roleName ? { RoleName: roleName } : {}),
    AssumeRolePolicyDocument: { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Principal: { Service: 'lambda.amazonaws.com' }, Action: 'sts:AssumeRole' }] },
    ManagedPolicyArns: [sub('arn:${AWS::Partition}:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole')],
    Policies: [{ PolicyName: 'InstallerControls', PolicyDocument: { Version: '2012-10-17', Statement: statements } }],
  }});
  const code = name => {
    const source = asset('app-logging.py') + '\n' + asset('control.py') + '\n' + asset(name);
    if (name === 'status.py') {
      const reasons = JSON.parse(fs.readFileSync(new URL('../internal/branding/assets/installation-failures.json', import.meta.url), 'utf8'));
      return 'PUBLIC_FAILURE_REASONS = set(' + JSON.stringify(Object.keys(reasons)) + ')\n' + source;
    }
    if (name !== 'progress.py') return source;
    const shared = fs.readFileSync(new URL('../internal/branding/assets/journey.css', import.meta.url), 'utf8');
    const progress = fs.readFileSync(new URL('../internal/branding/assets/progress.css', import.meta.url), 'utf8');
    const wizard = fs.readFileSync(new URL('../internal/branding/assets/wizard.css', import.meta.url), 'utf8');
    const setup = fs.readFileSync(new URL('../internal/githubonboarding/setup.css', import.meta.url), 'utf8');
    // This control page must work before any dashboard/font endpoint exists.
    const css = [shared, progress, wizard, setup].join('\n').replace(/@font-face\s*\{[^}]*\}/g, '');
    const logo = fs.readFileSync(new URL('../internal/branding/assets/logo.svg', import.meta.url));
    return 'JOURNEY_CSS = ' + JSON.stringify(css) + '\nJOURNEY_LOGO = ' + JSON.stringify('data:image/svg+xml;base64,' + logo.toString('base64')) + '\n' + source;
  };

  const template = {
    AWSTemplateFormatVersion: '2010-09-09',
    Description: 'Install Multi-Agent Reviewer in your AWS account. Review the GitHub administrator and AWS permissions before creating this setup stack. Installation downloads use temporary private authorization.',
    Parameters: parameters,
    Rules: { DestinationAccount: { Assertions: [{ Assert: { 'Fn::Equals': [ref('ExpectedAWSAccount'), ref('AWS::AccountId')] }, AssertDescription: 'Switch AWS sign-in to the destination account selected in MAR. No installation resources have been created.' }] } },
    Metadata: {
      'AWS::CloudFormation::Interface': {
        ParameterGroups: [
          { Label: { default: 'Installation administrator' }, Parameters: ['AdminID'] },
          { Label: { default: 'Application logging' }, Parameters: ['LogLevel'] },
          { Label: { default: 'Prefilled installation details (leave unchanged)' }, Parameters: ['ExpectedAWSAccount', 'InstallationID', 'DownloadToken', 'SetupToken', 'ReleaseID', 'WorkerSHA256', 'ReleaseSHA256'] },
        ],
        ParameterLabels: {
          ...Object.fromEntries(Object.entries(fields).map(([name, [label]]) => [name, { default: label }])),
          LogLevel: { default: 'Application log level' },
        },
      },
    },
    Resources: {
      InstallerCache: { Type: 'AWS::S3::Bucket', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: {
        PublicAccessBlockConfiguration: { BlockPublicAcls: true, BlockPublicPolicy: true, IgnorePublicAcls: true, RestrictPublicBuckets: true },
        OwnershipControls: { Rules: [{ ObjectOwnership: 'BucketOwnerEnforced' }] },
        BucketEncryption: { ServerSideEncryptionConfiguration: [{ ServerSideEncryptionByDefault: { SSEAlgorithm: 'AES256' } }] },
        LifecycleConfiguration: { Rules: [{ Id: 'ExpireInstallerCache', Prefix: '', Status: 'Enabled', ExpirationInDays: 30 }] },
      } },
      InstallerRole: { Type: 'AWS::IAM::Role', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: {
        // IAM role names are account-global: another region or MAR account cannot
        // create a second new installer. Keep this role with the existing setup.
        RoleName: 'MultiAgentReviewerInstallation',
        Description: 'Account-wide MAR installation role. One installation per AWS account across all regions. Continue or repair the existing setup instead of creating another.',
        AssumeRolePolicyDocument: { Version:'2012-10-17', Statement:[{ Effect:'Allow', Principal:{ Service:'codebuild.amazonaws.com' }, Action:'sts:AssumeRole' }] },
        Policies:[{ PolicyName:'CustomerInstallation',PolicyDocument:{ Version:'2012-10-17',Statement:[
          { Effect:'Allow',Action:['sts:GetCallerIdentity','lambda:GetAccountSettings','ecr:GetAuthorizationToken','ecr-public:GetAuthorizationToken','cloudwatch:DescribeAlarms'],Resource:'*' },
          { Effect:'Allow',Action:'sts:GetServiceBearerToken',Resource:'*' },
          { Effect:'Allow',Action:['cloudformation:DescribeStacks','cloudformation:DescribeStackEvents','cloudformation:ListStackResources','cloudformation:GetTemplate','cloudformation:CreateStack','cloudformation:CreateChangeSet','cloudformation:DescribeChangeSet','cloudformation:ExecuteChangeSet','cloudformation:DeleteChangeSet','cloudformation:UpdateStack','cloudformation:TagResource'],Resource:['MarAssets','MultiAgentReviewer','MultiAgentReviewerLifecycle'].map(name=>sub(`arn:\${AWS::Partition}:cloudformation:\${AWS::Region}:\${AWS::AccountId}:stack/${name}/*`)) },
          { Effect:'Allow',Action:['iam:CreateRole','iam:DeleteRole','iam:GetRole','iam:TagRole','iam:UntagRole','iam:UpdateRole','iam:UpdateRoleDescription','iam:UpdateAssumeRolePolicy','iam:AttachRolePolicy','iam:DetachRolePolicy','iam:PutRolePolicy','iam:DeleteRolePolicy','iam:GetRolePolicy','iam:ListRolePolicies','iam:ListAttachedRolePolicies','iam:ListRoleTags','iam:PassRole'],Resource:['MarAssets-*','MultiAgentReviewer-*','MultiAgentReviewerLifecycle-*','MultiAgentReviewerLifecyc-*'].map(name=>sub(`arn:\${AWS::Partition}:iam::\${AWS::AccountId}:role/${name}`)) },
          { Effect:'Allow',Action:'iam:DeleteRolePolicy',Resource:sub('arn:${AWS::Partition}:iam::${AWS::AccountId}:role/MultiAgentReviewerInstallation') },
          // IAM wildcards also match path separators; exclude nested MAR roles/policies.
          { Effect:'Deny',Action:'iam:*',Resource:['role/MarAssets-*/*','role/MultiAgentReviewer*/*','policy/MultiAgentReviewer*/*'].map(resource=>sub(`arn:\${AWS::Partition}:iam::\${AWS::AccountId}:${resource}`)) },
          // CloudFormation names the stack's managed policies (CDK overflow
          // policies) MultiAgentReviewer-<logical ID>-<suffix>.
          { Effect:'Allow',Action:['iam:CreatePolicy','iam:DeletePolicy','iam:GetPolicy','iam:GetPolicyVersion','iam:ListPolicyVersions','iam:CreatePolicyVersion','iam:DeletePolicyVersion','iam:ListEntitiesForPolicy'],Resource:['MultiAgentReviewer-*','MultiAgentReviewerLifecycle-*'].map(name=>sub(`arn:\${AWS::Partition}:iam::\${AWS::AccountId}:policy/${name}`)) },
          { Effect:'Allow',Action:['ssm:GetParameter','ssm:GetParameters','ssm:GetParametersByPath','ssm:PutParameter','ssm:DeleteParameter','ssm:AddTagsToResource','ssm:RemoveTagsFromResource','ssm:ListTagsForResource','ssm:DescribeParameters'],Resource:sub('arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/*') },
          { Effect:'Allow',Action:['cloudwatch:PutMetricAlarm','cloudwatch:DeleteAlarms','cloudwatch:TagResource','cloudwatch:ListTagsForResource','cloudwatch:UntagResource'],Resource:['MultiAgentReviewer-*','MultiAgentReviewerLifecycle-*','MultiAgentReviewerLifecyc-*'].map(name=>sub(`arn:\${AWS::Partition}:cloudwatch:\${AWS::Region}:\${AWS::AccountId}:alarm:${name}`)) },
          // Deployment creates heterogeneous resources with generated names.
          // Authority stays in this customer-owned, non-public build role.
          { Effect:'Allow',Action:['ecs:CreateCluster','ecs:DeleteCluster','ecs:DescribeClusters','ecs:UpdateCluster','ecs:UpdateClusterSettings','ecs:PutClusterCapacityProviders','ecs:RegisterTaskDefinition','ecs:DeregisterTaskDefinition','ecs:DeleteTaskDefinitions','ecs:DescribeTaskDefinition','ecs:TagResource','ecs:UntagResource','ecs:ListTagsForResource','ecs:ListTasks','ecs:DescribeTasks','ecs:StopTask','sqs:*','s3:*','ecr:*','ec2:*','elasticfilesystem:*','rds:*','secretsmanager:*','lambda:*','states:*','events:*','scheduler:*','dynamodb:*','logs:*','kms:DescribeKey','kms:CreateGrant','kms:RetireGrant','kms:CreateKey','kms:PutKeyPolicy','kms:GetKeyPolicy','kms:GetKeyRotationStatus','kms:ListResourceTags','kms:TagResource','kms:EnableKeyRotation','kms:Encrypt','kms:Decrypt','kms:GenerateDataKey','backup-storage:Mount','backup-storage:MountCapsule','backup:CreateBackupVault','backup:DescribeBackupVault','backup:GetBackupVaultAccessPolicy','backup:GetBackupVaultNotifications','backup:PutBackupVaultAccessPolicy','backup:TagResource','backup:UntagResource','backup:ListTags','backup:CreateBackupPlan','backup:UpdateBackupPlan','backup:DeleteBackupPlan','backup:GetBackupPlan','backup:CreateBackupSelection','backup:DeleteBackupSelection','backup:GetBackupSelection','codebuild:CreateProject','codebuild:UpdateProject','codebuild:BatchGetProjects','codebuild:DeleteProject','iam:CreateServiceLinkedRole'],Resource:'*' },
        ] } }],
      } },
      InstallerProject: { Type:'AWS::CodeBuild::Project',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        Name:installerName,Description:'Installs Multi-Agent Reviewer and resumes approved setup steps in your AWS account.',ServiceRole:get('InstallerRole','Arn'),ConcurrentBuildLimit:1,TimeoutInMinutes:50,QueuedTimeoutInMinutes:5,
        Artifacts:{Type:'NO_ARTIFACTS'},Source:{Type:'NO_SOURCE',BuildSpec:buildspec},
        Environment:{Type:'LINUX_CONTAINER',Image:'aws/codebuild/standard:7.0',ComputeType:'BUILD_GENERAL1_LARGE',PrivilegedMode:false,
          EnvironmentVariables:Object.entries(environment).map(([Name,Value])=>({Name,Value,Type:'PLAINTEXT'}))},
      } },
      StatusRole: lambdaRole([
        { Effect: 'Allow', Action: 'ssm:GetParameter', Resource: ['control', 'progress', 'download-authorization', 'status-delivery', 'bootstrap-outcome'].map(setupArn) },
        { Effect: 'Allow', Action: 'ssm:PutParameter', Resource: setupArn('status-delivery') },
        { Effect: 'Allow', Action: 'events:DisableRule', Resource: sub('arn:${AWS::Partition}:events:${AWS::Region}:${AWS::AccountId}:rule/MultiAgentReviewerInstallationStatus') },
      ]),
      StatusReporter: { Type: 'AWS::Lambda::Function', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { Runtime: 'python3.13', Handler: 'index.handler', Role: get('StatusRole','Arn'), Timeout: 70, Environment: { Variables: { MAR_INSTALLATION_ID: ref('InstallationID'), MAR_RELEASE_ID: ref('ReleaseID'), MAR_INITIAL_ADMIN_ID: ref('AdminID'), MAR_DOWNLOAD_TOKEN: ref('DownloadToken'), MAR_STATUS_RULE: 'MultiAgentReviewerInstallationStatus' } }, Code: { ZipFile: code('status.py') } } },
      StatusSchedule: { Type: 'AWS::Events::Rule', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { Name: 'MultiAgentReviewerInstallationStatus', Description: 'Deliver limited installation progress to MAR until AWS installation completes.', ScheduleExpression: 'rate(1 minute)', State: 'ENABLED', Targets: [{ Id: 'InstallationStatus', Arn: get('StatusReporter','Arn') }] } },
      // A failed scheduled run is retried by the next minute's run; Lambda's
      // asynchronous retries would only stack overlapping reporters.
      StatusInvokeConfig: { Type: 'AWS::Lambda::EventInvokeConfig', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { FunctionName: ref('StatusReporter'), Qualifier: '$LATEST', MaximumRetryAttempts: 0, MaximumEventAgeInSeconds: 60 } },
      StatusPermission: { Type: 'AWS::Lambda::Permission', Properties: { Action: 'lambda:InvokeFunction', FunctionName: ref('StatusReporter'), Principal: 'events.amazonaws.com', SourceArn: get('StatusSchedule','Arn') } },
      ControlRole: lambdaRole([
        { Effect: 'Allow', Action: ['ssm:GetParameter', 'ssm:PutParameter'], Resource: sub('arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/license/setup-link/${InstallationID}') },
        { Effect: 'Allow', Action: 'ssm:GetParameter', Resource: ['control', 'identity', 'attempt', 'progress', 'download-authorization', 'bootstrap-outcome'].map(setupArn) },
        { Effect: 'Allow', Action: 'ssm:PutParameter', Resource: ['identity', 'attempt', 'progress', 'download-authorization', 'setup-renewal-execution'].map(setupArn) },
        { Effect: 'Allow', Action: 'cloudformation:DescribeStacks', Resource: sub('arn:${AWS::Partition}:cloudformation:${AWS::Region}:${AWS::AccountId}:stack/MultiAgentReviewer/*') },
      ], 'MultiAgentReviewerInstallerControl'),
      ControlTask: { Type: 'AWS::Lambda::Function', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { Runtime: 'python3.13', Handler: 'index.handler', Role: get('ControlRole', 'Arn'), Timeout: 50, Environment: { Variables: taskEnvironment }, Code: { ZipFile: code('preflight.py') } } },
      ProgressRole: lambdaRole([
        { Effect: 'Allow', Action: 'ssm:GetParameter', Resource: ['control', 'attempt', 'progress', 'bootstrap-outcome', 'setup-renewal-execution', 'renewal/*'].map(setupArn) },
        { Effect: 'Allow', Action: 'ssm:PutParameter', Resource: ['renewal/*', 'download-authorization'].map(setupArn) },
        { Effect: 'Allow', Action: 'states:StartExecution', Resource: machineArn },
        { Effect: 'Allow', Action: 'states:DescribeExecution', Resource: executionArn },
      ]),
      Progress: { Type: 'AWS::Lambda::Function', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { Runtime: 'python3.13', Handler: 'index.handler', Role: get('ProgressRole', 'Arn'), Timeout: 50, Environment: { Variables: progressEnvironment }, Code: { ZipFile: code('progress.py') } } },
      ProgressURL: { Type: 'AWS::Lambda::Url', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { TargetFunctionArn: get('Progress', 'Arn'), AuthType: 'NONE' } },
      ProgressURLPermission: { Type: 'AWS::Lambda::Permission', Properties: { Action: 'lambda:InvokeFunctionUrl', FunctionName: ref('Progress'), Principal: '*', FunctionUrlAuthType: 'NONE' } },
      ProgressInvokePermission: { Type: 'AWS::Lambda::Permission', Properties: { Action: 'lambda:InvokeFunction', FunctionName: ref('Progress'), Principal: '*', InvokedViaFunctionUrl: true } },
      WorkflowRole: { Type:'AWS::IAM::Role',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        AssumeRolePolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Principal:{Service:'states.amazonaws.com'},Action:'sts:AssumeRole'}]},
        Policies:[{PolicyName:'RunInstallationBuild',PolicyDocument:{Version:'2012-10-17',Statement:[
          {Effect:'Allow',Action:'lambda:InvokeFunction',Resource:get('ControlTask','Arn')},
          {Effect:'Allow',Action:['codebuild:StartBuild','codebuild:StopBuild','codebuild:BatchGetBuilds'],Resource:get('InstallerProject','Arn')},
          {Effect:'Allow',Action:['events:PutTargets','events:PutRule','events:DescribeRule'],Resource:sub('arn:${AWS::Partition}:events:${AWS::Region}:${AWS::AccountId}:rule/StepFunctionsGetEventForCodeBuildStartBuildRule')},
        ]}}],
      }},
      InstallWorkflow: {Type:'AWS::StepFunctions::StateMachine',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        StateMachineName:installerName,StateMachineType:'STANDARD',RoleArn:get('WorkflowRole','Arn'),
        DefinitionString:JSON.stringify(definition),DefinitionSubstitutions:{ControlArn:get('ControlTask','Arn')},
      }},
      StarterRole: lambdaRole([
        { Effect: 'Allow', Action: 'ec2:DescribeRegions', Resource: '*' },
        { Effect: 'Allow', Action: 'cloudformation:DescribeStacks', Resource: ['MultiAgentReviewer','MultiAgentReviewerSetup'].map(name=>sub(`arn:\${AWS::Partition}:cloudformation:*:\${AWS::AccountId}:stack/${name}/*`)) },
        { Effect: 'Allow', Action: 'states:StartExecution', Resource: machineArn },
        { Effect: 'Allow', Action: 'states:DescribeExecution', Resource: executionArn },
        { Effect: 'Allow', Action: 'ssm:GetParameter', Resource: ['control', 'attempt', 'progress', 'workflow', 'download-authorization', 'identity', 'cache', 'execution', 'build', 'selection', 'bootstrap-outcome', 'github-connected', 'complete', 'setup-renewal-execution'].map(setupArn) },
        { Effect: 'Allow', Action: 'ssm:PutParameter', Resource: ['control', 'attempt', 'progress', 'workflow', 'download-authorization'].map(setupArn) },
        { Effect: 'Allow', Action: 'cloudformation:DescribeStacks', Resource: ['MultiAgentReviewer','MarAssets'].map(name=>sub(`arn:\${AWS::Partition}:cloudformation:\${AWS::Region}:\${AWS::AccountId}:stack/${name}/*`)) },
      ]),
      // Account-wide regional inspection can retry several slow AWS endpoints.
      // Leave time to send CloudFormation a failure before its service deadline.
      Starter: { Type: 'AWS::Lambda::Function', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: { Runtime: 'python3.13', Handler: 'index.handler', Role: get('StarterRole','Arn'), Timeout: 300, Environment: { Variables: { ...controlEnvironment, MAR_PROGRESS_URL: get('ProgressURL','FunctionUrl') } }, Code: { ZipFile: code('start.py') } } },
      Installation: { Type: 'Custom::BrowserInstallation', DependsOn: ['InstallerCache', 'InstallerProject', 'ControlTask', 'ProgressURL', 'ProgressURLPermission', 'ProgressInvokePermission', 'InstallWorkflow'], Properties: { ServiceToken: get('Starter','Arn'), ServiceTimeout: 600, Release: ref('ReleaseID'), Administrator: ref('AdminID'), InstallationID: ref('InstallationID'), DownloadToken: ref('DownloadToken'), SetupToken: ref('SetupToken'), WorkerSHA256: ref('WorkerSHA256'), ReleaseSHA256: ref('ReleaseSHA256') } },
    },
    Outputs:{Workflow:{Description:'View installation progress or recover setup in the MultiAgentReviewerInstaller workflow.',Value:sub('https://${AWS::Region}.console.aws.amazon.com/states/home?region=${AWS::Region}')},ContinueSetup:{Description:'Open protected installation progress, wait or resume safely, and continue to GitHub when dashboard endpoints are verified. Controls ready does not mean MAR is installed. Setup access lasts 24 hours.',Value:get('Installation','SetupURL')},Builds:{Description:'View installation logs. Resume setup from your dashboard after correcting a failure.',Value:sub(`https://\${AWS::Region}.console.aws.amazon.com/codesuite/codebuild/projects/${installerName}/history?region=\${AWS::Region}`)}},
  };
  applyPlatformLogging(template.Resources, ref('LogLevel'));
  return template;
}
if (process.argv[1] && import.meta.url===pathToFileURL(process.argv[1]).href) {
  const output=process.argv[2];if(!output)throw new Error('Supply a new output filename');
  fs.writeFileSync(path.resolve(output),JSON.stringify(browserStarter()),{flag:'wx'});
}
