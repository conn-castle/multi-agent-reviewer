import { test, expect } from '@playwright/test';
import { mkdtempSync, rmSync } from 'node:fs';
import { gunzipSync } from 'node:zlib';
import { processes, websiteFixture } from './screenshots/fixtures.mjs';

const decode = (req) => {
  const b = req.postDataBuffer();
  if (!b?.length) return [];
  const d = JSON.parse((b[0] === 0x1f && b[1] === 0x8b ? gunzipSync(b) : b).toString('utf8'));
  return Array.isArray(d) ? d : Array.isArray(d.batch) ? d.batch : [d];
};
const departingHome = (e) => e.event !== '$pageview' && (e.properties?.$pathname ?? (typeof e.properties?.$current_url === 'string' ? new URL(e.properties.$current_url).pathname : '')) === '/';

test('captures marketing pageviews, excludes sensitive routes and 404s, and keeps approval codes out of referrers', async ({ browser }, info) => {
  test.setTimeout(90_000);
  const directory = mkdtempSync(info.outputPath('website-'));
  const runner = processes(directory);
  const context = await browser.newContext({ userAgent: 'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36' });
  try {
    // PostHog suppresses event capture for headless Chromium / webdriver by default.
    await context.addInitScript(() => { Object.defineProperty(navigator, 'webdriver', { get: () => false }); Object.defineProperty(navigator, 'userAgentData', { get: () => undefined }); });
    const origin = await websiteFixture(directory, runner.start, { MAR_WEBSITE_COMING_SOON: 'false', NEXT_PUBLIC_MAR_ANALYTICS_ENABLED: 'true' });
    const requests = [], captured = [], external = [];
    await context.route(/posthog\.com\/|\/lantern\//i, route => {
      const req = route.request(), url = req.url();
      const events = req.method() === 'POST' && url.startsWith(origin + '/lantern/e') ? decode(req) : [];
      if (!url.startsWith(origin + '/lantern/')) external.push(url);
      requests.push({ url, events });
      captured.push(...events);
      return route.fulfill(url.includes('.js') ? { status: 200, contentType: 'application/javascript', body: '' } : { status: 200, contentType: 'application/json', body: '{"status":1}' });
    });
    const page = await context.newPage();
    const code = 'a'.repeat(32);
    await page.goto(`${origin}/sign-in?redirect_url=${encodeURIComponent(`/connect?code=${code}`)}`, { waitUntil: 'networkidle' });
    expect(requests).toEqual([]);
    await page.locator('header a[href="/docs"]').click();
    await page.waitForURL(origin + '/docs');
    await expect.poll(() => captured.some(e => e.event === '$pageview')).toBe(true);
    const stored = await page.evaluate(() => JSON.stringify({ local: { ...localStorage }, session: { ...sessionStorage }, cookie: document.cookie }));
    for (const s of [code, 'redirect_url', '/sign-in']) { expect(JSON.stringify(captured)).not.toContain(s); expect(stored).not.toContain(s); }
    captured.length = 0;
    await page.goto(origin + '/?owner=1&utm_source=test#pricing', { waitUntil: 'networkidle' });
    await expect.poll(() => captured.some(e => e.event === '$pageview')).toBe(true);
    expect(captured.find(e => e.event === '$pageview').properties).toMatchObject({ is_owner: true, utm_source: 'test' });
    await expect(page).toHaveURL(origin + '/?utm_source=test#pricing');
    const firstTouch = (await context.cookies(origin)).find(cookie => cookie.name === 'mar_acq');
    expect(JSON.parse(decodeURIComponent(firstTouch.value))).toEqual({ landing_path: '/docs' });
    requests.length = 0;
    await page.locator('nav a[href="/sign-in"]').click();
    await page.waitForURL(origin + '/sign-in', { waitUntil: 'networkidle' });
    expect(await page.evaluate(() => performance.getEntriesByType('navigation')[0].name)).toBe(origin + '/sign-in');
    expect(requests.filter(r => !r.events.length || !r.events.every(departingHome))).toEqual([]);
    for (const path of ['/sign-in', '/sign-up', '/docs/not-a-page', '/install', '/connect', '/account']) {
      if (path === '/install') await context.addCookies([{ name: 'mar_visual_auth', value: 'signed-in', url: origin }]);
      requests.length = 0;
      await page.goto(origin + path, { waitUntil: 'networkidle' });
      if (path === '/docs/not-a-page') await expect(page.locator('[data-not-found="true"]')).toBeVisible();
      expect(requests, `unexpected analytics on ${path}`).toEqual([]);
    }
    expect(external).toEqual([]);
  } finally {
    await context.close();
    await runner.close();
    rmSync(directory, { recursive: true, force: true });
  }
});
