import { spawn } from 'node:child_process';
import { createWriteStream } from 'node:fs';
import { join, resolve } from 'node:path';

export const root = resolve(import.meta.dirname, '..');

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
      try { return await logged; } finally { clearTimeout(term); clearTimeout(kill); }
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
    const logged = exited.then(async result => {
      await new Promise(done => log.end(done));
      return result;
    });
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
      return results.map(result => result.value);
    },
  };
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
