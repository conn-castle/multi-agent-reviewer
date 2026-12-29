import assert from "node:assert/strict";
import { CreateTableCommand, DynamoDBClient } from "@aws-sdk/client-dynamodb";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
export const skipDynamo = endpoint
  ? false
  : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable loopback DynamoDB endpoint.";

const region = "us-east-1";
const credentials = { accessKeyId: "synthetic", secretAccessKey: "synthetic" };

export function configureDynamo(table: string) {
  Object.assign(process.env, {
    MAR_AWS_REGION: region,
    MAR_ACCOUNT_TABLE: table,
    AWS_ENDPOINT_URL_DYNAMODB: endpoint,
    AWS_ACCESS_KEY_ID: credentials.accessKeyId,
    AWS_SECRET_ACCESS_KEY: credentials.secretAccessKey,
    AWS_EC2_METADATA_DISABLED: "true",
  });
}

export async function dynamoTable(name: string, maxAttempts?: number) {
  assert.ok(
    endpoint &&
      ["localhost", "127.0.0.1", "[::1]"].includes(new URL(endpoint).hostname),
    "Qualification must only use a disposable loopback DynamoDB endpoint.",
  );
  const client = new DynamoDBClient({
    endpoint,
    region,
    credentials,
    maxAttempts,
  });
  const table = `mar-${name}-${crypto.randomUUID()}`;
  try {
    await client.send(
      new CreateTableCommand({
        TableName: table,
        BillingMode: "PAY_PER_REQUEST",
        AttributeDefinitions: [
          { AttributeName: "pk", AttributeType: "S" },
          { AttributeName: "sk", AttributeType: "S" },
        ],
        KeySchema: [
          { AttributeName: "pk", KeyType: "HASH" },
          { AttributeName: "sk", KeyType: "RANGE" },
        ],
      }),
    );
    return { client, table };
  } catch (error) {
    client.destroy();
    throw error;
  }
}
