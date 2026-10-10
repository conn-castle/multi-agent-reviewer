export function clerkClientConfigured() {
  return Boolean(process.env.NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY);
}

let loading: Promise<void> | undefined;

async function loadSecret() {
  const { GetParameterCommand, SSMClient } =
    await import("@aws-sdk/client-ssm");
  const region = process.env.MAR_AWS_REGION;
  if (!region) throw new Error("The website AWS region is not configured.");
  const client = new SSMClient({
    region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  });
  let operation = "read_parameter";
  try {
    const result = await client.send(
      new GetParameterCommand({
        Name: process.env.MAR_CLERK_SECRET_PARAMETER,
        WithDecryption: true,
      }),
    );
    operation = "validate_parameter";
    const key = result.Parameter?.Value;
    if (
      result.Parameter?.Type !== "SecureString" ||
      !key ||
      !/^sk_(live|test)_\S+$/.test(key)
    )
      throw new Error("The website Clerk credential is invalid.");
    const environment = key.startsWith("sk_live_") ? "live" : "test";
    operation = "validate_environment";
    if (
      !process.env.NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY?.startsWith(
        `pk_${environment}_`,
      )
    )
      throw new Error("The website Clerk keys use different environments.");
    process.env.CLERK_SECRET_KEY = key;
  } catch (error) {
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
    throw new Error("Website authentication could not be configured.");
  } finally {
    client.destroy();
  }
}

export async function authenticationConfigured() {
  if (!clerkClientConfigured()) return false;
  if (
    process.env.NEXT_PHASE !== "phase-production-build" &&
    process.env.MAR_CLERK_SECRET_PARAMETER &&
    !process.env.CLERK_SECRET_KEY
  ) {
    // Amplify supplies compute credentials during requests, not server startup.
    // Deduplicate concurrent cold requests and retain only the validated key.
    loading ??= loadSecret().finally(() => {
      loading = undefined;
    });
    await loading;
  }
  return Boolean(process.env.CLERK_SECRET_KEY);
}
