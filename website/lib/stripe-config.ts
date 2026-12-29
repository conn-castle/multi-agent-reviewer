import { secureStringLoader } from "./aws-clients.ts";
import Stripe from "stripe";
import { AccountError } from "./account.ts";
import { STRIPE_API_VERSION, type StripeGateway } from "./stripe-types.ts";

let cachedClient: { key: string; client: Stripe } | undefined;

const validStripeSecret = (value: unknown): value is string =>
  typeof value === "string" && /^(sk|rk)_(live|test)_[A-Za-z0-9]+$/.test(value);

const validWebhookSecret = (value: unknown): value is string =>
  typeof value === "string" && /^whsec_[A-Za-z0-9+/=_-]+$/.test(value);

const validPriceId = (value: unknown): value is string =>
  typeof value === "string" && /^price_[A-Za-z0-9]+$/.test(value);

const validPortalConfigurationId = (value: unknown): value is string =>
  typeof value === "string" && /^bpc_[A-Za-z0-9]+$/.test(value);

type SecretKind = "stripe_secret" | "stripe_webhook_secret";
type SecretValidator = (value: unknown) => value is string;

function secretLoader(
  kind: SecretKind,
  label: string,
  directEnv: string,
  parameterEnv: string,
  validate: SecretValidator,
) {
  const load = secureStringLoader({
    unavailable: `${label} is temporarily unavailable.`,
    parse(value) {
      if (!validate(value))
        throw new Error(`The ${kind} SSM parameter is invalid.`);
      return value;
    },
    failure(error, operation) {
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
      return new Error("Stripe billing configuration is unavailable.");
    },
  });

  return async (): Promise<string> => {
    const direct = process.env[directEnv];
    if (direct) {
      if (!validate(direct))
        throw new Error(`Configured ${directEnv} is invalid.`);
      return direct;
    }
    const parameter = process.env[parameterEnv];
    const region = process.env.MAR_AWS_REGION;
    if (!parameter?.startsWith("/") || !region)
      throw new Error(`${label} is not configured.`);
    return load(parameter, region);
  };
}

export const loadStripeSecretKey = secretLoader(
  "stripe_secret",
  "Stripe billing secret",
  "MAR_STRIPE_SECRET_KEY",
  "MAR_STRIPE_SECRET_PARAMETER",
  validStripeSecret,
);

export const loadStripeWebhookSecret = secretLoader(
  "stripe_webhook_secret",
  "Stripe webhook secret",
  "MAR_STRIPE_WEBHOOK_SECRET",
  "MAR_STRIPE_WEBHOOK_SECRET_PARAMETER",
  validWebhookSecret,
);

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
