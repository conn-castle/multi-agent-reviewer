import { execFileSync } from 'node:child_process';
import { mkdir, mkdtemp, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, relative } from 'node:path';
import { parseArgs } from 'node:util';
import { chromium, expect } from '@playwright/test';
import { accounts, goFixture, processes, root, staticFixture, websiteFixture } from './fixtures.mjs';
import { websiteCases } from './website.mjs';
import { awsCases, staticCases } from './aws.mjs';
import { writeIndex } from './index.mjs';
import { layoutReview } from './layout-review.mjs';

const { values: { help, only, 'all-states': allStates } } = parseArgs({
  options: { help: { type: 'boolean' }, only: { type: 'string' }, 'all-states': { type: 'boolean' } },
});
if (help) {
  console.log('npm run screenshots --prefix browser-tests [-- --all-states | --only <ID prefix>]');
  console.log('The default run captures representative layouts. --only searches the full state matrix.');
  process.exit(0);
}

const sizes = {
  desktop: { width: 1440, height: 1000 },
  tablet: { width: 834, height: 1112 },
  mobile: { width: 390, height: 844 },
};
const directory = await mkdtemp(join(tmpdir(), 'mar-screenshots-'));
const fixtures = join(directory, 'fixtures');
await mkdir(fixtures);
const processesForRun = processes(fixtures);
const servers = [];
const entries = [];
const failures = [];
const { start } = processesForRun;
const revision = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8' }).trim();
const dirty = Boolean(execFileSync('git', ['status', '--porcelain'], { cwd: root, encoding: 'utf8' }).trim());
const imageIds = new Set();
const mode = only ? 'targeted' : allStates ? 'full' : 'layout';
const matchesScenario = (id) => !only || id.startsWith(only) || only.startsWith(id + '/');
const matchesImage = (id) => !only || id.startsWith(only);
const needSurface = (surface) => !only || surface.startsWith(only) || only.startsWith(surface + '/');
let browser;
let interrupted;
for (const signal of ['SIGINT', 'SIGTERM']) {
  process.once(signal, () => {
    interrupted = signal;
    void browser?.close();
    void processesForRun.close();
  });
}

