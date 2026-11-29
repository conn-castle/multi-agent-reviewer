import { GetParameterCommand, SSMClient } from "@aws-sdk/client-ssm";
import Stripe from "stripe";
import { AccountError } from "./account.ts";
import { STRIPE_API_VERSION, type StripeGateway } from "./stripe-types.ts";

const SECRET_CACHE_TTL_MS = 60_000;
const NEGATIVE_BACKOFF_MS = 5_000;

type CachedSecret = {
  parameter: string;
  region: string;
  value: string;
  until: number;
};

let stripeKeyCache: CachedSecret | undefined;
let stripeKeyUnavailableUntil = 0;
let stripeKeyLoading: Promise<string> | undefined;

let webhookSecretCache: CachedSecret | undefined;
let webhookSecretUnavailableUntil = 0;
let webhookSecretLoading: Promise<string> | undefined;

let cachedClient: { key: string; client: Stripe } | undefined;

const validStripeSecret = (value: unknown): value is string =>
  typeof value === "string" && /^(sk|rk)_(live|test)_[A-Za-z0-9]+$/.test(value);

const validWebhookSecret = (value: unknown): value is string =>
  typeof value === "string" && /^whsec_[A-Za-z0-9+/=_-]+$/.test(value);

const validPriceId = (value: unknown): value is string =>
  typeof value === "string" && /^price_[A-Za-z0-9]+$/.test(value);

const validPortalConfigurationId = (value: unknown): value is string =>
  typeof value === "string" && /^bpc_[A-Za-z0-9]+$/.test(value);

export function resetStripeConfigCaches() {
  stripeKeyCache = undefined;
  stripeKeyUnavailableUntil = 0;
  stripeKeyLoading = undefined;
  webhookSecretCache = undefined;
  webhookSecretUnavailableUntil = 0;
  webhookSecretLoading = undefined;
  cachedClient = undefined;
}

async function loadSsmSecureString(
  parameter: string,
  region: string,
  kind: "stripe_secret" | "stripe_webhook_secret",
  validate: (value: unknown) => value is string,
): Promise<string> {
  let client: SSMClient | undefined;
  let operation = "configure_client";
  try {
    client = new SSMClient({
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    });
    operation = "read_parameter";
    const result = await client.send(
      new GetParameterCommand({
        Name: parameter,
        WithDecryption: true,
      }),
    );
    operation = "validate_parameter";
    const value = result.Parameter?.Value;
    if (result.Parameter?.Type !== "SecureString" || !validate(value)) {
      throw new Error(`The ${kind} SSM parameter is invalid.`);
    }
    return value;
  } catch (error) {
    const metadata =
      error && typeof error === "object" && "$metadata" in error
        ? (error.$metadata as { requestId?: string })
        : undefined;
    console.error(
      JSON.stringify({
        level: "error",
        event: "stripe_secret_load_failed",
        secret_kind: kind,
        operation,
        error_name: error instanceof Error ? error.name : "UnknownError",
        aws_request_id: metadata?.requestId,
      }),
    );
    throw new Error("Stripe billing configuration is unavailable.");
  } finally {
    client?.destroy();
  }
}

export async function loadStripeSecretKey(): Promise<string> {
  const direct = process.env.MAR_STRIPE_SECRET_KEY;
  if (direct) {
    if (!validStripeSecret(direct)) {
      throw new Error("Configured MAR_STRIPE_SECRET_KEY is invalid.");
    }
    return direct;
  }
  const parameter = process.env.MAR_STRIPE_SECRET_PARAMETER;
  const region = process.env.MAR_AWS_REGION;
  if (!parameter?.startsWith("/") || !region) {
    throw new Error("Stripe billing secret is not configured.");
  }
  const now = Date.now();
  if (
    stripeKeyCache &&
    stripeKeyCache.parameter === parameter &&
    stripeKeyCache.region === region &&
    stripeKeyCache.until > now
  ) {
    return stripeKeyCache.value;
  }
  if (now < stripeKeyUnavailableUntil) {
    throw new Error("Stripe billing secret is temporarily unavailable.");
  }
  stripeKeyLoading ??= loadSsmSecureString(
    parameter,
    region,
    "stripe_secret",
    validStripeSecret,
  )
    .then((value) => {
      stripeKeyCache = {
        parameter,
        region,
        value,
        until: Date.now() + SECRET_CACHE_TTL_MS,
      };
      return value;
    })
    .catch((error) => {
      stripeKeyUnavailableUntil = Date.now() + NEGATIVE_BACKOFF_MS;
      throw error;
    })
    .finally(() => {
      stripeKeyLoading = undefined;
    });
  return stripeKeyLoading;
}

export async function loadStripeWebhookSecret(): Promise<string> {
  const direct = process.env.MAR_STRIPE_WEBHOOK_SECRET;
  if (direct) {
    if (!validWebhookSecret(direct)) {
      throw new Error("Configured MAR_STRIPE_WEBHOOK_SECRET is invalid.");
    }
    return direct;
  }
  const parameter = process.env.MAR_STRIPE_WEBHOOK_SECRET_PARAMETER;
  const region = process.env.MAR_AWS_REGION;
  if (!parameter?.startsWith("/") || !region) {
    throw new Error("Stripe webhook secret is not configured.");
  }
  const now = Date.now();
  if (
    webhookSecretCache &&
    webhookSecretCache.parameter === parameter &&
    webhookSecretCache.region === region &&
    webhookSecretCache.until > now
  ) {
    return webhookSecretCache.value;
  }
  if (now < webhookSecretUnavailableUntil) {
    throw new Error("Stripe webhook secret is temporarily unavailable.");
  }
  webhookSecretLoading ??= loadSsmSecureString(
    parameter,
    region,
    "stripe_webhook_secret",
    validWebhookSecret,
  )
    .then((value) => {
      webhookSecretCache = {
        parameter,
        region,
        value,
        until: Date.now() + SECRET_CACHE_TTL_MS,
      };
      return value;
    })
    .catch((error) => {
      webhookSecretUnavailableUntil = Date.now() + NEGATIVE_BACKOFF_MS;
      throw error;
    })
    .finally(() => {
      webhookSecretLoading = undefined;
    });
  return webhookSecretLoading;
}

export function stripePriceId(): string {
  const priceId = process.env.MAR_STRIPE_PRICE_ID;
  if (!validPriceId(priceId)) {
    throw new AccountError(
      503,
      "billing_unavailable",
      "Stripe subscription pricing is not configured.",
    );
  }
  return priceId;
}

export function stripePortalConfigurationId(): string | undefined {
  const value = process.env.MAR_STRIPE_PORTAL_CONFIGURATION_ID;
  if (!value) return undefined;
  if (!validPortalConfigurationId(value)) {
    throw new Error(
      "Configured MAR_STRIPE_PORTAL_CONFIGURATION_ID is invalid.",
    );
  }
  return value;
}

export function createStripeSdkClient(secretKey: string): Stripe {
  if (cachedClient && cachedClient.key === secretKey) {
    return cachedClient.client;
  }
  const client = new Stripe(secretKey, {
    apiVersion: STRIPE_API_VERSION,
    typescript: true,
    maxNetworkRetries: 1,
    timeout: 15_000,
  });
  cachedClient = { key: secretKey, client };
  return client;
}

export async function stripeGatewayFromEnv(): Promise<StripeGateway> {
  const secretKey = await loadStripeSecretKey();
  return createStripeSdkClient(secretKey);
}
