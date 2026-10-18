import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

export function browserStarter() {
  const asset = name => fs.readFileSync(new URL(`../internal/browserinstall/assets/${name}`, import.meta.url), 'utf8');
  const ref = name => ({ Ref: name });
  const sub = expr => ({ 'Fn::Sub': expr });
  const get = (id, attr) => ({ 'Fn::GetAtt': [id, attr] });
  const installerName = 'MultiAgentReviewerInstaller';
  // Recovery preconditions: docs/browser-installation.md#aws-execution-and-recovery.
  const fields = {
    AdminID: ['GitHub administrator user ID', 'Set by MAR from the GitHub account you confirmed. This account controls your installation dashboard. Changing this value selects a different administrator.'],
    InstallationID: ['Installation identifier', 'Set by MAR to connect this installation to your saved setup. Leave unchanged.'],
    DownloadToken: ['Temporary download authorization', 'Valid for 8 hours after Continue to AWS. If it expires before downloads begin, first delete only a ROLLBACK_COMPLETE setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release), then open your saved installation in MAR and choose Retry installation. Keep a successful setup stack and separate application/storage stacks. Leave unchanged and keep private; this is not an AWS or provider credential.'],
    SetupToken: ['Temporary setup authorization', 'Valid for 24 hours from creation during AWS setup, before ContinueSetup becomes available. If it expires after initial AWS setup completes and caches the release, confirm no installation workflow is running, then renew access through the Workflow output and reopen ContinueSetup. If initial setup failed, inspect workflow/build logs; delete only a ROLLBACK_COMPLETE setup stack and choose Retry installation in your saved MAR installation for fresh download access. Existing configuration is retained. Leave unchanged and keep private; GitHub sign-in is still required.'],
    ReleaseID: ['Software release identifier', 'Identifies the exact software release selected by MAR. Leave unchanged.'],
    WorkerSHA256: ['Installer verification checksum', 'Verifies the downloaded installation program before AWS runs it. Leave unchanged.'],
    BundleSHA256: ['Release verification checksum', 'Verifies the downloaded software release before installation. Leave unchanged.'],
  };
  const parameters = Object.fromEntries(Object.entries(fields).map(([name, [, description]]) => [name, {
    Type: 'String',
    Description: description,
    ...(name.endsWith('Token') ? { AllowedPattern: '[A-Za-z0-9_-]{43}', ConstraintDescription: 'Use the temporary authorization supplied by MAR. Return to your saved installation to retry if it expired.' } : name==='InstallationID' ? { AllowedPattern: '[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}', ConstraintDescription: 'Keep the installation identifier supplied by MAR.' } : name==='AdminID' ? { AllowedPattern: '[1-9][0-9]{0,15}', ConstraintDescription: 'Use the numeric GitHub user ID from the administrator you confirmed in MAR.' } : { AllowedPattern: '[a-f0-9]{64}', ConstraintDescription: 'Keep the release verification value supplied by MAR.' }),
  }]));
  const environment = {
    MAR_INSTALLATION_ID: ref('InstallationID'), MAR_EXPECTED_ACCOUNT: ref('AWS::AccountId'), MAR_INITIAL_ADMIN_ID: ref('AdminID'),
    MAR_RELEASE_ID: ref('ReleaseID'), MAR_DOWNLOAD_TOKEN: ref('DownloadToken'), MAR_SETUP_TOKEN: ref('SetupToken'),
    MAR_WORKER_SHA256: ref('WorkerSHA256'), MAR_BUNDLE_SHA256: ref('BundleSHA256'), MAR_BROWSER_PHASE: 'bootstrap',
  };
  const buildspec = JSON.stringify({ version: '0.2', phases: { build: { commands: [
    'set +x', "python3 - <<'MAR_WORKER'\n"+asset('download-worker.py')+'\nMAR_WORKER',
  ] } } });
  const definition = {StartAt:'RunBuild',TimeoutSeconds:3000,States:{
    RunBuild:{Type:'Task',QueryLanguage:'JSONata',TimeoutSeconds:2880,Resource:'arn:aws:states:::codebuild:startBuild.sync',Arguments:{ProjectName:installerName,EnvironmentVariablesOverride:"{% $append($states.input.env, {'Name':'MAR_INSTALL_DEADLINE','Value':$fromMillis($toMillis($states.context.Execution.StartTime)+2760000),'Type':'PLAINTEXT'}) %}"},Output:'{% $states.input %}',Catch:[{ErrorEquals:['States.ALL'],Output:'{% $states.input %}',Next:'ChooseFailureReporter'}],Next:'ChooseSuccessReporter'},
    ChooseSuccessReporter:{Type:'Choice',Choices:[{Variable:'$.callback',IsPresent:true,Next:'ReportResult'}],Default:'BuildSucceeded'},
    ChooseFailureReporter:{Type:'Choice',Choices:[{Variable:'$.callback',IsPresent:true,Next:'ReportResult'}],Default:'BuildFailed'},
    ReportResult:{Type:'Task',TimeoutSeconds:36,Resource:'arn:aws:states:::lambda:invoke',Parameters:{FunctionName:'${ReporterArn}','Payload.$':'$.callback'},ResultPath:'$.reported',Retry:[{ErrorEquals:['States.ALL'],IntervalSeconds:2,MaxAttempts:2,BackoffRate:2}],Next:'CheckResult'},
    CheckResult:{Type:'Choice',Choices:[{Variable:'$.reported.Payload.Status',StringEquals:'SUCCESS',Next:'BuildSucceeded'}],Default:'BuildFailed'},
    BuildSucceeded:{Type:'Succeed'},
    BuildFailed:{Type:'Fail',Error:'InstallationBuildFailed',Cause:'Inspect the customer installation workflow and build logs.'},
  }};
  return {
    AWSTemplateFormatVersion: '2010-09-09',
    Description: 'Install Multi-Agent Reviewer in your AWS account. Review the GitHub administrator and AWS permissions before creating this setup stack. Installation downloads use temporary private authorization.',
    Parameters: parameters,
    Metadata: {
      'AWS::CloudFormation::Interface': {
        ParameterGroups: [
          { Label: { default: 'Installation administrator' }, Parameters: ['AdminID'] },
          { Label: { default: 'Prefilled installation details (leave unchanged)' }, Parameters: ['InstallationID', 'DownloadToken', 'SetupToken', 'ReleaseID', 'WorkerSHA256', 'BundleSHA256'] },
        ],
        ParameterLabels: Object.fromEntries(Object.entries(fields).map(([name, [label]]) => [name, { default: label }])),
      },
    },
    Resources: {
      InstallerRole: { Type: 'AWS::IAM::Role', DeletionPolicy: 'RetainExceptOnCreate', UpdateReplacePolicy: 'Retain', Properties: {
        AssumeRolePolicyDocument: { Version:'2012-10-17', Statement:[{ Effect:'Allow', Principal:{ Service:'codebuild.amazonaws.com' }, Action:'sts:AssumeRole' }] },
        Policies:[{ PolicyName:'CustomerInstallation',PolicyDocument:{ Version:'2012-10-17',Statement:[
          { Effect:'Allow',Action:['sts:GetCallerIdentity','lambda:GetAccountSettings','ecr:GetAuthorizationToken'],Resource:'*' },
          { Effect:'Allow',Action:['cloudformation:DescribeStacks','cloudformation:DescribeStackEvents','cloudformation:ListStackResources','cloudformation:GetTemplate','cloudformation:CreateStack','cloudformation:CreateChangeSet','cloudformation:DescribeChangeSet','cloudformation:ExecuteChangeSet','cloudformation:DeleteChangeSet','cloudformation:UpdateStack','cloudformation:TagResource'],Resource:['MarAssets','MultiAgentReviewer'].map(name=>sub(`arn:\${AWS::Partition}:cloudformation:\${AWS::Region}:\${AWS::AccountId}:stack/${name}/*`)) },
          { Effect:'Allow',Action:['iam:CreateRole','iam:DeleteRole','iam:GetRole','iam:TagRole','iam:UntagRole','iam:UpdateAssumeRolePolicy','iam:AttachRolePolicy','iam:DetachRolePolicy','iam:PutRolePolicy','iam:DeleteRolePolicy','iam:GetRolePolicy','iam:ListRolePolicies','iam:ListAttachedRolePolicies','iam:PassRole'],Resource:sub('arn:${AWS::Partition}:iam::${AWS::AccountId}:role/MultiAgentReviewer-*') },
          { Effect:'Allow',Action:['ssm:GetParameter','ssm:GetParameters','ssm:GetParametersByPath','ssm:PutParameter','ssm:DeleteParameter','ssm:AddTagsToResource','ssm:RemoveTagsFromResource','ssm:DescribeParameters'],Resource:sub('arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/*') },
          // Deployment creates heterogeneous resources with generated names.
          // Authority stays in this customer-owned, non-public build role.
          { Effect:'Allow',Action:['ecs:CreateCluster','ecs:DeleteCluster','ecs:DescribeClusters','ecs:UpdateCluster','ecs:UpdateClusterSettings','ecs:PutClusterCapacityProviders','ecs:RegisterTaskDefinition','ecs:DeregisterTaskDefinition','ecs:DeleteTaskDefinitions','ecs:DescribeTaskDefinition','ecs:TagResource','ecs:UntagResource','ecs:ListTagsForResource','ecs:ListTasks','ecs:DescribeTasks','ecs:StopTask','sqs:*','s3:*','ecr:*','ec2:*','elasticfilesystem:*','rds:*','secretsmanager:*','lambda:*','states:*','events:*','scheduler:*','dynamodb:*','logs:*','kms:DescribeKey','kms:CreateGrant','iam:CreateServiceLinkedRole'],Resource:'*' },
        ] } }],
      } },
      InstallerProject: { Type:'AWS::CodeBuild::Project',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        Name:installerName,Description:'Installs Multi-Agent Reviewer and resumes approved setup steps in your AWS account.',ServiceRole:get('InstallerRole','Arn'),ConcurrentBuildLimit:1,TimeoutInMinutes:50,QueuedTimeoutInMinutes:5,
        Artifacts:{Type:'NO_ARTIFACTS'},Source:{Type:'NO_SOURCE',BuildSpec:buildspec},
        Environment:{Type:'LINUX_CONTAINER',Image:'aws/codebuild/standard:7.0',ComputeType:'BUILD_GENERAL1_LARGE',PrivilegedMode:false,
          EnvironmentVariables:Object.entries(environment).map(([Name,Value])=>({Name,Value,Type:'PLAINTEXT'}))},
      } },
      ResponseRole:{Type:'AWS::IAM::Role',Properties:{AssumeRolePolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Principal:{Service:'lambda.amazonaws.com'},Action:'sts:AssumeRole'}]},ManagedPolicyArns:[sub('arn:${AWS::Partition}:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole')],Policies:[{PolicyName:'ReadVerifiedBootstrapResult',PolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Action:'ssm:GetParameter',Resource:sub('arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/setup/bootstrap-result/*')}]}}]}},
      FailureReporter:{Type:'AWS::Lambda::Function',Properties:{Runtime:'python3.13',Handler:'index.failure_handler',Role:get('ResponseRole','Arn'),Timeout:35,Code:{ZipFile:asset('start.py')}}},
      WorkflowRole: { Type:'AWS::IAM::Role',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        AssumeRolePolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Principal:{Service:'states.amazonaws.com'},Action:'sts:AssumeRole'}]},
        Policies:[{PolicyName:'RunInstallationBuild',PolicyDocument:{Version:'2012-10-17',Statement:[
          {Effect:'Allow',Action:'lambda:InvokeFunction',Resource:get('FailureReporter','Arn')},
          {Effect:'Allow',Action:['codebuild:StartBuild','codebuild:StopBuild','codebuild:BatchGetBuilds'],Resource:get('InstallerProject','Arn')},
          {Effect:'Allow',Action:['events:PutTargets','events:PutRule','events:DescribeRule'],Resource:sub('arn:${AWS::Partition}:events:${AWS::Region}:${AWS::AccountId}:rule/StepFunctionsGetEventForCodeBuildStartBuildRule')},
        ]}}],
      }},
      InstallWorkflow: {Type:'AWS::StepFunctions::StateMachine',DeletionPolicy:'RetainExceptOnCreate',UpdateReplacePolicy:'Retain',Properties:{
        StateMachineName:installerName,StateMachineType:'STANDARD',RoleArn:get('WorkflowRole','Arn'),
        DefinitionString:JSON.stringify(definition),DefinitionSubstitutions:{ReporterArn:get('FailureReporter','Arn')},
      }},
      StarterRole:{Type:'AWS::IAM::Role',Properties:{AssumeRolePolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Principal:{Service:'lambda.amazonaws.com'},Action:'sts:AssumeRole'}]},ManagedPolicyArns:[sub('arn:${AWS::Partition}:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole')],Policies:[{PolicyName:'StartApprovedInstallation',PolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Action:'states:StartExecution',Resource:get('InstallWorkflow','Arn')}]}}]}},
      Starter:{Type:'AWS::Lambda::Function',Properties:{Runtime:'python3.13',Handler:'index.handler',Role:get('StarterRole','Arn'),Timeout:60,Environment:{Variables:{MAR_INSTALL_WORKFLOW:ref('InstallWorkflow')}},Code:{ZipFile:asset('start.py')}}},
      Installation:{Type:'Custom::BrowserInstallation',Properties:{ServiceToken:get('Starter','Arn'),ServiceTimeout:3600,Release:ref('ReleaseID'),Administrator:ref('AdminID'),InstallationID:ref('InstallationID'),DownloadToken:ref('DownloadToken'),SetupToken:ref('SetupToken')}},
    },
    Outputs:{Workflow:{Description:'View installation progress or recover setup in the MultiAgentReviewerInstaller workflow.',Value:sub('https://${AWS::Region}.console.aws.amazon.com/states/home?region=${AWS::Region}')},ContinueSetup:{Description:'Open this link to connect GitHub, then sign in as the approved administrator. Setup access expires after 24 hours from creation during setup; after successful bootstrap, renew it through the Workflow output when no installation execution is running.',Value:get('Installation','SetupURL')},Builds:{Description:'View installation logs. Resume setup from your dashboard after correcting a failure.',Value:sub(`https://\${AWS::Region}.console.aws.amazon.com/codesuite/codebuild/projects/${installerName}/history?region=\${AWS::Region}`)}},
  };
}
if (process.argv[1] && import.meta.url===pathToFileURL(process.argv[1]).href) {
  const output=process.argv[2];if(!output)throw new Error('Supply a new output filename under .agent-layer/tmp');
  fs.writeFileSync(path.resolve(output),JSON.stringify(browserStarter()),{flag:'wx'});
}
