import { test } from '@playwright/test';
import { once } from 'node:events';
import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import { join } from 'node:path';

export const website = join(import.meta.dirname, '../website');
const { build } = createRequire(join(website, 'package.json'))('esbuild');
export const accountStyles = ['app/globals.css', 'app/account/account.css'];

export async function componentFixture({ source, jsx, styles = [], plugins, frame = false }) {
  const bundle = await build({
    stdin: {
      contents: `import React from 'react'; import { createRoot } from 'react-dom/client';
        ${styles.map(file => `import './${file}';`).join('\n')}
        ${source}
        createRoot(document.getElementById('app')).render(${jsx});`,
      resolveDir: website, loader: 'tsx',
    },
    outfile: 'app.js', external: ['*.woff2', '*.webp'],
    bundle: true, write: false, platform: 'browser', jsx: 'automatic', plugins,
    define: { 'process.env.NODE_ENV': '"development"' },
  });
  const css = bundle.outputFiles.find(file => file.path.endsWith('.css'))?.text;
  const app = '<div id="app"></div>';
  const html = '<!doctype html><html lang="en">' +
    (css ? '<meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/styles.css">' : '') +
    (frame ? `<div class="shell"><main id="main">${app}</main></div>` : app) +
    '<script src="/app.js"></script></html>';
  return {
    html: { contentType: 'text/html', body: html },
    asset(path) {
      if (path === '/app.js') return { contentType: 'text/javascript', body: bundle.outputFiles[0].text };
      if (path === '/styles.css' && css) return { contentType: 'text/css', body: css };
      if (path === '/logo.svg' || /^\/fonts\/[\w.-]+\.woff2$/.test(path)) {
        return { contentType: path === '/logo.svg' ? 'image/svg+xml' : 'font/woff2',
          body: readFileSync(join(website, 'public', path)) };
      }
    },
  };
}

export function serveComponent(options, ready) {
  let server;
  test.beforeAll(async () => {
    const { asset, html } = await componentFixture(options);
    server = createServer((request, response) => {
      const path = new URL(request.url, 'http://localhost').pathname;
      const resource = asset(path) ?? (options.page ? options.page(path, html) : html);
      if (!resource) return response.writeHead(404).end();
      response.writeHead(200, { 'Content-Type': resource.contentType, 'Cache-Control': 'no-store' });
      response.end(resource.body);
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    ready('http://127.0.0.1:' + server.address().port);
  });
  test.afterAll(async () => {
    if (server) {
      server.closeAllConnections();
      await new Promise((resolve, reject) => server.close(error => error ? reject(error) : resolve()));
    }
  });
}
