// Reviewable CloudFormation only. This generator never contacts AWS.
import { targets } from "./package-release.mjs";
import { pathToFileURL } from "node:url";
import { createRequire } from "node:module";
const prettier = createRequire(
  new URL("../infrastructure/package.json", import.meta.url),
)("prettier");
export function publisherTemplate() {
  const account = "555566667777";
  const repos = Object.fromEntries(
    targets.map((target, i) => [
      `Repository${i}`,
      {
        Type: "AWS::ECR::PublicRepository",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: { RepositoryName: `mar/${target}` },
      },
    ]),
  );
  return {
    AWSTemplateFormatVersion: "2010-09-09",
    Description:
      "MAR vendor publisher: retained repositories and private immutable artifacts behind CloudFront OAC. Contains no release images.",
    Rules: {
      PublisherDestination: {
        Assertions: [
          {
            Assert: { "Fn::Equals": [{ Ref: "AWS::AccountId" }, account] },
            AssertDescription: "Use vendor account 555566667777 only",
          },
          {
            Assert: { "Fn::Equals": [{ Ref: "AWS::Region" }, "us-east-1"] },
            AssertDescription: "ECR Public requires us-east-1",
          },
        ],
      },
    },
    Resources: {
      ...repos,
      PublisherRole: {
        Type: "AWS::IAM::Role",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          RoleName: "MarECRPublicPublisher",
          MaxSessionDuration: 3600,
          AssumeRolePolicyDocument: {
            Version: "2012-10-17",
            Statement: [
              {
                Effect: "Allow",
                Principal: { Federated: { Ref: "GitHubOIDC" } },
                Action: "sts:AssumeRoleWithWebIdentity",
                Condition: {
                  StringEquals: {
                    "token.actions.githubusercontent.com:aud":
                      "sts.amazonaws.com",
                  },
                  StringLike: {
                    "token.actions.githubusercontent.com:sub":
                      "repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v*",
                  },
                },
              },
            ],
          },
          Policies: [
            {
              PolicyName: "PublishExactRepositories",
              PolicyDocument: {
                Version: "2012-10-17",
                Statement: [
                  {
                    Effect: "Allow",
                    Action: [
                      "ecr-public:GetAuthorizationToken",
                      "ecr-public:DescribeRegistries",
                    ],
                    Resource: "*",
                  },
                  {
                    Effect: "Allow",
                    Action: "sts:GetServiceBearerToken",
                    Resource: "*",
                    Condition: {
                      StringEquals: {
                        "sts:AWSServiceName": "ecr-public.amazonaws.com",
                      },
                    },
                  },
                  {
                    Effect: "Allow",
                    Action: [
                      "ecr-public:DescribeRepositories",
                      "ecr-public:DescribeImages",
                      "ecr-public:BatchCheckLayerAvailability",
                      "ecr-public:InitiateLayerUpload",
                      "ecr-public:UploadLayerPart",
                      "ecr-public:CompleteLayerUpload",
                      "ecr-public:PutImage",
                    ],
                    Resource: targets.map(
                      (target) =>
                        `arn:aws:ecr-public::${account}:repository/mar/${target}`,
                    ),
                  },
                ],
              },
            },
            {
              PolicyName: "PublishOriginalArtifacts",
              PolicyDocument: {
                Version: "2012-10-17",
                Statement: [
                  {
                    Effect: "Allow",
                    Action: "cloudformation:DescribeStacks",
                    Resource: `arn:aws:cloudformation:us-east-1:${account}:stack/mar-ecr-public-publisher/*`,
                  },
                  {
                    Effect: "Allow",
                    Action: ["s3:PutObject", "s3:GetObject"],
                    Resource: [
                      { "Fn::Sub": "${ArtifactBucket.Arn}/releases/*" },
                    ],
                  },
                ],
              },
            },
          ],
        },
      },
      GitHubOIDC: {
        Type: "AWS::IAM::OIDCProvider",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          Url: "https://token.actions.githubusercontent.com",
          ClientIdList: ["sts.amazonaws.com"],
        },
      },
      ArtifactBucket: {
        Type: "AWS::S3::Bucket",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          VersioningConfiguration: { Status: "Enabled" },
          OwnershipControls: {
            Rules: [{ ObjectOwnership: "BucketOwnerEnforced" }],
          },
          PublicAccessBlockConfiguration: {
            BlockPublicAcls: true,
            IgnorePublicAcls: true,
            BlockPublicPolicy: true,
            RestrictPublicBuckets: true,
          },
          BucketEncryption: {
            ServerSideEncryptionConfiguration: [
              { ServerSideEncryptionByDefault: { SSEAlgorithm: "AES256" } },
            ],
          },
        },
      },
      ArtifactOAC: {
        Type: "AWS::CloudFront::OriginAccessControl",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          OriginAccessControlConfig: {
            Name: { "Fn::Sub": "${AWS::StackName}-artifacts" },
            OriginAccessControlOriginType: "s3",
            SigningBehavior: "always",
            SigningProtocol: "sigv4",
          },
        },
      },
      ArtifactDistribution: {
        Type: "AWS::CloudFront::Distribution",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          DistributionConfig: {
            Enabled: true,
            Origins: [
              {
                Id: "artifacts",
                DomainName: {
                  "Fn::GetAtt": ["ArtifactBucket", "RegionalDomainName"],
                },
                OriginAccessControlId: { Ref: "ArtifactOAC" },
                S3OriginConfig: { OriginAccessIdentity: "" },
              },
            ],
            DefaultCacheBehavior: {
              TargetOriginId: "artifacts",
              ViewerProtocolPolicy: "https-only",
              AllowedMethods: ["GET", "HEAD"],
              CachedMethods: ["GET", "HEAD"],
              Compress: false,
              CachePolicyId: "b2884449-e4de-46a7-ac36-70bc7f1ddd6d",
            },
            ViewerCertificate: { CloudFrontDefaultCertificate: true },
            CustomErrorResponses: [403, 404].map((ErrorCode) => ({
              ErrorCode,
              ErrorCachingMinTTL: 0,
            })),
          },
        },
      },
      ArtifactBucketPolicy: {
        Type: "AWS::S3::BucketPolicy",
        DeletionPolicy: "Retain",
        UpdateReplacePolicy: "Retain",
        Properties: {
          Bucket: { Ref: "ArtifactBucket" },
          PolicyDocument: {
            Version: "2012-10-17",
            Statement: [
              {
                Effect: "Allow",
                Principal: { Service: "cloudfront.amazonaws.com" },
                Action: "s3:GetObject",
                Resource: ["releases", "qualification"].map((prefix) => ({
                  "Fn::Sub": "${ArtifactBucket.Arn}/" + prefix + "/*",
                })),
                Condition: {
                  StringEquals: {
                    "AWS:SourceArn": {
                      "Fn::Sub":
                        `arn:aws:cloudfront::${account}:distribution/` +
                        "${ArtifactDistribution}",
                    },
                    "AWS:SourceAccount": account,
                  },
                },
              },
              {
                Effect: "Deny",
                Principal: "*",
                Action: "s3:PutObject",
                Resource: { "Fn::Sub": "${ArtifactBucket.Arn}/*" },
                Condition: { Null: { "s3:if-none-match": "true" } },
              },
            ],
          },
        },
      },
    },
    Outputs: {
      PublisherRoleArn: { Value: { "Fn::GetAtt": ["PublisherRole", "Arn"] } },
      AliasVerification: {
        Value:
          "Read DescribeRegistries in account 555566667777; configure its actual ACTIVE alias as MAR_ECR_PUBLIC_ALIAS. No alias is asserted by this template.",
      },
      ArtifactBucketName: { Value: { Ref: "ArtifactBucket" } },
      ArtifactDistributionDomainName: {
        Value: { "Fn::GetAtt": ["ArtifactDistribution", "DomainName"] },
      },
      ArtifactDistributionId: { Value: { Ref: "ArtifactDistribution" } },
    },
  };
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href)
  process.stdout.write(
    await prettier.format(JSON.stringify(publisherTemplate()), {
      ...(await prettier.resolveConfig(
        new URL("../infrastructure/ecr-public-publisher.json", import.meta.url)
          .pathname,
      )),
      parser: "json",
    }),
  );
