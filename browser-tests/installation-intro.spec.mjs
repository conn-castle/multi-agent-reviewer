import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { readFileSync, mkdtempSync } from "node:fs";
import { spawnSync } from "node:child_process";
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
      contents: `import React from 'react';import{createRoot}from'react-dom/client';import InstallationIntro from './components/InstallationIntro';const params=new URLSearchParams(location.search);const purpose=params.get("purpose");createRoot(document.getElementById('app')).render(<div className="shell"><main><InstallationIntro continueSetup={params.get("step") === "continue"} installationId={params.get("installation") ?? undefined} initialPurpose={purpose === "commercial" || purpose === "noncommercial" ? purpose : ""}/></main></div>);`,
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
  await page.getByLabel("AWS account ID", { exact: true }).fill("012345678901");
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
// The explicit wizard path: nothing reserves an installation before Open AWS.
async function openAWS(page) {
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await page.getByRole("button", { name: "Open AWS ↗", exact: true }).click();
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
  await openAWS(page);
  expect((await submitted).postDataJSON()).toEqual({
    use: "noncommercial",
    confirmed: true,
    installation_id: id,
    admin_id: 123,
    region: "us-east-1",
    aws_account_id: "012345678901",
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
      page.getByRole("button", { name: "Continue", exact: true }),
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
    await openAWS(page);
    await expect(page.getByRole("alert")).toHaveText(
      "Browser installation is not available yet. No AWS resources have been created.",
    );
    expect(sent).toEqual({
      use: "noncommercial",
      confirmed: true,
      admin_id: 123,
      region: "us-east-1",
      aws_account_id: "012345678901",
    });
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
for (const installerInterface of [1, 2, 3, 4])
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
    await page
      .context()
      .route("https://us-east-2.console.aws.amazon.com/**", (r) =>
        r.fulfill({
          contentType: "text/html",
          body: "<h1>AWS handoff captured</h1>",
        }),
      );
    await expect(
      page
        .getByRole("navigation", { name: "Setup steps" })
        .locator('[aria-current="step"]'),
    ).toHaveText("1 · Prepare AWS");
    await page.getByRole("button", { name: "Continue", exact: true }).click();
    // The AWS guide belongs to the same overall Prepare AWS step, and
    // editing keeps every entered detail.
    const steps = page.getByRole("list", { name: "Installation progress" });
    await expect(steps.locator('[aria-current="step"]')).toContainText(
      "Prepare AWS",
    );
    await page
      .getByRole("button", { name: "Edit details", exact: true })
      .click();
    await expect(
      page.getByLabel("AWS account ID", { exact: true }),
    ).toHaveValue("012345678901");
    await expect(page.getByLabel("AWS region", { exact: true })).toHaveValue(
      "us-east-2",
    );
    await page.getByRole("button", { name: "Continue", exact: true }).click();
    await expect(
      page.getByRole("heading", { name: "Approve MAR in your AWS account." }),
    ).toBeVisible();
    await expect(
      page.getByRole("region", { name: "Installation status" }),
    ).toContainText("Open AWS and approve stack creation.");
    // Before AWS opens, nothing is complete and nothing continues onward.
    await expect(steps.getByRole("listitem")).toHaveCount(3);
    await expect(steps.getByText("Complete", { exact: true })).toHaveCount(0);
    await expect(page.getByRole("button", { name: /^Continue/ })).toHaveCount(
      0,
    );
    expect(sent, "no reservation or grant before Open AWS").toBeUndefined();
    expect(page.context().pages()).toHaveLength(1);
    const popupPromise = page.waitForEvent("popup");
    await page.getByRole("button", { name: "Open AWS ↗", exact: true }).click();
    const aws = await popupPromise;
    await expect(
      aws.getByRole("heading", { name: "AWS handoff captured" }),
    ).toBeVisible();
    // The launched installation offers the same AWS approval again until AWS
    // reports progress.
    await expect(
      installerInterface === 4
        ? page.getByRole("button", { name: "Open AWS ↗", exact: true })
        : page.getByRole("heading", { name: "Your next steps are in AWS." }),
    ).toBeVisible();
    await expect(page).toHaveURL(new RegExp("step=continue"));
    const target = new URL(aws.url()),
      parameters = new URLSearchParams(target.hash.split("?")[1]);
    expect(sent).toEqual({
      use: "commercial",
      confirmed: true,
      admin_id: 123,
      region: "us-east-2",
      aws_account_id: "012345678901",
    });
    expect(parameters.get("param_InstallationID")).toBe(id);
    expect(parameters.get("param_AdminID")).toBe("123");
    expect(parameters.get("param_ExpectedAWSAccount")).toBe(
      installerInterface === 4 ? "012345678901" : null,
    );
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
      installer_interface: 4,
      release_id: "a".repeat(64),
      worker_sha256: "b".repeat(64),
      bundle_sha256: "c".repeat(64),
    };
    let sent,
      launches = 0;
    await page.route("**/api/account/install", (route) => {
      launches++;
      sent = route.request().postDataJSON();
      return route.fulfill({ json: release });
    });
    await page.route("**/api/account/installations", (route) =>
      route.fulfill({
        json: {
          installations: [
            {
              id: release.installation_id,
              status: "unlinked",
              use: "commercial",
              installer_interface: 4,
              revision: 0,
            },
          ],
        },
      }),
    );
    await page.context().route("https://example.awsapps.com/**", (route) =>
      route.fulfill({
        contentType: "text/html",
        body: "<h1>SSO handoff captured</h1>",
      }),
    );
    await page.getByRole("button", { name: "Continue", exact: true }).click();
    await expect(
      page.getByRole("list").filter({ hasText: "access portal" }),
    ).toContainText("example.awsapps.com");
    await expect(
      page.getByText("Choose account 012345678901 and a role", {
        exact: false,
      }),
    ).toBeVisible();
    const popupPromise = page.waitForEvent("popup");
    await page.getByRole("button", { name: "Open AWS ↗", exact: true }).click();
    const aws = await popupPromise;
    await expect(
      aws.getByRole("heading", { name: "SSO handoff captured" }),
    ).toBeVisible();
    await expect(
      page.getByRole("button", { name: "Open AWS ↗", exact: true }),
    ).toBeVisible();
    await expect(page).toHaveURL(new RegExp("step=continue"));
    const sso = new URL(aws.url());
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
      param_ExpectedAWSAccount: "012345678901",
    });
    // Only selected display metadata is saved; the portal remains browser-only.
    expect(sent).toEqual({
      use: "commercial",
      confirmed: true,
      admin_id: 123,
      region: "eu-west-1",
      aws_account_id: "012345678901",
    });
    const originalURL = aws.url();
    await aws.close();
    await page.reload();
    // The validated saved approval still names the portal after reload.
    await expect(
      page.getByRole("list").filter({ hasText: "access portal" }),
    ).toContainText("example.awsapps.com");
    const reopening = page.waitForEvent("popup");
    await page.getByRole("button", { name: "Open AWS ↗" }).click();
    const reopened = await reopening;
    await expect(
      reopened.getByRole("heading", { name: "SSO handoff captured" }),
    ).toBeVisible();
    expect(reopened.url()).toBe(originalURL);
    expect(launches).toBe(1);
    await reopened.close();
    for (const change of ["userinfo", "account"]) {
      await page.evaluate(
        ({ id, originalURL, change }) => {
          const key = "mar-install-launch:" + id;
          const saved = JSON.parse(sessionStorage.getItem(key));
          const url = new URL(originalURL);
          if (change === "userinfo") url.username = "unexpected";
          else {
            const shortcut = new URLSearchParams(
              url.hash.slice("#/console?".length),
            );
            const destination = new URL(shortcut.get("destination"));
            const params = new URLSearchParams(destination.hash.split("?")[1]);
            params.set("param_ExpectedAWSAccount", "999999999999");
            destination.hash = "/stacks/create/review?" + params;
            shortcut.set("destination", destination.href);
            url.hash = "/console?" + shortcut;
          }
          saved.approval = url.href;
          sessionStorage.setItem(key, JSON.stringify(saved));
        },
        { id: release.installation_id, originalURL, change },
      );
      await page.reload();
      await expect(
        page.getByText("Come back to this MAR tab.", { exact: false }),
      ).toBeVisible();
      await expect(
        page.getByRole("button", { name: "Open AWS ↗" }),
      ).toHaveCount(0);
      // A rejected approval is not trusted for the portal either.
      await expect(
        page.getByRole("list").filter({ hasText: "access portal" }),
      ).not.toContainText("awsapps.com");
      expect(launches).toBe(1);
    }
  });

