import { defineConfig } from '@playwright/test';
import { join, resolve } from 'node:path';

const root = resolve(import.meta.dirname, '..');

export default defineConfig({
  testDir: import.meta.dirname,
  testMatch: '*.spec.mjs',
  fullyParallel: false,
  workers: 1,
  reporter: 'list',
  outputDir: join(root, '.agent-layer/tmp/management-browser-results'),
  use: { browserName: 'chromium', headless: true, trace: 'retain-on-failure' },
});
