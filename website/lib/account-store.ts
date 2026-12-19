import {
  DeleteItemCommand,
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  UpdateItemCommand,
  type AttributeValue,
  type TransactWriteItem,
} from "@aws-sdk/client-dynamodb";
import { randomUUID } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type AccountStore,
  type AccountWorkspace,
  type GitHubAccount,
} from "./account.ts";
import {
  sanitizeAcquisition,
  type AcquisitionAttribution,
} from "./marketing-analytics.ts";

type Item = Record<string, AttributeValue>;
const key = (pk: string, sk: string) => ({ pk: { S: pk }, sk: { S: sk } });
function text(item: Item, field: string): string {
  const value = item[field]?.S;
  if (value === undefined) throw new Error("Invalid saved account record.");
  return value;
}
function number(item: Item, field: string): number {
  const value = Number(item[field]?.N);
  if (!Number.isSafeInteger(value) || value < 0)
    throw new Error("Invalid saved account number.");
  return value;
}
function accountFrom(item: Item): AccountRecord {
  return {
    id: text(item, "id"),
    owner: text(item, "owner"),
    revision: number(item, "revision"),
    createdAt: text(item, "createdAt"),
  };
}
function profileFrom(item: Item): GitHubAccount {
  return {
    id: number(item, "id"),
    login: text(item, "login"),
    name: item.name?.S ?? null,
    email: item.email?.S ?? null,
  };
}
function conditionalFailure(error: unknown) {
  if (!(error instanceof Error)) return false;
  if (error.name === "ConditionalCheckFailedException") return true;
  if (error.name !== "TransactionCanceledException") return false;
  const reasons = (
    error as Error & { CancellationReasons?: { Code?: string }[] }
  ).CancellationReasons;
  return Boolean(
    reasons?.some((reason) => reason.Code === "ConditionalCheckFailed"),
  );
}
function creationConflict(error: unknown) {
  if (
    !(error instanceof Error) ||
    error.name !== "TransactionCanceledException"
  )
    return undefined;
  const reasons = (
    error as Error & { CancellationReasons?: { Code?: string }[] }
  ).CancellationReasons;
  if (
    !reasons?.length ||
    !reasons.every((reason) =>
      ["None", "TransactionConflict", "ConditionalCheckFailed"].includes(
        reason.Code ?? "",
      ),
    )
  )
    return undefined;
  if (reasons.some((reason) => reason.Code === "TransactionConflict"))
    return "TransactionConflict";
  if (reasons.some((reason) => reason.Code === "ConditionalCheckFailed"))
    return "ConditionalCheckFailed";
  return undefined;
}

export type SeatGatingBillingRecord = {
  stripeSubscriptionId?: string | null;
  subscriptionStatus?: string | null;
  hasEverPaid?: boolean | null;
  endedAt?: number | null;
  currentPeriodEnd?: number | null;
  cancelAtPeriodEnd?: boolean | null;
  staleReason?: string | null;
};

export function isSubscriptionSeatGated(
  billing: SeatGatingBillingRecord | null | undefined,
  now = Date.now(),
): boolean {
  if (!billing || !billing.stripeSubscriptionId) return false;
  if (billing.staleReason) return true;
  const status = billing.subscriptionStatus;
  if (status === "none") return false;
  if (
    (status === "incomplete" || status === "incomplete_expired") &&
    !billing.hasEverPaid
  ) {
    return false;
  }
  if (status === "active" || status === "trialing") {
    if (
      billing.cancelAtPeriodEnd &&
      typeof billing.currentPeriodEnd === "number" &&
      billing.currentPeriodEnd * 1000 <= now
    ) {
      return false;
    }
    return true;
  }
  if (status === "past_due" || status === "unpaid" || status === "paused") {
    return true;
  }
  if (status === "canceled") {
    if (!billing.hasEverPaid) return false;
    return (
      billing.endedAt === null &&
      typeof billing.currentPeriodEnd === "number" &&
      billing.currentPeriodEnd * 1000 > now
    );
  }
  if (
    Boolean(billing.hasEverPaid) &&
    (status === "incomplete" || status === "incomplete_expired")
  ) {
    return true;
  }
  return false;
}