test("invalid SSO inputs cannot reserve an installation, and switching to AWS console still works", async ({
  page,
}) => {
  await account(page);
  let requests = 0;
  await page.route("**/api/account/install", (route) => {
    requests++;
    return route.fulfill({
      status: 503,
      json: { message: "AWS console installation requested." },
    });
  });
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  // Account ID feedback is live: none while pristine, at once for characters
  // an ID cannot contain, after leaving an incomplete ID, and cleared on fix.
  const accountId = page.getByLabel("AWS account ID", { exact: true });
  const accountError = "Enter the 12-digit AWS account ID.";
  // The alert is present and empty until the error, so its new text is
  // announced; the reserved space keeps the form from moving.
  const alert = page.getByRole("alert");
  // Document position of the content below, independent of scrolling.
  const below = () =>
    page
      .getByText("MAR supports one installation per AWS account")
      .evaluate((node) => node.getBoundingClientRect().top + scrollY);
  const layout = await below();
  await expect(accountId).not.toHaveAttribute("aria-invalid", "true");
  await expect(alert).toHaveText("");
  await accountId.pressSequentially("0123-");
  await expect(accountId).toHaveAttribute("aria-invalid", "true");
  await expect(accountId).toHaveAccessibleDescription(accountError);
  await expect(alert).toHaveText(accountError);
  expect(await below()).toBe(layout);
  await accountId.fill("0123");
  await expect(alert).toHaveText("");
  await accountId.blur();
  await expect(accountId).toHaveAccessibleDescription(accountError);
  await accountId.pressSequentially("45678901");
  await expect(accountId).not.toHaveAttribute("aria-invalid", "true");
  await expect(alert).toHaveText("");
  expect(requests).toBe(0);
  await administrator(page);
  await page
    .getByLabel("AWS sign-in method", { exact: true })
    .selectOption("sso");
  for (const [portal, id, error] of [
    ["", "", /portal URL/],
    [
      "https://example.awsapps.com.attacker.example/start",
      "012345678901",
      /portal URL/,
    ],
    ["https://example.awsapps.com/start", "1234", /12-digit AWS account ID/],
  ]) {
    await page.getByLabel("AWS SSO portal URL", { exact: true }).fill(portal);
    await accountId.fill(id);
    await page.getByRole("button", { name: "Continue", exact: true }).click();
    await expect(alert.filter({ hasText: error })).toBeVisible();
    expect(requests).toBe(0);
  }
  // Continue with an incomplete ID returns to the field instead of the guide.
  await expect(accountId).toBeFocused();
  await page
    .getByLabel("AWS sign-in method", { exact: true })
    .selectOption("console");
  await expect(
    page.getByLabel("AWS SSO portal URL", { exact: true }),
  ).toHaveCount(0);
  // The incomplete ID stays flagged after the mode change.
  await expect(accountId).toHaveAccessibleDescription(accountError);
  await page.getByLabel("AWS account ID", { exact: true }).fill("");
  await expect(alert).toHaveText("");
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await expect(alert.filter({ hasText: accountError })).toBeVisible();
  expect(requests).toBe(0);
  await page.getByLabel("AWS account ID", { exact: true }).fill("012345678901");
  await openAWS(page);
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
  await openAWS(page);
  await expect(page.getByRole("alert")).toHaveText(
    "Retry this saved installation later.",
  );
  expect(sent).toEqual({
    use: "noncommercial",
    confirmed: true,
    installation_id: id,
    admin_id: 123,
    region: "us-east-1",
    aws_account_id: "012345678901",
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
    await expect(aws).toHaveText("Continue");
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
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await page.getByRole("button", { name: "Open AWS ↗", exact: true }).click();
  try {
    await expect(
      page.getByRole("button", {
        name: "Preparing installation…",
        exact: true,
      }),
    ).toBeDisabled();
    // The reserved details can't be edited while they are being prepared.
    await expect(
      page.getByRole("button", { name: "Edit details", exact: true }),
    ).toHaveCount(0);
  } finally {
    completeInstall();
  }
  await expect(page.getByRole("alert")).toHaveText(
    "Installation preparation is temporarily unavailable. Try again shortly.",
  );
  await expect(
    page.getByRole("button", { name: "Open AWS ↗", exact: true }),
  ).toBeEnabled();
});

test("saved continuation survives sign-in and reload without issuing another installation grant", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await signIn(page);
  let launches = 0;
  await page.route("**/api/account/install", (route) => {
    launches++;
    return route.fulfill({ status: 500 });
  });
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({
      json: {
        installations: [
          {
            id,
            label: "Personal",
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 3,
            created_at: "2026-10-18T12:00:00.000Z",
            selection: {
              administrator: { id: 77, login: "confirmed-admin" },
              awsAccountId: "012345678901",
              region: "us-east-2",
            },
          },
        ],
      },
    }),
  );
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await page.getByRole("link", { name: "Sign in and continue" }).click();
  await expect(page).toHaveURL(
    origin + `/install?installation=${id}&step=continue`,
  );
  await expect(
    page.getByRole("heading", { name: "Find your existing setup stack" }),
  ).toBeVisible();
  await expect(
    page.getByText("@confirmed-admin", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("link", { name: "Find the setup stack in AWS ↗" }),
  ).toHaveAttribute("href", /us-east-2.*MultiAgentReviewerSetup/);
  await page.reload();
  await expect(
    page.getByRole("heading", { name: "Your next steps are in AWS." }),
  ).toBeVisible();
  expect(launches).toBe(0);
});

test("a blocked popup keeps the reservation and offers the same AWS handoff without another grant", async ({
  page,
}) => {
  await account(page);
  await page.addInitScript(() => {
    window.__originalOpen = window.open;
    window.open = () => null;
  });
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  let launches = 0;
  await page.route("**/api/account/install", (route) => {
    launches++;
    return route.fulfill({
      json: {
        installation_id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
        token: "s".repeat(43),
        template_url: "https://fixture.s3.amazonaws.com/starter.json",
        installer_interface: 4,
        release_id: "a".repeat(64),
        worker_sha256: "b".repeat(64),
        bundle_sha256: "c".repeat(64),
      },
    });
  });
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          {
            id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 4,
          },
        ],
      },
    }),
  );
  await openAWS(page);
  await expect(
    page.getByText("Come back to this MAR tab.", { exact: false }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toContainText(
    "didn’t open the AWS tab",
  );
  await page
    .context()
    .route("https://us-east-1.console.aws.amazon.com/**", (route) =>
      route.fulfill({
        contentType: "text/html",
        body: "<h1>Fallback handoff captured</h1>",
      }),
    );
  await page.evaluate(() => {
    window.open = window.__originalOpen;
  });
  const opened = page.context().waitForEvent("page");
  await page.getByRole("button", { name: "Open AWS ↗" }).click();
  const aws = await opened;
  await expect(
    aws.getByRole("heading", { name: "Fallback handoff captured" }),
  ).toBeVisible();
  expect(
    new URLSearchParams(new URL(aws.url()).hash.split("?")[1]).get(
      "param_InstallationID",
    ),
  ).toBe("c39b4041-1eb8-4811-9654-23ebd3e24a43");
  await expect(page.locator("[href*='param_DownloadToken']")).toHaveCount(0);
  expect(launches).toBe(1);
  // This tab keeps its step and can reopen the exact same approval after
  // reload, before any stack exists, without another grant.
  await page.reload();
  await expect(
    page.getByText("Come back to this MAR tab.", { exact: false }),
  ).toBeVisible();
  await page.evaluate(() => {
    window.open = window.__originalOpen;
  });
  const reopened = page.context().waitForEvent("page");
  await page.getByRole("button", { name: "Open AWS ↗" }).click();
  const again = await reopened;
  await expect(
    again.getByRole("heading", { name: "Fallback handoff captured" }),
  ).toBeVisible();
  expect(again.url()).toBe(aws.url());
  expect(launches).toBe(1);
  // After AWS opens, the reserved details can't be edited here, and nothing
  // continues before a verified private setup page.
  await expect(
    page.getByRole("button", { name: "Edit details", exact: true }),
  ).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Open AWS ↗" })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Continue/ })).toHaveCount(0);
  expect(launches).toBe(1);
  // A changed session record is never trusted as an AWS approval.
  await page.evaluate(() => {
    const key = Object.keys(sessionStorage).find((name) =>
      name.startsWith("mar-install-launch:"),
    );
    const launch = JSON.parse(sessionStorage.getItem(key));
    launch.approval = launch.approval.replace(
      "us-east-1.console.aws.amazon.com",
      "attacker.example",
    );
    sessionStorage.setItem(key, JSON.stringify(launch));
  });
  await page.reload();
  await expect(
    page.getByText("Come back to this MAR tab.", { exact: false }),
  ).toBeVisible();
  await expect(page.getByRole("button", { name: "Open AWS ↗" })).toHaveCount(0);
});

