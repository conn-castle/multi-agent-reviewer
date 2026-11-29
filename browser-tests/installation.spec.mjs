import { test, expect } from "@playwright/test";
import { spawnSync } from "node:child_process";
import { createServer } from "node:http";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
const root = resolve(import.meta.dirname, "..");
let server,
  origin,
  dir,
  views,
  script,
  styles,
  stoppedLocation,
  createAppLocation,
  currentView = "initial",
  failReads = false,
  dashboardServed = false,
  // MAR's clock in served pages, when a test advances it.
  serverTime,
  submittedOrigin;
test.beforeAll(async () => {
  dir = mkdtempSync(join(tmpdir(), "installation-browser-"));
  const generated = spawnSync(
    "go",
    [
      "test",
      "-tags",
      "browserfixture",
      "./internal/githubonboarding",
      "-run",
      "^TestWriteBrowserSetupFixture$",
      "-count=1",
    ],
    {
      cwd: root,
      env: { ...process.env, MAR_BROWSER_FIXTURE_DIR: dir },
      encoding: "utf8",
    },
  );
  if (generated.error || generated.status !== 0)
    throw new Error(
      `setup fixture generation failed: ${generated.error?.message ?? generated.stderr}`,
    );
  const html = readFileSync(join(dir, "browser-setup.html"));
  const headers = JSON.parse(
    readFileSync(join(dir, "browser-setup.headers.json"), "utf8"),
  );
  views = { initial: html };
  for (const name of [
    "found",
    "preparing",
    "ready",
    "connected",
    "deploying",
    "final-completing",
    "final-complete",
    "unavailable",
    "failed",
    "awaiting-app",
    "app-approved",
    "awaiting-repositories",
    "repositories-returned",
    "repositories-not-approved",
    "verifying-repositories",
    "github-waiting",
    "github-ready",
    "github-unavailable",
    "request-mismatch",
  ])
    views[name] = readFileSync(join(dir, "browser-setup-" + name + ".html"));
  stoppedLocation = readFileSync(
    join(dir, "browser-setup-github-stopped.location"),
    "utf8",
  );
  createAppLocation = readFileSync(
    join(dir, "browser-setup-create-app.location"),
    "utf8",
  );
  script = readFileSync(join(dir, "browser-setup.js"));
  styles = readFileSync(join(dir, "setup.css"));
  server = createServer((request, response) => {
    const brandAssets = {
      "/assets/logo.svg": ["logo.svg", "image/svg+xml"],
      "/assets/github-app-logo.png": ["github-app-logo.png", "image/png"],
      "/favicon.svg": ["logo.svg", "image/svg+xml"],
      "/favicon.ico": ["favicon.ico", "image/x-icon"],
      "/fonts/inter-variable.ttf": ["inter-variable.ttf", "font/ttf"],
      "/fonts/STIXTwoText-Regular.otf": ["STIXTwoText-Regular.otf", "font/otf"],
    };
    const asset = brandAssets[request.url];
    if (asset) {
      response.writeHead(200, { "Content-Type": asset[1] });
      response.end(readFileSync(join(root, "internal/branding/assets", asset[0])));
      return;
    }
    if (request.url === "/assets/journey.css") {response.writeHead(200, {"Content-Type":"text/css"});response.end(readFileSync(join(root,"internal/branding/assets/journey.css")));return;}

    if (request.url === "/setup/status.js") {
      response.writeHead(200, { "Content-Type": "text/javascript" });
      response.end(script);
      return;
    }
    if (request.url === "/github/setup.css") {
      response.writeHead(200, { "Content-Type": "text/css" });
      response.end(styles);
      return;
    }
    if (request.method === "POST") {
      if (request.url.startsWith("/setup/create-app?")) {
        response.writeHead(307, { ...headers, Location: createAppLocation });
        response.end();
        return;
      }
      submittedOrigin = request.headers.origin;
      response.writeHead(200, { "Content-Type": "text/html" });
      response.end(views.found);
      return;
    }
    if (failReads) {
      request.socket.destroy();
      return;
    }
    if (dashboardServed) {
      // The full dashboard replaced bootstrap: /setup now leads to "/".
      response.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
      response.end("<!doctype html><main><h1>Your workspace</h1></main>");
      return;
    }
    if (currentView === "github-stopped") {
      // The bridge hands stopped work to the installation status.
      if (request.url.startsWith("/github/setup")) {
        response.writeHead(303, { Location: stoppedLocation });
        response.end();
        return;
      }
      response.writeHead(200, {
        ...headers,
        "Content-Type": "text/html; charset=utf-8",
      });
      response.end(views.failed);
      return;
    }
    response.writeHead(
      currentView === "unavailable" || currentView === "github-unavailable"
        ? 503
        : currentView === "request-mismatch"
          ? 409
          : 200,
      {
        ...headers,
        "Content-Type": "text/html; charset=utf-8",
      },
    );
    response.end(
      serverTime === undefined
        ? views[currentView]
        : String(views[currentView]).replace(
            /data-server-time="\d+"/,
            `data-server-time="${serverTime}"`,
          ),
    );
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  if (server) await new Promise((done) => server.close(done));
  if (dir) rmSync(dir, { recursive: true, force: true });
});
for (const width of [1280, 390])
  test(
    "account lookup keeps the form stable and sends the browser Origin at " +
      width,
    async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      currentView = "initial";
      await page.goto(`${origin}/setup`);
      await expect(
        page.getByRole("heading", {
          name: "Choose repository access",
          exact: true,
        }),
      ).toBeVisible();
      await expect(page.locator(".setup-status")).toHaveCount(0);
      await expect(page.locator("[data-refresh]")).toHaveCount(0);
      // A personal App is fixed to the approved administrator.
      await expect(page.getByRole("textbox")).toHaveCount(0);
      await expect(page.getByText("@approved-admin").first()).toBeVisible();
      await page
        .getByLabel("Create the GitHub App for")
        .selectOption("Organization");
      await page
        .getByRole("textbox", { name: "Organization name" })
        .fill("example-org");
      const documentTop = (locator) =>
        locator.evaluate(
          (node) => node.getBoundingClientRect().top + window.scrollY,
        );
      const owner = page.getByRole("textbox", { name: "Organization name" });
      const position = await documentTop(owner);
      const form = page.locator('form[action="/setup/lookup"]');
      const formPosition = await documentTop(form);
      expect(
        await page
          .locator("#action-feedback")
          .evaluate((node) => node.getBoundingClientRect().height),
      ).toBeLessThan(30);
      let release;
      let markSubmitted;
      const submitted = new Promise((resolve) => {
        markSubmitted = resolve;
      });
      await page.route("**/setup/lookup", (route) => {
        release = () => route.continue();
        markSubmitted(route.request());
      });
      await page
        .getByRole("button", { name: "Look up organization", exact: true })
        .click();
      await submitted;
      await expect(
        page.getByRole("button", { name: "Looking up…", exact: true }),
      ).toBeVisible();
      await expect(page.locator("#action-feedback")).toBeEmpty();
      expect(await documentTop(owner)).toBe(position);
      await release();
      await expect.poll(() => submittedOrigin).toBe(origin);
      await expect(
        page.getByRole("heading", {
          name: "Is this the right GitHub account?",
          exact: true,
        }),
      ).toBeVisible();
      await expect(owner).toHaveValue("example-org");
      // The chosen account is held while it is confirmed.
      await expect(owner).toBeDisabled();
      // The used control is now disabled; keyboard focus moves to the
      // confirmation rather than the page body.
      await expect(
        page.getByRole("button", { name: "Use this account", exact: true }),
      ).toBeFocused();
      await expect(page.getByLabel("Create the GitHub App for")).toHaveValue(
        "Organization",
      );
      // Only the step text above the form changes; nothing is inserted
      // between the form's heading and the entered account.
      expect(await documentTop(owner)).toBe(
        position + (await documentTop(form)) - formPosition,
      );
      // Choosing another account releases the form without losing its input.
      await page
        .getByRole("link", { name: "Choose a different account", exact: true })
        .click();
      await expect(owner).toBeEnabled();
      await expect(owner).toHaveValue("example-org");
      await expect(
        page.getByRole("button", { name: "Use this account", exact: true }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("heading", {
          name: "Connect your repositories.",
          exact: true,
        }),
      ).toBeVisible();
    },
  );

for (const width of [1280, 390])
  test(
    "setup refresh preserves layout and exposes actions only when ready at " +
      width,
    async ({ page }) => {
      await page.clock.install();
      await page.setViewportSize({ width, height: 900 });
      const documentTop = (locator) =>
        locator.evaluate(
          (node) => node.getBoundingClientRect().top + window.scrollY,
        );
      currentView = "preparing";
      failReads = false;
      await page.goto(`${origin}/setup`);
      await expect(
        page.getByRole("heading", {
          name: "Preparing GitHub App setup.",
          exact: true,
        }),
      ).toBeVisible();
      await expect(
        page.getByRole("button", { name: "Resume GitHub setup", exact: true }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("link", { name: "Continue →", exact: true }),
      ).toHaveCount(0);
      const initialLayout = await documentTop(page.locator(".help"));
      const manualCheck=page.waitForResponse(response=>response.url()===`${origin}/setup` && response.request().headers()["x-mar-status"]==="1");
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      await manualCheck;
      await expect(page.locator("#refresh-status")).not.toHaveAttribute("aria-disabled","true");
      await expect(page.locator("#last-checked")).toContainText("Checked");
      await expect(page.locator("#last-checked")).not.toContainText(
        "Could not",
      );
      expect(await documentTop(page.locator(".help"))).toBe(initialLayout);
      // A report may change its explanation without changing phase or flags.
      // Automatic refresh must show that change while its control stays stable.
      const originalPreparing = views.preparing;
      views.preparing = Buffer.from(originalPreparing.toString().replace(
        "MAR is preparing the App configuration in your AWS account.",
        "AWS is checking the GitHub App configuration."
      ));
      await page.clock.fastForward(5000);
      await expect(page.locator(".description")).toContainText("AWS is checking the GitHub App configuration.");
      await expect(page.locator("#refresh-status")).toHaveText("↻ Refresh status");
      views.preparing = originalPreparing;
      currentView = "ready";
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      // GitHub and both callbacks stay in this installation tab.
      const install = page.getByRole("button", {
        name: "Create GitHub App →",
        exact: true,
      });
      const githubForm = page.locator('form[action^="/setup/create-app?"]');
      await expect(githubForm).not.toHaveAttribute("target");
      await expect(githubForm).toHaveAttribute("method", "post");
      await expect(install).toBeInViewport();
      // The status update keeps focus on its refresh control.
      await expect(page.locator("#refresh-status")).toBeFocused();
      // Playwright routing only intercepts the first request in a redirect
      // chain. Capture the redirected POST in Chromium before it leaves.
      const session = await page.context().newCDPSession(page);
      await session.send("Fetch.enable", {
        patterns: [{ urlPattern: "https://github.com/organizations/example-org/settings/apps/new?*" }],
      });
      const githubRequest = new Promise((resolve) => {
        session.once("Fetch.requestPaused", async ({ requestId, request }) => {
          await session.send("Fetch.fulfillRequest", {
            requestId,
            responseCode: 200,
            responseHeaders: [{ name: "Content-Type", value: "text/html" }],
            body: Buffer.from("<h1>GitHub approval captured</h1>").toString("base64"),
          });
          resolve(request);
        });
      });
      await install.click();
      await expect(
        page.getByRole("heading", { name: "GitHub approval captured" }),
      ).toBeVisible();
      const submitted = await githubRequest;
      expect(submitted.method).toBe("POST");
      const submittedManifest = JSON.parse(
        new URLSearchParams(submitted.postData).get("manifest"),
      );
      await session.detach();
      expect(new URL(page.url()).hostname).toBe("github.com");
      expect(submittedManifest.redirect_url).toBe(
        "https://customer.example/github/manifest/callback",
      );
      expect(new URL(submittedManifest.setup_url).pathname).toBe(
        "/github/install/callback",
      );
      expect(page.context().pages()).toHaveLength(1);
      await page.goto(`${origin}/setup`);
      expect(new URL(page.url()).pathname).toBe("/setup");
      const beforeFailure = await documentTop(page.locator(".help"));
      failReads = true;
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      await expect(page.locator("#last-checked")).toContainText(
        "Could not refresh",
      );
      expect(await documentTop(page.locator(".help"))).toBe(beforeFailure);
      failReads = false;
      currentView = "connected";
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      // GitHub verified stays here until the user continues.
      await expect(
        page.getByRole("link", { name: "Continue →", exact: true }),
      ).toHaveAttribute("href", "/");
      await expect(page.locator(".step-label")).toHaveText(
        "Step 2 of 3 · Connect GitHub",
      );
      await expect(page.locator('[aria-current="step"]')).toContainText(
        "Connect GitHub",
      );
      await expect(page.locator("main")).toHaveAttribute("data-poll", "false");
      await expect(install).toHaveCount(0);
      currentView = "initial";
    },
  );

test("final setup keeps following AWS after the full function replaces bootstrap and waits for Continue to your workspace", async ({
  page,
}) => {
  currentView = "deploying";
  failReads = false;
  dashboardServed = false;
  await page.goto(`${origin}/setup`);
  const heading = page.getByRole("heading", {
    name: "Finishing setup in AWS.",
    exact: true,
  });
  const ready = page.getByRole("heading", {
    name: "Your AWS resources are ready.",
    exact: true,
  });
  const refresh = page.getByRole("link", {
    name: "↻ Refresh status",
    exact: true,
  });
  await expect(heading).toBeVisible();
  await expect(page.getByText("Creating resources for reviews")).toBeVisible();
  await expect(page.locator("#last-checked")).toHaveText(
    /Checked .*UTC.*Updates automatically/,
  );
  await expect(
    page.getByRole("link", { name: /Continue|Continue to your workspace/ }),
  ).toHaveCount(0);
  // The full function now serves the same page while AWS keeps working.
  currentView = "final-completing";
  await refresh.click();
  await expect(page.locator("#last-checked")).toContainText("Checked");
  await expect(heading).toBeVisible();
  await expect(page.getByRole("link", { name: /Continue to your workspace/ })).toHaveCount(
    0,
  );
  // Any other page is an unconfirmed refresh, never a claim.
  dashboardServed = true;
  await refresh.click();
  await expect(page.locator("#last-checked")).toContainText(
    "Could not refresh",
  );
  await expect(heading).toBeVisible();
  await expect(ready).toHaveCount(0);
  // AWS's completion report arrives through automatic polling; the page
  // then waits for the user.
  dashboardServed = false;
  currentView = "final-complete";
  await expect(ready).toBeVisible({ timeout: 15000 });
  await expect(
    page.getByRole("link", { name: "Continue to your workspace →", exact: true }),
  ).toHaveAttribute("href", "/");
  await page.waitForTimeout(6000);
  expect(new URL(page.url()).pathname).toBe("/setup");
  currentView = "initial";
});

test("Finish setup's estimate counts from AWS's start through checks and reloads without replacing the page", async ({
  page,
}) => {
  currentView = "deploying";
  failReads = false;
  dashboardServed = false;
  const html = String(views.deploying);
  const rendered = Number(html.match(/data-server-time="(\d+)"/)[1]);
  const started = Number(html.match(/data-started="(\d+)"/)[1]);
  await page.clock.install({ time: rendered });
  await page.goto(`${origin}/setup`);
  const remaining = page.locator("#finish-estimate [data-estimate-remaining]");
  const bar = page.getByRole("progressbar", {
    name: "Creating resources for reviews",
  });
  // AWS started Finish setup a minute before this page was served.
  await expect(remaining).toHaveText("About 13 min remaining");
  await expect(bar).toHaveAttribute("aria-valuenow", "11");
  await expect(bar).toHaveAttribute(
    "aria-valuetext",
    "Time estimate only; waiting for AWS confirmation",
  );
  await page.evaluate(() => {
    window.firstView = document.querySelector("main");
  });
  // Automatic checks report the same step; the countdown continues from
  // MAR's clock in each response (here a minute ahead of this device's), not
  // from a replaced view.
  serverTime = started + 620_000;
  await page.clock.fastForward(500_000);
  await expect(remaining).toHaveText("About 4 min remaining");
  await expect(bar).toHaveAttribute("aria-valuenow", "87");
  await expect(page.locator("#last-checked")).toContainText(
    "Updates automatically",
  );
  expect(
    await page.evaluate(() => document.querySelector("main") === window.firstView),
  ).toBe(true);
  // Past the budget, it says so and never reaches 100%.
  serverTime = started + 900_000;
  await page.clock.fastForward(340_000);
  await expect(remaining).toHaveText(
    "Taking longer than estimated · Still checking AWS",
  );
  await expect(bar).toHaveAttribute("aria-valuenow", "98");
  // A reload keeps AWS's start rather than starting over.
  await page.reload();
  await expect(remaining).toHaveText(
    "Taking longer than estimated · Still checking AWS",
  );
  await expect(bar).toHaveAttribute("aria-valuenow", "98");
  // Only AWS's completion report finishes the step; the estimate goes away.
  currentView = "final-complete";
  await page.getByRole("link", { name: "↻ Refresh status", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Your AWS resources are ready.", exact: true }),
  ).toBeVisible();
  await expect(page.locator("#finish-estimate")).toHaveCount(0);
  serverTime = undefined;
  currentView = "initial";
});

test("refresh during a slow automatic check still reloads the page", async ({
  page,
}) => {
  currentView = "preparing";
  failReads = false;
  dashboardServed = false;
  await page.goto(`${origin}/setup`);
  let release;
  const held = new Promise((resolve) => {
    page.route("**/setup", (route) => {
      if (route.request().resourceType() !== "fetch") return route.continue();
      release = () => route.continue();
      resolve();
    });
  });
  await held;
  const reload = page.waitForRequest(
    (request) =>
      request.isNavigationRequest() &&
      new URL(request.url()).pathname === "/setup",
  );
  await page
    .getByRole("link", { name: "↻ Refresh status", exact: true })
    .click();
  await reload;
  release?.();
  await expect(
    page.getByRole("heading", {
      name: "Preparing GitHub App setup.",
      exact: true,
    }),
  ).toBeVisible();
  currentView = "initial";
});

test("automatic checks survive a transient failure and announce real step changes", async ({
  page,
}) => {
  currentView = "preparing";
  failReads = false;
  dashboardServed = false;
  await page.goto(`${origin}/setup`);
  const preparing = page.getByRole("heading", {
    name: "Preparing GitHub App setup.",
    exact: true,
  });
  await expect(preparing).toBeVisible();
  const announcement = page.locator("#status-announcement");
  await expect(announcement).toBeEmpty();
  // One automatic check gets the real 503 page: the view, focus and polling
  // stay; only the check line reports it.
  currentView = "unavailable";
  await expect(page.locator("#last-checked")).toContainText(
    "Could not refresh",
    { timeout: 10000 },
  );
  await expect(preparing).toBeVisible();
  await expect(page.locator("main")).toHaveAttribute("data-poll", "true");
  await expect(page.locator("body")).toBeFocused();
  // AWS answers again: the next automatic check shows the new step, the
  // announcer outside <main> speaks it once and the title follows.
  currentView = "ready";
  const ready = page.getByRole("heading", {
    name: "Create your GitHub App.",
    exact: true,
  });
  await expect(ready).toBeVisible({ timeout: 10000 });
  await expect(announcement).toHaveText("Create your GitHub App.");
  await expect(page).toHaveTitle(
    /^Create your GitHub App\. · MAR installation$/,
  );
  await expect(page.locator("body")).toBeFocused();
  currentView = "initial";
});

test("a definitive answer on an automatic check replaces the view and stops checking", async ({
  page,
}) => {
  currentView = "ready";
  failReads = dashboardServed = false;
  await page.clock.install();
  await page.goto(`${origin}/setup`);
  await expect(
    page.getByRole("heading", {
      name: "Create your GitHub App.",
      exact: true,
    }),
  ).toBeVisible();
  await expect(page.locator("main")).toHaveAttribute("data-poll", "true");
  let checks = 0;
  page.on("request", (request) => {
    if (request.resourceType() === "fetch") checks++;
  });
  currentView = "request-mismatch";
  await page.clock.fastForward(5001);
  const attention = page.getByRole("heading", {
    name: "Setup needs attention",
    exact: true,
  });
  await expect(attention).toBeVisible();
  await expect(page.getByText("doesn’t match", { exact: false })).toBeVisible();
  await expect(page.locator("main")).toHaveAttribute("data-poll", "false");
  await expect(page.locator("#status-announcement")).toHaveText(
    "Setup needs attention",
  );
  await expect(page.locator("body")).toBeFocused();
  await expect(page.locator("#last-checked")).not.toContainText(
    "Could not refresh",
  );
  const answered = checks;
  await page.clock.fastForward(30000);
  expect(checks, "a definitive answer is not polled again").toBe(answered);
  await expect(
    page.getByRole("link", { name: "↻ Refresh status", exact: true }),
  ).toBeVisible();
  currentView = "initial";
});

test("confirming the account reveals the next required action in a short mobile viewport", async ({ page }) => {
  currentView = "initial";
  failReads = dashboardServed = false;
  await page.setViewportSize({ width: 390, height: 500 });
  await page.clock.install();
  await page.goto(`${origin}/setup`);
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await expect(page.getByText(/Stay on this page for the Create GitHub App button/)).toBeVisible();
  await page.route("**/setup/owner", (route) => {
    currentView = "preparing";
    return route.fulfill({ contentType: "text/html", body: views.preparing });
  });
  await page.getByRole("button", { name: "Use this account", exact: true }).click();
  const status = page.getByRole("heading", { name: "Preparing GitHub App setup." });
  await expect(status).toBeFocused();
  await page.evaluate(() => window.scrollTo(0, 0));
  currentView = "awaiting-app";
  await page.clock.fastForward(5001);
  await expect(page.getByText(/MAR is waiting for you to approve App creation/)).toBeVisible();
  const githubStep = page.getByRole("list", { name: "Installation progress" }).getByRole("listitem").filter({ hasText: "Connect GitHub" });
  await expect(githubStep.getByText("Action required")).toBeVisible();
  await expect(githubStep).not.toHaveClass(/\bdone\b/);
  await expect(page.getByRole("button", { name: "Create GitHub App →", exact: true })).toBeInViewport({ ratio: 1 });
  await expect(page.getByRole("heading", { name: "Create your GitHub App." })).toBeFocused();
  await expect(page).toHaveURL(`${origin}/setup`);
});

test("GitHub approvals can wait without an AWS build and resume from saved progress", async ({ page }) => {
  currentView = "awaiting-app";
  failReads = dashboardServed = false;
  await page.clock.install();
  await page.goto(`${origin}/setup`);

  const createApp = page.getByRole("button", { name: "Create GitHub App →", exact: true });
  await expect(createApp).toBeVisible();
  await page.clock.fastForward(21 * 60 * 1000);
  await expect(createApp).toBeVisible();
  await expect(page.getByRole("button", { name: "Resume GitHub setup" })).toHaveCount(0);

  const submissions = [];
  await page.route("**/setup/owner*", (route) => {
    if (submissions.length)
      expect(new URL(route.request().url()).searchParams.get("github")).toBe("returned");
    submissions.push(route.request().postData());
    const response = [views.preparing, views["repositories-not-approved"], views.connected][submissions.length - 1];
    return route.fulfill({ contentType: "text/html", body: response });
  });
  currentView = "app-approved";
  await page.reload();
  await expect(page.getByRole("heading", { name: "Preparing GitHub App setup." })).toBeVisible();
  expect(submissions).toEqual(["retry=yes"]);

  currentView = "awaiting-repositories";
  await page.clock.fastForward(5001);
  await expect(page.getByRole("heading", { name: "Choose repositories on GitHub." })).toBeVisible();
  await page.clock.fastForward(21 * 60 * 1000);
  const chooseRepositories = page.getByRole("link", { name: "Choose repositories on GitHub →", exact: true });
  await expect(chooseRepositories).toHaveAttribute("href", "https://github.com/apps/mar-test/installations/new");
  await expect(page.getByRole("link", { name: "Add an App icon (optional)", exact: true })).toHaveAttribute("href", "/setup/icon");
  await expect(page.getByRole("button", { name: "Verify repository access", exact: true })).toBeHidden();

  await page.route("https://github.com/apps/mar-test/installations/new", (route) => route.fulfill({
    contentType: "text/html",
    body: `<a href="${origin}/setup?github=returned">Approve repository access</a>`,
  }));
  currentView = "repositories-returned";
  await chooseRepositories.click();
  await page.getByRole("link", { name: "Approve repository access", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Verify repository access." })).toBeVisible();
  expect(submissions).toEqual(["retry=yes"]);
  const verify = page.getByRole("button", { name: "Verify repository access", exact: true });
  await expect(page.locator("#refresh-status")).toHaveAttribute("href", "/setup?github=returned");
  await verify.click();
  await expect(verify).toBeEnabled();
  await expect(page.getByText("GitHub hasn’t granted repository access to the selected account yet. Verify again after approval.")).toBeVisible();
  await expect(page).toHaveURL(`${origin}/setup?github=returned`);
  await page.reload();
  await expect(verify).toBeVisible();

  currentView = "verifying-repositories";
  await page.goto(`${origin}/setup`);
  await expect(page.getByRole("heading", { name: "Verifying repository access." })).toBeVisible();
  await expect(page.getByRole("link", { name: "Continue GitHub setup →" })).toHaveCount(0);
  currentView = "repositories-returned";
  await page.goto(`${origin}/setup?github=returned`);
  await verify.click();
  await expect(page.getByRole("heading", { name: "GitHub is connected." })).toBeVisible();
  expect(submissions).toEqual(["retry=yes", "retry=yes&verify=repositories", "retry=yes&verify=repositories"]);
  currentView = "initial";
});

test("a submission during a status check cancels the check and is sent once", async ({
  page,
}) => {
  currentView = "failed";
  failReads = false;
  dashboardServed = false;
  await page.goto(`${origin}/setup`);
  // The check in flight would bring a changed page that no longer has the form.
  let held;
  const checking = new Promise((resolve) => {
    page.route("**/setup", (route) => {
      if (route.request().resourceType() !== "fetch") return route.continue();
      held = route;
      resolve();
    });
  });
  let sending;
  const posts = [];
  const posted = new Promise((resolve) => {
    page.route("**/setup/owner", (route) => {
      posts.push(route.request().postData());
      sending = route;
      resolve();
    });
  });
  await page
    .getByRole("link", { name: "↻ Refresh status", exact: true })
    .click();
  await checking;
  currentView = "connected";
  const resume = page.getByRole("button", {
    name: "Resume GitHub setup",
    exact: true,
  });
  await resume.click();
  await posted;
  // Sending, it is marked unavailable; a forced second click adds nothing.
  const sendingButton = page.locator('form[action="/setup/owner"] button');
  await expect(sendingButton).toHaveAttribute("aria-disabled", "true");
  await sendingButton.click({ force: true });
  expect(posts).toEqual(["retry=yes"]);
  // The cancelled check is not reported as a failed refresh.
  await expect(page.locator("#last-checked")).not.toContainText(
    "Could not refresh",
  );
  await sending.continue();
  await held.continue().catch(() => {});
  await expect.poll(() => posts, { timeout: 2000 }).toEqual(["retry=yes"]);
  currentView = "initial";
});

test("saved App waits for credentials, offers the optional icon, then continues to GitHub in the same tab", async ({
  page,
}) => {
  currentView = "github-waiting";
  failReads = dashboardServed = false;
  await page.clock.install();
  await page.goto(
    `${origin}/github/setup?state=${"a".repeat(43)}&flow=browser`,
  );
  await expect(
    page.getByRole("heading", { name: "Preparing your GitHub connection." }),
  ).toBeVisible();
  await expect(page.locator(".spinner")).toBeVisible();
  await expect(page.getByText("None. Keep this page open.")).toBeVisible();
  await expect(
    page.getByText("Allow about a minute", { exact: false }),
  ).toBeVisible();
  const refresh = page.getByRole("link", {
    name: "↻ Refresh status",
    exact: true,
  });
  const check = page.waitForRequest(
    (request) => request.resourceType() === "fetch",
  );
  await page.clock.fastForward(61000);
  const request = await check;
  expect(new URL(request.url()).pathname).toBe("/github/setup");
  expect(request.headers()["x-mar-status"]).toBe("1");
  await expect(page.locator("#last-checked")).not.toContainText("just now");
  await expect(page.locator("#long-wait")).toBeVisible();
  await expect(page.locator("#status-announcement")).toHaveText(
    /taking longer than expected/,
  );
  await expect(refresh).toHaveText("↻ Refresh status");
  // A transient AWS failure, automatic or requested, keeps this view,
  // its refresh action and automatic checks; only the check line reports it.
  const waitingHeading = page.getByRole("heading", {
    name: "Preparing your GitHub connection.",
  });
  currentView = "github-unavailable";
  const failedCheck = page.waitForResponse(
    (response) => response.status() === 503,
  );
  await page.clock.fastForward(5001);
  await failedCheck;
  await expect(page.locator("#last-checked")).toContainText(
    "Could not refresh",
  );
  await expect(waitingHeading).toBeVisible();
  await expect(page.locator("main")).toHaveAttribute("data-poll", "true");
  await refresh.click();
  await expect(page.locator("#last-checked")).toContainText(
    "Could not refresh",
  );
  await expect(waitingHeading).toBeVisible();
  await expect(refresh).toBeVisible();
  expect(new URL(page.url()).hostname).toBe("127.0.0.1");
  await page.route(
    "https://github.com/apps/mar-test/installations/new",
    (route) =>
      route.fulfill({
        contentType: "text/html",
        body: "<h1>Choose repository access on GitHub</h1>",
      }),
  );
  currentView = "github-ready";
  await refresh.click();
  await expect(
    page.getByRole("heading", { name: "Add MAR’s icon to your reviews." }),
  ).toBeVisible();
  await expect(page.getByRole("heading", { name: "Add MAR’s icon to your reviews." })).toBeFocused();
  await expect(page.locator("#status-announcement")).not.toHaveText("Add MAR’s icon to your reviews.");
  await expect(page.locator("main")).toHaveAttribute("data-poll", "false");
  // Becoming ready stops checks and gives the user time to upload or skip.
  const checks = [];
  page.on("request", request => { if (request.resourceType() === "fetch") checks.push(request.url()); });
  await page.clock.fastForward(60000);
  expect(checks).toEqual([]);
  expect(new URL(page.url()).origin).toBe(origin);
  await page.getByRole("link", { name: "Continue to GitHub →", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Choose repository access on GitHub" }),
  ).toBeVisible();
  expect(page.url()).toBe("https://github.com/apps/mar-test/installations/new");
  expect(page.context().pages()).toHaveLength(1);
});

test("the icon page keeps focus context without taking it from the page", async ({ page }) => {
  failReads = dashboardServed = false;
  await page.clock.install();
  const heading = page.getByRole("heading", { name: "Add MAR’s icon to your reviews." });
  const announcement = page.locator("#status-announcement");
  const refresh = page.locator("#refresh-status");
  const waitThenReady = async (act) => {
    currentView = "github-waiting";
    await page.goto(`${origin}/github/setup?state=${"a".repeat(43)}&flow=browser`);
    await expect(refresh).toBeVisible();
    currentView = "github-ready";
    await act();
    await expect(heading).toBeVisible();
  };
  // An automatic change is announced once and never takes focus.
  await waitThenReady(() => page.clock.fastForward(5001));
  await expect(announcement).toHaveText("Add MAR’s icon to your reviews.");
  await expect(page.locator("body")).toBeFocused();
  // A keyboard user waiting on Refresh status moves to the new step's heading.
  await waitThenReady(async () => {
    await refresh.focus();
    await page.clock.fastForward(5001);
  });
  await expect(heading).toBeFocused();
  await expect(announcement).toHaveText("");
  // Safari doesn't focus a clicked link; a requested check still moves to the new step.
  await waitThenReady(() => refresh.dispatchEvent("click"));
  await expect(heading).toBeFocused();
  await expect(announcement).toHaveText("");
});

test("automatic checks keep focus on the same control or move it to the new step's heading", async ({ page }) => {
  failReads = dashboardServed = false;
  await page.clock.install();
  currentView = "preparing";
  await page.goto(`${origin}/setup`);
  const announcement = page.locator("#status-announcement");
  const help = page.locator("summary", { hasText: "Need help or stepping away?" });
  // A check that changes only the step's details keeps focus where it was.
  const originalPreparing = views.preparing;
  views.preparing = Buffer.from(originalPreparing.toString().replace(
    "MAR is preparing the App configuration in your AWS account.",
    "AWS is checking the GitHub App configuration.",
  ));
  await help.focus();
  await page.clock.fastForward(5001);
  await expect(page.locator(".description")).toContainText("AWS is checking the GitHub App configuration.");
  await expect(help).toBeFocused();
  await expect(announcement).toHaveText("");
  views.preparing = originalPreparing;
  // A mouse-requested check (Safari leaves focus on the page) focuses the new step's heading.
  await help.evaluate((element) => element.blur());
  currentView = "ready";
  await page.locator("#refresh-status").dispatchEvent("click");
  const ready = page.getByRole("heading", { name: "Create your GitHub App.", exact: true });
  await expect(ready).toBeFocused();
  // A later automatic change moves that focus to the next heading.
  currentView = "request-mismatch";
  await page.clock.fastForward(5001);
  const attention = page.getByRole("heading", { name: "Setup needs attention", exact: true });
  await expect(attention).toBeFocused();
  await expect(announcement).toHaveText("");
  currentView = "initial";
});

test("optional icon downloads the real image and opens this App’s settings while preserving setup", async ({ page }) => {
  currentView = "github-ready";
  failReads = dashboardServed = false;
  const setupURL = `${origin}/github/setup?state=${"a".repeat(43)}&flow=browser`;
  await page.goto(setupURL);
  const downloaded = page.waitForEvent("download");
  await page.getByRole("link", { name: "Download the MAR icon", exact: true }).click();
  const download = await downloaded;
  expect(await download.failure()).toBeNull();
  expect(download.suggestedFilename()).toBe("mar-reviewer-icon.png");
  expect(readFileSync(await download.path())).toEqual(readFileSync(join(root, "internal/branding/assets/github-app-logo.png")));
  const settingsURL = "https://github.com/organizations/conn-castle/settings/apps/mar-test";
  await page.context().route(settingsURL, route => route.fulfill({ contentType: "text/html", body: "<h1>GitHub App settings</h1>" }));
  const opened = page.waitForEvent("popup");
  await page.getByRole("link", { name: "Open your GitHub App’s settings ↗", exact: true }).click();
  const settings = await opened;
  await expect(settings).toHaveURL(settingsURL);
  await settings.close();
  await expect(page).toHaveURL(setupURL);
  await page.reload();
  await expect(page.getByRole("heading", { name: "Add MAR’s icon to your reviews." })).toBeVisible();
  await expect(page.getByText("Step 2 of 3 · Connect GitHub", { exact: true })).toBeVisible();
  await expect(page.getByRole("list", { name: "Installation progress" }).getByRole("listitem")).toHaveCount(3);
});

test("optional icon can be skipped on mobile without JavaScript", async ({ browser }) => {
  currentView = "github-ready";
  failReads = dashboardServed = false;
  const context = await browser.newContext({ javaScriptEnabled: false, viewport: { width: 390, height: 900 } });
  try {
    const page = await context.newPage();
    const errors = [];
    page.on("pageerror", error => errors.push(error.message));
    await page.goto(`${origin}/github/setup?state=${"a".repeat(43)}&flow=browser`);
    await expect(page.getByRole("heading", { name: "Add MAR’s icon to your reviews." })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth)).toBe(false);
    const nextURL = "https://github.com/apps/mar-test/installations/new";
    await page.route(nextURL, route => route.fulfill({ contentType: "text/html", body: "<h1>Choose repositories on GitHub</h1>" }));
    await page.getByRole("link", { name: "Skip for now →", exact: true }).click();
    await expect(page).toHaveURL(nextURL);
    await expect(page.getByRole("heading", { name: "Choose repositories on GitHub" })).toBeVisible();
    expect(context.pages()).toHaveLength(1);
    expect(errors).toEqual([]);
  } finally {
    await context.close();
  }
});

test("a stopped AWS worker hands credential waiting to the installation status on an automatic check", async ({
  page,
}) => {
  currentView = "github-waiting";
  failReads = dashboardServed = false;
  await page.clock.install();
  await page.goto(
    `${origin}/github/setup?state=${"a".repeat(43)}&flow=browser`,
  );
  await expect(page.locator(".spinner")).toBeVisible();
  currentView = "github-stopped";
  await page.clock.fastForward(5001);
  await expect(page).toHaveURL(`${origin}/setup`);
  await expect(
    page.getByRole("heading", { name: "Setup needs attention" }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Resume GitHub setup", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: /Create GitHub App/ }),
  ).toHaveCount(0);
  expect(page.context().pages()).toHaveLength(1);
});
