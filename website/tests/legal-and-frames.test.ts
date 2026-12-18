import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { build } from "esbuild";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";

const require = createRequire(import.meta.url);

async function renderModule(entry: string, pathname = "/") {
  const directory = mkdtempSync(join(tmpdir(), "website-legal-frame-"));
  const outfile = join(directory, "bundle.mjs");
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
          name: "frame-fixtures",
          setup(build) {
            build.onResolve({ filter: /^@clerk\/nextjs$/ }, () => ({
              path: "clerk",
              namespace: "fixture",
            }));
            build.onResolve({ filter: /^next\/navigation$/ }, () => ({
              path: "navigation",
              namespace: "fixture",
            }));
            build.onResolve({ filter: /\.css$/ }, () => ({
              path: "css",
              namespace: "fixture",
            }));
            build.onLoad(
              { filter: /.*/, namespace: "fixture" },
              ({ path }) => ({
                contents:
                  path === "clerk"
                    ? "export function SignOutButton({children}){return children}; export function Show(){return null}"
                    : path === "navigation"
                      ? `export function usePathname(){return ${JSON.stringify(pathname)}}`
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

const forbiddenPersonalOrPlaceholderPattern =
  /not published yet|not available yet|being prepared|operator@example|350756|nicholasjconn|333344445555|111122223333|222233334444|555566667777/i;

test("privacy page renders full customer-AWS boundary and vendor data disclosures without placeholders or personal literals", async () => {
  const mod = await renderModule("app/privacy/page.tsx");
  const html = renderToStaticMarkup(mod.default());

  assert.match(html, /<h1>Privacy Policy<\/h1>/);
  assert.match(html, /class="back" href="\/"/);
  assert.doesNotMatch(html, forbiddenPersonalOrPlaceholderPattern);
  assert.doesNotMatch(html, /posthog/i);

  for (const required of [
    /Conn Castle Studios/,
    /Source code, repository names/i,
    /Clerk/,
    /Stripe/,
    /Amazon Web Services|AWS/,
    /GitHub/,
    /12-digit AWS account ID/,
    /public dashboard/,
    /setup handoff/i,
    /SHA-256/,
    /request IP/i,
    /Amazon SES/,
    /cookies, pixels, local storage/i,
    /Do Not Track/i,
    /Analytics, marketing, and advertising providers/,
    /We do not sell your personal information\./,
    /href="\/contact"/,
    /href="\/terms"/,
  ]) {
    assert.match(html, required);
  }
});

test("terms page renders LICENSE-aligned terms, third-party AI provider responsibility, billing/no-refund rules, and liability caps", async () => {
  const mod = await renderModule("app/terms/page.tsx");
  const html = renderToStaticMarkup(mod.default());

  assert.match(html, /<h1>Terms of Service<\/h1>/);
  assert.match(html, /class="back" href="\/"/);
  assert.doesNotMatch(html, forbiddenPersonalOrPlaceholderPattern);
  assert.doesNotMatch(html, /\b(Delaware|Texas|California|New York|Wyoming)\b/);

  for (const required of [
    /Conn Castle Studios/,
    /Non-Commercial Use/,
    /Commercial Use/,
    /Dependabot/,
    /\$5 USD per licensed GitHub account per month/,
    /14-day commercial trial/i,
    /14-day payment recovery/,
    /no proration credit or refund/i,
    /non-refundable/i,
    /third-party AI provider/i,
    /AS IS/,
    /LIMITATION OF LIABILITY/i,
    /FIFTY U\.S\. DOLLARS \(\$50 USD\)/i,
    /href="\/privacy"/,
    /href="\/contact"/,
  ]) {
    assert.match(html, required);
  }
});

test("homepage includes data ownership and privacy disclosures and accurate normalization/consolidation FAQ", async () => {
  const mod = await renderModule("app/page.tsx");
  const html = renderToStaticMarkup(mod.default());

  assert.match(html, /id="ownership"/);
  assert.match(html, /id="data-ownership"/);
  assert.match(html, /Data ownership and privacy/);
  assert.match(html, /dashboard URLs/);
  assert.match(html, /AWS account IDs and regions/);
  assert.match(html, /installed GitHub account IDs/);
  assert.match(html, /request IP and timing metadata/);
  assert.match(html, /href="\/privacy"/);
  assert.match(html, /href="\/terms"/);

  assert.doesNotMatch(html, /Codex is also needed to consolidate findings/);
  assert.match(
    html,
    /Codex is the default for normalizing and consolidating findings, or you can choose any other connected provider/,
  );
});

test("AccountFrame renders workspace footer with Privacy and Terms links for both /account and /install", async () => {
  const mod = await renderModule("components/AccountFrame.tsx");
  const mainRef = { current: null };

  for (const accountPage of [true, false]) {
    const html = renderToStaticMarkup(
      createElement(
        mod.default,
        {
          name: "Test User",
          email: "user@example.com",
          view: accountPage ? "home" : "installations",
          commercialRelevant: true,
          accountPage,
          mainRef,
        },
        "Workspace body",
      ),
    );
    assert.match(html, /<footer class="workspace-footer">/);
    assert.match(html, /aria-label="Legal"/);
    assert.match(html, /href="\/privacy"[^>]*>Privacy Policy<\/a>/);
    assert.match(html, /href="\/terms"[^>]*>Terms of Service<\/a>/);
    assert.match(html, /Conn Castle Studios/);
  }
});

test("SiteFrame wraps public and standalone sub-routes in Footer while leaving /account and /install to AccountFrame", async () => {
  for (const pathname of ["/", "/docs", "/account/download-renewal"]) {
    const mod = await renderModule("components/SiteFrame.tsx", pathname);
    const html = renderToStaticMarkup(
      createElement(mod.default, null, "Route content"),
    );
    assert.match(html, /<footer class="site-footer">/);
    assert.match(html, /href="\/privacy"/);
    assert.match(html, /href="\/terms"/);
  }

  for (const pathname of ["/account", "/install"]) {
    const mod = await renderModule("components/SiteFrame.tsx", pathname);
    const html = renderToStaticMarkup(
      createElement(mod.default, null, "AccountFrame child"),
    );
    assert.doesNotMatch(html, /site-footer/);
    assert.match(html, /AccountFrame child/);
  }
});