test("recovery from a new handoff reloads its saved installation instead of starting another", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await account(page);
  await page.addInitScript(() => {
    window.open = () => null;
  });
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          {
            id,
            label: "Saved",
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 3,
          },
        ],
      },
    }),
  );
  const requests = [];
  await page.route("**/api/account/install", (r) => {
    requests.push(r.request().postDataJSON());
    return r.fulfill({
      json: {
        installation_id: id,
        token: "s".repeat(43),
        template_url: "https://fixture.s3.amazonaws.com/starter.json",
        installer_interface: 3,
        release_id: "a".repeat(64),
        worker_sha256: "b".repeat(64),
        bundle_sha256: "c".repeat(64),
      },
    });
  });
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  await openAWS(page);
  await page
    .getByText("Installation failed or access expired?", { exact: true })
    .click();
  await page
    .getByRole("link", { name: "Review retry and recovery options" })
    .click();
  await expect(page).toHaveURL(origin + `/install?installation=${id}`);
  await expect(
    page.getByRole("heading", {
      name: "Confirm your original installation administrator",
    }),
  ).toBeVisible();
  await expect(page.getByRole("radio")).toHaveCount(0);
  await administrator(page);
  await openAWS(page);
  await expect(
    page.getByRole("heading", { name: "Your next steps are in AWS." }),
  ).toBeVisible();
  expect(requests).toHaveLength(2);
  expect(requests[0].installation_id).toBeUndefined();
  expect(requests[1].installation_id).toBe(id);
});

