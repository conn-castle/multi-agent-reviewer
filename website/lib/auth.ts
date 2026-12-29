import type { SecureStringOptions } from "./aws-clients.ts";

export function clerkClientConfigured() {
  return Boolean(process.env.NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY);
}

// The proxy's per-request decision, forwarded as a server-only request
// header: "ready" only when clerkMiddleware ran for this request.
export const authenticationDecisionHeader = "x-mar-authentication";

const clerkSecretOptions: SecureStringOptions = {
  // process.env.CLERK_SECRET_KEY keeps the validated key.
  ttlMs: 0,
  unavailable: "Website authentication is temporarily unavailable.",
  parse(key, step) {
    if (!key || !/^sk_(live|test)_\S+$/.test(key))
      throw new Error("The website Clerk credential is invalid.");
    const environment = key.startsWith("sk_live_") ? "live" : "test";
    step("validate_environment");
    if (
      !process.env.NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY?.startsWith(
        `pk_${environment}_`,
      )
    )
      throw new Error("The website Clerk keys use different environments.");
    return key;
  },
  failure(error, operation) {
    const metadata =
      error && typeof error === "object" && "$metadata" in error
        ? (error.$metadata as { requestId?: string })
        : undefined;
    const errorName = error instanceof Error ? error.name : "UnknownError";
    console.error(
      JSON.stringify({
        level: "error",
        event: "website_auth_configuration_failed",
        operation,
        error_name: errorName,
        aws_request_id: metadata?.requestId,
        credential_sources: {
          environment: Boolean(
            process.env.AWS_ACCESS_KEY_ID && process.env.AWS_SECRET_ACCESS_KEY,
          ),
          container: Boolean(
            process.env.AWS_CONTAINER_CREDENTIALS_FULL_URI ||
            process.env.AWS_CONTAINER_CREDENTIALS_RELATIVE_URI,
          ),
          web_identity: Boolean(process.env.AWS_WEB_IDENTITY_TOKEN_FILE),
          profile: Boolean(process.env.AWS_PROFILE),
        },
      }),
    );
    return new Error("Website authentication could not be configured.");
  },
};
let loadClerkSecret:
  ReturnType<typeof import("./aws-clients.ts").secureStringLoader> | undefined;

export async function authenticationConfigured() {
  if (!clerkClientConfigured()) return false;
  if (
    process.env.NEXT_PHASE !== "phase-production-build" &&
    process.env.MAR_CLERK_SECRET_PARAMETER &&
    !process.env.CLERK_SECRET_KEY
  ) {
    // Amplify supplies compute credentials during requests, not server startup.
    // Deduplicate concurrent cold requests and retain only the validated key.
    // Import on demand so public proxy requests don't load the AWS SDK.
    const { secureStringLoader } = await import("./aws-clients.ts");
    loadClerkSecret ??= secureStringLoader(clerkSecretOptions);
    try {
      process.env.CLERK_SECRET_KEY = await loadClerkSecret(
        process.env.MAR_CLERK_SECRET_PARAMETER,
        process.env.MAR_AWS_REGION,
      );
    } catch {
      // Keep public rendering available without hammering an unavailable
      // dependency; the loader already emitted the sanitized ERROR.
    }
  }
  return Boolean(process.env.CLERK_SECRET_KEY);
}
