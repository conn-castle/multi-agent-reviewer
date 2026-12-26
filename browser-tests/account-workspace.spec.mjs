import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";
// Exercise the real website component/React with its account HTTP boundaries.
// Only Clerk's SDK action is mocked; this is not a real session-revocation test.
const { build } = createRequire(
  new URL("../website/package.json", import.meta.url),
)("esbuild");

const root = resolve(import.meta.dirname, "..");
let server, origin, directory;
test.beforeAll(async () => {
  directory = mkdtempSync(join(tmpdir(), "account-browser-"));
  const outfile = join(directory, "account.js");
  await build({
    stdin: {
      contents: `import React from 'react'; import {createRoot} from 'react-dom/client'; import AccountWorkspace from './components/AccountWorkspace'; const params=new URLSearchParams(location.search);
      const initial=params.has('preloaded') ? ${JSON.stringify({ workspace, trial: { status: "trial_not_started" }, installations: [] })} : params.has('preloaded-error') ? {error:'Saved account storage is unavailable.'} : undefined;
      createRoot(document.getElementById('app')).render(<AccountWorkspace name="Dashboard Tester" email="tester@example.invalid" initial={initial} />);`,
      resolveDir: join(root, "website"),
      loader: "tsx",
    },
    outfile,
    bundle: true,
    platform: "browser",
    jsx: "automatic",
    plugins: [
      {
        name: "clerk-action-boundary",
        setup(builder) {
          builder.onResolve({ filter: /^@clerk\/nextjs$/ }, () => ({
            path: "clerk",
            namespace: "fixture",
          }));
          builder.onLoad({ filter: /.*/, namespace: "fixture" }, () => ({
            contents: `import {cloneElement} from 'react'; export function SignOutButton({children,redirectUrl}) { return cloneElement(children,{onClick:()=>{sessionStorage.setItem('fixture-clerk-signout',redirectUrl);window.location.assign(redirectUrl)}}); }`,
            resolveDir: join(root, "website"),
            loader: "js",
          }));
        },
      },
    ],
  });
  const script = readFileSync(outfile);
  const styles = ["internal/branding/assets/notice.css", "website/app/globals.css", "website/app/account/account.css"]
    .map((file) => readFileSync(join(root, file), "utf8"))
    .join("\n");
  server = createServer((request, response) => {
    const path = new URL(request.url, "http://localhost").pathname;
    if (path === "/account.js") {
      response.writeHead(200, { "Content-Type": "text/javascript" });
      response.end(script);
    } else if (path === "/logo.svg") {
      response.writeHead(200, { "Content-Type": "image/svg+xml" });
      response.end(readFileSync(join(root, "website/public/logo.svg")));
    } else if (path === "/styles.css") {
      response.writeHead(200, { "Content-Type": "text/css" });
      response.end(styles);
    } else if (/^\/fonts\/(inter-variable\.woff2|sora-variable\.woff2|STIXTwoText-Regular\.woff2)$/.test(path)) {
      response.writeHead(200, { "Content-Type": "font/woff2" });
      response.end(readFileSync(join(root, "website/public", path.slice(1))));
    } else if (path === "/account") {
      response.writeHead(200, { "Content-Type": "text/html" });
      response.end(
        '<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/styles.css"><div id="app"></div><script src="/account.js"></script>',
      );
    } else if (path === "/") {
      response.writeHead(200, { "Content-Type": "text/html" });
      response.end("<h1>Sign-out action requested</h1>");
    } else {
      response.writeHead(404);
      response.end();
    }
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  if (server) await new Promise((done) => server.close(done));
  if (directory) rmSync(directory, { recursive: true, force: true });
});

const workspace = {
  account: {
    id: "new-account",
    owner: "fixture-user",
    revision: 0,
    use: null,
    createdAt: "2026-10-16T00:00:00Z",
  },
  github: [],
};
async function responses(page, mode, trial = { status: "trial_not_started" }) {
  await page.route("**/api/account/installations/*/progress", (r) =>
    r.fulfill({
      json: {
        supported: false,
        progress: null,
        server_time: new Date().toISOString(),
      },
    }),
  );
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({ json: { installations: [] } }),
  );
  await page.route("**/api/account/license", (route) =>
    route.fulfill({
      json:
        mode === "malformed" ? {} : { trial },
    }),
  );
  await page.route("**/api/account/billing", (route) =>
    route.fulfill({
      json: {
        accountId: workspace.account.id,
        accountRevision: workspace.account.revision,
        licenseStatus: trial.status,
        billingLicense: null,
        trial,
        selectedAccounts: [],
        paidCapacity: 0,
        reusableSeats: 0,
        scheduledQuantity: null,
        cancelAtPeriodEnd: false,
        currentPeriodStart: null,
        currentPeriodEnd: null,
        recoveryEndsAt: null,
        currency: "usd",
        unitAmountCents: 500,
        pendingSeats: [],
        staleReason: null,
      },
    }),
  );
  await page.route("**/api/account", (route) => {
    if (mode === "pending") return; // Browser navigation cancels this deliberately held request.
    return route.fulfill(
      mode === "failed"
        ? {
            status: 503,
            json: { message: "Saved account storage is unavailable." },
          }
        : { json: workspace },
    );
  });
}
async function openProfile(page) {
  const trigger = page.getByRole("button", {
    name: "Dashboard Tester",
    exact: true,
  });
  await expect(trigger).toBeVisible();
  if ((await trigger.getAttribute("aria-expanded")) !== "true")
    await trigger.click();
  await expect(trigger).toHaveAttribute("aria-expanded", "true");
}
test("a confirmed seat selection stays usable when unrelated follow-up reads would fail", async ({
  page,
}) => {
  await responses(page, "new");
  const existing = {
    id: 101,
    login: "existing",
    name: "Existing",
    email: null,
  };
  const added = { id: 102, login: "added", name: "Added", email: null };
  let saved = false;
  await page.route("**/api/account", (route) =>
    route.fulfill(
      saved
        ? { status: 503, json: { message: "Follow-up reads unavailable." } }
        : { json: { ...workspace, github: [existing] } },
    ),
  );
  await page.route("**/api/account/github/lookup", (route) =>
    route.fulfill({ json: { profile: added } }),
  );
  await page.route("**/api/account/github/add", (route) => {
    saved = true;
    return route.fulfill({
      json: {
        account: { ...workspace.account, revision: 1 },
        github: [existing, added],
      },
    });
  });
  await page.goto(origin + "/account#accounts");
  await page.getByRole("button", { name: "+ Add GitHub account" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("textbox", { name: "GitHub username" }).fill("added");
  await dialog
    .getByRole("button", { name: "Look up account", exact: true })
    .click();
  await expect(
    dialog.getByRole("button", { name: "Select account", exact: true }),
  ).toBeVisible();
  // The tallest state still opens with its title and close control on screen.
  for (const [width, height] of [
    [390, 844],
    [320, 568],
  ]) {
    await page.setViewportSize({ width, height });
    const title = await dialog
      .getByRole("heading", { name: "Add GitHub account", exact: true })
      .boundingBox();
    expect(title.y).toBeGreaterThanOrEqual(0);
    await expect(
      dialog.getByRole("button", { name: "Close dialog", exact: true }),
    ).toBeInViewport();
  }
  await dialog
    .getByRole("button", { name: "Select account", exact: true })
    .click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("status")).toHaveText(
    "@added is selected. No payment or trial started.",
  );
  await expect(
    page.getByRole("table", { name: "Selected GitHub accounts" }),
  ).toContainText("@added");
  await expect(page.getByRole("alert")).toHaveCount(0);
});
async function signOut(page) {
  await openProfile(page);
  const button = page.getByRole("button", { name: "Sign out", exact: true });
  await expect(button).toBeVisible();
  await expect(button).toBeEnabled();
  await button.click();
  await expect(page).toHaveURL(origin + "/");
  expect(
    await page.evaluate(() => sessionStorage.getItem("fixture-clerk-signout")),
  ).toBe("/");
  await expect(
    page.getByRole("heading", { name: "Sign-out action requested" }),
  ).toBeVisible();
}
for (const width of [1280, 390]) {
  test(`new account loads and can sign out (${width}px)`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await responses(page, "new");
    await page.goto(origin + "/account#account");
    await expect(
      page.getByRole("heading", { name: "Account settings", exact: true }),
    ).toBeVisible();
    await expect(page.getByRole("alert")).toHaveCount(0);
    await expect(
      page.getByRole("main").getByText("tester@example.invalid"),
    ).toBeVisible();
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await signOut(page);
  });
  test(`account API failure leaves sign-out usable on every view (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    await responses(page, "failed");
    await page.goto(origin + "/account#account");
    await expect(page.getByRole("alert")).toContainText(
      "Saved account storage is unavailable.",
    );
    for (const name of [
      "Home",
      "Licensed accounts",
      "Billing",
      "Installations",
      "Account settings",
    ]) {
      await page
        .getByRole("navigation", { name: "Account navigation" })
        .getByRole("link", { name, exact: true })
        .click();
      await openProfile(page);
      await expect(
        page.getByRole("button", { name: "Sign out", exact: true }),
      ).toBeEnabled();
      await page.keyboard.press("Escape");
    }
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await signOut(page);
  });
}
test("sign-out works while saved account requests are still pending", async ({
  page,
}) => {
  await responses(page, "pending");
  await page.goto(origin + "/account#account");
  await expect(page.getByRole("status")).toHaveText(
    "Loading your saved account…",
  );
  await signOut(page);
});
test("malformed license response stays an error, with sign-out available", async ({
  page,
}) => {
  await responses(page, "malformed");
  await page.goto(origin + "/account#account");
  await expect(page.getByRole("alert")).toContainText(
    "Account state could not be confirmed",
  );
  await expect(
    page.getByRole("button", { name: "Change license type" }),
  ).toHaveCount(0);
  await signOut(page);
});

for (const width of [1280, 390]) {
  test(`profile popup toggles, dismisses, and keeps avatar centered (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    await responses(page, "new");
    await page.goto(origin + "/account#account");
    const trigger = page.getByRole("button", {
      name: "Dashboard Tester",
      exact: true,
    });
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await expect(
      page.getByRole("button", { name: "Sign out", exact: true }),
    ).toBeHidden();
    // The avatar must remain circular with its text centered, and the name on one line.
    const geometry = await trigger.evaluate((button) => {
      const avatar = button.querySelector(".user-mark").getBoundingClientRect();
      const text = button
        .querySelector(".user-mark > span")
        .getBoundingClientRect();
      const name = button.querySelector(".profile-name");
      return {
        width: avatar.width,
        height: avatar.height,
        dx: Math.abs((text.left + text.right - avatar.left - avatar.right) / 2),
        dy: Math.abs((text.top + text.bottom - avatar.top - avatar.bottom) / 2),
        // Long names may truncate; the accessible button keeps the full name.
        nameSingleLine: name.scrollHeight <= name.clientHeight,
      };
    });
    expect(geometry.width).toBe(32);
    expect(geometry.height).toBe(32);
    expect(geometry.dx).toBeLessThan(1);
    expect(geometry.dy).toBeLessThan(1);
    expect(geometry.nameSingleLine).toBe(true);
    await openProfile(page);
    await trigger.click();
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await trigger.focus();
    await page.keyboard.press("Enter");
    await expect(
      page.getByRole("button", { name: "Sign out", exact: true }),
    ).toBeVisible();
    await page.keyboard.press("Tab");
    await expect(
      page.getByRole("button", { name: "Sign out", exact: true }),
    ).toBeFocused();
    await page.keyboard.press("Escape");
    await expect(trigger).toBeFocused();
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await openProfile(page);
    await page
      .getByRole("heading", { name: "Installation use", exact: true })
      .click();
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await openProfile(page);
    await page
      .getByRole("navigation", { name: "Account navigation" })
      .getByRole("link", { name: "Home", exact: true })
      .focus();
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await openProfile(page);
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
  });
}

test("installation use edits identify one installation, require non-commercial confirmation and retain errors", async ({
  page,
}) => {
  await responses(page, "new");
  let items = [
    {
      id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
      label: "Personal",
      status: "connected",
      use: "noncommercial",
      revision: 0,
      created_at: "2026-10-21T12:00:00Z",
      aws_stage: null,
      cleanup_available: false,
    },
    {
      id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
      label: "Work",
      status: "connected",
      use: "commercial",
      revision: 0,
      created_at: "2026-10-21T12:00:00Z",
      aws_stage: null,
      cleanup_available: false,
    },
  ];
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({ json: { installations: items } }),
  );
  const edits = [];
  await page.route("**/api/account/installations/use", async (r) => {
    const body = r.request().postDataJSON();
    edits.push(body);
    if (edits.length === 1) {
      items = items.map((i) =>
        i.id === body.installation_id
          ? { ...i, use: body.use, revision: i.revision + 1 }
          : i,
      );
      await r.fulfill({ json: { installations: items } });
    } else
      await r.fulfill({
        status: 503,
        json: { message: "Saved installation storage is unavailable." },
      });
  });
  await page.goto(origin + "/account#installations");
  await page
    .getByRole("button", {
      name: "Change license type for Personal",
      exact: true,
    })
    .click();
  let dialog = page.getByRole("dialog");
  await dialog.getByRole("radio", { name: /^Commercial/ }).check();
  await dialog
    .getByRole("button", { name: "Save license type", exact: true })
    .click();
  await expect(dialog).toBeHidden();
  expect(edits[0]).toEqual({
    installation_id: items[0].id,
    confirmed: true,
    use: "commercial",
    revision: 0,
  });
  await expect(
    page.getByRole("row").filter({
      has: page.getByRole("button", {
        name: "Change license type for Work",
        exact: true,
      }),
    }),
  ).toContainText("Commercial");
  await page
    .getByRole("button", {
      name: "Change license type for Personal",
      exact: true,
    })
    .click();
  dialog = page.getByRole("dialog");
  await dialog.getByRole("radio", { name: /^Non-commercial/ }).check();
  await expect(
    dialog.getByRole("button", { name: "Save license type", exact: true }),
  ).toBeDisabled();
  await dialog
    .getByRole("checkbox", {
      name: "I confirm this installation will be used only for non-commercial purposes.",
    })
    .check();
  await dialog
    .getByRole("button", { name: "Save license type", exact: true })
    .click();
  await expect(dialog.getByRole("alert")).toContainText(
    "Saved installation storage is unavailable.",
  );
  await expect(dialog.getByRole("alert")).toContainText(
    "We checked your saved license: Commercial.",
  );
  await expect(dialog).toBeVisible();
  expect(edits[1].revision).toBe(1);
  const table = page.getByRole("table", {
    name: "AWS installations",
  });
  await expect(table).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(1);
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(table).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await page
    .getByRole("button", { name: "Change license type for Work", exact: true })
    .click();
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveCount(0);
  await page
    .getByRole("dialog")
    .getByRole("radio", { name: /^Non-commercial/ })
    .check();
  await page.getByRole("dialog").getByRole("checkbox").check();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Save license type", exact: true })
    .click();
  await expect(page.getByRole("dialog").getByRole("alert")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toBeHidden();
  await expect(table).toBeVisible();
  await page
    .getByRole("button", {
      name: "Change license type for Personal",
      exact: true,
    })
    .click();
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveCount(0);
});

for (const width of [1280, 390]) {
  test(`server-loaded account is usable immediately without browser account requests (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    const requests = [];
    await page.route("**/api/account**", (route) => {
      requests.push(route.request().url());
      return route.abort();
    });
    await page.goto(origin + "/account?preloaded=1");
    await expect(
      page.getByRole("heading", { name: "Home", exact: true }),
    ).toBeVisible();
    await expect(page.getByRole("status")).toHaveCount(0);
    await expect(page.getByRole("alert")).toHaveCount(0);
    await expect(
      page.getByRole("link", { name: "Billing", exact: true }),
    ).toHaveCount(0);
    await expect(
      page.getByText("Trial not started", { exact: true }),
    ).toHaveCount(0);
    await page
      .getByRole("navigation", { name: "Account navigation" })
      .getByRole("link", { name: "Installations", exact: true })
      .click();
    await expect(
      page.getByRole("heading", {
        name: "Your first installation starts here.",
        exact: true,
      }),
    ).toBeVisible();
    expect(requests).toEqual([]);
  });
}
test("server account-load failure preserves recovery and sign-out", async ({
  page,
}) => {
  await responses(page, "new");
  await page.goto(origin + "/account?preloaded-error=1");
  await expect(page.getByRole("alert")).toContainText(
    "Saved account storage is unavailable.",
  );
  await page
    .getByRole("button", { name: "Refresh saved account", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Home", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await signOut(page);
});

const installation = {
  id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
  label: "Personal AWS",
  status: "connected",
  created_at: "2026-10-21T12:00:00Z",
  aws_stage: null,
  cleanup_available: false,
  use: "noncommercial",
  revision: 0,
};
async function savedInstallations(
  page,
  items,
  trial = { status: "trial_not_started" },
) {
  await responses(page, "new", trial);
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({ json: { installations: items } }),
  );
}
for (const width of [1280, 390]) {
  test(`first-time Home gives one setup action and keeps commercial controls out of the way (${width}px)`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 });
    await responses(page, "new");
    await page.goto(origin + "/account");
    await expect(
      page.getByRole("heading", { name: "Home", exact: true }),
    ).toBeVisible();
    await expect(
      page.getByRole("heading", {
        name: "Get ready for your first review",
        exact: true,
      }),
    ).toBeVisible();
    const steps = page.getByRole("list", { name: "Setup steps" });
    await expect(steps.getByRole("listitem")).toHaveCount(3);
    await expect(steps.locator('[aria-current="step"]')).toContainText(
      "Install in AWS",
    );
    await expect(
      page.getByRole("link", { name: "Install in AWS" }),
    ).toHaveAttribute("href", "/install");
    await expect(
      page.getByRole("heading", { name: "Already running MAR?", exact: true }),
    ).toBeVisible();
    await expect(
      page.getByText("Connect MAR account", { exact: true }),
    ).toBeVisible();
    await expect(
      page.getByRole("link", { name: "Billing", exact: true }),
    ).toHaveCount(0);
    await expect(
      page.getByRole("link", { name: "Licensed accounts", exact: true }),
    ).toHaveCount(0);
    await expect(page.getByText(/14-day trial/)).toHaveCount(0);
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await page.evaluate(() => {
      location.hash = "unknown-view";
    });
    await expect(
      page.getByRole("heading", { name: "Home", exact: true }),
    ).toBeVisible();
    await page.evaluate(() => {
      location.hash = "billing";
    });
    await expect(
      page.getByRole("heading", { name: "Billing", exact: true }),
    ).toBeVisible();
    await expect(
      page.getByText("Trial not started", { exact: true }),
    ).toHaveCount(0);
    await expect(page.getByRole("button", { name: /Subscribe/ })).toHaveCount(
      0,
    );
  });
}
for (const status of [
  "unlinked",
  "pending",
  "connected",
  "disconnected",
  "connection_incomplete",
]) {
  test(`Home uses saved ${status} status without claiming private provider readiness`, async ({
    page,
  }) => {
    await savedInstallations(page, [{ ...installation, status, cleanup_available: ["unlinked", "pending", "connection_incomplete"].includes(status), ...(status==="unlinked"?{selection:{administrator:{id:123,login:"setup-admin"},awsAccountId:"012345678901",region:"us-east-1"}}:{}) }]);
    await page.goto(origin + "/account");
    await expect(page.getByText(status === "unlinked" ? "AWS account 012345678901, us-east-1" : "Personal AWS", { exact: true })).toBeVisible();
    await expect(
      page.getByRole("link", { name: "Billing", exact: true }),
    ).toHaveCount(0);
    if (status === "connected") {
      await expect(page.getByRole("heading", { name: "Your workspace" })).toBeVisible();
      await expect(page.getByText(/Continue setup|Pick up where you left off/)).toHaveCount(0);
      await expect(page.getByRole("link", { name: "Manage installations" })).toHaveAttribute("href", "#installations");
      await expect(page.getByRole("link", { name: "Open installation guide" })).toHaveAttribute("href", `/install?installation=${installation.id}&step=continue`);
      return;
    }
    await expect(page.getByRole("heading", { name: "Pick up where you left off" })).toBeVisible();
    if (status === "unlinked") {
      await expect(
        page.getByRole("link", { name: "Continue installation", exact: true }),
      ).toHaveAttribute(
        "href",
        `/install?installation=${installation.id}&step=continue`,
      );
      await expect(
        page.getByText("Awaiting AWS setup", { exact: true }),
      ).toBeVisible();
      await expect(
        page
          .getByRole("list", { name: "Setup steps" })
          .locator('[aria-current="step"]'),
      ).toContainText("Install in AWS");
    } else {
      await expect(
        page
          .getByRole("list", { name: "Setup steps" })
          .locator('[aria-current="step"]'),
      ).toContainText("Connect accounts");
      const action = page.getByRole("link", {
        name: "Continue in AWS",
        exact: true,
      });
      await expect(action).toHaveAttribute(
        "href",
        `/install?installation=${installation.id}&step=continue`,
      );
      await expect(
        page.getByRole("link", { name: /Try a review/ }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: /Try a review/ }),
      ).toHaveCount(0);
    }
  });
}
test("multiple installations have an explicit selection and retain their own continuation URLs", async ({
  page,
}) => {
  await savedInstallations(page, [
    installation,
    {
      ...installation,
      id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
      label: "Work AWS",
      status: "unlinked",
      aws_stage: "aws_complete",
      selection:{administrator:{id:123,login:"setup-admin"},awsAccountId:"012345678901",region:"us-east-1"},
      use: "commercial",
    },
  ]);
  await page.goto(origin + "/account");
  await expect(
    page.getByRole("link", { name: "Open installation guide", exact: true }),
  ).toBeVisible();
  await page
    .getByRole("combobox", { name: "Installation", exact: true })
    .selectOption("8a9683eb-20a2-4004-8db1-6ce6e098f980");
  await expect(
    page.getByRole("link", { name: "Continue installation", exact: true }),
  ).toHaveAttribute(
    "href",
    "/install?installation=8a9683eb-20a2-4004-8db1-6ce6e098f980&step=continue",
  );
  await expect(page.getByText("MAR account connected")).toHaveCount(0);
  await expect(page.getByText(/AWS setup complete · MAR connection unconfirmed/)).toBeVisible();
  await expect(
    page.getByRole("link", { name: "Billing", exact: true }),
  ).toHaveCount(0);
});
test("commercial linking exposes licensed accounts and billing without making either the landing page", async ({
  page,
}) => {
  await savedInstallations(page, [{ ...installation, use: "commercial" }]);
  await page.goto(origin + "/account");
  await expect(
    page.getByRole("heading", { name: "Home", exact: true }),
  ).toBeVisible();
  await page
    .getByRole("link", { name: "Licensed accounts", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Commercial licensing", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Your first commercial review starts the 14-day trial", {
      exact: true,
    }),
  ).toBeVisible();
  await page
    .getByRole("navigation", { name: "Account navigation" })
    .getByRole("link", { name: "Billing", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Billing", exact: true }),
  ).toBeVisible();
});
test("trial history remains accessible when no commercial installation is connected", async ({
  page,
}) => {
  await savedInstallations(page, [], {
    status: "trial_expired",
    trial_started_at: "2026-09-01T00:00:00Z",
    trial_ends_at: "2026-09-15T00:00:00Z",
  });
  await page.route("**/api/account/billing", r => r.fulfill({ status: 503, json: { message: "Billing unavailable" } }));
  await page.goto(origin + "/account#billing");
  await expect(page.getByText("Billing request could not be completed")).toBeVisible();
  await page.getByRole("link", { name: "Select accounts to subscribe" }).click();
  await expect(page.getByRole("button", { name: "+ Add GitHub account" })).toBeVisible();
  await expect(page.getByText(/Could not confirm commercial licensing/)).toBeVisible();
  await expect(page.getByText("Your original 14-day trial has ended")).toHaveCount(0);
  await expect(
    page.getByRole("link", { name: "Billing", exact: true }),
  ).toBeVisible();
});
test("installation edits immediately update commercial navigation and survive returning Home", async ({
  page,
}) => {
  await savedInstallations(page, [{ ...installation, use: "commercial" }]);
  await page.route("**/api/account/installations/use", (r) =>
    r.fulfill({ json: { installations: [{ ...installation, revision: 1 }] } }),
  );
  await page.goto(origin + "/account#installations");
  await page
    .getByRole("button", {
      name: "Change license type for Personal AWS",
      exact: true,
    })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("radio", { name: /^Non-commercial/ }).check();
  await dialog
    .getByRole("checkbox", {
      name: "I confirm this installation will be used only for non-commercial purposes.",
    })
    .check();
  await dialog
    .getByRole("button", { name: "Save license type", exact: true })
    .click();
  await expect(dialog).toBeHidden();
  await expect(
    page.getByRole("link", { name: "Billing", exact: true }),
  ).toHaveCount(0);
  await page.getByRole("link", { name: "Home", exact: true }).click();
  await expect(
    page.getByText("MAR account connected", { exact: true }),
  ).toBeVisible();
  await page
    .getByRole("navigation", { name: "Account navigation" })
    .getByRole("link", { name: "Installations", exact: true })
    .click();
  await expect(
    page.getByRole("cell").filter({ hasText: /Non-commercial.*Free/ }),
  ).toBeVisible();
});
for (const mode of ["unavailable", "malformed"]) {
  test(`installation metadata ${mode} remains an actionable error and can recover`, async ({
    page,
  }) => {
    await responses(page, "new");
    await page.route("**/api/account/installations", (r) =>
      r.fulfill(
        mode === "unavailable"
          ? {
              status: 503,
              json: { message: "Installation storage is unavailable." },
            }
          : { json: { installations: [{ id: "invalid" }] } },
      ),
    );
    await page.goto(origin + "/account");
    await expect(page.getByRole("alert")).toContainText(
      "Account state could not be confirmed",
    );
    await expect(
      page.getByRole("link", { name: "Install in AWS" }),
    ).toHaveCount(0);
    await page.unroute("**/api/account/installations");
    await page.route("**/api/account/installations", (r) =>
      r.fulfill({ json: { installations: [] } }),
    );
    await page
      .getByRole("button", { name: "Refresh saved account", exact: true })
      .click();
    await expect(
      page.getByRole("heading", {
        name: "Get ready for your first review",
        exact: true,
      }),
    ).toBeVisible();
  });
}

for (const outcome of ["committed", "conflict"]) {
  test(`license save ${outcome} reconciles automatically without repeating the write`, async ({
    page,
  }) => {
    let saved = {
      ...installation,
      status: "connected",
      use: "noncommercial",
      revision: 0,
      created_at: "2026-10-21T12:00:00Z",
      aws_stage: null,
    };
    await savedInstallations(page, [saved]);
    let posts = 0,
      reads = 0;
    await page.route("**/api/account/installations", (r) => {
      reads++;
      return r.fulfill({ json: { installations: [saved] } });
    });
    const revisions = [];
    await page.route("**/api/account/installations/use", (r) => {
      posts++;
      revisions.push(r.request().postDataJSON().revision);
      if (posts === 2) {
        saved = { ...saved, use: "commercial", revision: 8 };
        return r.fulfill({ json: { installations: [saved] } });
      }
      if (outcome === "committed") {
        saved = { ...saved, use: "commercial", revision: 1 };
        return r.abort("failed");
      }
      if (outcome === "conflict") {
        saved = { ...saved, revision: 7 };
        return r.fulfill({
          status: 409,
          json: { message: "The saved installation changed." },
        });
      }
      throw new Error("Unexpected recovery scenario");
    });
    await page.goto(origin + "/account#installations");
    await page
      .getByRole("button", { name: "Change license type for Personal AWS" })
      .click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("radio", { name: /^Commercial/ }).check();
    await dialog
      .getByRole("button", { name: "Save license type", exact: true })
      .click();
    if (outcome === "committed") {
      await expect(dialog).toBeHidden();
      await expect(
        page.getByRole("cell").filter({ hasText: "Commercial" }),
      ).not.toContainText("0 billed seats");
    } else {
      await expect(dialog.getByRole("alert")).toContainText(
        "We checked your saved license: Non-commercial.",
      );
      await expect(
        dialog.getByRole("radio", { name: /^Commercial/ }),
      ).toBeChecked();
    }
    expect(posts).toBe(1);
    expect(reads).toBeGreaterThan(1);
    if (outcome === "conflict") {
      await dialog
        .getByRole("button", { name: "Save license type", exact: true })
        .click();
      await expect(dialog).toBeHidden();
      expect(revisions).toEqual([0, 7]);
    }
  });
}

test("commercial seat counts remain account-wide and the license dialog opens shared seat management without saving", async ({
  page,
}) => {
  await savedInstallations(page, [
    { ...installation, label: "Work one", use: "commercial" },
    {
      ...installation,
      id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
      label: "Work two",
      use: "commercial",
    },
  ]);
  await page.route("**/api/account", (r) =>
    r.fulfill({
      json: {
        ...workspace,
        github: [
          { id: 101, login: "one", name: null, email: null },
          { id: 102, login: "two", name: null, email: null },
        ],
      },
    }),
  );
  const writes = [];
  page.on("request", (r) => {
    if (r.method() === "POST") writes.push(r.url());
  });
  await page.goto(origin + "/account#installations");
  for (const label of ["Work one", "Work two"]) {
    const row = page
      .getByRole("row")
      .filter({ has: page.getByText(label, { exact: true }) });
    await expect(row).toContainText("Commercial");
    await expect(row).not.toContainText("0 billed seats");
  }
  await expect(
    page.getByText(
      /Billed seats are shared across commercial installations.*2 GitHub accounts selected/,
    ),
  ).toBeVisible();
  await page
    .getByRole("button", {
      name: "Change license type for Work one",
      exact: true,
    })
    .click();
  await page
    .getByRole("dialog")
    .getByRole("link", { name: "Manage licensed accounts →", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Licensed accounts", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("dialog")).toBeHidden();
  expect(writes).toEqual([]);
});

for (const unfinishedStatus of ["unlinked", "connection_incomplete"]) test(`unfinished ${unfinishedStatus} installation details and cleanup stay usable on a phone`, async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await savedInstallations(page, [
    {
      ...installation,
      status: unfinishedStatus,
      cleanup_available: true,
      selection: {
        administrator: { id: 77, login: "setup-admin" },
        awsAccountId: "012345678901",
        region: "us-east-1",
      },
      created_at: "2026-10-18T12:00:00Z",
    },
  ]);
  const writes = [];
  page.on("request", (r) => {
    if (r.method() === "POST") writes.push(r.url());
  });
  await page.goto(origin + "/account#installations");
  const table = page.getByRole("table", { name: "AWS installations" });
  for (const detail of [
    "012345678901",
    "us-east-1",
    "@setup-admin",
    "Non-commercial",
  ])
    await expect(table).toContainText(detail);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
  await expect(page.getByRole("link", {name: "Clean up setup", exact: true})).toHaveAttribute("href", `/install?installation=${installation.id}&step=cleanup`);
  const trigger = page.getByRole("button", {
    name: `${unfinishedStatus === "unlinked" ? "Waiting for AWS" : "Connection incomplete"}. View details for AWS account 012345678901, us-east-1`,
    exact: true,
  });
  await trigger.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toBeVisible();
  await expect(page).toHaveURL(origin + "/account#installations");
  await dialog.getByRole("heading").first().click();
  await expect(dialog).toBeVisible();
  await page.mouse.click(5, 5);
  await expect(dialog).toBeHidden();
  await expect(trigger).toBeFocused();
  expect(writes).toEqual([]);
});

for (const reconnectStatus of ["pending", "connection_incomplete"]) test(`a previously connected ${reconnectStatus} reconnect offers no unfinished-setup cleanup`, async ({
  page,
}) => {
  await savedInstallations(page, [
    { ...installation, status: reconnectStatus, cleanup_available: false },
  ]);
  await page.goto(origin + "/account#installations");
  const table = page.getByRole("table", { name: "AWS installations" });
  await expect(table).toContainText("Personal AWS");
  await expect(page.getByRole("link", { name: "Clean up setup", exact: true })).toHaveCount(0);
});

for (const width of [1280, 390]) test("attention preserves completed steps and recovery follows live progress ("+width+"px)", async ({ page }) => {
  await page.setViewportSize({ width, height: 844 });
  await page.clock.install();
  const saved = {
    ...installation, status: "unlinked", aws_stage: "needs_attention", cleanup_available: true,
    selection: { administrator: { id: 77, login: "setup-admin" }, awsAccountId: "012345678901", region: "us-east-1" },
    created_at: "2026-10-23T12:00:00Z",
  };
  await savedInstallations(page, [saved]);
  let progress = {
    stage: "needs_attention", reason: "review_infrastructure_failed", completed_steps: 2,
    sequence: 6, observed_at: new Date().toISOString(), received_at: new Date().toISOString(),
  };
  await page.route("**/api/account/installations/*/progress", r => r.fulfill({ json: { progress, server_time: new Date().toISOString() } }));
  await page.goto(origin + "/account#installations");
  // The row and the details agree on where recovery is.
  await expect(page.getByRole("link", { name: "View recovery steps →", exact: true })).toHaveAttribute("href", "/install?installation=" + saved.id + "&step=continue");
  await page.getByRole("button", { name: /^Needs attention\. View details/ }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.locator(".installation-progress-steps .complete")).toHaveCount(2);
  await expect(dialog.locator(".installation-progress-steps .blocked")).toContainText("Finish setup");
  await expect(dialog.getByRole("heading", { name: "Review resources need attention" })).toBeVisible();
  await expect(dialog.getByText("Your dashboard and GitHub connection are ready.", { exact: false })).toBeVisible();
  await expect(dialog.getByRole("heading", { name: "Your next step", exact: true })).toBeVisible();
  // The next step names where recovery actually is, not this dialog.
  await expect(dialog.locator(".installation-recovery-next")).toContainText("Open ContinueSetup from your AWS setup stack Outputs");
  await expect(dialog.getByText(/Retry Finish setup once it’s fixed and any rollback ends/)).toBeVisible();
  await expect(dialog.getByRole("link", { name: "View recovery steps →", exact: true })).toHaveAttribute("href", "/install?installation=" + saved.id + "&step=continue");
  await expect(dialog.getByRole("link", { name: "View recovery steps →", exact: true })).toBeInViewport();
  await expect(dialog.locator(".installation-recovery-next")).toBeInViewport({ ratio: 1 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  // An old report keeps its confirmed steps but gives no stale retry advice.
  progress = { ...progress, received_at: new Date(Date.now() - 240000).toISOString() };
  await page.clock.runFor(15001);
  await expect(dialog.getByRole("heading", { name: "Waiting for a fresh AWS update", exact: true })).toBeVisible();
  await expect(dialog.locator(".installation-progress-steps .complete")).toHaveCount(2);
  await expect(dialog.locator(".installation-recovery-next")).toContainText("Open ContinueSetup from your AWS setup stack Outputs to check the current state, and follow its instructions before any retry.");
  await expect(dialog.locator(".installation-recovery-next")).not.toContainText("Retry Finish setup");
  await dialog.getByRole("button", { name: "Refresh status", exact: true }).focus();
  progress = { ...progress, stage: "completing", reason: undefined, sequence: 7, received_at: new Date().toISOString() };
  await page.clock.runFor(15001);
  await expect(dialog.locator("#installation-progress-title")).toHaveText("Finishing AWS setup");
  await expect(dialog.locator(".installation-progress-steps .complete")).toHaveCount(2);
  await expect(dialog.locator(".installation-progress-steps .blocked")).toHaveCount(0);
  await expect(dialog.getByRole("button", { name: "Refresh status", exact: true })).toBeFocused();
  await expect(dialog.getByRole("button", { name: "Refresh status", exact: true })).toHaveText("↻ Refresh status");
  progress = { ...progress, stage: "aws_complete", sequence: 8, completed_steps: 3 };
  await page.clock.runFor(15001);
  await expect(dialog.locator("#installation-progress-title")).toHaveText("AWS setup complete");
  await expect(dialog.locator(".installation-progress-steps .complete")).toHaveCount(3);
  await expect(dialog.getByRole("region", { name: "Installation status" })).toHaveCSS("background-color", "rgb(238, 244, 233)");
  // The account page has no verified dashboard link; it opens the guide.
  await expect(dialog.getByRole("link", { name: "Open installation →", exact: true })).toBeInViewport();
  // The row agrees: no unfinished-setup cleanup or Continue setup after completion.
  await dialog.getByRole("button", { name: "Close", exact: true }).click();
  await expect(page.getByRole("link", { name: "Open installation →", exact: true })).toHaveAttribute("href", "/install?installation=" + saved.id + "&step=continue");
  await expect(page.getByRole("link", { name: "Continue setup →", exact: true })).toHaveCount(0);
  await expect(page.getByRole("link", { name: "Clean up setup", exact: true })).toHaveCount(0);
});

test("a disconnected installation shows its current connection, not its earlier AWS completion", async ({ page }) => {
  const saved = {
    ...installation, status: "disconnected", aws_stage: "aws_complete",
    selection: { administrator: { id: 77, login: "setup-admin" }, awsAccountId: "012345678901", region: "us-east-1" },
  };
  await savedInstallations(page, [saved]);
  const now = new Date().toISOString();
  await page.route("**/api/account/installations/*/progress", r => r.fulfill({ json: { progress: { stage: "aws_complete", completed_steps: 3, sequence: 9, observed_at: now, received_at: now }, server_time: now } }));
  await page.goto(origin + "/account#installations");
  const manage = page.getByRole("link", { name: "Manage →", exact: true });
  await expect(page.getByRole("link", { name: "Can’t open dashboard?" })).toHaveCount(0);
  await expect(manage).toHaveAttribute("href", "/install?installation=" + saved.id + "&step=continue");
  await expect(manage).not.toHaveAttribute("target");
  await page.getByRole("button", { name: /^Disconnected\. View details/ }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.locator(".installation-progress-steps .complete")).toHaveCount(3);
  await expect(dialog.getByText("MAR account: Disconnected", { exact: true })).toBeVisible();
  await expect(dialog.getByText("Linked automatically", { exact: false })).toHaveCount(0);
  await expect(dialog.getByRole("link", { name: "Manage installation →", exact: true })).toBeVisible();
});


test("installation list distinguishes installed accounts from the shared installer and opens each dashboard directly", async ({ page }) => {
  const personal = {
    ...installation,
    selection: { administrator: { id: 77, login: "setup-admin" }, awsAccountId: "012345678901", region: "us-east-1" },
    details: { github_account: { id: 101, login: "personal-user", type: "User" }, dashboard_url: "https://personal123.lambda-url.us-east-1.on.aws/" },
  };
  const organization = {
    ...personal, id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
    selection: { ...personal.selection, awsAccountId: "012345678902" },
    details: { github_account: { id: 102, login: "example-org", type: "Organization" }, dashboard_url: "https://org123.lambda-url.us-east-1.on.aws/" },
  };
  await savedInstallations(page, [personal, organization]);
  await page.goto(origin + "/account");
  await expect(page.getByRole("link", { name: "Open workspace" })).toHaveAttribute("href", personal.details.dashboard_url);
  await page.goto(origin + "/account#installations");
  const table = page.getByRole("table", { name: "AWS installations" });
  for (const item of [personal, organization]) {
    const row = table.getByRole("row").filter({ hasText: item.selection.awsAccountId });
    await expect(row.getByText("@" + item.details.github_account.login, { exact: true })).toBeVisible();
    await expect(row.getByText("Setup admin: @setup-admin", { exact: true })).toBeVisible();
    const manage = row.getByRole("link", { name: "Manage ↗", exact: true });
    await expect(manage).toHaveAttribute("href", item.details.dashboard_url);
    await expect(manage).toHaveAttribute("target", "_blank");
    await expect(manage).toHaveAttribute("rel", "noopener noreferrer");
    await expect(row.getByRole("link", { name: "Can’t open dashboard?" })).toHaveAttribute("href", "/install?installation=" + item.id);
  }
  await page.context().route(organization.details.dashboard_url, route => route.fulfill({ contentType: "text/html", body: "<h1>Organization workspace</h1>" }));
  const popup = page.waitForEvent("popup");
  await table.getByRole("row").filter({ hasText: "012345678902" }).getByRole("link", { name: "Manage ↗", exact: true }).click();
  const dashboard = await popup;
  await expect(dashboard).toHaveURL(organization.details.dashboard_url);
  await expect(dashboard.getByRole("heading", { name: "Organization workspace" })).toBeVisible();
});

for (const status of ["pending", "disconnected", "connection_incomplete"]) {
  test(`preserved dashboard details open the deployed workspace while ${status}`, async ({ page }) => {
    const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
    await savedInstallations(page, [{ ...installation, status, cleanup_available: false, details: { github_account: { id: 101, login: "installed-org", type: "Organization" }, dashboard_url: dashboard } }]);
    async function expectDashboardLinks(container, name) {
      const action = container.getByRole("link", { name, exact: true });
      await expect(action).toHaveAttribute("href", dashboard);
      await expect(action).toHaveAttribute("target", "_blank");
      await expect(action).toHaveAttribute("rel", "noopener noreferrer");
      await expect(container.getByRole("link", { name: "Can’t open dashboard?" })).toHaveAttribute("href", "/install?installation=" + installation.id);
    }
    await page.goto(origin + "/account");
    await expectDashboardLinks(page, "Continue in AWS");
    await page.goto(origin + "/account#installations");
    const row = page.getByRole("table", { name: "AWS installations" }).getByRole("row").filter({ hasText: "@installed-org" });
    await expectDashboardLinks(row, status === "disconnected" ? "Manage ↗" : "Continue setup ↗");
    await row.getByRole("button", { name: /View details/ }).click();
    await expectDashboardLinks(page.getByRole("dialog"), status === "disconnected" ? "Manage installation ↗" : "Continue setup ↗");
  });
}

test("central installation displays last-reported versions and exactly one neutral Open update entry",async({page})=>{
 await savedInstallations(page,[{...installation,status:"connected",details:{github_account:{id:123,login:"setup-admin",type:"User"},dashboard_url:"https://workspace123.lambda-url.us-east-1.on.aws/",lifecycle_url:"https://syntheticupdate.lambda-url.us-east-1.on.aws/",installed_version:"v1.0.0",available_version:"v1.2.3",version_checked:"2026-10-28T12:00:00Z"}}]);
 await page.goto(origin+"/account#installations");
 const entry=page.getByRole("link",{name:"Open update",exact:true});await expect(entry).toHaveCount(1);await expect(entry).toHaveAttribute("href","https://syntheticupdate.lambda-url.us-east-1.on.aws/");
 await expect(entry).toHaveAttribute("target", "_blank");
 await expect(entry).toHaveAttribute("rel", "noopener noreferrer");
 await expect(page.getByText(/Installed v1.0.0/)).toBeVisible();await expect(page.getByText(/Last reported 2026-10-28/)).toBeVisible();
});

test("installation disconnect confirms, reconciles 503 failures, and updates status on success", async ({ page }) => {
  let current = [
    { ...installation, status: "connected", cleanup_available: false },
    {
      ...installation,
      id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
      label: "Reconnect AWS",
      status: "pending",
      cleanup_available: false,
    },
  ];
  await savedInstallations(page, current);
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({ json: { installations: current } }),
  );
  const disconnects = [];
  let failOnce = true;
  await page.route("**/api/account/installations/disconnect", async (route) => {
    const payload = route.request().postDataJSON();
    disconnects.push(payload);
    if (failOnce) {
      failOnce = false;
      return route.fulfill({ status: 503, json: { message: "Disconnect storage unavailable." } });
    }
    current = current.map((item) =>
      item.id === payload.installation_id ? { ...item, status: "disconnected" } : item,
    );
    return route.fulfill({ json: { installations: current } });
  });

  await page.goto(origin + "/account#installations");
  const disconnectBtn = page.getByRole("button", { name: "Disconnect Personal AWS", exact: true });
  await expect(disconnectBtn).toBeVisible();
  await expect(page.getByRole("button", { name: "Disconnect Reconnect AWS", exact: true })).toBeVisible();

  await disconnectBtn.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(dialog).toBeHidden();
  expect(disconnects).toHaveLength(0);

  await disconnectBtn.click();
  await dialog.getByRole("button", { name: "Disconnect installation", exact: true }).click();
  await expect(dialog.getByRole("alert")).toContainText("Disconnect storage unavailable.");
  await expect(dialog.getByRole("alert")).toContainText("its status is still Connected");
  await expect(dialog).toBeVisible();

  await dialog.getByRole("button", { name: "Disconnect installation", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("status")).toContainText("Installation disconnected.");
  expect(disconnects).toEqual([
    { installation_id: installation.id, confirmed: true },
    { installation_id: installation.id, confirmed: true },
  ]);
  await expect(page.getByRole("button", { name: "Disconnect Personal AWS", exact: true })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Remove Personal AWS", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Disconnected\. View details/ })).toBeVisible();
});

test("self-service account deletion blocks active installations, retains errors, and signs out on success", async ({ page }) => {
  let currentInstallations = [{ ...installation, status: "connected" }];
  await savedInstallations(page, currentInstallations);
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({ json: { installations: currentInstallations } }),
  );
  await page.goto(origin + "/account#account");
  await page.getByRole("button", { name: "Delete account", exact: true }).click();
  let dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("alert")).toContainText("Disconnect connected installations");
  await expect(dialog.getByRole("button", { name: "Delete MAR account", exact: true })).toBeDisabled();
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();

  currentInstallations = [{ ...installation, status: "disconnected" }];
  let deleteAttempt = 0;
  const deletePayloads = [];
  await page.route("**/api/account/delete", async (route) => {
    deletePayloads.push(route.request().postDataJSON());
    deleteAttempt++;
    if (deleteAttempt === 1) {
      return route.fulfill({
        status: 409,
        json: { error: "active_subscription", message: "Cancel your commercial subscription first." },
      });
    }
    return route.fulfill({ json: { deleted: true } });
  });
  await page.reload();
  await page.evaluate(() => {
    window.Clerk = {
      signOut: async ({ redirectUrl }) => {
        sessionStorage.setItem("fixture-delete-signout", redirectUrl);
      },
    };
  });
  await page.getByRole("button", { name: "Delete account", exact: true }).click();
  dialog = page.getByRole("dialog");
  const confirmButton = dialog.getByRole("button", { name: "Delete MAR account", exact: true });
  await expect(confirmButton).toBeDisabled();
  await dialog.getByRole("checkbox").check();
  await expect(confirmButton).toBeEnabled();
  await confirmButton.click();
  await expect(dialog.getByRole("alert")).toContainText("Cancel your commercial subscription first.");
  await expect(page).toHaveURL(origin + "/account#account");

  await confirmButton.click();
  await expect(page).toHaveURL(origin + "/");
  expect(await page.evaluate(() => sessionStorage.getItem("fixture-delete-signout"))).toBe("/");
  expect(deletePayloads).toEqual([
    { revision: 0, confirmed: true },
    { revision: 0, confirmed: true },
  ]);
});

test("Accounts footer tracks trial status and unlinked commercial setups hide dead #accounts links", async ({ page }) => {
  let currentInstallations = [{ ...installation, use: "commercial" }];
  let currentTrial = {
    status: "trial_active",
    trial_started_at: "2026-10-01T00:00:00Z",
    trial_ends_at: "2026-10-15T00:00:00Z",
  };
  await savedInstallations(page, currentInstallations, currentTrial);
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({ json: { installations: currentInstallations } }),
  );
  await page.route("**/api/account/license", (route) =>
    route.fulfill({ json: { trial: currentTrial } }),
  );
  await page.goto(origin + "/account#accounts");
  await expect(page.locator(".table-footer")).toContainText("Trial active (no card required).");

  Object.assign(currentTrial, {
    status: "trial_expired",
    trial_started_at: "2026-09-01T00:00:00Z",
    trial_ends_at: "2026-09-15T00:00:00Z",
  });
  await page.reload();
  await expect(page.locator(".table-footer")).toContainText("Original trial ended.");
  await expect(page.getByText(/preview yet/i)).toHaveCount(0);
  await expect(page.getByRole("link", { name: "Billing", exact: true })).toBeVisible();

  currentInstallations = [
    {
      ...installation,
      status: "unlinked",
      use: "commercial",
      cleanup_available: true,
      selection: { administrator: { id: 77, login: "setup-admin" }, awsAccountId: "012345678901", region: "us-east-1" },
    },
  ];
  currentTrial = { status: "trial_not_started" };
  await page.goto(origin + "/account#installations");
  await page.reload();
  await expect(page.getByRole("link", { name: /Manage licensed accounts/ })).toHaveCount(0);
  await page.getByRole("button", { name: /Change license type/ }).click();
  await expect(page.getByRole("dialog").getByRole("link", { name: /Manage licensed accounts/ })).toHaveCount(0);
});

for (const width of [1280, 390]) {
  test(`AccountFrame renders Privacy Policy and Terms of Service footer links (${width}px)`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await responses(page, "new");
    await page.goto(origin + "/account");
    const legalNav = page.locator("footer.workspace-footer nav[aria-label='Legal']");
    await expect(legalNav.getByRole("link", { name: "Privacy Policy", exact: true })).toHaveAttribute("href", "/privacy");
    await expect(legalNav.getByRole("link", { name: "Terms of Service", exact: true })).toHaveAttribute("href", "/terms");
    await expect(page.getByText(/coming next/i)).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  });
}

test("BillingSection mounts in #billing, manages seats and renewal, updates #accounts summary, and surfaces 409 gating", async ({ page }) => {
  const alice = { id: 101, login: "alice", name: "Alice", email: null };
  const bob = { id: 202, login: "bob", name: "Bob", email: null };
  let currentWorkspace = {
    account: { ...workspace.account, revision: 2 },
    github: [alice],
  };
  let summary = {
    accountId: workspace.account.id,
    accountRevision: 2,
    licenseStatus: "paid",
    billingLicense: {
      status: "paid",
      paid_through: "2026-12-01T00:00:00Z",
      licensed_github_ids: [101],
    },
    trial: { status: "trial_not_started" },
    selectedAccounts: [alice],
    paidCapacity: 1,
    reusableSeats: 0,
    scheduledQuantity: null,
    cancelAtPeriodEnd: false,
    currentPeriodStart: "2026-11-01T00:00:00Z",
    currentPeriodEnd: "2026-12-01T00:00:00Z",
    recoveryEndsAt: null,
    currency: "usd",
    unitAmountCents: 500,
    pendingSeats: [],
    staleReason: null,
  };

  await savedInstallations(page, [{ ...installation, use: "commercial" }]);
  await page.route("**/api/account", (route) =>
    route.fulfill({ json: currentWorkspace }),
  );
  await page.route("**/api/account/billing", (route) =>
    route.fulfill({ json: summary }),
  );
  await page.route("**/api/account/billing/quote", (route) =>
    route.fulfill({
      json: {
        mode: "proration_quote",
        quote: {
          quoteId: "q_1",
          accountId: workspace.account.id,
          accountRevision: currentWorkspace.account.revision,
          githubId: bob.id,
          githubLogin: bob.login,
          githubName: bob.name,
          githubEmail: null,
          subscriptionId: "sub_1",
          subscriptionItemId: "si_1",
          priceId: "price_1",
          quantity: 2,
          periodStart: 1_760_000_000,
          periodEnd: 1_762_592_000,
          currency: "usd",
          prorationDate: 1_760_100_000,
          amountDueCents: 350,
          subtotalCents: 350,
          taxCents: 0,
          status: "open",
          createdAtMs: 1_760_100_000_000,
          expiresAtMs: 1_760_100_300_000,
        },
      },
    }),
  );
  await page.route("**/api/account/billing/seats/add", (route) => {
    currentWorkspace = {
      account: { ...currentWorkspace.account, revision: 3 },
      github: [alice, bob],
    };
    summary = {
      ...summary,
      accountRevision: 3,
      paidCapacity: 2,
      selectedAccounts: [alice, bob],
      billingLicense: {
        status: "paid",
        paid_through: "2026-12-01T00:00:00Z",
        licensed_github_ids: [101, 202],
      },
    };
    return route.fulfill({ json: { status: "succeeded", summary } });
  });
  await page.route("**/api/account/billing/seats/remove", (route) => {
    currentWorkspace = {
      account: { ...currentWorkspace.account, revision: 4 },
      github: [alice],
    };
    summary = {
      ...summary,
      accountRevision: 4,
      reusableSeats: 1,
      scheduledQuantity: 1,
      selectedAccounts: [alice],
      billingLicense: {
        status: "paid",
        paid_through: "2026-12-01T00:00:00Z",
        licensed_github_ids: [101],
      },
    };
    return route.fulfill({ json: summary });
  });
  await page.route("**/api/account/billing/cancel", (route) => {
    summary = { ...summary, cancelAtPeriodEnd: true };
    return route.fulfill({ json: summary });
  });
  await page.route("**/api/account/billing/restore", (route) => {
    summary = { ...summary, cancelAtPeriodEnd: false };
    return route.fulfill({ json: summary });
  });
  await page.route("**/api/account/github/remove", (route) =>
    route.fulfill({
      status: 409,
      json: {
        error: "subscription_active",
        message: "Manage GitHub seats in Billing while your commercial subscription is active.",
      },
    }),
  );

  await page.goto(origin + "/account#billing");
  await expect(page.getByRole("heading", { name: "Commercial subscription", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "+ Add licensed seat", exact: true })).toBeVisible();

  // Add licensed seat via quote -> confirm -> workspace refreshes silently
  await page.getByRole("button", { name: "+ Add licensed seat", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("textbox", { name: "GitHub username" }).fill("bob");
  await dialog.getByRole("button", { name: "Preview seat", exact: true }).click();
  await expect(dialog.getByRole("button", { name: /Confirm & pay/ })).toBeVisible();
  await dialog.getByRole("button", { name: /Confirm & pay/ }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("table", { name: "Licensed GitHub seats" })).toContainText("@bob");

  // Remove seat -> reusable paid seat appears
  await page.getByRole("button", { name: "Remove seat bob", exact: true }).click();
  await dialog.getByRole("button", { name: "Remove seat", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByText("Reusable paid seats ($0)")).toBeVisible();

  // Cancel and restore renewal
  await page.getByRole("button", { name: "Cancel renewal", exact: true }).click();
  await dialog.getByRole("button", { name: "Cancel renewal", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("button", { name: "Restore renewal", exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Restore renewal", exact: true }).click();
  await dialog.getByRole("button", { name: "Restore renewal", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("button", { name: "Cancel renewal", exact: true })).toBeVisible();

  // Switching to #accounts reflects live subscription summary and handles 409 subscription_active cleanly
  await page.getByRole("link", { name: "Manage selected accounts", exact: true }).click();
  const panel = page.getByRole("complementary", { name: "Subscription summary" });
  await expect(panel).toContainText("Active");
  await expect(panel).toContainText("Manage billing");
  await page.getByRole("button", { name: "Remove alice", exact: true }).click();
  await dialog.getByRole("button", { name: "Remove account", exact: true }).click();
  await expect(dialog.getByRole("alert")).toContainText("Manage GitHub seats in Billing");
});

for (const [licenseStatus, expectedBanner, staleReason] of [
  ["trial_expired", "Billing synchronization needs attention", "stripe_reconciliation_failed"],
  ["paid", null],
  ["trial_expired", "Your 14-day commercial trial has ended"],
  ["payment_recovery", "Payment recovery active"],
  ["payment_paused", "Commercial reviews paused after 14-day recovery window"],
  ["subscription_expired", "Subscription expired"],
]) {
  test(`#billing handles ${staleReason ?? licenseStatus} after trial expiry`, async ({ page }) => {
    await savedInstallations(page, [
      { ...installation, use: "commercial" },
      { ...installation, id: "free", label: "Free AWS" },
    ], { status: "trial_expired" });
    await page.route("**/api/account", (route) =>
      route.fulfill({
        json: {
          account: workspace.account,
          github: [{ id: 101, login: "alice", name: "Alice", email: null }],
        },
      }),
    );
    await page.route("**/api/account/billing", (route) =>
      route.fulfill({
        json: {
          accountId: workspace.account.id,
          accountRevision: 0,
          licenseStatus,
          billingLicense: null,
          trial: { status: "trial_expired" },
          selectedAccounts: [{ id: 101, login: "alice", name: "Alice", email: null }],
          paidCapacity: licenseStatus === "subscription_expired" ? 0 : 1,
          reusableSeats: 0,
          scheduledQuantity: null,
          cancelAtPeriodEnd: false,
          currentPeriodStart: "2026-10-01T00:00:00Z",
          currentPeriodEnd: "2026-11-01T00:00:00Z",
          recoveryEndsAt: "2026-11-15T00:00:00Z",
          currency: "usd",
          unitAmountCents: 500,
          pendingSeats: [],
          staleReason: staleReason ?? null,
        },
      }),
    );
    if (licenseStatus === "paid") {
      await page.goto(origin + "/account#accounts");
      await expect(page.getByLabel("Subscription summary")).toContainText("Active");
      await expect(page.getByText(/Continue to subscribe|original 14-day trial/)).toHaveCount(0);
      await page.route("**/api/account/billing", r => r.fulfill({ status: 503, json: { message: "Billing unavailable" } }));
      await page.goto(origin + "/account#billing");
      await expect(page.getByText("Billing request could not be completed")).toBeVisible();
      await expect(page.getByText("Active", { exact: true })).toBeVisible();
      await expect(page.getByRole("button", { name: /Subscribe/ })).toHaveCount(0);
      return;
    }
    await page.goto(origin + "/account#installations");
    if (staleReason) {
      await expect(page.getByRole("alert")).toContainText("Could not confirm commercial licensing");
      await expect(page.getByRole("button", {name:/View details for Personal AWS/})).toHaveText("License unconfirmed");
      await page.goto(origin + "/account#billing");
      await expect(page.getByRole("alert")).toContainText(expectedBanner);
      await expect(page.getByRole("button", { name: /Subscribe/ })).toHaveCount(0);
      return;
    }
    const blocked = {
      trial_expired: "Trial expired",
      payment_paused: "Payment paused",
      subscription_expired: "Subscription expired",
    }[licenseStatus];
    await expect(page.getByRole("button", { name: /View details for Free AWS/ })).toHaveText("Connected");
    const status = page.getByRole("button", { name: /View details for Personal AWS/ });
    await expect(status).toHaveText(blocked ?? "Connected");
    if (blocked) {
      await expect(status).toHaveCSS("color", "rgb(146, 63, 48)");
      await status.click();
      await expect(page.getByRole("dialog").getByRole("heading", {name:blocked})).toBeVisible();
      await page.keyboard.press("Escape");
      await page.goto(origin + "/account#home");
      await expect(page.locator(".notice.danger")).toContainText(blocked);
    }
    await page.goto(origin + "/account#billing");
    await expect(
      page.getByRole("alert").getByText(expectedBanner, { exact: true }),
    ).toBeVisible();
    if (licenseStatus === "trial_expired") {
      const alert = page.getByRole("alert");
      await expect(alert).toHaveCSS("background-color", "rgb(253, 245, 243)");
      await page.route("**/api/account/billing/checkout", r => r.fulfill({ json: { url: origin + "/checkout" } }));
      const subscribe = alert.getByRole("button", { name: /Subscribe · \$5/ });
      expect(await subscribe.evaluate(button => {
        const text = document.createRange();
        text.selectNodeContents(button);
        return text.getClientRects().length;
      })).toBe(1);
      await subscribe.click();
      await expect(page).toHaveURL(origin + "/checkout");
      // A fresh visit with an unresponsive summary must still reach checkout.
      await page.route("**/api/account/billing", () => {});
      await page.goto(origin + "/account#accounts");
      await page.getByRole("link", { name: "View billing" }).click();
      await expect(page.getByText("Loading billing status…")).toBeVisible();
      await subscribe.click();
      await expect(page).toHaveURL(origin + "/checkout");
    }
  });
}

