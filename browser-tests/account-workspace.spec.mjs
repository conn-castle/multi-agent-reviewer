import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { mkdirSync, mkdtempSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";
// Exercise the real website component/React with its account HTTP boundaries.
// Only Clerk's SDK action is mocked; this is not a real session-revocation test.
const { build } = createRequire(
  new URL("../website/package.json", import.meta.url),
)("esbuild");

const root = resolve(import.meta.dirname, "..");
let server, origin;
test.beforeAll(async () => {
  const directory = mkdtempSync(
    join(root, ".agent-layer/tmp/account-browser-"),
  );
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
  const styles = ["website/app/globals.css", "website/app/account/account.css"]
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
async function responses(page, mode) {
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
        mode === "malformed" ? {} : { trial: { status: "trial_not_started" } },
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
        nameFits: name.scrollWidth <= name.clientWidth,
      };
    });
    expect(geometry.width).toBe(32);
    expect(geometry.height).toBe(32);
    expect(geometry.dx).toBeLessThan(1);
    expect(geometry.dy).toBeLessThan(1);
    expect(geometry.nameFits).toBe(true);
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
    const screenshots = join(root, ".agent-layer/tmp/account-profile-20261016");
    mkdirSync(screenshots, { recursive: true });
    await page.screenshot({
      path: join(screenshots, `profile-${width}.png`),
      fullPage: true,
    });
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
    },
    {
      id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
      label: "Work",
      status: "connected",
      use: "commercial",
      revision: 0,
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
        name: "No linked installations",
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
  use: "noncommercial",
  revision: 0,
};
async function savedInstallations(
  page,
  items,
  trial = { status: "trial_not_started" },
) {
  await responses(page, "new");
  await page.route("**/api/account/installations", (r) =>
    r.fulfill({ json: { installations: items } }),
  );
  await page.route("**/api/account/license", (r) =>
    r.fulfill({ json: { trial } }),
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
    const screenshots = join(root, ".agent-layer/tmp/account-home-20261017");
    await page.screenshot({
      path: join(screenshots, `home-${width}.png`),
      fullPage: true,
    });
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
    await savedInstallations(page, [{ ...installation, status }]);
    await page.goto(origin + "/account");
    await expect(page.getByText("Personal AWS", { exact: true })).toBeVisible();
    await expect(
      page.getByRole("link", { name: "Billing", exact: true }),
    ).toHaveCount(0);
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
      if (status === "connected")
        await expect(
          page.getByText(
            /Your AWS dashboard confirms GitHub and provider readiness/,
          ),
        ).toBeVisible();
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
      use: "commercial",
    },
  ]);
  await page.goto(origin + "/account");
  await expect(
    page.getByRole("link", { name: "Continue in AWS", exact: true }),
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
  await page.goto(origin + "/account#accounts");
  await expect(
    page.getByText("Your original 14-day trial has ended", { exact: true }),
  ).toBeVisible();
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
      ).toContainText("0 billed seats");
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
    await expect(row).toContainText("0 billed seats");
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

test("the endpoint determines reported progress, preserves private readiness as unknown, and stops checks for unsupported releases", async ({
  page,
}) => {
  const legacy = {
    ...installation,
    id: "8a9683eb-20a2-4004-8db1-6ce6e098f980",
    label: "Legacy",
    status: "unlinked",
    installer_interface: 4,
  };
  await savedInstallations(page, [
    { ...installation, status: "unlinked", installer_interface: 3 },
    legacy,
  ]);
  let legacyReads = 0;
  await page.route(
    `**/api/account/installations/${installation.id}/progress`,
    (r) =>
      r.fulfill({
        json: {
          supported: true,
          progress: {
            stage: "github_setup",
            sequence: 3,
            observed_at: new Date().toISOString(),
            received_at: new Date().toISOString(),
          },
          server_time: new Date().toISOString(),
        },
      }),
  );
  await page.route(
    `**/api/account/installations/${legacy.id}/progress`,
    (r) => {
      legacyReads++;
      return r.fulfill({
        json: {
          supported: false,
          progress: null,
          server_time: new Date().toISOString(),
        },
      });
    },
  );
  await page.goto(origin + "/account#installations");
  await page
    .getByRole("button", {
      name: "Setup incomplete. View details for Personal AWS",
      exact: true,
    })
    .click();
  let dialog = page.getByRole("dialog");
  await expect(
    dialog.getByRole("heading", {
      name: "Ready to connect GitHub",
      exact: true,
    }),
  ).toBeVisible();
  const steps = dialog.getByRole("list", { name: "Installation steps" });
  await expect(
    steps.getByRole("listitem").filter({
      has: page.getByRole("heading", { name: "Prepare AWS", exact: true }),
    }),
  ).toContainText("Complete");
  const providers = steps.getByRole("listitem").filter({
    has: page.getByRole("heading", {
      name: "Set up providers & agents",
      exact: true,
    }),
  });
  await expect(providers).not.toContainText("Complete");
  await dialog
    .getByRole("button", { name: "Close installation details", exact: true })
    .click();
  await page
    .getByRole("button", {
      name: "Setup incomplete. View details for Legacy",
      exact: true,
    })
    .click();
  dialog = page.getByRole("dialog");
  await expect(
    dialog.getByRole("heading", {
      name: "Live progress isn’t available for this release",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    dialog.getByRole("list", { name: "Installation steps" }),
  ).not.toContainText("Complete");
  await page.clock.install();
  await page.clock.fastForward(31000);
  expect(legacyReads).toBe(1);
});

test("unfinished installation details stay usable on a phone and opening or dismissing the modal does not change the installation", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await savedInstallations(page, [
    {
      ...installation,
      status: "unlinked",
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
  const trigger = page.getByRole("button", {
    name: "Setup incomplete. View details for AWS account 012345678901, us-east-1",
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
