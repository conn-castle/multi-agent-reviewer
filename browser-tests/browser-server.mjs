import { test, expect } from '@playwright/test';
import { mkdir, mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { workspaceFixture, lifecycleFixture, processes } from './screenshots/fixtures.mjs';

export function browserServer(name, ready) {
  const lifecycle = name === 'lifecycle';
  const artifacts = lifecycle && process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR;
  let directory, server, origin;
  test.beforeAll(async () => {
    if (artifacts) await mkdir(artifacts, { recursive: true });
    directory = await mkdtemp(join(artifacts || tmpdir(), name + '-browser-'));
    server = processes(directory);
    origin = lifecycle
      ? await lifecycleFixture(server.start, 'server', { timeout: '4m', bounded: true })
      : await workspaceFixture(server.start, 'server', name === 'setup', { timeout: '5m' });
    ready(origin);
  });
  test.afterAll(async () => {
    test.setTimeout(45000);
    try {
      if (origin) await fetch(origin + '/__fixture__/stop', { signal: AbortSignal.timeout(5000) });
    } finally {
      try {
        if (server) {
          const [result] = await server.close(origin ? 10000 : 0);
          if (lifecycle && origin) expect(result.code, 'fixture process must stop and join').toBe(0);
        }
      } finally {
        if (!artifacts && directory) await rm(directory, { recursive: true, force: true });
      }
    }
  });
}
