import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { readFileSync, mkdtempSync } from "node:fs";
import { join, resolve } from "node:path";
const root = resolve(import.meta.dirname, ".."),
  { build } = createRequire(
    new URL("../website/package.json", import.meta.url),
  )("esbuild");
let server, origin;
test.beforeAll(async () => {
  const directory = mkdtempSync(
      join(root, ".agent-layer/tmp/installation-intro-browser-"),
    ),
    outfile = join(directory, "app.js");
  await build({
    stdin: {
      contents: `import React from 'react';import{createRoot}from'react-dom/client';import InstallationIntro from './components/InstallationIntro';const params=new URLSearchParams(location.search);const purpose=params.get("purpose");createRoot(document.getElementById('app')).render(<div className="shell"><main><InstallationIntro installationId={params.get("installation") ?? undefined} initialPurpose={purpose === "commercial" || purpose === "noncommercial" ? purpose : ""}/></main></div>);`,
      resolveDir: join(root, "website"),
      loader: "tsx",
    },
    outfile,
    bundle: true,
    platform: "browser",
    jsx: "automatic",
  });
  server = createServer((req, res) => {
    const path = new URL(req.url, "http://localhost").pathname;
    if (path === "/app.js") {
      res.setHeader("Content-Type", "text/javascript");
      res.end(readFileSync(outfile));
    } else if (path === "/styles.css") {
      res.setHeader("Content-Type", "text/css");
      res.end(readFileSync(join(root, "website/app/globals.css")));
    } else if (path.startsWith("/fonts/") && /^\/fonts\/[\w.-]+$/.test(path)) {
      res.end(readFileSync(join(root, "website/public", path)));
    } else {
      res.setHeader("Content-Type", "text/html");
      res.end(
        '<!doctype html><html lang="en"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/styles.css"><div id="app"></div><script src="/app.js"></script></html>',
      );
    }
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  await new Promise((done) => server.close(done));
});
async function account(page) {
  await page.route("**/api/account", (r) =>
    r.fulfill({
      json: { account: { id: "account", revision: 0, use: "commercial" } },
    }),
  );
  await page.route("**/api/account/install/administrator", (r) =>
    r.fulfill({ json: { id: 123, login: "fixture" } }),
  );
}
async function administrator(page) {
  await page.getByRole("textbox", { name: "GitHub username" }).fill("fixture");
  await page
    .getByRole("button", { name: "Look up account", exact: true })
    .click();
  await page
    .getByRole("checkbox", {
      name: /This is the GitHub account (that will administer my installation|originally approved for this AWS setup)/,
    })
    .check();
}
async function signIn(page) {
  let signedIn = false;
  await page.route("**/api/account", (route) =>
    route.fulfill(
      signedIn
        ? { json: { account: { id: "account", revision: 0 } } }
        : { status: 401, json: { error: "sign_in_required" } },
    ),
  );
  // Simulate Clerk's successful sign-in return without contacting Clerk.
  await page.route("**/sign-in?**", (route) => {
    signedIn = true;
    const target = new URL(route.request().url()).searchParams.get(
      "redirect_url",
    );
    expect(new URL(target, origin).origin).toBe(origin);
    return route.fulfill({ status: 303, headers: { location: target } });
  });
}
test("signed-out retry returns to the saved installation and reuses its identity", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await account(page);
  await signIn(page);
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({
      json: {
        installations: [
          { id, status: "unlinked", use: "noncommercial", revision: 0 },
        ],
      },
    }),
  );
  await page.goto(
    origin +
      "/install?installation=" +
      id +
      "&redirect_url=https%3A%2F%2Fattacker.example",
  );
  await page.getByRole("link", { name: "Sign in and continue" }).click();
  await expect(page).toHaveURL(origin + "/install?installation=" + id);
  await expect(
    page.getByText("Retrying your saved non-commercial installation.", {
      exact: false,
    }),
  ).toBeVisible();
  await expect(page.getByRole("radio")).toHaveCount(0);
  await page
    .getByText("Renew an expired setup link in AWS", { exact: true })
    .click();
  await expect(
    page.getByText("setup-link-renewal", { exact: false }),
  ).toBeVisible();
  await administrator(page);
  await page.route("**/api/account/install", (route) =>
    route.fulfill({
      status: 503,
      json: { message: "Saved installation retry received." },
    }),
  );
  const submitted = page.waitForRequest(
    (request) =>
      request.method() === "POST" &&
      new URL(request.url()).pathname === "/api/account/install",
  );
  await page
    .getByRole("button", { name: "Continue to AWS", exact: true })
    .click();
  expect((await submitted).postDataJSON()).toEqual({
    use: "noncommercial",
    confirmed: true,
    installation_id: id,
  });
  await expect(page.getByRole("alert")).toHaveText(
    "Saved installation retry received.",
  );
});
for (const purpose of ["commercial", "noncommercial"])
  test(`signed-out new installation retains its initial ${purpose} choice`, async ({
    page,
  }) => {
    await signIn(page);
    await page.goto(origin + "/install?purpose=" + purpose);
    await page.getByRole("link", { name: "Sign in and continue" }).click();
    await expect(
      page.getByRole("radio", {
        name:
          purpose === "commercial" ? /^Commercial use/ : /Non-commercial use/,
      }),
    ).toBeChecked();
  });
