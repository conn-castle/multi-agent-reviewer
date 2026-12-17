import { expect } from '@playwright/test';

const heading = (page, name) => page.getByRole('heading', { name, exact: typeof name === 'string' });
const button = (page, name) => page.getByRole('button', { name, exact: typeof name === 'string' });

function scenario(surface, name, path, run, options = {}) {
  return { id: surface + '/' + name, surface, path, run, options };
}

async function fixture(page, name) {
  const response = await page.request.get('/__fixture__/' + name);
  expect(response.ok(), 'fixture action ' + name + ' returned ' + response.status()).toBe(true);
}

function workspace(name, hash, run) {
  return scenario('dashboard', name, '/' + (hash ? '#' + hash : ''), async (context) => {
    const session = await context.page.request.get('/__fixture__/session', { maxRedirects: 0 });
    expect(session.status()).toBe(303);
    await run(context);
  }, { manualVisit: true });
}

const rows = [
  ['0000000000000011', 'Preserve independent review findings in the combined result', 'complete', 3],
  ['0000000000000012', 'Handle long pull request titles and user names in the review table', 'running', null],
  ['0000000000000013', 'Protect the installation from a partially applied update', 'interrupted', null],
].map(([id, title, state, findings], index) => ({
  id, title, state, findings, number: index + 7,
  repo: 'acme/widget', branch: 'feature/a-long-branch-name-for-the-layout-fixture', author: 'long-example-contributor',
  startedAt: new Date(Date.now() - (index + 1) * 3600_000).toISOString(),
  duration: '1m', agents: ['Codex', 'Claude', 'Antigravity', 'Grok', 'Muse'],
  commit: '91ac6bd995e98dfb1653', progress: 'Review workflow running',
  githubURL: 'https://github.com/acme/widget/pull/7/checks', configuration: 'Saved review configuration',
}));

