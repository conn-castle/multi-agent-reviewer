import {
  authenticatedPublicProfile,
  profileCredentials,
  ProfileError,
} from "./github-public.ts";
import {
  DynamoDBClient,
  GetItemCommand,
  TransactWriteItemsCommand,
} from "@aws-sdk/client-dynamodb";
import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import { getSignedUrl } from "@aws-sdk/s3-request-presigner";
import { LicenseStore } from "./license-store.ts";
import { statusCredentialChange } from "./installation-status.ts";
import { renewalVerifierChange } from "./download-renewal.ts";
import {
  InstallationExistsError,
  validRelease,
} from "./installation-downloads.ts";
import { accountStore } from "./account-store.ts";
import {
  installationSettings,
  latestCatalogEntry,
  type CatalogArtifact,
} from "./release-catalog.ts";
import type {
  DownloadAuthorization,
  DownloadDependencies,
  InstallationRelease,
  ReleaseArtifact,
} from "./installation-downloads.ts";

let awsClients:
  | {
      key: string;
      db: DynamoDBClient;
      s3: S3Client;
      artifactS3: S3Client;
    }
  | undefined;

let cachedStore:
  | {
      key: string;
      store: LicenseStore;
    }
  | undefined;

function clients(region: string) {
  const key = JSON.stringify([
    region,
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
    process.env.AWS_ENDPOINT_URL_S3 ?? "",
  ]);
  if (!awsClients || awsClients.key !== key) {
    const options = {
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    };
    awsClients = {
      key,
      db: new DynamoDBClient(options),
      s3: new S3Client(options),
      // The publisher stack, and so its artifacts bucket, is only in us-east-1.
      artifactS3: new S3Client({ ...options, region: "us-east-1" }),
    };
  }
  return awsClients;
}

function catalogArtifact({ url, sha256, bytes }: CatalogArtifact) {
  const parsed = URL.parse(url);
  // Reject credentials, query strings, fragments and normalized paths.
  if (!parsed || url !== `https://${parsed.host}${parsed.pathname}`)
    throw new Error("Invalid catalog artifact URL");
  return { key: parsed.pathname.slice(1), sha256, bytes };
}

export function installationLicenseStore(): LicenseStore {
  const region = process.env.MAR_AWS_REGION,
    table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table)
    throw new Error("Installation download storage is not configured.");
  const aws = clients(region);
  const key = JSON.stringify([aws.key, table]);
  if (!cachedStore || cachedStore.key !== key) {
    cachedStore = { key, store: new LicenseStore(aws.db, table) };
  }
  return cachedStore.store;
}

