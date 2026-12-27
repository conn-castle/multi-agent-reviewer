import { test, expect } from "@playwright/test";
import { spawn } from "node:child_process";
import { mkdtempSync, createWriteStream, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const root = resolve(import.meta.dirname, "..");
const accountNumber = "000000000000";
let child, origin, log, directory;
test.beforeAll(async () => {
  directory = mkdtempSync(join(tmpdir(), "dashboard-browser-"));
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
  if (log) await new Promise((done) => log.end(done));
  if (directory) rmSync(directory, { recursive: true, force: true });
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

async function setRepositoryAccess(mode) {
  const response = await fetch(`${origin}/__fixture__/repositories/${mode}`, {
    method: "POST",
  });
  expect(response.status).toBe(204);
}

test("sign-in ignores repeated submissions while showing GitHub progress", async ({
  page,
}) => {
  let posts = 0;
  let release;
  const pending = new Promise((resolve) => {
    release = resolve;
  });
  await page.route("**/auth/login", async (route) => {
    posts++;
    await pending;
    await route.fulfill({
      status: 200,
      contentType: "text/html",
      body: "<h1>GitHub handoff</h1>",
    });
  });
  // The page reports its own state once the held sign-in navigation starts:
  // inspecting that document over the protocol can race the navigation.
  let progress;
  await page.exposeFunction("reportSignInProgress", (state) => {
    progress = state;
  });
  await page.goto(origin + "/");
  await page.evaluate(() => {
    const form = document.querySelector("[data-sign-in-form]");
    // Registered after sign-in.js, so it observes the real submit handler.
    form.addEventListener(
      "submit",
      () =>
        setTimeout(() => {
          const repeats = [];
          const record = (event) => repeats.push(event.defaultPrevented);
          form.addEventListener("submit", record);
          for (let i = 0; i < 10; i++) form.requestSubmit();
          form.removeEventListener("submit", record);
          const button = form.querySelector("button");
          const spinner = form.querySelector(".sign-in-spinner");
          const status = [...document.querySelectorAll('[role="status"]')].find(
            (status) => status.textContent.includes("Connecting to GitHub…"),
          );
          window.reportSignInProgress({
            repeats,
            disabled: button.disabled,
            text: button.textContent,
            spinnerVisible:
              !spinner.hidden && getComputedStyle(spinner).display !== "none",
            announcedOutsideForm: !!status && !form.contains(status),
          });
        }),
      { once: true },
    );
  });
  await page
    .getByRole("button", { name: "Sign in with GitHub", exact: true })
    .click({ noWaitAfter: true });
  await expect.poll(() => progress).toBeDefined();
  expect(progress.repeats).toEqual(Array(10).fill(true));
  expect(progress.disabled).toBe(true);
  expect(progress.text).toContain("Connecting to GitHub…");
  expect(progress.spinnerVisible).toBe(true);
  // The busy form can defer its own label, so progress is announced outside it.
  expect(progress.announcedOutsideForm).toBe(true);
  await expect.poll(() => posts).toBe(1);
  release();
  await expect(
    page.getByRole("heading", { name: "GitHub handoff" }),
  ).toBeVisible();
  expect(posts).toBe(1);
  await page.goBack();
  await expect(
    page.getByRole("button", { name: "Sign in with GitHub", exact: true }),
  ).toBeEnabled();
  await expect(
    page.getByRole("status").filter({ hasText: "Connecting to GitHub…" }),
  ).toHaveCount(0);
});

test("sign-in stays disabled while a slow GitHub handoff is still pending", async ({
  page,
}) => {
  test.setTimeout(90000);
  let posts = 0;
  // The real POST stays unanswered for longer than any recovery delay.
  await page.route("**/auth/login", () => {
    posts++;
  });
  let pending;
  await page.exposeFunction("reportPendingSignIn", (state) => {
    pending = state;
  });
  await page.goto(origin + "/");
  // The held document reports its own state; it is not inspected over the
  // protocol while its navigation is pending.
  await page.evaluate(() => {
    const form = document.querySelector("[data-sign-in-form]");
    form.addEventListener(
      "submit",
      () =>
        setTimeout(() => {
          const button = form.querySelector("button");
          window.reportPendingSignIn({
            disabled: button.disabled,
            text: button.textContent,
            recoveryVisible:
              document.querySelector("[data-sign-in-recovery]")?.hidden ===
              false,
          });
        }, 36000),
      { once: true },
    );
  });
  await page
    .getByRole("button", { name: "Sign in with GitHub", exact: true })
    .click({ noWaitAfter: true });
  await expect.poll(() => pending, { timeout: 60000 }).toBeDefined();
  expect(pending.disabled).toBe(true);
  expect(pending.text).toContain("Connecting to GitHub…");
  expect(pending.recoveryVisible).toBe(true);
  expect(posts).toBe(1);
  // Leave the POST held: unrouting would send it and wait for its navigation.
});

test("a stopped sign-in handoff recovers through an explicit page reload", async ({
  page,
}) => {
  await page.clock.install();
  let posts = 0;
  await page.route("**/auth/login", (route) => {
    posts++;
    // An aborted navigation, like pressing Stop, leaves the sign-in page open.
    return route.abort("aborted");
  });
  await page.goto(origin + "/");
  const button = page.locator("[data-sign-in-form] button");
  const recovery = page.getByRole("link", { name: "Reload this page" });
  await expect(recovery).toBeHidden();
  await button.click();
  await expect.poll(() => posts).toBe(1);
  // The page never re-enables the request on its own.
  await page.clock.runFor(60000);
  await expect(button).toBeDisabled();
  await expect(button).toContainText("Connecting to GitHub…");
  await expect(recovery).toBeVisible();
  // Screen readers hear that recovery is available, outside the busy form.
  await expect(
    page
      .getByRole("status")
      .filter({ hasText: "Still connecting? Reload this page to try again." }),
  ).toHaveCount(1);
  await expect(page.locator("[data-sign-in-form] [role=status]")).toHaveCount(
    0,
  );
  const reload = page.waitForRequest(
    (request) => request.url() === origin + "/" && request.method() === "GET",
  );
  await recovery.click();
  await reload;
  await expect(button).toBeEnabled();
  await expect(button).toContainText("Sign in with GitHub");
  await expect(recovery).toBeHidden();
  await expect(
    page.getByRole("status").filter({ hasText: "Connecting to GitHub…" }),
  ).toHaveCount(0);
  await button.click();
  await expect.poll(() => posts).toBe(2);
});

test("cold review history stays loading and recovers automatically", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      reads <= 3
        ? {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          }
        : {
            json: {
              reviews: [
                reviewRow(
                  "0000000000000019",
                  "Recovered review history",
                  "complete",
                  1,
                ),
              ],
              nextCursor: "",
              message: "",
            },
          },
    );
  });
  await open(page);
  await expect.poll(() => reads).toBe(1);
  await expect(
    page.getByRole("progressbar", {
      name: "Estimated infrastructure startup progress",
    }),
  ).toBeVisible();
  for (let read = 2; read <= 4; read++) {
    await page.clock.runFor(5000);
    await expect.poll(() => reads).toBe(read);
    await expect(page.getByRole("alert")).toHaveCount(0);
  }
  await expect(
    page.getByText("Recovered review history", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Loading your reviews…", { exact: true }),
  ).toHaveCount(0);
});

test("infrastructure startup explains costs and slows its estimate until ready", async ({
  page,
}) => {
  await page.clock.install();
  let ready = false;
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      ready
        ? {
            json: {
              reviews: [
                reviewRow(
                  "000000000000001c",
                  "Infrastructure is ready",
                  "complete",
                  1,
                ),
              ],
              nextCursor: "",
              message: "",
            },
          }
        : {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          },
    );
  });
  await open(page);
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await expect(bar).toBeVisible();
  await expect(
    page.getByText(/minimize ongoing costs by pausing idle infrastructure/),
  ).toBeVisible();
  await expect(
    page.getByRole("status").filter({ hasText: "Usually about 15 seconds" }),
  ).toBeVisible();
  const values = [];
  for (let read = 2; read <= 7; read++) {
    await page.clock.runFor(5000);
    await expect.poll(() => reads).toBe(read);
    values.push(Number(await bar.getAttribute("aria-valuenow")));
    await expect(page.getByRole("alert")).toHaveCount(0);
  }
  expect(values[0]).toBeGreaterThan(0);
  expect(values[2] - values[1]).toBeLessThan(values[1] - values[0]);
  expect(values[3] - values[2]).toBeLessThan(values[2] - values[1]);
  expect(values.every((value) => value < 100)).toBe(true);
  await expect(
    page.getByRole("status").filter({ hasText: "Taking a little longer" }),
  ).toBeVisible();
  ready = true;
  await page.clock.runFor(5000);
  await expect(
    page.getByText("Infrastructure is ready", { exact: true }),
  ).toBeVisible();
  await expect(bar).toHaveCount(0);
});

