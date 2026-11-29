// Operator/build-only boundary. Secrets remain in memory and canonical SSM.
import {
  GetParameterCommand,
  PutParameterCommand,
  SSMClient,
} from "@aws-sdk/client-ssm";
import { GetCallerIdentityCommand, STSClient } from "@aws-sdk/client-sts";
import {
  authenticatedPublicProfile,
  githubOAuthClientID,
  ProfileError,
  validGitHubOAuthSecret,
} from "./github-public.ts";

type Environment = Record<string, string | undefined>;
const defaultProbeUserId = 583231;
export class CredentialReadinessError extends Error {
  readonly code: string;
  readonly retryAfter: number | undefined;
  readonly errorType: string | undefined;
  readonly requestId: string | undefined;
  constructor(
    code: string,
    message: string,
    retryAfter?: number,
    diagnostics?: { errorType: string; requestId?: string },
  ) {
    super(message);
    this.code = code;
    this.retryAfter = retryAfter;
    this.errorType = diagnostics?.errorType;
    this.requestId = diagnostics?.requestId;
  }
}
const fail = (code: string, message: string): never => {
  throw new CredentialReadinessError(code, message);
};
export function githubCredentialConfig(env: Environment = process.env) {
  const account = env.MAR_AWS_ACCOUNT_ID;
  const region = env.MAR_AWS_REGION;
  const parameter = env.MAR_GITHUB_OAUTH_SECRET_PARAMETER;
  if (env.MAR_GITHUB_OAUTH_CLIENT_ID !== githubOAuthClientID)
    return fail(
      "client_configuration",
      "Configure the existing MAR OAuth app 1000000 client ID; no other app is accepted.",
    );
  if (!account || !/^\d{12}$/.test(account))
    return fail(
      "account_configuration",
      "Set MAR_AWS_ACCOUNT_ID from the Hosting CloudFormation account, independently of operator credentials.",
    );
  if (!region || !/^[a-z]{2}-(?:[a-z]+-)+\d+$/.test(region))
    return fail(
      "region_configuration",
      "Set MAR_AWS_REGION from the Hosting CloudFormation region.",
    );
  if (
    !parameter ||
    !/^\/[a-z\d_.\/-]+$/i.test(parameter) ||
    parameter.length > 900 ||
    parameter
      .split("/")
      .slice(1)
      .some((part) => !part || part === "." || part === "..")
  )
    return fail(
      "parameter_configuration",
      "Set the exact Hosting CloudFormation OAuth SecureString parameter path.",
    );
  const rawProbeUserId = env.MAR_GITHUB_PROBE_USER_ID;
  let probeUserId = defaultProbeUserId;
  if (rawProbeUserId !== undefined && rawProbeUserId !== "") {
    if (
      !/^[1-9]\d{0,15}$/.test(rawProbeUserId) ||
      !Number.isSafeInteger(Number(rawProbeUserId)) ||
      Number(rawProbeUserId) <= 0
    )
      return fail(
        "probe_user_configuration",
        "Set MAR_GITHUB_PROBE_USER_ID to a positive integer GitHub user ID when overriding the default probe user.",
      );
    probeUserId = Number(rawProbeUserId);
  }
  const partition = region.startsWith("cn-")
    ? "aws-cn"
    : region.startsWith("us-gov-")
      ? "aws-us-gov"
      : "aws";
  return {
    account,
    region,
    parameter,
    probeUserId,
    client: githubOAuthClientID,
    arn: `arn:${partition}:ssm:${region}:${account}:parameter${parameter}`,
  };
}
type Config = ReturnType<typeof githubCredentialConfig>;
type Persisted = { secret: string; version: number };
function awsFailure(
  error: unknown,
  operation: "identity" | "read" | "write",
): never {
  const detail = error as {
    name?: unknown;
    code?: unknown;
    $metadata?: { httpStatusCode?: number; requestId?: unknown };
  } | null;
  const name = typeof detail?.name === "string" ? detail.name : "";
  const errorType =
    /^[a-z][a-z\d]{0,99}$/i.test(name) && !validGitHubOAuthSecret(name)
      ? name
      : "UnknownError";
  const requestId = detail?.$metadata?.requestId;
  const diagnostics = {
    errorType,
    requestId:
      typeof requestId === "string" &&
      /^[a-z\d_-]{1,100}$/i.test(requestId) &&
      !validGitHubOAuthSecret(requestId)
        ? requestId
        : undefined,
  };
  const raise = (code: string, message: string, retryAfter?: number): never => {
    throw new CredentialReadinessError(code, message, retryAfter, diagnostics);
  };
  if (name === "ParameterNotFound")
    return raise(
      "parameter_missing",
      "The configured OAuth SecureString is missing. Provision the same-app secret through credentials:provision before deploying.",
    );
  if (name === "ParameterAlreadyExists")
    return raise(
      "parameter_conflict",
      "The OAuth parameter was created concurrently. Nothing was overwritten; rerun to verify or resolve the conflict.",
    );
  if (["AccessDenied", "AccessDeniedException", "InvalidKeyId"].includes(name))
    return raise(
      "aws_access_denied",
      `AWS denied credential ${operation}. Verify the intended identity and its exact SSM/default-key permissions; correct access before retrying.`,
    );
  if (
    [
      "CredentialsProviderError",
      "TokenProviderError",
      "ExpiredToken",
      "ExpiredTokenException",
      "InvalidClientTokenId",
      "UnrecognizedClientException",
    ].includes(name)
  )
    return raise(
      "aws_identity_unavailable",
      "AWS credentials are unavailable or expired. Authenticate as the intended Hosting account operator/build identity before retrying.",
    );
  if (
    [
      "ValidationException",
      "HierarchyTypeMismatchException",
      "ParameterLimitExceeded",
      "TooManyUpdates",
      "DisabledException",
      "KMSDisabledException",
      "KMSInvalidStateException",
      "InvalidStateException",
    ].includes(name)
  )
    return raise(
      "aws_configuration",
      `AWS credential ${operation} failed with ${errorType}. Investigate parameter/key configuration, limits and concurrent updates before retrying; deployment remains blocked.`,
    );
  const status = detail?.$metadata?.httpStatusCode;
  const transient =
    [
      "Throttling",
      "ThrottlingException",
      "TooManyRequestsException",
      "RequestLimitExceeded",
      "InternalServerError",
      "InternalFailure",
      "ServiceUnavailable",
      "ServiceUnavailableException",
      "TimeoutError",
      "AbortError",
      "RequestTimeout",
      "RequestTimeoutException",
      "NetworkingError",
    ].includes(name) ||
    [
      "ECONNRESET",
      "ECONNREFUSED",
      "ETIMEDOUT",
      "EAI_AGAIN",
      "ENETUNREACH",
      "EHOSTUNREACH",
    ].includes(typeof detail?.code === "string" ? detail.code : "") ||
    status === 429 ||
    (typeof status === "number" && status >= 500 && status <= 599);
  if (transient)
    return raise(
      "aws_unavailable",
      `AWS credential ${operation} is temporarily unavailable. Check service connectivity/throttling and retry; deployment remains blocked.`,
      60,
    );
  return raise(
    "aws_unclassified",
    `Unclassified AWS credential ${operation} error ${errorType}. Investigate before retrying; deployment remains blocked.`,
  );
}
async function identity(sts: STSClient, config: Config) {
  let account: string | undefined;
  let callerArn: string | undefined;
  try {
    const result = await sts.send(new GetCallerIdentityCommand({}), {
      abortSignal: AbortSignal.timeout(10000),
    });
    account = result.Account;
    callerArn = result.Arn;
  } catch (error) {
    awsFailure(error, "identity");
  }
  if (account !== config.account)
    fail(
      "account_mismatch",
      "AWS caller account does not match MAR_AWS_ACCOUNT_ID. Select the configured Hosting account before reading or provisioning.",
    );
  const match =
    typeof callerArn === "string" && callerArn.length <= 2048
      ? /^arn:(aws|aws-cn|aws-us-gov):(iam|sts)::(\d{12}):(root|(?:user|role|assumed-role|federated-user)\/[a-z\d+=,.@_/-]+)$/i.exec(
          callerArn,
        )
      : null;
  if (
    !match ||
    match[1] !== config.arn.split(":")[1] ||
    match[3] !== config.account ||
    !(match[2] === "iam"
      ? /^(?:root|(?:user|role)\/)/.test(match[4])
      : /^(?:assumed-role|federated-user)\//.test(match[4]))
  )
    return fail(
      "caller_identity_invalid",
      "STS returned no valid caller ARN bound to the configured account and partition. Investigate the AWS identity before reading or provisioning.",
    );
  return callerArn!;
}
async function read(
  ssm: SSMClient,
  config: Config,
  allowMissing = false,
): Promise<Persisted | undefined> {
  let result;
  try {
    result = await ssm.send(
      new GetParameterCommand({ Name: config.parameter, WithDecryption: true }),
      { abortSignal: AbortSignal.timeout(10000) },
    );
  } catch (error) {
    if (
      allowMissing &&
      (error as { name?: string })?.name === "ParameterNotFound"
    )
      return undefined;
    awsFailure(error, "read");
  }
  const p = result.Parameter;
  if (
    p?.ARN !== config.arn ||
    p.Name !== config.parameter ||
    p.Type !== "SecureString" ||
    !Number.isSafeInteger(p.Version) ||
    p.Version! <= 0 ||
    !validGitHubOAuthSecret(p.Value)
  )
    return fail(
      "parameter_invalid",
      "SSM returned an invalid OAuth parameter binding, type, version or secret format. Verify the exact account/region/path and same-app SecureString; nothing was overwritten.",
    );
  return { secret: p.Value, version: p.Version! };
}
async function probe(config: Config, secret: string) {
  let quota: string | null = null;
  let resource: string | null = null;
  try {
    await authenticatedPublicProfile(config.probeUserId, true, {
      credentials: async () => ({ client: config.client, secret }),
      now: Date.now,
      fetch: async (...args) => {
        const response = await fetch(...args);
        quota = response.headers.get("x-ratelimit-limit");
        resource = response.headers.get("x-ratelimit-resource");
        return response;
      },
    });
  } catch (error) {
    if (error instanceof ProfileError) {
      if (error.code === "github_configuration")
        return fail(
          "github_credentials_rejected",
          "GitHub rejected the persisted MAR app credential (401/403). Recover an active secret from the same app; preserve Clerk's existing sign-in secret.",
        );
      if (
        error.code === "github_limit" ||
        error.code === "github_retry_unusable"
      )
        throw new CredentialReadinessError(
          "github_rate_limited",
          "GitHub rate limited the credential probe. Retry after its reported delay (or later if unusable); deployment remains blocked.",
          error.retryAfter,
        );
      if (error.code === "github_unavailable")
        throw new CredentialReadinessError(
          "github_unavailable",
          "GitHub credential verification is temporarily unavailable. Check connectivity/service status and retry; deployment remains blocked.",
          60,
        );
    }
    return fail(
      "github_response_invalid",
      `GitHub did not return the exact public User ${config.probeUserId}. Retry or investigate the provider response; deployment remains blocked.`,
    );
  }
  if (
    !quota ||
    !/^\d+$/.test(quota) ||
    !Number.isSafeInteger(Number(quota)) ||
    Number(quota) < 5000 ||
    resource !== "core"
  )
    return fail(
      "github_authentication_unproven",
      "GitHub returned no authenticated app core quota of at least 5000. Anonymous HTTP 200 does not establish readiness; verify the same-app secret and retry.",
    );
  return {
    id: config.probeUserId,
    type: "User",
    authenticated: true,
    quota: Number(quota),
    resource: "core",
  };
}
async function withClients<T>(
  env: Environment,
  work: (config: Config, ssm: SSMClient, callerArn: string) => Promise<T>,
) {
  const config = githubCredentialConfig(env);
  const options = {
    region: config.region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  };
  const ssm = new SSMClient(options);
  const sts = new STSClient(options);
  try {
    const callerArn = await identity(sts, config);
    return await work(config, ssm, callerArn);
  } finally {
    ssm.destroy();
    sts.destroy();
  }
}
function receipt(
  config: Config,
  persisted: Persisted,
  profile: Awaited<ReturnType<typeof probe>>,
  callerArn: string,
) {
  return {
    status: "ready",
    scope: "caller-identity-only",
    callerArn,
    account: config.account,
    region: config.region,
    parameterArn: config.arn,
    version: persisted.version,
    clientID: config.client,
    appID: 1000000,
    probe: profile,
  };
}
export async function checkGitHubCredentials(env: Environment = process.env) {
  return withClients(env, async (config, ssm, callerArn) => {
    const persisted = (await read(ssm, config))!;
    return receipt(
      config,
      persisted,
      await probe(config, persisted.secret),
      callerArn,
    );
  });
}
export async function provisionGitHubCredentials(
  secret: string,
  env: Environment = process.env,
) {
  if (!validGitHubOAuthSecret(secret))
    return fail(
      "stdin_invalid",
      "Supply one 40-character hexadecimal same-app OAuth secret through stdin only.",
    );
  return withClients(env, async (config, ssm, callerArn) => {
    const existing = await read(ssm, config, true);
    if (existing && existing.secret !== secret)
      return fail(
        "parameter_conflict",
        "The configured parameter already contains a different secret. Nothing was overwritten; resolve ownership/rotation explicitly and preserve existing consumers.",
      );
    let version = existing?.version;
    if (!existing) {
      try {
        const result = await ssm.send(
          new PutParameterCommand({
            Name: config.parameter,
            Value: secret,
            Type: "SecureString",
            Overwrite: false,
          }),
          { abortSignal: AbortSignal.timeout(10000) },
        );
        version = result.Version;
      } catch (error) {
        awsFailure(error, "write");
      }
      if (!Number.isSafeInteger(version) || version! <= 0)
        return fail(
          "write_unverified",
          "SSM did not return a valid write version. The parameter may exist; inspect metadata and rerun verification without overwriting.",
        );
    }
    const persisted = (await read(ssm, config))!;
    if (persisted.secret !== secret || persisted.version !== version)
      return fail(
        "readback_mismatch",
        "SSM readback did not match the supplied secret and expected version. The parameter may exist; no overwrite or rollback was attempted. Investigate before deploying.",
      );
    return {
      ...receipt(
        config,
        persisted,
        await probe(config, persisted.secret),
        callerArn,
      ),
      persistence: existing ? "verified_existing" : "created",
      equality: true,
    };
  });
}
