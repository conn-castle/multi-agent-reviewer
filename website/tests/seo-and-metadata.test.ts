import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { buildSync } from "esbuild";

const websiteRoot = fileURLToPath(new URL("../", import.meta.url));
const readWebsite = (rel: string) =>
  readFileSync(new URL(`../${rel}`, import.meta.url), "utf8");

test("robots.ts disallows crawling during coming soon and opens public routes when live", async () => {
  const original = process.env.MAR_WEBSITE_COMING_SOON;
  const mod = await import("../app/robots.ts");
  assert.equal(mod.dynamic, "force-dynamic");

  try {
    delete process.env.MAR_WEBSITE_COMING_SOON;
    assert.deepEqual(mod.default(), {
      rules: { userAgent: "*", disallow: "/" },
    });

    process.env.MAR_WEBSITE_COMING_SOON = "true";
    assert.deepEqual(mod.default(), {
      rules: { userAgent: "*", disallow: "/" },
    });

    process.env.MAR_WEBSITE_COMING_SOON = "false";
    const live = mod.default();
    assert.deepEqual(live.rules, {
      userAgent: "*",
      allow: "/",
      disallow: [
        "/account",
        "/install",
        "/get-started",
        "/connect",
        "/sign-in",
        "/sign-up",
        "/api/",
      ],
    });
    assert.equal(live.sitemap, "https://multiagentreviewer.com/sitemap.xml");
  } finally {
    if (original === undefined) delete process.env.MAR_WEBSITE_COMING_SOON;
    else process.env.MAR_WEBSITE_COMING_SOON = original;
  }
});

test("sitemap.ts enumerates exactly the 11 public indexable routes", async () => {
  const mod = await import("../app/sitemap.ts");
  const urls = mod.default().map((entry: { url: string }) => entry.url);
  assert.deepEqual(urls, [
    "https://multiagentreviewer.com/",
    "https://multiagentreviewer.com/docs",
    "https://multiagentreviewer.com/docs/aws-setup",
    "https://multiagentreviewer.com/docs/install",
    "https://multiagentreviewer.com/docs/aws-installation-link",
    "https://multiagentreviewer.com/docs/reviews",
    "https://multiagentreviewer.com/docs/manage",
    "https://multiagentreviewer.com/docs/troubleshooting",
    "https://multiagentreviewer.com/contact",
    "https://multiagentreviewer.com/privacy",
    "https://multiagentreviewer.com/terms",
  ]);
});

test("RootLayout is static with SEO metadata and dynamic auth routes enforce force-dynamic", () => {
  const layoutText = readWebsite("app/layout.tsx");
  assert.doesNotMatch(layoutText, /force-dynamic/);
  assert.doesNotMatch(layoutText, /authenticationUiReady/);
  assert.doesNotMatch(layoutText, /ClerkProvider/);
  assert.match(
    layoutText,
    /metadataBase:\s*new URL\("https:\/\/multiagentreviewer\.com"\)/,
  );
  assert.match(layoutText, /\/favicon\.ico/);
  assert.match(layoutText, /\/apple-touch-icon\.png/);
  assert.match(layoutText, /\/og-image\.png/);
  assert.match(layoutText, /summary_large_image/);

  for (const dynamicRoute of [
    "app/account/page.tsx",
    "app/account/download-renewal/page.tsx",
    "app/install/page.tsx",
    "app/connect/page.tsx",
    "app/sign-in/[[...sign-in]]/page.tsx",
    "app/sign-up/[[...sign-up]]/page.tsx",
    "app/get-started/page.tsx",
    "app/api/account/installations/[id]/cleanup/route.ts",
  ]) {
    assert.match(
      readWebsite(dynamicRoute),
      /export const dynamic = "force-dynamic"/,
      `${dynamicRoute} must declare force-dynamic`,
    );
  }

  assert.doesNotMatch(
    readWebsite("app/api/releases/latest/route.ts"),
    /force-dynamic/,
  );
});

test("public assets use WebP, WOFF2, valid favicons/OG image, and deduplicated installation CSS", () => {
  assert.equal(existsSync(`${websiteRoot}public/editorial-art.png`), false);
  assert.equal(existsSync(`${websiteRoot}public/editorial-art.webp`), true);

  const fontFiles = readdirSync(`${websiteRoot}public/fonts`).sort();
  assert.deepEqual(fontFiles, [
    "STIX-COPYRIGHT.txt",
    "STIXTwoText-Regular.woff2",
    "inter-OFL.txt",
    "inter-variable.woff2",
    "sora-OFL.txt",
    "sora-variable.woff2",
  ]);
  for (const woff of fontFiles.filter((name) => name.endsWith(".woff2"))) {
    const buf = readFileSync(`${websiteRoot}public/fonts/${woff}`);
    assert.equal(buf.subarray(0, 4).toString("ascii"), "wOF2");
  }

  const ico = readFileSync(`${websiteRoot}public/favicon.ico`);
  assert.equal(ico.readUInt16LE(2), 1);
  assert.equal(ico.readUInt16LE(4), 3);

  const apple = readFileSync(`${websiteRoot}public/apple-touch-icon.png`);
  assert.equal(apple.subarray(0, 8).toString("hex"), "89504e470d0a1a0a");
  assert.equal(apple.readUInt32BE(16), 180);
  assert.equal(apple.readUInt32BE(20), 180);

  const og = readFileSync(`${websiteRoot}public/og-image.png`);
  assert.equal(og.subarray(0, 8).toString("hex"), "89504e470d0a1a0a");
  assert.equal(og.readUInt32BE(16), 1200);
  assert.equal(og.readUInt32BE(20), 630);

  const bundleCss = (entry: string) =>
    buildSync({
      absWorkingDir: websiteRoot,
      entryPoints: [entry],
      bundle: true,
      external: ["*.woff2", "*.webp"],
      write: false,
    }).outputFiles[0].text;
  const globalsCss = bundleCss("app/globals.css");
  assert.match(globalsCss, /editorial-art\.webp/);
  assert.doesNotMatch(globalsCss, /editorial-art\.png|\.(?:ttf|otf)/);
  assert.doesNotMatch(globalsCss, /\.install-wizard|\.journey-milestones/);

  const accountCss = bundleCss("app/account/account.css");
  assert.match(accountCss, /\.account-workspace \.workspace-footer/);
  assert.match(accountCss, /\.journey-wait-label/);
  assert.match(accountCss, /\.journey-bar span/);
  assert.match(accountCss, /\.installation-spinner/);
  assert.doesNotMatch(accountCss, /\.install-wizard|\.journey-milestones/);

  const installCss = bundleCss("app/install/install.css");
  assert.match(installCss, /\.install-wizard/);
  assert.match(installCss, /\.journey-milestones small/);

  const comingSoon = readWebsite("lib/coming-soon.ts");
  assert.match(comingSoon, /inter-variable\.woff2/);
  assert.match(comingSoon, /sora-variable\.woff2/);
  assert.doesNotMatch(comingSoon, /\.ttf/);
});