for (const [stage, title] of [
  ["setup_started", "AWS setup has started"],
  ["github_setup", "Ready to connect GitHub"],
  ["needs_attention", "Installation needs attention"],
  ["aws_complete", "AWS installation complete"],
])
  test(`saved setup shows reported ${stage} and never creates another installation`, async ({
    page,
  }) => {
    const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
    await account(page);
    let launches = 0;
    await page.route("**/api/account/install", (r) => {
      launches++;
      return r.fulfill({ status: 500, json: { message: "Unexpected launch" } });
    });
    await page.route("**/api/account/installations", (r) =>
      r.fulfill({
        json: {
          installations: [
            {
              id,
              // A linked installation is managed from its existing AWS dashboard.
              status: stage === "aws_complete" ? "connected" : "unlinked",
              use: "commercial",
              revision: 0,
              installer_interface: 4,
            },
          ],
        },
      }),
    );
    await page.route(`**/api/account/installations/${id}/progress`, (r) =>
      r.fulfill({
        json: {
          supported: true,
          progress: {
            stage,
            sequence: 7,
            observed_at: new Date().toISOString(),
            received_at: new Date().toISOString(),
          },
          server_time: new Date().toISOString(),
        },
      }),
    );
    await page.goto(origin + `/install?installation=${id}&step=continue`);
    await expect(
      page.getByRole("heading", {
        level: 1,
        name:
          stage === "aws_complete"
            ? "Manage this installation in AWS."
            : "Your next steps are in AWS.",
      }),
    ).toBeVisible();
    const status = page.getByRole("region", { name: "Installation status" });
    await expect(
      status.getByRole("heading", { name: title, exact: true }),
    ).toBeVisible();
    const continueSetup = page.getByRole("heading", {
      name: "After CREATE_COMPLETE: open ContinueSetup",
    });
    if (stage === "aws_complete") {
      await expect(status).toContainText("connect review providers");
      // A linked installation is managed from its dashboard, not setup steps.
      await expect(
        page.getByRole("link", {
          name: "Find the MultiAgentReviewer stack in AWS ↗",
        }),
      ).toHaveAttribute(
        "href",
        "https://us-east-1.console.aws.amazon.com/cloudformation/home?region=us-east-1#/stacks?filteringText=MultiAgentReviewer&filteringStatus=active&viewNested=true",
      );
      await expect(continueSetup).toHaveCount(0);
      await expect(
        page.getByText("Installation failed or access expired?"),
      ).toHaveCount(0);
    }
    if (stage === "github_setup")
      // Without this tab's handoff, the page's own steps name ContinueSetup.
      await expect(continueSetup).toBeVisible();
    expect(launches).toBe(0);
  });
test("duplicate destination offers the saved installation and repair without an AWS handoff", async ({
  page,
}) => {
  await account(page);
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await page.route("**/api/account/install", (r) =>
    r.fulfill({
      status: 409,
      json: {
        error: "installation_exists",
        installation_id: id,
        message: "A saved installation already uses this AWS account.",
      },
    }),
  );
  await openAWS(page);
  await expect(
    page.getByRole("link", { name: "Continue existing installation" }),
  ).toHaveAttribute("href", `/install?installation=${id}&step=continue`);
  await expect(
    page.getByRole("link", { name: "Review repair and recovery options" }),
  ).toHaveAttribute("href", `/install?installation=${id}`);
  await expect(
    page.getByRole("heading", { name: "Your next steps are in AWS." }),
  ).toHaveCount(0);
  expect(page.context().pages()).toHaveLength(1);
});
test("missing, stale and failed status never claim current installation success", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await account(page);
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          {
            id,
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 4,
          },
        ],
      },
    }),
  );
  let value = {
    supported: true,
    progress: null,
    server_time: new Date().toISOString(),
  };
  let fail = false;
  await page.route(`**/api/account/installations/${id}/progress`, (r) =>
    r.fulfill(
      fail
        ? { status: 503, json: { message: "Unavailable" } }
        : { json: value },
    ),
  );
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  const status = page.getByRole("region", { name: "Installation status" });
  await expect(status.getByRole("heading")).toHaveText(
    "Waiting for AWS to report setup",
  );
  await expect(status).toContainText(
    "cannot confirm that AWS setup has started",
  );
  const old = new Date(Date.now() - 600000).toISOString();
  value = {
    supported: true,
    progress: {
      stage: "github_setup",
      sequence: 1,
      observed_at: old,
      received_at: old,
    },
    server_time: new Date().toISOString(),
  };
  await page.reload();
  await expect(status.getByRole("heading")).toHaveText(
    "Waiting for a fresh AWS update",
  );
  // A stage this page doesn't know is unavailable status, never a step.
  value = {
    supported: true,
    progress: {
      stage: "invented",
      sequence: 2,
      observed_at: new Date().toISOString(),
      received_at: new Date().toISOString(),
    },
    server_time: new Date().toISOString(),
  };
  await page.reload();
  await expect(status.getByRole("heading")).toHaveText(
    "Automatic status is unavailable",
  );
  fail = true;
  await page.reload();
  await expect(status.getByRole("heading")).toHaveText(
    "Automatic status is unavailable",
  );
  await expect(status).toContainText(
    "AWS installation continues independently",
  );
});

