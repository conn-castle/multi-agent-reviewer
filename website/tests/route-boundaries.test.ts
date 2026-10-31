import { SSMClient } from "@aws-sdk/client-ssm";
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { mkdirSync, mkdtempSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { test } from "node:test";
import { build } from "esbuild";
import { renderToStaticMarkup } from "react-dom/server";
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
  const root =
    process.env.TMPDIR ??
    fileURLToPath(new URL("../../.agent-layer/tmp/", import.meta.url));
  mkdirSync(root, { recursive: true });
  const directory = mkdtempSync(join(root, "website-boundary-"));
  const outfile = join(directory, "boundary.mjs");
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
          build.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => ({
            contents:
              path === "clerk-unready-server"
                ? 'throw new Error("Clerk server SDK imported before its secret loaded")'
                : path === "clerk" && owner !== undefined
                  ? `export async function auth(){return {userId:${JSON.stringify(owner)}}}; export function Show(){return null}; export function SignOutButton(){return null}`
                  : path === "storage" && owner !== undefined
                    ? `export function accountStore(){return {limitLookup:async()=>{}}}; export async function licensing(){throw new Error("Unexpected licensing lookup")}`
                    : path === "clerk"
                      ? 'export function ClerkProvider(){throw new Error("Unready Clerk provider rendered")}; export function Show(){throw new Error("Unready Clerk UI rendered")}; export function SignOutButton(){throw new Error("Unready account rendered")}; export async function auth(){throw new Error("Unready authentication invoked")}; export async function currentUser(){throw new Error("Unready user lookup")}; export function clerkMiddleware(){throw new Error("Unready Clerk middleware invoked")}'
                      : path === "headers"
                        ? `export async function headers(){return new Headers(${JSON.stringify(decision ? { "x-mar-authentication": decision } : {})})}`
                        : path === "navigation"
                          ? 'export function usePathname(){return "/"}; export function redirect(){throw new Error("Unexpected redirect")}'
                          : path === "storage"
                            ? 'export function accountStore(){throw new Error("Unexpected account storage write")}; export async function licensing(){throw new Error("Unexpected licensing lookup")}'
                            : "",
            loader: "js",
          }));
          build.onResolve({ filter: /^[^./]/ }, ({ path }) => ({
            path: require.resolve(path),
            external: true,
          }));
        },
      },
    ],
  });
  return import(pathToFileURL(outfile).href);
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
      await layout.default({ children: "Public product information" }),
    );
    assert.match(html, /Public product information/);
    assert.match(html, /Sign in/);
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
      renderToStaticMarkup(await layout.default({ children: "Installer" })),
      /Installer/,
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
      protocol: "mar-lifecycle/1",
      entries: [
        {
          version: "v1.2.3",
          bundle_id: "b".repeat(64),
          release: pin("release.json"),
          worker: pin("worker"),
          sidecar: pin("compatibility.json"),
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
          raw ?? JSON.stringify({ protocol: "mar-lifecycle/1", entries: [] }),
        );
      }
      for (const raw of [
        "invalid JSON",
        JSON.stringify({ protocol: "wrong", entries: [] }),
        JSON.stringify({ protocol: "mar-lifecycle/1", entries: {} }),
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
