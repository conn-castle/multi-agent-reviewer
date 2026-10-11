import { test, expect } from '@playwright/test';
import { createServer } from 'node:http';
import { resolve } from 'node:path';
import { build } from '../website/node_modules/esbuild/lib/main.js';

const code = 'a'.repeat(32), replacement = 'b'.repeat(32);
const preview = { link_id: '5920965c-2ff7-4b42-991f-bb7fb7aefea5', label: 'Fixture AWS installation', use: 'commercial', expires_at: '2099-01-01T00:00:00Z', status: 'pending' };
let server, origin;

test.beforeAll(async () => {
  // Render the actual component and React effects in Chromium. Only its API
  // dependency is replaced; no hook/ref state or recovery logic is copied.
  const bundle = await build({
    stdin: { contents: `import { StrictMode } from 'react'; import { createRoot } from 'react-dom/client'; import ConnectApproval from './components/ConnectApproval'; createRoot(document.getElementById('root')).render(<StrictMode><ConnectApproval email="fixture@example.invalid" /></StrictMode>);`, loader: 'tsx', resolveDir: resolve(import.meta.dirname, '../website') },
    bundle: true, write: false, platform: 'browser', format: 'iife', jsx: 'automatic', define: { 'process.env.NODE_ENV': '"development"' },
  });
  server = createServer((request, response) => {
    response.setHeader('Cache-Control', 'no-store');
    response.setHeader('Content-Type', request.url === '/fixture.js' ? 'text/javascript' : 'text/html');
    response.end(request.url === '/fixture.js' ? bundle.outputFiles[0].text : '<!doctype html><div id="root"></div><script src="/fixture.js"></script>');
  });
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  if (server) { server.closeAllConnections(); await new Promise((resolve, reject) => server.close(error => error ? reject(error) : resolve())); }
});

for (const [status, error] of [[400, 'invalid_request'], [404, 'link_not_found'], [410, 'link_expired']]) {
  test(`terminal ${error} enables a new manually entered approval code`, async ({ page }) => {
    const calls = [];
    await page.route('**/api/connect', async route => {
      calls.push({ method: route.request().method(), body: route.request().postDataJSON() });
      await route.fulfill({ status: calls.length === 1 ? status : 200, json: calls.length === 1 ? { error, message: 'This connection code is invalid or expired.' } : preview });
    });
    await page.goto(`${origin}/connect?code=${code}`);
    await expect(page.getByRole('alert')).toContainText('invalid or expired');
    await page.getByLabel('Connection code', { exact: true }).fill(replacement);
    await page.getByRole('button', { name: 'Load connection', exact: true }).click();
    await expect(page.getByRole('heading', { name: preview.label })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Approve connection', exact: true })).toBeEnabled();
    await expect(page).toHaveURL(`${origin}/connect`);
    expect(calls).toEqual([{ method: 'POST', body: { code } }, { method: 'POST', body: { code: replacement } }]);
  });
}
for (const transient of ['network', 'service503', 'unreadable200', 'incomplete200']) {
  test(`transient ${transient} retries the original URL code without manual entry`, async ({ page }) => {
    const calls = [];
    await page.route('**/api/connect', async route => {
      calls.push({ method: route.request().method(), body: route.request().postDataJSON() });
      if (calls.length !== 1) return route.fulfill({ status: 200, json: preview });
      if (transient === 'network') return route.abort('failed');
      if (transient === 'service503') return route.fulfill({ status: 503, json: { error: 'licensing_unavailable', message: 'Service temporarily unavailable. Refresh status.' } });
      if (transient === 'unreadable200') return route.fulfill({ status: 200, contentType: 'text/html', body: '<html>unreadable service response</html>' });
      return route.fulfill({ status: 200, json: { status: 'pending' } });
    });
    await page.goto(`${origin}/connect?code=${code}`);
    await expect(page.getByRole('alert')).toBeVisible();
    await expect(page.getByLabel('Connection code', { exact: true })).toHaveCount(0);
    await expect(page).toHaveURL(`${origin}/connect?code=${code}`);
    await page.getByRole('button', { name: 'Refresh status', exact: true }).click();
    await expect(page.getByRole('heading', { name: preview.label })).toBeVisible();
    await expect(page).toHaveURL(`${origin}/connect`);
    expect(calls).toEqual([{ method: 'POST', body: { code } }, { method: 'POST', body: { code } }]);
  });
}
