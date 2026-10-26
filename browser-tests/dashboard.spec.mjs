import { test, expect } from "@playwright/test";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, createWriteStream } from "node:fs";
import { join, resolve } from "node:path";

const root = resolve(import.meta.dirname, "..");
let child, origin, log;
test.beforeAll(async () => {
  mkdirSync(join(root, ".agent-layer/tmp"), { recursive: true });
  const directory = mkdtempSync(
    join(root, ".agent-layer/tmp/dashboard-browser-"),
  );
  log = createWriteStream(join(directory, "server.log"));
  child = spawn(
    "go",
    [
      "test",
      "-tags=browserfixture",
      "./internal/management",
      "-run",
      "^TestWorkspaceBrowserServer$",
      "-count=1",
      "-timeout=5m",
      "-v",
    ],
    {
      cwd: root,
      env: { ...process.env, MAR_WORKSPACE_BROWSER_SERVER: "1" },
      stdio: ["ignore", "pipe", "pipe"],
    },
  );
  origin = await new Promise((done, reject) => {
    let output = "";
    const timer = setTimeout(
      () =>
        reject(
          new Error(
            "Dashboard handler fixture did not start within 45 seconds",
          ),
        ),
      45000,
    );
    child.stdout.on("data", (chunk) => {
      log.write(chunk);
      output = (output + chunk).slice(-10000);
      const match = output.match(
        /WORKSPACE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/,
      );
      if (match) {
        clearTimeout(timer);
        done(match[1]);
      }
    });
    child.stderr.on("data", (chunk) => log.write(chunk));
    child.once("error", (error) => {
      clearTimeout(timer);
      reject(error);
    });
    child.once("exit", (code) => {
      clearTimeout(timer);
      reject(new Error(`Dashboard fixture exited before startup (${code})`));
    });
  });
});
test.afterAll(async () => {
  if (origin) await fetch(origin + "/__fixture__/stop").catch(() => {});
  if (child && child.exitCode === null)
    await new Promise((done) => {
      const timer = setTimeout(() => {
        child.kill("SIGTERM");
        done();
      }, 5000);
      child.once("exit", () => {
        clearTimeout(timer);
        done();
      });
    });
  log?.end();
});
async function open(page, hash = "") {
  await page.goto(origin + "/__fixture__/session");
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  if (hash) await page.goto(origin + "/#" + hash);
}
async function snapshot(page) {
  return page.evaluate(async () => {
    const response = await fetch("/api/workspace");
    if (!response.ok) throw new Error(`Workspace returned ${response.status}`);
    return response.json();
  });
}

for (const width of [1280, 390])
  test(`application arrival and AWS identity remain clear at ${width}px`, async ({
    page,
  }) => {
    const errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    page.on("console", (message) => {
      if (message.type() === "error") errors.push(message.text());
    });
    await page.setViewportSize({ width, height: 900 });
    await open(page);
    if (width < 600)
      await page.getByRole("button", { name: "Toggle navigation" }).click();
    const navigation = page.getByRole("navigation", {
      name: "Main navigation",
    });
    await expect(navigation.getByRole("link")).toHaveCount(4);
    await expect(
      navigation.getByRole("link", { name: "Installation", exact: true }),
    ).toHaveCount(0);
    await page
      .getByRole("button", { name: /Your AWS account 123456789012/ })
      .click();
    await expect(
      page.getByRole("heading", { name: "Installation", exact: true }),
    ).toBeVisible();
    if (width < 600) {
      await expect(
        page.getByRole("button", { name: "Toggle navigation" }),
      ).toHaveAttribute("aria-expanded", "false");
      await expect(page.locator(".app-shell")).not.toHaveClass(/nav-open/);
    }
    await expect(
      page.getByRole("heading", { name: "Installation complete", exact: true }),
    ).toBeVisible();
    await expect(
      page.getByRole("heading", { name: "Ready for reviews", exact: true }),
    ).toBeVisible();
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    expect(errors).toEqual([]);
  });

