import type { SSMClient } from "@aws-sdk/client-ssm";

export function awsOptions(region: string) {
  return {
    region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  };
}

export function awsFailureDetails(error: unknown) {
  const aws = error as { $metadata?: { requestId?: string } } | null;
  return {
    error_name: error instanceof Error ? error.name : "UnknownError",
    aws_request_id: aws?.$metadata?.requestId,
  };
}

// One cache per consumer. Only validated SecureStrings are retained.
export function secureStringLoader(options: {
  parse: (value: string | undefined, step: (name: string) => void) => string;
  failure?: (error: unknown, operation: string) => Error;
  // Omit to allow immediate retries.
  unavailable?: string;
  ttlMs?: number;
}) {
  const { parse, failure, unavailable, ttlMs = 60_000 } = options;
  let cached: { key: string; value: string; until: number } | undefined;
  let unavailableUntil = 0;
  const loading = new Map<string, Promise<string>>();

  async function read(key: string, parameter: string, region?: string) {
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
      const value = parse(
        Parameter?.Type === "SecureString" ? Parameter.Value : undefined,
        (name) => {
          operation = name;
        },
      );
      if (ttlMs) cached = { key, value, until: Date.now() + ttlMs };
      return value;
    } catch (error) {
      if (unavailable) unavailableUntil = Date.now() + 5_000;
      throw failure ? failure(error, operation) : error;
    } finally {
      loading.delete(key);
      client?.destroy();
    }
  }

  return async (parameter: string, region?: string) => {
    const key = JSON.stringify([parameter, region]);
    const now = Date.now();
    if (cached?.key === key && cached.until > now) return cached.value;
    if (unavailable && now < unavailableUntil) throw new Error(unavailable);
    const pending = loading.get(key);
    if (pending) return pending;
    const request = read(key, parameter, region);
    loading.set(key, request);
    return request;
  };
}