test("#billing Licensed GitHub seats table stacks cleanly at mobile width without horizontal overflow", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const longOrg = {
    id: 101,
    login: "engineering-with-a-very-long-organization-account-name",
    name: "Engineering With A Very Long Organization Name",
    email: null,
  };
  await savedInstallations(page, [{ ...installation, use: "commercial" }]);
  await page.route("**/api/account", (route) =>
    route.fulfill({
      json: {
        account: workspace.account,
        github: [longOrg],
      },
    }),
  );
  await page.route("**/api/account/billing", (route) =>
    route.fulfill({
      json: {
        accountId: workspace.account.id,
        accountRevision: 0,
        licenseStatus: "paid",
        billingLicense: {
          status: "paid",
          paid_through: "2026-12-01T00:00:00Z",
          licensed_github_ids: [101],
        },
        trial: { status: "trial_not_started" },
        selectedAccounts: [longOrg],
        paidCapacity: 1,
        reusableSeats: 0,
        scheduledQuantity: null,
        cancelAtPeriodEnd: false,
        currentPeriodStart: "2026-11-01T00:00:00Z",
        currentPeriodEnd: "2026-12-01T00:00:00Z",
        recoveryEndsAt: null,
        currency: "usd",
        unitAmountCents: 500,
        pendingSeats: [],
        staleReason: null,
      },
    }),
  );
  await page.goto(origin + "/account#billing");
  const table = page.getByRole("table", { name: "Licensed GitHub seats" });
  await expect(table).toBeVisible();
  await expect(table).toContainText(`@${longOrg.login}`);

  const metrics = await table.evaluate((el) => {
    const headers = [...el.querySelectorAll("thead th")].map(
      (th) => getComputedStyle(th).display,
    );
    const cells = [...el.querySelectorAll("tbody tr:first-child td")];
    const rects = cells.map((td) => td.getBoundingClientRect());
    const statusStyle = getComputedStyle(cells[2]);
    return {
      docOverflow: document.documentElement.scrollWidth > innerWidth,
      tableScrollWidth: el.scrollWidth,
      tableClientWidth: el.clientWidth,
      headers,
      rects: rects.map((r) => ({
        x: r.x,
        y: r.y,
        right: r.right,
        bottom: r.bottom,
      })),
      statusPaddingBottom: parseFloat(statusStyle.paddingBottom),
    };
  });

  expect(metrics.docOverflow).toBe(false);
  expect(metrics.tableScrollWidth).toBeLessThanOrEqual(
    metrics.tableClientWidth + 1,
  );
  expect(metrics.headers).toEqual(["block", "none", "none", "none"]);
  // Name, handle, and status stack vertically in column 1; action sits to the right.
  expect(metrics.rects[0].y).toBeLessThan(metrics.rects[1].y);
  expect(metrics.rects[1].y).toBeLessThan(metrics.rects[2].y);
  expect(metrics.rects[3].x).toBeGreaterThanOrEqual(metrics.rects[0].right - 1);
  expect(metrics.rects[3].right).toBeLessThanOrEqual(390);
  expect(metrics.statusPaddingBottom).toBeGreaterThanOrEqual(14);
});

