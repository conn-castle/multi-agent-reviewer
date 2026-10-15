import { test, expect } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

const root = resolve(import.meta.dirname, '..');
let server;
let baseURL;
let pages;
let headers;

test.beforeAll(async () => {
  const scratch = join(root, '.agent-layer/tmp');
  mkdirSync(scratch, { recursive: true });
  const fixtures = mkdtempSync(join(scratch, 'management-browser-'));
  const generated = spawnSync('go', ['test', '-tags=browserfixture', './internal/management', '-run', '^TestWriteBrowserFixtures$', '-count=1'], {
    cwd: root,
    env: { ...process.env, MAR_BROWSER_FIXTURE_DIR: fixtures },
    encoding: 'utf8',
  });
  if (generated.error || generated.status !== 0) {
    throw new Error(`management page fixture generation failed: ${generated.error?.message ?? generated.stderr}`);
  }
  pages = Object.fromEntries(['settings-model-catalog', 'license-connect', 'license-start', 'license-waiting', 'settings-installation', 'settings-repository', 'settings-empty-synthesis', 'settings-legacy-installation-error', 'settings-stage-switch-error', 'settings-partial', 'settings-list-reset', 'settings-recovery', 'settings-recovery-conflict', 'settings-recovery-current', 'settings-conflict', 'settings-save-error', 'settings-removal-unconfirmed', 'settings-removal-current', 'settings-inaccessible-removal-unconfirmed', 'settings-inaccessible-removal-current', 'connection-waiting', 'connection-complete', 'connection-response']
    .map(name => [name, readFileSync(join(fixtures, `${name}.html`), 'utf8')]));
  headers = Object.fromEntries(Object.keys(pages).map(name => [name, JSON.parse(readFileSync(join(fixtures, `${name}.headers.json`), 'utf8'))]));
  const assets = {
    '/assets/settings.js': readFileSync(join(root, 'internal/management/settings.js')),
    '/assets/connection.js': readFileSync(join(root, 'internal/management/connection.js')),
  };
  let licenseStarted = false;
  server = createServer((request, response) => {
    const path = new URL(request.url, 'http://localhost').pathname;
    const asset = assets[path];
    if (asset) {
      response.writeHead(200, { 'Content-Type': 'text/javascript; charset=utf-8' });
      response.end(asset);
      return;
    }
    if (path === '/license' && request.method === 'POST') licenseStarted = true;
    const key = path === '/license' ? request.method === 'POST' ? 'license-start' : licenseStarted ? 'license-waiting' : 'license-connect'
      : path === '/settings'
      ? new URL(request.url, 'http://localhost').searchParams.get('fixture') || (new URL(request.url, 'http://localhost').searchParams.get('repository') === '42' ? 'settings-repository' : 'settings-installation')
      : path === '/connections/claude' ? 'connection-response'
      : path === '/connections/codex' ? 'connection-waiting' : null;
    if (!key) {
      response.writeHead(404);
      response.end();
      return;
    }
    const status = key === 'license-start' ? 303 : ['settings-stage-switch-error', 'settings-legacy-installation-error'].includes(key) ? 400 : key === 'settings-recovery-conflict' ? 409 : key.startsWith('settings-recovery') || key.endsWith('-unconfirmed') ? 503 : 200;
    response.writeHead(status, { ...headers[key], 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
    response.end(pages[key]);
  });
  await new Promise(resolveListen => server.listen(0, '127.0.0.1', resolveListen));
  baseURL = `http://127.0.0.1:${server.address().port}`;
});

test.afterAll(async () => {
  if (server) await new Promise(resolveClose => server.close(resolveClose));
});

test('license connection forms preserve browser Origin and approval links disclose no referrer', async ({ page, context }) => {
  await page.goto(`${baseURL}/license`);
  const posts = [];
  page.on('request', request => { if (request.method() === 'POST') posts.push(request); });
  const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/license');
  await page.getByRole('button', { name: 'Connect MAR account', exact: true }).click();
  expect((await submitted).headers().origin).toBe(baseURL);
  await expect(page.getByRole('heading', { name: 'Waiting for your approval', exact: true })).toBeVisible();
  await page.reload();
  await expect(page.getByRole('heading', { name: 'Waiting for your approval', exact: true })).toBeVisible();
  expect(posts).toHaveLength(1);
  let referrer;
  await context.route('https://multiagentreviewer.com/connect?*', route => {
    referrer = route.request().headers().referer ?? '';
    return route.fulfill({ status: 200, contentType: 'text/html', body: 'Approval fixture' });
  });
  const opened = context.waitForEvent('page');
  await page.getByRole('link', { name: 'Open MAR approval page', exact: true }).click();
  const approval = await opened;
  await approval.waitForLoadState();
  expect(referrer).toBe('');
  await approval.close();
});

test('connection polling reports an outage and recovers to the completed state', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  let polls = 0;
  const pollTimes = [];
  await page.route('**/connections/codex', route => {
    if (route.request().isNavigationRequest()) return route.continue();
    polls++;
    pollTimes.push(Date.now());
    if (polls === 1) return route.fulfill({ status: 503, headers: {'Retry-After':'4'}, body: 'temporarily unavailable' });
    return route.fulfill({ status: 200, contentType: 'text/html', body: pages['connection-complete'] });
  });
  await page.goto(`${baseURL}/connections/codex`);
  await expect(page.locator('#connection-status')).toHaveAttribute('data-poll', 'true');
  await expect(page.locator('#connection-network')).toContainText('Status is temporarily unavailable', { timeout: 5000 });
  await expect(page.locator('#connection-status')).toContainText('Codex sign-in completed', { timeout: 5000 });
  expect(pollTimes[1] - pollTimes[0]).toBeGreaterThanOrEqual(3900);
  await expect(page.locator('#connection-status')).toHaveAttribute('data-poll', 'false');
  await expect(page.locator('#connection-network')).toBeEmpty();
  expect(polls).toBe(2);
  expect(errors).toEqual([]);
});

test('connection code entry remains intact while the page is open', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  let polls = 0;
  await page.route('**/connections/claude', route => {
    if (route.request().isNavigationRequest()) return route.continue();
    polls++;
    return route.fulfill({ status: 503 });
  });
  await page.clock.install();
  await page.goto(`${baseURL}/connections/claude`);
  await page.getByLabel('Authorization code from Claude').fill('sample-code#suffix');
  await page.clock.fastForward(5000);
  await expect(page.getByLabel('Authorization code from Claude')).toHaveValue('sample-code#suffix');
  await expect(page.locator('#connection-network')).toBeEmpty();
  expect(polls).toBe(0);
  expect(errors).toEqual([]);
});

