import {
  authenticatedPublicProfile,
  profileCredentials,
  ProfileError,
} from "./github-public.ts";
import {
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  type AttributeValue,
  TransactWriteItemsCommand,
} from "@aws-sdk/client-dynamodb";
import { GetParameterCommand, SSMClient } from "@aws-sdk/client-ssm";
import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import { getSignedUrl } from "@aws-sdk/s3-request-presigner";
import { LicenseStore } from "./license-store.ts";
import { statusCredentialChange } from "./installation-status.ts";
import { renewalVerifierChange } from "./download-renewal.ts";
import { InstallationExistsError } from "./installation-downloads.ts";
import { accountStore } from "./account-store.ts";
import { authenticationConfigured } from "./auth.ts";
import type {
  DownloadAuthorization,
  DownloadDependencies,
  InstallationRelease,
} from "./installation-downloads.ts";

export function installationDownloads(): DownloadDependencies {
  const region = process.env.MAR_AWS_REGION,
    table = process.env.MAR_ACCOUNT_TABLE,
    bucket = process.env.MAR_INSTALLATION_BUCKET;
  if (!region || !table)
    throw new Error("Installation download storage is not configured.");
  const options = {
    region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  };
  const db = new DynamoDBClient(options),
    ssm = new SSMClient(options),
    s3 = new S3Client(options);
  return {
    profileReady: profileCredentials,
    profile: (id) =>
      authenticatedPublicProfile(
        id,
        typeof id === "number" ? true : "Organization",
      ),
    async profileLimit(hash, grant) {
      const store = new LicenseStore(db, table);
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
      if (!(await authenticationConfigured()))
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
    async release() {
      const parameter = process.env.MAR_INSTALLATION_RELEASE_PARAMETER;
      if (!parameter || !bucket) return null;
      const result = await ssm.send(
        new GetParameterCommand({ Name: parameter }),
      );
      if (!result.Parameter?.Value)
        throw new Error("The installation release is missing.");
      return JSON.parse(result.Parameter.Value) as InstallationRelease;
    },
    async destination(account, awsAccount) {
      const store = new LicenseStore(db, table);
      const index = await store.get<{ installation: string }>(
        `account/${account}`,
        `aws-account/${awsAccount}`,
      );
      if (index) return index.data.installation;
      const entries = await store.list<{ installation: string }>(
        `account/${account}`,
        "installation/",
      );
      const installations = await Promise.all(
        entries.map((entry) =>
          store.get<import("./licensing.ts").Installation>(
            `installation/${entry.data.installation}`,
          ),
        ),
      );
      const matches: string[] = [];
      for (const saved of installations) {
        if (!saved || saved.data.account !== account)
          throw new Error("Invalid installation membership.");
        if (saved.data.selection?.awsAccountId === awsAccount)
          matches.push(saved.data.id);
      }
      if (matches.length > 1)
        throw new (await import("./account.ts")).AccountError(
          409,
          "installation_destination_ambiguous",
          "Multiple historical setups use this AWS account. Open your installations and continue the original setup; contact MAR support before attempting another installation.",
        );
      return matches[0] ?? null;
    },
    installation(id) {
      return new LicenseStore(db, table).get(`installation/${id}`);
    },
    async originalRelease(installation) {
      const releases = new Set<string>();
      let cursor: Record<string, AttributeValue> | undefined;
      do {
        const result = await db.send(
          new QueryCommand({
            TableName: table,
            ConsistentRead: true,
            KeyConditionExpression:
              "pk = :account AND begins_with(sk, :download)",
            FilterExpression: "#installation = :installation",
            ExpressionAttributeNames: {
              "#installation": "installation",
              "#release": "release",
            },
            ExpressionAttributeValues: {
              ":account": { S: `account/${installation.account}` },
              ":download": { S: "download/" },
              ":installation": { S: installation.id },
            },
            ProjectionExpression: "#release",
            ExclusiveStartKey: cursor,
          }),
        );
        for (const item of result.Items ?? []) {
          if (!item.release?.S) return null;
          releases.add(item.release.S);
        }
        if (releases.size > 1) return null;
        cursor = result.LastEvaluatedKey;
      } while (cursor);
      return releases.size === 1 ? [...releases][0] : null;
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
              ...[statusKey, renewalKey].flatMap((key) =>
                key
                  ? [
                      {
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
                      },
                    ]
                  : [],
              ),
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
                ? existing.data.release &&
                  (!grant.selection ||
                    JSON.stringify(existing.data.selection) ===
                      JSON.stringify(grant.selection))
                  ? [
                      {
                        ConditionCheck: {
                          TableName: table,
                          Key: {
                            pk: { S: existing.pk },
                            sk: { S: existing.sk },
                          },
                          ConditionExpression: "version = :version",
                          ExpressionAttributeValues: {
                            ":version": { N: String(existing.version) },
                          },
                        },
                      },
                    ]
                  : [
                      {
                        Put: {
                          TableName: table,
                          Item: {
                            pk: { S: existing.pk },
                            sk: { S: existing.sk },
                            version: { N: String(existing.version + 1) },
                            data: {
                              S: JSON.stringify({
                                ...existing.data,
                                release: grant.release,
                                ...(grant.selection
                                  ? { selection: grant.selection }
                                  : {}),
                              }),
                            },
                          },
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
          const saved = await new LicenseStore(db, table).get<{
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
      return result.Item?.data?.S
        ? (JSON.parse(result.Item.data.S) as DownloadAuthorization)
        : null;
    },
    async sign(artifact) {
      if (!bucket)
        throw new Error("Private artifact storage is not configured.");
      return getSignedUrl(
        s3,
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
