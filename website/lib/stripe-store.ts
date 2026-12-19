import {
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  type AttributeValue,
  type TransactWriteItem,
} from "@aws-sdk/client-dynamodb";
import { randomUUID } from "node:crypto";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type GitHubAccount,
} from "./account.ts";
import { licenseFailureDetails } from "./license-errors.ts";
import type { AccountTrial } from "./licensing.ts";
import type {
  AccountBillingRecord,
  ActiveBillingEntry,
  BillingOperation,
  PendingSeatRecord,
  ProrationQuote,
  WebhookEventRecord,
} from "./stripe-types.ts";

type Item = Record<string, AttributeValue>;

export type Stored<T> = {
  pk: string;
  sk: string;
  version: number;
  data: T;
};

export type BillingLease = Stored<{ token: string; until: number }> & {
  afterUnlock: Array<() => Promise<void>>;
};

const key = (pk: string, sk: string) => ({ pk: { S: pk }, sk: { S: sk } });

function decodeStored<T>(item: Item): Stored<T> {
  const version = Number(item.version?.N);
  if (
    !item.pk?.S ||
    !item.sk?.S ||
    !item.data?.S ||
    !Number.isSafeInteger(version)
  ) {
    throw new Error("Invalid billing store record.");
  }
  return {
    pk: item.pk.S,
    sk: item.sk.S,
    version,
    data: JSON.parse(item.data.S) as T,
  };
}

function textAttr(item: Item, field: string): string {
  const value = item[field]?.S;
  if (value === undefined) throw new Error(`Missing text field: ${field}`);
  return value;
}

function numberAttr(item: Item, field: string): number {
  const value = Number(item[field]?.N);
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new Error(`Invalid number field: ${field}`);
  }
  return value;
}

function accountFrom(item: Item): AccountRecord {
  return {
    id: textAttr(item, "id"),
    owner: textAttr(item, "owner"),
    revision: numberAttr(item, "revision"),
    createdAt: textAttr(item, "createdAt"),
  };
}

function profileFrom(item: Item): GitHubAccount {
  return {
    id: numberAttr(item, "id"),
    login: textAttr(item, "login"),
    name: item.name?.S ?? null,
    email: item.email?.S ?? null,
  };
}

