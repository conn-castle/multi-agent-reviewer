import { spawn } from 'node:child_process';
import { cp, mkdir, readFile, readdir, symlink, writeFile } from 'node:fs/promises';
import { createWriteStream } from 'node:fs';
import { createServer } from 'node:http';
import { join, resolve } from 'node:path';
import { once } from 'node:events';

export const root = resolve(import.meta.dirname, '../..');
export const website = join(root, 'website');
export const fixtureId = 'c39b4041-1eb8-4811-9654-23ebd3e24a43';
export const fixtureName = 'Alex Morgan';
export const baseDate = '2026-11-21T12:00:00Z';

export const selection = {
  administrator: { id: 77, login: 'example-administrator' },
  awsAccountId: '123456789012',
  region: 'us-east-1',
};

export const installation = {
  id: fixtureId,
  label: 'Engineering AWS',
  status: 'connected',
  use: 'commercial',
  revision: 1,
  created_at: baseDate,
  aws_reported: true,
  aws_stage: 'aws_complete',
  selection,
  details: {
    github_account: { id: 42, login: 'example-organization', type: 'Organization' },
    dashboard_url: 'https://dashboard.lambda-url.us-east-1.on.aws/',
    lifecycle_url: 'https://update.lambda-url.us-east-1.on.aws/',
    installed_version: 'v1.0.0',
    available_version: 'v1.2.3',
  },
};

const account = {
  account: { id: 'visual-account', owner: 'visual-user', revision: 1, use: null, createdAt: baseDate },
  github: [],
};
const trial = { status: 'trial_not_started' };

const named = {
  ...account,
  github: [
    { id: 42, login: 'engineering-with-a-long-organization-name', type: 'Organization', enabled: true },
    { id: 77, login: selection.administrator.login, type: 'User', enabled: true },
  ],
};

export const accounts = {
  empty: { workspace: account, trial, installations: [] },
  personal: { workspace: account, trial, installations: [{ ...installation, use: 'noncommercial' }] },
  commercial: { workspace: named, trial, installations: [installation] },
  'commercial-empty-seats': { workspace: account, trial, installations: [installation] },
  'trial-active': {
    workspace: named,
    trial: { status: 'trial_active', trial_started_at: baseDate, trial_ends_at: '2026-12-05T12:00:00Z' },
    installations: [installation],
  },
  'trial-expired': {
    workspace: named,
    trial: { status: 'trial_expired', trial_started_at: '2026-10-01T12:00:00Z', trial_ends_at: '2026-10-15T12:00:00Z' },
    installations: [installation],
  },
};

for (const status of ['pending', 'unlinked', 'connection_incomplete', 'disconnected']) {
  accounts[status] = {
    workspace: account, trial,
    installations: [{ ...installation, status, use: 'noncommercial', aws_stage: null, aws_reported: false, details: null, cleanup_available: true }],
  };
}
accounts.multiple = {
  ...accounts.commercial,
  installations: [
    installation,
    ...['pending', 'unlinked', 'connection_incomplete', 'disconnected'].map((status, index) => ({
      ...accounts[status].installations[0], id: fixtureId.slice(0, -1) + (index + 4),
      label: `Another AWS installation with a long name · ${status}`,
      selection: { ...selection, awsAccountId: String(987654321010 + index) },
    })),
  ],
};

