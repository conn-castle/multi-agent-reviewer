import { test, expect } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

const root = resolve(import.meta.dirname, '..');
let server;
let baseURL;
let pages;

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
  pages = Object.fromEntries(['settings-installation', 'settings-repository', 'connection-waiting', 'connection-complete', 'connection-response']
    .map(name => [name, readFileSync(join(fixtures, `${name}.html`), 'utf8')]));
  const assets = {
    '/assets/settings.js': readFileSync(join(root, 'internal/management/settings.js')),
    '/assets/connection.js': readFileSync(join(root, 'internal/management/connection.js')),
  };
  server = createServer((request, response) => {
    const path = new URL(request.url, 'http://localhost').pathname;
    const asset = assets[path];
    if (asset) {
      response.writeHead(200, { 'Content-Type': 'text/javascript; charset=utf-8' });
      response.end(asset);
      return;
    }
    const key = path === '/settings'
      ? new URL(request.url, 'http://localhost').searchParams.get('repository') === '42' ? 'settings-repository' : 'settings-installation'
      : path === '/connections/claude' ? 'connection-response'
      : path === '/connections/codex' ? 'connection-waiting' : null;
    if (!key) {
      response.writeHead(404);
      response.end();
      return;
    }
    response.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
    response.end(pages[key]);
  });
  await new Promise(resolveListen => server.listen(0, '127.0.0.1', resolveListen));
  baseURL = `http://127.0.0.1:${server.address().port}`;
});

test.afterAll(async () => {
  if (server) await new Promise(resolveClose => server.close(resolveClose));
});

test('connection polling reports an outage and recovers to the completed state', async ({ page }) => {
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  let polls = 0;
  await page.route('**/connections/codex', route => {
    if (route.request().isNavigationRequest()) return route.continue();
    polls++;
    if (polls === 1) return route.fulfill({ status: 503, body: 'temporarily unavailable' });
    return route.fulfill({ status: 200, contentType: 'text/html', body: pages['connection-complete'] });
  });
  await page.goto(`${baseURL}/connections/codex`);
  await expect(page.locator('#connection-status')).toHaveAttribute('data-poll', 'true');
  await expect(page.locator('#connection-network')).toContainText('Status is temporarily unavailable', { timeout: 5000 });
  await expect(page.locator('#connection-status')).toContainText('Codex sign-in completed', { timeout: 5000 });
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
  await expect(page.locator('#reviewer-add-controls')).toBeHidden();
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
