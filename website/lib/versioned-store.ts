import { randomUUID } from "node:crypto";
import type {
  DynamoDBClient,
  TransactWriteItem,
} from "@aws-sdk/client-dynamodb";
import { AccountError } from "./account.ts";
import { getItem, key, queryItems, transact, type Item } from "./dynamodb.ts";
import { licenseFailureDetails } from "./license-errors.ts";

export type Stored<T> = { pk: string; sk: string; version: number; data: T };
export type Lease = Stored<{ token: string; until: number }>;

export function versionCondition(before: Stored<unknown> | null) {
  return before
    ? {
        ConditionExpression: "version = :version",
        ExpressionAttributeValues: {
          ":version": { N: String(before.version) },
        },
      }
    : { ConditionExpression: "attribute_not_exists(pk)" };
}

export function versionedItem(
  pk: string,
  sk: string,
  data: unknown,
  before: Stored<unknown> | null,
) {
  return {
    ...key(pk, sk),
    version: { N: String((before?.version ?? -1) + 1) },
    data: { S: JSON.stringify(data) },
  };
}

export abstract class VersionedStore {
  readonly client: DynamoDBClient;
  readonly table: string;
  readonly now: () => number;
  protected abstract readonly invalidRecord: string;
  protected abstract readonly onConflict: () => never;

  constructor(
    client: DynamoDBClient,
    table: string,
    now: () => number = Date.now,
  ) {
    this.client = client;
    this.table = table;
    this.now = now;
  }

  protected decodeStored<T>(item: Item): Stored<T> {
    const version = Number(item.version?.N);
    if (
      !item.pk?.S ||
      !item.sk?.S ||
      !item.data?.S ||
      !Number.isSafeInteger(version)
    )
      throw new Error(this.invalidRecord);
    return {
      pk: item.pk.S,
      sk: item.sk.S,
      version,
      data: JSON.parse(item.data.S) as T,
    };
  }

  async getStored<T>(pk: string, sk = "value"): Promise<Stored<T> | null> {
    const item = await getItem(this.client, this.table, pk, sk);
    return item ? this.decodeStored<T>(item) : null;
  }

  listStored<T>(pk: string, prefix = "", limit?: number) {
    return queryItems(
      this.client,
      this.table,
      pk,
      { prefix, limit, pageSize: 100 },
      (item) => this.decodeStored<T>(item),
    );
  }

  protected versionedPut<T>(
    pk: string,
    sk: string,
    data: T,
    before: Stored<T> | null,
    extraAttrs: Item = {},
  ): TransactWriteItem {
    return {
      Put: {
        TableName: this.table,
        ...versionCondition(before),
        Item: { ...versionedItem(pk, sk, data, before), ...extraAttrs },
      },
    };
  }

  protected versionedDelete(
    pk: string,
    sk: string,
    before: Stored<unknown> | null,
  ): TransactWriteItem {
    return {
      Delete: {
        TableName: this.table,
        Key: key(pk, sk),
        ...versionCondition(before),
      },
    };
  }

  protected transact(
    items: TransactWriteItem[],
    lease?: Lease,
    onConflict = this.onConflict,
  ) {
    if (lease) {
      items = [
        {
          ConditionCheck: {
            TableName: this.table,
            Key: key(lease.pk, lease.sk),
            ConditionExpression: "#data = :data AND leaseUntil > :now",
            ExpressionAttributeNames: { "#data": "data" },
            ExpressionAttributeValues: {
              ":data": { S: JSON.stringify(lease.data) },
              ":now": { N: String(this.now()) },
            },
          },
        },
        ...items,
      ];
    }
    return transact(this.client, items, onConflict);
  }

  protected async checkLease(
    lease: Lease,
    minimumMs: number,
    onLost: () => never,
  ) {
    const current = await this.getStored<Lease["data"]>(lease.pk);
    if (
      !current ||
      current.data.token !== lease.data.token ||
      lease.data.until - this.now() < minimumMs
    )
      onLost();
  }

  protected async withLease<T>(
    pk: string,
    now: () => number,
    busy: () => never,
    releaseFailureEvent: string,
    run: (lease: Lease) => Promise<T>,
  ): Promise<T> {
    const previous = await this.getStored<Lease["data"]>(pk);
    const nowMs = now();
    if (previous && previous.data.until > nowMs) busy();
    const lease: Lease = {
      pk,
      sk: "value",
      version: (previous?.version ?? -1) + 1,
      data: { token: randomUUID(), until: nowMs + 120_000 },
    };
    const write = (before: Lease | null, data: Lease["data"]) =>
      this.versionedPut(pk, lease.sk, data, before, {
        leaseUntil: { N: String(data.until) },
      });

    // Losing acquisition is contention. Only writes after acquisition use the store's conflict error.
    await this.transact([write(previous, lease.data)], undefined, busy);
    try {
      return await run(lease);
    } finally {
      // A stale invocation cannot release a newer owner's lock.
      try {
        await this.transact([write(lease, { ...lease.data, until: 0 })]);
      } catch (error) {
        if (!(error instanceof AccountError && error.status === 409))
          console.error(
            JSON.stringify({
              level: "error",
              event: releaseFailureEvent,
              lease_expires_at: new Date(lease.data.until).toISOString(),
              ...licenseFailureDetails(error),
            }),
          );
      }
    }
  }
}