test('repository settings preserve edits and ask before discarding them', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42`);
  const inherit = page.getByLabel('Use the installation reviewer list');
  await expect(inherit).toBeChecked();
  await expect(page.locator('#reviewer-add-controls')).toBeVisible();
  await expect(page.locator('[data-reviewer-id=codex]')).toBeVisible();
  await inherit.uncheck();
  await expect(page.locator('#reviewer-add-controls')).toBeVisible();
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await expect(page.getByRole('button', { name: 'Save repository settings' })).toBeEnabled();
  await page.locator('#codex_label').fill('Primary Codex');
  page.once('dialog', dialog => dialog.dismiss());
  await page.getByRole('link', { name: 'Discard changes' }).click();
  await expect(page.locator('#codex_label')).toHaveValue('Primary Codex');
  page.once('dialog', dialog => dialog.accept());
  await page.getByRole('link', { name: 'Discard changes' }).click();
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  await expect(inherit).toBeChecked();
  expect(errors).toEqual([]);
});

test('installation settings edit reviewer order and derive Antigravity effort', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(`${baseURL}/settings`);
  await expect(page.locator('#scope-heading')).toHaveText('Installation defaults');
  const codex = page.locator('[data-provider="codex"]').first();
  const originalModel = await codex.getByLabel('Model', { exact: true }).inputValue();
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  await codex.getByLabel('Model', { exact: true }).selectOption('__custom__');
  await codex.getByLabel('Custom model ID').fill('temporary-model');
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await codex.getByLabel('Model', { exact: true }).selectOption(originalModel);
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  const rows = page.locator('#review-settings-form [data-reviewer-id]');
  const originalCount = await rows.count();
  await page.locator('#new-reviewer-provider').selectOption('claude');
  await page.getByRole('button', { name: 'Add reviewer' }).click();
  await expect(rows).toHaveCount(originalCount + 1);
  const added = rows.last();
  await added.getByLabel('Label').fill('Second Claude');
  await added.getByRole('button', { name: 'Duplicate' }).click();
  await expect(rows).toHaveCount(originalCount + 2);
  const duplicateID = await rows.last().getAttribute('data-reviewer-id');
  const duplicate = page.locator(`[data-reviewer-id="${duplicateID}"]`);
  await expect(duplicate.getByLabel('Label')).toHaveValue('Second Claude copy');
  await duplicate.getByRole('button', { name: 'Move up' }).click();
  await expect(rows.nth(originalCount).getByLabel('Label')).toHaveValue('Second Claude copy');
  await duplicate.getByRole('button', { name: 'Remove' }).click();
  await expect(rows).toHaveCount(originalCount + 1);

  const antigravity = page.locator('[data-provider="antigravity"]').first();
  await antigravity.getByLabel('Model variant').selectOption('__custom__');
  await antigravity.getByLabel('Custom model ID').fill('gemini-custom');
  await expect(antigravity.getByLabel('Reasoning effort')).toBeVisible();
  await antigravity.getByLabel('Model variant').selectOption('gemini-3.8-flash-high');
  await expect(antigravity.getByLabel('Reasoning effort')).toHaveValue('high');
  await expect(antigravity.getByLabel('Reasoning effort')).toBeHidden();
  await expect(antigravity.getByLabel('Reasoning effort')).toBeDisabled();
  await expect(antigravity.getByLabel('Custom model ID')).toBeHidden();
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  expect(errors).toEqual([]);
});

test('custom model and effort remain editable without JavaScript', async ({ browser }) => {
  const context = await browser.newContext({ javaScriptEnabled: false });
  try {
    const page = await context.newPage();
    await page.goto(`${baseURL}/settings`);
    const codex = page.locator('[data-provider="codex"]').first();
    await codex.getByLabel('Model', { exact: true }).selectOption('__custom__');
    await codex.getByLabel('Custom model ID').fill('custom-model-id');
    await codex.getByLabel('Reasoning effort', { exact: true }).selectOption('__custom__');
    await codex.getByLabel('Custom effort').fill('custom-effort');
    const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
    await page.getByRole('button', { name: 'Save installation defaults' }).click();
    const body = new URLSearchParams((await submitted).postData());
    expect(body.get('codex_model')).toBe('__custom__');
    expect(body.get('codex_model_custom')).toBe('custom-model-id');
    expect(body.get('codex_reasoning')).toBe('__custom__');
    expect(body.get('codex_reasoning_custom')).toBe('custom-effort');
    const antigravity = page.locator('[data-provider="antigravity"]').first();
    await expect(antigravity.getByLabel('Reasoning effort', { exact: true })).toBeHidden();
    await expect(antigravity.locator('#antigravity_reasoning')).toBeDisabled();
    await expect(antigravity.locator('#antigravity_model_custom')).toHaveValue('gemini-3.8-flash-low');
  } finally {
    await context.close();
  }
});


test('repository blocks have complete intent, independent reset and visible inherited cards', async ({ page }) => {
  const errors=[]; page.on('pageerror',error=>errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42`);
  await expect(page.locator('#reviewer-list-source')).toHaveText('Inherited from installation');
  await expect(page.locator('#codex_model')).toBeDisabled();
  await expect(page.locator('[name$="_inherit"]')).toHaveCount(4);
  await page.locator('#reviewers_inherit').uncheck();
  await expect(page.locator('#reviewer-list-source')).toHaveText('Repository override');
  await expect(page.locator('#codex_model')).toBeEnabled();
  await expect(page.locator('#claude_review_intensity')).toBeEnabled();
  await expect(page.locator('[name=_normalization_inherit]')).toBeChecked();
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click();
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  await expect(page.locator('#codex_model')).toBeDisabled();
  await page.locator('#reviewers_inherit').uncheck();
  await page.locator('[name=_combination_inherit]').uncheck();
  await page.locator('#_combination_reasoning').selectOption('high');
  await expect(page.locator('#_combination_agent')).toBeEnabled();
  await expect(page.locator('#_combination_model')).toBeEnabled();
  await expect(page.locator('#_normalization_agent')).toBeDisabled();
  await expect(page.locator('[name=followups_inherit]')).toBeChecked();
  const submitted=page.waitForRequest(request=>request.method()==='POST' && new URL(request.url()).pathname==='/settings');
  await page.getByRole('button',{name:'Save repository settings',exact:true}).click();
  const body=new URLSearchParams((await submitted).postData());
  expect(body.get('reviewer_list_version')).toBe('4');
  expect(body.has('reviewers_inherit')).toBe(false);
  expect(body.get('codex_model')).toBe('gpt-5.6-luna');
  expect(body.get('codex_reasoning')).toBe('low');
  expect(body.get('codex_label')).toBe('codex');
  expect(body.get('claude_review_intensity')).toBe('medium');
  expect(body.get('_combination_agent')).toBe('codex');
  expect(body.get('_combination_model')).toBe('gpt-5.6-luna');
  expect(body.get('_combination_reasoning')).toBe('high');
  expect(body.get('_normalization_inherit')).toBe('on');
  expect(body.has('_normalization_model')).toBe(false);
  expect([...body.keys()].filter(key=>key.endsWith('_inherit'))).toEqual(['followups_inherit','_normalization_inherit']);
  expect(errors).toEqual([]);
});

test('list operations save complete settings and reset all membership and fields', async ({ page }) => {
  const errors=[]; page.on('pageerror',error=>errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42`);
  const rows=page.locator('#review-settings-form [data-reviewer-id]');
  const count=await rows.count();
  await page.locator('#reviewers_inherit').uncheck();
  await page.locator('#codex_label').fill('Explicit primary label');
  await page.getByRole('button',{name:'Add reviewer',exact:true}).click();
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  await expect(rows).toHaveCount(count+1);
  await expect(rows.last().getByLabel('Model', {exact:true})).toBeEnabled();
  await page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click();
  await expect(rows).toHaveCount(count);
  await expect(page.locator('#reviewers_inherit')).toBeChecked();
  await expect(page.locator('#codex_label')).toHaveValue('codex');
  await expect(page.locator('#codex_model')).toBeDisabled();
  await rows.first().getByRole('button',{name:'Remove',exact:true}).click();
  await expect(rows).toHaveCount(count-1);
  await page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click();
  await expect(rows).toHaveCount(count);
  await expect(page.locator('#codex_model')).toBeDisabled();
  await expect(page.locator('[name=_normalization_inherit]')).toBeChecked();
  await expect(page.locator('[name=_combination_inherit]')).toBeChecked();
  expect(errors).toEqual([]);
});

test('no-op reviewer moves retain inherited membership when another setting is saved', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42`);
  const rows = page.locator('#review-settings-form [data-reviewer-id]');
  const original = await rows.evaluateAll(rows => rows.map(row => row.dataset.reviewerId));
  await rows.first().getByRole('button', { name: /^Move .+ up$/ }).click();
  await rows.last().getByRole('button', { name: /^Move .+ down$/ }).click();
  await expect(page.locator('#reviewers_inherit')).toBeChecked();
  await expect(page.getByRole('button', { name: 'Save repository settings', exact: true })).toBeDisabled();
  expect(await rows.evaluateAll(rows => rows.map(row => row.dataset.reviewerId))).toEqual(original);
  await page.locator('[name=followups_inherit]').uncheck();
  await page.locator('#automatic_followups').fill('1');
  await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
  const submitted = page.waitForRequest(request => request.method() === 'POST');
  await page.getByRole('button', { name: 'Save repository settings', exact: true }).click();
  const body = new URLSearchParams((await submitted).postData());
  expect(body.get('reviewers_inherit')).toBe('on');
  expect(body.get('automatic_followups')).toBe('1');
  await expect(page.getByRole('button', { name: 'Save repository settings', exact: true })).toBeDisabled();
  await rows.first().getByRole('button', { name: /^Move .+ down$/ }).click();
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  expect(await rows.evaluateAll(rows => rows.map(row => row.dataset.reviewerId))).toEqual([original[1], original[0], ...original.slice(2)]);
});

