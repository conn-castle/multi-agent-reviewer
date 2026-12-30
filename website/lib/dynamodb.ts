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
  options: QueryOptions & { pageSize?: number },
  decode: (item: Item) => T,
): Promise<T[]> {
  const { limit, pageSize } = options;
  const records: T[] = [];
  let cursor: Item | undefined;
  do {
    if (limit !== undefined && records.length >= limit) break;
    const page = await queryPage(client, table, pk, {
      ...options,
      limit:
        limit === undefined
          ? pageSize
          : Math.min(pageSize ?? limit, limit - records.length),
      cursor,
    });
    records.push(...(page.Items ?? []).map(decode));
    cursor = page.LastEvaluatedKey;
  } while (cursor);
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
