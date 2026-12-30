// Server-only OAuth application credentials. Never use a website user's tokens.
import { randomUUID } from "node:crypto";
import { AccountError } from "./account.ts";
import { isGitHubUsername } from "./identifiers.ts";
import { secureStringLoader } from "./secure-string.ts";

export const githubOAuthClientID = "Ov23li0TX4SVLsZcnvo7";
export const validGitHubOAuthSecret = (value: unknown): value is string =>
  typeof value === "string" && /^[a-f\d]{40}$/i.test(value);

export function credentialErrorDetails(error: unknown) {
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
  return { diagnostics, transient };
}

export class ProfileError extends AccountError {
  readonly requestId = randomUUID();
  readonly retryAfter: number | undefined;
  constructor(
    status: number,
    code: string,
    message: string,
    retryAfter?: number,
  ) {
    super(status, code, message);
    this.retryAfter = retryAfter;
  }
}
type PublicProfile = {
  id: number;
  login: string;
  type: string;
  name: string | null;
  email: string | null;
};
export type ProfileTransport = {
  credentials(): Promise<{ client: string; secret: string }>;
  fetch: typeof fetch;
  now(): number;
};
const configuration = () =>
  new ProfileError(
    503,
    "github_configuration",
    "MAR public profile authentication is unavailable. Contact MAR support.",
  );
// Failed reads are not backed off, so a retry always sees corrected credentials.
const loadOAuthSecret = secureStringLoader({
  parse(value) {
    if (!validGitHubOAuthSecret(value)) throw configuration();
    return value;
  },
});
export async function profileCredentials() {
  const client = process.env.MAR_GITHUB_OAUTH_CLIENT_ID;
  const parameter = process.env.MAR_GITHUB_OAUTH_SECRET_PARAMETER;
  const region = process.env.MAR_AWS_REGION;
  if (client !== githubOAuthClientID || !parameter?.startsWith("/") || !region)
    throw configuration();
  try {
    return { client, secret: await loadOAuthSecret(parameter, region) };
  } catch (error) {
    // Concurrent callers share a read, but each error needs its own request ID.
    if (error instanceof ProfileError) throw configuration();
    const { diagnostics, transient } = credentialErrorDetails(error);
    const configured = [
      "AccessDeniedException",
      "AccessDenied",
      "ParameterNotFound",
      "ValidationException",
      "InvalidKeyId",
      "CredentialsProviderError",
    ].includes(diagnostics.errorType);
    const retryable = !configured && transient;
    console.error(
      JSON.stringify({
        event: "github_credential_read_failed",
        operation: "SSM.GetParameter",
        error_type: diagnostics.errorType,
        request_id: diagnostics.requestId,
        retryable,
      }),
    );
    if (retryable)
      throw new ProfileError(
        503,
        "github_unavailable",
        "MAR public-profile authentication is temporarily unavailable. Retry shortly.",
        60,
      );
    throw configuration();
  }
}
async function boundedProfileJSON(response: Response) {
  if (!response.body) throw new Error("Missing body");
  const reader = response.body.getReader();
  let size = 0;
  const chunks: Uint8Array[] = [];
  try {
    for (;;) {
      const part = await reader.read();
      if (part.done) break;
      size += part.value.length;
      if (size > 65536) {
        await reader.cancel();
        throw new Error("Body limit");
      }
      chunks.push(part.value);
    }
  } finally {
    reader.releaseLock();
  }
  return JSON.parse(Buffer.concat(chunks).toString("utf8"));
}