test('removing every reviewer submits an empty customized list with other edits', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42`);
  const rows = page.locator('#review-settings-form [data-reviewer-id]');
  while (await rows.count()) await rows.first().getByRole('button', { name: 'Remove', exact: true }).click();
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  await expect(page.locator('#reviewer-summary')).toHaveText('0 of 10 enabled');
  await expect(page.locator('#reviews-paused')).toBeVisible();
  await page.locator('[name=followups_inherit]').uncheck();
  await page.locator('#automatic_followups').fill('0');
  await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
  const submitted = page.waitForRequest(request => request.method() === 'POST');
  await page.getByRole('button', { name: 'Save repository settings', exact: true }).click();
  const body = new URLSearchParams((await submitted).postData());
  expect(body.has('reviewer_order')).toBe(false);
  expect(body.has('reviewers_inherit')).toBe(false);
  expect(body.get('automatic_followups')).toBe('0');
});

for (const javaScriptEnabled of [true, false]) {
  for (const inaccessible of [false, true]) {
    test(`unconfirmed removal reloads saved settings without inventing edits (inaccessible ${inaccessible}, JavaScript ${javaScriptEnabled})`, async ({ browser }) => {
      const context = await browser.newContext({ javaScriptEnabled });
      try {
        const page = await context.newPage();
        const fixture = inaccessible ? 'settings-inaccessible-removal' : 'settings-removal';
        const settingsURL = `${baseURL}/settings${inaccessible ? '' : '?repository=42'}`;
        await page.goto(`${settingsURL}${inaccessible ? '?' : '&'}fixture=${fixture}-unconfirmed`);
        await expect(page.getByRole('alert')).toContainText('load the current revision before retrying');
        await expect(page.getByRole('alert')).not.toContainText('discard');
        await expect(page.getByRole('alert')).not.toContainText('Your entries');
        await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
        if (javaScriptEnabled) await expect(page.locator('.settings-save-bar').getByRole('button')).toBeDisabled();
        await page.route(settingsURL, route => route.fulfill({ status: 200, contentType: 'text/html', body: pages[`${fixture}-current`] }));
        const reload = page.waitForRequest(request => request.method() === 'GET' && request.url() === settingsURL);
        await page.getByRole('link', { name: 'Reload saved settings', exact: true }).click();
        await reload;
        await expect(page.locator('#review-settings-form [name=revision]')).toHaveValue('1');
        await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
        if (javaScriptEnabled && !inaccessible) page.once('dialog', dialog => dialog.accept());
        const submitted = page.waitForRequest(request => request.method() === 'POST');
        await page.getByRole('button', { name: inaccessible ? 'Remove stored override' : 'Remove all repository overrides', exact: true }).click();
        const body = new URLSearchParams((await submitted).postData());
        expect(body.get('revision')).toBe('1');
        expect(body.get(inaccessible ? 'remove_inaccessible' : 'remove_all')).toBe(inaccessible ? '42' : 'on');
      } finally {
        await context.close();
      }
    });
  }

  test(`recovery conflicts reload the current revision with GET before retrying (JavaScript ${javaScriptEnabled})`, async ({ browser }) => {
    const context = await browser.newContext({ javaScriptEnabled });
    try {
      const page = await context.newPage();
      const response = await page.goto(`${baseURL}/settings?repository=42&fixture=settings-recovery-conflict`);
      expect(response.status()).toBe(409);
      await expect(page.locator('#remove-overrides-form [name=revision]')).toHaveValue('0');
      await page.route('**/settings?repository=42', route => route.fulfill({ status: 503, contentType: 'text/html', body: pages['settings-recovery-current'] }));
      const reload = page.waitForRequest(request => request.method() === 'GET' && request.url() === `${baseURL}/settings?repository=42`);
      await page.getByRole('link', { name: 'Reload saved settings', exact: true }).click();
      await reload;
      await expect(page.locator('#remove-overrides-form [name=revision]')).toHaveValue('1');
      await expect(page.locator('#review-settings-form')).toHaveCount(0);
      await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
      if (javaScriptEnabled) page.once('dialog', dialog => dialog.accept());
      const submitted = page.waitForRequest(request => request.method() === 'POST');
      await page.getByRole('button', { name: 'Remove all repository overrides', exact: true }).click();
      const body = new URLSearchParams((await submitted).postData());
      expect(body.get('remove_all')).toBe('on');
      expect(body.get('repository')).toBe('42');
      expect(body.get('revision')).toBe('1');
    } finally {
      await context.close();
    }
  });

  test(`unresolved overrides have a recovery action without a guessed settings form (JavaScript ${javaScriptEnabled})`, async ({ browser }) => {
    const context = await browser.newContext({ javaScriptEnabled });
    try {
      const page = await context.newPage();
      const errors = [];
      page.on('pageerror', error => errors.push(error.message));
      const response = await page.goto(`${baseURL}/settings?repository=42&fixture=settings-recovery`);
      expect(response.status()).toBe(503);
      await expect(page.getByRole('alert')).toContainText('could not be resolved');
      await expect(page.locator('#review-settings-form')).toHaveCount(0);
      const remove = page.getByRole('button', { name: 'Remove all repository overrides', exact: true });
      await expect(remove).toBeEnabled();
      if (javaScriptEnabled) {
        page.once('dialog', dialog => dialog.dismiss());
        await remove.click();
        await expect(remove).toBeEnabled();
        page.once('dialog', dialog => dialog.accept());
      }
      await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
      const submitted = page.waitForRequest(request => request.method() === 'POST');
      await remove.click();
      const body = new URLSearchParams((await submitted).postData());
      expect(body.get('remove_all')).toBe('on');
      expect(body.get('repository')).toBe('42');
      expect(body.get('revision')).toBe('0');
      expect(body.get('csrf')).toBeTruthy();
      expect(body.has('reviewer_order')).toBe(false);
      expect(errors).toEqual([]);
    } finally {
      await context.close();
    }
  });
}

test('recovery suppresses duplicate removal while the response is pending', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-recovery`);
  const remove = page.getByRole('button', { name: 'Remove all repository overrides', exact: true });
  await remove.scrollIntoViewIfNeeded();
  const button = await remove.boundingBox();
  const requests = [];
  const dialogs = [];
  let release;
  let arrived;
  const pending = new Promise(resolve => { release = resolve; });
  const started = new Promise(resolve => { arrived = resolve; });
  await page.route('**/settings', async route => {
    requests.push(route.request());
    arrived();
    await pending;
    await route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] });
  });
  page.on('dialog', async dialog => { dialogs.push(dialog.type()); await dialog.accept(); });
  try {
    await remove.click({ noWaitAfter: true });
    await started;
    // Locator actions wait for pending navigation. Deliver the user's second
    // click directly while the server response is deliberately held.
    await page.mouse.click(button.x + button.width / 2, button.y + button.height / 2);
    expect(dialogs).toEqual(['confirm']);
    release();
    await expect(page.locator('#review-settings-form')).toBeVisible();
    expect(requests).toHaveLength(1);
    expect(new URLSearchParams(requests[0].postData()).get('remove_all')).toBe('on');
  } finally {
    release();
  }
});

