import { test, expect } from "@playwright/test";
import { spawn } from "node:child_process";
import { mkdtempSync, createWriteStream, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const root = resolve(import.meta.dirname, "..");
let child, origin, log, directory;
test.beforeAll(async () => {
  directory = mkdtempSync(join(tmpdir(), "setup-browser-"));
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
      env: {
        ...process.env,
        MAR_WORKSPACE_BROWSER_SERVER: "1",
        MAR_WORKSPACE_BROWSER_FRESH: "1",
      },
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

test.describe.configure({ mode: "serial" });

async function workspace(page) {
  return page.evaluate(async () => {
    const r = await fetch("/api/workspace");
    if (!r.ok) throw Error("Workspace failed " + r.status);
    return r.json();
  });
}
test("fresh walkthrough saves a single-provider setup, survives reload, and requires explicit review start", async ({
  page,
}) => {
  test.setTimeout(60000);
  let starts = 0,
    accountCalls = 0;
  page.on("request", (r) => {
    if (r.url().includes("/api/workspace/reviews/start")) starts++;
    if (r.url().includes("/api/workspace/account")) accountCalls++;
  });
  await page.goto(origin + "/__fixture__/session");
  await expect(
    page.getByRole("heading", {
      name: "Your MAR. Running in your AWS account.",
      exact: true,
    }),
  ).toBeVisible();
  await page.setViewportSize({ width: 2048, height: 1100 });
  const spacing = await page.evaluate(() => {
    const facts = document
      .querySelector(".arrival-facts")
      .getBoundingClientRect();
    const status = document
      .querySelector(".arrival-status")
      .getBoundingClientRect();
    const last = document
      .querySelector(".arrival-status > div:last-child")
      .getBoundingClientRect();
    const footer = document
      .querySelector(".wizard-actions")
      .getBoundingClientRect();
    const note = document.querySelector(".wizard-actions > div > span");
    return {
      above: status.y - facts.bottom,
      below: footer.y - last.bottom,
      noteHeight: note.getBoundingClientRect().height,
      lineHeight: parseFloat(getComputedStyle(note).lineHeight),
    };
  });
  expect(spacing.above).toBeLessThanOrEqual(12);
  expect(spacing.below).toBeLessThanOrEqual(24);
  expect(spacing.noteHeight).toBeCloseTo(spacing.lineHeight, 0);
  const initial = await workspace(page);
  expect(initial.installed).toBe(true);
  expect(initial.ready).toBe(false);
  await page
    .getByRole("button", { name: "Set up reviews", exact: true })
    .click();
  const configure = page.getByRole("button", {
    name: "Configure reviewers",
    exact: true,
  });
  await expect(configure).toBeDisabled();
  // The reason it is disabled stays visible and tied to it at every width.
  const reason = "Connect at least one provider to continue.";
  await expect(configure).toHaveAccessibleDescription(reason);
  for (const [width, height] of [
    [390, 844],
    [834, 1112],
    [2048, 1100],
  ]) {
    await page.setViewportSize({ width, height });
    await expect(page.getByText(reason, { exact: true })).toBeVisible();
  }
  await expect(
    page.getByRole("region", { name: "MAR account connection", exact: true }),
  ).toHaveCount(0);
  expect(accountCalls).toBe(0);
  await page
    .locator(".provider-row")
    .filter({ has: page.getByText("Muse", { exact: true }) })
    .getByRole("button", { name: "Connect", exact: true })
    .click();
  await expect(page.getByRole("dialog")).toBeVisible();
  const attempt = (await workspace(page)).connections.find(
    (c) => c.provider === "Muse",
  ).attempt;
  await page.mouse.click(5, 5);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  for (let i = 0; i < 2; i++) {
    await page.waitForResponse("**/api/workspace/connections/muse", {
      timeout: 4000,
    });
  }
  await page
    .getByRole("button", { name: "View connection", exact: true })
    .click();
  const progress = page.getByRole("progressbar", {
    name: "Agent sign-in progress",
  });
  expect(
    Number(await progress.getAttribute("aria-valuenow")),
  ).toBeGreaterThanOrEqual(2);
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await page.reload();
  await page
    .getByRole("button", { name: "View connection", exact: true })
    .click();
  await expect(page.getByRole("dialog")).toBeVisible();
  expect(
    (await workspace(page)).connections.find((c) => c.provider === "Muse")
      .attempt,
  ).toBe(attempt);
  expect(
    (await page.request.get(origin + "/__fixture__/complete/muse")).ok(),
  ).toBe(true);
  await page
    .getByRole("button", { name: "Done", exact: true })
    .click({ timeout: 10000 });
  await expect(
    page.getByRole("button", { name: "Configure reviewers", exact: true }),
  ).toBeEnabled();
  expect((await workspace(page)).defaults).toEqual(initial.defaults);
  await page
    .getByRole("button", { name: "Configure reviewers", exact: true })
    .click();
  expect((await workspace(page)).defaults).toEqual(initial.defaults);
  // Reload the unsaved settings URL: only connected providers should remain
  // selected, including both processing stages, without a server-side save.
  await page.reload();
  expect((await workspace(page)).revision).toBe(initial.revision);
  await expect(
    page.getByRole("checkbox", { name: "Enable Muse", exact: true }),
  ).toBeChecked();
  // A second Muse reviewer gets its own name beside the default, which is
  // shown by provider name while its saved label stays "muse".
  await page
    .getByRole("combobox", { name: "Add connected reviewer", exact: true })
    .click();
  await page.getByRole("option", { name: /^Muse/ }).click();
  await expect(page.locator(".reviewer-card-heading strong")).toHaveText([
    "Muse",
    "Muse 2",
  ]);
  const second = page.getByRole("checkbox", {
    name: "Enable Muse 2",
    exact: true,
  });
  await expect(second).toBeChecked();
  await second.uncheck();
  await expect(
    page.getByRole("button", { name: "Confirm repositories", exact: true }),
  ).toBeEnabled();
  for (const title of ["Normalize the findings", "Consolidate the findings"]) {
    const stage = page.getByRole("region", { name: title, exact: true });
    await expect(
      stage.getByRole("button", { name: "Selected", exact: true }),
    ).toBeDisabled();
    await expect(
      stage.getByRole("combobox", { name: title + " agent", exact: true }),
    ).toHaveText("Muse");
  }
  let fail = true;
  let releaseSave;
  const heldSave = new Promise((resolve) => {
    releaseSave = resolve;
  });
  let saving = false;
  await page.route("**/api/workspace/settings", async (route) => {
    saving = true;
    await heldSave;
    if (fail)
      return route.fulfill({
        status: 503,
        json: {
          error: "save_unavailable",
          message: "Saving could not be confirmed. Your entries are retained.",
        },
      });
    return route.continue();
  });
  await page
    .getByRole("button", { name: "Confirm repositories", exact: true })
    .click();
  try {
    await expect.poll(() => saving).toBe(true);
    await expect(
      page.getByRole("button", { name: "Back", exact: true }),
    ).toBeDisabled();
  } finally {
    releaseSave();
  }
  await expect(page.getByRole("alert")).toContainText(
    "Saving could not be confirmed",
  );
  await expect(
    page.getByRole("checkbox", { name: "Enable Muse", exact: true }),
  ).toBeChecked();
  expect((await workspace(page)).revision).toBe(initial.revision);
  fail = false;
  await page
    .getByRole("button", { name: "Confirm repositories", exact: true })
    .click();
  await expect(
    page.getByRole("heading", {
      name: "Confirm your repositories",
      exact: true,
    }),
  ).toBeVisible();
  let saved = await workspace(page);
  expect(
    saved.defaults.reviewers.filter((r) => r.enabled).map((r) => r.provider),
  ).toEqual(["Muse"]);
  // The card names the default reviewer by its provider; its saved label is
  // unchanged.
  expect(
    saved.defaults.reviewers.filter((r) => r.enabled).map((r) => r.label),
  ).toEqual(["muse"]);
  expect(saved.defaults.normalize.provider).toBe("Muse");
  expect(saved.defaults.combine.provider).toBe("Muse");
  expect(saved.ready).toBe(true);
  await page.reload();
  await expect(
    page.getByRole("heading", {
      name: "Confirm your repositories",
      exact: true,
    }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Customize", exact: true })
    .first()
    .click();
  const dialog = page.getByRole("dialog");
  await dialog
    .getByRole("checkbox", {
      name: "Use installation defaults for follow-ups",
      exact: true,
    })
    .uncheck();
  await dialog.getByRole("spinbutton").fill("1");
  await dialog
    .getByRole("button", { name: "Save repository settings", exact: true })
    .click();
  await expect(dialog.getByRole("status")).toHaveText("Settings saved");
  // Navigation from the setup editor dismisses its modal as well.
  await dialog.getByRole("link", { name: "Connections", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Connections", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await page.goBack();
  await expect(
    page.getByRole("heading", {
      name: "Confirm your repositories",
      exact: true,
    }),
  ).toBeVisible();
  await expect(
    page.getByText("Repository overrides", { exact: true }),
  ).toBeVisible();
  // The walkthrough adopts the new revision after its own repository save.
  await page.getByRole("button", { name: "Back", exact: true }).click();
  await page
    .getByRole("combobox", { name: "Automatic follow-up limit", exact: true })
    .click();
  await page.getByRole("option", { name: "2 follow-ups", exact: true }).click();
  await page
    .getByRole("button", { name: "Confirm repositories", exact: true })
    .click();
  await expect(
    page.getByRole("heading", {
      name: "Confirm your repositories",
      exact: true,
    }),
  ).toBeVisible();
  saved = await workspace(page);
  expect(saved.defaults.followups).toBe(2);
  expect(saved.repositories[0].overrides.followups).toBe(1);
  await page.getByRole("button", { name: "Finish setup", exact: true }).click();
  await expect(
    page.getByRole("heading", {
      name: "You're ready for reviews",
      exact: true,
    }),
  ).toBeVisible();
  await expect(page.locator(".summary-card")).toHaveCount(0);
  expect(starts).toBe(0);
  await page.route("**/api/workspace/pulls?**", (route) =>
    route.fulfill({ json: { pulls: [] } }),
  );
  await page
    .getByRole("button", { name: "Choose a pull request", exact: true })
    .click();
  await expect(
    page.getByRole("dialog", { name: "Review a pull request", exact: true }),
  ).toBeVisible();
  expect(starts).toBe(0);
  const picker = page.getByRole("dialog", {
    name: "Review a pull request",
    exact: true,
  });
  await expect(
    picker.getByText("No open pull requests in this repository."),
  ).toBeVisible();
  await expect(
    picker.getByRole("button", { name: "Start review", exact: true }),
  ).toBeDisabled();
  await picker
    .getByRole("button", { name: "Close dialog", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "Skip for now", exact: true }),
  ).toBeEnabled();
  await page
    .getByRole("button", { name: "Choose a pull request", exact: true })
    .click();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Skip for now", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  await page.goto(origin + "/#setup/ready");
  await page.getByRole("button", { name: "Skip for now", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  expect((await workspace(page)).defaults).toEqual(saved.defaults);
  await page.goto(origin + "/");
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  expect(starts).toBe(0);
});

test("finish later saves choices and reload resumes from canonical settings", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/settings");
  const limit = page.getByRole("combobox", {
    name: "Automatic follow-up limit",
    exact: true,
  });
  await limit.click();
  await page
    .getByRole("option", { name: "No automatic follow-ups", exact: true })
    .click();
  await page.getByRole("button", { name: "Finish later", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "Reviews", exact: true }),
  ).toBeVisible();
  expect((await workspace(page)).defaults.followups).toBe(0);
  await page.goto(origin + "/#setup/settings");
  await expect(limit).toHaveText("No automatic follow-ups");
});

test("repository modal keeps its chrome fixed and all fields readable across widths", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#repositories/acme/widget");
  const dialog = page.getByRole("dialog"),
    scroll = dialog.locator(".editor-scroll");
  await expect(dialog).toBeVisible();
  for (const [width, height] of [
    [1440, 1000],
    [1024, 900],
    [768, 1024],
    [390, 844],
    [320, 740],
  ]) {
    await page.setViewportSize({ width, height });
    await expect(
      dialog.getByRole("columnheader", { name: "Reviewer name", exact: true }),
    ).toHaveCount(1);
    await scroll.evaluate((e) => (e.scrollTop = 0));
    const header = await dialog.locator(".modal-bar").boundingBox(),
      footer = await dialog.locator(".editor-save-bar").boundingBox();
    await scroll.evaluate((e) => (e.scrollTop = e.scrollHeight));
    const headerAfter = await dialog.locator(".modal-bar").boundingBox(),
      footerAfter = await dialog.locator(".editor-save-bar").boundingBox();
    expect(headerAfter.y).toBeCloseTo(header.y, 0);
    expect(footerAfter.y).toBeCloseTo(footer.y, 0);
    expect(
      await scroll.evaluate((e) => e.scrollWidth - e.clientWidth),
    ).toBeLessThanOrEqual(1);
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth - innerWidth,
      ),
    ).toBeLessThanOrEqual(1);
    const small = await dialog.evaluate((root) => {
      const found = [],
        walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
      let node;
      while ((node = walker.nextNode())) {
        const element = node.parentElement;
        if (
          !node.textContent.trim() ||
          // Modal table headings supply screen-reader context; visible fields
          // and labels below still have to meet the minimum text size.
          element.closest(".sr-only, thead") ||
          !element.getClientRects().length ||
          getComputedStyle(element).visibility === "hidden"
        )
          continue;
        const size = parseFloat(getComputedStyle(element).fontSize);
        if (size < 14)
          found.push({ text: node.textContent.trim().slice(0, 60), size });
      }
      return found;
    });
    expect(small).toEqual([]);
    const last = await dialog.locator('[data-block="followups"]').boundingBox();
    expect(last.y + last.height).toBeLessThanOrEqual(footerAfter.y);
  }
  // Real dropdown options must remain interactive inside the native modal.
  await dialog
    .getByRole("checkbox", {
      name: "Use installation defaults for Normalize",
      exact: true,
    })
    .uncheck();
  await dialog
    .getByRole("combobox", { name: "Normalize the findings model", exact: true })
    .click();
  await page
    .getByRole("option", { name: "Custom model ID…", exact: false })
    .click();
  await expect(
    dialog.getByRole("textbox", {
      name: "Normalize the findings model custom ID",
      exact: true,
    }),
  ).toBeEditable();
});

test("setup keeps a concurrent-edit conflict visible without replacing the local choices", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/settings");
  const current = await workspace(page);
  const limit = page.getByRole("combobox", {
    name: "Automatic follow-up limit",
    exact: true,
  });
  await limit.click();
  await page.getByRole("option", { name: "3 follow-ups", exact: true }).click();
  const changed = await page.evaluate(async (state) => {
    const config = { ...state.defaults, followups: 4 };
    const r = await fetch("/api/workspace/settings", {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        csrf: state.csrf,
        revision: String(state.revision),
        repository: "",
        config: JSON.stringify(config),
      }),
    });
    return r.status;
  }, current);
  expect(changed).toBe(200);
  await page
    .getByRole("button", { name: "Confirm repositories", exact: true })
    .click();
  await expect(page.getByRole("alert")).toContainText(
    "Settings changed in another session",
  );
  await expect(limit).toHaveText("3 follow-ups");
  expect((await workspace(page)).defaults.followups).toBe(4);
  await page
    .getByRole("button", { name: "Reload saved settings", exact: true })
    .click();
  await expect(limit).toHaveText("4 follow-ups");
});

