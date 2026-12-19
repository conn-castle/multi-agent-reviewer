import { requestOrigin } from "./request-origin.ts";
import { recordAccountAcquisition } from "./server-analytics.ts";
import {
  AccountError,
  accountConflict,
  type AccountStore,
  type GitHubAccount,
} from "./account.ts";

export async function publicGitHubAccount(
  login: string,
  administrator = false,
  transport?: import("./github-public.ts").ProfileTransport,
): Promise<GitHubAccount> {
  const { authenticatedPublicProfile } = await import("./github-public.ts");
  const { type: _type, ...profile } = await authenticatedPublicProfile(
    login,
    administrator,
    transport,
  );
  return profile;
}

export type AccountDependencies = {
  owner(): Promise<string | null>;
  store(): AccountStore;
  lookup(login: string): Promise<GitHubAccount>;
  deleteOwner?(owner: string): Promise<void>;
  hasActiveSubscription?(accountId: string): Promise<boolean>;
};
function reply(
  status: number,
  value: unknown,
  headers: Record<string, string> = {},
) {
  return Response.json(value, {
    status,
    headers: { "Cache-Control": "private, no-store", ...headers },
  });
}
async function body(request: Request): Promise<Record<string, unknown>> {
  if (
    request.headers.get("content-type")?.split(";")[0].trim().toLowerCase() !==
    "application/json"
  )
    throw new AccountError(
      415,
      "content_type",
      "Send JSON from the account page.",
    );
  if (!request.body)
    throw new AccountError(
      400,
      "invalid_request",
      "The request is incomplete.",
    );
  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0;
  try {
    while (true) {
      const result = await reader.read();
      if (result.done) break;
      length += result.value.byteLength;
      if (length > 4096) {
        await reader.cancel();
        throw new AccountError(
          413,
          "request_too_large",
          "The account request is too large.",
        );
      }
      chunks.push(result.value);
    }
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  let value: unknown;
  try {
    value = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
  } catch {
    throw new AccountError(
      400,
      "invalid_json",
      "The account request could not be read.",
    );
  }
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw new AccountError(
      400,
      "invalid_request",
      "The account request is incomplete.",
    );
  return value as Record<string, unknown>;
}
function fields(value: Record<string, unknown>, allowed: string[]) {
  if (Object.keys(value).some((field) => !allowed.includes(field)))
    throw new AccountError(
      400,
      "unknown_field",
      "The request contains an unsupported account field.",
    );
}
function username(value: unknown): string {
  if (
    typeof value !== "string" ||
    !/^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(value.trim().replace(/^@/, ""))
  )
    throw new AccountError(
      400,
      "github_username",
      "Enter a GitHub username, without a profile URL.",
    );
  return value.trim().replace(/^@/, "");
}
function githubID(value: unknown): number {
  if (!Number.isSafeInteger(value) || (value as number) <= 0)
    throw new AccountError(
      400,
      "github_id",
      "Look up the GitHub account again.",
    );
  return value as number;
}

function publicWorkspace(
  workspace: Awaited<ReturnType<AccountStore["workspace"]>>,
) {
  return workspace;
}

export async function handleAccount(
  request: Request,
  deps: AccountDependencies,
): Promise<Response> {
  const requestId = crypto.randomUUID();
  let operation = "authorize";
  try {
    const owner = await deps.owner();
    if (!owner)
      throw new AccountError(
        401,
        "sign_in_required",
        "Sign in to manage your MAR account.",
      );
    const path = new URL(request.url).pathname;
    const action =
      path === "/api/account"
        ? "workspace"
        : path.slice("/api/account/".length);
    if (
      ![
        "workspace",
        "github/lookup",
        "github/add",
        "github/remove",
        "delete",
      ].includes(action)
    )
      throw new AccountError(
        404,
        "not_found",
        "This account action does not exist.",
      );
    if (request.method !== (action === "workspace" ? "GET" : "POST"))
      throw new AccountError(
        405,
        "method_not_allowed",
        "Use the account page to make this change.",
      );
    if (request.method !== "GET") {
      const origin = requestOrigin(request);
      if (request.headers.get("origin") !== origin)
        throw new AccountError(
          403,
          "origin",
          "Refresh the account page before making changes.",
        );
    }
    operation = "storage";
    const store = deps.store();
    if (action === "workspace") {
      const workspace = await store.workspace(owner);
      await recordAccountAcquisition(
        store,
        workspace.account.id,
        request.headers.get("cookie"),
      );
      return reply(200, publicWorkspace(workspace));
    }
    operation = "validate";
    const value = await body(request);
    if (action === "github/lookup") {
      fields(value, ["login"]);
      const login = username(value.login);
      operation = "lookup_limit";
      await store.limitLookup(owner);
      operation = "github_lookup";
      return reply(200, { profile: await deps.lookup(login) });
    }
    fields(
      value,
      action === "github/add"
        ? ["revision", "login", "id"]
        : action === "delete"
          ? ["revision", "confirmed"]
          : ["revision", "id"],
    );
    if (!Number.isSafeInteger(value.revision) || (value.revision as number) < 0)
      throw new AccountError(
        400,
        "revision",
        "Refresh the saved account before making changes.",
      );
    operation = "storage";
    const current = await store.workspace(owner);
    if (current.account.revision !== value.revision) accountConflict();
    if (action === "delete") {
      if (value.confirmed !== true)
        throw new AccountError(
          400,
          "confirmation_required",
          "Confirm permanent deletion of your MAR account before continuing.",
        );
      if (!store.deleteAccount || !deps.deleteOwner)
        throw new Error("Account deletion is unavailable.");
      operation = "delete_account";
      await store.deleteAccount(current.account, () =>
        deps.deleteOwner!(owner),
      );
      return reply(200, { deleted: true });
    }
    const storeWithBilling = store as AccountStore & {
      hasActiveSubscription?: (accountId: string) => Promise<boolean>;
    };
    const gated =
      (await deps.hasActiveSubscription?.(current.account.id)) ??
      (await storeWithBilling.hasActiveSubscription?.(current.account.id)) ??
      false;
    if (gated) {
      throw new AccountError(
        409,
        "subscription_active",
        "Manage GitHub seats in Billing while your commercial subscription is active.",
      );
    }
    if (action === "github/add") {
      const login = username(value.login);
      const id = githubID(value.id);
      operation = "lookup_limit";
      await store.limitLookup(owner);
      operation = "github_lookup";
      const profile = await deps.lookup(login);
      if (profile.id !== id)
        throw new AccountError(
          409,
          "github_identity_changed",
          "This username now identifies a different GitHub account. Look it up again before confirming.",
        );
      operation = "storage";
      if (!current.github.some((existing) => existing.id === id))
        await store.add(current.account, profile);
    } else {
      const id = githubID(value.id);
      if (current.github.some((existing) => existing.id === id))
        await store.remove(current.account, id);
    }
    return reply(200, publicWorkspace(await store.workspace(owner)));
  } catch (error) {
    if (error instanceof AccountError)
      return reply(
        error.status,
        {
          error: error.code,
          message: error.message,
          request_id: requestId,
        },
        error.retryAfter ? { "Retry-After": String(error.retryAfter) } : {},
      );
    const metadata =
      error && typeof error === "object" && "$metadata" in error
        ? (error.$metadata as { requestId?: string })
        : undefined;
    console.error(
      JSON.stringify({
        level: "error",
        event: "account_request_failed",
        operation,
        request_id: requestId,
        error_name: error instanceof Error ? error.name : "UnknownError",
        aws_request_id: metadata?.requestId,
      }),
    );
    return reply(503, {
      error: "account_unavailable",
      message:
        "We couldn't confirm the saved account state. Refresh before retrying; your trial and billing have not been started by this page.",
      request_id: requestId,
    });
  }
}