test("only a fresh AWS report sealed for this tab opens the private setup page, once", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43",
    release = "a".repeat(64);
  // Page time is paused before the app starts any timer; only the steps below
  // advance it. `now` is MAR's clock and `skew` the device clock's offset.
  let now = Date.now(),
    skew = 0;
  await page.clock.install({ time: now });
  now += 1000;
  await page.clock.pauseAt(now);
  await account(page);
  await page.goto(origin + "/install");
  await page.getByRole("radio", { name: /^Commercial use/ }).check();
  await administrator(page);
  await page
    .getByLabel("AWS region", { exact: true })
    .selectOption("us-east-2");
  await page.route("**/api/account/install", (r) =>
    r.fulfill({
      json: {
        installation_id: id,
        token: "s".repeat(43),
        template_url: "https://fixture.s3.amazonaws.com/starter.json",
        installer_interface: 4,
        release_id: release,
        worker_sha256: "b".repeat(64),
        bundle_sha256: "c".repeat(64),
      },
    }),
  );
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          {
            id,
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 4,
          },
        ],
      },
    }),
  );
  // Each GET carries MAR's time of that response. While `hold` is set,
  // requests wait unanswered (a refresh that has not returned yet) until
  // `answerHeld` answers them.
  let progress = { supported: true, progress: null },
    hold = false;
  const served = new Set(),
    held = [];
  const answer = (r) => {
    served.add(r.request());
    return r
      .fulfill({
        json: { ...progress, server_time: new Date(now).toISOString() },
      })
      .finally(() => served.delete(r.request()));
  };
  let checks = 0;
  await page.route(`**/api/account/installations/${id}/progress`, (r) => {
    checks++;
    return hold ? held.push(r) : answer(r);
  });
  const answerHeld = async () => {
    hold = false;
    await Promise.all(held.splice(0).map(answer));
  };
  for (const event of ["requestfinished", "requestfailed"])
    page.on(event, (request) => served.delete(request));
  await page
    .context()
    .route("https://us-east-2.console.aws.amazon.com/**", (r) =>
      r.fulfill({ contentType: "text/html", body: "<h1>AWS</h1>" }),
    );
  const opened = [];
  await page.context().route("https://*.lambda-url.*.on.aws/**", (r) => {
    opened.push(r.request().url());
    return r.fulfill({
      contentType: "text/html",
      body: "<h1>Private setup captured</h1>",
    });
  });
  const popupPromise = page.waitForEvent("popup");
  await openAWS(page);
  const aws = await popupPromise;
  await expect(aws.getByRole("heading", { name: "AWS" })).toBeVisible();
  // The actual worker outcome is sealed for the token this browser generated.
  const parameters = new URLSearchParams(new URL(aws.url()).hash.split("?")[1]);
  await aws.close();
  const dir = mkdtempSync(
    join(root, ".agent-layer/tmp/setup-handoff-browser-"),
  );
  const generated = spawnSync(
    "go",
    [
      "test",
      "-tags",
      "browserfixture",
      "./internal/browserinstall",
      "-run",
      "^TestWriteSetupHandoffFixture$",
      "-count=1",
    ],
    {
      cwd: root,
      encoding: "utf8",
      env: {
        ...process.env,
        MAR_BROWSER_FIXTURE_DIR: dir,
        MAR_HANDOFF_TOKEN: parameters.get("param_SetupToken"),
        MAR_HANDOFF_INSTALLATION: id,
        MAR_HANDOFF_RELEASE: release,
        MAR_HANDOFF_REGION: "us-east-2",
      },
    },
  );
  expect(generated.status, generated.stdout + generated.stderr).toBe(0);
  const fixture = JSON.parse(readFileSync(join(dir, "handoff.json"), "utf8"));
  const proceed = page.getByRole("button", {
    name: "Continue →",
    exact: true,
  });
  // The canonical report MAR last received, `age` ms before now.
  const report = (handoff, age = 0, stage = "github_setup") => {
    const at = new Date(now - age).toISOString();
    return {
      supported: true,
      progress: {
        stage,
        sequence: 4,
        observed_at: at,
        received_at: at,
        ...(handoff ? { handoff } : {}),
      },
    };
  };
  // Advances page and MAR time together in one-second steps. After each step
  // any answered poll must finish and its envelope decryption gets a WebCrypto
  // turn, so no fetch timeout fires before a served response arrives.
  const advance = async (ms) => {
    for (let left = ms; left > 0; left -= 1000) {
      const step = Math.min(1000, left);
      now += step;
      await page.clock.runFor(step);
      await expect.poll(() => served.size).toBe(0);
      await page.evaluate(() =>
        crypto.subtle.digest("SHA-256", new Uint8Array()),
      );
    }
  };
  // OS sleep: wall time passes for MAR and the device, monotonic time and
  // timers do not.
  const sleep = async (ms) => {
    now += ms;
    await page.clock.setSystemTime(now + skew);
  };
  // The steps follow only the canonical report: attention is not a
  // finished step, and AWS completion alone does not open setup.
  const phases = page.getByRole("list", { name: "Installation progress" });
  const status = page.getByRole("region", { name: "Installation status" });
  const stack = page.getByRole("link", {
    name: "Open the setup stack in AWS ↗",
  });
  for (const [stage, current, complete, automatic, age = 0] of [
    ["installing", "Prepare AWS", 0, true],
    ["needs_attention", null, 0, false],
    ["aws_complete", null, 3, false],
    // The reporter stops after completion; its next action must survive the
    // freshness window without authorizing the private handoff.
    ["aws_complete", null, 3, false, 600000],
  ]) {
    progress = report(undefined, age, stage);
    await page.reload();
    await expect(phases.getByText("Complete", { exact: true })).toHaveCount(
      complete,
    );
    if (current)
      await expect(phases.locator('[aria-current="step"]')).toContainText(
        current,
      );
    else await expect(phases.locator('[aria-current="step"]')).toHaveCount(0);
    // Only GitHub setup stages can continue to the private setup page.
    await expect(proceed, stage).toHaveCount(0);
    // Automatic AWS work needs no action; attention and completion actions
    // use the existing setup stack, never the sealed GitHub-setup handoff.
    if (automatic) {
      await expect(status).toContainText("None");
      await expect(stack).toHaveCount(0);
    } else
      await expect(stack).toHaveAttribute(
        "href",
        /us-east-2.*MultiAgentReviewerSetup/,
      );
    // No dashboard was verified by this tab, so completion offers no link.
    await expect(
      page.getByRole("link", { name: "Open your MAR →" }),
    ).toHaveCount(0);
  }
  // A pinned release that never sends a link gets a bounded recovery action.
  progress = report();
  await page.reload();
  await expect(page.getByText("Waiting for AWS to send")).toBeVisible();
  await advance(106000);
  await expect(page.getByText("hasn’t arrived yet")).toBeVisible();
  await expect(
    page.getByRole("link", { name: "Open the setup stack in AWS ↗" }),
  ).toHaveAttribute("href", /us-east-2.*MultiAgentReviewerSetup/);
  await expect(
    proceed,
    "a reported stage alone never enables Continue",
  ).toBeDisabled();
  // A report that then goes stale keeps only the stale explanation.
  progress = report(undefined, 600000);
  await advance(6000);
  await expect(
    page.getByRole("heading", { name: "Waiting for a fresh AWS update" }),
  ).toBeVisible();
  await expect(page.getByText("hasn’t arrived yet")).toHaveCount(0);
  for (const [name, handoff] of Object.entries(fixture.invalid)) {
    progress = report(handoff);
    await page.reload();
    await expect(page.getByRole("alert"), name).toContainText(
      "couldn’t verify the AWS setup link",
    );
    await expect(proceed, name).toBeDisabled();
  }
  progress = report(fixture.valid, 600000);
  await page.reload();
  await expect(
    page.getByRole("heading", { name: "Waiting for a fresh AWS update" }),
  ).toBeVisible();
  // The completed step stays in place; the following steps are unconfirmed.
  await expect(phases.getByText("Complete", { exact: true })).toHaveCount(1);
  await expect(phases.getByText("Last reported", { exact: true })).toHaveCount(
    0,
  );
  await expect(phases.getByText("Not confirmed", { exact: true })).toHaveCount(
    2,
  );
  // A stale report states no fresh action or timing.
  await expect(status.getByText("Your action")).toHaveCount(0);
  await expect(page.getByText("Waiting for AWS to send")).toHaveCount(0);
  await expect(phases.locator('[aria-current="step"]')).toHaveCount(0);
  // A verified link is never usable after its sealed deadline.
  const untilExpiring = fixture.expiring_at * 1000 - 3000 - now;
  expect(untilExpiring).toBeGreaterThan(0);
  await sleep(untilExpiring);
  progress = report(fixture.expiring);
  await page.reload();
  const readyNotice = page.getByRole("heading", {
    name: "Your MAR dashboard is ready.",
  });
  await expect(readyNotice).toBeVisible();
  await expect(proceed).toBeEnabled();
  await expect(status).toContainText("Step 1 of 3 · Prepare AWS");
  await expect(phases.locator('[aria-current="step"]')).toContainText(
    "Prepare AWS",
  );
  await expect(phases.getByText("Complete", { exact: true })).toHaveCount(1);
  await expect(phases.getByText("Up next", { exact: true })).toHaveCount(2);
  await expect(status).not.toContainText("Updates automatically");
  const readyChecks = checks;
  await advance(6000);
  expect(
    checks,
    "a completed step does not poll while waiting for Continue",
  ).toBe(readyChecks);
  await page
    .getByRole("button", { name: "↻ Refresh status", exact: true })
    .click();
  await expect(page.getByRole("alert")).toContainText(
    "expired before it opened",
  );
  await expect(proceed).toBeDisabled();
  expect(
    opened,
    "stale, forged, misbound or expired reports never navigate",
  ).toEqual([]);
  // Completion stays put after OS sleep, including when this tab is shown
  // again. A manual refresh still handles failures without navigating.
  progress = report(fixture.valid);
  await page.reload();
  await expect(proceed).toBeEnabled();
  hold = true;
  const beforeSleep = checks;
  await sleep(600000);
  await page.evaluate(() => {
    for (const state of ["hidden", "visible"]) {
      Object.defineProperty(document, "visibilityState", {
        configurable: true,
        get: () => state,
      });
      document.dispatchEvent(new Event("visibilitychange"));
    }
  });
  await advance(19000);
  expect(checks).toBe(beforeSleep);
  await expect(readyNotice).toBeVisible();
  await page
    .getByRole("button", { name: "↻ Refresh status", exact: true })
    .click();
  await expect.poll(() => checks).toBeGreaterThan(beforeSleep);
  await advance(19000);
  // The unanswered refresh times out: status is unavailable, so nothing
  // can continue.
  await expect(proceed).toHaveCount(0);
  expect(opened, "a report that is old after sleep never opens").toEqual([]);
  // AWS kept reporting; the outstanding refresh now returns a fresh report
  // and restores the verified link.
  progress = report(fixture.valid);
  await answerHeld();
  await advance(1000);
  await expect(proceed).toBeEnabled();
  // Readiness stays here even when the user is away for a few minutes.
  await advance(120000);
  await expect(readyNotice).toBeVisible();
  expect(opened, "readiness never navigates without Continue").toEqual([]);
  // Continue after sleep refreshes its aged link on demand. It can navigate
  // only after that user-requested response verifies for this tab.
  hold = true;
  await sleep(600000);
  const beforeContinue = checks;
  await proceed.click();
  await expect.poll(() => checks).toBeGreaterThan(beforeContinue);
  await expect(
    page.getByRole("button", { name: "Opening AWS…", exact: true }),
  ).toBeDisabled();
  await expect(
    page.getByText("Opening your MAR installation in your AWS account.", {
      exact: false,
    }),
  ).toBeVisible();
  expect(
    opened,
    "Continue never opens a report that is old after sleep",
  ).toEqual([]);
  progress = report(fixture.valid);
  await answerHeld();
  await expect(
    page.getByRole("heading", { name: "Private setup captured" }),
  ).toBeVisible();
  expect(opened).toEqual([fixture.url]);
  await page.goBack();
  progress = report(fixture.valid);
  await page.reload();
  await expect(proceed).toBeEnabled();
  await advance(25000);
  expect(opened, "Back must not navigate without Continue").toHaveLength(1);
  // A device clock two hours ahead or behind MAR changes nothing: a fresh
  // sealed link still opens, while an old report or an expired seal never
  // gains authority.
  for (const offset of [2 * 3600_000, -2 * 3600_000]) {
    // A clock adjustment moves only the device clock.
    skew = offset;
    await page.clock.setSystemTime(now + skew);
    progress = report(fixture.valid, 600000);
    await page.reload();
    await expect(
      page.getByRole("heading", { name: "Waiting for a fresh AWS update" }),
      `old report, skew ${offset}`,
    ).toBeVisible();
    await expect(proceed).toHaveCount(0);
    progress = report(fixture.expired);
    await page.reload();
    await expect(
      page.getByRole("alert"),
      `expired seal, skew ${offset}`,
    ).toContainText("expired before it opened");
    await expect(proceed).toBeDisabled();
    progress = report(fixture.valid);
    await page.reload();
    await expect(proceed, `fresh link, skew ${offset}`).toBeEnabled();
    await proceed.click();
    await expect(
      page.getByRole("heading", { name: "Private setup captured" }),
    ).toBeVisible();
    await page.goBack();
  }
  expect(opened).toEqual(Array(3).fill(fixture.url));
  // Forged reports never yield a dashboard destination.
  for (const handoff of Object.values(fixture.invalid)) {
    progress = report(handoff);
    await page.reload();
    progress = report(undefined, 0, "aws_complete");
    await advance(6000);
    await expect(
      page.getByRole("link", { name: "Open your MAR →" }),
    ).toHaveCount(0);
  }
  progress = report(fixture.valid, 0, "confirm_installation");
  await page.reload();
  await expect(proceed).toBeEnabled();
  await expect(status).toContainText("Step 2 of 3 · Connect GitHub");
  await expect(phases.locator('[aria-current="step"]')).toContainText(
    "Connect GitHub",
  );
  await expect(phases.getByText("Complete", { exact: true })).toHaveCount(2);
  await expect(phases.getByText("Up next", { exact: true })).toHaveCount(1);
  // Connecting GitHub is still in progress: its page keeps checking and
  // shows a stop without another click.
  progress = report(fixture.valid, 0, "github_connecting");
  await page.reload();
  await expect(status).toContainText("Connecting GitHub.");
  await expect(status).toContainText("Updates automatically");
  const connectingChecks = checks;
  progress = report(undefined, 0, "needs_attention");
  await advance(6000);
  expect(checks).toBeGreaterThan(connectingChecks);
  await expect(status.getByRole("heading")).toHaveText(
    "Installation needs attention",
  );
  // A navigation that never commits (stopped, or answered with no content)
  // leaves this page. Continue becomes available again without opening that
  // link later by itself.
  progress = report(fixture.valid);
  await page.reload();
  await expect(proceed).toBeEnabled();
  const uncommitted = [];
  await page.route("https://*.lambda-url.*.on.aws/**", (r) => {
    uncommitted.push(r.request().url());
    return r.fulfill({ status: 204 });
  });
  await proceed.click();
  await expect.poll(() => uncommitted.length).toBe(1);
  await expect(
    page.getByRole("button", { name: "Opening AWS…", exact: true }),
  ).toBeDisabled();
  await advance(16000);
  await expect(proceed).toBeEnabled();
  await advance(30000);
  expect(
    uncommitted,
    "an uncommitted navigation is not retried by itself",
  ).toHaveLength(1);
  await page.unroute("https://*.lambda-url.*.on.aws/**");
  // Without this tab's launch state, Continue cannot open the link; the
  // completed step stops waiting and automatic checks resume.
  const launchState = await page.evaluate((id) => {
    const key = Object.keys(sessionStorage).find((name) => name.endsWith(id));
    const value = sessionStorage.getItem(key);
    sessionStorage.removeItem(key);
    return [key, value];
  }, id);
  await expect(status).not.toContainText("Updates automatically");
  await proceed.click();
  // It says how to continue instead of waiting for a link that can't arrive.
  await expect(status).toContainText("can’t verify your private setup link");
  await expect(status).toContainText("ContinueSetup");
  await expect(stack).toBeVisible();
  await expect(status).not.toContainText("when its link arrives here");
  const resumedChecks = checks;
  await advance(6000);
  expect(checks).toBeGreaterThan(resumedChecks);
  await expect(status).toContainText("Updates automatically");
  await page.evaluate(
    ([key, value]) => sessionStorage.setItem(key, value),
    launchState,
  );
  // A decryption still pending from before Continue cannot answer that
  // click; only the check the click requested can, and it opens the page.
  progress = report(fixture.valid, 0, "github_connecting");
  await page.reload();
  await expect(proceed).toBeEnabled();
  // Holds the next handoff decryption until released, once; later
  // decryptions use the original implementation again.
  const holdNextDecryption = () =>
    page.evaluate(() => {
      const decrypt = SubtleCrypto.prototype.decrypt;
      const held = new Promise((release) => {
        window.releaseDecryption = release;
      });
      SubtleCrypto.prototype.decrypt = async function (...args) {
        SubtleCrypto.prototype.decrypt = decrypt;
        await held;
        return decrypt.apply(this, args);
      };
    });
  await holdNextDecryption();
  const beforeHeld = checks;
  await advance(6000);
  expect(checks).toBeGreaterThan(beforeHeld);
  hold = true;
  await sleep(600000);
  const beforeClick = checks;
  await proceed.click();
  await expect.poll(() => checks).toBeGreaterThan(beforeClick);
  await page.evaluate(() => window.releaseDecryption());
  await page.evaluate(() => crypto.subtle.digest("SHA-256", new Uint8Array()));
  progress = report(fixture.valid, 0, "github_connecting");
  await answerHeld();
  await expect(
    page.getByRole("heading", { name: "Private setup captured" }),
  ).toBeVisible();
  await page.goBack();
  // A usable link still being decrypted when Continue is clicked answers
  // that click itself, without waiting for the check the click requested.
  progress = report(fixture.valid, 0, "github_connecting");
  await page.reload();
  await expect(proceed).toBeEnabled();
  await holdNextDecryption();
  const beforeFresh = checks;
  await advance(6000);
  expect(checks).toBeGreaterThan(beforeFresh);
  hold = true;
  const beforeFreshClick = checks;
  await proceed.click();
  await expect.poll(() => checks).toBeGreaterThan(beforeFreshClick);
  await page.evaluate(() => window.releaseDecryption());
  await expect(
    page.getByRole("heading", { name: "Private setup captured" }),
  ).toBeVisible();
  hold = false;
  await Promise.all(held.splice(0).map((r) => answer(r).catch(() => {})));
  await page.goBack();
  // Once this tab verified its private setup page, AWS completion opens that
  // dashboard (without the setup token), after the handoff expires, on click.
  progress = report(fixture.valid);
  await page.reload();
  await expect(proceed).toBeEnabled();
  progress = report(undefined, 0, "aws_complete");
  await page
    .getByRole("button", { name: "↻ Refresh status", exact: true })
    .click();
  const dashboard = page.getByRole("link", {
    name: "Open your MAR →",
    exact: true,
  });
  await expect(dashboard).toHaveAttribute(
    "href",
    new URL(fixture.url).origin + "/",
  );
  await expect(stack).toHaveCount(0);
  // Well past any sealed handoff deadline.
  await sleep(48 * 3600_000);
  await advance(1000);
  await expect(dashboard).toBeVisible();
  expect(opened, "completion never navigates by itself").toEqual(
    Array(5).fill(fixture.url),
  );
  const completeChecks = checks;
  await advance(16000);
  expect(checks, "AWS completion stops polling").toBe(completeChecks);
});

