import {
  isDashboardURL,
  isInstalledGitHubAccount,
} from "./installation-details.ts";
import { requestOrigin } from "./request-origin.ts";
import {
  AccountError,
  type AccountRecord,
  type AccountUse,
} from "./account.ts";
import { hash, type Licensing } from "./licensing.ts";
import { change } from "./license-store.ts";
import { isIP } from "node:net";
import { randomBytes } from "node:crypto";
import { licenseFailureDetails } from "./license-errors.ts";

export function json(
  status: number,
  value: unknown,
  headers: Record<string, string> = {},
) {
  return Response.json(value, {
    status,
    headers: {
      "Cache-Control": "private, no-store",
      "Referrer-Policy": "no-referrer",
      "X-Content-Type-Options": "nosniff",
      ...headers,
    },
  });
}
function reject(status: number, code: string, message: string): never {
  throw new AccountError(status, code, message);
}
const bad = (): never =>
  reject(
    400,
    "invalid_request",
    "The request is incomplete or contains unsupported information.",
  );
async function bytes(request: Request, maximum = 4096) {
  if (!request.body) return Buffer.alloc(0);
  const reader = request.body!.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0,
    timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    void reader.cancel();
  }, 10_000);
  try {
    while (true) {
      const result = await reader.read();
      if (timedOut)
        reject(
          408,
          "request_timeout",
          "The request body took too long to arrive.",
        );
      if (result.done) break;
      length += result.value.length;
      if (length > maximum) {
        await reader.cancel();
        reject(413, "request_too_large", "The request is too large.");
      }
      chunks.push(result.value);
    }
  } finally {
    clearTimeout(timer);
    reader.releaseLock();
  }
  return Buffer.concat(chunks);
}
export async function data(
  request: Request,
  allowed: string[],
  maximum = 4096,
) {
  if (
    request.headers.get("content-type")?.split(";")[0].trim().toLowerCase() !==
    "application/json"
  )
    reject(415, "content_type", "Send a JSON request.");
  let value;
  const raw = await bytes(request, maximum);
  try {
    value = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(raw));
  } catch {
    bad();
  }
  if (
    !value ||
    typeof value !== "object" ||
    Array.isArray(value) ||
    Object.keys(value).some((key) => !allowed.includes(key))
  )
    bad();
  return value as Record<string, unknown>;
}
export function sameOrigin(request: Request) {
  if (request.headers.get("origin") !== requestOrigin(request))
    reject(403, "origin", "Refresh this page before making a change.");
}
function bearer(request: Request) {
  const value = request.headers.get("authorization") ?? "";
  if (!/^Bearer [A-Za-z0-9_.-]{20,512}$/.test(value))
    reject(
      401,
      "invalid_credentials",
      "Reconnect this installation from its AWS dashboard.",
    );
  return value.slice(7);
}
function uuid(value: unknown): string {
  if (
    typeof value !== "string" ||
    !/^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i.test(
      value,
    )
  )
    bad();
  return value as string;
}
export async function safely(operation: string, run: () => Promise<Response>) {
  const id = crypto.randomUUID();
  try {
    return await run();
  } catch (failure) {
    if (failure instanceof AccountError) {
      if (operation === "installation_connect") {
        const record = JSON.stringify({
          level: failure.status >= 500 ? "error" : "warn",
          event: "installation_account_connection_failed",
          request_id: id,
          error_code: failure.code,
          http_status: failure.status,
        });
        if (failure.status >= 500) console.error(record);
        else console.warn(record);
      }
      return json(
        failure.status,
        { error: failure.code, message: failure.message, request_id: id },
        failure.status === 429
          ? {
              "Retry-After": String(
                failure.retryAfter ??
                  (operation === "claim" ||
                  failure.code === "connection_busy" ||
                  failure.code === "claim_limit"
                    ? 2
                    : 60),
              ),
            }
          : {},
      );
    }
    console.error(
      JSON.stringify({
        level: "error",
        event: "licensing_operation_failed",
        operation,
        request_id: id,
        ...licenseFailureDetails(failure),
      }),
    );
    return json(
      503,
      {
        error: operation.startsWith("download_renewal")
          ? "download_unavailable"
          : "licensing_unavailable",
        message:
          operation === "installation_status"
            ? "Installation status is unavailable. Updates will retry; existing AWS setup is retained. Open ContinueSetup for current progress."
            : operation.startsWith("download_renewal")
              ? "Private download renewal is unavailable. Retry the same request; existing AWS work and approval are retained."
              : "The licensing service is unavailable. Retry shortly; your previous connection and trial are retained.",
        request_id: id,
      },
      { "Retry-After": "5" },
    );
  }
}
export async function handleLicense(
  request: Request,
  load: () => Promise<Licensing>,
) {
  const path = new URL(request.url).pathname;
  const claim = path.match(
    /^\/api\/installation-links\/([a-f\d-]{36})\/claim$/i,
  );
  const operation = claim
    ? "claim"
    : path === "/api/installation-links"
      ? "create_link"
      : path === "/api/license/trial-start"
        ? "trial_start"
        : "license";
  return safely(operation, async () => {
    if (new URL(request.url).search) bad();
    if (
      !claim &&
      ![
        "/api/installation-links",
        "/api/license",
        "/api/license/trial-start",
        "/api/license/installation",
      ].includes(path)
    )
      reject(404, "not_found", "This licensing operation does not exist.");
    const expected = path === "/api/license" ? "GET" : "POST";
    if (request.method !== expected)
      reject(
        405,
        "method_not_allowed",
        "This licensing operation uses a different HTTP method.",
      );
    const service = await load();
    if (path === "/api/installation-links") {
      const value = await data(request, ["installation_id", "label"]),
        installation = uuid(value.installation_id);
      if (
        value.label !== undefined &&
        (typeof value.label !== "string" ||
          value.label.length > 80 ||
          /[\x00-\x1f\x7f]/.test(value.label))
      )
        bad();
      const address = request.headers
        .get("x-forwarded-for")
        ?.split(",")
        .at(-1)
        ?.trim();
      if (!address || !isIP(address))
        throw new Error("The trusted client address is missing.");
      return json(
        201,
        await service.create(
          installation,
          (value.label as string | undefined)?.trim() ?? "",
          address!,
        ),
      );
    }
    if (claim) {
      if ((await bytes(request)).length !== 0) bad();
      const result = await service.claim(uuid(claim[1]), bearer(request));
      return json(result.status === "pending" ? 202 : 200, result);
    }
    if (path === "/api/license/installation") {
      const value = await data(
        request,
        [
          "github_account",
          "dashboard_url",
          "lifecycle_url",
          "installed_version",
          "available_version",
          "version_checked",
        ],
        1024,
      );
      if (
        !isInstalledGitHubAccount(value.github_account) ||
        !isDashboardURL(value.dashboard_url) ||
        (value.lifecycle_url !== undefined &&
          !isDashboardURL(value.lifecycle_url)) ||
        ["installed_version", "available_version"].some(
          (key) =>
            value[key] !== undefined &&
            (typeof value[key] !== "string" ||
              (value[key] as string).length > 128),
        ) ||
        (value.version_checked !== undefined &&
          (typeof value.version_checked !== "string" ||
            !Number.isFinite(Date.parse(value.version_checked)))) ||
        Object.keys(value.github_account).some(
          (key) => !["id", "login", "type"].includes(key),
        )
      )
        bad();
      const account =
        value.github_account as import("./installation-details.ts").InstalledGitHubAccount;
      return json(
        200,
        await service.reportInstallation(bearer(request), {
          github_account: {
            id: account.id,
            login: account.login,
            type: account.type,
          },
          dashboard_url: value.dashboard_url as string,
          ...(value.lifecycle_url
            ? { lifecycle_url: value.lifecycle_url as string }
            : {}),
          ...(value.installed_version
            ? { installed_version: value.installed_version as string }
            : {}),
          ...(value.available_version
            ? { available_version: value.available_version as string }
            : {}),
          ...(value.version_checked
            ? { version_checked: value.version_checked as string }
            : {}),
        }),
      );
    }
    if (!["/api/license", "/api/license/trial-start"].includes(path))
      reject(404, "not_found", "This licensing operation does not exist.");
    if (path === "/api/license") {
      if ((await bytes(request)).length !== 0) bad();
      return json(200, (await service.authenticate(bearer(request))).license);
    }
    const value = await data(request, ["started_at"]);
    const operationId = uuid(request.headers.get("idempotency-key"));
    if (
      typeof value.started_at !== "string" ||
      !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?Z$/.test(
        value.started_at as string,
      ) ||
      !Number.isFinite(Date.parse(value.started_at as string)) ||
      Date.parse(value.started_at as string) > service.deps.now() + 300_000
    )
      bad();
    const started = new Date(
      Date.parse(value.started_at as string),
    ).toISOString();
    if (
      started !==
      (value.started_at as string).replace(
        /(?:\.(\d{1,3}))?Z$/,
        (_match, fraction: string | undefined) =>
          `.${(fraction ?? "").padEnd(3, "0")}Z`,
      )
    )
      bad();
    const registration = await service.authenticate(bearer(request));
    return json(200, await service.trial(registration, operationId, started));
  });
}