for (const width of [1280, 390])
  test(`installation asks once and sends the explicit installation declaration (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    await account(page);
    await page.goto(origin + "/install");
    await expect(
      page.getByRole("group", { name: "How will you use this installation?" }),
    ).toBeVisible();
    // A former account-wide declaration and browser preference must not classify a new installation.
    await expect(
      page.getByRole("radio", { name: /^Commercial use/ }),
    ).not.toBeChecked();
    await page.getByRole("radio", { name: /Non-commercial use/ }).check();
    await administrator(page);
    await expect(
      page.getByRole("button", { name: "Continue to AWS", exact: true }),
    ).toBeDisabled();
    await page
      .getByRole("checkbox", {
        name: "I confirm this installation will be used only for non-commercial purposes.",
      })
      .check();
    let sent;
    await page.route("**/api/account/install", async (r) => {
      sent = r.request().postDataJSON();
      await r.fulfill({
        status: 503,
        json: {
          error: "installer_not_ready",
          message:
            "Browser installation is not available yet. No AWS resources have been created.",
        },
      });
    });
    await page
      .getByRole("button", { name: "Continue to AWS", exact: true })
      .click();
    await expect(page.getByRole("alert")).toHaveText(
      "Browser installation is not available yet. No AWS resources have been created.",
    );
    expect(sent).toEqual({ use: "noncommercial", confirmed: true });
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await page.evaluate(() => document.fonts.ready);
    await page.screenshot({
      path: join(
        root,
        `.agent-layer/tmp/install-page-review-20261016/installation-${width}.png`,
      ),
      fullPage: true,
    });
  });
for (const installerInterface of [1, 2])
  test(`AWS handoff retains installation identity and template interface ${installerInterface}`, async ({
    page,
  }) => {
    await account(page);
    await page.goto(origin + "/install");
    await page.getByRole("radio", { name: /^Commercial use/ }).check();
    await administrator(page);
    await page
      .getByLabel("AWS region", { exact: true })
      .selectOption("us-east-2");
    const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
    let sent;
    await page.route("**/api/account/install", async (r) => {
      sent = r.request().postDataJSON();
      await r.fulfill({
        json: {
          installation_id: id,
          token: "s".repeat(43),
          template_url: "https://fixture.s3.amazonaws.com/starter.json",
          installer_interface: installerInterface,
          release_id: "a".repeat(64),
          worker_sha256: "b".repeat(64),
          bundle_sha256: "c".repeat(64),
        },
      });
    });
    // Fully intercept the synthetic AWS navigation; this test creates no real stack.
    await page.route("https://us-east-2.console.aws.amazon.com/**", (r) =>
      r.fulfill({
        contentType: "text/html",
        body: "<h1>AWS handoff captured</h1>",
      }),
    );
    await page
      .getByRole("button", { name: "Continue to AWS", exact: true })
      .click();
    await expect(
      page.getByRole("heading", { name: "AWS handoff captured" }),
    ).toBeVisible();
    const target = new URL(page.url()),
      parameters = new URLSearchParams(target.hash.split("?")[1]);
    expect(sent).toEqual({ use: "commercial", confirmed: true });
    expect(parameters.get("param_InstallationID")).toBe(id);
    expect(parameters.get("param_AdminID")).toBe("123");
    expect(parameters.get("param_AdminLogin")).toBe(
      installerInterface === 1 ? "fixture" : null,
    );
    expect(parameters.get("stackName")).toBe(
      installerInterface === 1 ? "MarBrowserSetup" : "MultiAgentReviewerSetup",
    );
    expect(target.searchParams.get("region")).toBe("us-east-2");
  });

for (const width of [1280, 390])
  test(`SSO carries the full installation into the selected AWS account and leaves role selection to AWS (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    await account(page);
    await page.goto(origin + "/install");
    await page.getByRole("radio", { name: /^Commercial use/ }).check();
    await administrator(page);
    await page
      .getByLabel("AWS sign-in method", { exact: true })
      .selectOption("sso");
    await page
      .getByLabel("AWS SSO portal URL", { exact: true })
      .fill("https://EXAMPLE.awsapps.com/start#/?tab=accounts");
    await page
      .getByLabel("AWS account ID", { exact: true })
      .fill("012345678901");
    await page
      .getByLabel("AWS region", { exact: true })
      .selectOption("eu-west-1");
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await page.screenshot({
      path: join(
        root,
        `.agent-layer/tmp/aws-sso-installation-20261017/sso-${width}.png`,
      ),
      fullPage: true,
    });
    const release = {
      installation_id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
      token: "s".repeat(43),
      template_url: "https://fixture.s3.amazonaws.com/starter.json",
      installer_interface: 2,
      release_id: "a".repeat(64),
      worker_sha256: "b".repeat(64),
      bundle_sha256: "c".repeat(64),
    };
    let sent;
    await page.route("**/api/account/install", (route) => {
      sent = route.request().postDataJSON();
      return route.fulfill({ json: release });
    });
    await page.route("https://example.awsapps.com/**", (route) =>
      route.fulfill({
        contentType: "text/html",
        body: "<h1>SSO handoff captured</h1>",
      }),
    );
    await page
      .getByRole("button", { name: "Continue to AWS", exact: true })
      .click();
    await expect(
      page.getByRole("heading", { name: "SSO handoff captured" }),
    ).toBeVisible();
    const sso = new URL(page.url());
    expect(sso.origin + sso.pathname).toBe(
      "https://example.awsapps.com/start/",
    );
    const shortcut = new URLSearchParams(sso.hash.slice("#/console?".length));
    expect([...shortcut.keys()]).toEqual(["account_id", "destination"]);
    expect(shortcut.get("account_id")).toBe("012345678901");
    const destination = new URL(shortcut.get("destination"));
    expect(destination.origin + destination.pathname).toBe(
      "https://eu-west-1.console.aws.amazon.com/cloudformation/home",
    );
    expect(destination.searchParams.get("region")).toBe("eu-west-1");
    expect(destination.hash.startsWith("#/stacks/create/review?")).toBe(true);
    const parameters = new URLSearchParams(
      destination.hash.slice("#/stacks/create/review?".length),
    );
    expect(Object.fromEntries(parameters)).toEqual({
      templateURL: release.template_url,
      stackName: "MultiAgentReviewerSetup",
      param_DownloadToken: release.token,
      param_InstallationID: release.installation_id,
      param_ReleaseID: release.release_id,
      param_WorkerSHA256: release.worker_sha256,
      param_BundleSHA256: release.bundle_sha256,
      param_AdminID: "123",
      param_SetupToken: expect.stringMatching(/^[A-Za-z\d_-]{43}$/),
    });
    // Portal and AWS account selections must never enter the vendor request.
    expect(sent).toEqual({ use: "commercial", confirmed: true });
  });

