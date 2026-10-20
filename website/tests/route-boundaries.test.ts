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
async function boundary(entry: string, owner?: string | null) {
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
          build.onResolve({ filter: /^@clerk\/nextjs(?:\/server)?$/ }, () => ({
            path: "clerk",
            namespace: "fixture",
          }));
          build.onResolve({ filter: /^next\/navigation$/ }, () => ({
            path: "navigation",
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
              path === "clerk" && owner !== undefined
                ? `export async function auth(){return {userId:${JSON.stringify(owner)}}}`
                : path === "storage" && owner !== undefined
                  ? `export function accountStore(){return {limitLookup:async()=>{}}}`
                  : path === "clerk"
                    ? 'export function ClerkProvider(){throw new Error("Unready Clerk provider rendered")}; export function Show(){throw new Error("Unready Clerk UI rendered")}; export function SignOutButton(){throw new Error("Unready account rendered")}; export async function auth(){throw new Error("Unready authentication invoked")}; export async function currentUser(){throw new Error("Unready user lookup")}; export function clerkMiddleware(){throw new Error("Unready Clerk middleware invoked")}'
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
      "/api/license",
      "/api/license/trial-start",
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
