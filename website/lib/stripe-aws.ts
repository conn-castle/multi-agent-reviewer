import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { publicGitHubAccount } from "./account-http.ts";
import { accountStore } from "./account-store.ts";
import type { BillingLicense } from "./licensing.ts";
import {
  captureServerConversion,
  serverAnalyticsEnabled,
} from "./server-analytics.ts";
import { StripeBillingService } from "./stripe-billing.ts";
import {
  loadStripeWebhookSecret,
  stripeGatewayFromEnv,
  stripePortalConfigurationId,
  stripePriceId,
} from "./stripe-config.ts";
import { StripeBillingStore } from "./stripe-store.ts";
import type { ReconcileSummary } from "./stripe-types.ts";
import {
  processStripeWebhook,
  type WebhookProcessResult,
} from "./stripe-webhook.ts";

let storeSingleton: { key: string; store: StripeBillingStore } | undefined;

export function stripeBillingStore(): StripeBillingStore {
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table) {
    throw new Error("Website billing storage is not configured.");
  }
  const key = JSON.stringify([
    region,
    table,
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
  ]);
  if (!storeSingleton || storeSingleton.key !== key) {
    storeSingleton = {
      key,
      store: new StripeBillingStore(
        new DynamoDBClient({
          region,
          maxAttempts: 2,
          requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
        }),
        table,
      ),
    };
  }
  return storeSingleton.store;
}

export async function stripeBillingService(): Promise<StripeBillingService> {
  const stripe = await stripeGatewayFromEnv();
  const getAcquisition = (id: string) => accountStore().getAcquisition(id);
  return new StripeBillingService({
    store: stripeBillingStore(),
    stripe,
    priceId: stripePriceId(),
    portalConfigurationId: stripePortalConfigurationId(),
    lookupGitHub: (login) => publicGitHubAccount(login, false),
    limitLookup: (owner) => accountStore().limitLookup(owner),
    getAcquisition: serverAnalyticsEnabled() ? getAcquisition : undefined,
    onFirstPayment: (id, properties) =>
      captureServerConversion(
        "first_payment_received",
        id,
        getAcquisition,
        properties,
      ),
  });
}

/**
 * Drop-in `LicensingDependencies.billing` hook for `website/lib/licensing-aws.ts`
 * (Stream 2B). Reads only DynamoDB (`account/<id>` `sk="billing"` + `github/*`)
 * without synchronously polling Stripe on every `GET /api/license`.
 */
export async function billingLicenseForAccount(
  accountId: string,
): Promise<BillingLicense | null> {
  const store = stripeBillingStore();
  const [billing, workspace] = await Promise.all([
    store.getBilling(accountId),
    store.getWorkspaceByAccountId(accountId),
  ]);
  const { projectBillingLicense } = await import("./stripe-projection.ts");
  return projectBillingLicense(
    billing?.data ?? null,
    workspace.github.map((item) => item.id),
    Date.now(),
  );
}

/**
 * Periodic reconciliation entrypoint for `website/scripts/license-maintenance.ts`
 * (Stream 2B). Queries `billing-active` (no table Scan), refreshes Stripe state,
 * promotes paid pending seats, and enforces 14-day recovery transitions.
 */
export async function reconcileBillingAccounts(options?: {
  maxAgeMs?: number;
  limit?: number;
}): Promise<ReconcileSummary> {
  const service = await stripeBillingService();
  return service.reconcileBillingAccounts(options);
}

export async function processStripeWebhookRequest(
  rawBody: Buffer | Uint8Array | string,
  signature: string,
): Promise<WebhookProcessResult> {
  const [webhookSecret, service] = await Promise.all([
    loadStripeWebhookSecret(),
    stripeBillingService(),
  ]);
  return processStripeWebhook({
    rawBody,
    signature,
    webhookSecret,
    service,
  });
}
