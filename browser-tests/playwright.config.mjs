import { defineConfig } from '@playwright/test';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

export default defineConfig({
  testDir: import.meta.dirname,
  testMatch: '*.spec.mjs',
  fullyParallel: false,
  workers: 1,
  reporter: 'list',
  outputDir: join(tmpdir(), 'mar-management-browser-results'),
  use: { browserName: 'chromium', headless: true, trace: 'retain-on-failure' },
});