test("review settings save through the authenticated handler and retain custom models", async ({
  page,
}) => {
  await open(page, "review-settings");
  await page
    .getByRole("textbox", { name: "codex reviewer name", exact: true })
    .fill("Security pass");
  await page
    .getByRole("combobox", { name: "Security pass model", exact: true })
    .click();
  await page.getByRole("option", { name: /Custom model ID/ }).click();
  await page
    .getByRole("textbox", {
      name: "Security pass model custom ID",
      exact: true,
    })
    .fill("future-codex-test-model");
  await page
    .getByRole("button", { name: "Save defaults", exact: true })
    .click();
  await expect(page.getByRole("status")).toHaveText("Settings saved");
  const saved = await snapshot(page);
  expect(saved.defaults.reviewers[0]).toMatchObject({
    id: "codex",
    label: "Security pass",
    model: "future-codex-test-model",
  });
  await page.reload();
  await expect(
    page.getByRole("textbox", {
      name: "Security pass reviewer name",
      exact: true,
    }),
  ).toHaveValue("Security pass");
  await expect(
    page.getByRole("combobox", { name: "Security pass model", exact: true }),
  ).toHaveText("future-codex-test-model");
});

test("model refresh preserves reviewer drafts and supplies the refreshed choices", async ({
  page,
}) => {
  await open(page, "review-settings");
  const label = (await snapshot(page)).defaults.reviewers[0].label;
  await page
    .getByRole("textbox", { name: `${label} reviewer name`, exact: true })
    .fill("Unsaved security draft");
  await page
    .getByRole("button", { name: "Refresh models", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "Check refresh status", exact: true }),
  ).toBeVisible();
  expect(
    (await fetch(origin + "/__fixture__/catalog/complete", { method: "POST" }))
      .status,
  ).toBe(204);
  await expect(
    page.getByRole("button", { name: "Refresh models", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("textbox", {
      name: "Unsaved security draft reviewer name",
      exact: true,
    }),
  ).toHaveValue("Unsaved security draft");
  await page
    .getByRole("combobox", {
      name: "Unsaved security draft model",
      exact: true,
    })
    .click();
  await expect(
    page.getByRole("option", { name: "fresh-codex-model", exact: true }),
  ).toBeVisible();
  await page.keyboard.press("Escape");
  await page
    .getByRole("button", { name: "Discard changes", exact: true })
    .click();
});

test("repository blocks inherit independently and reset through the real settings store", async ({
  page,
}) => {
  await open(page, "repositories/acme/widget");
  const reviewers = page.getByRole("checkbox", {
    name: "Use installation defaults for reviewers",
    exact: true,
  });
  const normalization = page.getByRole("checkbox", {
    name: "Use installation defaults for normalization",
    exact: true,
  });
  await expect(reviewers).toBeChecked();
  await expect(normalization).toBeChecked();
  await reviewers.uncheck();
  await page
    .getByRole("textbox", {
      name: `${(await snapshot(page)).defaults.reviewers[0].label} reviewer name`,
      exact: true,
    })
    .fill("Repository security");
  await page
    .getByRole("button", { name: "Save repository settings", exact: true })
    .click();
  await expect(page.getByRole("status")).toHaveText("Settings saved");
  let state = await snapshot(page);
  expect(state.repositories[0].overrides.reviewers[0].label).toBe(
    "Repository security",
  );
  expect(state.repositories[0].overrides.normalize).toBeUndefined();
  await reviewers.check();
  await page
    .getByRole("button", { name: "Save repository settings", exact: true })
    .click();
  await expect(page.getByRole("status")).toHaveText("Settings saved");
  state = await snapshot(page);
  expect(state.repositories[0].overrides).toEqual({});
});

test("disconnect warns about active work and reports completion before reconnect is offered", async ({
  page,
}) => {
  await open(page, "connections");
  const codex = page
    .getByRole("row")
    .filter({ has: page.getByText("Codex", { exact: true }) });
  page.once("dialog", async (dialog) => {
    expect(dialog.message()).toContain("interrupt active reviews");
    await dialog.dismiss();
  });
  await codex
    .getByRole("button", { name: "Disconnect Codex", exact: true })
    .click();
  await expect(codex).toContainText("Connected");
  page.once("dialog", (dialog) => dialog.accept());
  await codex
    .getByRole("button", { name: "Disconnect Codex", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Disconnecting", exact: true }),
  ).toBeVisible();
  await expect(
    codex.getByRole("button", { name: "Connect Codex", exact: true }),
  ).toHaveText(/View status/);
  expect(
    (await snapshot(page)).connections.find(
      (connection) => connection.provider === "Codex",
    ).connected,
  ).toBe(false);
  expect(
    (await fetch(origin + "/__fixture__/complete/codex", { method: "POST" }))
      .status,
  ).toBe(204);
  await expect(
    page.getByRole("heading", { name: "Disconnected", exact: true }),
  ).toBeVisible();
  await expect(
    codex.getByRole("button", { name: "Connect Codex", exact: true }),
  ).toHaveText(/Connect account/);
});

test("a failed reconnect still offers removal of the saved credentials", async ({
  page,
}) => {
  await open(page, "connections");
  const grok = page
    .getByRole("row")
    .filter({ has: page.getByText("Grok", { exact: true }) });
  await grok
    .getByRole("button", { name: "Reconnect Grok", exact: true })
    .click();
  await expect(
    grok.getByRole("button", { name: "Connect Grok", exact: true }),
  ).toHaveText(/View status/);
  await expect(
    grok.getByRole("button", { name: "Disconnect Grok", exact: true }),
  ).toHaveCount(0);
  expect(
    (await fetch(origin + "/__fixture__/fail/grok", { method: "POST" })).status,
  ).toBe(204);
  await expect(grok).toContainText("Connection task failed");
  await expect(
    grok.getByRole("button", { name: "Connect Grok", exact: true }),
  ).toHaveText(/Connect account/);
  page.once("dialog", (dialog) => dialog.accept());
  await grok
    .getByRole("button", { name: "Disconnect Grok", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Disconnecting", exact: true }),
  ).toBeVisible();
});

test("pull picker reports an unconfigured start without claiming a review was launched", async ({
  page,
}) => {
  await open(page);
  await page
    .getByRole("button", { name: "Review a pull request", exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("radio", { name: /Fix session expiry/ }).check();
  await dialog
    .getByRole("button", { name: "Start review", exact: true })
    .click();
  await expect(dialog.getByRole("alert")).toContainText(
    "Review initiation is unavailable",
  );
  await expect(
    dialog.getByRole("radio", { name: /Fix session expiry/ }),
  ).toBeChecked();
});

test("workspace API fallback failure keeps recovery and sign-out available", async ({
  page,
}) => {
  // The server omits initial data when it cannot build a complete snapshot.
  // Emulate that supported response so the client exercises its API fallback.
  await page.route(origin + "/", async (route) => {
    const response = await route.fetch();
    const body = (await response.text()).replace(
      /<script\b(?=[^>]*id="workspace-bootstrap")[^>]*>[\s\S]*?<\/script>/,
      "",
    );
    await route.fulfill({ response, body });
  });
  await page.route("**/api/workspace", (route) =>
    route.fulfill({
      status: 503,
      json: { message: "Saved workspace storage is unavailable." },
    }),
  );
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/");
  await expect(
    page.getByRole("heading", { name: "Your workspace could not be loaded" }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toContainText(
    "Saved workspace storage is unavailable",
  );
  await expect(
    page.getByRole("button", { name: "Reload workspace" }),
  ).toBeEnabled();
  await expect(
    page.getByRole("link", { name: "Open saved review settings" }),
  ).toHaveAttribute("href", "/settings");
  await expect(
    page.getByRole("button", { name: "Sign out", exact: true }),
  ).toBeEnabled();
});

test("initial workspace data avoids a duplicate fetch while later navigation refreshes it", async ({
  page,
}) => {
  let reads = 0;
  await page.route("**/api/workspace", (route) => {
    reads++;
    return route.continue();
  });
  await open(page);
  expect(reads).toBe(0);
  await page
    .getByRole("link", { name: "Review settings", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "Save defaults", exact: true }),
  ).toBeVisible();
  await expect.poll(() => reads).toBe(1);
});

test("invalid embedded workspace data fails visibly and retains recovery", async ({
  page,
}) => {
  await page.route(origin + "/", async (route) => {
    const response = await route.fetch();
    const body = (await response.text()).replace(
      /(<script\b(?=[^>]*id="workspace-bootstrap")[^>]*>)[\s\S]*?(<\/script>)/,
      "$1null$2",
    );
    await route.fulfill({ response, body });
  });
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/");
  await expect(
    page.getByRole("heading", { name: "Your workspace could not be loaded" }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toContainText(
    "initial workspace data could not be read",
  );
  await expect(
    page.getByRole("button", { name: "Sign out", exact: true }),
  ).toBeEnabled();
});

test("partial active status never appears as a zero running count", async ({
  page,
}) => {
  const completed = reviewRow(
    "0000000000000010",
    "Verified completed review",
    "complete",
    1,
  );
  await page.route("**/api/workspace/reviews?**", (route) =>
    route.fulfill({
      json: {
        reviews: [completed],
        nextCursor: "",
        activeIncomplete: true,
        message: "Active review status is unavailable. Retry shortly.",
      },
    }),
  );
  await open(page);
  await expect(
    page
      .getByRole("table")
      .getByRole("button", { name: completed.title, exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Active review status is unavailable. Retry shortly.", {
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    page
      .getByRole("navigation", { name: "Main navigation" })
      .locator(".nav-count"),
  ).toHaveCount(0);
});

test("an unreadable empty result shows a failure and can be retried", async ({
  page,
}) => {
  let incomplete = true;
  await page.route("**/api/workspace/reviews?**", (route) =>
    route.fulfill({
      json: {
        reviews: [],
        nextCursor: "",
        activeIncomplete: incomplete,
        message: incomplete ? "Active status could not be read." : "",
      },
    }),
  );
  await open(page);
  await expect(
    page.getByRole("heading", {
      name: "Review results unavailable",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("heading", { name: "No matching reviews", exact: true }),
  ).toHaveCount(0);
  incomplete = false;
  await page
    .getByRole("button", { name: "Retry loading reviews", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "No matching reviews", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Retry loading reviews", exact: true }),
  ).toHaveCount(0);
});

test("the authenticated basic management forms remain usable without JavaScript", async ({
  browser,
}) => {
  const context = await browser.newContext({ javaScriptEnabled: false });
  try {
    const page = await context.newPage();
    await page.goto(origin + "/__fixture__/session");
    await expect(
      page.getByRole("heading", { name: "Your workspace", exact: true }),
    ).toBeVisible();
    await expect(
      page.getByRole("heading", { name: "Loading your workspace…" }),
    ).toBeHidden();
    await expect(
      page.getByRole("button", { name: "Sign out", exact: true }),
    ).toBeEnabled();
  } finally {
    await context.close();
  }
});

test("reviewers can be selected and added using only the keyboard", async ({
  page,
}) => {
  await open(page, "review-settings");
  const reviewers = page.getByRole("textbox", { name: / reviewer name$/ });
  const count = await reviewers.count();
  const add = page.getByRole("combobox", {
    name: "Add reviewers",
    exact: true,
  });
  await add.focus();
  await page.keyboard.press("Enter");
  await page.keyboard.press("Space");
  await page.keyboard.press("Tab");
  const confirm = page.getByRole("button", {
    name: "Add 1 reviewer",
    exact: true,
  });
  await expect(confirm).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(add).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(confirm).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(reviewers).toHaveCount(count + 1);
  await expect(add).toBeFocused();
  await page
    .getByRole("button", { name: "Discard changes", exact: true })
    .click();
});

async function changeSavedDefaults(page, label) {
  return page.evaluate(async (nextLabel) => {
    const state = await (await fetch("/api/workspace")).json();
    state.defaults.reviewers[0].label = nextLabel;
    const response = await fetch("/api/workspace/settings", {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        csrf: state.csrf,
        revision: String(state.revision),
        repository: "",
        config: JSON.stringify(state.defaults),
      }),
    });
    if (!response.ok)
      throw new Error(`External settings save failed (${response.status})`);
    return response.json();
  }, label);
}

test("a clean editor adopts refreshed saved settings and their revision", async ({
  page,
}) => {
  await open(page);
  await changeSavedDefaults(page, "Updated by another administrator");
  await page
    .getByRole("link", { name: "Review settings", exact: true })
    .click();
  const name = page.getByRole("textbox", {
    name: "Updated by another administrator reviewer name",
    exact: true,
  });
  await expect(name).toHaveValue("Updated by another administrator");
  await name.fill("Saved with current revision");
  await page
    .getByRole("button", { name: "Save defaults", exact: true })
    .click();
  await expect(page.getByRole("status")).toHaveText("Settings saved");
  expect((await snapshot(page)).defaults.reviewers[0].label).toBe(
    "Saved with current revision",
  );
});

test("workspace refresh preserves an edited draft and detects a genuine conflict", async ({
  page,
}) => {
  await open(page);
  const original = (await snapshot(page)).defaults.reviewers[0].label;
  await changeSavedDefaults(page, "Concurrent saved reviewer");
  let release;
  const gate = new Promise((done) => {
    release = done;
  });
  await page.route("**/api/workspace", async (route) => {
    const response = await route.fetch();
    await gate;
    await route.fulfill({ response });
  });
  await page
    .getByRole("link", { name: "Review settings", exact: true })
    .click();
  await page
    .getByRole("textbox", { name: `${original} reviewer name`, exact: true })
    .fill("Local unsaved draft");
  release();
  await expect(
    page.getByRole("textbox", {
      name: "Local unsaved draft reviewer name",
      exact: true,
    }),
  ).toHaveValue("Local unsaved draft");
  await page
    .getByRole("button", { name: "Save defaults", exact: true })
    .click();
  await expect(page.getByRole("alert")).toContainText("changed");
  expect((await snapshot(page)).defaults.reviewers[0].label).toBe(
    "Concurrent saved reviewer",
  );
});

function reviewRow(id, title, state, hoursAgo) {
  return {
    id,
    title,
    state,
    number: parseInt(id, 16),
    repo: "acme/widget",
    branch: "feature",
    author: "contributor",
    findings: state === "complete" ? 0 : null,
    startedAt: new Date(Date.now() - hoursAgo * 3600000).toISOString(),
    duration: "1m",
    agents: ["Codex"],
    commit: "",
    progress: "Review workflow running",
    githubURL: "https://github.com/acme/widget/pull/7/checks",
    configuration: "Frozen run configuration",
  };
}

test("pagination preserves time order and refreshes finished reviews beyond the first page", async ({
  page,
}) => {
  await page.clock.install();
  const newest = reviewRow(
    "0000000000000001",
    "Newest complete",
    "complete",
    1,
  );
  const middle = reviewRow(
    "0000000000000002",
    "Middle complete",
    "complete",
    2,
  );
  const oldest = reviewRow(
    "0000000000000003",
    "Long-running review",
    "running",
    4,
  );
  let finished = false;
  let detailReads = 0;
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith(oldest.id)) {
      detailReads++;
      return route.fulfill({
        json: {
          review: { ...oldest, state: "complete", findings: 0 },
          agents: [],
          findings: [],
          message: "",
        },
      });
    }
    return route.fulfill({
      json: {
        reviews: url.searchParams.get("cursor")
          ? [middle]
          : finished
            ? [newest]
            : [newest, oldest],
        nextCursor: url.searchParams.get("cursor") ? "" : "older",
        message: "",
      },
    });
  });
  await open(page);
  const table = page.getByRole("table");
  await expect(
    table.getByRole("button", { name: oldest.title, exact: true }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Load more reviews", exact: true })
    .click();
  await expect(table.locator(".review-title")).toHaveText([
    newest.title,
    middle.title,
    oldest.title,
  ]);
  finished = true;
  await page.clock.fastForward(15001);
  await expect(
    table.getByRole("row").filter({
      has: page.getByRole("button", { name: oldest.title, exact: true }),
    }),
  ).toContainText("Complete");
  await expect(table.locator(".review-title")).toHaveText([
    newest.title,
    middle.title,
    oldest.title,
  ]);
  expect(detailReads).toBe(1);
  await table.getByRole("button", { name: oldest.title, exact: true }).click();
  const detail = page.getByRole("dialog");
  await expect(
    detail.getByText("Commit not available yet", { exact: true }),
  ).toBeVisible();
  await expect(detail.locator(".commit-line code")).toHaveCount(0);
});

test("failed pagination does not stop polling or hide newly arriving reviews", async ({
  page,
}) => {
  await page.clock.install();
  const running = reviewRow(
    "0000000000000004",
    "Running before pagination",
    "running",
    1,
  );
  const arrived = reviewRow(
    "0000000000000005",
    "Newly arrived review",
    "running",
    0,
  );
  let refresh = false;
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    if (new URL(route.request().url()).searchParams.get("cursor"))
      return route.fulfill({
        status: 503,
        json: { message: "History page unavailable" },
      });
    reads++;
    return route.fulfill({
      json: {
        reviews: refresh ? [arrived, running] : [running],
        nextCursor: "older",
        message: "",
      },
    });
  });
  await open(page);
  await expect(
    page
      .getByRole("table")
      .getByRole("button", { name: running.title, exact: true }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Load more reviews", exact: true })
    .click();
  await expect(page.getByRole("alert")).toContainText(
    "History page unavailable",
  );
  refresh = true;
  await page.clock.fastForward(15001);
  await expect(
    page
      .getByRole("table")
      .getByRole("button", { name: arrived.title, exact: true }),
  ).toBeVisible();
  expect(reads).toBeGreaterThan(1);
});

test("retained status refresh is bounded and recovers after a partial failure", async ({
  page,
}) => {
  await page.clock.install();
  const newest = reviewRow(
    "0000000000000009",
    "Most recent complete",
    "complete",
    1,
  );
  const older = reviewRow("000000000000000f", "Loaded history", "complete", 2);
  const running = Array.from({ length: 5 }, (_, i) =>
    reviewRow(
      (10 + i).toString(16).padStart(16, "0"),
      `Retained review ${i + 1}`,
      "running",
      4 + i,
    ),
  );
  let finished = false;
  const detailReads = [];
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    const review = running.find((row) => url.pathname.endsWith(row.id));
    if (review) {
      detailReads.push(review.id);
      if (detailReads.length === 1)
        return route.fulfill({
          status: 503,
          json: { message: "Retained status temporarily unavailable" },
        });
      return route.fulfill({
        json: {
          review: { ...review, state: "complete", findings: 0 },
          agents: [],
          findings: [],
          message: "",
        },
      });
    }
    return route.fulfill({
      json: {
        reviews: url.searchParams.get("cursor")
          ? [older]
          : finished
            ? [newest]
            : [newest, ...running],
        nextCursor: url.searchParams.get("cursor") ? "" : "older",
        message: "",
      },
    });
  });
  await open(page);
  const table = page.getByRole("table");
  await expect(table.locator(".review-title")).toHaveCount(6);
  await page
    .getByRole("button", { name: "Load more reviews", exact: true })
    .click();
  await expect(table.locator(".review-title")).toHaveCount(7);
  finished = true;
  await page.clock.fastForward(15001);
  await expect(
    page.getByText(/Review #\d+: Retained status temporarily unavailable/),
  ).toBeVisible();
  expect(detailReads).toHaveLength(4);
  await expect(table.locator(".status-running")).toHaveCount(2);
  await page.clock.fastForward(15001);
  await expect(table.locator(".status-running")).toHaveCount(0);
  expect(detailReads).toHaveLength(6);
  await expect(table.locator(".review-title")).toHaveCount(7);
  await expect(
    page.getByText(/Retained status temporarily unavailable/),
  ).toHaveCount(0);
});

test("an empty reviews view discovers newly started work and tabs avoid false counts", async ({
  page,
}) => {
  await page.clock.install();
  let arrived = false;
  const review = reviewRow(
    "0000000000000006",
    "Work arriving in an empty view",
    "running",
    0,
  );
  await page.route("**/api/workspace/reviews?**", (route) =>
    route.fulfill({
      json: {
        reviews: arrived ? [review] : [],
        nextCursor: "",
        message: "",
      },
    }),
  );
  await open(page);
  await expect(
    page.getByRole("heading", {
      name: "No matching reviews",
      exact: true,
    }),
  ).toBeVisible();
  arrived = true;
  await page.clock.fastForward(15001);
  await expect(
    page
      .getByRole("table")
      .getByRole("button", { name: review.title, exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("tab", { name: "Needs attention", exact: true }),
  ).toBeVisible();
});

test("a running review detail keeps polling through a failed check and can be retried", async ({
  page,
}) => {
  await page.clock.install();
  const running = reviewRow("0000000000000011", "Polled review", "running", 1);
  const stopped = reviewRow(
    "0000000000000012",
    "Unreadable review",
    "complete",
    2,
  );
  const details = { [running.id]: 0, [stopped.id]: 0 };
  const failure = {
    status: 503,
    json: {
      error: "review_history_unavailable",
      message: "Review history could not be read. Retry shortly.",
    },
  };
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith(running.id)) {
      const read = ++details[running.id];
      if (read === 2) return route.fulfill(failure);
      return route.fulfill({
        json: {
          review:
            read === 1
              ? running
              : { ...running, state: "complete", findings: 0 },
          agents: [],
          findings: [],
          message: "",
        },
      });
    }
    if (url.pathname.endsWith(stopped.id)) {
      if (++details[stopped.id] === 1) return route.fulfill(failure);
      return route.fulfill({
        json: { review: stopped, agents: [], findings: [], message: "" },
      });
    }
    return route.fulfill({
      json: { reviews: [running, stopped], nextCursor: "", message: "" },
    });
  });
  await open(page);
  const table = page.getByRole("table");
  await table.getByRole("button", { name: running.title, exact: true }).click();
  const detail = page.getByRole("dialog");
  await expect(detail.locator(".detail-meta")).toContainText("In progress");
  // One failed poll keeps the last details and schedules the next check.
  await page.clock.fastForward(15001);
  await expect(detail.getByRole("alert")).toContainText(
    "Review history could not be read",
  );
  await expect(
    detail.getByRole("heading", { name: "Independent reviewers" }),
  ).toBeVisible();
  await page.clock.fastForward(15001);
  await expect(detail.locator(".detail-meta")).toContainText("Completed");
  await expect(detail.getByRole("alert")).toHaveCount(0);
  expect(details[running.id]).toBe(3);
  await detail.getByRole("button", { name: "Close dialog" }).click();
  // A failed first read offers an explicit retry.
  await table.getByRole("button", { name: stopped.title, exact: true }).click();
  await expect(detail.getByRole("alert")).toContainText(
    "Review history could not be read",
  );
  await detail.getByRole("button", { name: "Retry loading review" }).click();
  await expect(detail.getByRole("alert")).toHaveCount(0);
  await expect(
    detail.getByRole("heading", { name: "Independent reviewers" }),
  ).toBeVisible();
  expect(details[stopped.id]).toBe(2);
});