test("startup progress clears as soon as infrastructure is ready", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      reads === 1
        ? {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          }
        : {
            json: {
              reviews: [
                reviewRow("000000000000001d", "Quick startup", "complete", 1),
              ],
              nextCursor: "",
              message: "",
            },
          },
    );
  });
  await open(page);
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await expect(bar).toBeVisible();
  await page.clock.runFor(5000);
  await expect(page.getByText("Quick startup", { exact: true })).toBeVisible();
  await expect(bar).toHaveCount(0);
});

test("changing a history filter cancels its pending resume retries", async ({
  page,
}) => {
  await page.clock.install();
  let oldReads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    const query = new URL(route.request().url()).searchParams;
    if (!query.get("search")) {
      oldReads++;
      return route.fulfill({
        status: 503,
        json: {
          error: "review_history_loading",
          message: "Loading your reviews…",
        },
      });
    }
    return route.fulfill({
      json: {
        reviews: [
          reviewRow("000000000000001a", "New filter result", "complete", 1),
        ],
        nextCursor: "",
        message: "",
      },
    });
  });
  await open(page);
  await expect.poll(() => oldReads).toBe(1);
  await page.getByRole("textbox", { name: "Search reviews" }).fill("new");
  // The cancelled load stays in its loading state until the search starts.
  await expect(
    page.getByRole("progressbar", {
      name: "Estimated infrastructure startup progress",
    }),
  ).toBeVisible();
  await expect(
    page.getByText("No matching reviews", { exact: true }),
  ).toHaveCount(0);
  await page.clock.runFor(250);
  await expect(
    page.getByText("New filter result", { exact: true }),
  ).toBeVisible();
  await page.clock.runFor(10000);
  expect(oldReads).toBe(1);
  await expect(page.getByRole("alert")).toHaveCount(0);
});

test("a manual history retry stops when a new filter supersedes it", async ({
  page,
}) => {
  await page.clock.install();
  let oldReads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    const query = new URL(route.request().url()).searchParams;
    if (!query.get("search")) {
      oldReads++;
      return route.fulfill({
        status: 503,
        json:
          oldReads === 1
            ? {
                error: "review_history_unavailable",
                message: "Review history could not be read. Retry shortly.",
              }
            : {
                error: "review_history_loading",
                message: "Loading your reviews…",
              },
      });
    }
    return route.fulfill({
      json: {
        reviews: [
          reviewRow("000000000000001b", "New filter result", "complete", 1),
        ],
        nextCursor: "",
        message: "",
      },
    });
  });
  await open(page);
  // A failure other than a resume is shown at once and is not retried.
  await expect(page.getByRole("alert")).toContainText(
    "Review history could not be read. Retry shortly.",
  );
  await page.clock.runFor(10000);
  expect(oldReads).toBe(1);
  await page
    .getByRole("alert")
    .getByRole("button", { name: "Retry loading reviews", exact: true })
    .click();
  await expect.poll(() => oldReads).toBe(2);
  await page.getByRole("textbox", { name: "Search reviews" }).fill("new");
  await page.clock.runFor(250);
  await expect(
    page.getByText("New filter result", { exact: true }),
  ).toBeVisible();
  await page.clock.runFor(10000);
  expect(oldReads).toBe(2);
  // The cancelled retry's deadline must not surface over the new results.
  await page.clock.runFor(60000);
  expect(oldReads).toBe(2);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(
    page.getByText("New filter result", { exact: true }),
  ).toBeVisible();
});

test("a stalled history retry stops at the loading deadline", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    // Later reads never answer, like a request stuck behind a cold database.
    if (reads > 1) return;
    return route.fulfill({
      status: 503,
      json: {
        error: "review_history_loading",
        message: "Loading your reviews…",
      },
    });
  });
  await open(page);
  await expect.poll(() => reads).toBe(1);
  await page.clock.runFor(5000);
  await expect.poll(() => reads).toBe(2);
  await page.clock.runFor(54000);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await page.clock.runFor(1000);
  await expect(page.getByRole("alert")).toContainText(
    "Your reviews are taking longer to load. Please try again.",
  );
  await expect(
    page.getByText("Loading your reviews…", { exact: true }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("progressbar", {
      name: "Estimated infrastructure startup progress",
    }),
  ).toHaveCount(0);
  expect(reads).toBe(2);
  await page.unrouteAll({ behavior: "ignoreErrors" });
});

test("a history retry wait never runs past the loading deadline", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  let release;
  const slow = new Promise((resolve) => {
    release = resolve;
  });
  await page.route("**/api/workspace/reviews?**", async (route) => {
    reads++;
    if (reads === 1) await slow;
    return route.fulfill({
      status: 503,
      json: {
        error: "review_history_loading",
        message: "Loading your reviews…",
      },
    });
  });
  await open(page);
  await expect.poll(() => reads).toBe(1);
  // The first answer arrives three seconds before the deadline, so a full
  // five-second wait would retry after the loading limit.
  await page.clock.runFor(57000);
  const answered = page.waitForResponse("**/api/workspace/reviews?**");
  release();
  await answered;
  await page.clock.runFor(3000);
  await expect(page.getByRole("alert")).toContainText(
    "Your reviews are taking longer to load. Please try again.",
  );
  await expect(
    page.getByRole("progressbar", {
      name: "Estimated infrastructure startup progress",
    }),
  ).toHaveCount(0);
  await page.clock.runFor(5000);
  expect(reads).toBe(1);
});

test("background startup progress gives way to a retry at the loading deadline", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  let ready = false;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      reads === 1 || ready
        ? {
            json: {
              reviews: [
                reviewRow(
                  "0000000000000023",
                  ready ? "Ready review" : "Cached review",
                  "complete",
                  1,
                ),
              ],
              nextCursor: "",
              message: "",
            },
          }
        : {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          },
    );
  });
  await open(page);
  await expect(page.getByText("Cached review", { exact: true })).toBeVisible();
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  // Background polls at 15, 30, 45 and 60 s keep finding a resume.
  await page.clock.runFor(15000);
  await expect.poll(() => reads).toBe(2);
  await expect(bar).toBeVisible();
  for (let read = 3; read <= 5; read++) {
    await page.clock.runFor(15000);
    await expect.poll(() => reads).toBe(read);
    await expect(bar).toBeVisible();
    await expect(page.getByRole("alert")).toHaveCount(0);
  }
  // The first poll at least sixty seconds after the progress began offers a
  // retry instead (75 s, or 90 s if the 15 s poll was answered a moment late).
  await page.clock.runFor(30000);
  await expect.poll(() => reads).toBeGreaterThanOrEqual(6);
  await expect(page.getByRole("alert")).toContainText(
    "Your reviews are taking longer to load. Please try again.",
  );
  const retry = page.getByRole("button", {
    name: "Retry loading reviews",
    exact: true,
  });
  await expect(retry).toBeVisible();
  await expect(bar).toHaveCount(0);
  await expect(page.getByText("Cached review", { exact: true })).toBeVisible();
  // Later polls that still find a resume keep the error; progress does not
  // restart on its own.
  for (let poll = 1; poll <= 3; poll++) {
    const before = reads;
    await page.clock.runFor(15000);
    await expect.poll(() => reads).toBeGreaterThan(before);
    await expect(page.getByRole("alert")).toContainText(
      "Your reviews are taking longer to load. Please try again.",
    );
    await expect(bar).toHaveCount(0);
    await expect(
      page.getByText("Cached review", { exact: true }),
    ).toBeVisible();
  }
  // An explicit retry starts a new bounded wait with progress.
  await retry.click();
  await expect(bar).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  ready = true;
  await page.clock.runFor(5000);
  await expect(page.getByText("Ready review", { exact: true })).toBeVisible();
  await expect(bar).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
});

test("a startup seen before leaving Reviews does not time out a later resume", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  let resuming = true;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      reads === 1 || !resuming
        ? {
            json: {
              reviews: [
                reviewRow("0000000000000027", "Cached review", "complete", 1),
              ],
              nextCursor: "",
              message: "",
            },
          }
        : {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          },
    );
  });
  await open(page);
  await expect(page.getByText("Cached review", { exact: true })).toBeVisible();
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await page.clock.runFor(15000);
  await expect.poll(() => reads).toBe(2);
  await expect(bar).toBeVisible();
  // The user works elsewhere for ten minutes; Reviews stops polling.
  await page
    .getByRole("link", { name: "Review settings", exact: true })
    .click();
  await page.clock.runFor(600000);
  expect(reads).toBe(2);
  await page
    .getByRole("link", { name: /^Reviews/ })
    .first()
    .click();
  await expect(page.getByRole("heading", { name: "Reviews" })).toBeVisible();
  // The heading can paint before React installs the new polling effect.
  // Advance in bounded steps while waiting for the actual resumed poll,
  // then verify that it gets fresh progress rather than the old deadline.
  await expect(async () => {
    await page.clock.runFor(15000);
    expect(reads).toBeGreaterThanOrEqual(3);
    await expect(bar).toBeVisible();
    await expect(page.getByRole("alert")).toHaveCount(0);
  }).toPass({ timeout: 5000, intervals: [50] });
  resuming = false;
  await page.clock.runFor(15000);
  await expect(bar).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
});

