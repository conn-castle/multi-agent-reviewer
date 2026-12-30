import { UpdateItemCommand } from "@aws-sdk/client-dynamodb";
import type { DownloadAuthorization } from "./installation-downloads.ts";
import { AccountError } from "./account.ts";
import { conditionalFailure, key, type Item } from "./dynamodb.ts";
import {
  VersionedStore,
  versionCondition,
  type Lease,
  type Stored as Saved,
} from "./versioned-store.ts";

export type { Lease, Saved };
export type Change = {
  before: Saved<unknown> | null;
  pk: string;
  sk: string;
  data: unknown | null;
  checkOnly?: boolean;
};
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

export function downloadChanges(
  hash: string,
  { selection: _selection, ...grant }: DownloadAuthorization,
  ledgerSuffix: string,
) {
  const { account, installation, release, requestedAt } = grant;
  return {
    download: change(`installation-download/${hash}`, grant, null, "grant"),
    // The ledger never contains the bearer or its hash.
    ledger: change(
      `account/${account}`,
      { account, installation, release: release.release_id, requestedAt },
      null,
      `download/${requestedAt}/${ledgerSuffix}`,
    ),
  };
}

export function extraAttributes({ pk, sk, data }: Change): Item {
  if (!data || typeof data !== "object") return {};
  const attributes: Item = {};
  if (pk.startsWith("installation-download/") && "expiresAt" in data)
    attributes.expiresAt = { N: String(data.expiresAt) };
  if (sk.startsWith("download/")) {
    for (const [field, value] of Object.entries(data))
      if (["account", "installation", "release", "requestedAt"].includes(field))
        attributes[field] = { S: String(value) };
  }
  if (
    (pk.startsWith("download-renewal/") ||
      pk.startsWith("approval/") ||
      pk.startsWith("code/")) &&
    "expires" in data
  )
    attributes.expiresAt = {
      N: String(Math.ceil(Number(data.expires) / 1000)),
    };
  return attributes;
}

export class LicenseStore extends VersionedStore {
  protected readonly invalidRecord = "Invalid licensing record.";
  protected readonly onConflict = conflict;

  get<T>(pk: string, sk = "value") {
    return this.getStored<T>(pk, sk);
  }
  list<T>(pk: string, prefix = "", limit?: number) {
    return this.listStored<T>(pk, prefix, limit);
  }
  async save(changes: Change[], lease?: Lease) {
    return this.transact(
      changes.map((change) => {
        const { pk, sk, before, data, checkOnly } = change;
        if (checkOnly)
          return {
            ConditionCheck: {
              TableName: this.table,
              Key: key(pk, sk),
              ...versionCondition(before),
            },
          };
        return data === null
          ? this.versionedDelete(pk, sk, before)
          : this.versionedPut(pk, sk, data, before, extraAttributes(change));
      }),
      lease,
    );
  }
  held(lease: Lease) {
    return this.checkLease(lease, 30_000, conflict);
  }
  lock<T>(
    installation: string,
    now: () => number,
    run: (lease: Lease) => Promise<T>,
  ) {
    return this.withLease(
      `license-lock/${installation}`,
      now,
      busy,
      "license_lock_release_failed",
      run,
    );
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
      if (conditionalFailure(error))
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
      if (conditionalFailure(error))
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

// Guard a transaction with the canonical record without changing its revision.
export function check(saved: Saved<unknown>): Change {
  return {
    pk: saved.pk,
    sk: saved.sk,
    before: saved,
    data: saved.data,
    checkOnly: true,
  };
}