type Approval = {
  owner: string;
  account: string;
  link: string;
  expires: number;
};
const cookieName = "mar_connection_approval";
function flowCookie(request: Request) {
  const value = request.headers
    .get("cookie")
    ?.split(";")
    .map((part) => part.trim())
    .find((part) => part.startsWith(cookieName + "="))
    ?.slice(cookieName.length + 1);
  return value && /^[A-Za-z0-9_-]{43}$/.test(value) ? value : null;
}
export async function handleConnect(
  request: Request,
  service: Licensing,
  account: AccountRecord,
) {
  const path = new URL(request.url).pathname;
  if (request.method !== "GET") sameOrigin(request);
  if (path === "/api/connect" && request.method === "POST") {
    const value = await data(request, ["code"]);
    if (typeof value.code !== "string" || !/^[a-f\d]{32}$/.test(value.code))
      bad();
    const code = value.code as string;
    const saved = await service.byCode(code),
      preview = await service.preview(code, account);
    const secret = randomBytes(32).toString("base64url");
    await service.store.save([
      change(`approval/${hash(secret)}`, {
        owner: account.owner,
        account: account.id,
        link: saved.data.id,
        expires: saved.data.expires,
      }),
    ]);
    return json(200, preview, {
      "Set-Cookie": `${cookieName}=${secret}; HttpOnly; SameSite=Strict; Path=/api/connect; Max-Age=${Math.max(0, Math.floor((saved.data.expires - service.deps.now()) / 1000))}${new URL(request.url).protocol === "https:" ? "; Secure" : ""}`,
    });
  }
  const cookie = flowCookie(request);
  const flow = cookie
    ? await service.store.get<Approval>(`approval/${hash(cookie)}`)
    : null;
  if (
    !flow ||
    flow.data.owner !== account.owner ||
    flow.data.account !== account.id
  )
    reject(
      403,
      "approval_required",
      "Open the approval link from your AWS dashboard while signed in to the associated MAR account.",
    );
  if (flow!.data.expires <= service.deps.now())
    reject(
      410,
      "link_expired",
      "This connection attempt expired. Start again from your AWS dashboard.",
    );
  const saved = await service.link(flow!.data.link);
  if (request.method === "GET" && path === "/api/connect")
    return json(200, await service.previewLink(saved, account));
  if (
    request.method === "POST" &&
    ["/api/connect/approve", "/api/connect/deny"].includes(path)
  ) {
    const value = await data(request, ["link_id", "use", "confirmed"]);
    if (
      value.use !== undefined &&
      (!["commercial", "noncommercial"].includes(value.use as string) ||
        value.confirmed !== true)
    )
      bad();
    if (uuid(value.link_id) !== flow!.data.link)
      reject(
        409,
        "approval_changed",
        "Another connection was opened in this browser. Refresh to review the current request, or reopen the intended approval link from your AWS dashboard.",
      );
    return json(
      200,
      await service.approve(
        saved.data.id,
        account,
        path.endsWith("/deny"),
        value.use as AccountUse | undefined,
      ),
    );
  }
  reject(404, "not_found", "This connection action does not exist.");
}