test("a background refresh during a resume keeps shown reviews without an error", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    return route.fulfill(
      reads === 2
        ? {
            status: 503,
            json: {
              error: "review_history_loading",
              message: "Loading your reviews…",
            },
          }
        : {
            json: {
              reviews: [
                reviewRow(
                  "000000000000001c",
                  reads === 1 ? "Shown review" : "Refreshed review",
                  "complete",
                  1,
                ),
              ],
              nextCursor: "",
              message: "",
            },
          },
    );
  });
  await open(page);
  await expect(page.getByText("Shown review", { exact: true })).toBeVisible();
  await page.clock.runFor(15000);
  await expect.poll(() => reads).toBe(2);
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await expect(bar).toBeVisible();
  // The next poll is the retry: no extra five-second reads and no alert.
  await page.clock.runFor(10000);
  expect(reads).toBe(2);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.getByText("Shown review", { exact: true })).toBeVisible();
  await page.clock.runFor(5000);
  await expect(
    page.getByText("Refreshed review", { exact: true }),
  ).toBeVisible();
  await expect(bar).toHaveCount(0);
  expect(reads).toBe(3);
});

test("startup progress replaces an earlier history error until reviews load", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  await page.route("**/api/workspace/reviews?**", (route) => {
    reads++;
    if (reads === 1)
      return route.fulfill({
        status: 503,
        json: {
          error: "review_history_unavailable",
          message: "Review history could not be read. Retry shortly.",
        },
      });
    if (reads === 2)
      return route.fulfill({
        status: 503,
        json: {
          error: "review_history_loading",
          message: "Loading your reviews…",
        },
      });
    return route.fulfill({
      json: {
        reviews: [
          reviewRow("000000000000001e", "Loaded after startup", "complete", 1),
        ],
        nextCursor: "",
        message: "",
      },
    });
  });
  await open(page);
  await expect(page.getByRole("alert")).toContainText(
    "Review history could not be read",
  );
  // The background poll finds the paused infrastructure starting.
  await page.clock.runFor(15000);
  await expect.poll(() => reads).toBe(2);
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await expect(bar).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await page.clock.runFor(15000);
  await expect(
    page.getByText("Loaded after startup", { exact: true }),
  ).toBeVisible();
  await expect(bar).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
});

test("history loading eventually offers a retry instead of spinning forever", async ({
  page,
}) => {
  await page.clock.install();
  let reads = 0;
  let releaseFirst;
  const firstResponse = new Promise((resolve) => {
    releaseFirst = resolve;
  });
  await page.route("**/api/workspace/reviews?**", async (route) => {
    reads++;
    if (reads === 1) await firstResponse;
    return route.fulfill({
      status: 503,
      json: {
        error: "review_history_loading",
        message: "Loading your reviews…",
      },
    });
  });
  await open(page);
  await expect.poll(() => reads).toBe(1);
  // Observe retry readiness after the response handler runs. Counting a
  // routed request alone can advance the clock before its next wait exists.
  await page.evaluate(() => {
    window.historyRetryWaits = 0;
    const schedule = window.setTimeout;
    window.setTimeout = (callback, delay, ...args) => {
      const timer = schedule.call(window, callback, delay, ...args);
      if (delay === 5000) window.historyRetryWaits++;
      return timer;
    };
  });
  releaseFirst();
  await expect
    .poll(() => page.evaluate(() => window.historyRetryWaits))
    .toBe(1);
  for (let read = 2; read <= 12; read++) {
    await page.clock.runFor(5000);
    await expect.poll(() => reads).toBe(read);
    await expect
      .poll(() => page.evaluate(() => window.historyRetryWaits))
      .toBe(read);
  }
  // The one-minute deadline ends the wait instead of starting another read.
  await page.clock.runFor(5000);
  await expect(page.getByRole("alert")).toContainText(
    "Your reviews are taking longer to load. Please try again.",
  );
  expect(reads).toBe(12);
  await expect(
    page.getByRole("button", { name: "Retry loading reviews", exact: true }),
  ).toBeVisible();
  // Background polls that still find a resume keep this error.
  for (let poll = 1; poll <= 2; poll++) {
    const before = reads;
    await page.clock.runFor(15000);
    await expect.poll(() => reads).toBeGreaterThan(before);
    await expect(page.getByRole("alert")).toContainText(
      "Your reviews are taking longer to load. Please try again.",
    );
    await expect(
      page.getByRole("progressbar", {
        name: "Estimated infrastructure startup progress",
      }),
    ).toHaveCount(0);
  }
});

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
      .getByRole("button", { name: `Your AWS account ${accountNumber}` })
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

