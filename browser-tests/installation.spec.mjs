import { test, expect } from "@playwright/test";
import { spawnSync } from "node:child_process";
import { createServer } from "node:http";
import { mkdirSync, mkdtempSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
const root = resolve(import.meta.dirname, "..");
let server,
  origin,
  views,
  script,
  styles,
  currentView = "initial",
  failReads = false,
  dashboardServed = false,
  submittedOrigin;
test.beforeAll(async () => {
  mkdirSync(join(root, ".agent-layer/tmp"), { recursive: true });
  const dir = mkdtempSync(join(root, ".agent-layer/tmp/installation-browser-"));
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
  ])
    views[name] = readFileSync(join(dir, "browser-setup-" + name + ".html"));
  script = readFileSync(join(dir, "browser-setup.js"));
  styles = readFileSync(join(dir, "setup.css"));
  server = createServer((request, response) => {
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
    response.writeHead(currentView === "unavailable" ? 503 : 200, {
      ...headers,
      "Content-Type": "text/html; charset=utf-8",
    });
    response.end(views[currentView]);
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  if (server) await new Promise((done) => server.close(done));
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
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      await expect(page.locator("#last-checked")).toContainText("Checked");
      await expect(page.locator("#last-checked")).not.toContainText(
        "Could not",
      );
      expect(await documentTop(page.locator(".help"))).toBe(initialLayout);
      currentView = "ready";
      await page
        .getByRole("link", { name: "↻ Refresh status", exact: true })
        .click();
      // GitHub opens in its own tab; this page keeps following progress.
      const install = page.getByRole("link", {
        name: "Install GitHub App ↗",
        exact: true,
      });
      await expect(install).toHaveAttribute("target", "_blank");
      await expect(install).toHaveAttribute("href", /^\/github\/setup\?state=/);
      // A status change keeps keyboard focus on the control that was used.
      await expect(page.locator("#refresh-status")).toBeFocused();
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
      await expect(install).toHaveCount(0);
      currentView = "initial";
    },
  );

test("final setup keeps following AWS after the full function replaces bootstrap and waits for Open your MAR", async ({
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
    name: "Your AWS installation is ready.",
    exact: true,
  });
  const refresh = page.getByRole("link", {
    name: "↻ Refresh status",
    exact: true,
  });
  await expect(heading).toBeVisible();
  await expect(page.getByText("Creating resources for reviews")).toBeVisible();
  await expect(page.locator("#last-checked")).toHaveText(
    "Progress updates automatically",
  );
  await expect(
    page.getByRole("link", { name: /Continue|Open your MAR/ }),
  ).toHaveCount(0);
  // The full function now serves the same page while AWS keeps working.
  currentView = "final-completing";
  await refresh.click();
  await expect(page.locator("#last-checked")).toContainText("Checked");
  await expect(heading).toBeVisible();
  await expect(page.getByRole("link", { name: /Open your MAR/ })).toHaveCount(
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
    page.getByRole("link", { name: "Open your MAR →", exact: true }),
  ).toHaveAttribute("href", "/");
  await page.waitForTimeout(6000);
  expect(new URL(page.url()).pathname).toBe("/setup");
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
    name: "Install your GitHub App.",
    exact: true,
  });
  await expect(ready).toBeVisible({ timeout: 10000 });
  await expect(announcement).toHaveText("Install your GitHub App.");
  await expect(page).toHaveTitle(
    /^Install your GitHub App\. · MAR installation$/,
  );
  await expect(page.locator("body")).toBeFocused();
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