test("Normalize and Consolidate values stay fully readable on narrow screens", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/settings");
  await page
    .getByRole("button", { name: "Go back to connections", exact: true })
    .click();
  await page
    .locator(".provider-row")
    .filter({ has: page.getByText("Antigravity", { exact: true }) })
    .getByRole("button", { name: "Connect", exact: true })
    .click();
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  expect(
    (await page.request.get(origin + "/__fixture__/complete/antigravity")).ok(),
  ).toBe(true);
  await expect(
    page.locator(".provider-row").filter({ hasText: "Antigravity" }),
  ).toContainText("Account connected");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await page
    .getByRole("button", { name: "Configure reviewers", exact: true })
    .click();
  for (const title of ["Normalize the findings", "Consolidate the findings"]) {
    await page
      .getByRole("region", { name: title, exact: true })
      .getByRole("combobox", { name: title + " agent", exact: true })
      .click();
    await page
      .getByRole("option", { name: "Antigravity", exact: true })
      .click();
  }
  for (const width of [1440, 1024, 768, 760, 390, 320]) {
    await page.setViewportSize({ width, height: 1000 });
    for (const title of ["Normalize the findings", "Consolidate the findings"]) {
      const region = page.getByRole("region", { name: title, exact: true });
      const boxes = [];
      for (const field of ["agent", "model", "reasoning"]) {
        const control = region.getByRole("combobox", {
          name: title + " " + field,
          exact: true,
        });
        boxes.push(await control.boundingBox());
        expect(
          await control
            .locator("span")
            .first()
            .evaluate((e) => e.scrollWidth - e.clientWidth),
        ).toBeLessThanOrEqual(1);
      }
      if (width <= 960) {
        expect(boxes[1].x).toBeCloseTo(boxes[0].x, 0);
        expect(boxes[2].y).toBeGreaterThan(boxes[1].y + boxes[1].height);
      }
    }
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth - innerWidth,
      ),
    ).toBeLessThanOrEqual(1);
  }
});