console.log(`Screenshot run: ${directory}`);
try {
  const cases = [...awsCases, ...(needSurface('website') ? await websiteCases() : [])];
  const origins = {};
  const services = [];
  const active = (surface) => cases.some((item) => item.surface === surface && matchesScenario(item.id));
  // Surfaces whose fixture failed to start. Their failures are recorded, and
  // the other surfaces are still captured.
  const unavailable = new Set();
  const provide = (name, launch) => services.push((async () => {
    try {
      origins[name] = await launch();
    } catch (error) {
      unavailable.add(name);
      throw new Error(`The ${name} fixture did not start: ${error?.message ?? error}`, { cause: error });
    }
  })());
  if (active('website')) provide('website', () => websiteFixture(fixtures, start));
  if (active('dashboard')) provide('dashboard', () => goFixture(start, 'dashboard', 'management',
    'TestWorkspaceBrowserServer', { MAR_WORKSPACE_BROWSER_SERVER: '1', MAR_WORKSPACE_BROWSER_FRESH: '0' },
    /WORKSPACE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/));
  if (active('walkthrough')) {
    for (const size of Object.keys(sizes)) {
      const name = 'walkthrough-' + size;
      provide(name, () => goFixture(start, name, 'management',
        'TestWorkspaceBrowserServer', { MAR_WORKSPACE_BROWSER_SERVER: '1', MAR_WORKSPACE_BROWSER_FRESH: '1' },
        /WORKSPACE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/));
    }
  }
  if (active('updates')) provide('updates', () => goFixture(start, 'updates', 'lifecycle',
    'TestLifecycleBrowserServer', { MAR_LIFECYCLE_BROWSER_SERVER: '1' },
    /LIFECYCLE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/));
  for (const name of ['onboarding', 'basic', 'progress']) {
    if (!needSurface(name)) continue;
    provide(name, async () => {
      const server = await staticFixture(fixtures, name, start);
      servers.push(server);
      cases.push(...staticCases(name, server.pages));
      return server.origin;
    });
  }
  const servicesStarted = await Promise.allSettled(services);
  for (const service of servicesStarted) {
    if (service.status === 'rejected') failures.push({ scenario: 'fixture startup', error: String(service.reason) });
  }
  const layout = mode === 'layout' ? layoutReview(cases, unavailable) : null;
  const chosen = cases.filter(({ id }) => layout ? layout.has(id) : matchesScenario(id));
  if (!chosen.length) throw new Error(`No screenshot scenarios match ${JSON.stringify(only)}`);
  if (new Set(chosen.map(({ id }) => id)).size !== chosen.length) throw new Error('Duplicate scenario IDs');
  browser = await chromium.launch();
  // Keep the three sizes of each flow together. The update and walkthrough
  // fixtures make real state transitions in memory and must run sequentially.
  for (const item of chosen) {
    const target = only?.startsWith(item.id + '/') ? only.slice(item.id.length + 1).split('/') : [];
    for (const [size, viewport] of Object.entries(sizes)) {
      if (target.length > 1 && !size.startsWith(target[1])) continue;
      if (interrupted) throw new Error('Interrupted by ' + interrupted);
      const origin = origins[item.surface === 'walkthrough' ? 'walkthrough-' + size : item.surface];
      if (!origin) {
        failures.push({ scenario: item.id, viewport: size, error: 'The required fixture did not start.' });
        continue;
      }
      const context = await browser.newContext({
        viewport,
        baseURL: origin,
        deviceScaleFactor: 1,
        hasTouch: size !== 'desktop',
        isMobile: size !== 'desktop',
        reducedMotion: 'reduce',
        timezoneId: 'UTC',
        locale: 'en-US',
        serviceWorkers: 'block',
        javaScriptEnabled: item.options?.javaScript !== false,
      });
      try {
        await runCase(item, origin, context, size, viewport, layout?.get(item.id));
      } catch (error) {
        const failure = { scenario: item.id, viewport: size, error: error.message };
        failures.push(failure);
        console.error(`FAIL ${item.id}/${size}: ${error.message.split('\n')[0]}`);
      } finally {
        await context.close();
      }
    }
  }
  if (!entries.length && !failures.length) throw new Error(`No screenshot images match ${JSON.stringify(only)}`);
} catch (error) {
  failures.push({ scenario: 'run', error: error.stack ?? String(error) });
  console.error(error);
} finally {
  const cleanup = await Promise.allSettled([
    browser?.close(),
    processesForRun.close(),
    ...servers.map((server) => server.close()),
  ]);
  for (const result of cleanup) {
    if (result.status === 'rejected') failures.push({ scenario: 'fixture shutdown', error: String(result.reason) });
  }
  entries.sort((a, b) => a.id.localeCompare(b.id));
  const manifest = { revision, dirty, mode, only: only ?? null, viewports: sizes, entries, failures };
  await writeFile(join(directory, 'manifest.json'), JSON.stringify(manifest, null, 2) + '\n');
  await writeIndex(directory, manifest);
  console.log(`${entries.length} images, ${failures.length} failures. Index: ${join(directory, 'index.html')}`);
  if (failures.length) process.exitCode = 1;
}