test("invalid SSO inputs cannot reserve an installation, and switching to AWS console still works", async ({
  page,
}) => {
  await account(page);
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  await page
    .getByLabel("AWS sign-in method", { exact: true })
    .selectOption("sso");
  let requests = 0;
  await page.route("**/api/account/install", (route) => {
    requests++;
    return route.fulfill({
      status: 503,
      json: { message: "AWS console installation requested." },
    });
  });
  for (const [portal, accountId, error] of [
    ["", "", /portal URL/],
    [
      "https://example.awsapps.com.attacker.example/start",
      "012345678901",
      /portal URL/,
    ],
    ["https://example.awsapps.com/start", "1234", /12-digit AWS account ID/],
  ]) {
    await page.getByLabel("AWS SSO portal URL", { exact: true }).fill(portal);
    await page.getByLabel("AWS account ID", { exact: true }).fill(accountId);
    await page
      .getByRole("button", { name: "Continue to AWS", exact: true })
      .click();
    await expect(page.getByRole("alert")).toHaveText(error);
    expect(requests).toBe(0);
  }
  await page
    .getByLabel("AWS sign-in method", { exact: true })
    .selectOption("console");
  await expect(
    page.getByLabel("AWS SSO portal URL", { exact: true }),
  ).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await page
    .getByRole("button", { name: "Continue to AWS", exact: true })
    .click();
  await expect(page.getByRole("alert")).toHaveText(
    "AWS console installation requested.",
  );
  expect(requests).toBe(1);
});