export async function handleInstallationAccount(
  request: Request,
  service: Licensing,
  account: AccountRecord,
) {
  const path = new URL(request.url).pathname;
  if (request.method === "GET" && path === "/api/account/installations")
    return json(200, { installations: await service.installations(account) });
  if (
    request.method === "POST" &&
    [
      "/api/account/installations/disconnect",
      "/api/account/installations/use",
      "/api/account/installations/remove",
    ].includes(path)
  ) {
    sameOrigin(request);
    const changingUse = path.endsWith("/use");
    const removing = path.endsWith("/remove");
    const value = await data(
      request,
      changingUse
        ? ["installation_id", "revision", "use", "confirmed"]
        : removing
          ? ["installation_id", "revision", "confirmed"]
          : ["installation_id", "confirmed"],
    );
    const id = uuid(value.installation_id);
    if (value.confirmed !== true) bad();
    if (changingUse) {
      if (
        !["commercial", "noncommercial"].includes(value.use as string) ||
        !Number.isSafeInteger(value.revision) ||
        (value.revision as number) < 0
      )
        bad();
      await service.changeUse(
        account,
        id,
        value.use as AccountUse,
        value.revision as number,
      );
    } else if (removing) {
      if (
        !Number.isSafeInteger(value.revision) ||
        (value.revision as number) < 0
      )
        bad();
      await service.removeSetup(account, id, value.revision as number);
    } else await service.disconnect(account, id);
    return json(200, { installations: await service.installations(account) });
  }
  return json(404, {
    error: "not_found",
    message: "This installation action does not exist.",
  });
}