test('recovery can retry after canceled submission and returning through browser history', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-recovery`);
  const remove = page.getByRole('button', { name: 'Remove all repository overrides', exact: true });
  // Cancel native submission after the application's confirmation listener.
  await page.evaluate(() => document.getElementById('remove-overrides-form').addEventListener('submit', event => event.preventDefault(), { once: true }));
  page.once('dialog', dialog => dialog.accept());
  await remove.click();
  await expect(remove).toBeEnabled();
  await expect(page).toHaveURL(`${baseURL}/settings?repository=42&fixture=settings-recovery`);
  await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
  for (let attempt = 0; attempt < 2; attempt++) {
    page.once('dialog', dialog => dialog.accept());
    const submitted = page.waitForRequest(request => request.method() === 'POST');
    await remove.click();
    const body = new URLSearchParams((await submitted).postData());
    expect(body.get('remove_all')).toBe('on');
    expect(body.get('revision')).toBe('0');
    await expect(page.locator('#review-settings-form')).toBeVisible();
    if (attempt === 0) {
      await page.goBack();
      await expect(remove).toBeVisible();
    }
  }
  expect(errors).toEqual([]);
});

test('recovery can submit again when a cached page is restored', async ({ page, context }) => {
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-recovery`);
  const remove = page.getByRole('button', { name: 'Remove all repository overrides', exact: true });
  page.on('dialog', dialog => dialog.accept());
  // Submit into another browsing context to retain the latched source
  // document for the restoration event.
  const opened = context.waitForEvent('page');
  await page.evaluate(() => {
    const recovery = document.getElementById('remove-overrides-form');
    // Management's real CSP prohibits child frames. A separate tab retains
    // the source document without bypassing that policy in the fixture.
    window.open('about:blank', 'removal-target');
    recovery.target = 'removal-target';
  });
  const target = await opened;
  await page.route('**/settings', route => route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] }));
  const first = context.waitForEvent('request', request => request.method() === 'POST');
  await remove.click();
  await first;
  // Deliver the persisted-page lifecycle event; Chromium's test launch can
  // disable the cache, so browser back alone does not exercise retained state.
  await page.evaluate(() => {
    document.getElementById('remove-overrides-form').removeAttribute('target');
    window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
  });
  const submitted = page.waitForRequest(request => request.method() === 'POST');
  await remove.click();
  expect(new URLSearchParams((await submitted).postData()).get('remove_all')).toBe('on');
  await expect(page.locator('#review-settings-form')).toBeVisible();
  await target.close();
});

for (const action of ['reset button', 'inherit checkbox']) {
  test(`list ${action} restores all installation values and preserves unsaved custom toggle`, async ({ page }) => {
    const errors=[]; page.on('pageerror', error=>errors.push(error.message));
    await page.goto(`${baseURL}/settings?repository=42&fixture=settings-list-reset`);
    const rows=page.locator('#review-settings-form [data-reviewer-id]');
    await page.locator('#claude_review_intensity').selectOption('high');
    await page.locator('#codex_label').fill('Unsaved custom label');
    await page.getByRole('button',{name:'Add reviewer',exact:true}).click();
    const customCount=await rows.count();
    const reset=async()=> action==='reset button'
      ? page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click()
      : page.locator('#reviewers_inherit').check();
    await reset();
    await expect(rows).toHaveCount(5);
    await expect(page.locator('#codex_label')).toHaveValue('codex');
    await expect(page.locator('#codex_model')).toHaveValue('gpt-5.6-luna');
    await expect(page.locator('#codex_reasoning')).toHaveValue('low');
    await expect(page.locator('[name=codex_enabled]')).toBeChecked();
    await expect(page.locator('#claude_review_intensity')).toHaveValue('medium');
    await expect(page.locator('#codex_model')).toBeDisabled();
    await page.locator('#reviewers_inherit').uncheck();
    await expect(rows).toHaveCount(customCount);
    await expect(page.locator('#codex_label')).toHaveValue('Unsaved custom label');
    await expect(page.locator('#codex_model')).toHaveValue('future-codex');
    await expect(page.locator('#claude_review_intensity')).toHaveValue('high');
    await rows.first().getByRole('button',{name:'Remove',exact:true}).click();
    await reset();
    await expect(rows).toHaveCount(5);
    await expect(page.locator('#codex_label')).toHaveValue('codex');
    await page.route('**/settings',route=>route.fulfill({status:200,contentType:'text/html',body:pages['settings-repository']}));
    const submitted=page.waitForRequest(request=>request.method()==='POST');
    await page.getByRole('button',{name:'Save repository settings',exact:true}).click();
    const body=new URLSearchParams((await submitted).postData());
    expect(body.get('reviewers_inherit')).toBe('on');
    expect(body.has('codex_model')).toBe(false);
    expect(body.has('claude_review_intensity')).toBe(false);
    expect(body.getAll('reviewer_order')).toEqual([]);
    expect(body.get('_normalization_inherit')).toBe('on');
    expect(body.get('_combination_inherit')).toBe('on');
    expect(errors).toEqual([]);
  });
}

test('released sparse settings and failed saves retain complete block provenance and custom choices', async ({ page }) => {
  const errors=[];page.on('pageerror',error=>errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  await expect(page.locator('#codex_model')).toHaveValue('future-codex');
  await expect(page.locator('#codex_reasoning')).toBeEnabled();
  await expect(page.locator('#claude_model')).toBeEnabled();
  await expect(page.locator('#reviewer-list-source')).toHaveText('Repository override');
  await expect(page.locator('[name=_normalization_inherit]')).not.toBeChecked();
  await expect(page.locator('[name=_combination_inherit]')).not.toBeChecked();
  await expect(page.locator('#_normalization_model')).toHaveValue('future-synthesis');
  await page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click();
  await expect(page.locator('#claude_review_intensity')).toHaveValue('medium');
  await expect(page.locator('#codex_model')).toHaveValue('gpt-5.6-luna');
  for (const fixture of ['settings-conflict','settings-save-error']) {
    page.once('dialog',dialog=>dialog.accept());
    await page.goto(`${baseURL}/settings?repository=42&fixture=${fixture}`);
    await expect(page.locator('.settings-notice.error')).toBeVisible();
    await expect(page.locator('#codex_model')).toHaveValue('edited-codex');
    await expect(page.locator('#codex_model')).toBeEnabled();
    await expect(page.locator('#codex_reasoning')).toBeEnabled();
    await expect(page.getByRole('button',{name:'Save repository settings',exact:true})).toBeEnabled();
  }
  const remove=page.waitForRequest(request=>request.method()==='POST' && new URL(request.url()).pathname==='/settings');
  page.once('dialog', dialog => dialog.accept());
  await page.getByRole('button',{name:'Remove all repository overrides',exact:true}).click();
  const body=new URLSearchParams((await remove).postData());
  expect(body.get('remove_all')).toBe('on');expect(body.get('repository')).toBe('42');
  expect(body.has('csrf')).toBe(true);expect(body.has('revision')).toBe(true);
  expect(errors).toEqual([]);
});

test('repository reviewer block enables Claude controls and derives Antigravity effort together', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42`);
  await page.locator('#reviewers_inherit').uncheck();
  await page.locator('#antigravity_model').selectOption('gemini-3.8-flash-high');
  await expect(page.locator('#antigravity_reasoning')).toHaveValue('high');
  await expect(page.locator('#antigravity_effort_field')).toBeHidden();
  await page.locator('#claude_review_intensity').selectOption('low');
  await expect(page.locator('#claude_reasoning')).toHaveValue('high');
  await expect(page.locator('#claude_reasoning')).toBeEnabled();
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  await expect(page.locator('[name=_normalization_inherit]')).toBeChecked();
  await expect(page.locator('[name=_combination_inherit]')).toBeChecked();
});

test('repository controls submit explicit reset and removal without JavaScript', async ({ browser }) => {
  const context=await browser.newContext({javaScriptEnabled:false});
  try {
    const page=await context.newPage();
    await page.route('**/settings',route=>route.request().method()==='POST'
      ? route.fulfill({status:200,contentType:'text/html',body:pages['settings-repository']})
      : route.continue());
    await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
    await expect(page.locator('[data-reviewer-id=codex]')).toBeVisible();
    const reset=page.waitForRequest(request=>request.method()==='POST');
    await page.getByRole('button',{name:'Reset reviewer list to installation',exact:true}).click();
    const body=new URLSearchParams((await reset).postData());
    expect(body.get('reset_list')).toBe('on');
    expect(body.get('reviewer_list_version')).toBe('4');
    expect(body.has('reviewers_inherit')).toBe(false);
    const remove=page.waitForRequest(request=>request.method()==='POST');
    await page.getByRole('button',{name:'Remove all repository overrides',exact:true}).click();
    expect(new URLSearchParams((await remove).postData()).get('remove_all')).toBe('on');
  } finally {await context.close();}
});


for (const [scope, fixture] of [['inherited', 'settings-repository'], ['partial', 'settings-partial']]) {
  test(`actual Save is disabled on a clean ${scope} repository page and reset controls remain usable`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42&fixture=${fixture}`);
    const save = page.getByRole('button', { name: 'Save repository settings', exact: true });
    const reset = page.getByRole('button', { name: 'Reset follow-ups to installation', exact: true });
    await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
    await expect(save).toBeDisabled();
    await expect(reset).toBeEnabled();
    if (scope === 'partial') {
      await expect(page.locator('#automatic_followups')).toHaveValue('0');
      await reset.click();
      await expect(page.locator('[name=followups_inherit]')).toBeChecked();
      await expect(page.locator('#automatic_followups')).toHaveValue('2');
      await expect(save).toBeEnabled();
      await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
    } else {
      await reset.click();
      await expect(save).toBeDisabled();
      await page.locator('#reviewers_inherit').uncheck();
      await page.locator('#codex_label').fill('Explicit repository label');
      await expect(save).toBeEnabled();
      await page.getByRole('button', { name: 'Reset reviewer list to installation', exact: true }).click();
      await expect(save).toBeDisabled();
      await expect(reset).toBeEnabled();
    }
  });
}

