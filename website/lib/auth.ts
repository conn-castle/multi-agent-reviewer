import { awsFailureDetails, secureStringLoader } from "./secure-string.ts";

export function clerkClientConfigured() {
  return Boolean(process.env.NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY);
}

// The proxy's per-request decision, forwarded as a server-only request
// header: "ready" only when clerkMiddleware ran for this request.
export const authenticationDecisionHeader = "x-mar-authentication";

const loadClerkSecret = secureStringLoader({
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
    process.env.CLERK_SECRET_KEY = key;
    return key;
  },
  failure(error, operation) {
    console.error(
      JSON.stringify({
        level: "error",
        event: "website_auth_configuration_failed",
        operation,
        ...awsFailureDetails(error),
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
});

export async function authenticationConfigured() {
  if (!clerkClientConfigured()) return false;
  if (
    process.env.NEXT_PHASE !== "phase-production-build" &&
    process.env.MAR_CLERK_SECRET_PARAMETER &&
    !process.env.CLERK_SECRET_KEY
  ) {
    // Amplify supplies compute credentials during requests, not server startup.
    try {
      await loadClerkSecret(
        process.env.MAR_CLERK_SECRET_PARAMETER,
        process.env.MAR_AWS_REGION,
      );
    } catch {
      // The loader logged the failure. Public rendering can continue.
    }
  }
  return Boolean(process.env.CLERK_SECRET_KEY);
}