test("an invalid saved-installation link offers an inline link and a visible installations action", async ({
  page,
}) => {
  await account(page);
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({ json: { installations: [] } }),
  );
  let launches = 0;
  await page.route("**/api/account/install", (r) => {
    launches++;
    return r.fulfill({ status: 500, json: { message: "Unexpected launch" } });
  });
  await page.goto(origin + "/install?installation=9f4bd7cf-b6f4-4a15-84c8-");
  const error = page.getByRole("alert");
  await expect(error).toContainText(
    "This installation could not be opened from this link.",
  );
  await expect(
    error.getByRole("link", { name: "saved installations", exact: true }),
  ).toHaveAttribute("href", "/account#installations");
  const action = error.getByRole("link", {
    name: "View installations",
    exact: true,
  });
  await expect(action).toBeVisible();
  await expect(action).toHaveClass(/button/);
  await action.click();
  await expect(page).toHaveURL(origin + "/account#installations");
  expect(launches).toBe(0);
});

test("account status checks quietly every 15 seconds, pauses while hidden and checks again when shown", async ({
  page,
}) => {
  const id = "c39b4041-1eb8-4811-9654-23ebd3e24a43";
  await page.clock.install();
  await account(page);
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({
      json: {
        installations: [
          {
            id,
            status: "unlinked",
            use: "commercial",
            revision: 0,
            installer_interface: 4,
          },
        ],
      },
    }),
  );
  let checks = 0,
    completeCheck;
  const responseReady = new Promise((resolve) => {
    completeCheck = resolve;
  });
  const serverTime = Date.now();
  await page.route(`**/api/account/installations/${id}/progress`, async (r) => {
    checks++;
    if (checks === 2) await responseReady;
    return r.fulfill({
      json: {
        supported: true,
        progress: null,
        server_time: new Date(serverTime + checks * 15000).toISOString(),
      },
    });
  });
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await expect.poll(() => checks).toBe(1);
  const refresh = page.getByRole("button", {
    name: "↻ Refresh status",
    exact: true,
  });
  const timestamp = page.getByRole("status").filter({ hasText: /^Checked/ });
  await expect(timestamp).toBeVisible();
  const lastChecked = await timestamp.textContent();
  const appearance = () =>
    refresh.evaluate((button) => {
      const style = getComputedStyle(button);
      return {
        opacity: style.opacity,
        color: style.color,
        width: button.getBoundingClientRect().width,
      };
    });
  const idleAppearance = await appearance();
  await page.clock.runFor(10000);
  expect(checks).toBe(1);
  await page.clock.runFor(6000);
  await expect.poll(() => checks).toBe(2);
  try {
    await expect(refresh).toHaveText("↻ Refresh status");
    await expect(timestamp).toHaveText(lastChecked);
    expect(await appearance()).toEqual(idleAppearance);
    await expect(
      page.getByText("Checking AWS status…", { exact: true }),
    ).toHaveCount(0);
  } finally {
    completeCheck();
  }
  await expect(timestamp).not.toHaveText(lastChecked);
  await expect(timestamp).toContainText("Updates automatically");
  // A check schedules the next one when its answer arrives. Wait for that
  // answer (each carries a new MAR time) before moving the clock, so the
  // interval is measured from the check rather than from a late response.
  let shown = await timestamp.textContent();
  const answered = async (count) => {
    await expect.poll(() => checks).toBe(count);
    await expect(timestamp).not.toHaveText(shown);
    shown = await timestamp.textContent();
  };
  const visibility = (state) =>
    page.evaluate((state) => {
      Object.defineProperty(document, "visibilityState", {
        configurable: true,
        get: () => state,
      });
      document.dispatchEvent(new Event("visibilitychange"));
    }, state);
  await visibility("hidden");
  await page.clock.runFor(60000);
  expect(checks).toBe(2);
  await visibility("visible");
  await answered(3);
  // A brief absence, before any timer fires, also checks on return, once.
  await page.clock.runFor(2000);
  await visibility("hidden");
  await page.clock.runFor(1000);
  await visibility("visible");
  await answered(4);
  await page.clock.runFor(14000);
  expect(checks).toBe(4);
  await page.clock.runFor(2000);
  await answered(5);
  await expect(refresh).toBeEnabled();
  await refresh.click();
  await expect.poll(() => checks).toBe(6);
});