test('actual Save shows Saving feedback and stays disabled while its submission is pending', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
  const save = page.locator('.settings-save-bar').getByRole('button');
  const reset = page.getByRole('button', { name: 'Reset follow-ups to installation', exact: true });
  await expect(save).toHaveText('Save repository settings');
  await expect(save).toBeDisabled();
  await reset.click();
  await expect(save).toBeEnabled();
  let releaseResponse;
  const responseReady = new Promise(resolve => { releaseResponse = resolve; });
  await page.route('**/settings', async route => {
    if (route.request().method() !== 'POST') return route.continue();
    await responseReady;
    await route.fulfill({ status: 200, contentType: 'text/html', body: pages['settings-repository'] });
  });
  // Capture visible state after the application's submit listener, before
  // native navigation suspends remote DOM inspection. The real POST still runs.
  await page.evaluate(() => {
    const form = document.getElementById('review-settings-form');
    form.addEventListener('submit', () => {
      const save = form.querySelector('.settings-save-bar button');
      const reset = form.querySelector('[data-reset="followups_inherit"]');
      const state = button => ({ text: button.textContent.trim(), disabled: button.disabled });
      const observed = {
        save: state(save),
        reset: state(reset),
        status: document.getElementById('settings-dirty').textContent,
      };
      // Further input events while submitting must not enable duplicate saves.
      const model = document.getElementById('codex_model');
      model.value = '__custom__';
      model.dispatchEvent(new Event('change', { bubbles: true }));
      const custom = document.getElementById('codex_model_custom');
      custom.value = 'another-model';
      custom.dispatchEvent(new Event('input', { bubbles: true }));
      observed.saveAfterInput = state(save);
      console.log('save-submit-state:' + JSON.stringify(observed));
    }, { once: true });
  });
  const observed = page.waitForEvent('console', { predicate: message => message.text().startsWith('save-submit-state:') });
  const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
  const click = save.click();
  try {
    const state = JSON.parse((await observed).text().slice('save-submit-state:'.length));
    await submitted;
    expect(state.save).toEqual({ text: 'Saving…', disabled: true });
    expect(state.status).toBe('Saving your settings…');
    expect(state.reset).toEqual({ text: 'Reset follow-ups to installation', disabled: false });
    expect(state.saveAfterInput).toEqual({ text: 'Saving…', disabled: true });
  } finally {
    releaseResponse();
    await click;
  }
  await expect(save).toHaveText('Save repository settings');
  await expect(save).toBeDisabled();
  await page.goBack();
  await expect(save).toHaveText('Save repository settings');
  await expect(reset).toHaveText('Reset follow-ups to installation');
  await expect(reset).toBeEnabled();
  expect(errors).toEqual([]);
});

for (const javaScriptEnabled of [true, false]) {
  test(`Enter saves repository edits without resetting a field (JavaScript ${javaScriptEnabled})`, async ({ browser }) => {
    const context = await browser.newContext({ javaScriptEnabled });
    try {
      const page = await context.newPage();
      await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
      const followups = page.getByRole('spinbutton', { name: 'Maximum automatic follow-ups per pull request' });
      await followups.fill('5');
      const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
      await followups.press('Enter');
      const body = new URLSearchParams((await submitted).postData());
      expect(body.get('automatic_followups')).toBe('5');
      expect(body.has('followups_inherit')).toBe(false);
      expect(body.has('reset_field')).toBe(false);
      expect(body.has('reset_list')).toBe(false);
      expect(body.get('codex_model')).toBe('future-codex');
      expect(body.has('codex_model_inherit')).toBe(false);
    } finally { await context.close(); }
  });
}

test('Enter on unchanged repository settings preserves explicit follow-ups without submitting', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
  const requests = [];
  page.on('request', request => { if (request.method() === 'POST') requests.push(request); });
  const followups = page.getByRole('spinbutton', { name: 'Maximum automatic follow-ups per pull request' });
  await followups.press('Enter');
  await expect(followups).toHaveValue('0');
  await expect(page.locator('[name=followups_inherit]')).not.toBeChecked();
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  expect(requests).toHaveLength(0);
});

test('no-JavaScript resets reach the server even when a form field is invalid', async ({ browser }) => {
  const context = await browser.newContext({ javaScriptEnabled: false });
  try {
    const page = await context.newPage();
    for (const [name, resetKey, resetValue] of [
      ['Reset follow-ups to installation', 'reset_field', 'followups'],
      ['Reset reviewer list to installation', 'reset_list', 'on'],
      ['Reset Normalization settings to installation', 'reset_field', '_normalization'],
    ]) {
      await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
      if (resetValue === '_normalization') {
        await page.locator('#codex_model').selectOption('__custom__');
        await page.locator('#codex_model_custom').fill('');
      } else {
        await page.getByRole('spinbutton', { name: 'Maximum automatic follow-ups per pull request' }).fill('');
      }
      const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
      await page.getByRole('button', { name, exact: true }).first().click();
      const body = new URLSearchParams((await submitted).postData());
      expect(body.get(resetKey)).toBe(resetValue);
    }
  } finally { await context.close(); }
});

for (const dirty of [false, true]) {
  test(`removing repository overrides requires confirmation and preserves ${dirty ? 'unsaved edits' : 'saved settings'} when canceled`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
    const followups = page.getByRole('spinbutton', { name: 'Maximum automatic follow-ups per pull request' });
    if (dirty) await followups.fill('5');
    const requests = [];
    page.on('request', request => { if (request.method() === 'POST') requests.push(request); });
    let message;
    page.once('dialog', async dialog => {
      expect(dialog.type()).toBe('confirm');
      message = dialog.message();
      await dialog.dismiss();
    });
    await page.getByRole('button', { name: 'Remove all repository overrides', exact: true }).click();
    expect(message).toContain('Remove all repository overrides');
    if (dirty) expect(message).toContain('unsaved changes');
    expect(requests).toHaveLength(0);
    await expect(followups).toHaveValue(dirty ? '5' : '0');
    await expect(page.locator('[name=followups_inherit]')).not.toBeChecked();
    await expect(page.locator('#settings-dirty')).toHaveText(dirty ? 'Unsaved changes' : 'No unsaved changes');
    const dialogs = [];
    page.on('dialog', async dialog => { dialogs.push(dialog.type()); await dialog.accept(); });
    const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
    await page.getByRole('button', { name: 'Remove all repository overrides', exact: true }).click();
    const body = new URLSearchParams((await submitted).postData());
    expect(body.get('remove_all')).toBe('on');
    expect(body.get('repository')).toBe('42');
    expect(body.has('csrf')).toBe(true);
    expect(body.has('revision')).toBe(true);
    expect(dialogs).toEqual(['confirm']);
  });
}

