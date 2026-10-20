import { randomUUID } from "node:crypto";
import {
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  UpdateItemCommand,
  type AttributeValue,
} from "@aws-sdk/client-dynamodb";
import { AccountError } from "./account.ts";
import { licenseFailureDetails } from "./license-errors.ts";

export type Saved<T> = { pk: string; sk: string; version: number; data: T };
export type Change = {
  before: Saved<unknown> | null;
  pk: string;
  sk: string;
  data: unknown | null;
};
export type Lease = Saved<{ token: string; until: number }>;
const key = (pk: string, sk: string) => ({ pk: { S: pk }, sk: { S: sk } });
function decode<T>(item: Record<string, AttributeValue>): Saved<T> {
  const version = Number(item.version?.N);
  if (
    !item.pk?.S ||
    !item.sk?.S ||
    !item.data?.S ||
    !Number.isSafeInteger(version)
  )
    throw new Error("Invalid licensing record.");
  return {
    pk: item.pk.S,
    sk: item.sk.S,
    version,
    data: JSON.parse(item.data.S) as T,
  };
}
export function conflict(): never {
  throw new AccountError(
    409,
    "connection_changed",
    "The connection changed. Refresh its status before trying again.",
  );
}
function busy(): never {
  throw new AccountError(
    429,
    "connection_busy",
    "This installation is updating its connection. Retry shortly.",
  );
}
function conditional(error: unknown) {
  if (!(error instanceof Error)) return false;
  return (
    error.name === "ConditionalCheckFailedException" ||
    (error.name === "TransactionCanceledException" &&
      (
        error as Error & { CancellationReasons?: { Code?: string }[] }
      ).CancellationReasons?.some((v) => v.Code === "ConditionalCheckFailed"))
  );
}
export class LicenseStore {
  readonly client: DynamoDBClient;
  readonly table: string;
  readonly now: () => number;
  constructor(
    client: DynamoDBClient,
    table: string,
    now: () => number = Date.now,
  ) {
    this.client = client;
    this.table = table;
    this.now = now;
  }
  async get<T>(pk: string, sk = "value"): Promise<Saved<T> | null> {
    const result = await this.client.send(
      new GetItemCommand({
        TableName: this.table,
        Key: key(pk, sk),
        ConsistentRead: true,
      }),
    );
    return result.Item ? decode<T>(result.Item) : null;
  }
  async list<T>(pk: string, prefix = "", limit?: number): Promise<Saved<T>[]> {
    const records: Saved<T>[] = [];
    let cursor: Record<string, AttributeValue> | undefined;
    do {
      const result = await this.client.send(
        new QueryCommand({
          TableName: this.table,
          ConsistentRead: true,
          KeyConditionExpression:
            "pk = :pk" + (prefix ? " AND begins_with(sk, :prefix)" : ""),
          ExpressionAttributeValues: {
            ":pk": { S: pk },
            ...(prefix ? { ":prefix": { S: prefix } } : {}),
          },
          Limit: limit ? limit - records.length : 100,
          ExclusiveStartKey: cursor,
        }),
      );
      records.push(...(result.Items ?? []).map((item) => decode<T>(item)));
      cursor = result.LastEvaluatedKey;
    } while (cursor && (!limit || records.length < limit));
    return records;
  }
  async installationStartDates(account: string): Promise<Map<string, string>> {
    const dates = new Map<string, string>();
    let cursor: Record<string, AttributeValue> | undefined;
    do {
      const result = await this.client.send(
        new QueryCommand({
          TableName: this.table,
          ConsistentRead: true,
          KeyConditionExpression: "pk = :pk AND begins_with(sk, :prefix)",
          ExpressionAttributeValues: {
            ":pk": { S: `account/${account}` },
            ":prefix": { S: "download/" },
          },
          ProjectionExpression: "#installation, requestedAt",
          ExpressionAttributeNames: { "#installation": "installation" },
          ExclusiveStartKey: cursor,
        }),
      );
      for (const item of result.Items ?? []) {
        const id = item.installation?.S,
          requested = item.requestedAt?.S;
        if (!id || !requested || !Number.isFinite(Date.parse(requested)))
          throw new Error("Installation download history is invalid.");
        const date = new Date(requested).toISOString();
        if (!dates.has(id) || date < dates.get(id)!) dates.set(id, date);
      }
      cursor = result.LastEvaluatedKey;
    } while (cursor);
    return dates;
  }
  async save(changes: Change[], lease?: Lease) {
    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: [
            ...(lease
              ? [
                  {
                    ConditionCheck: {
                      TableName: this.table,
                      Key: key(lease.pk, lease.sk),
                      ConditionExpression:
                        "#data = :data AND leaseUntil > :now",
                      ExpressionAttributeNames: { "#data": "data" },
                      ExpressionAttributeValues: {
                        ":data": { S: JSON.stringify(lease.data) },
                        ":now": { N: String(this.now()) },
                      },
                    },
                  },
                ]
              : []),
            ...changes.map((change) => {
              const condition = change.before
                ? "version = :version"
                : "attribute_not_exists(pk)";
              const values = change.before
                ? { ":version": { N: String(change.before.version) } }
                : undefined;
              const common = {
                TableName: this.table,
                ConditionExpression: condition,
                ExpressionAttributeValues: values,
              };
              return change.data === null
                ? { Delete: { ...common, Key: key(change.pk, change.sk) } }
                : {
                    Put: {
                      ...common,
                      Item: {
                        ...key(change.pk, change.sk),
                        version: {
                          N: String((change.before?.version ?? -1) + 1),
                        },
                        data: { S: JSON.stringify(change.data) },
                        ...(change.pk.startsWith("license-lock/")
                          ? {
                              leaseUntil: {
                                N: String((change.data as Lease["data"]).until),
                              },
                            }
                          : {}),
                        ...(change.pk.startsWith("installation-download/") &&
                        change.data &&
                        typeof change.data === "object" &&
                        "expiresAt" in change.data
                          ? { expiresAt: { N: String(change.data.expiresAt) } }
                          : {}),
                        ...(change.sk.startsWith("download/") &&
                        change.data &&
                        typeof change.data === "object"
                          ? Object.fromEntries(
                              Object.entries(change.data)
                                .filter(([k]) =>
                                  [
                                    "account",
                                    "installation",
                                    "release",
                                    "requestedAt",
                                  ].includes(k),
                                )
                                .map(([k, v]) => [k, { S: String(v) }]),
                            )
                          : {}),
                        ...((change.pk.startsWith("download-renewal/") ||
                          change.pk.startsWith("approval/") ||
                          change.pk.startsWith("code/")) &&
                        typeof change.data === "object" &&
                        change.data &&
                        "expires" in change.data
                          ? {
                              expiresAt: {
                                N: String(
                                  Math.ceil(Number(change.data.expires) / 1000),
                                ),
                              },
                            }
                          : {}),
                      },
                    },
                  };
            }),
          ],
        }),
      );
    } catch (error) {
      if (conditional(error)) conflict();
      throw error;
    }
  }
  async held(lease: Lease) {
    const current = await this.get<Lease["data"]>(lease.pk);
    if (
      !current ||
      current.data.token !== lease.data.token ||
      lease.data.until - this.now() < 30_000
    )
      conflict();
  }
  async lock<T>(
    installation: string,
    now: () => number,
    run: (lease: Lease) => Promise<T>,
  ): Promise<T> {
    const pk = `license-lock/${installation}`;
    const previous = await this.get<Lease["data"]>(pk);
    if (previous && previous.data.until > now()) busy();
    const lease: Lease = {
      pk,
      sk: "value",
      version: (previous?.version ?? -1) + 1,
      data: { token: randomUUID(), until: now() + 120_000 },
    };
    try {
      await this.save([
        { before: previous, pk, sk: "value", data: lease.data },
      ]);
    } catch (error) {
      // Losing acquisition to another owner is contention, not a failed
      // mutation inside an acquired lease.
      if (error instanceof AccountError && error.status === 409) busy();
      throw error;
    }
    try {
      return await run(lease);
    } finally {
      // A stale invocation cannot release a newer owner's lock.
      try {
        await this.save([
          { before: lease, pk, sk: "value", data: { ...lease.data, until: 0 } },
        ]);
      } catch (error) {
        if (!(error instanceof AccountError && error.status === 409))
          console.error(
            JSON.stringify({
              level: "error",
              event: "license_lock_release_failed",
              lease_expires_at: new Date(lease.data.until).toISOString(),
              ...licenseFailureDetails(error),
            }),
          );
      }
    }
  }
  async limit(subject: string, now: number, maximum = 10, interval = 60_000) {
    const bucket = Math.floor(now / interval);
    try {
      await this.client.send(
        new UpdateItemCommand({
          TableName: this.table,
          Key: key(`license-rate/${subject}`, String(bucket)),
          UpdateExpression: "SET expiresAt = :expiry ADD attempts :one",
          ConditionExpression:
            "attribute_not_exists(attempts) OR attempts < :limit",
          ExpressionAttributeValues: {
            ":expiry": {
              N: String(Math.ceil(((bucket + 2) * interval) / 1000)),
            },
            ":one": { N: "1" },
            ":limit": { N: String(maximum) },
          },
        }),
      );
    } catch (error) {
      if (conditional(error))
        throw new AccountError(
          429,
          "request_limit",
          "Too many requests. Retry after the indicated delay.",
          Math.max(1, Math.ceil(((bucket + 1) * interval - now) / 1000)),
        );
      throw error;
    }
  }
  async poll(subject: string, now: number) {
    try {
      await this.client.send(
        new UpdateItemCommand({
          TableName: this.table,
          Key: key(`license-poll/${subject}`, "value"),
          UpdateExpression: "SET allowedAfter = :next, expiresAt = :expiry",
          ConditionExpression:
            "attribute_not_exists(allowedAfter) OR allowedAfter <= :now",
          ExpressionAttributeValues: {
            ":next": { N: String(now + 2000) },
            ":now": { N: String(now) },
            ":expiry": { N: String(Math.ceil((now + 60_000) / 1000)) },
          },
        }),
      );
    } catch (error) {
      if (conditional(error))
        throw new AccountError(
          429,
          "claim_limit",
          "Wait two seconds before checking this connection again.",
        );
      throw error;
    }
  }
}
export function change<T>(
  pk: string,
  data: T | null,
  before: Saved<T> | null = null,
  sk = "value",
): Change {
  return { pk, sk, data, before };
}