test("saved Normalize and Consolidate choices replace packaged recommendations", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  const current = await workspace(page);
  const configured = {
    ...current.defaults,
    normalize: { provider: "Claude", model: "haiku", reasoning: "high" },
    combine: { provider: "Codex", model: "gpt-6.1-sol", reasoning: "low" },
  };
  const status = await page.evaluate(
    async ({ current, configured }) => {
      return (
        await fetch("/api/workspace/settings", {
          method: "POST",
          headers: { "Content-Type": "application/x-www-form-urlencoded" },
          body: new URLSearchParams({
            csrf: current.csrf,
            revision: String(current.revision),
            repository: "",
            config: JSON.stringify(configured),
          }),
        })
      ).status;
    },
    { current, configured },
  );
  expect(status).toBe(200);
  await page.goto(origin + "/#setup/settings");
  await page.reload();
  for (const [title, selection] of [
    ["Normalize the findings", "Claude · haiku · High reasoning"],
    ["Consolidate the findings", "Codex · gpt-6.1-sol · Low reasoning"],
  ]) {
    const card = page.getByRole("region", { name: title, exact: true });
    await expect(card.locator(".stage-recommendation p")).toHaveText(selection);
    await expect(card.locator(".stage-recommendation")).toContainText(
      "Your saved installation setting.",
    );
  }
  expect((await workspace(page)).defaults.normalize).toEqual(
    configured.normalize,
  );
});