// Fixture processes own their process group so interrupted runs also reap Go's
// test binary and Next's workers.
export function processes(directory) {
  const cleanups = [];
  async function start(name, command, args, options = {}, ready) {
    const logfile = join(directory, name + '.log');
    const log = createWriteStream(logfile);
    const child = spawn(command, args, {
      cwd: root, detached: true, ...options,
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let stopRequested = false;
    const exited = new Promise((done) => {
      child.once('error', (error) => done({ error }));
      child.once('close', (code, signal) => done({ code, signal }));
    }).then(async (result) => {
      await new Promise((done) => log.end(done));
      return result;
    });
    const signal = (value) => {
      if (!child.pid) return;
      try { process.kill(-child.pid, value); }
      catch (error) { if (error.code !== 'ESRCH') throw error; }
    };
    const cleanup = async (grace) => {
      if (stopRequested) return;
      stopRequested = true;
      let term;
      if (grace) term = setTimeout(() => signal('SIGTERM'), grace);
      else signal('SIGTERM');
      const kill = setTimeout(() => signal('SIGKILL'), grace + 5000);
      try { return await exited; } finally { clearTimeout(term); clearTimeout(kill); }
    };
    cleanups.push(cleanup);
    const failure = (result) => new Error(`${name} failed (${result.error?.message ?? result.signal ?? result.code}). See ${logfile}`);
    let output = '';
    let announce;
    const started = new Promise((done) => { announce = done; });
    for (const stream of [child.stdout, child.stderr]) {
      stream.on('data', (chunk) => {
        log.write(chunk);
        if (ready) {
          output = (output + chunk).slice(-16000);
          const match = output.match(ready);
          if (match) announce(match[1]);
        }
      });
    }
    if (!ready) {
      const result = await exited;
      if (result.code !== 0) throw failure(result);
      return;
    }
    let timer;
    try {
      return await Promise.race([
        started,
        exited.then((result) => { throw failure(result); }),
        new Promise((_, reject) => {
          timer = setTimeout(() => reject(new Error(`${name} startup timed out. See ${logfile}`)), 90_000);
        }),
      ]);
    } finally {
      clearTimeout(timer);
    }
  }
  return {
    start,
    async close(grace = 0) {
      const results = await Promise.allSettled(cleanups.map((close) => close(grace)));
      const errors = results.filter((result) => result.status === 'rejected').map((result) => result.reason);
      if (errors.length) throw new AggregateError(errors, 'Fixture shutdown failed');
      return results.map((result) => result.value);
    },
  };
}

export async function websiteFixture(directory, start, env = {}) {
  const project = join(directory, 'site');
  await mkdir(project);
  // Copy only the code and assets, so local dotenv files can never be loaded.
  await Promise.all([
    ...['app', 'components', 'lib', 'public', 'proxy.ts', 'package.json', 'tsconfig.json', 'next.config.ts']
      .map((item) => cp(join(website, item), join(project, item), { recursive: true })),
    symlink(join(website, 'node_modules'), join(project, 'node_modules'), 'dir'),
    mkdir(join(directory, 'internal/branding'), { recursive: true })
      .then(() => symlink(join(root, 'internal/branding/assets'), join(directory, 'internal/branding/assets'), 'dir')),
  ]);
  await cp(join(import.meta.dirname, 'site'), join(project, 'visual-fixture'), { recursive: true });
  await writeFile(join(project, 'visual-fixture/accounts.json'), JSON.stringify(accounts));
  // Next's development overlay would otherwise cover the application's error UI.
  await mkdir(join(project, 'app/visual-coverage-error'));
  await cp(join(project, 'visual-fixture/error-page.tsx'), join(project, 'app/visual-coverage-error/page.tsx'));
  // Replace dependencies only inside the disposable copy. The route handlers,
  // layouts, components, and CSS remain the same as the checked-out website.
  const config = await readFile(join(project, 'next.config.ts'), 'utf8');
  const exported = 'export default config;';
  if (config.split(exported).length !== 2) {
    throw new Error(`website/next.config.ts must contain "${exported}" exactly once for the screenshot fixture to replace Clerk; update the patch in browser-tests/screenshots/fixtures.mjs`);
  }
  await writeFile(join(project, 'next.config.ts'), config.replace(exported, `
import { resolve } from 'node:path';
config.devIndicators = false;
config.webpack = (config) => {
  Object.assign(config.resolve.alias, {
    "@clerk/nextjs/server$": resolve("visual-fixture/clerk-server.ts"),
    "@clerk/nextjs$": resolve("visual-fixture/clerk-client.tsx"),
  });
  return config;
};
export default config;
`));
  await cp(join(project, 'visual-fixture/dependencies.ts'), join(project, 'lib/account-store.ts'));
  await cp(join(project, 'visual-fixture/dependencies.ts'), join(project, 'lib/licensing-aws.ts'));
  await cp(join(project, 'visual-fixture/authentication.ts'), join(project, 'lib/request-authentication.ts'));
  return start('website', process.execPath, [
    'node_modules/next/dist/bin/next', 'dev', '--webpack', '--hostname', '127.0.0.1', '--port', '0',
  ], {
    cwd: project,
    env: { PATH: process.env.PATH, NEXT_TELEMETRY_DISABLED: '1', MAR_WEBSITE_COMING_SOON: 'true', ...env },
  }, /Local:\s+(http:\/\/127\.0\.0\.1:\d+)/);
}

export function goFixture(start, name, pkg, test, env, ready, { timeout = '20m', bounded = false } = {}) {
  const args = [
    'test', '-tags=browserfixture', './internal/' + pkg, '-run', '^' + test + '$',
    '-count=1', '-timeout=' + timeout, '-v',
  ];
  const options = { env: { ...process.env, MAR_BROWSER_FIXTURE_IDENTITY: '', ...env } };
  if (bounded) return start(name, 'timeout', ['-k', '30s', '270s', 'go', ...args], options, ready);
  return start(name, 'go', args, options, ready);
}

export function workspaceFixture(start, name, fresh, options) {
  return goFixture(start, name, 'management', 'TestWorkspaceBrowserServer',
    { MAR_WORKSPACE_BROWSER_SERVER: '1', MAR_WORKSPACE_BROWSER_FRESH: fresh ? '1' : '0' },
    /WORKSPACE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/, options);
}

export function lifecycleFixture(start, name, options) {
  return goFixture(start, name, 'lifecycle', 'TestLifecycleBrowserServer',
    { MAR_LIFECYCLE_BROWSER_SERVER: '1' }, /LIFECYCLE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/, options);
}

export async function staticFixture(directory, kind, start) {
  const fixtureDir = join(directory, kind);
  const definitions = {
    onboarding: ['githubonboarding', 'TestWriteBrowserSetupFixture'],
    basic: ['management', 'TestWriteBrowserFixtures'],
    progress: ['browserinstall', null],
  };
  const [pkg, test] = definitions[kind];
  if (test) await goFixture(start, kind, pkg, test, { MAR_BROWSER_FIXTURE_DIR: fixtureDir });
  else {
    await mkdir(fixtureDir);
    await start(kind, 'python3', ['-B', join(import.meta.dirname, 'progress-fixtures.py'), fixtureDir]);
  }
  const files = await readdir(fixtureDir);
  const assets = {
    '/setup/status.js': [join(root, 'internal/githubonboarding/browser.js'), 'text/javascript'],
    '/github/setup.css': [join(root, 'internal/githubonboarding/setup.css'), 'text/css'],
  };
  const branding = join(root, 'internal/branding/assets');
  for (const file of await readdir(branding)) {
    const type = mime(file);
    if (!type) continue;
    const prefix = /\.(ttf|otf)$/.test(file) ? '/fonts/' : '/assets/';
    assets[prefix + file] = [join(branding, file), type];
  }
  assets['/favicon.svg'] = assets['/assets/logo.svg'];
  assets['/favicon.ico'] = assets['/assets/favicon.ico'];
  assets['/apple-touch-icon.png'] = assets['/assets/apple-touch-icon.png'];
  for (const file of ['dashboard.js', 'dashboard.css', 'sign-in.js', 'github.svg']) {
    assets['/assets/' + file] = [join(root, 'internal/management/assets', file), mime(file)];
  }
  for (const file of ['connection.js', 'settings.js']) {
    assets['/assets/' + file] = [join(root, 'internal/management', file), mime(file)];
  }
  for (const file of await readdir(join(root, 'internal/management/assets/providers'))) {
    assets['/assets/providers/' + file] = [join(root, 'internal/management/assets/providers', file), mime(file)];
  }
  const documents = await Promise.all(files.filter((file) => file.endsWith('.html')).map(async (file) => {
    const sidecar = file.replace(/\.html$/, '.headers.json');
    const headerFile = files.includes(sidecar) ? sidecar : kind === 'onboarding' ? 'browser-setup.headers.json' : null;
    const headers = headerFile ? JSON.parse(await readFile(join(fixtureDir, headerFile), 'utf8')) : {};
    if (headers.Location) return null; // The destination is its own view.
    delete headers['Set-Cookie'];
    const statusFile = file.replace(/\.html$/, '.status');
    const status = files.includes(statusFile) ? Number(await readFile(join(fixtureDir, statusFile), 'utf8')) : 200;
    return [file, { headers, status, body: await readFile(join(fixtureDir, file)) }];
  }));
  const pages = new Map(documents.filter(Boolean));
  // The pages poll their original routes. Keep each recorded view stable and
  // use its real assets, even when a page polls itself.
  const server = createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    const { pathname } = url;
    try {
      const asset = assets[pathname];
      if (asset) {
        const body = await readFile(asset[0]);
        res.writeHead(200, { 'content-type': asset[1] });
        res.end(body);
        return;
      }
      const file = url.searchParams.get('visual')
        ?? new URL(req.headers.referer ?? 'http://127.0.0.1').searchParams.get('visual');
      const document = pages.get(file);
      if (!document || !['document', 'empty'].includes(req.headers['sec-fetch-dest'])) {
        res.writeHead(404).end();
        return;
      }
      res.writeHead(document.status, { ...document.headers, 'Content-Type': 'text/html; charset=utf-8' });
      res.end(document.body);
    } catch (error) {
      res.writeHead(500).end(String(error));
    }
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  return {
    origin: `http://127.0.0.1:${server.address().port}`,
    pages: [...pages.entries()].map(([file, { status }]) => ({ file: file.slice(0, -5), status })).sort((a, b) => a.file.localeCompare(b.file)),
    async close() {
      server.closeAllConnections();
      await new Promise((done, reject) => server.close((error) => error ? reject(error) : done()));
    },
  };
}

function mime(file) {
  return ({
    css: 'text/css', js: 'text/javascript', svg: 'image/svg+xml', png: 'image/png',
    ico: 'image/x-icon', ttf: 'font/ttf', otf: 'font/otf', webp: 'image/webp',
  })[file.split('.').at(-1)];
}
