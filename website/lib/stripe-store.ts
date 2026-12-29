import type { TransactWriteItem } from "@aws-sdk/client-dynamodb";
import {
  accountFrom,
  deleteProfile,
  putProfile,
  readWorkspace,
  revisionUpdate,
} from "./account-store.ts";
import { getItem, queryPage, type Item } from "./dynamodb.ts";
import { VersionedStore, type Lease, type Stored } from "./versioned-store.ts";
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

export type { Stored };
export type BillingLease = Lease & { afterUnlock: Array<() => Promise<void>> };

function billingBusy(): never {
  throw new AccountError(
    429,
    "billing_busy",
    "Billing updates are currently in progress for this account. Retry shortly.",
    2,
  );
}

export class StripeBillingStore extends VersionedStore {
  protected readonly invalidRecord = "Invalid billing store record.";
  protected readonly onConflict = accountConflict;

  async withBillingLock<T>(
    accountId: string,
    run: (lease: BillingLease) => Promise<T>,
  ): Promise<T> {
    const afterUnlock: BillingLease["afterUnlock"] = [];
    try {
      return await this.withLease(
        `billing-lock/${accountId}`,
        this.now,
        billingBusy,
        "billing_lock_release_failed",
        (lease) => run({ ...lease, afterUnlock }),
      );
    } finally {
      for (const callback of afterUnlock) {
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

  assertLeaseHeld(lease: BillingLease) {
    return this.checkLease(lease, 10_000, billingBusy);
  }

  async getAccount(accountId: string): Promise<AccountRecord> {
    const item = await getItem(
      this.client,
      this.table,
      `account/${accountId}`,
      "account",
    );
    if (!item) {
      throw new Error("The licensing account record is missing.");
    }
    return accountFrom(item, "billing");
  }

  getWorkspaceByAccountId(accountId: string) {
    const load = () => this.getAccount(accountId);
    return readWorkspace(this.client, this.table, "billing", load, load);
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
    const extra: Item = terminal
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
      revisionUpdate(this.table, params.account),
      params.mode === "add"
        ? putProfile(this.table, params.account.id, params.githubAccount)
        : deleteProfile(this.table, params.account.id, params.githubAccount.id),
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
          items.push(revisionUpdate(this.table, promo.account));
          bumpedRevision = true;
        } else if (currentAccount && currentAccount.id !== promo.account.id) {
          throw new Error("Cross-account seat promotion is not allowed.");
        }
        items.push(
          putProfile(
            this.table,
            promo.account.id,
            promo.pending.data.githubAccount,
          ),
        );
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
    cursor?: Item;
  }): Promise<{
    items: Stored<ActiveBillingEntry>[];
    nextCursor?: Item;
  }> {
    const page = await queryPage(this.client, this.table, "billing-active", {
      limit: options?.limit ?? 100,
      cursor: options?.cursor,
    });
    return {
      items: (page.Items ?? []).map((item) =>
        this.decodeStored<ActiveBillingEntry>(item),
      ),
      nextCursor: page.LastEvaluatedKey,
    };
  }
}
