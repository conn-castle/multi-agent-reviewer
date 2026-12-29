import "next/dist/server/node-environment-baseline.js";
import { unstable_doesMiddlewareMatch as matches } from "next/experimental/testing/server.js";
import { SSMClient } from "@aws-sdk/client-ssm";
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { test } from "node:test";
import { build } from "esbuild";
import { renderToStaticMarkup } from "react-dom/server";
import * as analytics from "../lib/marketing-analytics.ts";
import { NextRequest } from "next/server.js";

const require = createRequire(import.meta.url);
// realClerk loads the installed Clerk SDK (as an external module) instead of
// the fixture, so its middleware and request contract run for real.
// decision is the proxy's forwarded authentication decision for the request
// the bundle serves; a signed-in or signed-out owner implies "ready".
async function boundary(
  entry: string,
  owner?: string | null,
  realClerk = false,
  decision = owner === undefined ? undefined : "ready",
) {
  const directory = mkdtempSync(join(tmpdir(), "website-boundary-"));
  const outfile = join(directory, "boundary.mjs");
  try {
    await build({
      entryPoints: [fileURLToPath(new URL(`../${entry}`, import.meta.url))],
      outfile,
      bundle: true,
      platform: "node",
      format: "esm",
      jsx: "automatic",
      plugins: [
        {
          name: "boundary-dependencies",
          setup(build) {
            // Server code loads Clerk with dynamic import(); client components
            // import it statically and are only client references on the server.
            // Unready, a server import fails at module init, as Clerk would then
            // keep an empty secret for the life of the process.
            build.onResolve(
              { filter: /^@clerk\/nextjs(?:\/server)?$/ },
              ({ kind }) =>
                realClerk
                  ? undefined
                  : {
                      path:
                        owner === undefined && kind === "dynamic-import"
                          ? "clerk-unready-server"
                          : "clerk",
                      namespace: "fixture",
                    },
            );
            build.onResolve({ filter: /^next\/navigation$/ }, () => ({
              path: "navigation",
              namespace: "fixture",
            }));
            build.onResolve({ filter: /^next\/headers$/ }, () => ({
              path: "headers",
              namespace: "fixture",
            }));
            build.onResolve(
              { filter: /\/(?:account-store|licensing-aws)$/ },
              () => ({ path: "storage", namespace: "fixture" }),
            );
            build.onResolve({ filter: /\.css$/ }, () => ({
              path: "css",
              namespace: "fixture",
            }));
            build.onLoad(
              { filter: /.*/, namespace: "fixture" },
              ({ path }) => ({
                contents:
                  path === "clerk-unready-server"
                    ? 'throw new Error("Clerk server SDK imported before its secret loaded")'
                    : path === "clerk" && owner !== undefined
                      ? `export function ClerkProvider({children}){return children}; export async function auth(){return {userId:${JSON.stringify(owner)}}}; export async function clerkClient(){return globalThis.__clerkClientMock ?? {users:{deleteUser:async()=>{}}}}; export function Show(){return null}; export function SignOutButton(){return null}`
                      : path === "storage" && owner !== undefined
                        ? `export function accountStore(){return globalThis.__accountStoreMock ?? {limitLookup:async()=>{}}}; export async function licensing(){throw new Error("Unexpected licensing lookup")}`
                        : path === "clerk"
                          ? 'export function ClerkProvider(){throw new Error("Unready Clerk provider rendered")}; export function Show(){throw new Error("Unready Clerk UI rendered")}; export function SignOutButton(){throw new Error("Unready account rendered")}; export async function auth(){throw new Error("Unready authentication invoked")}; export async function clerkClient(){throw new Error("Unready clerkClient invoked")}; export async function currentUser(){throw new Error("Unready user lookup")}; export function clerkMiddleware(){throw new Error("Unready Clerk middleware invoked")}'
                          : path === "headers"
                            ? `export async function headers(){return new Headers(${JSON.stringify(decision ? { "x-mar-authentication": decision } : {})})}`
                            : path === "navigation"
                              ? 'export function usePathname(){return "/"}; export function redirect(){throw new Error("Unexpected redirect")}'
                              : path === "storage"
                                ? 'export function accountStore(){throw new Error("Unexpected account storage write")}; export async function licensing(){throw new Error("Unexpected licensing lookup")}; export async function downloadRenewals(){throw new Error("Unexpected renewal lookup")}'
                                : "",
                loader: "js",
              }),
            );
            build.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
              path: require.resolve(path),
              external: true,
            }));
          },
        },
      ],
    });
    return await import(pathToFileURL(outfile).href);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

