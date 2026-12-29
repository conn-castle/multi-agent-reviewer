import {
  isDashboardURL,
  isInstalledGitHubAccount,
} from "./installation-details.ts";
import type { AccountRecord, AccountUse } from "./account.ts";
import { trustedClientAddress } from "./client-address.ts";
import {
  bad,
  data,
  json,
  readBytes,
  reject,
  sameOrigin,
  withErrorPolicy,
  serviceErrors,
} from "./http.ts";
import { isUUIDv4 } from "./identifiers.ts";
import { hash, type Licensing } from "./licensing.ts";
import { change } from "./license-store.ts";
import { randomBytes } from "node:crypto";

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
  if (!isUUIDv4(value)) bad();
  return value;
}
export function safely(operation: string, run: () => Promise<Response>) {
  return withErrorPolicy(serviceErrors(operation), run);
}

export function unknownLicenseOperation(request: Request) {
  return safely("license", async () => {
    if (new URL(request.url).search) bad();
    reject(404, "not_found", "This licensing operation does not exist.");
  });
}

export function handleLicense(
  request: Request,
  load: () => Promise<Licensing>,
  action:
    | "license"
    | "installation"
    | "trial_start"
    | "create_link"
    | { claim: string },
) {
  const url = new URL(request.url);
  // Next decodes route parameters. Only literal hex digits and dashes matched the original URL.
  if (
    typeof action === "object" &&
    (url.pathname.includes("%") || !/^[a-f\d-]{36}$/i.test(action.claim))
  )
    return unknownLicenseOperation(request);
  const operation =
    typeof action === "object"
      ? "claim"
      : action === "installation"
        ? "license"
        : action;
  return safely(operation, async () => {
    if (url.search) bad();
    const expected = action === "license" ? "GET" : "POST";
    if (request.method !== expected)
      reject(
        405,
        "method_not_allowed",
        "This licensing operation uses a different HTTP method.",
      );
    const service = await load();
    if (action === "create_link") {
      const value = await data(request, ["installation_id", "label"]),
        installation = uuid(value.installation_id);
      if (
        value.label !== undefined &&
        (typeof value.label !== "string" ||
          value.label.length > 80 ||
          /[\x00-\x1f\x7f]/.test(value.label))
      )
        bad();
      return json(
        201,
        await service.create(
          installation,
          (value.label as string | undefined)?.trim() ?? "",
          trustedClientAddress(request),
        ),
      );
    }
    if (typeof action === "object") {
      if ((await readBytes(request)).length !== 0) bad();
      const result = await service.claim(uuid(action.claim), bearer(request));
      return json(result.status === "pending" ? 202 : 200, result);
    }
    if (action === "installation") {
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
    if (action === "license") {
      if ((await readBytes(request)).length !== 0) bad();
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
  load: () => Promise<
    { service: Licensing; account: AccountRecord } | Response
  >,
) {
  const path = new URL(request.url).pathname;
  if (
    ![
      "GET /api/account/installations",
      "POST /api/account/installations/disconnect",
      "POST /api/account/installations/use",
      "POST /api/account/installations/remove",
    ].includes(`${request.method} ${path}`)
  )
    return json(404, {
      error: "not_found",
      message: "This installation action does not exist.",
    });
  const loaded = await load();
  if (loaded instanceof Response) return loaded;
  const { service, account } = loaded;
  if (request.method === "POST") {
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
  }
  return json(200, { installations: await service.installations(account) });
}