test('normalization agent choices and submitted settings stay independent of combination', async ({ page }) => {
  const errors=[];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(`${baseURL}/settings`);
  const combinationModel=await page.locator('#_combination_model').inputValue();
  const reviewerIntensity=await page.locator('#claude_review_intensity').inputValue();
  await page.locator('#_normalization_agent').selectOption('claude');
  await expect(page.locator('#_normalization_model').getByRole('option', {name:'sonnet',exact:true})).toHaveCount(1);
  await page.locator('#_normalization_model').selectOption('__custom__');
  await page.locator('#_normalization_model_custom').fill('claude-haiku-5-5');
  await page.locator('#_normalization_reasoning').selectOption('medium');
  await expect(page.locator('#_combination_agent')).toHaveValue('codex');
  await expect(page.locator('#_combination_model')).toHaveValue(combinationModel);
  await expect(page.locator('#claude_review_intensity')).toHaveValue(reviewerIntensity);
  await expect(page.locator('#_normalization_review_intensity')).toHaveCount(0);
  const submitted=page.waitForRequest(request=>request.method()==='POST' && new URL(request.url()).pathname==='/settings');
  await page.getByRole('button',{name:'Save installation defaults',exact:true}).click();
  const body=new URLSearchParams((await submitted).postData());
  expect(body.get('_normalization_agent')).toBe('claude');
  expect(body.get('_normalization_model_custom')).toBe('claude-haiku-5-5');
  expect(body.get('_normalization_reasoning')).toBe('medium');
  expect(body.get('_combination_agent')).toBe('codex');
  expect(body.get('_combination_model')).toBe(combinationModel);
  expect(body.get('reviewer_list_version')).toBe('4');
  expect(errors).toEqual([]);
});


test('Antigravity stage variants determine effort without changing the combination agent', async ({ page }) => {
  await page.goto(`${baseURL}/settings`);
  await page.locator('#_normalization_agent').selectOption('antigravity');
  await page.locator('#_normalization_model').selectOption('__custom__');
  await page.locator('#_normalization_model_custom').fill('claude-opus-5-5-high');
  await expect(page.locator('#_normalization_effort_field')).toBeHidden();
  await expect(page.locator('#_normalization_reasoning')).toBeDisabled();
  await expect(page.locator('#_combination_agent')).toHaveValue('codex');
  const submitted=page.waitForRequest(request=>request.method()==='POST' && new URL(request.url()).pathname==='/settings');
  await page.getByRole('button',{name:'Save installation defaults',exact:true}).click();
  const body=new URLSearchParams((await submitted).postData());
  expect(body.get('_normalization_agent')).toBe('antigravity');
  expect(body.get('_normalization_model_custom')).toBe('claude-opus-5-5-high');
  expect(body.has('_normalization_reasoning')).toBe(false);
  expect(body.get('_combination_agent')).toBe('codex');
});

for (const scope of ['installation', 'repository']) {
  for (const stage of ['_normalization', '_combination']) {
    for (const provider of ['claude', 'codex', 'grok', 'muse']) {
      test(`${scope} ${stage} reasoning is editable and submitted after switching from Antigravity to ${provider}`, async ({ page }) => {
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        await page.goto(`${baseURL}/settings${scope === 'repository' ? '?repository=42' : ''}`);
        if (scope === 'repository') {
          await page.locator(`[name=${stage}_inherit]`).uncheck();
        }
        const otherStage = stage === '_normalization' ? '_combination' : '_normalization';
        const otherAgent = await page.locator(`#${otherStage}_agent`).inputValue();
        const otherModel = await page.locator(`#${otherStage}_model`).inputValue();
        await page.locator(`#${stage}_agent`).selectOption('antigravity');
        await page.locator(`#${stage}_model`).selectOption('__custom__');
        await page.locator(`#${stage}_model_custom`).fill('gemini-custom-high');
        await expect(page.locator(`#${stage}_effort_field`)).toBeHidden();
        await expect(page.locator(`#${stage}_reasoning`)).toBeDisabled();

        await page.locator(`#${stage}_agent`).selectOption(provider);
        await expect(page.locator(`#${stage}_effort_field`)).toBeVisible();
        await expect(page.locator(`#${stage}_reasoning`)).toBeEnabled();
        await page.locator(`#${stage}_model`).selectOption({ claude: 'sonnet', codex: 'gpt-5.6-luna', grok: 'grok-4.7', muse: 'muse-spark-1.3' }[provider]);
        await page.locator(`#${stage}_reasoning`).selectOption('high');
        await page.locator(`#${stage}_reasoning`).selectOption('__custom__');
        await expect(page.locator(`#${stage}_reasoning_custom`)).toBeVisible();
        await expect(page.locator(`#${stage}_reasoning_custom`)).toBeEnabled();
        await page.locator(`#${stage}_reasoning_custom`).fill('high');
        await expect(page.locator(`#${otherStage}_agent`)).toHaveValue(otherAgent);
        await expect(page.locator(`#${otherStage}_model`)).toHaveValue(otherModel);

        const submitted = page.waitForRequest(request => request.method() === 'POST' && new URL(request.url()).pathname === '/settings');
        await page.getByRole('button', { name: scope === 'repository' ? 'Save repository settings' : 'Save installation defaults', exact: true }).click();
        const body = new URLSearchParams((await submitted).postData());
        expect(body.get(`${stage}_agent`)).toBe(provider);
        expect(body.get(`${stage}_reasoning`)).toBe('__custom__');
        expect(body.get(`${stage}_reasoning_custom`)).toBe('high');
        expect(errors).toEqual([]);
      });
    }
  }
}

for (const stage of ['_normalization', '_combination']) {
  test(`${stage} whole-block reset restores installation tuple and preserves unsaved custom toggle`, async ({page})=>{
    const errors=[]; page.on('pageerror',error=>errors.push(error.message));
    await page.goto(`${baseURL}/settings?repository=42`);
    const other=stage==='_normalization'?'_combination':'_normalization';
    const control=page.locator(`[name=${stage}_inherit]`);
    await control.uncheck();
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await page.locator(`#${stage}_model`).selectOption('__custom__');
    await page.locator(`#${stage}_model_custom`).fill('private-claude-model');
    await page.locator(`#${stage}_reasoning`).selectOption('max');
    await control.check();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('codex');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveValue('low');
    await expect(page.locator(`#${stage}_agent`)).toBeDisabled();
    await control.uncheck();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('private-claude-model');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveValue('max');
    await page.getByRole('button',{name:`Reset ${stage==='_normalization'?'Normalization':'Combination'} settings to installation`,exact:true}).click();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('codex');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveValue('low');
    await expect(page.locator(`[name=${other}_inherit]`)).toBeChecked();
    await expect(page.locator('#reviewers_inherit')).toBeChecked();
    await expect(page.locator('[name=followups_inherit]')).toBeChecked();
    await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
    expect(errors).toEqual([]);
  });
}

for (const scope of ['installation', 'repository']) {
  for (const stage of ['_normalization', '_combination']) {
    for (const newChoice of ['sonnet', '__custom__']) {
      test(`${scope} ${stage} catalog provider switch requires an explicit model choice: ${newChoice}`, async ({ page }) => {
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        await page.goto(`${baseURL}/settings${scope === 'repository' ? '?repository=42' : ''}`);
        if (scope === 'repository') await page.locator(`[name=${stage}_inherit]`).uncheck();
        const other = stage === '_normalization' ? '_combination' : '_normalization';
        const model = page.locator(`#${stage}_model`);
        await expect(model).toHaveValue('gpt-5.6-luna');
        await page.locator(`#${stage}_agent`).selectOption('claude');
        await expect(model).toHaveValue('');
        await expect(model.locator('option:checked')).toHaveText('Choose a model…');
        await expect(page.locator(`#${stage}_model_custom`)).toBeHidden();
        await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('');
        const save = page.getByRole('button', { name: scope === 'repository' ? 'Save repository settings' : 'Save installation defaults', exact: true });
        const posts = [];
        page.on('request', request => { if (request.method() === 'POST') posts.push(request); });
        await save.click();
        await expect(model).toBeFocused();
        expect(posts).toHaveLength(0);
        // An unrelated field edit must not reinterpret the pending choice.
        await page.locator(`#${stage}_reasoning`).selectOption('high');
        await expect(model).toHaveValue('');
        await expect(page.locator(`#${other}_agent`)).toHaveValue('codex');
        await expect(page.locator(`#${other}_model`)).toHaveValue('gpt-5.6-luna');
        if (scope === 'repository') {
          for (const block of [other, 'reviewers', 'followups']) await expect(page.locator(`[name=${block}_inherit]`)).toBeChecked();
        }
        await model.selectOption(newChoice);
        if (newChoice === '__custom__') {
          await expect(page.locator(`#${stage}_model_custom`)).toBeVisible();
          await page.locator(`#${stage}_model_custom`).fill('gpt-5.6-luna');
        }
        const submitted = page.waitForRequest(request => request.method() === 'POST');
        await save.click();
        const body = new URLSearchParams((await submitted).postData());
        expect(body.get(`${stage}_agent`)).toBe('claude');
        expect(body.get(`${stage}_model`)).toBe(newChoice);
        if (newChoice === '__custom__') expect(body.get(`${stage}_model_custom`)).toBe('gpt-5.6-luna');
        expect(body.get(`${stage}_reasoning`)).toBe('high');
        if (scope === 'repository') {
          for (const block of [other, 'reviewers', 'followups']) expect(body.get(`${block}_inherit`)).toBe('on');
          expect(body.has(`${other}_model`)).toBe(false);
        } else expect(body.get(`${other}_model`)).toBe('gpt-5.6-luna');
        expect(errors).toEqual([]);
      });
    }
  }
}