test("Clerk configuration failure preserves public rendering, unavailable account UI and machine proxy routing", async (t) => {
  const original = { ...process.env };
  const logs: string[] = [];
  t.mock.method(console, "error", (value: unknown) => logs.push(String(value)));
  let reads = 0;
  const server = createServer((_request, response) => {
    reads++;
    response.writeHead(200, { "content-type": "application/x-amz-json-1.1" });
    response.end(
      JSON.stringify({
        Parameter: { Type: "String", Value: "sk_test_private_fixture" },
      }),
    );
  });
  try {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    assert.ok(address && typeof address !== "string");
    Object.assign(process.env, {
      MAR_WEBSITE_COMING_SOON: "false",
      MAR_AWS_REGION: "us-east-1",
      MAR_CLERK_SECRET_PARAMETER: "/test/clerk",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
      AWS_ENDPOINT_URL_SSM: `http://127.0.0.1:${address.port}`,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    for (const key of [
      "CLERK_SECRET_KEY",
      "AWS_PROFILE",
      "AWS_SESSION_TOKEN",
      "NEXT_PHASE",
    ])
      delete process.env[key];
    const proxy = await boundary("proxy.ts");
    for (const path of [
      "/",
      "/contact",
      "/docs",
      "/docs/aws-setup",
      "/install/help",
      "/api/license",
      "/api/license/trial-start",
      "/api/license/installation",
      "/api/installation-links",
    ]) {
      const response = await proxy.default(
        new NextRequest(`https://multiagentreviewer.com${path}`),
        {},
      );
      assert.equal(response.headers.get("x-middleware-next"), "1");
    }
    assert.equal(reads, 0, "public/machine proxy requests must not load Clerk");
    const layout = await boundary("app/layout.tsx");
    const html = renderToStaticMarkup(
      layout.default({ children: "Public product information" }),
    );
    assert.match(html, /Public product information/);
    assert.match(html, /Sign in/);
    const clerkShell = await boundary(
      "components/ClerkShell.tsx",
      undefined,
      false,
      "unavailable",
    );
    assert.equal(
      renderToStaticMarkup(
        await clerkShell.default({ children: "Unavailable auth shell" }),
      ),
      "Unavailable auth shell",
    );
    const accountLayout = await boundary(
      "app/account/layout.tsx",
      undefined,
      false,
      "unavailable",
    );
    const accountLayoutElement = accountLayout.default({
      children: "Account shell",
    });
    assert.equal(
      renderToStaticMarkup(
        await accountLayoutElement.type(accountLayoutElement.props),
      ),
      "Account shell",
    );
    for (const page of [
      "app/sign-in/[[...sign-in]]/page.tsx",
      "app/sign-up/[[...sign-up]]/page.tsx",
    ]) {
      const signIn = await boundary(page);
      assert.match(
        renderToStaticMarkup(await signIn.default()),
        /Website sign-in is currently unavailable/,
      );
    }
    const account = await boundary("app/account/page.tsx");
    const unavailable = renderToStaticMarkup(await account.default());
    assert.match(unavailable, /Website sign-in is currently unavailable/);
    assert.doesNotMatch(unavailable, /Licensed accounts|Account settings/);
    const installations = await boundary(
      "app/api/account/installations/[[...action]]/route.ts",
    );
    const blocked = await installations.GET(
      new Request("https://multiagentreviewer.com/api/account/installations"),
    );
    assert.equal(blocked.status, 503);
    assert.equal((await blocked.json()).error, "licensing_unavailable");
    delete process.env.MAR_ACCOUNT_TABLE;
    const progress = await boundary(
      "app/api/account/installations/[id]/progress/route.ts",
    );
    const unavailableProgress = await progress.GET(
      new Request(
        "https://multiagentreviewer.com/api/account/installations/saved-id/progress",
      ),
      { params: Promise.resolve({ id: "saved-id" }) },
    );
    assert.equal(unavailableProgress.status, 503);
    assert.match(
      (await unavailableProgress.json()).message,
      /Installation status is unavailable/,
    );
    assert.ok(logs.length >= 2);
    assert.ok(logs.every((line) => JSON.parse(line).level === "error"));
    assert.doesNotMatch(logs.join("\n"), /private_fixture/);
    assert.equal(process.env.CLERK_SECRET_KEY, undefined);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test("installer requests run through real Clerk middleware and signed-out visitors get the sign-in step", async () => {
  const original = { ...process.env };
  try {
    Object.assign(process.env, {
      MAR_WEBSITE_COMING_SOON: "false",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: `pk_test_${Buffer.from("fixture.clerk.accounts.dev$").toString("base64")}`,
      CLERK_SECRET_KEY: "sk_test_fixture",
    });
    delete process.env.MAR_CLERK_SECRET_PARAMETER;
    // The page's server auth() requires Clerk middleware for this request;
    // production returned 500 when /install bypassed it.
    const proxy = await boundary("proxy.ts", undefined, true);
    const response = await proxy.default(
      new NextRequest(
        "https://multiagentreviewer.com/install?purpose=commercial",
      ),
      { waitUntil() {} },
    );
    assert.equal(response.headers.get("x-clerk-auth-status"), "signed-out");
    const page = await boundary("app/install/page.tsx", null);
    const html = renderToStaticMarkup(
      await page.default({
        searchParams: Promise.resolve({ purpose: "commercial" }),
      }),
    );
    assert.match(html, /First, sign in to MAR\./);
    assert.match(html, /redirect_url=%2Finstall%3Fpurpose%3Dcommercial/);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});

test("each request's proxy decision governs server auth, even after a later request recovers", async (t) => {
  const original = { ...process.env };
  t.mock.method(console, "error", () => {});
  t.mock.timers.enable({ apis: ["Date"], now: Date.now() });
  let reads = 0;
  // A transient SSM outage spans the first request's two attempts.
  const server = createServer((_request, response) => {
    reads++;
    response.writeHead(reads <= 2 ? 500 : 200, {
      "content-type": "application/x-amz-json-1.1",
    });
    response.end(
      JSON.stringify(
        reads <= 2
          ? { __type: "InternalServerError", message: "synthetic" }
          : { Parameter: { Type: "SecureString", Value: "sk_test_fixture" } },
      ),
    );
  });
  // Next forwards proxy request headers under this prefix.
  const forwarded = (response: Response, name: string) =>
    response.headers.get(`x-middleware-request-${name}`);
  try {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    assert.ok(address && typeof address !== "string");
    Object.assign(process.env, {
      MAR_WEBSITE_COMING_SOON: "false",
      MAR_AWS_REGION: "us-east-1",
      MAR_CLERK_SECRET_PARAMETER: "/test/clerk",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: `pk_test_${Buffer.from("fixture.clerk.accounts.dev$").toString("base64")}`,
      AWS_ENDPOINT_URL_SSM: `http://127.0.0.1:${address.port}`,
      AWS_ACCESS_KEY_ID: "synthetic",
      AWS_SECRET_ACCESS_KEY: "synthetic",
      AWS_EC2_METADATA_DISABLED: "true",
    });
    for (const key of [
      "CLERK_SECRET_KEY",
      "AWS_PROFILE",
      "AWS_SESSION_TOKEN",
      "NEXT_PHASE",
    ])
      delete process.env[key];
    const proxy = await boundary("proxy.ts", undefined, true);
    const spoof = { "x-mar-authentication": "ready" };
    const failed = await proxy.default(
      new NextRequest("https://multiagentreviewer.com/install", {
        headers: spoof,
      }),
      { waitUntil() {} },
    );
    assert.equal(reads, 2);
    assert.equal(forwarded(failed, "x-mar-authentication"), "unavailable");
    const publicPage = await proxy.default(
      new NextRequest("https://multiagentreviewer.com/contact", {
        headers: spoof,
      }),
      { waitUntil() {} },
    );
    assert.equal(forwarded(publicPage, "x-mar-authentication"), null);
    // Past the backoff, a later request recovers and runs Clerk middleware.
    t.mock.timers.tick(10_000);
    const recovered = await proxy.default(
      new NextRequest("https://multiagentreviewer.com/install"),
      { waitUntil() {} },
    );
    assert.equal(reads, 3);
    assert.equal(forwarded(recovered, "x-mar-authentication"), "ready");
    assert.equal(forwarded(recovered, "x-clerk-auth-status"), "signed-out");
    // The failed request's page still follows its own decision: the fixture
    // auth() throws, as Clerk does for a request its middleware skipped.
    const failedPage = await boundary(
      "app/install/page.tsx",
      undefined,
      false,
      forwarded(failed, "x-mar-authentication")!,
    );
    const html = renderToStaticMarkup(
      await failedPage.default({ searchParams: Promise.resolve({}) }),
    );
    assert.match(html, /First, sign in to MAR\./);
    // The key is now in the process, yet the failed request's layout and
    // sign-in pages still follow its decision; the unready fixture fails if
    // they import Clerk's server SDK.
    const decision = forwarded(failed, "x-mar-authentication")!;
    const layout = await boundary("app/layout.tsx", undefined, false, decision);
    assert.match(
      renderToStaticMarkup(layout.default({ children: "Installer" })),
      /Installer/,
    );
    const clerkShell = await boundary(
      "components/ClerkShell.tsx",
      undefined,
      false,
      decision,
    );
    assert.equal(
      renderToStaticMarkup(
        await clerkShell.default({ children: "Installer shell" }),
      ),
      "Installer shell",
    );
    const readyClerkShell = await boundary(
      "components/ClerkShell.tsx",
      "fixture-owner",
      false,
      "ready",
    );
    assert.equal(
      renderToStaticMarkup(
        await readyClerkShell.default({ children: "Ready shell" }),
      ),
      "Ready shell",
    );
    for (const entry of [
      "app/sign-in/[[...sign-in]]/page.tsx",
      "app/sign-up/[[...sign-up]]/page.tsx",
    ]) {
      const page = await boundary(entry, undefined, false, decision);
      assert.match(
        renderToStaticMarkup(await page.default()),
        /Website sign-in is currently unavailable/,
      );
    }
    assert.equal(
      reads,
      3,
      "pages for this request do not load Clerk themselves",
    );
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test("unsupported installation paths and methods return 404 before auth, licensing or account writes", async () => {
  const route = await boundary(
    "app/api/account/installations/[[...action]]/route.ts",
  );
  for (const [path, method] of [
    ["/api/account/installations/unknown", "GET"],
    ["/api/account/installations", "POST"],
    ["/api/account/installations/disconnect", "GET"],
    ["/api/account/installations", "DELETE"],
  ]) {
    const response = await route[method](
      new Request(`https://multiagentreviewer.com${path}`, { method }),
    );
    assert.equal(response.status, 404);
    assert.equal((await response.json()).error, "not_found");
  }
});

test("explicit machine routes keep JSON errors for unknown paths, wrong methods and unavailable licensing", async (t) => {
  t.mock.method(console, "error", () => {});
  const original = { ...process.env };
  t.after(() => {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  });
  Object.assign(process.env, {
    MAR_AWS_REGION: "us-east-1",
    MAR_ACCOUNT_TABLE: "unused",
  });
  const unavailable = [503, "licensing_unavailable"] as const;
  const wrongMethod = [405, "method_not_allowed"] as const;
  const missing = [404, "not_found"] as const;
  const claim = "installation-links/[link_id]/claim";
  const id = crypto.randomUUID();
  for (const [entry, method, [status, error], segment = "unsupported"] of [
    ["installation-links", "POST", unavailable],
    ["installation-links", "GET", wrongMethod],
    ["installation-links/[...unknown]", "POST", missing],
    ["installation-links/[...unknown]", "POST", unavailable, `${id}/CLAIM`],
    [claim, "POST", unavailable, id],
    [claim, "DELETE", wrongMethod, id],
    [claim, "POST", missing, id.replace("-", "%2D")],
    [claim, "POST", missing, "not-a-link"],
    ["license", "GET", unavailable],
    ["license", "POST", wrongMethod],
    ["license/trial-start", "GET", wrongMethod],
    ["license/installation", "PUT", wrongMethod],
    ["license/[...unknown]", "GET", missing],
    ["installation-downloads/connect", "POST", unavailable],
    ["installation-downloads/status", "POST", [401, "status_credentials"]],
    ["installation-downloads/renewal", "POST", [503, "download_unavailable"]],
  ] as const) {
    const route = await boundary(`app/api/${entry}/route.ts`);
    const path = entry.replace(/\[.*\]/, segment);
    const params = {
      link_id: decodeURIComponent(segment),
      unknown: segment.split("/"),
    };
    const response = await route[method](
      new Request(`https://multiagentreviewer.com/api/${path}`, { method }),
      { params: Promise.resolve(params) },
    );
    const body = await response.json();
    assert.deepEqual([response.status, body.error], [status, error], entry);
    assert.ok(body.request_id, entry);
  }
  for (const kind of ["connect", "status", "renewal"]) {
    const path = `api/installation-downloads/${kind}`;
    const { GET } = await boundary(`app/${path}/route.ts`);
    const response = await GET(
      new Request(`https://multiagentreviewer.com/${path}`),
    );
    assert.equal(response.status, 404, kind);
    assert.deepEqual(await response.json(), {
      message: "This installation download does not exist.",
    });
  }
});

test("administrator route authenticates and validates before public lookup and returns only the transient selection", async (t) => {
  const original = { ...process.env };
  let calls = 0;
  t.mock.method(SSMClient.prototype, "send", async () => ({
    Parameter: { Type: "SecureString", Value: "a".repeat(40) },
  }));
  t.mock.method(globalThis, "fetch", async () => {
    calls++;
    return Response.json({
      id: 77,
      login: "approved-admin",
      type: "User",
      name: "Private profile field",
      email: "not-returned@example.invalid",
    });
  });
  Object.assign(process.env, {
    NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
    CLERK_SECRET_KEY: "sk_test_fixture",
    MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
    MAR_GITHUB_OAUTH_SECRET_PARAMETER: "/test/github",
    MAR_AWS_REGION: "us-east-1",
  });
  delete process.env.MAR_CLERK_SECRET_PARAMETER;
  const post = (value: unknown, origin = "https://multiagentreviewer.com") =>
    new Request(
      "https://multiagentreviewer.com/api/account/install/administrator",
      {
        method: "POST",
        headers: { Origin: origin, "Content-Type": "application/json" },
        body: JSON.stringify(value),
      },
    );
  try {
    const signedOut = await boundary(
      "app/api/account/install/administrator/route.ts",
      null,
    );
    assert.equal(
      (await signedOut.POST(post({ login: "approved-admin" }))).status,
      401,
    );
    const signedIn = await boundary(
      "app/api/account/install/administrator/route.ts",
      "fixture-owner",
    );
    assert.equal(
      (
        await signedIn.POST(
          post({ login: "https://github.com/approved-admin" }),
        )
      ).status,
      400,
    );
    assert.equal(
      (
        await signedIn.POST(
          post({ login: "approved-admin" }, "https://attacker.example"),
        )
      ).status,
      403,
    );
    assert.equal(calls, 0);
    const response = await signedIn.POST(post({ login: "approved-admin" }));
    assert.equal(response.status, 200);
    assert.deepEqual(await response.json(), {
      id: 77,
      login: "approved-admin",
    });
    assert.equal(calls, 1);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});

test("public release catalog passes coming-soon proxy without preview or Clerk while account routes stay gated", async (t) => {
  const original = { ...process.env };
  const ssm = t.mock.method(SSMClient.prototype, "send", async () => {
    throw new Error("Public catalog must not load authentication credentials");
  });
  try {
    for (const key of [
      "CLERK_SECRET_KEY",
      "NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY",
      "MAR_CLERK_SECRET_PARAMETER",
    ])
      delete process.env[key];
    const proxy = await boundary("proxy.ts");
    const catalog = await boundary("app/api/releases/route.ts");
    const pin = (file: string) => ({
      key: "",
      url: `https://dfixture.cloudfront.net/releases/v1.2.3/${"b".repeat(64)}/${"a".repeat(64)}/${file}`,
      sha256: "a".repeat(64),
      bytes: 1,
    });
    const configured = {
      protocol: "mar-lifecycle/2",
      entries: [
        {
          version: "v1.2.3",
          bundle_id: "b".repeat(64),
          release: pin("release.json"),
          worker: pin("worker"),
          withdrawn: false,
        },
      ],
    };
    // Both explicit true and the production default keep the preview gate on.
    for (const comingSoon of ["true", undefined]) {
      if (comingSoon === undefined) delete process.env.MAR_WEBSITE_COMING_SOON;
      else process.env.MAR_WEBSITE_COMING_SOON = comingSoon;
      for (const raw of [undefined, JSON.stringify(configured)]) {
        if (raw === undefined) delete process.env.MAR_UPGRADE_CATALOG;
        else process.env.MAR_UPGRADE_CATALOG = raw;
        const request = new NextRequest(
          "https://multiagentreviewer.com/api/releases",
        );
        assert.equal(request.cookies.get("mar_preview"), undefined);
        const forwarded = await proxy.default(request, {});
        assert.equal(forwarded.headers.get("x-middleware-next"), "1");
        assert.match(forwarded.headers.get("cache-control"), /no-store/);
        assert.equal(
          forwarded.headers.get("x-middleware-request-x-mar-authentication"),
          null,
        );
        const response = await catalog.GET();
        assert.equal(response.status, 200);
        assert.equal(response.headers.get("cache-control"), "no-store");
        assert.equal(
          await response.text(),
          raw ?? JSON.stringify({ protocol: "mar-lifecycle/2", entries: [] }),
        );
      }
      for (const raw of [
        "invalid JSON",
        JSON.stringify({ protocol: "wrong", entries: [] }),
        JSON.stringify({ protocol: "mar-lifecycle/2", entries: {} }),
      ]) {
        process.env.MAR_UPGRADE_CATALOG = raw;
        const forwarded = await proxy.default(
          new NextRequest("https://multiagentreviewer.com/api/releases"),
          {},
        );
        assert.equal(forwarded.headers.get("x-middleware-next"), "1");
        const response = await catalog.GET();
        assert.equal(
          response.status,
          503,
          "invalid configuration fails in GET",
        );
        assert.deepEqual(await response.json(), {
          error: "Release catalog configuration is invalid",
        });
      }
      for (const pathname of [
        "/api/account",
        "/api/account/installations",
        "/api/releases/extra",
        "/api/releases/",
        "/api/releases-other",
      ]) {
        const response = await proxy.default(
          new NextRequest(`https://multiagentreviewer.com${pathname}`),
          {},
        );
        assert.equal(response.status, 503);
        assert.equal(response.headers.get("x-middleware-next"), null);
        assert.deepEqual(await response.json(), {
          message: "The website is not available yet.",
        });
      }
      const license = await proxy.default(
        new NextRequest("https://multiagentreviewer.com/api/license"),
        {},
      );
      assert.equal(license.headers.get("x-middleware-next"), "1");
    }
    assert.equal(ssm.mock.callCount(), 0);
    assert.equal(process.env.CLERK_SECRET_KEY, undefined);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});

test("proxy routes /api/releases/latest and /api/billing/webhook as machine requests and prevents preview open redirects", async () => {
  const original = { ...process.env };
  try {
    Object.assign(process.env, {
      MAR_WEBSITE_COMING_SOON: "true",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: `pk_test_${Buffer.from("fixture.clerk.accounts.dev$").toString("base64")}`,
      CLERK_SECRET_KEY: "sk_test_fixture",
    });
    delete process.env.MAR_CLERK_SECRET_PARAMETER;
    const proxy = await boundary("proxy.ts", undefined, true);

    for (const path of ["/api/releases/latest", "/api/billing/webhook"]) {
      const response = await proxy.default(
        new NextRequest(`https://multiagentreviewer.com${path}`),
        { waitUntil() {} },
      );
      assert.equal(response.headers.get("x-middleware-next"), "1");
      assert.equal(
        response.headers.get("x-middleware-request-x-mar-authentication"),
        null,
        `${path} must not invoke Clerk middleware`,
      );
      assert.match(response.headers.get("cache-control") ?? "", /no-store/);
    }

    for (const blocked of [
      "/api/releases/latest/extra",
      "/api/billing/webhook/extra",
      "/api/account/billing/checkout",
    ]) {
      const response = await proxy.default(
        new NextRequest(`https://multiagentreviewer.com${blocked}`),
        { waitUntil() {} },
      );
      assert.equal(response.status, 503);
    }

    process.env.MAR_WEBSITE_COMING_SOON = "false";
    const launchedLatest = await proxy.default(
      new NextRequest("https://multiagentreviewer.com/api/releases/latest"),
      { waitUntil() {} },
    );
    assert.equal(launchedLatest.headers.get("x-middleware-next"), "1");
    assert.equal(launchedLatest.headers.get("cache-control"), null);

    const billingAccount = await proxy.default(
      new NextRequest(
        "https://multiagentreviewer.com/api/account/billing/checkout",
      ),
      { waitUntil() {} },
    );
    assert.equal(
      billingAccount.headers.get("x-middleware-request-x-mar-authentication"),
      "ready",
    );

    process.env.MAR_WEBSITE_COMING_SOON = "true";
    for (const [url, hostHeader, expectedOrigin] of [
      [
        "https://multiagentreviewer.com//evil.com?preview=1",
        "multiagentreviewer.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/\\evil.com?preview=1",
        "multiagentreviewer.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com///evil.com/path?preview=0",
        "multiagentreviewer.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "user@evil.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "evil.com/path",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "evil.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "evil.com:8443",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "notmultiagentreviewer.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "multiagentreviewer.com.evil.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "fakeamplifyapp.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "amplifyapp.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://multiagentreviewer.com/account?preview=1",
        "multiagentreviewer.com:8443",
        "https://multiagentreviewer.com",
      ],
      [
        "http://127.0.0.1:3000/account?preview=1",
        "evil.com",
        // NextRequest normalizes loopback 127.0.0.1 in nextUrl to localhost.
        "http://localhost:3000",
      ],
      [
        "https://internal.example:3000/account?preview=1",
        "multiagentreviewer.com",
        "https://multiagentreviewer.com",
      ],
      [
        "https://internal.example:3000/account?preview=1",
        "www.multiagentreviewer.com",
        "https://www.multiagentreviewer.com",
      ],
      [
        "https://internal.example:3000/account?preview=1",
        "main.d1234abcd.amplifyapp.com",
        "https://main.d1234abcd.amplifyapp.com",
      ],
      [
        "http://127.0.0.1:3000/account?preview=1",
        "127.0.0.1:3000",
        "http://127.0.0.1:3000",
      ],
      [
        "http://localhost:3000/account?preview=1",
        "localhost:3000",
        "http://localhost:3000",
      ],
      [
        "http://[::1]:3000/account?preview=1",
        "[::1]:3000",
        "http://[::1]:3000",
      ],
    ] as const) {
      const redirect = await proxy.default(
        new NextRequest(url, { headers: { host: hostHeader } }),
        { waitUntil() {} },
      );
      assert.equal(redirect.status, 303);
      const location = redirect.headers.get("location");
      assert.ok(location);
      const parsed = new URL(location);
      assert.equal(parsed.origin, expectedOrigin);
      assert.equal(parsed.searchParams.has("preview"), false);
    }

    Object.assign(process.env, {
      NODE_ENV: "development",
      MAR_WEBSITE_DEV_HOST: "review.example",
    });
    const devRedirect = await proxy.default(
      new NextRequest("http://localhost:3000/account?preview=1", {
        headers: { host: "review.example:8497" },
      }),
      { waitUntil() {} },
    );
    assert.equal(devRedirect.status, 303);
    assert.equal(
      devRedirect.headers.get("location"),
      "http://review.example:8497/account",
    );

    Object.assign(process.env, { NODE_ENV: "production" });
    const prodRejectedDevHost = await proxy.default(
      new NextRequest("http://localhost:3000/account?preview=1", {
        headers: { host: "review.example:8497" },
      }),
      { waitUntil() {} },
    );
    assert.equal(prodRejectedDevHost.status, 303);
    assert.equal(
      prodRejectedDevHost.headers.get("location"),
      "http://localhost:3000/account",
    );
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});

test("next.config.ts and hosting.cfn.yml preserve security headers, screenshot marker, and production parameters", async () => {
  const nextConfigText = readFileSync(
    fileURLToPath(new URL("../next.config.ts", import.meta.url)),
    "utf8",
  );
  assert.equal(nextConfigText.split("export default config;").length, 2);
  const nextConfigModule = await import("../next.config.ts");
  const nextConfig = nextConfigModule.default;
  assert.equal(nextConfig.agentRules, false);
  assert.equal(nextConfig.skipTrailingSlashRedirect, true);
  const rewrites = await nextConfig.rewrites?.();
  assert.ok(Array.isArray(rewrites));
  assert.deepEqual(
    rewrites.map((r) => `${r.source} => ${r.destination}`),
    [
      "/lantern/static/:path* => https://us-assets.i.posthog.com/static/:path*",
      "/lantern/array/:path* => https://us-assets.i.posthog.com/array/:path*",
      "/lantern/:path* => https://us.i.posthog.com/:path*",
    ],
  );
  assert.ok(nextConfig.serverExternalPackages?.includes("@aws-sdk/client-s3"));
  assert.ok(
    nextConfig.serverExternalPackages?.includes(
      "@aws-sdk/s3-request-presigner",
    ),
  );
  const headerRules = await nextConfig.headers?.();
  assert.ok(headerRules && headerRules.length > 0);
  const headers = new Map(
    headerRules[0].headers.map((entry) => [entry.key, entry.value]),
  );
  assert.equal(
    headers.get("Strict-Transport-Security"),
    "max-age=63072000; includeSubDomains",
  );
  const csp = headers.get("Content-Security-Policy") ?? "";
  assert.match(csp, /default-src 'self'/);
  assert.doesNotMatch(csp, /upgrade-insecure-requests/);

  const cfn = readFileSync(
    fileURLToPath(new URL("../hosting.cfn.yml", import.meta.url)),
    "utf8",
  );
  assert.match(cfn, /Default:\s*\/mar\/website\/production\/clerk-secret-key/);
  for (const name of [
    "MAR_INSTALLATION_BUCKET",
    "MAR_ARTIFACT_BUCKET",
    "MAR_INSTALLATION_TEMPLATE_URL",
    "MAR_UPGRADE_CATALOG",
    "MAR_CONTACT_FROM",
    "MAR_CONTACT_TO",
    "MAR_STRIPE_PRICE_ID",
    "MAR_STRIPE_SECRET_PARAMETER",
    "MAR_STRIPE_WEBHOOK_SECRET_PARAMETER",
    "MAR_STRIPE_PORTAL_CONFIGURATION_ID",
    "MAR_LICENSE_MONITOR_URL",
    "MAR_SYNTHETIC_LICENSE_KEY_PARAMETER",
    "MAR_SYNTHETIC_LICENSE_ACCOUNT_ID",
    "NEXT_PUBLIC_MAR_ANALYTICS_ENABLED",
    "MAR_ANALYTICS_ENABLED",
  ]) {
    assert.match(cfn, new RegExp(`Name:\\s*${name}|${name}:`));
  }
  for (const resource of [
    "LicenseWorkerDLQ:",
    "LicenseWorkerDLQPolicy:",
    "LicenseWorkerInvokeConfig:",
    "LicenseWorkerErrorsAlarm:",
    "LicenseWorkerThrottlesAlarm:",
    "LicenseWorkerDLQMessagesAlarm:",
    "LicenseWorkerMissingInvocationsAlarm:",
    "LicenseWorkerDLQName:",
    "LicenseWorkerDLQArn:",
  ]) {
    assert.ok(cfn.includes(resource), `hosting.cfn.yml missing ${resource}`);
  }
  assert.match(cfn, /MaximumRetryAttempts:\s*0/);
  assert.match(cfn, /Timeout:\s*180/);
  const resourceBlocks = cfn.split(/^  (?=[A-Za-z][A-Za-z0-9]*:)/m);
  const workerRole = resourceBlocks.find((block) =>
    block.startsWith("LicenseWorkerRole:\n"),
  );
  const computeRole = resourceBlocks.find((block) =>
    block.startsWith("HostingComputeRole:\n"),
  );
  assert.ok(workerRole);
  assert.doesNotMatch(workerRole, /ses:/i);
  assert.ok(computeRole);
  assert.match(computeRole, /Action: ses:SendEmail/);
  assert.deepEqual(computeRole.match(/s3:.*/g), [
    "s3:GetObject",
    's3:::${ArtifactBucket}/releases/*/worker"',
    's3:::${ArtifactBucket}/releases/*/release.json"',
  ]);
  assert.match(computeRole, /ses:FromAddress: !Ref ContactFrom/);
  assert.match(computeRole, /ses:Recipients:\s+- !Ref ContactTo/);
  assert.match(cfn, /Prefix:\s*www/);
  assert.match(cfn, /Status:\s*"301"/);
});

test("POST /api/account/delete wires Clerk user deletion with 404 idempotency", async () => {
  const original = { ...process.env };
  const deletedUsers: string[] = [];
  let deleteUserStatus: number | null = null;
  let storeDeleted = 0;
  try {
    Object.assign(process.env, {
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
      CLERK_SECRET_KEY: "sk_test_fixture",
    });
    delete process.env.MAR_CLERK_SECRET_PARAMETER;
    (globalThis as Record<string, unknown>).__clerkClientMock = {
      users: {
        deleteUser: async (userId: string) => {
          deletedUsers.push(userId);
          if (deleteUserStatus === 404) {
            throw Object.assign(new Error("Not Found"), { status: 404 });
          }
        },
      },
    };
    (globalThis as Record<string, unknown>).__accountStoreMock = {
      workspace: async (owner: string) => ({
        account: {
          id: "acct-1",
          owner,
          revision: 0,
          createdAt: "2026-10-09T00:00:00Z",
        },
        github: [],
      }),
      deleteAccount: async (
        _account: unknown,
        beforeDelete?: () => Promise<void>,
      ) => {
        await beforeDelete?.();
        storeDeleted++;
      },
    };
    const route = await boundary(
      "app/api/account/[[...action]]/route.ts",
      "owner-del",
    );
    const req = () =>
      new Request("https://multiagentreviewer.com/api/account/delete", {
        method: "POST",
        headers: {
          origin: "https://multiagentreviewer.com",
          "content-type": "application/json",
        },
        body: JSON.stringify({ revision: 0, confirmed: true }),
      });

    const first = await route.POST(req());
    assert.equal(first.status, 200);
    assert.deepEqual(await first.json(), { deleted: true });
    assert.deepEqual(deletedUsers, ["owner-del"]);
    assert.equal(storeDeleted, 1);

    deleteUserStatus = 404;
    const idempotent = await route.POST(req());
    assert.equal(idempotent.status, 200);
    assert.equal(storeDeleted, 2);
  } finally {
    delete (globalThis as Record<string, unknown>).__clerkClientMock;
    delete (globalThis as Record<string, unknown>).__accountStoreMock;
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});

test("lantern gates events, enforces referrer policy, and allows only marketing paths", async (t) => {
  const original = process.env;
  process.env = { ...original, MAR_WEBSITE_COMING_SOON: "true" };
  t.after(() => (process.env = original));
  const { default: proxy, config } = await boundary("proxy.ts");
  const base = "https://multiagentreviewer.com";
  const call = (path: string, headers?: HeadersInit) =>
    proxy(new NextRequest(base + path, { headers }), {});
  const flag = "NEXT_PUBLIC_MAR_ANALYTICS_ENABLED";
  const off =
    "/lantern /lantern/e/ /lantern/static/array.js /Lantern/static/array.js";
  delete process.env[flag];
  for (const enabled of [undefined, "false"]) {
    if (enabled) process.env[flag] = enabled;
    for (const p of off.split(" ")) {
      assert.ok(matches({ config, url: p }), p);
      const r = await call(p);
      assert.equal(r.status, 404);
      assert.equal(r.headers.get("cache-control"), "no-store");
    }
  }
  process.env[flag] = "true";
  assert.equal((await call("/lantern/e/")).status, 503);
  process.env.MAR_WEBSITE_COMING_SOON = "false";
  const bad =
    "/lantern /lantern/ /Lantern/static/array.js /lantern/api/projects/@current/";
  for (const p of bad.split(" ")) assert.equal((await call(p)).status, 404);
  const ip = "203.0.113.42";
  const strip =
    "cookie authorization proxy-authorization referer x-mar-authentication";
  const { headers } = await call("/lantern/e/", {
    ...Object.fromEntries(strip.split(" ").map((k) => [k, "x"])),
    "x-forwarded-for": ip,
  });
  assert.equal(headers.get("x-middleware-next"), "1");
  assert.equal(headers.get("x-middleware-override-headers"), "x-forwarded-for");
  assert.equal(headers.get("x-middleware-request-x-forwarded-for"), ip);

  for (const p of ["/install", "/connect", "/account"]) {
    const r = await call(p + "/?a=1", { host: "evil.com" });
    assert.equal(r.status, 308);
    assert.equal(r.headers.get("location"), p + "?a=1");
  }
  const rp = async (p: string) =>
    (await call(p)).headers.get("referrer-policy");
  assert.equal(await rp("/sign-in"), "strict-origin");
  assert.equal(await rp("/connect"), "no-referrer");

  const { isAllowlistedMarketingPath: allow } = analytics;
  const ok = "/ /lp /lp/x /docs /docs/install /contact /privacy /terms";
  const no =
    "/sign-in /sign-up /install /connect /account /account/download-renewal /get-started /api/releases /lantern/e/ /unknown";
  for (const p of ok.split(" ")) assert.ok(allow(p), p);
  for (const p of no.split(" ")) assert.ok(!allow(p), p);
  const ref = {
    $referrer: `${base}/sign-in?redirect_url=%2Fconnect%3Fcode%3Ds`,
    $referring_domain: "multiagentreviewer.com",
    $initial_referrer: "https://x.com/post",
  };
  analytics.sanitizeReferrerProperties(ref, base);
  assert.equal(ref.$referrer, "$direct");
  assert.equal(ref.$referring_domain, "$direct");
  assert.equal(ref.$initial_referrer, "https://x.com/post");
});

test("first touch preserves only public campaign and referrer fields", () => {
  const base = "https://multiagentreviewer.com";
  const { captureFirstTouchCookie: cap, parseAcquisitionCookie: parse } =
    analytics;
  const first = cap(
    `${base}/docs/install?utm_source=%20hn%20&utm_campaign=${"c".repeat(250)}&gclid=g1&ignored=x`,
    "https://news.ycombinator.com/item?id=123#top",
  );
  assert.ok(first?.endsWith("; Path=/; SameSite=Lax; Max-Age=2592000; Secure"));
  assert.deepEqual(parse(first, base), {
    utm_source: "hn",
    utm_campaign: "c".repeat(200),
    gclid: "g1",
    landing_path: "/docs/install",
    initial_referrer: "https://news.ycombinator.com",
  });
  assert.equal(cap(`${base}/?utm_source=g`, null, first), null);
  const lp = cap("http://localhost:3000/lp/demo", null, "mar_acq=%x");
  assert.ok(lp && !lp.includes("; Secure"));
  assert.deepEqual(parse(lp), { landing_path: "/lp/demo" });
  const direct = cap(`${base}/`, `${base}/connect?code=s`);
  assert.deepEqual(parse(direct), { landing_path: "/" });
  assert.equal(cap(`${base}/docs?utm_source=g`, null, direct), null);
  assert.equal(cap(`${base}/sign-in?utm_source=x`), null);
  const cookie = (fields: object) =>
    `mar_acq=${encodeURIComponent(JSON.stringify(fields))}`;
  assert.equal(parse("mar_acq=bad"), null);
  assert.equal(parse(cookie({ gclid: "a".repeat(3073) })), null);
  const invalid = {
    landing_path: "/account",
    initial_referrer: `${base}/connect`,
  };
  assert.equal(parse(cookie(invalid), base), null);

  const repo = "https://github.com/acme/secret-repo/pull/42";
  const query = {
    utm_medium: "alice@example.com",
    utm_content: "/connect?code=secret",
    gclid: "%2Fconnect%3Fcode%3Dsecret",
    utm_campaign: "redirect_url=%2Fconnect%3Fcode%3Dsecret",
    utm_source: `${base}/account?private=1`,
    utm_term: "ghp_syntheticToken12345",
  };
  const captured = cap(`${base}/?${new URLSearchParams(query)}`, repo);
  assert.ok(captured);
  const raw = decodeURIComponent(
    captured.split(";")[0].slice("mar_acq=".length),
  );
  assert.deepEqual(JSON.parse(raw), {
    landing_path: "/",
    initial_referrer: "https://github.com",
  });
  const supplied = cookie({ ...query, initial_referrer: repo });
  assert.deepEqual(parse(supplied, base), {
    initial_referrer: "https://github.com",
  });
});