test("fresh setup follows approved families across catalog refreshes", async ({
  page,
}) => {
  await open(page, "setup/settings");
  const cases = [
    ["Codex", "gpt-6.10-sol", "Medium", "gpt-6.9-sol", "gpt-7-astra"],
    ["Claude", "opus", "High", "haiku", "opus[1m]", "claude-opus-5", "claude-haiku-5"],
    [
      "Antigravity",
      "gemini-5-hydrogen-high",
      "High · fixed",
      "gemini-6-hydrogen-xhigh",
      "gemini-7-neon-high",
    ],
    ["Grok", "grok-5.0", "High", "grok-6.0-build-fast"],
    ["Muse", "muse-wonder-2.0", "High", "muse-wonder-full-3.0"],
  ];
  const refresh = page.getByRole("button", { name: "Refresh models" });
  const field = (name) => page.getByRole("combobox", { name, exact: true });
  const providers = cases.map(([name, model, , ...others]) => ({
    provider: name.toLowerCase(),
    updated: 1,
    models: [model, ...others],
    efforts: ["medium", "high"],
  }));
  await page.route("**/settings/models/refresh", (route) =>
    route.fulfill({ json: { providers } }),
  );
  await refresh.click();
  for (const [name, model, effort] of cases) {
    await expect(field(name + " model")).toHaveText(model);
    await expect(field(name + " reasoning")).toHaveText(effort);
  }
  await expect(field("Claude review intensity")).toHaveText("Medium");
  await expect(field("Normalize the findings model")).toHaveText("haiku");
  await expect(field("Consolidate the findings model")).toHaveText(
    "gpt-6.10-sol",
  );
  providers[1].models = ["claude-opus-4-10", "claude-opus-4-9", "claude-haiku-4-5-20251001"];
  providers[0].efforts = ["low"];
  await refresh.click();
  await expect(field("Codex model")).toHaveText("Choose a model");
  await expect(
    page.getByText(/Recommendation unavailable for Codex/),
  ).toBeVisible();
  await expect(field("Claude model")).toHaveText("claude-opus-4-10");
  await expect(field("Normalize the findings model")).toHaveText("claude-haiku-4-5-20251001");
  await expect(field("Consolidate the findings model")).toHaveText("claude-opus-4-10");
  const later = page.getByRole("button", {name: "Finish later"});
  await later.click();
  await expect(page).toHaveURL(/#reviews$/);
  expect((await snapshot(page)).revision).toBe(0);
  await page.goto(origin + "/#setup/settings");
  await refresh.click();
  await expect(field("Codex reasoning")).toHaveText("Choose reasoning");
  await field("Codex model").click();
  await page.getByRole("option", {name:"gpt-6.10-sol"}).click();
  await expect(page.getByRole("button",{name:"Confirm repositories"})).toBeDisabled();
  page.once("dialog", dialog => dialog.dismiss());
  await later.click();
  await field("Codex reasoning").click();
  await page.getByRole("option",{name:"Low",exact:true}).click();
  await expect(page.getByText(/Recommendation unavailable for Codex/)).toHaveCount(0);
  await expect(page.getByRole("button",{name:"Confirm repositories"})).toBeEnabled();
});

test("review settings save through the authenticated handler and retain custom models", async ({
  page,
}) => {
  await open(page, "review-settings");
  await page
    .getByRole("textbox", { name: "Codex reviewer name", exact: true })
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

test("review settings stage controls stay whole and readable near the card breakpoint", async ({
  page,
}) => {
  await open(page, "review-settings");
  const stages = ["Normalize the findings", "Consolidate the findings"];
  for (const title of stages) {
    await page
      .getByRole("combobox", { name: title + " agent", exact: true })
      .click();
    await page
      .getByRole("option", { name: "Antigravity", exact: true })
      .click();
    // A long catalog model that the model column clipped just above the
    // breakpoint before its label could wrap.
    await page
      .getByRole("combobox", { name: title + " model", exact: true })
      .click();
    await page
      .getByRole("option", { name: "gemini-4-hydrogen-medium", exact: true })
      .click();
  }
  // 574px sits just above the stage card breakpoint; 420px is a phone width
  // where the cards previously split into two columns.
  for (const width of [574, 420]) {
    await page.setViewportSize({ width, height: 900 });
    for (const wrap of await page.locator(".stage-table-wrap").all())
      expect(
        await wrap.evaluate((e) => e.scrollWidth - e.clientWidth),
      ).toBeLessThanOrEqual(1);
    for (const title of stages)
      for (const [part, value] of [
        ["agent", "Antigravity"],
        ["model", "gemini-4-hydrogen-medium"],
        ["reasoning", "Medium · fixed"],
      ]) {
        const control = page.getByRole("combobox", {
          name: `${title} ${part}`,
          exact: true,
        });
        await expect(control).toBeVisible();
        await expect(control).toHaveText(value);
        // The whole label stays inside its box, the control and its cell,
        // and clear of the chevron. Unrounded geometry catches the sub-pixel
        // overflow that still shows an ellipsis but rounds away in
        // scrollWidth.
        expect(
          await control.evaluate((trigger) => {
            const label = trigger.querySelector("span");
            const range = document.createRange();
            range.selectNodeContents(label);
            const text = range.getBoundingClientRect();
            const outside = (box) =>
              text.left < box.left - 0.01 ||
              text.right > box.right + 0.01 ||
              text.top < box.top - 0.01 ||
              text.bottom > box.bottom + 0.01;
            return {
              clipped: outside(label.getBoundingClientRect()),
              outsideControl: outside(trigger.getBoundingClientRect()),
              outsideCell: outside(
                trigger.closest("td").getBoundingClientRect(),
              ),
              overChevron:
                text.right >
                trigger.querySelector(":scope > .icon").getBoundingClientRect()
                  .left +
                  0.01,
            };
          }),
          `${title} ${part} at ${width}px`,
        ).toEqual({
          clipped: false,
          outsideControl: false,
          outsideCell: false,
          overChevron: false,
        });
      }
  }
  await page
    .getByRole("button", { name: "Discard changes", exact: true })
    .click();
});

test("review drawer keeps long reviewer names and model IDs apart from each other and the result", async ({
  page,
}) => {
  const review = reviewRow(
    "0000000000000021",
    "Long reviewer labels",
    "complete",
    1,
  );
  const name = "ProductionSecurityReviewerAudit";
  const longModel = "codex" + "ProductionDeploymentIdentifier".repeat(4);
  const agents = [
    { provider: "Claude", model: "opus", reasoning: "low", label: name },
    { provider: "Codex", model: longModel, reasoning: "high", label: name },
    {
      provider: "Codex",
      model: longModel,
      reasoning: "high",
      label:
        "An extended name for frontend dependency security and runtime compatibility",
    },
    {
      provider: "Codex",
      model: "example-model",
      reasoning: "high",
      label: "Reviewer",
    },
  ].map((agent, i) => ({
    ...agent,
    id: "reviewer-" + i,
    state: "complete",
    duration: "45s",
    message: "Analyzed the changed files.",
  }));
  await page.route("**/api/workspace/reviews**", (route) =>
    route.fulfill({
      json: new URL(route.request().url()).pathname.endsWith(review.id)
        ? { review, agents, findings: [], message: "" }
        : { reviews: [review], nextCursor: "", message: "" },
    }),
  );
  await open(page);
  await page.getByRole("button", { name: review.title, exact: true }).click();
  const detail = page.getByRole("dialog");
  const rows = detail.locator(".agent-progress > div");
  await expect(rows).toHaveCount(agents.length);
  // 504px is just above the drawer's phone layout, where the row is tightest.
  for (const width of [504, 834, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    expect(
      await detail
        .locator(".detail-body")
        .evaluate((e) => e.scrollWidth - e.clientWidth),
    ).toBeLessThanOrEqual(1);
    for (const [i, row] of (await rows.all()).entries())
      expect(
        await row.evaluate((el) => {
          const text = (e) => {
            const range = document.createRange();
            range.selectNodeContents(e);
            return [...range.getClientRects()];
          };
          const overlaps = (a, b) =>
            a.left < b.right - 0.5 &&
            b.left < a.right - 0.5 &&
            a.top < b.bottom - 0.5 &&
            b.top < a.bottom - 0.5;
          const name = el.querySelector("strong");
          const model = el.querySelector(".agent-model");
          const result = [".agent-outcome", ".agent-time"].map((s) =>
            el.querySelector(s).getBoundingClientRect(),
          );
          const outside = (e) =>
            text(e).some(
              (r) => r.right > e.getBoundingClientRect().right + 0.5,
            );
          const box = el.getBoundingClientRect();
          return {
            nameOutsideBox: outside(name),
            modelOutsideBox: outside(model),
            nameOverModel: text(name).some((a) =>
              text(model).some((b) => overlaps(a, b)),
            ),
            labelsOverResult: [...text(name), ...text(model)].some((a) =>
              result.some((b) => overlaps(a, b)),
            ),
            resultOutsideRow: result.some((r) => r.right > box.right + 0.5),
            // Status and time share one line, in order, at the row's end.
            resultSplit:
              Math.abs(result[0].top - result[1].top) > 1 ||
              result[0].right > result[1].left,
            modelLines: Math.round(
              model.getBoundingClientRect().height /
                parseFloat(getComputedStyle(model).lineHeight),
            ),
          };
        }),
        `reviewer ${i} at ${width}px`,
      ).toEqual({
        nameOutsideBox: false,
        modelOutsideBox: false,
        nameOverModel: false,
        labelsOverResult: false,
        resultOutsideRow: false,
        resultSplit: false,
        modelLines: i === 3 ? 1 : expect.any(Number),
      });
    // Every reviewer's time ends at the same right edge.
    const gaps = await rows.evaluateAll((items) =>
      items.map((el) =>
        Math.round(
          el.getBoundingClientRect().right -
            el.querySelector(".agent-time").getBoundingClientRect().right,
        ),
      ),
    );
    expect(new Set(gaps).size, `time columns at ${width}px`).toBe(1);
  }
});

test("model refresh preserves reviewer drafts and supplies the refreshed choices", async ({
  page,
}) => {
  await open(page, "review-settings");
  const { defaults, repositories } = await snapshot(page);
  await page
    .getByRole("textbox", { name: / reviewer name$/ })
    .first()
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
  expect(await snapshot(page)).toMatchObject({ defaults, repositories });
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

test("the review account is visible on Reviews and alongside AWS installation details", async ({ page }) => {
  const label = "GitHub account under review";
  const longOrg = "@acme-international-engineering-platform";
  const overview = page.locator(".installation-facts");
  const account = overview.locator("div", { has: page.getByText(label, { exact: true }) });
  try {
    await open(page);
    for (const [mode, value] of [
      ["personal", "@acme"],
      ["disconnected", "GitHub App disconnected"],
      ["missing-link", "Unavailable"],
      ["organization", longOrg],
    ]) {
      await setRepositoryAccess(mode);
      for (const width of [1280, 320]) {
        await page.setViewportSize({ width, height: 900 });
        await page.goto(`${origin}/#reviews`);
        if (width === 1280) await page.reload();
        await expect(page.getByText(`${label} ${value}`, { exact: true })).toBeInViewport({ ratio: 1 });
        await page.goto(`${origin}/#installation`);
        await expect(overview.getByText(accountNumber)).toBeVisible();
        await expect(overview.getByText("@owner", { exact: true })).toBeVisible();
        await expect(account.locator("dd")).toHaveText(value);
        await account.scrollIntoViewIfNeeded();
        await expect(account).toBeInViewport({ ratio: 1 });
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width);
      }
    }
    await page.goto(`${origin}/#setup/workspace`);
    const facts = page.locator(".arrival-facts");
    await expect(facts.getByText(accountNumber)).toBeVisible();
    await expect(facts.getByText(label, { exact: true })).toBeVisible();
    await expect(facts.getByText(longOrg, { exact: true })).toBeInViewport({ ratio: 1 });
  } finally {
    await setRepositoryAccess("personal");
  }
});

test("Reviews updates the GitHub account after a failed access check and retry", async ({
  page,
}) => {
  await page.clock.install();
  try {
    const initialHistory = page.waitForResponse(
      (response) =>
        new URL(response.url()).pathname === "/api/workspace/reviews" &&
        response.ok(),
    );
    await open(page);
    await initialHistory;
    const account = page.getByText(/^GitHub account under review /);
    await expect(account).toHaveText("GitHub account under review @acme");

    await setRepositoryAccess("disconnected");
    await page.clock.runFor(15000);
    await expect(account).toHaveText(
      "GitHub account under review GitHub App disconnected",
    );
    await expect(
      page.getByText("Review setup needs attention", { exact: true }),
    ).toBeVisible();

    await setRepositoryAccess("organization");
    await page.getByRole("button", { name: "Retry loading reviews" }).click();
    await expect(account).toHaveText(
      "GitHub account under review @acme-international-engineering-platform",
    );
  } finally {
    await setRepositoryAccess("personal");
  }
});

test("repositories page links to GitHub access settings and recovers across refreshes", async ({
  page,
}) => {
  const orgURL = "https://github.com/organizations/acme/settings/installations/42";
  try {
    await open(page, "repositories");
    const action = page.getByRole("link", { name: "Add or remove repositories in GitHub" });
    const refresh = page.getByRole("button", { name: "Refresh repositories" });
    const empty = page.getByText("No repositories are connected.");
    const widget = page.getByRole("button", { name: /acme\/widget/ });
    await expect(action).toHaveAttribute("href", "https://github.com/settings/installations/42");
    await expect(action).toHaveAttribute("target", "_blank");
    await expect(page.getByText(/GitHub controls which repositories/)).toBeVisible();
    await expect(widget).toBeVisible();

    await setRepositoryAccess("organization");
    await expect(refresh).toBeEnabled();
    const refreshRequests = [];
    const recordRefresh = (request) => {
      const { pathname } = new URL(request.url());
      if (request.isNavigationRequest() || pathname === "/api/workspace") {
        refreshRequests.push(pathname);
      }
    };
    page.on("request", recordRefresh);
    await refresh.click();
    await expect(action).toHaveAttribute("href", orgURL);
    page.off("request", recordRefresh);
    expect(refreshRequests).toEqual(["/api/workspace"]);

    await setRepositoryAccess("empty");
    await page.setViewportSize({ width: 375, height: 700 });
    await refresh.click();
    await expect(page).toHaveURL(/#repositories$/);
    await expect(empty).toBeVisible();
    await expect(widget).toHaveCount(0);
    await expect(action).toHaveAttribute("href", orgURL);
    await expect(action).toBeInViewport();

    await setRepositoryAccess("granted");
    await page.reload();
    await expect(page.getByRole("button", { name: /acme\/gadget/ })).toBeVisible();
    await expect(empty).toHaveCount(0);

    await setRepositoryAccess("missing-link");
    await refresh.click();
    await expect(page.getByRole("alert")).toContainText(
      /ask the GitHub organization or account owner/,
    );
    await expect(action).toHaveCount(0);
    await expect(widget).toBeVisible();

    await setRepositoryAccess("permissions");
    await refresh.click();
    await expect(page.getByRole("alert")).toContainText(
      /couldn’t load the repository list.*ask your AWS operator/,
    );
    await expect(action).toHaveAttribute("href", orgURL);
    await expect(page.getByRole("link", { name: "Open GitHub App permissions" })).toHaveAttribute(
      "href",
      "https://github.com/settings/apps/mar-test/permissions",
    );
    await expect(empty).toHaveCount(0);

    await setRepositoryAccess("unavailable");
    await refresh.click();
    await expect(action).toHaveCount(0);
    await expect(page.getByRole("alert")).toHaveCount(1);
    await expect(page.getByRole("alert")).toContainText(/couldn’t load the repository list/);

    await setRepositoryAccess("permissions-unknown");
    await refresh.click();
    await expect(action).toHaveAttribute("href", orgURL);
    await expect(page.getByRole("link", { name: "Open GitHub App permissions" })).toHaveCount(0);
    await page.goto(`${origin}/#setup/repositories`);
    await expect(page.getByRole("heading", { name: "Confirm your repositories" })).toBeVisible();
    await expect(page.getByRole("link", { name: "Manage repository access in GitHub" })).toHaveCount(0);
  } finally {
    await setRepositoryAccess("personal");
  }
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
    name: "Use installation defaults for Normalize",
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

test("agent sign-in shows staged progress and copies approval details without restarting login", async ({
  page,
}) => {
  await open(page, "connections");
  await page.evaluate(() => {
    window.copiedApproval = [];
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: {
        writeText: async (text) => {
          window.copiedApproval.push(text);
        },
      },
    });
  });
  let starts = 0;
  let flow = {
    Provider: "codex",
    Name: "Codex",
    Attempt: "synthetic-sign-in",
    ElapsedSeconds: 58,
    State: "Starting Codex",
    Message: "Starting a private login task.",
    Refresh: true,
    Connected: false,
    Response: false,
    Code: "",
    URL: "",
  };
  await page.route("**/api/workspace/connections/codex", (route) => {
    if (route.request().method() === "POST") starts++;
    return route.fulfill({ json: flow });
  });
  await page
    .getByRole("button", { name: "Reconnect Codex", exact: true })
    .click();
  const progress = page.getByRole("progressbar", {
    name: "Agent sign-in progress",
  });
  await expect(progress).toBeVisible();
  await expect(
    page.getByText(
      "Estimated wait: about a minute. This updates automatically.",
    ),
  ).toBeVisible();
  await expect(progress).toHaveAttribute(
    "aria-valuetext",
    /Taking a little longer/,
  );
  flow = {
    ...flow,
    ElapsedSeconds: 0,
    State: "Approve in your browser",
    Code: "TEST-CODE",
    URL: "https://example.com/approve?code=TEST-CODE",
  };
  await expect(
    page.getByRole("button", { name: "Copy code", exact: true }),
  ).toBeVisible();
  await expect(progress).toHaveAttribute(
    "aria-valuetext",
    /Waiting for your approval/,
  );
  await page.getByRole("button", { name: "Copy code", exact: true }).click();
  await page.getByRole("button", { name: "Copy link", exact: true }).click();
  expect(await page.evaluate(() => window.copiedApproval)).toEqual([
    "TEST-CODE",
    "https://example.com/approve?code=TEST-CODE",
  ]);
  await expect(page.getByText("Code copied", { exact: true })).toBeVisible();
  await expect(page.getByText("Link copied", { exact: true })).toBeVisible();
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => {
      throw new Error("Clipboard denied");
    };
  });
  await page.getByRole("button", { name: "Copy link", exact: true }).click();
  await expect(
    page.getByText("Couldn’t copy. Select the text and copy it manually."),
  ).toBeVisible();
  await expect(page.getByText(flow.URL, { exact: true })).toBeVisible();
  flow = { ...flow, State: "Completing sign-in", Code: "", URL: "" };
  await expect(progress).toHaveAttribute("aria-valuetext", /Estimated wait/);
  expect(Number(await progress.getAttribute("aria-valuenow"))).toBeLessThan(
    100,
  );
  await page.route("**/api/workspace", (route) =>
    route.fulfill({ status: 503, json: { message: "Workspace unavailable" } }),
  );
  flow = { ...flow, State: "Connected", Refresh: false, Connected: true };
  await expect(page.getByText("Workspace unavailable")).toBeVisible();
  await expect(progress).toHaveAttribute("aria-valuenow", "100");
  expect(starts).toBe(1);
});

for (const status of [401, 503]) {
  test(`authorization input pauses polling and a ${status} stops it after submission`, async ({
    page,
  }) => {
    await page.clock.install();
    await open(page, "connections");
    let polls = 0;
    await page.route("**/api/workspace/connections/claude", (route) => {
      if (route.request().method() === "GET") {
        polls++;
        return route.fulfill({
          status,
          json: { message: "Status check failed" },
        });
      }
      const submitted =
        new URLSearchParams(route.request().postData()).get("action") ===
        "respond";
      return route.fulfill({
        json: {
          Provider: "claude",
          Name: "Claude",
          Attempt: "test-approval",
          Refresh: true,
          Response: !submitted,
          ElapsedSeconds: 0,
          State: submitted ? "Completing sign-in" : "Approve in your browser",
        },
      });
    });
    await page
      .getByRole("button", { name: "Reconnect Claude", exact: true })
      .click();
    await page
      .getByLabel("Authorization code from Claude")
      .fill("synthetic-code");
    const submit = page.getByRole("button", { name: "Complete connection" });
    await expect(submit).toBeEnabled();
    await page.clock.runFor(5000);
    expect(polls).toBe(0);
    await submit.click();
    await expect(
      page.getByRole("heading", { name: "Completing sign-in" }),
    ).toBeVisible();
    await expect(page.getByText("Status check failed")).toBeVisible();
    await page.clock.runFor(5000);
    expect(polls).toBe(1);
  });
}

test("connection actions stay inside the table at tablet width after a failed sign-in", async ({
  page,
}) => {
  await page.setViewportSize({ width: 834, height: 1112 });
  await open(page, "connections");
  const table = page.locator(".connection-table-wrap");
  // Every header and action lies within the table card.
  const contained = async (state) => {
    const box = await table.boundingBox();
    for (const target of [
      page.getByRole("columnheader", { name: "Actions", exact: true }),
      ...(await table.getByRole("button").all()),
    ]) {
      const item = await target.boundingBox();
      expect(item.x, state).toBeGreaterThanOrEqual(box.x);
      expect(item.x + item.width, state).toBeLessThanOrEqual(box.x + box.width);
    }
    expect(
      await table.evaluate((wrap) => wrap.scrollWidth <= wrap.clientWidth),
      state,
    ).toBe(true);
  };
  await contained("all connected");
  const codex = page
    .getByRole("row")
    .filter({ has: page.getByText("Codex", { exact: true }) });
  await codex
    .getByRole("button", { name: "Reconnect Codex", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Starting Codex", exact: true }),
  ).toBeVisible();
  await page.reload(); // The Connections table must keep polling without an open panel.
  await expect(codex).toContainText("Starting Codex");
  expect(
    (await fetch(origin + "/__fixture__/fail/codex", { method: "POST" }))
      .status,
  ).toBe(204);
  await expect(codex).toContainText("Connection task failed");
  await expect(
    codex.getByRole("button", { name: "Connect Codex", exact: true }),
  ).toHaveText(/Connect account/);
  await expect(
    codex.getByRole("button", { name: "Disconnect Codex", exact: true }),
  ).toBeVisible();
  await expect(page.getByText("4 connected", { exact: true })).toBeVisible();
  await contained("Codex sign-in failed");
  // Later tests expect Codex connected.
  await codex
    .getByRole("button", { name: "Connect Codex", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Starting Codex", exact: true }),
  ).toBeVisible();
  expect(
    (await fetch(origin + "/__fixture__/complete/codex", { method: "POST" }))
      .status,
  ).toBe(204);
  await expect(
    codex.getByRole("button", { name: "Reconnect Codex", exact: true }),
  ).toBeVisible();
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

test("a queued pull request leaves the picker usable for another request", async ({
  page,
}) => {
  await page.route("**/api/workspace/pulls?*", (route) =>
    route.fulfill({
      json: {
        pulls: [
          {
            repo: "acme/widget",
            number: 7,
            title: "First waiting request",
            author: "owner",
          },
          {
            repo: "acme/widget",
            number: 8,
            title: "Second waiting request",
            author: "owner",
          },
        ],
      },
    }),
  );
  const requests = [];
  await page.route("**/api/workspace/reviews/start", (route) => {
    requests.push(new URLSearchParams(route.request().postData()));
    return route.fulfill({
      status: 202,
      json: { queued: true, message: "Your review request is saved." },
    });
  });
  await open(page);
  await page
    .getByRole("button", { name: "Review a pull request", exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  const start = dialog.getByRole("button", {
    name: "Start review",
    exact: true,
  });
  await dialog.getByRole("radio", { name: /First waiting request/ }).check();
  await start.click();
  await expect(
    dialog.getByText("Your review request is saved.", { exact: true }),
  ).toBeVisible();
  await expect(start).toBeDisabled();
  await dialog.getByRole("radio", { name: /Second waiting request/ }).check();
  await expect(
    dialog.getByText("Your review request is saved.", { exact: true }),
  ).toHaveCount(0);
  await expect(start).toBeEnabled();
  await start.click();
  await expect(start).toBeDisabled();
  expect(requests.map((request) => request.get("pull"))).toEqual(["7", "8"]);
  expect(requests[0].get("request")).not.toBe(requests[1].get("request"));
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
  // The rows that were read stay, but are not a total, and the active count
  // is unknown.
  await expect(page.locator(".table-footer").getByRole("status")).toHaveText(
    "1 review shown (incomplete)",
  );
  const activity = page.locator(".activity-section .section-heading");
  await expect(activity.getByRole("heading")).toHaveText("Happening now");
  await expect(activity).toContainText(
    "Count unavailable while review status is incomplete",
  );
  await expect(
    page.getByRole("button", { name: "Retry loading reviews", exact: true }),
  ).toBeVisible();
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
  // Filters do not explain a failed read, so only Retry is offered.
  await expect(
    page.getByRole("button", { name: "Clear filters", exact: true }),
  ).toHaveCount(0);
  // Nothing was read, so no count is reported as zero.
  const footer = page.locator(".table-footer").getByRole("status");
  const activity = page.locator(".activity-section .section-heading");
  await expect(footer).toHaveText("Review count unavailable");
  await expect(activity.getByRole("heading")).toHaveText("Happening now");
  await expect(activity).toContainText(
    "Unavailable until review history can be read",
  );
  incomplete = false;
  await page
    .getByRole("button", { name: "Retry loading reviews", exact: true })
    .click();
  await expect(
    page.getByRole("heading", {
      name: "No reviews in the last 7 days",
      exact: true,
    }),
  ).toBeVisible();
  // A read that found no reviews does count them.
  await expect(footer).toHaveText("0 reviews");
  await expect(activity.getByRole("heading")).toHaveText("Happening now 0");
  await expect(
    page.getByRole("button", { name: "Retry loading reviews", exact: true }),
  ).toHaveCount(0);
  // Once readable, the sidebar count says what it counts.
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  await expect(nav.locator(".nav-count")).toHaveAttribute(
    "title",
    "0 running or queued in the review period",
  );
  await expect(nav.locator(".nav-count > [aria-hidden]")).toHaveText(
    "0 active",
  );
  await expect(
    nav.getByRole("link", {
      name: "Reviews 0 running or queued in the review period",
      exact: true,
    }),
  ).toBeVisible();
  // A failed read with a filter applied still offers only Retry.
  incomplete = true;
  await page
    .getByRole("textbox", { name: "Search reviews", exact: true })
    .fill("widget");
  await expect(
    page.getByRole("heading", {
      name: "Review results unavailable",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Clear filters", exact: true }),
  ).toHaveCount(0);
  incomplete = false;
  await page
    .getByRole("button", { name: "Retry loading reviews", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "No matching reviews", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Clear filters", exact: true }),
  ).toBeVisible();
});

test("the workspace account label fits in the Review settings sidebar", async ({
  page,
}) => {
  const label = page
    .getByRole("complementary", { name: "Workspace sidebar" })
    .getByText(`MAR · ${accountNumber}`, { exact: true });
  for (const width of [1280, 1089, 761, 760, 320]) {
    await page.setViewportSize({ width, height: 926 });
    await open(page, "review-settings");
    await expect(
      page.getByRole("heading", { name: "Review settings", exact: true }),
    ).toBeVisible();
    if (width <= 760)
      await page.getByRole("button", { name: "Toggle navigation" }).click();
    await expect(label).toBeInViewport({ ratio: 1 });

    const layout = await label.evaluate(async (element, accountNumber) => {
      await document.fonts.ready;
      const range = document.createRange();
      range.selectNodeContents(element);
      const text = range.getBoundingClientRect();
      const labelBox = element.getBoundingClientRect();
      const workspaceSwitch = element.closest(".workspace-switch");
      const switchStyle = getComputedStyle(workspaceSwitch);
      const switchContentRight =
        workspaceSwitch.getBoundingClientRect().right -
        parseFloat(switchStyle.borderRightWidth) -
        parseFloat(switchStyle.paddingRight);
      const sidebar = element.closest("aside");
      const sidebarBox = sidebar.getBoundingClientRect();
      const style = getComputedStyle(sidebar);
      const contentLeft =
        sidebarBox.left +
        parseFloat(style.borderLeftWidth) +
        parseFloat(style.paddingLeft);
      const contentRight =
        sidebarBox.right -
        parseFloat(style.borderRightWidth) -
        parseFloat(style.paddingRight);
      const labelLines = range.getClientRects().length;
      const textNode = element.firstChild;
      const accountStart = textNode.textContent.indexOf(accountNumber);
      range.setStart(textNode, accountStart);
      range.setEnd(textNode, accountStart + accountNumber.length);
      return {
        labelLines,
        labelSpaceRemaining: switchContentRight - text.right,
        accountLines: range.getClientRects().length,
        interLoaded: [...document.fonts].some(
          (face) => face.family === "Inter" && face.status === "loaded",
        ),
        fits:
          text.left >= Math.max(labelBox.left, contentLeft) - 0.5 &&
          text.right <= Math.min(labelBox.right, contentRight) + 0.5,
      };
    }, accountNumber);
    expect(layout.interLoaded, `Inter loads at width ${width}`).toBe(true);
    expect(layout.fits, `label fits at width ${width}`).toBe(true);
    expect(
      layout.accountLines,
      `account number stays together at width ${width}`,
    ).toBe(1);
    if (width > 960 || width <= 760)
      expect(
        layout.labelLines,
        `label stays on one line at width ${width}`,
      ).toBe(1);
    if (width > 1180 || width <= 760) {
      // Leave room for font metrics to vary across browser environments.
      expect(
        layout.labelSpaceRemaining,
        `label has room to spare at width ${width}`,
      ).toBeGreaterThanOrEqual(3);
    }
  }
});

test("the sidebar review count stays on its badge within the link at every width", async ({
  page,
}) => {
  // The first page holds at most 100 active reviews.
  const running = Array.from({ length: 100 }, (_, i) =>
    reviewRow(String(i + 1).padStart(16, "0"), "Running " + i, "running", 1),
  );
  await page.route("**/api/workspace/reviews?**", (route) =>
    route.fulfill({ json: { reviews: running, nextCursor: "", message: "" } }),
  );
  for (const width of [1440, 1100, 900, 390]) {
    await page.setViewportSize({ width, height: 900 });
    await open(page);
    if (width < 600)
      await page.getByRole("button", { name: "Toggle navigation" }).click();
    const link = page
      .getByRole("navigation", { name: "Main navigation" })
      .getByRole("link", {
        name: "Reviews 100 running or queued in the review period",
        exact: true,
      });
    await expect(link).toBeVisible();
    const fit = await link.evaluate((a) => {
      const badge = a.querySelector(".nav-count");
      const box = badge.getBoundingClientRect();
      const style = getComputedStyle(a);
      return {
        clipped: badge.scrollWidth > badge.clientWidth,
        overflow:
          box.right -
          (a.getBoundingClientRect().right -
            parseFloat(style.paddingRight) -
            parseFloat(style.borderRightWidth)),
      };
    });
    expect(fit.clipped, `width ${width}`).toBe(false);
    expect(fit.overflow, `width ${width}`).toBeLessThanOrEqual(0.5);
  }
});

test("an empty review list says whether filters or the period hid reviews", async ({
  page,
}) => {
  // Stands in for the server's filtering: an existing review matches only
  // the unfiltered All reviews query.
  let existing = null;
  await page.route("**/api/workspace/reviews?**", (route) => {
    const query = new URL(route.request().url()).searchParams;
    const reviews =
      existing && !query.get("search") && query.get("tab") === "all"
        ? [existing]
        : [];
    return route.fulfill({ json: { reviews, nextCursor: "", message: "" } });
  });
  await open(page);
  const results = page.locator("#review-results");
  const period = page.getByRole("combobox", { name: "Review time period" });
  await expect(
    results.getByRole("heading", {
      name: "No reviews in the last 7 days",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    results.getByRole("button", { name: "Clear filters", exact: true }),
  ).toHaveCount(0);
  // Show all time disappears once used; keyboard focus moves to the period.
  await results
    .getByRole("button", { name: "Show all time", exact: true })
    .focus();
  await page.keyboard.press("Enter");
  await expect(period).toHaveValue("all");
  await expect(
    results.getByRole("heading", { name: "No reviews yet", exact: true }),
  ).toBeVisible();
  await expect(results.getByRole("button")).toHaveCount(0);
  await expect(period).toBeFocused();
  // With a review saved, filters that exclude it say so and can be cleared.
  existing = reviewRow("0000000000000041", "Existing review", "complete", 1);
  await period.selectOption("7");
  const row = results.getByRole("button", {
    name: "Existing review",
    exact: true,
  });
  await expect(row).toBeVisible();
  await page.getByRole("textbox", { name: "Search reviews" }).fill("missing");
  await page.getByRole("tab", { name: "Needs attention", exact: true }).click();
  await expect(
    results.getByRole("heading", { name: "No matching reviews", exact: true }),
  ).toBeVisible();
  await expect(row).toHaveCount(0);
  // Clear filters also disappears once used; keyboard focus moves to search.
  await results
    .getByRole("button", { name: "Clear filters", exact: true })
    .focus();
  await page.keyboard.press("Enter");
  // Clearing restores every filter, not only the last one it sets.
  const search = page.getByRole("textbox", { name: "Search reviews" });
  await expect(search).toHaveValue("");
  await expect(
    page.getByRole("tab", { name: "All reviews", exact: true }),
  ).toHaveAttribute("aria-selected", "true");
  await expect(period).toHaveValue("7");
  await expect(row).toBeVisible();
  await expect(search).toBeFocused();
});

test("the authenticated basic management forms remain usable without JavaScript", async ({
  browser,
}) => {
  const context = await browser.newContext({
    javaScriptEnabled: false,
    viewport: { width: 320, height: 900 },
  });
  try {
    await setRepositoryAccess("organization");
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
    const account = page.getByText(/^GitHub account under review /);
    await expect(account).toHaveText(
      "GitHub account under review @acme-international-engineering-platform",
    );
    await expect(account).toHaveCSS("overflow-wrap", "anywhere");
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(
      320,
    );
  } finally {
    await context.close();
    await setRepositoryAccess("personal");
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

test("a retained status refresh during a resume shows startup progress over cached rows", async ({
  page,
}) => {
  await page.clock.install();
  const newest = reviewRow("0000000000000020", "Newest review", "complete", 1);
  const older = reviewRow("0000000000000021", "Older review", "complete", 2);
  const running = reviewRow(
    "0000000000000022",
    "Retained running",
    "running",
    3,
  );
  let finished = false;
  let detailReads = 0;
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith(running.id)) {
      // The first status check finds the infrastructure still starting.
      if (++detailReads === 1)
        return route.fulfill({
          status: 503,
          json: {
            error: "review_history_loading",
            message: "Loading your reviews…",
          },
        });
      return route.fulfill({
        json: {
          review: { ...running, state: "complete", findings: 0 },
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
            : [newest, running],
        nextCursor: url.searchParams.get("cursor") ? "" : "older",
        message: "",
      },
    });
  });
  await open(page);
  const table = page.getByRole("table");
  await expect(table.locator(".review-title")).toHaveCount(2);
  await page
    .getByRole("button", { name: "Load more reviews", exact: true })
    .click();
  await expect(table.locator(".review-title")).toHaveCount(3);
  finished = true;
  await page.clock.fastForward(15001);
  await expect.poll(() => detailReads).toBe(1);
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  await expect(bar).toBeVisible();
  await expect(page.getByText(/Review #\d+:/)).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(table.locator(".review-title")).toHaveCount(3);
  await expect(table.locator(".status-running")).toHaveCount(1);
  await page.clock.fastForward(15001);
  await expect(table.locator(".status-running")).toHaveCount(0);
  await expect(bar).toHaveCount(0);
  expect(detailReads).toBe(2);
  await expect(table.locator(".review-title")).toHaveCount(3);
});

test("a retained status that stays resuming reports the loading limit without restarting progress", async ({
  page,
}) => {
  await page.clock.install();
  const newest = reviewRow("0000000000000024", "Newest review", "complete", 1);
  const older = reviewRow("0000000000000025", "Older review", "complete", 2);
  const running = reviewRow(
    "0000000000000026",
    "Retained running",
    "running",
    3,
  );
  let finished = false;
  let ready = false;
  let detailReads = 0;
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith(running.id)) {
      detailReads++;
      if (!ready)
        return route.fulfill({
          status: 503,
          json: {
            error: "review_history_loading",
            message: "Loading your reviews…",
          },
        });
      return route.fulfill({
        json: {
          review: { ...running, state: "complete", findings: 0 },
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
            : [newest, running],
        nextCursor: url.searchParams.get("cursor") ? "" : "older",
        message: "",
      },
    });
  });
  await open(page);
  const table = page.getByRole("table");
  await page
    .getByRole("button", { name: "Load more reviews", exact: true })
    .click();
  await expect(table.locator(".review-title")).toHaveCount(3);
  finished = true;
  const bar = page.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  const limit = page.getByText(
    `Review #${running.number}: Your reviews are taking longer to load. Please try again.`,
  );
  await page.clock.fastForward(15001);
  await expect.poll(() => detailReads).toBe(1);
  await expect(bar).toBeVisible();
  // Polls at 30, 45 and 60 s keep the progress; the first poll at least 60 s
  // after it began reports the limit for that row instead.
  for (let poll = 2; poll <= 4; poll++) {
    await page.clock.fastForward(15001);
    await expect.poll(() => detailReads).toBe(poll);
    await expect(bar).toBeVisible();
  }
  await page.clock.fastForward(15001);
  await expect.poll(() => detailReads).toBe(5);
  if ((await limit.count()) === 0) {
    await page.clock.fastForward(15001);
    await expect.poll(() => detailReads).toBe(6);
  }
  await expect(limit).toBeVisible();
  await expect(bar).toHaveCount(0);
  // Further resuming polls keep that notice; progress does not restart.
  for (let poll = 1; poll <= 2; poll++) {
    const before = detailReads;
    await page.clock.fastForward(15001);
    await expect.poll(() => detailReads).toBeGreaterThan(before);
    await expect(limit).toBeVisible();
    await expect(bar).toHaveCount(0);
  }
  await expect(table.locator(".status-running")).toHaveCount(1);
  ready = true;
  await page.clock.fastForward(15001);
  await expect(table.locator(".status-running")).toHaveCount(0);
  await expect(limit).toHaveCount(0);
  await expect(bar).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);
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
      name: "No reviews in the last 7 days",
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

test("review details show startup progress instead of a stale error until ready", async ({
  page,
}) => {
  await page.clock.install();
  const running = reviewRow(
    "0000000000000013",
    "Starting review",
    "running",
    1,
  );
  let detailReads = 0;
  const loading = {
    status: 503,
    json: { error: "review_history_loading", message: "Loading your reviews…" },
  };
  await page.route("**/api/workspace/reviews**", (route) => {
    const url = new URL(route.request().url());
    if (!url.pathname.endsWith(running.id))
      return route.fulfill({
        json: { reviews: [running], nextCursor: "", message: "" },
      });
    const read = ++detailReads;
    if (read === 1) return route.fulfill(loading);
    if (read === 3)
      return route.fulfill({
        status: 503,
        json: {
          error: "review_history_unavailable",
          message: "Review history could not be read. Retry shortly.",
        },
      });
    if (read === 4) return route.fulfill(loading);
    return route.fulfill({
      json: {
        review:
          read === 2 ? running : { ...running, state: "complete", findings: 0 },
        agents: [],
        findings: [],
        message: "",
      },
    });
  });
  await open(page);
  await page
    .getByRole("table")
    .getByRole("button", { name: running.title, exact: true })
    .click();
  const detail = page.getByRole("dialog");
  const bar = detail.getByRole("progressbar", {
    name: "Estimated infrastructure startup progress",
  });
  // Opened while the infrastructure starts: progress, not a generic loader.
  await expect(bar).toBeVisible();
  await expect(detail.getByText("Loading review…")).toHaveCount(0);
  await page.clock.runFor(5000);
  await expect(detail.locator(".detail-meta")).toContainText("In progress");
  await expect(bar).toHaveCount(0);
  // A failed poll is an error; the next poll finding a resume replaces it.
  await page.clock.runFor(15000);
  await expect(detail.getByRole("alert")).toContainText(
    "Review history could not be read",
  );
  await page.clock.runFor(15000);
  await expect(bar).toBeVisible();
  await expect(detail.getByRole("alert")).toHaveCount(0);
  await page.clock.runFor(5000);
  await expect(detail.locator(".detail-meta")).toContainText("Completed");
  await expect(bar).toHaveCount(0);
  await expect(detail.getByRole("alert")).toHaveCount(0);
  expect(detailReads).toBe(5);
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
  // The row already shows "In progress"; the reviewer section renders only
  // after the first read, which is when the next poll is scheduled.
  await expect(
    detail.getByRole("heading", { name: "Independent reviewers" }),
  ).toBeVisible();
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

test("workspace installation alerts persist and link to the relevant action", async ({ page }) => {
  await page.clock.install();
  await open(page);
  const base = await snapshot(page);
  const alerts = page.getByRole("navigation", { name: "Installation alerts" });
  const url = base.update.url;
  const reconnect = "MAR account reconnect required";
  let workspace = base;
  await page.route("**/api/workspace", route => route.fulfill({ json: workspace }));
  for (const destination of [url, origin + "/license"])
    await page.route(destination, route => route.fulfill({ body: "Destination" }));
  for (const [view, update, accountWarning, label, destination] of [
    ["reviews", {}, "", "MAR v1.2.3 available", url],
    ["connections", { phase: "backup" }, "", "MAR update in progress", url],
    ["review-settings", { blocker: "Offline", available: "" }, "", "MAR update check failed", url],
    ["installation", { phase: "checks_failed" }, "", "MAR update needs attention", url],
    ["repositories", {}, reconnect, reconnect, origin + "/license"],
    ["connections", {}, "Installation reporting failed", "Installation reporting failed", origin + "/license"],
  ]) {
    workspace = { ...base, update: { ...base.update, ...update }, accountWarning };
    await page.goto(origin + "/#" + view);
    const link = alerts.getByRole("link", { name: label });
    await expect(link).toBeInViewport();
    await link.click();
    await expect(page).toHaveURL(destination);
  }
  await page.setViewportSize({ width: 390, height: 800 });
  workspace = { ...base, user: { ...base.user, id: 99 }, accountWarning: "Installation reporting failed" };
  await page.goto(origin + "/#connections");
  await expect(alerts.getByRole("link")).toHaveCount(2);
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
  const warning = alerts.getByText("Installation reporting failed");
  await expect(warning).toBeInViewport();
  await warning.click();
  await expect(page).toHaveURL(origin + "/#installation");
  workspace = { ...base, update: { ...base.update, available: "" } };
  for (const view of ["repositories", "setup/workspace", "reviews"]) {
    await page.goto(origin + "/#" + view);
    await expect(alerts).toHaveCount(0);
  }
  const live = page.locator('[aria-live="polite"].sr-only');
  await expect(live).toBeEmpty();
  const healthy = workspace;
  workspace = { ...base, update: { ...base.update, phase: "backup" }, accountWarning: reconnect };
  await page.clock.fastForward(61000);
  await expect(live).toContainText("MAR update in progress");
  await expect(alerts.getByRole("link")).toHaveCount(2);
  workspace = healthy;
  await page.clock.fastForward(61000);
  await expect(alerts).toHaveCount(0);
  await expect(live).toBeEmpty();
  workspace = base;
  await page.goto(origin + "/#setup/workspace");
  await page.clock.fastForward(61000);
  const setupLink = alerts.getByRole("link", { name: "MAR v1.2.3 available" });
  await expect(setupLink).toBeInViewport();
  await setupLink.click();
  await expect(page).toHaveURL(url);
});

test("customer installation displays real API version metadata and one persistent update entry", async ({
  page,
}) => {
  await open(page, "installation");
  const update = page.getByRole("region", { name: "MAR update", exact: true });
  await expect(update).toContainText("Installed v1.0.0");
  await expect(update).toContainText("Available v1.2.3");
  await expect(
    update.getByRole("link", { name: "Review update", exact: true }),
  ).toHaveAttribute(
    "href",
    "https://syntheticupdate.lambda-url.us-east-1.on.aws/",
  );
  await expect(update.getByRole("link")).toHaveCount(1);
});

test("installed version is legible, selectable, and consistent across views", async ({
  page,
}) => {
  await open(page);
  const base = await snapshot(page);
  const footer = page.getByRole("contentinfo");
  const version = footer.getByText(/^Installed version /);
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 900 });
    await expect(version).toHaveText("Installed version v1.0.0");
    await expect(version).toHaveCSS("font-size", "14px");
    await version.scrollIntoViewIfNeeded();
    await expect(version).toBeInViewport({ ratio: 1 });
    await version.getByText("v1.0.0", { exact: true }).dblclick();
    expect(await page.evaluate(() => window.getSelection().toString())).toBe(
      "v1.0.0",
    );
  }

  const update = {
    ...base.update,
    installed: "v1.2.3",
    available: "v1.3.0",
    blocker: "Update status could not be read.",
  };
  let workspace = { ...base, update };
  await page.route("**/api/workspace", (route) =>
    route.fulfill({ json: workspace }),
  );
  await page.goto(origin + "/#installation");
  await expect(version).toHaveText("Installed version v1.2.3");
  await page.goto(origin + "/#setup/workspace");
  await expect(page).toHaveTitle(/Set up your reviews/);
  await expect(version).toHaveText("Installed version v1.2.3");
  await expect(footer).toHaveCSS("align-items", "center");

  workspace = {
    ...base,
    installed: false,
    update: { ...update, installed: " " },
  };
  await page.goto(origin + "/#repositories");
  await expect(version).toHaveText("Installed version unavailable");
  await page.goto(origin + "/#setup/workspace");
  const installation = page.locator(".installation-page");
  await expect(installation).toBeVisible();
  await expect(version).toHaveText("Installed version unavailable");
  const product = footer.getByText("Multi-Agent Reviewer", { exact: true });
  for (const width of [1280, 820, 390]) {
    await page.setViewportSize({ width, height: 900 });
    const installationBox = await installation.boundingBox();
    const productBox = await product.boundingBox();
    expect(productBox.x).toBeCloseTo(installationBox.x);
    expect((await footer.boundingBox()).width).toBeCloseTo(
      installationBox.width,
    );
    await version.scrollIntoViewIfNeeded();
    await expect(version).toBeInViewport({ ratio: 1 });
  }
});

test("finding source counts use the singular for one source", async ({
  page,
}) => {
  const review = {
    ...reviewRow("0000000000000031", "Sourced findings", "complete", 1),
    findings: 2,
  };
  const source = (provider) => ({
    label: provider,
    provider,
    body: "Reported by " + provider + ".",
  });
  const findings = [
    { id: "one", sources: [source("Codex")] },
    { id: "two", sources: [source("Codex"), source("Claude")] },
  ].map((finding) => ({
    ...finding,
    priority: "P2",
    title: "Finding " + finding.id,
    file: "main.go",
    line: 1,
    body: "Finding body.",
  }));
  await page.route("**/api/workspace/reviews**", (route) =>
    route.fulfill({
      json: new URL(route.request().url()).pathname.endsWith(review.id)
        ? { review, agents: [], findings, message: "" }
        : { reviews: [review], nextCursor: "", message: "" },
    }),
  );
  await open(page);
  await page.getByRole("button", { name: review.title, exact: true }).click();
  const detail = page.getByRole("dialog");
  await detail.getByRole("button", { name: "Findings", exact: true }).click();
  await expect(detail.locator(".finding-card summary")).toHaveText([
    "1 independent source",
    "2 independent sources",
  ]);
});

test("dashboard ErrorBoundary catches post-mount render errors and ignores legacy retentionWarning", async ({
  page,
}) => {
  await open(page);
  const valid = await snapshot(page);

  await page.route(origin + "/", async (route) => {
    const response = await route.fetch();
    const html = (await response.text()).replace(
      /<script[^>]*id="workspace-bootstrap"[^>]*>[\s\S]*?<\/script>/,
      "",
    );
    await route.fulfill({ response, body: html });
  });

  let broken = true;
  await page.route("**/api/workspace", (route) =>
    broken
      ? route.fulfill({ json: {} })
      : route.fulfill({ json: { ...valid, retentionWarning: "legacy warning" } }),
  );

  await page.goto(origin + "/");
  await expect(
    page.getByRole("heading", { name: "Something went wrong in your workspace", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toBeVisible();
  await expect(page.getByRole("button", { name: "Try again", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Reload workspace", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "Open saved review settings", exact: true })).toHaveAttribute("href", "/settings");
  await expect(page.getByRole("button", { name: "Sign out", exact: true })).toBeVisible();

  broken = false;
  await page.getByRole("button", { name: "Reload workspace", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  await expect(page.getByText("legacy warning")).toHaveCount(0);
});
