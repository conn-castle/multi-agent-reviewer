// Reviewable CloudFormation only. This generator never contacts AWS.
import { targets } from './package-release.mjs';
import { pathToFileURL } from 'node:url';
import { createRequire } from 'node:module';
const prettier = createRequire(new URL('../infrastructure/package.json', import.meta.url))('prettier');
export function publisherTemplate() {
 const account='555566667777';
 const repos=Object.fromEntries(targets.map((target,i)=>[`Repository${i}`,{Type:'AWS::ECR::PublicRepository',DeletionPolicy:'Retain',UpdateReplacePolicy:'Retain',Properties:{RepositoryName:`mar/${target}`}}]));
 return {
  AWSTemplateFormatVersion:'2010-09-09',
  Description:'MAR ECR Public publisher, account 555566667777, us-east-1. Review only; preserve all existing repositories. Requires existing GitHub OIDC provider.',
  Rules:{PublisherDestination:{Assertions:[{Assert:{'Fn::Equals':[{Ref:'AWS::AccountId'},account]},AssertDescription:'Use vendor account 555566667777 only'},{Assert:{'Fn::Equals':[{Ref:'AWS::Region'},'us-east-1']},AssertDescription:'ECR Public requires us-east-1'}]}},
  Resources:{...repos,PublisherRole:{Type:'AWS::IAM::Role',Properties:{RoleName:'MarECRPublicPublisher',MaxSessionDuration:3600,AssumeRolePolicyDocument:{Version:'2012-10-17',Statement:[{Effect:'Allow',Principal:{Federated:`arn:aws:iam::${account}:oidc-provider/token.actions.githubusercontent.com`},Action:'sts:AssumeRoleWithWebIdentity',Condition:{StringEquals:{'token.actions.githubusercontent.com:aud':'sts.amazonaws.com'},StringLike:{'token.actions.githubusercontent.com:sub':'repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v*'}}}]},Policies:[{PolicyName:'PublishExactRepositories',PolicyDocument:{Version:'2012-10-17',Statement:[
   {Effect:'Allow',Action:['ecr-public:GetAuthorizationToken','ecr-public:DescribeRegistries'],Resource:'*'},
   {Effect:'Allow',Action:'sts:GetServiceBearerToken',Resource:'*',Condition:{StringEquals:{'sts:AWSServiceName':'ecr-public.amazonaws.com'}}},
   {Effect:'Allow',Action:['ecr-public:DescribeRepositories','ecr-public:DescribeImages','ecr-public:BatchCheckLayerAvailability','ecr-public:InitiateLayerUpload','ecr-public:UploadLayerPart','ecr-public:CompleteLayerUpload','ecr-public:PutImage'],Resource:targets.map(target=>`arn:aws:ecr-public::${account}:repository/mar/${target}`)},
  ]}}]}}},
  Outputs:{PublisherRoleArn:{Value:{'Fn::GetAtt':['PublisherRole','Arn']}},AliasVerification:{Value:'Read DescribeRegistries in account 555566667777; configure its actual ACTIVE alias as MAR_ECR_PUBLIC_ALIAS. No alias is asserted by this template.'}},
 };
}
if (process.argv[1] && import.meta.url===pathToFileURL(process.argv[1]).href) process.stdout.write(await prettier.format(JSON.stringify(publisherTemplate()), { ...(await prettier.resolveConfig(new URL('../infrastructure/ecr-public-publisher.json', import.meta.url).pathname)), parser: 'json' }));