for (const stage of ['_normalization', '_combination']) {
  test(`${stage} explicit custom catalog ID stays custom across provider changes and full restoration`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42`);
    const inherit = page.locator(`[name=${stage}_inherit]`);
    await inherit.uncheck();
    await page.locator(`#${stage}_model`).selectOption('__custom__');
    await page.locator(`#${stage}_model_custom`).fill('gpt-5.6-luna');
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('gpt-5.6-luna');
    await inherit.check();
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await inherit.uncheck();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('gpt-5.6-luna');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveValue('low');
  });

  test(`${stage} saved custom ID is preserved on render, provider switch and complete-block reset`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
    const other = stage === '_normalization' ? '_combination' : '_normalization';
    await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('future-synthesis');
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('future-synthesis');
    await expect(page.locator(`#${other}_model`)).toHaveValue('future-synthesis');
    await page.locator(`[name=${stage}_inherit]`).check();
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await page.locator(`[name=${stage}_inherit]`).uncheck();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('future-synthesis');
    await page.locator(`#${stage}_agent`).selectOption('codex');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('future-synthesis');
    await page.locator(`[name=${stage}_inherit]`).check();
    await page.locator(`[name=${stage}_inherit]`).uncheck();
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('future-synthesis');
    await expect(page.locator(`#${other}_agent`)).toHaveValue('codex');
    await expect(page.locator(`#${other}_model`)).toHaveValue('future-synthesis');
  });

  test(`${stage} saved noncatalog select and shared catalog ID survive complete-block restoration`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42&fixture=settings-partial`);
    const inherit = page.locator(`[name=${stage}_inherit]`);
    // Saved custom IDs render as retained select options, rather than Custom.
    await inherit.check();
    await inherit.uncheck();
    await expect(page.locator(`#${stage}_model`)).toHaveValue('future-synthesis');
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await page.locator(`#${stage}_model`).selectOption('claude-sonnet-4-6');
    await page.locator(`#${stage}_agent`).selectOption('antigravity');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('claude-sonnet-4-6');
    await expect(page.locator(`#${stage}_model_custom`)).toBeHidden();
    await inherit.check();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('codex');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await inherit.uncheck();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('antigravity');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('claude-sonnet-4-6');
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('claude-sonnet-4-6');
  });

  test(`${stage} pending model choice survives toggling whole-block inheritance`, async ({ page }) => {
    await page.goto(`${baseURL}/settings?repository=42`);
    const inherit = page.locator(`[name=${stage}_inherit]`);
    await inherit.uncheck();
    await page.locator(`#${stage}_agent`).selectOption('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('');
    await inherit.check();
    await expect(page.locator(`#${stage}_model`)).toHaveValue('gpt-5.6-luna');
    await inherit.uncheck();
    await expect(page.locator(`#${stage}_agent`)).toHaveValue('claude');
    await expect(page.locator(`#${stage}_model`)).toHaveValue('');
  });
}

for (const javaScriptEnabled of [true, false]) {
  test(`HTTP rejected catalog provider switch requires a new choice on the rendered page (JavaScript=${javaScriptEnabled})`, async ({ browser }) => {
    const context = await browser.newContext({ javaScriptEnabled });
    try {
      const page = await context.newPage();
      await page.goto(`${baseURL}/settings?repository=42&fixture=settings-stage-switch-error`);
      await expect(page.locator('#_normalization_agent')).toHaveValue('claude');
      await expect(page.locator('#_normalization_model')).toHaveValue('');
      await expect(page.locator('#_normalization_error')).toContainText('Choose a model for the selected agent');
      await expect(page.locator('#_combination_model')).toHaveValue('gpt-5.6-luna');
      for (const block of ['_combination', 'reviewers', 'followups']) await expect(page.locator(`[name=${block}_inherit]`)).toBeChecked();
      const posts = [];
      page.on('request', request => { if (request.method() === 'POST') posts.push(request); });
      await page.getByRole('button', { name: 'Save repository settings', exact: true }).click();
      await expect(page.locator('#_normalization_model')).toBeFocused();
      expect(posts).toHaveLength(0);
      await page.locator('#_normalization_model').selectOption('__custom__');
      await page.locator('#_normalization_model_custom').fill('gpt-5.6-luna');
      const submitted = page.waitForRequest(request => request.method() === 'POST');
      await page.getByRole('button', { name: 'Save repository settings', exact: true }).click();
      const body = new URLSearchParams((await submitted).postData());
      expect(body.get('_normalization_agent')).toBe('claude');
      expect(body.get('_normalization_model')).toBe('__custom__');
      expect(body.get('_normalization_model_custom')).toBe('gpt-5.6-luna');
      expect(body.get('_combination_inherit')).toBe('on');
    } finally {
      await context.close();
    }
  });
}

test('empty legacy synthesis fields show inherited independent stage blocks and restore saved defaults', async ({ page }) => {
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-empty-synthesis`);
  for (const block of ['reviewers', 'followups', '_normalization', '_combination']) await expect(page.locator(`[name=${block}_inherit]`)).toBeChecked();
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  await expect(page.locator('#_normalization_agent')).toHaveValue('claude');
  await expect(page.locator('#_normalization_model')).toHaveValue('sonnet');
  await expect(page.locator('#_normalization_model')).toBeDisabled();
  await expect(page.locator('#_normalization_source')).toHaveText('Inherited from installation');
  await expect(page.locator('#_combination_agent')).toHaveValue('muse');
  await expect(page.locator('#_combination_model')).toHaveValue('muse-spark-1.3');
  await expect(page.locator('#_combination_source')).toHaveText('Inherited from installation');
  await page.locator('[name=_normalization_inherit]').uncheck();
  await page.locator('#_normalization_agent').selectOption('codex');
  await expect(page.locator('#_normalization_model')).toHaveValue('');
  await page.locator('#_normalization_model').selectOption('gpt-6.1-sol');
  await page.getByRole('button', { name: 'Reset Normalization settings to installation', exact: true }).click();
  await expect(page.locator('#_normalization_agent')).toHaveValue('claude');
  await expect(page.locator('#_normalization_model')).toHaveValue('sonnet');
  await expect(page.locator('#_normalization_reasoning')).toHaveValue('high');
  await expect(page.locator('#_combination_model')).toHaveValue('muse-spark-1.3');
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
});

test('rejected legacy installation draft retains edits with saved stage-default metadata and can submit a repair', async ({ page }) => {
  await page.goto(`${baseURL}/settings?fixture=settings-legacy-installation-error`);
  await expect(page.locator('[name=reviewer_list_version]')).toHaveValue('4');
  for (const stage of ['_normalization', '_combination']) {
    await expect(page.locator(`#${stage}_model`)).toHaveValue('__custom__');
    await expect(page.locator(`#${stage}_model_custom`)).toHaveValue('bad model');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveValue('high');
    await expect(page.locator(`#${stage}_model`)).toHaveAttribute('data-default', 'gpt-5.6-luna');
    await expect(page.locator(`#${stage}_reasoning`)).toHaveAttribute('data-default', 'low');
    await page.locator(`#${stage}_model`).selectOption('gpt-6.1-sol');
  }
  await expect(page.locator('#codex_model')).toHaveValue('gpt-5.6-luna');
  const submitted = page.waitForRequest(request => request.method() === 'POST');
  await page.getByRole('button', { name: 'Save installation defaults', exact: true }).click();
  const body = new URLSearchParams((await submitted).postData());
  for (const stage of ['_normalization', '_combination']) {
    expect(body.get(`${stage}_model`)).toBe('gpt-6.1-sol');
    expect(body.get(`${stage}_reasoning`)).toBe('high');
  }
  expect(body.has('synthesis_model')).toBe(false);
  expect(body.get('codex_model')).toBe('gpt-5.6-luna');
});