export function installationDownloads(): DownloadDependencies {
  const region = process.env.MAR_AWS_REGION,
    table = process.env.MAR_ACCOUNT_TABLE,
    artifactBucket = process.env.MAR_ARTIFACT_BUCKET,
    // Only for releases saved with an S3 VersionId, before the catalog.
    installationBucket = process.env.MAR_INSTALLATION_BUCKET;
  if (!region || !table)
    throw new Error("Installation download storage is not configured.");
  const { db, s3, artifactS3 } = clients(region);
  const store = installationLicenseStore();
  const bucketOf = (artifact: ReleaseArtifact) =>
    artifact.version ? installationBucket : artifactBucket;
  return {
    profileReady: profileCredentials,
    async registerConnection(grant, proofHash, identity) {
      const { licensing } = await import("./licensing-aws.ts");
      const { registerSetupConnection } =
        await import("./installation-connection.ts");
      await registerSetupConnection(
        await licensing(),
        grant,
        proofHash,
        identity,
      );
    },
    profile: (id) =>
      authenticatedPublicProfile(
        id,
        typeof id === "number" ? true : "Organization",
      ),
    async profileLimit(hash, grant) {
      try {
        await store.limit(`profile-grant/${hash}`, Date.now(), 12, 3_600_000);
        await store.limit(
          `profile-account/${grant.account}`,
          Date.now(),
          60,
          3_600_000,
        );
      } catch (error) {
        if (error instanceof Error && error.name === "AccountError")
          throw new ProfileError(
            429,
            "vendor_limit",
            "MAR profile request limit reached. AWS setup is retained.",
            3600 - (Math.floor(Date.now() / 1000) % 3600),
          );
        throw error;
      }
    },
    async owner() {
      // Loaded on use: this module is also imported outside Next requests.
      const { requestAuthenticationReady } =
        await import("./request-authentication.ts");
      if (!(await requestAuthenticationReady()))
        throw new Error("Website authentication is unavailable.");
      const { auth } = await import("@clerk/nextjs/server");
      return (await auth()).userId;
    },
    async account(owner) {
      return accountStore().ownerAccount(owner);
    },
    limit(owner) {
      return accountStore().limitLookup(owner);
    },
    async release(saved) {
      try {
        if (saved && !Object.values(saved.artifacts).every(bucketOf))
          throw new Error("The saved release's bucket is not configured");
        for (const [name, pattern] of Object.entries(installationSettings))
          if (!pattern.test(process.env[name] ?? ""))
            throw new Error(`${name} is missing or invalid`);
        const entry = latestCatalogEntry();
        if (!entry) throw new Error("MAR_UPGRADE_CATALOG offers no release");
        const release: InstallationRelease = {
          installer_interface: 5,
          version: entry.version,
          release_id: entry.bundle_id,
          template_url: process.env.MAR_INSTALLATION_TEMPLATE_URL!,
          qualified: true,
          artifacts: {
            worker: catalogArtifact(entry.worker),
            release: catalogArtifact(entry.release),
          },
        };
        if (!validRelease(release))
          throw new Error("Invalid catalog release metadata");
        return release;
      } catch (error) {
        console.error(
          JSON.stringify({
            level: "error",
            event: "installation_release_unavailable",
            reason:
              error instanceof SyntaxError
                ? "Invalid MAR_UPGRADE_CATALOG JSON"
                : (error as Error).message,
          }),
        );
        return null;
      }
    },
    async destination(account, awsAccount) {
      const index = await store.get<{ installation: string }>(
        `account/${account}`,
        `aws-account/${awsAccount}`,
      );
      return index?.data.installation ?? null;
    },
    installation(id) {
      return store.get(`installation/${id}`);
    },
    async save(hash, grant, existing) {
      const { selection: _selection, ...downloadGrant } = grant;
      const awsAccount = grant.selection?.awsAccountId;
      const statusKey = statusCredentialChange(hash, grant);
      const renewalKey = renewalVerifierChange(hash, grant);
      try {
        await db.send(
          new TransactWriteItemsCommand({
            TransactItems: [
              ...(awsAccount
                ? [
                    {
                      Put: {
                        TableName: table,
                        Item: {
                          pk: { S: `account/${grant.account}` },
                          sk: { S: `aws-account/${awsAccount}` },
                          version: { N: "0" },
                          data: {
                            S: JSON.stringify({
                              installation: grant.installation,
                            }),
                          },
                        },
                        ConditionExpression:
                          "attribute_not_exists(pk) OR #data = :same",
                        ExpressionAttributeNames: { "#data": "data" },
                        ExpressionAttributeValues: {
                          ":same": {
                            S: JSON.stringify({
                              installation: grant.installation,
                            }),
                          },
                        },
                      },
                    },
                  ]
                : []),
              // Status-only and renewal-proof verifiers for this launch grant.
              ...[statusKey, renewalKey].map((key) => ({
                Put: {
                  TableName: table,
                  Item: {
                    pk: { S: key.pk },
                    sk: { S: key.sk },
                    version: { N: "0" },
                    data: { S: JSON.stringify(key.data) },
                  },
                  ConditionExpression: "attribute_not_exists(pk)",
                },
              })),
              {
                Put: {
                  TableName: table,
                  Item: {
                    pk: { S: `installation-download/${hash}` },
                    sk: { S: "grant" },
                    data: { S: JSON.stringify(downloadGrant) },
                    expiresAt: { N: String(grant.expiresAt) },
                  },
                  ConditionExpression: "attribute_not_exists(pk)",
                },
              },
              ...(existing
                ? [
                    {
                      ConditionCheck: {
                        TableName: table,
                        Key: { pk: { S: existing.pk }, sk: { S: existing.sk } },
                        ConditionExpression: "version = :version",
                        ExpressionAttributeValues: {
                          ":version": { N: String(existing.version) },
                        },
                      },
                    },
                  ]
                : [
                    // Persist the canonical installation declaration and membership in
                    // the same transaction as the launch authorization. No browser-only state.
                    {
                      Put: {
                        TableName: table,
                        Item: {
                          pk: { S: `installation/${grant.installation}` },
                          sk: { S: "value" },
                          version: { N: "0" },
                          data: {
                            S: JSON.stringify({
                              id: grant.installation,
                              account: grant.account,
                              owner: grant.owner,
                              label: "",
                              use: grant.use,
                              release: grant.release,
                              createdAt: grant.requestedAt,
                              ...(grant.selection
                                ? { selection: grant.selection }
                                : {}),
                              status: "unlinked",
                            }),
                          },
                        },
                        ConditionExpression: "attribute_not_exists(pk)",
                      },
                    },
                    {
                      Put: {
                        TableName: table,
                        Item: {
                          pk: { S: `account/${grant.account}` },
                          sk: { S: `installation/${grant.installation}` },
                          version: { N: "0" },
                          data: {
                            S: JSON.stringify({
                              installation: grant.installation,
                            }),
                          },
                        },
                        ConditionExpression: "attribute_not_exists(pk)",
                      },
                    },
                  ]),
              // The temporary bearer and its hash are not part of this ledger.
              {
                Put: {
                  TableName: table,
                  Item: {
                    pk: { S: `account/${grant.account}` },
                    sk: {
                      S: `download/${grant.requestedAt}/${crypto.randomUUID()}`,
                    },
                    account: { S: grant.account },
                    installation: { S: grant.installation },
                    release: { S: grant.release.release_id },
                    requestedAt: { S: grant.requestedAt },
                  },
                  ConditionExpression: "attribute_not_exists(pk)",
                },
              },
            ],
          }),
        );
      } catch (error) {
        if (
          awsAccount &&
          error instanceof Error &&
          error.name === "TransactionCanceledException" &&
          (
            error as Error & { CancellationReasons?: { Code?: string }[] }
          ).CancellationReasons?.some(
            (reason) => reason.Code === "ConditionalCheckFailed",
          )
        ) {
          const saved = await store.get<{
            installation: string;
          }>(`account/${grant.account}`, `aws-account/${awsAccount}`);
          if (saved && saved.data.installation !== grant.installation)
            throw new InstallationExistsError(saved.data.installation);
        }
        throw error;
      }
    },
    async load(hash) {
      const result = await db.send(
        new GetItemCommand({
          TableName: table,
          Key: {
            pk: { S: `installation-download/${hash}` },
            sk: { S: "grant" },
          },
          ConsistentRead: true,
        }),
      );
      if (!result.Item?.data?.S) return null;
      const grant = JSON.parse(result.Item.data.S) as DownloadAuthorization;
      const installation = await store.get<
        import("./licensing.ts").Installation
      >(`installation/${grant.installation}`);
      if (
        !installation ||
        installation.data.status === "removed" ||
        installation.data.account !== grant.account ||
        installation.data.owner !== grant.owner
      )
        return null;
      return grant;
    },
    async sign(artifact) {
      const bucket = bucketOf(artifact);
      if (!bucket)
        throw new Error("Private artifact storage is not configured.");
      return getSignedUrl(
        artifact.version ? s3 : artifactS3,
        new GetObjectCommand({
          Bucket: bucket,
          Key: artifact.key,
          VersionId: artifact.version,
        }),
        { expiresIn: 300 },
      );
    },
    now: Date.now,
  };
}