test("retry reads its saved installation declaration without asking again", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await account(page);
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          { id, status: "unlinked", use: "noncommercial", revision: 0 },
        ],
      },
    }),
  );
  await page.goto(origin + "/install?installation=" + id);
  await expect(
    page.getByText("Retrying your saved non-commercial installation.", {
      exact: false,
    }),
  ).toBeVisible();
  await expect(page.getByRole("radio")).toHaveCount(0);
  await expect(
    page.getByRole("heading", {
      name: "Confirm your original installation administrator",
    }),
  ).toBeVisible();
  await expect(
    page.getByText(
      "AWS rejects a different account to protect existing setup.",
      { exact: false },
    ),
  ).toBeVisible();
  await administrator(page);
  await expect(
    page.getByText("GitHub account ID:", { exact: false }),
  ).toContainText("123");
  await expect(
    page.getByRole("checkbox", {
      name: "This is the GitHub account originally approved for this AWS setup.",
    }),
  ).toBeChecked();
  let sent;
  await page.route("**/api/account/install", async (r) => {
    sent = r.request().postDataJSON();
    await r.fulfill({
      status: 503,
      json: { message: "Retry this saved installation later." },
    });
  });
  await page
    .getByRole("button", { name: "Continue to AWS", exact: true })
    .click();
  await expect(page.getByRole("alert")).toHaveText(
    "Retry this saved installation later.",
  );
  expect(sent).toEqual({
    use: "noncommercial",
    confirmed: true,
    installation_id: id,
  });
});

test("lookup feedback belongs below the administrator control and clears when the username changes", async ({
  page,
}) => {
  await account(page);
  await page.route("**/api/account/install/administrator", (r) =>
    r.fulfill({
      status: 422,
      json: {
        message:
          "Choose a GitHub user or bot account, rather than an organization.",
      },
    }),
  );
  await page.goto(origin + "/install");
  const administrator = page.getByRole("region", {
    name: "Choose your installation administrator",
    exact: true,
  });
  const input = page.getByRole("textbox", { name: "GitHub username" });
  await input.fill("example-org");
  await page
    .getByRole("button", { name: "Look up account", exact: true })
    .click();
  await expect(administrator.getByRole("alert")).toHaveText(
    "Choose a GitHub user or bot account, rather than an organization.",
  );
  await expect(input).toHaveAttribute("aria-invalid", "true");
  const alertBox = await administrator.getByRole("alert").boundingBox(),
    rowBox = await administrator
      .getByRole("button", { name: "Look up account", exact: true })
      .boundingBox();
  expect(alertBox.y).toBeGreaterThanOrEqual(rowBox.y + rowBox.height);
  await input.fill("different-user");
  await expect(administrator.getByRole("alert")).toHaveCount(0);
  await expect(input).not.toHaveAttribute("aria-invalid", "true");
});

test("lookup progress does not turn the AWS action into preparing installation", async ({
  page,
}) => {
  await account(page);
  let completeLookup;
  const responseReady = new Promise((resolve) => {
    completeLookup = resolve;
  });
  await page.route("**/api/account/install/administrator", async (r) => {
    await responseReady;
    await r.fulfill({ json: { id: 123, login: "fixture" } });
  });
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await page.getByRole("textbox", { name: "GitHub username" }).fill("fixture");
  await page
    .getByRole("button", { name: "Look up account", exact: true })
    .click();
  const aws = page
    .getByRole("region", { name: "Review your AWS destination", exact: true })
    .getByRole("button");
  try {
    await expect(aws).toHaveText("Continue to AWS");
    await expect(aws).toBeDisabled();
    await expect(
      page.getByRole("button", { name: "Looking up…", exact: true }),
    ).toBeDisabled();
  } finally {
    completeLookup();
  }
  await page
    .getByRole("checkbox", {
      name: "This is the GitHub account that will administer my installation.",
    })
    .check();
  await expect(aws).toBeEnabled();
});

test("AWS preparation and failures stay with the AWS action while lookup stays idle", async ({
  page,
}) => {
  await account(page);
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  let completeInstall;
  const responseReady = new Promise((resolve) => {
    completeInstall = resolve;
  });
  await page.route("**/api/account/install", async (r) => {
    await responseReady;
    await r.fulfill({
      status: 503,
      json: {
        message:
          "Installation preparation is temporarily unavailable. Try again shortly.",
      },
    });
  });
  const aws = page.getByRole("region", {
    name: "Review your AWS destination",
    exact: true,
  });
  await aws
    .getByRole("button", { name: "Continue to AWS", exact: true })
    .click();
  try {
    await expect(
      aws.getByRole("button", { name: "Preparing installation…", exact: true }),
    ).toBeDisabled();
    await expect(
      page.getByRole("button", { name: "Look up account", exact: true }),
    ).toBeDisabled();
  } finally {
    completeInstall();
  }
  await expect(aws.getByRole("alert")).toHaveText(
    "Installation preparation is temporarily unavailable. Try again shortly.",
  );
  await expect(
    aws.getByRole("button", { name: "Continue to AWS", exact: true }),
  ).toBeEnabled();
  await expect(
    page
      .getByRole("region", {
        name: "Choose your installation administrator",
        exact: true,
      })
      .getByRole("alert"),
  ).toHaveCount(0);
});
