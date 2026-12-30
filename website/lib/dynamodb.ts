import { randomUUID } from "node:crypto";
import {
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  type AttributeValue,
  type DynamoDBClient,
  type TransactWriteItem,
} from "@aws-sdk/client-dynamodb";

export type Item = Record<string, AttributeValue>;
export const key = (pk: string, sk: string) => ({
  pk: { S: pk },
  sk: { S: sk },
});

export function cancellationReasons(error: unknown) {
  if (
    !(error instanceof Error) ||
    error.name !== "TransactionCanceledException"
  )
    return undefined;
  return (error as Error & { CancellationReasons?: { Code?: string }[] })
    .CancellationReasons;
}

export function conditionalCancellation(error: unknown) {
  return !!cancellationReasons(error)?.some(
    (reason) => reason.Code === "ConditionalCheckFailed",
  );
}

export function conditionalFailure(error: unknown) {
  return (
    (error instanceof Error &&
      error.name === "ConditionalCheckFailedException") ||
    conditionalCancellation(error)
  );
}

export async function getItem(
  client: DynamoDBClient,
  table: string,
  pk: string,
  sk: string,
) {
  const result = await client.send(
    new GetItemCommand({
      TableName: table,
      Key: key(pk, sk),
      ConsistentRead: true,
    }),
  );
  return result.Item;
}

type QueryOptions = {
  prefix?: string;
  projection?: string;
  limit?: number;
};

function queryPage(
  client: DynamoDBClient,
  table: string,
  pk: string,
  { prefix, projection, limit, cursor }: QueryOptions & { cursor?: Item },
) {
  return client.send(
    new QueryCommand({
      TableName: table,
      ConsistentRead: true,
      KeyConditionExpression:
        "pk = :pk" + (prefix ? " AND begins_with(sk, :prefix)" : ""),
      ExpressionAttributeValues: {
        ":pk": { S: pk },
        ...(prefix ? { ":prefix": { S: prefix } } : {}),
      },
      ProjectionExpression: projection,
      Limit: limit,
      ExclusiveStartKey: cursor,
    }),
  );
}

export async function queryItems<T>(
  client: DynamoDBClient,
  table: string,
  pk: string,
  {
    limit = Infinity,
    pageSize = Infinity,
    ...query
  }: QueryOptions & { pageSize?: number },
  decode: (item: Item) => T,
): Promise<T[]> {
  const records: T[] = [];
  let cursor: Item | undefined;
  while (records.length < limit) {
    const size = Math.min(pageSize, limit - records.length);
    const page = await queryPage(client, table, pk, {
      ...query,
      limit: size === Infinity ? undefined : size,
      cursor,
    });
    records.push(...(page.Items ?? []).map(decode));
    cursor = page.LastEvaluatedKey;
    if (!cursor) break;
  }
  return records;
}

export async function transact(
  client: DynamoDBClient,
  items: TransactWriteItem[],
  onConflict: () => never,
) {
  try {
    await client.send(
      new TransactWriteItemsCommand({
        ClientRequestToken: randomUUID(),
        TransactItems: items,
      }),
    );
  } catch (error) {
    if (conditionalFailure(error)) onConflict();
    throw error;
  }
}