function isConditionalFailure(error: unknown): boolean {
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

function billingBusy(): never {
  throw new AccountError(
    429,
    "billing_busy",
    "Billing updates are currently in progress for this account. Retry shortly.",
    2,
  );
}

export class StripeBillingStore {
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

  private async getItem(pk: string, sk: string): Promise<Item | undefined> {
    const result = await this.client.send(
      new GetItemCommand({
        TableName: this.table,
        Key: key(pk, sk),
        ConsistentRead: true,
      }),
    );
    return result.Item;
  }

  async getStored<T>(pk: string, sk = "value"): Promise<Stored<T> | null> {
    const item = await this.getItem(pk, sk);
    return item ? decodeStored<T>(item) : null;
  }

  async listStored<T>(
    pk: string,
    prefix = "",
    limit?: number,
  ): Promise<Stored<T>[]> {
    const records: Stored<T>[] = [];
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
          Limit: limit ? limit - records.length : 100,
          ExclusiveStartKey: cursor,
        }),
      );
      records.push(...(page.Items ?? []).map((item) => decodeStored<T>(item)));
      cursor = page.LastEvaluatedKey;
    } while (cursor && (!limit || records.length < limit));
    return records;
  }

  private leaseConditionCheck(lease: BillingLease): TransactWriteItem {
    return {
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
    };
  }

  private versionedPut<T>(
    pk: string,
    sk: string,
    data: T,
    before: Stored<T> | null,
    extraAttrs: Record<string, AttributeValue> = {},
  ): TransactWriteItem {
    return {
      Put: {
        TableName: this.table,
        ConditionExpression: before
          ? "version = :version"
          : "attribute_not_exists(pk)",
        ...(before
          ? {
              ExpressionAttributeValues: {
                ":version": { N: String(before.version) },
              },
            }
          : {}),
        Item: {
          ...key(pk, sk),
          version: { N: String((before?.version ?? -1) + 1) },
          data: { S: JSON.stringify(data) },
          ...extraAttrs,
        },
      },
    };
  }

  private versionedDelete<T>(
    pk: string,
    sk: string,
    before: Stored<T>,
  ): TransactWriteItem {
    return {
      Delete: {
        TableName: this.table,
        Key: key(pk, sk),
        ConditionExpression: "version = :version",
        ExpressionAttributeValues: {
          ":version": { N: String(before.version) },
        },
      },
    };
  }

  private async transact(
    items: TransactWriteItem[],
    lease?: BillingLease,
    onConflict: () => never = accountConflict,
  ) {
    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: [
            ...(lease ? [this.leaseConditionCheck(lease)] : []),
            ...items,
          ],
        }),
      );
    } catch (error) {
      if (isConditionalFailure(error)) onConflict();
      throw error;
    }
  }

  async withBillingLock<T>(
    accountId: string,
    run: (lease: BillingLease) => Promise<T>,
  ): Promise<T> {
    const pk = `billing-lock/${accountId}`;
    const previous = await this.getStored<{ token: string; until: number }>(pk);
    const nowMs = this.now();
    if (previous && previous.data.until > nowMs) billingBusy();

    const leaseData = { token: randomUUID(), until: nowMs + 120_000 };
    const lease: BillingLease = {
      pk,
      sk: "value",
      version: (previous?.version ?? -1) + 1,
      data: leaseData,
      afterUnlock: [],
    };

    try {
      await this.transact(
        [
          this.versionedPut(pk, "value", leaseData, previous, {
            leaseUntil: { N: String(leaseData.until) },
          }),
        ],
        undefined,
        billingBusy,
      );
    } catch (error) {
      if (error instanceof AccountError && error.status === 429) throw error;
      throw error;
    }

    try {
      return await run(lease);
    } finally {
      try {
        const released = { ...leaseData, until: 0 };
        await this.transact([
          this.versionedPut(pk, "value", released, lease, {
            leaseUntil: { N: "0" },
          }),
        ]);
      } catch (error) {
        if (!(error instanceof AccountError && error.status === 409)) {
          console.error(
            JSON.stringify({
              level: "error",
              event: "billing_lock_release_failed",
              lease_expires_at: new Date(lease.data.until).toISOString(),
              ...licenseFailureDetails(error),
            }),
          );
        }
      }
      for (const callback of lease.afterUnlock) {
        try {
          await callback();
        } catch (error) {
          console.error(
            JSON.stringify({
              level: "error",
              event: "billing_after_unlock_failed",
              ...licenseFailureDetails(error),
            }),
          );
        }
      }
    }
  }

  async assertLeaseHeld(lease: BillingLease): Promise<void> {
    const current = await this.getStored<{ token: string; until: number }>(
      lease.pk,
    );
    if (
      !current ||
      current.data.token !== lease.data.token ||
      lease.data.until - this.now() < 10_000
    ) {
      billingBusy();
    }
  }

  async getAccount(accountId: string): Promise<AccountRecord> {
    const item = await this.getItem(`account/${accountId}`, "account");
    if (!item) {
      throw new Error("The licensing account record is missing.");
    }
    return accountFrom(item);
  }

  async getWorkspaceByAccountId(accountId: string): Promise<{
    account: AccountRecord;
    github: GitHubAccount[];
  }> {
    for (let attempt = 0; attempt < 3; attempt++) {
      const account = await this.getAccount(accountId);
      const github: GitHubAccount[] = [];
      let cursor: Item | undefined;
      do {
        const page = await this.client.send(
          new QueryCommand({
            TableName: this.table,
            ConsistentRead: true,
            KeyConditionExpression: "pk = :pk AND begins_with(sk, :prefix)",
            ExpressionAttributeValues: {
              ":pk": { S: `account/${accountId}` },
              ":prefix": { S: "github/" },
            },
            ExclusiveStartKey: cursor,
          }),
        );
        github.push(...(page.Items ?? []).map(profileFrom));
        cursor = page.LastEvaluatedKey;
      } while (cursor);
      const latest = await this.getAccount(accountId);
      if (latest.revision === account.revision) {
        github.sort((a, b) => a.login.localeCompare(b.login));
        return { account, github };
      }
    }
    return accountConflict();
  }

  async getTrial(accountId: string): Promise<AccountTrial> {
    const trial = await this.getStored<{ started: string }>(
      `trial/${accountId}`,
    );
    if (!trial) return { status: "trial_not_started" };
    const endMs = Date.parse(trial.data.started) + 14 * 24 * 60 * 60 * 1000;
    const endIso = new Date(endMs).toISOString();
    return {
      status: endMs > this.now() ? "trial_active" : "trial_expired",
      trial_started_at: trial.data.started,
      trial_ends_at: endIso,
    };
  }

  async getBilling(
    accountId: string,
  ): Promise<Stored<AccountBillingRecord> | null> {
    return this.getStored<AccountBillingRecord>(
      `account/${accountId}`,
      "billing",
    );
  }

  async saveBilling(
    record: AccountBillingRecord,
    before: Stored<AccountBillingRecord> | null,
    options?: {
      lease?: BillingLease;
      ensureCustomerIndex?: boolean;
      ensureSubscriptionIndex?: boolean;
      updateActiveIndex?: boolean;
    },
  ): Promise<Stored<AccountBillingRecord>> {
    const items: TransactWriteItem[] = [
      this.versionedPut(
        `account/${record.accountId}`,
        "billing",
        record,
        before,
      ),
    ];

    if (options?.ensureCustomerIndex && record.stripeCustomerId) {
      const existingCustomer = await this.getStored<{ accountId: string }>(
        `stripe-customer/${record.stripeCustomerId}`,
      );
      if (!existingCustomer) {
        items.push(
          this.versionedPut(
            `stripe-customer/${record.stripeCustomerId}`,
            "value",
            { accountId: record.accountId },
            null,
          ),
        );
      } else if (existingCustomer.data.accountId !== record.accountId) {
        throw new Error(
          "Stripe customer ID is already bound to another account.",
        );
      }
    }

    if (options?.ensureSubscriptionIndex && record.stripeSubscriptionId) {
      const existingSub = await this.getStored<{ accountId: string }>(
        `stripe-subscription/${record.stripeSubscriptionId}`,
      );
      if (!existingSub) {
        items.push(
          this.versionedPut(
            `stripe-subscription/${record.stripeSubscriptionId}`,
            "value",
            { accountId: record.accountId },
            null,
          ),
        );
      } else if (existingSub.data.accountId !== record.accountId) {
        throw new Error(
          "Stripe subscription ID is already bound to another account.",
        );
      }
    }

    if (options?.updateActiveIndex !== false) {
      const existingActive = await this.getStored<ActiveBillingEntry>(
        "billing-active",
        record.accountId,
      );
      const entry: ActiveBillingEntry = {
        accountId: record.accountId,
        stripeCustomerId: record.stripeCustomerId,
        stripeSubscriptionId: record.stripeSubscriptionId,
        lastReconciledAt: record.lastReconciledAt,
        updatedAtMs: record.updatedAt,
      };
      items.push(
        this.versionedPut(
          "billing-active",
          record.accountId,
          entry,
          existingActive,
        ),
      );
    }

    await this.transact(items, options?.lease);
    return {
      pk: `account/${record.accountId}`,
      sk: "billing",
      version: (before?.version ?? -1) + 1,
      data: record,
    };
  }

  async findAccountIdByCustomer(customerId: string): Promise<string | null> {
    const saved = await this.getStored<{ accountId: string }>(
      `stripe-customer/${customerId}`,
    );
    return saved?.data.accountId ?? null;
  }

  async findAccountIdBySubscription(
    subscriptionId: string,
  ): Promise<string | null> {
    const saved = await this.getStored<{ accountId: string }>(
      `stripe-subscription/${subscriptionId}`,
    );
    return saved?.data.accountId ?? null;
  }

  async getQuote(
    accountId: string,
    quoteId: string,
  ): Promise<Stored<ProrationQuote> | null> {
    return this.getStored<ProrationQuote>(
      `billing-quote/${accountId}`,
      quoteId,
    );
  }

  async saveQuote(
    quote: ProrationQuote,
    before: Stored<ProrationQuote> | null = null,
    lease?: BillingLease,
  ): Promise<Stored<ProrationQuote>> {
    const expiresAt = Math.ceil((quote.expiresAtMs + 86_400_000) / 1000);
    await this.transact(
      [
        this.versionedPut(
          `billing-quote/${quote.accountId}`,
          quote.quoteId,
          quote,
          before,
          { expiresAt: { N: String(expiresAt) } },
        ),
      ],
      lease,
    );
    return {
      pk: `billing-quote/${quote.accountId}`,
      sk: quote.quoteId,
      version: (before?.version ?? -1) + 1,
      data: quote,
    };
  }

  async getOperation(
    accountId: string,
    operationId: string,
  ): Promise<Stored<BillingOperation> | null> {
    return this.getStored<BillingOperation>(
      `billing-op/${accountId}`,
      operationId,
    );
  }

  async saveOperation(
    op: BillingOperation,
    before: Stored<BillingOperation> | null = null,
    lease?: BillingLease,
  ): Promise<Stored<BillingOperation>> {
    const terminal =
      op.status === "succeeded" ||
      op.status === "failed" ||
      op.status === "expired";
    const extra: Record<string, AttributeValue> = terminal
      ? {
          expiresAt: {
            N: String(Math.ceil((op.updatedAtMs + 90 * 86_400_000) / 1000)),
          },
        }
      : {};
    await this.transact(
      [
        this.versionedPut(
          `billing-op/${op.accountId}`,
          op.operationId,
          op,
          before,
          extra,
        ),
      ],
      lease,
    );
    return {
      pk: `billing-op/${op.accountId}`,
      sk: op.operationId,
      version: (before?.version ?? -1) + 1,
      data: op,
    };
  }

  async getPendingSeat(
    accountId: string,
    githubId: number,
  ): Promise<Stored<PendingSeatRecord> | null> {
    return this.getStored<PendingSeatRecord>(
      `billing-pending-seat/${accountId}`,
      String(githubId),
    );
  }

  async listPendingSeats(
    accountId: string,
  ): Promise<Stored<PendingSeatRecord>[]> {
    return this.listStored<PendingSeatRecord>(
      `billing-pending-seat/${accountId}`,
    );
  }

  async savePendingSeat(
    pending: PendingSeatRecord,
    before: Stored<PendingSeatRecord> | null = null,
    lease?: BillingLease,
  ): Promise<Stored<PendingSeatRecord>> {
    await this.transact(
      [
        this.versionedPut(
          `billing-pending-seat/${pending.accountId}`,
          String(pending.githubAccount.id),
          pending,
          before,
        ),
      ],
      lease,
    );
    return {
      pk: `billing-pending-seat/${pending.accountId}`,
      sk: String(pending.githubAccount.id),
      version: (before?.version ?? -1) + 1,
      data: pending,
    };
  }

  async deletePendingSeat(
    before: Stored<PendingSeatRecord>,
    lease?: BillingLease,
  ): Promise<void> {
    await this.transact(
      [this.versionedDelete(before.pk, before.sk, before)],
      lease,
    );
  }

  async commitPreStripeSeatMutation(params: {
    lease: BillingLease;
    quote: ProrationQuote;
    beforeQuote: Stored<ProrationQuote>;
    operation: BillingOperation;
    pendingSeat: PendingSeatRecord;
  }): Promise<{
    quote: Stored<ProrationQuote>;
    operation: Stored<BillingOperation>;
    pendingSeat: Stored<PendingSeatRecord>;
  }> {
    const consumedQuote: ProrationQuote = {
      ...params.quote,
      status: "consumed",
    };
    const expiresAt = Math.ceil(
      (consumedQuote.expiresAtMs + 86_400_000) / 1000,
    );
    await this.transact(
      [
        this.versionedPut(
          `billing-quote/${consumedQuote.accountId}`,
          consumedQuote.quoteId,
          consumedQuote,
          params.beforeQuote,
          { expiresAt: { N: String(expiresAt) } },
        ),
        this.versionedPut(
          `billing-op/${params.operation.accountId}`,
          params.operation.operationId,
          params.operation,
          null,
        ),
        this.versionedPut(
          `billing-pending-seat/${params.pendingSeat.accountId}`,
          String(params.pendingSeat.githubAccount.id),
          params.pendingSeat,
          null,
        ),
      ],
      params.lease,
    );
    return {
      quote: {
        pk: params.beforeQuote.pk,
        sk: params.beforeQuote.sk,
        version: params.beforeQuote.version + 1,
        data: consumedQuote,
      },
      operation: {
        pk: `billing-op/${params.operation.accountId}`,
        sk: params.operation.operationId,
        version: 0,
        data: params.operation,
      },
      pendingSeat: {
        pk: `billing-pending-seat/${params.pendingSeat.accountId}`,
        sk: String(params.pendingSeat.githubAccount.id),
        version: 0,
        data: params.pendingSeat,
      },
    };
  }

  async commitSeatAssignmentTx(params: {
    lease: BillingLease;
    account: AccountRecord;
    githubAccount: GitHubAccount;
    mode: "add" | "remove";
    billing: AccountBillingRecord;
    beforeBilling: Stored<AccountBillingRecord>;
    operation?: BillingOperation;
    beforeOperation?: Stored<BillingOperation> | null;
    deletePendingSeat?: Stored<PendingSeatRecord>;
  }): Promise<Stored<AccountBillingRecord>> {
    const items: TransactWriteItem[] = [
      {
        Update: {
          TableName: this.table,
          Key: key(`account/${params.account.id}`, "account"),
          ConditionExpression: "#owner = :owner AND revision = :revision",
          UpdateExpression: "SET revision = revision + :one",
          ExpressionAttributeNames: { "#owner": "owner" },
          ExpressionAttributeValues: {
            ":owner": { S: params.account.owner },
            ":revision": { N: String(params.account.revision) },
            ":one": { N: "1" },
          },
        },
      },
      params.mode === "add"
        ? {
            Put: {
              TableName: this.table,
              ConditionExpression: "attribute_not_exists(pk)",
              Item: {
                ...key(
                  `account/${params.account.id}`,
                  `github/${params.githubAccount.id}`,
                ),
                id: { N: String(params.githubAccount.id) },
                login: { S: params.githubAccount.login },
                ...(params.githubAccount.name === null
                  ? {}
                  : { name: { S: params.githubAccount.name } }),
                ...(params.githubAccount.email === null
                  ? {}
                  : { email: { S: params.githubAccount.email } }),
              },
            },
          }
        : {
            Delete: {
              TableName: this.table,
              Key: key(
                `account/${params.account.id}`,
                `github/${params.githubAccount.id}`,
              ),
              ConditionExpression: "attribute_exists(pk)",
            },
          },
      this.versionedPut(
        `account/${params.billing.accountId}`,
        "billing",
        params.billing,
        params.beforeBilling,
      ),
    ];

    if (params.operation) {
      const terminal =
        params.operation.status === "succeeded" ||
        params.operation.status === "failed" ||
        params.operation.status === "expired";
      items.push(
        this.versionedPut(
          `billing-op/${params.operation.accountId}`,
          params.operation.operationId,
          params.operation,
          params.beforeOperation ?? null,
          terminal
            ? {
                expiresAt: {
                  N: String(
                    Math.ceil(
                      (params.operation.updatedAtMs + 90 * 86_400_000) / 1000,
                    ),
                  ),
                },
              }
            : {},
        ),
      );
    }

    if (params.deletePendingSeat) {
      items.push(
        this.versionedDelete(
          params.deletePendingSeat.pk,
          params.deletePendingSeat.sk,
          params.deletePendingSeat,
        ),
      );
    }

    await this.transact(items, params.lease);
    return {
      pk: `account/${params.billing.accountId}`,
      sk: "billing",
      version: params.beforeBilling.version + 1,
      data: params.billing,
    };
  }

  async reconcileBillingTx(params: {
    lease: BillingLease;
    billing: AccountBillingRecord;
    beforeBilling: Stored<AccountBillingRecord> | null;
    ensureSubscriptionIndex?: boolean;
    promoteSeats?: Array<{
      account: AccountRecord;
      pending: Stored<PendingSeatRecord>;
      operation?: Stored<BillingOperation> | null;
      alreadySelected: boolean;
    }>;
    voidPendingSeats?: Array<{
      pending: Stored<PendingSeatRecord>;
      operation?: Stored<BillingOperation> | null;
      failureCode?: string;
    }>;
    updatePendingSeats?: Array<{
      pending: Stored<PendingSeatRecord>;
      next: PendingSeatRecord;
      operation?: Stored<BillingOperation> | null;
      nextOperation?: BillingOperation;
    }>;
  }): Promise<Stored<AccountBillingRecord>> {
    const items: TransactWriteItem[] = [
      this.versionedPut(
        `account/${params.billing.accountId}`,
        "billing",
        params.billing,
        params.beforeBilling,
      ),
    ];

    if (params.ensureSubscriptionIndex && params.billing.stripeSubscriptionId) {
      const existingSub = await this.getStored<{ accountId: string }>(
        `stripe-subscription/${params.billing.stripeSubscriptionId}`,
      );
      if (!existingSub) {
        items.push(
          this.versionedPut(
            `stripe-subscription/${params.billing.stripeSubscriptionId}`,
            "value",
            { accountId: params.billing.accountId },
            null,
          ),
        );
      } else if (existingSub.data.accountId !== params.billing.accountId) {
        throw new Error(
          "Stripe subscription ID is already bound to another account.",
        );
      }
    }

    const existingActive = await this.getStored<ActiveBillingEntry>(
      "billing-active",
      params.billing.accountId,
    );
    items.push(
      this.versionedPut(
        "billing-active",
        params.billing.accountId,
        {
          accountId: params.billing.accountId,
          stripeCustomerId: params.billing.stripeCustomerId,
          stripeSubscriptionId: params.billing.stripeSubscriptionId,
          lastReconciledAt: params.billing.lastReconciledAt,
          updatedAtMs: params.billing.updatedAt,
        },
        existingActive,
      ),
    );

    const nowMs = this.now();
    const terminalOpExpiry = Math.ceil((nowMs + 90 * 86_400_000) / 1000);
    let bumpedRevision = false;
    let currentAccount: AccountRecord | undefined;

    for (const promo of params.promoteSeats ?? []) {
      if (!promo.alreadySelected) {
        if (!bumpedRevision) {
          currentAccount = promo.account;
          items.push({
            Update: {
              TableName: this.table,
              Key: key(`account/${promo.account.id}`, "account"),
              ConditionExpression: "#owner = :owner AND revision = :revision",
              UpdateExpression: "SET revision = revision + :one",
              ExpressionAttributeNames: { "#owner": "owner" },
              ExpressionAttributeValues: {
                ":owner": { S: promo.account.owner },
                ":revision": { N: String(promo.account.revision) },
                ":one": { N: "1" },
              },
            },
          });
          bumpedRevision = true;
        } else if (currentAccount && currentAccount.id !== promo.account.id) {
          throw new Error("Cross-account seat promotion is not allowed.");
        }
        const profile = promo.pending.data.githubAccount;
        items.push({
          Put: {
            TableName: this.table,
            ConditionExpression: "attribute_not_exists(pk)",
            Item: {
              ...key(`account/${promo.account.id}`, `github/${profile.id}`),
              id: { N: String(profile.id) },
              login: { S: profile.login },
              ...(profile.name === null ? {} : { name: { S: profile.name } }),
              ...(profile.email === null
                ? {}
                : { email: { S: profile.email } }),
            },
          },
        });
      }
      items.push(
        this.versionedDelete(promo.pending.pk, promo.pending.sk, promo.pending),
      );
      if (promo.operation) {
        items.push(
          this.versionedPut(
            promo.operation.pk,
            promo.operation.sk,
            {
              ...promo.operation.data,
              status: "succeeded",
              updatedAtMs: nowMs,
            },
            promo.operation,
            { expiresAt: { N: String(terminalOpExpiry) } },
          ),
        );
      }
    }

    for (const voided of params.voidPendingSeats ?? []) {
      items.push(
        this.versionedDelete(
          voided.pending.pk,
          voided.pending.sk,
          voided.pending,
        ),
      );
      if (voided.operation) {
        items.push(
          this.versionedPut(
            voided.operation.pk,
            voided.operation.sk,
            {
              ...voided.operation.data,
              status: "failed",
              ...(voided.failureCode
                ? { failureCode: voided.failureCode }
                : {}),
              updatedAtMs: nowMs,
            },
            voided.operation,
            { expiresAt: { N: String(terminalOpExpiry) } },
          ),
        );
      }
    }

    for (const upd of params.updatePendingSeats ?? []) {
      items.push(
        this.versionedPut(
          upd.pending.pk,
          upd.pending.sk,
          upd.next,
          upd.pending,
        ),
      );
      if (upd.operation && upd.nextOperation) {
        items.push(
          this.versionedPut(
            upd.operation.pk,
            upd.operation.sk,
            upd.nextOperation,
            upd.operation,
          ),
        );
      }
    }

    await this.transact(items, params.lease);
    return {
      pk: `account/${params.billing.accountId}`,
      sk: "billing",
      version: (params.beforeBilling?.version ?? -1) + 1,
      data: params.billing,
    };
  }

  async beginWebhookEvent(
    eventId: string,
    type: string,
    created: number,
  ): Promise<{
    outcome: "acquired" | "duplicate" | "in_progress";
    record?: Stored<WebhookEventRecord>;
  }> {
    const pk = `stripe-event/${eventId}`;
    const existing = await this.getStored<WebhookEventRecord>(pk);
    const nowMs = this.now();
    const expiresAt = Math.ceil((nowMs + 90 * 86_400_000) / 1000);

    if (existing) {
      if (existing.data.status === "processed") {
        return { outcome: "duplicate" };
      }
      if (
        existing.data.status === "processing" &&
        nowMs - existing.data.startedAtMs < 120_000
      ) {
        return { outcome: "in_progress" };
      }
    }

    const record: WebhookEventRecord = {
      eventId,
      type,
      created,
      status: "processing",
      startedAtMs: nowMs,
    };

    try {
      await this.transact([
        this.versionedPut(pk, "value", record, existing, {
          expiresAt: { N: String(expiresAt) },
        }),
      ]);
      return {
        outcome: "acquired",
        record: {
          pk,
          sk: "value",
          version: (existing?.version ?? -1) + 1,
          data: record,
        },
      };
    } catch (error) {
      if (error instanceof AccountError && error.status === 409) {
        const current = await this.getStored<WebhookEventRecord>(pk);
        if (current?.data.status === "processed") {
          return { outcome: "duplicate" };
        }
        return { outcome: "in_progress" };
      }
      throw error;
    }
  }

  async finishWebhookEvent(
    before: Stored<WebhookEventRecord>,
    status: "processed" | "failed",
  ): Promise<void> {
    const nowMs = this.now();
    const expiresAt = Math.ceil((nowMs + 90 * 86_400_000) / 1000);
    await this.transact([
      this.versionedPut(
        before.pk,
        before.sk,
        {
          ...before.data,
          status,
          processedAtMs: nowMs,
        },
        before,
        { expiresAt: { N: String(expiresAt) } },
      ),
    ]);
  }

  async listActiveBilling(limit = 200): Promise<Stored<ActiveBillingEntry>[]> {
    return this.listStored<ActiveBillingEntry>("billing-active", "", limit);
  }

  async listActiveBillingPage(options?: {
    limit?: number;
    cursor?: Record<string, AttributeValue>;
  }): Promise<{
    items: Stored<ActiveBillingEntry>[];
    nextCursor?: Record<string, AttributeValue>;
  }> {
    const page = await this.client.send(
      new QueryCommand({
        TableName: this.table,
        ConsistentRead: true,
        KeyConditionExpression: "pk = :pk",
        ExpressionAttributeValues: { ":pk": { S: "billing-active" } },
        Limit: options?.limit ?? 100,
        ExclusiveStartKey: options?.cursor,
      }),
    );
    return {
      items: (page.Items ?? []).map((item) =>
        decodeStored<ActiveBillingEntry>(item),
      ),
      nextCursor: page.LastEvaluatedKey,
    };
  }
}