export const awsCases = [
  scenario('dashboard', 'sign-in', '/', async ({ page, capture, mock }) => {
    await capture('default', button(page, 'Sign in with GitHub'));
    await mock('/auth/login', async (route) => {
      await route.fulfill({ status: 204 });
    });
    await button(page, 'Sign in with GitHub').click({ noWaitAfter: true });
    await capture('connecting-to-github', page.getByText('Connecting to GitHub…', { exact: true }).first(), { viewportOnly: true });
  }),
  workspace('workspace-startup', '', async ({ page, capture, visit, mock }) => {
    await mock('/', async (route) => {
      const response = await route.fetch({ maxRedirects: 0 });
      const body = (await response.text()).replace(
        /<script\b(?=[^>]*id="workspace-bootstrap")[^>]*>[\s\S]*?<\/script>/,
        '',
      );
      await route.fulfill({ response, body });
    });
    let finish;
    const outcome = new Promise((done) => { finish = done; });
    await mock('/api/workspace', async (route) => {
      await outcome;
      await route.fulfill({ status: 503, json: { message: 'Saved workspace storage is unavailable.' } });
    });
    try {
      await visit();
      await capture('loading', heading(page, 'Loading your workspace…'));
    } finally {
      finish();
    }
    await capture('unavailable', heading(page, 'Your workspace could not be loaded'));
  }),
  workspace('reviews-empty', 'reviews', async ({ page, capture, visit }) => {
    await visit();
    await capture('default', heading(page, /^(?:No matching reviews|No reviews yet|No reviews in the last 7 days)$/));
    const toggle = button(page, 'Toggle navigation');
    if (await toggle.isVisible()) await toggle.click();
    await capture(await toggle.isVisible() ? 'navigation-open' : 'inline-navigation',
      page.getByRole('navigation', { name: 'Main navigation' }), { viewportOnly: true });
  }),
  workspace('reviews-populated', 'reviews', async ({ page, mock, capture, visit }) => {
    await mock('/api/workspace/reviews', (route) => {
      const query = new URL(route.request().url()).searchParams;
      const status = query.get('tab');
      const search = query.get('q') ?? query.get('search');
      const visible = search ? [] : status === 'running' ? rows.filter((row) => row.state === 'running')
        : status === 'attention' ? rows.filter((row) => row.state === 'interrupted') : rows;
      return route.fulfill({ json: { reviews: visible, nextCursor: '', message: '' } });
    });
    await visit();
    for (const [label, state, shown] of [
      ['All reviews', 'all', rows],
      ['In progress', 'running', rows.filter((row) => row.state === 'running')],
      ['Needs attention', 'needs-attention', rows.filter((row) => row.state === 'interrupted')],
    ]) {
      const tab = page.getByRole('tab', { name: label, exact: true });
      if (state !== 'all') await tab.click();
      await expect(tab).toHaveAttribute('aria-selected', 'true');
      // The tab is selected before its request replaces the rows.
      const table = page.getByRole('table');
      await expect(table.locator('tbody tr')).toHaveCount(shown.length);
      for (const row of shown) await expect(table.getByRole('button', { name: row.title, exact: true })).toBeVisible();
      await capture(state, table.getByRole('button', { name: shown[0].title, exact: true }));
    }
    await page.getByLabel('Search reviews').fill('no matching pull request');
    await capture('no-matching-filter', heading(page, 'No matching reviews'));
  }),
  ...['startup', 'unavailable'].map((state) =>
    workspace('history-' + state, 'reviews', async ({ page, mock, capture, visit }) => {
      await mock('/api/workspace/reviews', { status: 503, json: state === 'startup'
        ? { error: 'review_history_loading', message: 'Loading your reviews…' }
        : { error: 'review_history_unavailable', message: 'Review history could not be read. Retry shortly.' } });
      await visit();
      if (state === 'unavailable') await expect(page.getByText('Review count unavailable', { exact: true })).toBeVisible();
      await capture('default', state === 'startup'
        ? page.getByRole('progressbar', { name: 'Estimated infrastructure startup progress' })
        : heading(page, 'Review results unavailable'));
    })),
  ...rows.map((row) =>
    workspace('review-detail-' + row.state, 'reviews', async ({ page, mock, capture, visit }) => {
      await mock('/api/workspace/reviews', { json: { reviews: [row], nextCursor: '', message: '' } });
      await mock('/api/workspace/reviews/' + row.id, {
        json: {
          review: row,
          agents: [{ id: 'codex', provider: 'Codex', label: 'Codex · correctness and reliability', model: 'example-model', reasoning: 'high', state: row.state, message: 'Analyzed the changed files.', duration: '45s' }],
          findings: row.state === 'complete' ? [{
            id: 'finding-one', title: 'Retry sends a duplicate request', priority: 'high',
            file: 'internal/example/install.go', line: 127,
            body: 'An uncertain transport response may leave the first request active. Reconcile the saved state before sending another request.',
            sources: [{ label: 'Codex', provider: 'Codex', body: 'Retry can duplicate a request after a transport error.' }],
          }] : [],
          message: row.state === 'interrupted' ? 'The review could not finish. See GitHub for workflow status.' : '',
        },
      });
      await visit();
      await page.getByRole('table').getByRole('button', { name: row.title, exact: true }).click();
      const dialog = page.getByRole('dialog');
      await capture('overview', dialog.getByRole('heading', { name: 'Independent reviewers' }));
      await dialog.getByRole('button', { name: 'Findings', exact: true }).click();
      await capture('findings', dialog.getByRole('button', { name: 'Findings', pressed: true }));
    })),
  workspace('pull-request-picker', 'reviews', async ({ page, capture, mock, visit }) => {
    await visit();
    await button(page, 'Review a pull request').click();
    const radio = page.getByRole('radio', { name: /Fix session expiry/ });
    await capture('unselected', radio);
    await radio.check();
    await capture('selected', radio);
    await button(page, 'Start review').click();
    await capture('start-failed', page.getByRole('dialog').getByRole('alert'));
    await mock('/api/workspace/reviews/start', {
      status: 202, json: { queued: true, message: 'Your review request is saved.' },
    });
    await button(page, 'Start review').click();
    await capture('queued', page.getByText('Your review request is saved.', { exact: true }));
  }),
  ...[
    ['connections', 'Connections'],
    ['review-settings', 'Review settings'],
    ['repositories', 'Repositories'],
    ['installation', 'Installation'],
  ].map(([hash, title]) => workspace(hash, hash, async ({ page, visit, capture }) => {
    await visit();
    await capture('default', heading(page, title));
  })),
  workspace('repository-settings', 'repositories/acme/widget', async ({ page, visit, capture, mock, wants }) => {
    await visit();
    const dialog = page.getByRole('dialog');
    await capture('inherited', dialog);
    const blocks = [
      ['reviewers', 'reviewers'],
      ['normalization', 'Normalize'],
      ['combination', 'Consolidate'],
      ['follow-ups', 'follow-ups'],
    ];
    for (let mask = 1; mask < 2 ** blocks.length; mask++) {
      const customized = blocks.filter((_, index) => mask & (1 << index));
      const state = 'override-' + customized.map(([id]) => id).join('-and-');
      if (!wants(state) && !wants('save-conflict')) continue;
      for (const [id, label] of blocks) {
        await dialog.getByRole('checkbox', { name: 'Use installation defaults for ' + label, exact: true })
          .setChecked(!customized.some(([selected]) => selected === id));
      }
      // The dialog scrolls internally, so each image shows the first custom
      // section and its shared header and save controls.
      const first = dialog.getByRole('checkbox', { name: 'Use installation defaults for ' + customized[0][1], exact: true });
      await first.scrollIntoViewIfNeeded();
      await capture(state, first);
    }
    if (!wants('save-conflict')) return;
    await mock('/api/workspace/settings', {
      status: 409, json: { error: 'settings_conflict', message: 'Another administrator saved these settings. Reload to use the latest revision.' },
    });
    await button(page, 'Save repository settings').click();
    await capture('save-conflict', dialog.getByRole('alert'));
  }),
  workspace('model-catalog', 'review-settings', async ({ page, visit, capture }) => {
    await visit();
    await button(page, /Model status/).click();
    await capture('default', page.getByRole('dialog'));
  }),
  ...[
    ['disconnecting', 'Disconnecting', true],
    ['disconnected', 'Disconnected', false],
  ].map(([state, title, refresh]) =>
    workspace('connection-' + state, 'connections', async ({ page, visit, capture, mock }) => {
      await mock('/api/workspace/connections/codex', {
        json: { Provider: 'codex', Name: 'Codex', Attempt: 'synthetic-disconnect',
          State: title, Message: 'Disconnection status for the saved Codex account.', Refresh: refresh },
      });
      await visit();
      page.once('dialog', async (dialog) => {
        await dialog.accept();
      });
      await button(page, 'Disconnect Codex').click();
      await capture('default', heading(page, title));
    })),
  ...[
    ['starting', 'Starting Codex', { Refresh: true, ElapsedSeconds: 20 }],
    ['device-code', 'Approve in your browser', { Refresh: true, Code: 'TEST-CODE', URL: 'https://example.invalid/approve' }],
    ['response-code', 'Authorization code needed', { Response: true }],
    ['completing', 'Completing sign-in', { Refresh: true, ElapsedSeconds: 10 }],
    ['complete', 'Connected', { Connected: true }],
  ].map(([state, title, fields]) =>
    workspace('connection-' + state, 'connections', async ({ page, mock, visit, capture }) => {
      await mock('/api/workspace/connections/codex', {
        json: {
          Provider: 'codex', Name: 'Codex', Attempt: 'synthetic-sign-in',
          State: title, Message: 'Sign-in status for the private login task in your AWS account.', ...fields,
        },
      });
      await visit();
      await button(page, 'Reconnect Codex').click();
      await capture('default', heading(page, title));
    })),
  // The fixture's sign-in task fails without saving a connection receipt, so
  // the page shows the product's own failure state and its retry.
  workspace('connection-failed', 'connections', async ({ page, visit, capture }) => {
    await visit();
    await button(page, 'Reconnect Codex').click();
    await expect(heading(page, 'Starting Codex')).toBeVisible();
    await fixture(page, 'fail/codex');
    // Later scenarios and sizes share this fixture; reconnect Codex even when
    // the capture fails, and report the capture failure first.
    const reconnect = async () => {
      await button(page, 'Connect Codex').click();
      await expect(heading(page, 'Starting Codex')).toBeVisible();
      await fixture(page, 'complete/codex');
      await expect(button(page, 'Reconnect Codex')).toBeVisible({ timeout: 15_000 });
    };
    try {
      const codex = page.getByRole('row').filter({ has: page.getByText('Codex', { exact: true }) });
      await expect(codex.getByRole('button', { name: 'Connect Codex', exact: true })).toBeVisible({ timeout: 15_000 });
      await expect(codex).toContainText('Connection task failed');
      await expect(page.getByText('4 connected', { exact: false })).toBeVisible();
      await capture('default', heading(page, 'Connection task failed'));
    } catch (error) {
      await reconnect().catch((cleanup) => {
        error.message += '\nReconnecting Codex afterward also failed: ' + cleanup.message;
      });
      throw error;
    }
    await reconnect();
  }),
  scenario('walkthrough', 'first-run', '/', async ({ page, visit, capture }) => {
    const session = await page.request.get('/__fixture__/session', { maxRedirects: 0 });
    expect(session.status()).toBe(303);
    await visit();
    await capture('arrival', heading(page, 'Your MAR. Running in your AWS account.'));
    await button(page, 'Set up reviews').click();
    const configure = button(page, 'Configure reviewers');
    await capture('providers-unconnected', configure);
    const muse = page.locator('.provider-row').filter({ has: page.getByText('Muse', { exact: true }) });
    await muse.getByRole('button', { name: 'Connect', exact: true }).click();
    await capture('provider-sign-in', page.getByRole('dialog'));
    await fixture(page, 'complete/muse');
    await button(page, 'Done').click({ timeout: 15_000 });
    await capture('provider-connected', configure);
    await configure.click();
    const repositories = button(page, 'Confirm repositories');
    await capture('review-settings', repositories);
    await repositories.click();
    await capture('repositories', heading(page, 'Confirm your repositories'));
    await button(page, 'Customize').first().click();
    await capture('repository-customization', page.getByRole('dialog'));
    await button(page, 'Close dialog').click();
    await button(page, 'Finish setup').click();
    await capture('ready', heading(page, "You're ready for reviews"));
  }, { manualVisit: true }),
  ...[
    ['sign-in', 'Sign in to view your update.'],
    ['administrator', 'Review your update.'],
    ['up-to-date', 'MAR is up to date.'],
    ['unavailable', 'Review your update.'],
    ['resume', 'Resume.'],
    ['failed', 'Review your update.'],
  ].map(([name, title]) => scenario('updates', name, '/?visual=' + name, async ({ page, capture }) => {
    await capture('default', heading(page, title));
  })),
  scenario('updates', 'lifecycle', '/', async ({ page, visit, capture }) => {
    await fixture(page, 'reset');
    await visit();
    await capture('available', button(page, 'Start update'));
    await page.getByText('What the update does', { exact: true }).click();
    await capture('what-the-update-does', page.getByText(/AWS Backup deletes the pre-update backups/));
    await button(page, 'Start update').click();
    await capture('prepare', heading(page, 'Prepare.'));
    await fixture(page, 'next');
    await visit();
    await capture('pause-reviews', heading(page, 'Pause reviews.'));
    await fixture(page, 'start-backup');
    await visit();
    await capture('back-up-in-progress', page.getByText("Backups finished: 0 of 2. Preparing the new version's images.", { exact: true }));
    for (const [state, title] of [['back-up', 'Back up.'], ['apply', 'Update.'], ['check', 'Check.']]) {
      await fixture(page, 'next');
      await visit();
      await capture(state, heading(page, title));
    }
    await page.getByText('Update details', { exact: true }).click();
    await capture('update-details', page.getByRole('link', { name: 'View the update in Step Functions' }));
    await fixture(page, 'next');
    await visit();
    await expect(heading(page, 'MAR is up to date.')).toBeVisible();
    await expect(page.locator('.milestones li').filter({ hasText: 'Complete' })).toHaveCount(6);
    await capture('complete', page.getByText('MAR v1.2.3 is installed.', { exact: true }));
  }, { manualVisit: true }),
  scenario('updates', 'recovery', '/', async ({ page, visit, capture }) => {
    await fixture(page, 'reset');
    await visit();
    await button(page, 'Start update').click();
    await capture('prepare', heading(page, 'Prepare.'));
    await fixture(page, 'next');
    await fixture(page, 'unreadable');
    await visit();
    await capture('status-unreadable', page.getByText(/status could not be read from AWS Step Functions/));
    await fixture(page, 'readable');
    await fixture(page, 'next');
    await fixture(page, 'next');
    await fixture(page, 'unhealthy');
    await fixture(page, 'next');
    await visit();
    await capture('checks-failed', heading(page, 'Checks need attention.'));
    await fixture(page, 'healthy');
    await button(page, 'Run checks again').click();
    await capture('retrying-checks', heading(page, 'Check.'));
    await fixture(page, 'next');
    await fixture(page, 'next');
    await visit();
    await expect(page.locator('.milestones li').filter({ hasText: 'Complete' })).toHaveCount(6);
    await capture('complete-after-retry', page.getByText('MAR v1.2.3 is installed.', { exact: true }));
  }, { manualVisit: true }),
];