test("model status uses the same popup in walkthrough and repository settings without shifting content", async ({
  page,
}) => {
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/settings");
  const before = await page
    .locator(".stage-agent-settings")
    .evaluate((e) => e.getBoundingClientRect().y + scrollY);
  const status = page.getByRole("button", {
    name: "Model status",
    exact: true,
  });
  const refresh = page.getByRole("button", {
    name: /^(Refresh models|Check refresh status)$/,
    exact: true,
  });
  const statusBounds = await status.boundingBox(),
    refreshBounds = await refresh.boundingBox();
  expect(refreshBounds.x).toBeGreaterThan(statusBounds.x);
  await status.click();
  const popup = page.getByRole("dialog", { name: "Model status", exact: true });
  await expect(popup).toBeVisible();
  const after = await page
    .locator(".stage-agent-settings")
    .evaluate((e) => e.getBoundingClientRect().y + scrollY);
  expect(after).toBeCloseTo(before, 0);
  await page.keyboard.press("Escape");
  await expect(popup).toHaveCount(0);
  await page.goto(origin + "/#repositories/acme/widget");
  const repository = page.getByRole("dialog", {
    name: "acme/widget review settings",
    exact: true,
  });
  await expect(repository).toBeVisible();
  const revision = (await workspace(page)).revision;
  await repository
    .getByRole("button", { name: "Model status", exact: true })
    .click();
  await expect(popup).toBeVisible();
  await popup
    .getByRole("button", { name: "Close dialog", exact: true })
    .click();
  await expect(repository).toBeVisible();
  expect((await workspace(page)).revision).toBe(revision);
  for (const key of ["normalize", "combine"]) {
    const section = repository.locator('[data-block="' + key + '"]');
    await expect(
      section.locator(".editor-section-heading .connection-pill"),
    ).toBeVisible();
    expect(await section.locator(".stage-table tbody tr td").count()).toBe(3);
  }
});