export class DynamoAccountStore implements AccountStore {
  private readonly client: DynamoDBClient;
  private readonly table: string;
  constructor(client: DynamoDBClient, table: string) {
    this.client = client;
    this.table = table;
  }
  private async get(pk: string, sk: string) {
    return (
      await this.client.send(
        new GetItemCommand({
          TableName: this.table,
          Key: key(pk, sk),
          ConsistentRead: true,
        }),
      )
    ).Item;
  }
  async ownerAccount(owner: string): Promise<AccountRecord> {
    const mapping = await this.get(`owner/${owner}`, "account");
    if (mapping) {
      const saved = await this.get(`account/${text(mapping, "id")}`, "account");
      if (!saved) throw new Error("The account owner mapping has no account.");
      const account = accountFrom(saved);
      if (account.owner !== owner)
        throw new Error("The account owner mapping is invalid.");
      return account;
    }
    const account: AccountRecord = {
      id: randomUUID(),
      owner,
      revision: 0,
      createdAt: new Date().toISOString(),
    };
    const create = new TransactWriteItemsCommand({
      ClientRequestToken: randomUUID(),
      TransactItems: [
        {
          Put: {
            TableName: this.table,
            Item: {
              ...key(`owner/${owner}`, "account"),
              id: { S: account.id },
            },
            ConditionExpression: "attribute_not_exists(pk)",
          },
        },
        {
          Put: {
            TableName: this.table,
            Item: {
              ...key(`account/${account.id}`, "account"),
              id: { S: account.id },
              owner: { S: owner },
              revision: { N: "0" },
              createdAt: { S: account.createdAt },
            },
            ConditionExpression: "attribute_not_exists(pk)",
          },
        },
      ],
    });
    for (let attempt = 0; ; attempt++) {
      try {
        await this.client.send(create);
        return account;
      } catch (error) {
        const reason = creationConflict(error);
        if (!reason) throw error;
        // A competing first visit can still be committing. Prefer its saved
        // account; retry only genuine contention, with the same idempotency token.
        const winner = await this.get(`owner/${owner}`, "account");
        if (winner) {
          const saved = await this.account(text(winner, "id"));
          if (saved.owner !== owner)
            throw new Error("The account owner mapping is invalid.");
          return saved;
        }
        if (reason !== "TransactionConflict" || attempt === 3) throw error;
        await delay(25 * 2 ** attempt * (0.5 + Math.random()));
      }
    }
  }
  async workspace(owner: string): Promise<AccountWorkspace> {
    // Query pages are consistent individually. The revision guards the entire
    // snapshot against concurrent assignment changes between pages.
    for (let attempt = 0; attempt < 3; attempt++) {
      const account = await this.ownerAccount(owner);
      const github: GitHubAccount[] = [];
      let cursor: Item | undefined;
      do {
        const page = await this.client.send(
          new QueryCommand({
            TableName: this.table,
            ConsistentRead: true,
            KeyConditionExpression: "pk = :pk AND begins_with(sk, :prefix)",
            ExpressionAttributeValues: {
              ":pk": { S: `account/${account.id}` },
              ":prefix": { S: "github/" },
            },
            ExclusiveStartKey: cursor,
          }),
        );
        github.push(...(page.Items ?? []).map(profileFrom));
        cursor = page.LastEvaluatedKey;
      } while (cursor);
      const latest = await this.account(account.id);
      if (latest.revision === account.revision) {
        github.sort((a, b) => a.login.localeCompare(b.login));
        return { account, github };
      }
    }
    return accountConflict();
  }
  async account(id: string): Promise<AccountRecord> {
    const item = await this.get(`account/${id}`, "account");
    if (!item) throw new Error("The registered licensing account is missing.");
    return accountFrom(item);
  }
  async saveAcquisition(
    accountId: string,
    attribution: AcquisitionAttribution,
  ) {
    const clean = sanitizeAcquisition(attribution);
    if (!clean) return;
    const pk = `account/${accountId}`;
    if (await this.get(pk, "acquisition")) return;
    const billing = await this.get(pk, "billing");
    if (
      billing?.data?.S &&
      (JSON.parse(billing.data.S) as SeatGatingBillingRecord).hasEverPaid
    )
      return;
    try {
      await this.mutate([
        {
          ConditionCheck: {
            TableName: this.table,
            Key: key(pk, "account"),
            ConditionExpression: "attribute_exists(pk)",
          },
        },
        this.billingVersionCheck(accountId, billing),
        {
          Put: {
            TableName: this.table,
            ConditionExpression: "attribute_not_exists(pk)",
            Item: {
              ...key(pk, "acquisition"),
              ...Object.fromEntries(
                Object.entries(clean).map(([k, v]) => [k, { S: v }]),
              ),
            },
          },
        },
      ]);
    } catch (error) {
      if (!(error instanceof AccountError && error.code === "account_changed"))
        throw error;
    }
  }
  async getAcquisition(accountId: string) {
    const item = await this.get(`account/${accountId}`, "acquisition");
    if (!item) return null;
    return sanitizeAcquisition(
      Object.fromEntries(Object.entries(item).map(([k, v]) => [k, v.S])),
    );
  }
  private revisionUpdate(account: AccountRecord): TransactWriteItem {
    return {
      Update: {
        TableName: this.table,
        Key: key(`account/${account.id}`, "account"),
        ConditionExpression: "#owner = :owner AND revision = :revision",
        UpdateExpression: "SET revision = revision + :one",
        ExpressionAttributeNames: {
          "#owner": "owner",
        },
        ExpressionAttributeValues: {
          ":owner": { S: account.owner },
          ":revision": { N: String(account.revision) },
          ":one": { N: "1" },
        },
      },
    };
  }
  private async mutate(items: TransactWriteItem[]) {
    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: items,
        }),
      );
    } catch (error) {
      if (conditionalFailure(error)) accountConflict();
      throw error;
    }
  }
  private async billingConditionCheck(
    accountId: string,
    now = Date.now(),
  ): Promise<TransactWriteItem> {
    const billingItem = await this.get(`account/${accountId}`, "billing");
    if (billingItem?.data?.S) {
      const billing = JSON.parse(billingItem.data.S) as SeatGatingBillingRecord;
      if (isSubscriptionSeatGated(billing, now)) {
        throw new AccountError(
          409,
          "subscription_active",
          "Manage GitHub seats in Billing while your commercial subscription is active.",
        );
      }
    }
    return this.billingVersionCheck(accountId, billingItem);
  }
  private billingVersionCheck(
    accountId: string,
    billingItem?: Item,
  ): TransactWriteItem {
    if (!billingItem) {
      return {
        ConditionCheck: {
          TableName: this.table,
          Key: key(`account/${accountId}`, "billing"),
          ConditionExpression: "attribute_not_exists(pk)",
        },
      };
    }
    if (billingItem.version?.N !== undefined) {
      return {
        ConditionCheck: {
          TableName: this.table,
          Key: key(`account/${accountId}`, "billing"),
          ConditionExpression: "version = :version",
          ExpressionAttributeValues: {
            ":version": { N: billingItem.version.N },
          },
        },
      };
    }
    return {
      ConditionCheck: {
        TableName: this.table,
        Key: key(`account/${accountId}`, "billing"),
        ConditionExpression: "attribute_exists(pk)",
      },
    };
  }
  async hasActiveSubscription(
    accountId: string,
    now = Date.now(),
  ): Promise<boolean> {
    const billingItem = await this.get(`account/${accountId}`, "billing");
    if (!billingItem?.data?.S) return false;
    return isSubscriptionSeatGated(
      JSON.parse(billingItem.data.S) as SeatGatingBillingRecord,
      now,
    );
  }
  async add(account: AccountRecord, profile: GitHubAccount) {
    const billingCheck = await this.billingConditionCheck(account.id);
    await this.mutate([
      this.revisionUpdate(account),
      billingCheck,
      {
        Put: {
          TableName: this.table,
          ConditionExpression: "attribute_not_exists(pk)",
          Item: {
            ...key(`account/${account.id}`, `github/${profile.id}`),
            id: { N: String(profile.id) },
            login: { S: profile.login },
            ...(profile.name === null ? {} : { name: { S: profile.name } }),
            ...(profile.email === null ? {} : { email: { S: profile.email } }),
          },
        },
      },
    ]);
  }
  async remove(account: AccountRecord, id: number) {
    const billingCheck = await this.billingConditionCheck(account.id);
    await this.mutate([
      this.revisionUpdate(account),
      billingCheck,
      {
        Delete: {
          TableName: this.table,
          Key: key(`account/${account.id}`, `github/${id}`),
          ConditionExpression: "attribute_exists(pk)",
        },
      },
    ]);
  }
  private async queryKeys(pk: string, prefix?: string) {
    const keys: { pk: string; sk: string }[] = [];
    let cursor: Item | undefined;
    do {
      const page = await this.client.send(
        new QueryCommand({
          TableName: this.table,
          ConsistentRead: true,
          KeyConditionExpression:
            "pk = :pk" + (prefix ? " AND begins_with(sk, :prefix)" : ""),
          ExpressionAttributeValues: {
            ":pk": { S: pk },
            ...(prefix ? { ":prefix": { S: prefix } } : {}),
          },
          ProjectionExpression: "pk, sk",
          ExclusiveStartKey: cursor,
        }),
      );
      for (const item of page.Items ?? []) {
        if (item.pk?.S && item.sk?.S)
          keys.push({ pk: item.pk.S, sk: item.sk.S });
      }
      cursor = page.LastEvaluatedKey;
    } while (cursor);
    return keys;
  }
  async deleteAccount(
    account: AccountRecord,
    beforeDelete?: () => Promise<void>,
    now = Date.now(),
  ) {
    const saved = await this.get(`account/${account.id}`, "account");
    if (!saved) accountConflict();
    const current = accountFrom(saved);
    if (
      current.owner !== account.owner ||
      current.revision !== account.revision
    )
      accountConflict();

    const installationRefs = await this.queryKeys(
      `account/${account.id}`,
      "installation/",
    );
    for (const ref of installationRefs) {
      const instId = ref.sk.slice("installation/".length);
      const instItem = await this.get(`installation/${instId}`, "value");
      if (!instItem?.data?.S) continue;
      const inst = JSON.parse(instItem.data.S) as {
        status?: string;
        pending?: unknown;
      };
      if (
        (inst.status !== "disconnected" && inst.status !== "removed") ||
        Boolean(inst.pending)
      ) {
        throw new AccountError(
          409,
          "active_installations",
          "Disconnect connected installations and remove unfinished setups before deleting your MAR account.",
        );
      }
    }

    const billingItem = await this.get(`account/${account.id}`, "billing");
    let billing: {
      subscriptionStatus?: string;
      hasEverPaid?: boolean;
      endedAt?: number | null;
      currentPeriodEnd?: number | null;
      stripeCustomerId?: string | null;
      stripeSubscriptionId?: string | null;
    } | null = null;
    if (billingItem?.data?.S) {
      billing = JSON.parse(billingItem.data.S);
      const status = billing?.subscriptionStatus;
      const activeStatuses = [
        "active",
        "trialing",
        "past_due",
        "unpaid",
        "paused",
      ];
      const canceledStillPaid =
        status === "canceled" &&
        Boolean(billing?.hasEverPaid) &&
        billing?.endedAt === null &&
        typeof billing?.currentPeriodEnd === "number" &&
        billing.currentPeriodEnd * 1000 > now;
      if ((status && activeStatuses.includes(status)) || canceledStillPaid) {
        throw new AccountError(
          409,
          "active_subscription",
          "Cancel your commercial subscription and wait for the billing period to end before deleting your MAR account.",
        );
      }
    }

    await beforeDelete?.();

    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: [
            {
              Delete: {
                TableName: this.table,
                Key: key(`owner/${account.owner}`, "account"),
                ConditionExpression: "id = :id",
                ExpressionAttributeValues: {
                  ":id": { S: account.id },
                },
              },
            },
            {
              Delete: {
                TableName: this.table,
                Key: key(`account/${account.id}`, "account"),
                ConditionExpression: "#owner = :owner AND revision = :revision",
                ExpressionAttributeNames: { "#owner": "owner" },
                ExpressionAttributeValues: {
                  ":owner": { S: account.owner },
                  ":revision": { N: String(account.revision) },
                },
              },
            },
          ],
        }),
      );
    } catch (error) {
      if (conditionalFailure(error)) accountConflict();
      throw error;
    }

    const toDelete: { pk: string; sk: string }[] = [];
    for (const item of await this.queryKeys(`account/${account.id}`)) {
      if (item.sk !== "account") toDelete.push(item);
    }
    for (const prefix of [
      `billing-pending-seat/${account.id}`,
      `billing-op/${account.id}`,
      `billing-quote/${account.id}`,
    ]) {
      toDelete.push(...(await this.queryKeys(prefix)));
    }
    toDelete.push({ pk: `trial/${account.id}`, sk: "value" });
    toDelete.push({ pk: "billing-active", sk: account.id });
    toDelete.push({ pk: `billing-lock/${account.id}`, sk: "value" });
    if (billing?.stripeCustomerId) {
      toDelete.push({
        pk: `stripe-customer/${billing.stripeCustomerId}`,
        sk: "value",
      });
    }
    if (billing?.stripeSubscriptionId) {
      toDelete.push({
        pk: `stripe-subscription/${billing.stripeSubscriptionId}`,
        sk: "value",
      });
    }

    for (let i = 0; i < toDelete.length; i += 10) {
      await Promise.all(
        toDelete.slice(i, i + 10).map((item) =>
          this.client.send(
            new DeleteItemCommand({
              TableName: this.table,
              Key: key(item.pk, item.sk),
            }),
          ),
        ),
      );
    }
  }
  async limitLookup(owner: string) {
    const { LicenseStore } = await import("./license-store.ts");
    try {
      await new LicenseStore(this.client, this.table).limit(
        `profile-owner/${owner}`,
        Date.now(),
        60,
        3_600_000,
      );
    } catch (error) {
      if (error instanceof AccountError && error.status === 429)
        throw new AccountError(
          429,
          "vendor_limit",
          "MAR hourly limit for GitHub profile lookups and installation authorizations reached. Retry after the indicated delay.",
          error.retryAfter,
        );
      throw error;
    }
    const minute = Math.floor(Date.now() / 60_000);
    try {
      await this.client.send(
        new UpdateItemCommand({
          TableName: this.table,
          Key: key(`lookup/${owner}`, String(minute)),
          UpdateExpression: "SET expiresAt = :expiry ADD attempts :one",
          ConditionExpression:
            "attribute_not_exists(attempts) OR attempts < :limit",
          ExpressionAttributeValues: {
            ":expiry": { N: String(minute * 60 + 120) },
            ":one": { N: "1" },
            ":limit": { N: "20" },
          },
        }),
      );
    } catch (error) {
      if (conditionalFailure(error))
        throw new AccountError(
          429,
          "lookup_limit",
          "Too many lookups. Wait a minute, then try again.",
        );
      throw error;
    }
  }
}

let store: DynamoAccountStore | undefined;
export function accountStore(): DynamoAccountStore {
  if (store) return store;
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table)
    throw new Error("Website account storage is not configured.");
  store = new DynamoAccountStore(
    new DynamoDBClient({
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    }),
    table,
  );
  return store;
}
