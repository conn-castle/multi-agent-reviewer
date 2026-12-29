import type { SSMClient } from "@aws-sdk/client-ssm";

export function awsOptions(region: string) {
  return {
    region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  };
}

type SecureStringOptions = {
  // Returns the accepted value or throws. The value is undefined unless it is
  // a SecureString. `step` renames the operation that `failure` reports.
  parse: (value: string | undefined, step: (name: string) => void) => string;
  // Reports a failed read once and returns the error that callers receive.
  failure?: (error: unknown, operation: string) => Error;
  // Enables a short backoff after a failed read, rejecting with this message.
  unavailable?: string;
  ttlMs?: number;
};

// Caches one secret per consumer by parameter and region, and shares
// concurrent reads.
export function secureStringLoader(options: SecureStringOptions) {
  const { parse, failure, unavailable, ttlMs = 60_000 } = options;
  let cached: { key: string; value: string; until: number } | undefined;
  let unavailableUntil = 0;
  const loading = new Map<string, Promise<string>>();

  async function read(parameter: string, region: string | undefined) {
    let client: SSMClient | undefined;
    let operation = "configure_client";
    try {
      // Public proxy requests must not load the AWS SDK.
      const { GetParameterCommand, SSMClient } =
        await import("@aws-sdk/client-ssm");
      if (!region) throw new Error("The website AWS region is not configured.");
      client = new SSMClient(awsOptions(region));
      operation = "read_parameter";
      const { Parameter } = await client.send(
        new GetParameterCommand({ Name: parameter, WithDecryption: true }),
      );
      operation = "validate_parameter";
      return parse(
        Parameter?.Type === "SecureString" ? Parameter.Value : undefined,
        (name) => {
          operation = name;
        },
      );
    } catch (error) {
      throw failure ? failure(error, operation) : error;
    } finally {
      client?.destroy();
    }
  }

  return async (
    parameter: string,
    region: string | undefined,
  ): Promise<string> => {
    const key = JSON.stringify([parameter, region]);
    const now = Date.now();
    if (cached?.key === key && cached.until > now) return cached.value;
    if (unavailable && now < unavailableUntil) throw new Error(unavailable);
    let pending = loading.get(key);
    if (!pending) {
      pending = read(parameter, region)
        .then((value) => {
          cached = { key, value, until: Date.now() + ttlMs };
          return value;
        })
        .catch((error) => {
          unavailableUntil = Date.now() + 5_000;
          throw error;
        })
        .finally(() => loading.delete(key));
      loading.set(key, pending);
    }
    return pending;
  };
}
