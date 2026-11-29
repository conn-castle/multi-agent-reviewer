import * as cdk from "aws-cdk-lib";
import * as backup from "aws-cdk-lib/aws-backup";
import * as s3 from "aws-cdk-lib/aws-s3";
import * as ecr from "aws-cdk-lib/aws-ecr";
import * as iam from "aws-cdk-lib/aws-iam";
import { LifecycleStack } from "./lifecycle";
import { reviewBackupVaultName } from "./review-backup";
import { IMAGE_TARGETS, ImageTarget, ReviewerStack } from "./stack";

export function parseFunctionUrlConcurrencyCap(
  raw: unknown,
): number | undefined {
  if (raw === undefined) return undefined;
  if (typeof raw === "number") {
    if (!Number.isSafeInteger(raw) || raw <= 0) {
      throw new Error("functionUrlConcurrencyCap must be a positive integer");
    }
    return raw;
  }
  if (typeof raw === "string" && /^[1-9][0-9]*$/.test(raw)) {
    const value = Number(raw);
    if (Number.isSafeInteger(value) && value > 0) return value;
  }
  throw new Error("functionUrlConcurrencyCap must be a positive integer");
}

export function releaseStacks(app: cdk.App): {
  assets: cdk.Stack;
  reviewer: ReviewerStack;
} {
  const assets = new cdk.Stack(app, "MarAssets", {
    synthesizer: new cdk.BootstraplessSynthesizer(),
    suppressTemplateIndentation: true,
  });
  const bucket = new s3.Bucket(assets, "Artifacts", {
    versioned: true,
    objectLockEnabled: true,
    lifecycleRules: [
      {
        id: "ExpireCodeSnapshots",
        prefix: "snapshots/",
        expiration: cdk.Duration.days(14),
        noncurrentVersionExpiration: cdk.Duration.days(1),
      },
      {
        id: "RemoveExpiredSnapshotDeleteMarkers",
        prefix: "snapshots/",
        expiredObjectDeleteMarker: true,
      },
      {
        id: "ExpireStatusQueue",
        prefix: "status-queue/",
        expiration: cdk.Duration.days(14),
        noncurrentVersionExpiration: cdk.Duration.days(1),
      },
      {
        id: "RemoveExpiredStatusQueueDeleteMarkers",
        prefix: "status-queue/",
        expiredObjectDeleteMarker: true,
      },
      {
        id: "ExpireReleaseTemplates",
        prefix: "releases/",
        expiration: cdk.Duration.days(30),
        noncurrentVersionExpiration: cdk.Duration.days(7),
      },
      {
        id: "RemoveExpiredReleaseDeleteMarkers",
        prefix: "releases/",
        expiredObjectDeleteMarker: true,
      },
    ],
    eventBridgeEnabled: true,
    encryption: s3.BucketEncryption.S3_MANAGED,
    blockPublicAccess: s3.BlockPublicAccess.BLOCK_ALL,
    objectOwnership: s3.ObjectOwnership.BUCKET_OWNER_ENFORCED,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
  });
  const reviewBackupVault = new backup.BackupVault(
    assets,
    "ReviewFilesBackupVault",
    {
      backupVaultName: reviewBackupVaultName(bucket.bucketName),
      removalPolicy: cdk.RemovalPolicy.RETAIN,
    },
  );
  cdk.Tags.of(reviewBackupVault).add("Purpose", "MAR review files");
  new cdk.CfnOutput(assets, "ReviewBackupVaultName", {
    value: reviewBackupVault.backupVaultName,
  });
  // The application owns the single bucket policy; no competing asset policy.
  const repository = new ecr.Repository(assets, "Images", {
    imageTagMutability: ecr.TagMutability.IMMUTABLE,
    imageScanOnPush: true,
    removalPolicy: cdk.RemovalPolicy.RETAIN,
    lifecycleRules: [
      {
        rulePriority: 1,
        tagStatus: ecr.TagStatus.TAGGED,
        tagPrefixList: ["v"],
        maxImageCount: 45,
      },
      {
        rulePriority: 2,
        tagStatus: ecr.TagStatus.UNTAGGED,
        maxImageCount: 9,
      },
    ],
  });
  // The application imports this repository and cannot modify its policy.
  // Declare Lambda pull access here instead of relying on automatic policy edits.
  repository.addToResourcePolicy(
    new iam.PolicyStatement({
      principals: [new iam.ServicePrincipal("lambda.amazonaws.com")],
      actions: ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"],
      conditions: {
        ArnLike: {
          "aws:SourceArn": `arn:${assets.partition}:lambda:${assets.region}:${assets.account}:function:*`,
        },
      },
    }),
  );
  new cdk.CfnOutput(assets, "Bucket", { value: bucket.bucketName });
  new cdk.CfnOutput(assets, "RepositoryName", {
    value: repository.repositoryName,
  });
  new cdk.CfnOutput(assets, "RepositoryUri", {
    value: repository.repositoryUri,
  });

  // Lazies allow the application's parameters to be defined in its own scope.
  const strings = new Map<string, cdk.CfnParameter>();
  const numbers = new Map<string, cdk.CfnParameter>();
  const text = (name: string): string =>
    cdk.Lazy.string({ produce: () => strings.get(name)!.valueAsString });
  const number = (name: string): number =>
    cdk.Lazy.number({ produce: () => numbers.get(name)!.valueAsNumber });
  const functionUrlConcurrencyCap = parseFunctionUrlConcurrencyCap(
    app.node.tryGetContext("functionUrlConcurrencyCap"),
  );
  const reviewer = new ReviewerStack(app, "MultiAgentReviewer", {
    synthesizer: new cdk.BootstraplessSynthesizer(),
    suppressTemplateIndentation: true,
    artifactBucketName: text("ArtifactsBucket"),
    imageRepositoryName: text("ImageRepositoryName"),
    imageDigests: Object.fromEntries(
      IMAGE_TARGETS.map((target) => [target, text(imageParameter(target))]),
    ) as Record<ImageTarget, string>,
    githubAppId: number("GitHubAppId"),
    githubInstallationId: number("GitHubInstallationId"),
    githubPrivateKeyParameterName:
      "/multi-agent-reviewer/github-app/private-key",
    // Opt-in for development: `cdk synth -c resumeCanaryRepository=owner/name`.
    // scripts/package-release.mjs passes no context, so releases omit it.
    resumeCanaryRepository: app.node.tryGetContext("resumeCanaryRepository"),
    functionUrlConcurrencyCap,
  });
  const lifecycle = new LifecycleStack(app, reviewer, {
    functionUrlConcurrencyCap,
  });
  for (const stack of [assets, reviewer, lifecycle]) {
    const release = new cdk.CfnParameter(stack, "ReleaseID", {
      type: "String",
      allowedPattern: "[a-f0-9]{64}",
    });
    new cdk.CfnOutput(stack, "DeployedReleaseID", {
      value: release.valueAsString,
    }).overrideLogicalId("ReleaseID");
  }
  // Installer updates resubmit every previously deployed parameter name.
  // Removing a CfnParameter below makes CloudFormation reject the change set.
  for (const name of ["ArtifactsBucket", "ImageRepositoryName"]) {
    strings.set(
      name,
      new cdk.CfnParameter(reviewer, name, { type: "String", minLength: 1 }),
    );
  }
  for (const target of IMAGE_TARGETS) {
    const name = imageParameter(target);
    strings.set(
      name,
      new cdk.CfnParameter(reviewer, name, {
        type: "String",
        allowedPattern: "sha256:[a-f0-9]{64}",
      }),
    );
  }
  for (const name of ["GitHubAppId", "GitHubInstallationId"]) {
    numbers.set(
      name,
      new cdk.CfnParameter(reviewer, name, {
        type: "Number",
        default: 0,
        minValue: 0,
        description: "0 until GitHub onboarding is completed",
      }),
    );
  }
  return { assets, reviewer };
}

export function imageParameter(target: ImageTarget): string {
  return (
    target
      .split("-")
      .map((part) => part[0].toUpperCase() + part.slice(1))
      .join("") + "Digest"
  );
}
