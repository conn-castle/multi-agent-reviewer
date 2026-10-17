import {
  DynamoDBClient,
  GetItemCommand,
  TransactWriteItemsCommand,
} from "@aws-sdk/client-dynamodb";
import { GetParameterCommand, SSMClient } from "@aws-sdk/client-ssm";
import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import { getSignedUrl } from "@aws-sdk/s3-request-presigner";
import { LicenseStore } from "./license-store.ts";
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
    async owner() {
      if (!(await authenticationConfigured()))
        throw new Error("Website authentication is unavailable.");
      const { auth } = await import("@clerk/nextjs/server");
      return (await auth()).userId;
    },
    async account(owner) {
      return (await accountStore().workspace(owner)).account;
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
    installation(id) {
      return new LicenseStore(db, table).get(`installation/${id}`);
    },
    async save(hash, grant, existing) {
      await db.send(
        new TransactWriteItemsCommand({
          TransactItems: [
            {
              Put: {
                TableName: table,
                Item: {
                  pk: { S: `installation-download/${hash}` },
                  sk: { S: "grant" },
                  data: { S: JSON.stringify(grant) },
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