test('no-JavaScript customization submits the entire displayed inherited blocks',async({browser})=>{
 const context=await browser.newContext({javaScriptEnabled:false});
 try {
  const page=await context.newPage(); await page.goto(`${baseURL}/settings?repository=42`);
  await expect(page.locator('#codex_model')).toBeDisabled();
  await expect(page.locator('#_normalization_agent')).toBeDisabled();
  await page.locator('#reviewers_inherit').uncheck();
  await page.locator('[name=_normalization_inherit]').uncheck();
  const submitted=page.waitForRequest(request=>request.method()==='POST');
  await page.getByRole('button',{name:'Save repository settings',exact:true}).click();
  const body=new URLSearchParams((await submitted).postData());
  expect(body.getAll('reviewer_order')).toEqual(['codex','claude','antigravity','grok','muse']);
  expect(body.get('codex_model')).toBe('gpt-5.6-luna'); expect(body.get('codex_reasoning')).toBe('low');
  expect(body.get('claude_review_intensity')).toBe('medium');
  expect(body.get('_normalization_agent')).toBe('codex'); expect(body.get('_normalization_model')).toBe('gpt-5.6-luna'); expect(body.get('_normalization_reasoning')).toBe('low');
  expect(body.get('_combination_inherit')).toBe('on'); expect(body.get('followups_inherit')).toBe('on');
  for(const key of ['codex_model','codex_reasoning','_normalization_agent','_normalization_model','_normalization_reasoning']) expect(body.getAll(key)).toHaveLength(1);
 } finally {await context.close();}
});


test('model refresh preserves unsaved choices, custom drafts and repository inheritance', async ({ page }) => {
  let posts = 0;
  await page.route('**/settings/models/refresh', async route => {
    posts++;
    expect(route.request().method()).toBe('POST');
    expect(new URLSearchParams(route.request().postData()).get('csrf')).toBeTruthy();
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ providers: [{ provider: 'claude', models: ['haiku', 'claude-haiku-5-5'], efforts: ['low', 'medium', 'high'], updated: 1800000100, refreshing: false, message: 'Model choices are refreshed automatically each day.' }] }) });
  });
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-model-catalog`);
  await page.locator('#reviewers_inherit').uncheck();
  const claude = page.locator('[data-reviewer-id][data-provider="claude"]');
  const model = claude.locator('select[data-choice="model"]');
  await model.selectOption('__custom__');
  const custom = claude.locator('input[id$="_model_custom"]');
  await custom.fill('my-saved-custom-model');
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await page.getByRole('button', { name: 'Refresh models', exact: true }).click();
  await expect(model.locator('option[value="claude-haiku-5-5"]')).toHaveCount(1);
  await expect(model).toHaveValue('__custom__');
  await expect(custom).toHaveValue('my-saved-custom-model');
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await expect(page.locator('#reviewers_inherit')).not.toBeChecked();
  await expect(page.locator('[name=_combination_inherit]')).toBeChecked();
  expect(posts).toBe(1);
});

test('model refresh failure retains options and exposes an actionable retry', async ({ page }) => {
  await page.route('**/settings/models/refresh', route => route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ providers: [{ provider: 'claude', models: ['haiku', 'sonnet'], efforts: ['low', 'medium', 'high'], updated: 1800000000, refreshing: false, failed: true, message: 'Model refresh failed. Previous choices are retained; retry refresh.' }] }) }));
  await page.goto(`${baseURL}/settings?fixture=settings-model-catalog`);
  const before = await page.locator('#review-settings-form').evaluate(form => [...new FormData(form)]);
  await page.getByRole('button', { name: 'Refresh models', exact: true }).click();
  await expect(page.locator('#model-catalog-notice')).toContainText('retry shortly');
  await expect(page.locator('[data-catalog-provider="claude"]')).toContainText('Previous choices are retained');
  expect(await page.locator('#review-settings-form').evaluate(form => [...new FormData(form)])).toEqual(before);
  await expect(page.locator('#settings-dirty')).toHaveText('No unsaved changes');
  await expect(page.getByRole('button', { name: 'Refresh models', exact: true })).toBeEnabled();
});

test('model refresh updates detached custom reviewer cards before inheritance restoration', async ({ page }) => {
  const errors = []; page.on('pageerror', error => errors.push(error.message));
  await page.route('**/settings/models/refresh', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ providers: [
    { provider: 'codex', models: ['gpt-catalog-new'], efforts: ['catalog-effort'], updated: 1800000100, refreshing: false, message: 'Refreshed' },
    { provider: 'claude', models: ['claude-catalog-new'], efforts: ['catalog-effort'], updated: 1800000100, refreshing: false, message: 'Refreshed' },
  ] }) }));
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-model-catalog`);
  const inherit = page.locator('#reviewers_inherit');
  await inherit.uncheck();
  const savedModel = await page.locator('#codex_model').inputValue();
  const savedEffort = await page.locator('#codex_reasoning').inputValue();
  await page.locator('#codex_label').fill('Unsaved detached label');
  await page.locator('#claude_model').selectOption('__custom__');
  await page.locator('#claude_model_custom').fill('my-detached-model');
  await page.locator('#claude_reasoning').selectOption('__custom__');
  await page.locator('#claude_reasoning_custom').fill('my-detached-effort');
  await inherit.check();
  await page.getByRole('button', { name: 'Refresh models', exact: true }).click();
  await expect(page.locator('#codex_model option[value="gpt-catalog-new"]')).toHaveCount(1);
  await expect(inherit).toBeChecked();
  await inherit.uncheck();
  await expect(page.locator('#codex_model option[value="gpt-catalog-new"]')).toHaveCount(1);
  await expect(page.locator('#codex_reasoning option[value="catalog-effort"]')).toHaveCount(1);
  await expect(page.locator('#codex_model')).toHaveValue(savedModel);
  await expect(page.locator('#codex_reasoning')).toHaveValue(savedEffort);
  await expect(page.locator('#codex_label')).toHaveValue('Unsaved detached label');
  await expect(page.locator('#claude_model option[value="claude-catalog-new"]')).toHaveCount(1);
  await expect(page.locator('#claude_reasoning option[value="catalog-effort"]')).toHaveCount(1);
  await expect(page.locator('#claude_model')).toHaveValue('__custom__');
  await expect(page.locator('#claude_model_custom')).toHaveValue('my-detached-model');
  await expect(page.locator('#claude_reasoning')).toHaveValue('__custom__');
  await expect(page.locator('#claude_reasoning_custom')).toHaveValue('my-detached-effort');
  await expect(page.locator('#settings-dirty')).toHaveText('Unsaved changes');
  await expect(page.locator('[name=_combination_inherit]')).toBeChecked();
  await inherit.check();
  await expect(page.locator('#codex_model option[value="gpt-catalog-new"]')).toHaveCount(1);
  expect(errors).toEqual([]);
});

test('model refresh retains the synthesis model placeholder without adding one to efforts', async ({ page }) => {
  await page.route('**/settings/models/refresh', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ providers: [
    { provider: 'codex', models: ['gpt-catalog-new'], efforts: ['low', 'high'], updated: 1800000100, refreshing: false, message: 'Refreshed' },
  ] }) }));
  await page.goto(`${baseURL}/settings?repository=42&fixture=settings-model-catalog`);
  await page.locator('[name=_normalization_inherit]').uncheck();
  const model = page.locator('#_normalization_model');
  const selected = await model.inputValue();
  await expect(model.locator('option[value=""]')).toHaveCount(1);
  await page.getByRole('button', { name: 'Refresh models', exact: true }).click();
  await expect(model.locator('option[value="gpt-catalog-new"]')).toHaveCount(1);
  await expect(model).toHaveValue(selected);
  await expect(model.locator('option[value=""]')).toHaveCount(1);
  await expect(page.locator('#_normalization_reasoning option[value=""]')).toHaveCount(0);
  await model.selectOption('');
  await page.locator('[name=_normalization_inherit]').check();
  await page.locator('[name=_normalization_inherit]').uncheck();
  await expect(model).toHaveValue('');
  await expect(model.locator('option:checked')).toHaveText('Choose a model…');
});