export async function authenticatedPublicProfile(
  selector: string | number,
  administrator: boolean | "Organization" = false,
  transport: ProfileTransport = {
    credentials: profileCredentials,
    fetch: (...args) => fetch(...args),
    now: Date.now,
  },
): Promise<PublicProfile> {
  let upstreamRequestId: string | undefined;
  try {
    const { client, secret } = await transport.credentials();
    const numeric = typeof selector === "number";
    if (
      numeric
        ? !Number.isSafeInteger(selector) || selector <= 0
        : !isGitHubUsername(selector)
    )
      throw new ProfileError(
        400,
        "github_account",
        "Choose a valid GitHub account.",
      );
    let response: Response;
    try {
      response = await transport.fetch(
        `https://api.github.com/${numeric ? "user" : "users"}/${encodeURIComponent(selector)}`,
        {
          headers: {
            Authorization: `Basic ${Buffer.from(`${client}:${secret}`).toString("base64")}`,
            Accept: "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "multi-agent-reviewer",
          },
          cache: "no-store",
          redirect: "error",
          signal: AbortSignal.timeout(8000),
        },
      );
    } catch {
      throw new ProfileError(
        503,
        "github_unavailable",
        "GitHub profile lookup is temporarily unavailable.",
        60,
      );
    }
    const requestId = response.headers.get("x-github-request-id");
    if (requestId && /^[a-z\d:_-]{1,100}$/i.test(requestId))
      upstreamRequestId = requestId;
    let secondaryLimit = false;
    if (response.status === 403) {
      try {
        const error = await boundedProfileJSON(response);
        secondaryLimit =
          typeof error?.message === "string" &&
          error.message.length <= 1024 &&
          /^(?:You have exceeded a secondary rate limit[. ]|API rate limit exceeded[. :])/i.test(
            error.message,
          );
      } catch {
        /* Missing/malformed error bodies do not establish a rate limit. */
      }
    } else if (!response.ok) {
      try {
        await response.body?.cancel();
      } catch {
        throw new ProfileError(
          503,
          "github_unavailable",
          "GitHub profile lookup is temporarily unavailable.",
          60,
        );
      }
    }
    if (response.status === 404)
      throw new ProfileError(
        404,
        "github_not_found",
        "This GitHub account was not found. Check its username.",
      );
    const rate =
      response.status === 429 ||
      (response.status === 403 &&
        (response.headers.get("x-ratelimit-remaining") === "0" ||
          response.headers.has("retry-after") ||
          secondaryLimit));
    if (rate) {
      const raw = response.headers.get("retry-after");
      const now = transport.now();
      let delay = raw
        ? /^\d+$/.test(raw)
          ? Number(raw)
          : Math.ceil((Date.parse(raw) - now) / 1000)
        : 60;
      const reset = response.headers.get("x-ratelimit-reset");
      if (
        response.headers.get("x-ratelimit-remaining") === "0" &&
        reset &&
        /^\d+$/.test(reset)
      )
        delay = Math.max(delay, Number(reset) - Math.floor(now / 1000));
      // An unusable or oversized required delay pauses the customer, never retries early.
      if (!Number.isSafeInteger(delay) || delay < 0 || delay > 86400)
        throw new ProfileError(
          429,
          "github_retry_unusable",
          "GitHub returned no usable retry time. Resume later.",
        );
      throw new ProfileError(
        429,
        "github_limit",
        "GitHub profile lookup is rate limited. AWS setup is retained.",
        Math.max(1, delay),
      );
    }
    if (response.status === 401 || response.status === 403)
      throw configuration();
    if (response.status >= 500 || response.status === 408)
      throw new ProfileError(
        503,
        "github_unavailable",
        "GitHub profile lookup is temporarily unavailable.",
        60,
      );
    if (!response.ok)
      throw new ProfileError(
        503,
        "github_response_invalid",
        "GitHub rejected the public profile lookup. Contact MAR support.",
      );
    let value: PublicProfile;
    try {
      value = await boundedProfileJSON(response);
      if (
        !value ||
        !Number.isSafeInteger(value.id) ||
        value.id <= 0 ||
        (numeric
          ? value.id !== selector
          : typeof value.login !== "string" ||
            value.login.toLowerCase() !== selector.toLowerCase()) ||
        !isGitHubUsername(value.login) ||
        !["User", "Bot", "Organization"].includes(value.type) ||
        (value.name != null && typeof value.name !== "string") ||
        (value.email != null && typeof value.email !== "string")
      )
        throw new Error();
    } catch {
      throw new ProfileError(
        503,
        "github_response_invalid",
        "GitHub returned an invalid public profile. Contact MAR support.",
      );
    }
    if (administrator === "Organization" && value.type !== "Organization")
      throw new ProfileError(
        400,
        "github_type",
        "This GitHub account is not an organization. Check the organization name.",
      );
    if (value.type === "Organization" && administrator !== "Organization")
      throw new ProfileError(
        400,
        "github_organization",
        administrator
          ? "Choose a GitHub user account, rather than an organization."
          : "Choose a GitHub user or bot account, rather than an organization.",
      );
    if (administrator === true && value.type !== "User")
      throw new ProfileError(
        400,
        "github_bot",
        "Choose a GitHub user account to administer the installation, rather than a bot.",
      );
    return {
      id: value.id,
      login: value.login,
      type: value.type,
      name: value.name ?? null,
      email: value.email ?? null,
    };
  } catch (error) {
    if (error instanceof ProfileError)
      console.error(
        JSON.stringify({
          event: "github_public_profile_failed",
          code: error.code,
          status: error.status,
          request_id: error.requestId,
          upstream_request_id: upstreamRequestId,
        }),
      );
    throw error;
  }
}