test("an unlinked MAR account resumes owner approval without duplicate attempts", async ({
  page,
}) => {
  // Arrange a provider here so this account-link test also works on its own.
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/connections");
  if (
    !(await workspace(page)).connections.find((c) => c.provider === "Codex")
      .connected
  ) {
    await page
      .locator(".provider-row")
      .filter({ has: page.getByText("Codex", { exact: true }) })
      .getByRole("button", { name: "Connect", exact: true })
      .click();
    expect(
      (await page.request.get(origin + "/__fixture__/complete/codex")).ok(),
    ).toBe(true);
    await page
      .getByRole("button", { name: "Done", exact: true })
      .click({ timeout: 10000 });
  }
  await page.request.get(origin + "/__fixture__/account/unlink");
  let starts = 0,
    approved = false;
  await page.route("**/api/workspace/account", async (route) => {
    if (route.request().method() === "POST") {
      starts++;
      const form = new URLSearchParams(route.request().postData());
      expect(form.get("action")).toBe("connect");
      expect(form.get("csrf")).toBeTruthy();
      await route.fulfill({
        status: 202,
        json: {
          State: "Connecting your MAR account",
          Message: "Loading approval",
          Poll: true,
        },
      });
    } else
      await route.fulfill({
        json: approved
          ? { State: "Connected", Message: "Account connected", Poll: false }
          : starts
            ? {
                State: "Waiting for your approval",
                Message: "Approve this installation.",
                URL: "https://approval.example.test/",
                Poll: true,
              }
            : {
                State: "Connect your MAR account",
                Message: "Connect this installation.",
                Poll: false,
              },
      });
  });
  await page.goto(origin + "/__fixture__/session");
  await page.goto(origin + "/#setup/ready");
  await expect(
    page.getByRole("heading", {
      name: "A little more setup is needed",
      exact: true,
    }),
  ).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "Connect MAR account", exact: true }),
  ).toBeVisible();
  await page.goto(origin + "/#setup/connections");
  await expect(
    page.getByRole("button", { name: "Configure reviewers", exact: true }),
  ).toBeDisabled();
  await page
    .getByRole("button", { name: "Connect MAR account", exact: true })
    .click();
  const modal = page.getByRole("dialog", {
    name: "Connect your MAR account",
    exact: true,
  });
  const connect = modal.getByRole("button", {
    name: "Connect MAR account",
    exact: true,
  });
  await expect(connect).toBeVisible();
  expect(starts).toBe(0);
  await connect.evaluate((button) => {
    button.click();
    button.click();
  });
  await expect(
    modal.getByRole("link", { name: "Open MAR approval page", exact: false }),
  ).toHaveAttribute("href", "https://approval.example.test/");
  expect(starts).toBe(1);
  await modal
    .getByRole("button", { name: "Close dialog", exact: true })
    .click();
  await page.reload();
  await page
    .getByRole("button", { name: "Connect MAR account", exact: true })
    .click();
  await expect(
    modal.getByRole("link", { name: "Open MAR approval page", exact: false }),
  ).toBeVisible();
  expect(starts).toBe(1);
  await page.request.get(origin + "/__fixture__/account/approve");
  approved = true;
  await expect(
    modal.getByRole("button", { name: "Done", exact: true }),
  ).toBeVisible();
  await modal.getByRole("button", { name: "Done", exact: true }).click();
  await expect(
    page.getByRole("region", { name: "MAR account connection", exact: true }),
  ).toHaveCount(0);
  expect((await workspace(page)).accountLinked).toBe(true);
  await expect(
    page.getByRole("button", { name: "Configure reviewers", exact: true }),
  ).toBeEnabled();
  expect(starts).toBe(1);
});