test("disconnected installation removal requires checkbox confirmation, reconciles failures, and removes row on success", async ({ page }) => {
  const connected = {
    ...installation,
    id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
    label: "Active AWS",
    status: "connected",
    cleanup_available: false,
  };
  let current = [
    {
      ...installation,
      status: "disconnected",
      revision: 3,
      cleanup_available: false,
      selection: { administrator: { id: 77, login: "setup-admin" }, awsAccountId: "012345678901", region: "us-east-1" },
    },
    connected,
  ];
  await savedInstallations(page, current);
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({ json: { installations: current } }),
  );
  const removals = [];
  let attempt = 0;
  await page.route("**/api/account/installations/remove", async (route) => {
    const payload = route.request().postDataJSON();
    removals.push(payload);
    attempt++;
    if (attempt === 1) {
      return route.fulfill({ status: 503, json: { message: "Removal storage unavailable." } });
    }
    current = current.filter((item) => item.id !== payload.installation_id);
    return route.fulfill({ json: { installations: current } });
  });

  await page.goto(origin + "/account#installations");
  const removeBtn = page.getByRole("button", { name: "Remove AWS account 012345678901, us-east-1", exact: true });
  await expect(removeBtn).toBeVisible();
  await expect(page.getByRole("button", { name: "Remove Active AWS", exact: true })).toHaveCount(0);

  await removeBtn.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toBeVisible();
  await expect(dialog.getByRole("link", { name: /Uninstall guide/ })).toHaveAttribute("href", "/docs/manage#uninstall");
  const confirmButton = dialog.getByRole("button", { name: "Remove installation", exact: true });
  await expect(confirmButton).toBeDisabled();
  await dialog.getByRole("checkbox", { name: "I have removed MAR’s AWS resources for this installation.", exact: true }).check();
  await expect(confirmButton).toBeEnabled();

  await confirmButton.click();
  await expect(dialog.getByRole("alert")).toContainText("Removal storage unavailable.");
  await expect(dialog.getByRole("alert")).toContainText("still Disconnected");
  await expect(dialog).toBeVisible();

  await confirmButton.click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("status")).toContainText("Installation removed from MAR.");
  await expect(removeBtn).toHaveCount(0);
  expect(removals).toEqual([
    { installation_id: installation.id, revision: 3, confirmed: true },
    { installation_id: installation.id, revision: 3, confirmed: true },
  ]);
});