export function staticCases(kind, pages) {
  if (!pages.length) throw new Error(`The ${kind} fixture produced no HTML views`);
  return pages.map(({ file, status }) => {
    const name = file.replace(/^browser-setup-?/, '') || 'initial';
    const path = kind === 'onboarding' && file.includes('-welcome') ? '/setup/welcome'
      : kind === 'onboarding' && file.includes('-github-') ? '/github/setup'
      : kind === 'onboarding' ? '/setup'
      : kind === 'basic' && file.startsWith('settings-') ? '/settings'
      : kind === 'basic' && file.startsWith('license-') ? '/license'
      : kind === 'basic' && file.startsWith('connection-') ? '/connections/' + (file === 'connection-response' ? 'claude' : 'codex')
      : '/';
    return scenario(kind, name, path + '?visual=' + file + '.html', async ({ page, capture }) => {
      await capture('default', page.getByRole('heading', { level: 1 }).first());
      if (kind === 'progress' && file === 'paused') {
        await page.getByText('Download access expired?', { exact: true }).click();
        await capture('renewal-disclosure', button(page, 'Renew download access'));
      }
      if (kind === 'onboarding' && file === 'browser-setup') {
        await page.getByLabel('Create the GitHub App for').selectOption('Organization');
        await capture('organization', page.getByLabel('Organization name', { exact: true }));
      }
    }, {
      status,
      javaScript: kind !== 'basic' || !file.startsWith('workspace'),
    });
  });
}