async function runCase(item, origin, context, size, viewport, states) {
  const { preview = true, profile, signedOut, status = 200, manualVisit } = item.options ?? {};
  const fallback = accounts[profile] ?? accounts.empty;
  const api = new Map([
    ['/api/account', { json: fallback.workspace }],
    ['/api/account/license', { json: { trial: fallback.trial } }],
    ['/api/account/installations', { json: { installations: fallback.installations } }],
    ['/api/account/billing', {
      json: fallback.billing ?? {
        accountId: fallback.workspace.account.id,
        accountRevision: fallback.workspace.account.revision,
        licenseStatus: fallback.trial.status,
        billingLicense: null,
        trial: fallback.trial,
        selectedAccounts: fallback.workspace.github,
        paidCapacity: 0,
        reusableSeats: 0,
        scheduledQuantity: null,
        cancelAtPeriodEnd: false,
        currentPeriodStart: null,
        currentPeriodEnd: null,
        recoveryEndsAt: null,
        currency: 'usd',
        unitAmountCents: 500,
        pendingSeats: [],
        staleReason: null,
      },
    }],
  ]);
  const mocks = [];
  const unexpected = new Set();
  if (item.surface === 'website') {
    const cookie = (name, value) => ({ name, value, url: origin });
    await context.addCookies([
      ...(preview ? [cookie('mar_preview', '1')] : []),
      ...(profile ? [cookie('mar_visual_auth', 'signed-in'), cookie('mar_visual_account', profile)] : []),
      ...(signedOut ? [cookie('mar_visual_auth', 'signed-out')] : []),
    ]);
  }
  // Block real cloud/OAuth requests even if an interaction opens a new tab.
  await context.route('**/*', async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== origin) return route.abort('blockedbyclient');
    const match = mocks.findLast(([path]) => typeof path === 'string' ? path === url.pathname : path.test(url.pathname));
    const response = match ? match[1] : item.surface === 'website' ? api.get(url.pathname) : undefined;
    if (response === 'failed') return route.abort('failed');
    if (typeof response === 'function') return response(route);
    if (response) return route.fulfill(response);
    if (item.surface === 'website' && url.pathname.startsWith('/api/')) {
      unexpected.add(url.pathname);
      return route.fulfill({ status: 501, json: { message: 'No screenshot fixture for this request.' } });
    }
    return route.continue();
  });

  const page = await context.newPage();
  page.setDefaultTimeout(8_000);
  page.setDefaultNavigationTimeout(55_000);
  const pageErrors = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  const failedAssets = new Set();
  page.on('response', (response) => {
    const type = response.request().resourceType();
    if (response.status() >= 400 && ['stylesheet', 'script', 'image', 'font'].includes(type)) {
      failedAssets.add(`HTTP ${response.status()} ${new URL(response.url()).pathname}`);
    }
  });
  const captured = new Set();
  const visit = async (path = item.path, expectedStatus = status) => {
    const response = await page.goto(origin + path);
    if (response && response.status() !== expectedStatus) {
      throw new Error(`${path} returned HTTP ${response.status()}, expected ${expectedStatus}`);
    }
  };
  const mock = (path, response) => { mocks.push([path, response]); };
  const wants = (state) => (!states || states.includes(state)) && matchesImage(`${item.id}/${state}/${size}`);
  const capture = async (state, ready, { viewportOnly = false, target = page } = {}) => {
    await expect(ready).toBeVisible({ timeout: 8_000 });
    if (pageErrors.length) throw new Error('Page error: ' + pageErrors.join('\n'));
    if (failedAssets.size) throw new Error('Assets failed to load: ' + [...failedAssets].join(', '));
    if (unexpected.size) throw new Error('Missing website API fixtures: ' + [...unexpected].join(', '));
    if (!/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(state) || !/^[a-z0-9/-]+$/.test(item.id)) {
      throw new Error(`Invalid image identifier: ${item.id}/${state}`);
    }
    const id = `${item.id}/${state}/${size}`;
    if (!wants(state)) return;
    if (imageIds.has(id)) throw new Error('Duplicate image ID ' + id);
    const destination = join(directory, 'images', item.id, state);
    await mkdir(destination, { recursive: true });
    const path = join(destination, size + '.png');
    const layout = await target.evaluate(async () => {
      await document.fonts.ready;
      await Promise.all([...document.querySelectorAll('.provider-mark img')].map((image) => image.decode()));
      return { viewportWidth: innerWidth, scrollWidth: document.documentElement.scrollWidth };
    });
    const fullPage = !viewportOnly && !await target.getByRole('dialog').first().isVisible();
    await target.screenshot({
      path, fullPage,
      style: 'nextjs-portal { display: none !important; }',
      animations: 'disabled', timeout: 15_000,
    });
    imageIds.add(id);
    entries.push({
      id, scenario: item.id, state, viewport: size, ...viewport, layout, fullPage,
      route: item.path,
      renderedRoute: target.url().startsWith(origin) ? target.url().slice(origin.length) : target.url(),
      profile: profile ?? null,
      title: await target.title(),
      image: relative(directory, path),
    });
    captured.add(state);
  };

  if (!manualVisit) await visit();
  await item.run({ page, mock, capture, wants, visit, origin });
  const missing = states?.filter((state) => !captured.has(state));
  if (missing?.length) throw new Error('Layout review images are missing: ' + missing.join(', '));
  if (!only && !captured.size) throw new Error('Scenario produced no images');
  if (unexpected.size) throw new Error('Missing website API fixtures: ' + [...unexpected].join(', '));
}
