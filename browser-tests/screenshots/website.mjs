import { readdir, readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { expect } from '@playwright/test';
import { accounts, baseDate, fixtureId, fixtureName, installation, selection, website } from './fixtures.mjs';

const heading = (page, name) => page.getByRole('heading', { name, exact: typeof name === 'string' });
const button = (page, name) => page.getByRole('button', { name, exact: typeof name === 'string' });
const setupPath = '/install?installation=' + fixtureId;
const approvalPath = '/connect?code=' + 'a'.repeat(32);
const renewalPath = '/account/download-renewal?id=' + fixtureId;
const statusError = { status: 503, json: { message: 'The service is temporarily unavailable. Retry shortly.' } };
const reported = {
  setup_started: 'Preparing your MAR dashboard.',
  installing: 'Preparing your MAR dashboard.',
  github_setup: 'Your MAR dashboard is ready.',
  github_connecting: 'GitHub setup.',
  confirm_installation: 'GitHub is connected.',
  completing: 'Finishing setup in AWS.',
  aws_complete: 'Your AWS resources are ready.',
};

async function publicRoutes(dir = join(website, 'app'), segments = []) {
  const routes = [];
  for (const entry of await readdir(dir, { withFileTypes: true })) {
    // Next route groups do not contribute URL segments. Parallel slots and
    // private folders are parts of another route.
    if (entry.isDirectory() && !/^[_@]/.test(entry.name)) {
      const children = entry.name.startsWith('(') ? segments : [...segments, entry.name];
      routes.push(...await publicRoutes(join(dir, entry.name), children));
    }
    if (entry.isFile() && /^page\.[jt]sx?$/.test(entry.name)) routes.push('/' + segments.join('/'));
  }
  return routes;
}

function scenario(id, path, run, options = {}) {
  return {
    id: 'website/' + id, surface: 'website', path, options,
    run: run ?? (async ({ page, capture }) => capture('default', page.getByRole('heading', { level: 1 }).first())),
  };
}

function accountCase(id, view, profile, ready, run) {
  return scenario('account/' + id, '/account#' + view, run ?? (async ({ page, capture }) => {
    await capture('default', ready(page));
  }), { profile });
}

export async function websiteCases() {
  const cases = [
    scenario('marketing/coming-soon', '/', async ({ page, capture }) => {
      await capture('default', heading(page, 'Coming soon.'));
    }, { preview: false }),
    scenario('marketing/signed-in', '/', async ({ page, capture }) => {
      // RootLayout is static so the marketing header always renders Sign in.
      await expect(page.locator('nav a[href="/sign-in"]')).toHaveCount(1);
      await expect(page.locator('nav a[href="/account"]')).toHaveCount(0);
      const menu = button(page, 'Open menu');
      if (await menu.isVisible()) await expect(menu).toHaveAttribute('aria-expanded', 'false');
      await capture('default', page.getByRole('heading', { level: 1 }));
    }, { profile: 'empty' }),
    scenario('marketing/navigation-open', '/', async ({ page, capture }) => {
      const menu = button(page, 'Open menu');
      if (!await menu.isVisible()) {
        // At widths with inline navigation the menu state does not exist.
        await capture('inline-navigation', page.getByRole('navigation', { name: 'Main navigation' }));
        return;
      }
      await menu.click();
      await capture('menu-open', button(page, 'Close menu'), { viewportOnly: true });
    }),
    scenario('marketing/review-example', '/#review', async ({ page, capture }) => {
      const tabs = page.getByRole('group', { name: 'Inspect the example reviews' }).getByRole('button');
      const names = await tabs.allTextContents();
      expect(names.length).toBeGreaterThan(1);
      for (const name of names) {
        const tab = tabs.filter({ hasText: name });
        await tab.click();
        await expect(tab).toHaveAttribute('aria-pressed', 'true');
        await capture(name.toLowerCase(), page.locator('#example-findings article').first());
      }
    }),
    scenario('marketing/page-error', '/visual-coverage-error', async ({ page, capture }) => {
      await capture('default', heading(page, "We couldn't load this page."));
    }),
    scenario('marketing/not-found', '/visual-coverage-no-such-page', undefined, { status: 404 }),
    ...['sign-in', 'sign-up', 'account', 'connect', 'account/download-renewal'].map((path) =>
      scenario('auth-unavailable/' + path, '/' + path, async ({ page, capture }) => {
        await capture('default', page.getByText(/sign-in is currently unavailable/i));
      })),
    scenario('documentation/install-help', '/install/help'),
    ...['', 'commercial', 'noncommercial'].map((purpose) =>
      scenario('installation/signed-out-' + (purpose || 'no-purpose'), '/get-started' + (purpose ? '?purpose=' + purpose : ''),
        async ({ page, capture }) => {
          await expect(page).toHaveURL(/\/install(?:\?.*)?$/);
          await capture('default', heading(page, 'First, sign in to MAR.'));
        }, { signedOut: true })),
  ];

  const specialized = new Set([
    '/account', '/account/download-renewal', '/connect', '/get-started', '/install', '/install/help',
    '/sign-in/[[...sign-in]]', '/sign-up/[[...sign-up]]',
  ]);
  for (const path of (await publicRoutes()).sort()) {
    if (specialized.has(path)) continue;
    if (path.includes('[')) throw new Error(`Add screenshot inputs for dynamic website route ${path}`);
    cases.push(scenario('page' + (path === '/' ? '/home' : path), path));
  }

  for (const [outcome, response, ready] of [
    ['sent', { json: { ok: true } }, 'Your message has been sent.'],
    ['rejected', { status: 400, json: { message: 'Check your message and try again.', errorId: 'visual-reference' } }, /Check your message and try again/],
    ['unconfirmed', 'failed', /We could not confirm whether your message was sent/],
  ]) {
    cases.push(scenario('contact/' + outcome, '/contact', async ({ page, capture, mock }) => {
      await mock('/api/contact', response);
      await page.getByLabel('Name', { exact: true }).fill('Alexandra Morgan-Washington');
      await page.getByLabel('Email', { exact: true }).fill('alexandra.morgan-washington@example.invalid');
      await page.getByLabel('What can we help with?').selectOption('Report a problem');
      await page.getByLabel('Message').fill('The installation progress view wraps differently on a narrow screen.');
      await button(page, 'Send message').click();
      await capture('default', page.getByText(ready));
    }));
  }

  for (const profile of Object.keys(accounts)) {
    const label = profile.replaceAll('_', '-');
    cases.push(accountCase('home-' + label, 'home', profile, (page) => heading(page, 'Home')));
    cases.push(accountCase('installations-' + label, 'installations', profile, (page) => heading(page, 'Installations')));
  }
  for (const profile of ['commercial', 'commercial-empty-seats', 'trial-active', 'trial-expired']) {
    cases.push(accountCase('licensed-accounts-' + profile, 'accounts', profile, (page) => heading(page, 'Licensed accounts')));
    cases.push(accountCase('billing-' + profile, 'billing', profile, (page) => heading(page, 'Billing')));
  }
  for (const profile of ['empty', 'commercial']) {
    cases.push(accountCase('settings-' + profile, 'account', profile, (page) => heading(page, 'Account settings')));
    cases.push(accountCase('profile-menu-' + profile, 'home', profile, null, async ({ page, capture }) => {
      await button(page, fixtureName).click();
      await capture('default', button(page, 'Sign out'));
    }));
  }
  for (const view of ['home', 'installations', 'accounts', 'billing', 'account']) {
    cases.push(accountCase('load-failed-' + view, view, 'unavailable', (page) => page.getByText(/couldn't load your saved account/)));
  }
  cases.push(accountCase('account-dialogs', 'accounts', 'commercial', null, async ({ page, capture, mock }) => {
    await page.getByRole('searchbox', { name: 'Filter GitHub accounts' }).fill('no matching account');
    await capture('no-filter-matches', page.getByText('No accounts match this filter.'));
    await page.getByRole('searchbox', { name: 'Filter GitHub accounts' }).clear();
    await button(page, /Remove engineering-with/).click();
    await capture('remove-account', page.getByRole('dialog'));
    await button(page, 'Cancel').click();
    await button(page, /Add GitHub account/).click();
    await capture('add-account', page.getByRole('dialog'));
    await mock('/api/account/github/lookup', {
      json: { profile: { id: 99, login: 'synthetic-reviewer', name: 'Taylor Example', email: 'taylor@example.invalid', type: 'User' } },
    });
    await page.getByLabel('GitHub username').fill('synthetic-reviewer');
    await button(page, 'Look up account').click();
    await capture('account-found', page.getByText('@synthetic-reviewer', { exact: false }).first());
  }));

  for (const stage of Object.keys(reported).concat('needs_attention')) {
    cases.push(accountCase('installation-details-' + stage.replaceAll('_', '-'), 'installations', stage === 'aws_complete' ? 'commercial' : 'unlinked', null,
      async ({ page, capture, mock }) => {
        await mock(/\/api\/account\/installations\/.+\/progress$/, { json: progress(stage) });
        await button(page, /View details for/).click();
        await capture('default', page.getByRole('dialog').getByText(detailTitles[stage], { exact: true }).first());
      }));
  }

  for (const [profile, use] of [['commercial', 'noncommercial'], ['personal', 'commercial']]) {
    cases.push(accountCase('license-change-' + use, 'installations', profile, null, async ({ page, capture }) => {
      await button(page, /Change license type for/).click();
      await capture('current', page.getByRole('dialog'));
      await page.getByRole('dialog').getByRole('radio', { name: new RegExp(use === 'commercial' ? '^Commercial' : '^Non-commercial') }).check();
      const confirmation = page.getByRole('dialog').getByRole('checkbox');
      await capture('changed', page.getByRole('dialog'));
      if (use === 'noncommercial') {
        await confirmation.check();
        await capture('noncommercial-confirmed', confirmation);
      }
    }));
  }

  for (const purpose of ['', 'commercial', 'noncommercial']) {
    for (const method of ['console', 'sso']) {
      const options = { profile: 'empty' };
      const path = '/install' + (purpose ? '?purpose=' + purpose : '');
      cases.push(scenario('installation/create-' + (purpose || 'no-purpose') + '-' + method, path,
        async ({ page, capture, mock }) => {
          await expect(heading(page, 'Create an installation.')).toBeVisible();
          if (method === 'sso') await page.getByLabel('How do you sign in to AWS?').selectOption(method);
          await capture('form', page.getByLabel(method === 'sso' ? 'AWS access portal URL' : 'AWS account ID'));
          if (!purpose) return;
          if (purpose === 'noncommercial') await page.getByRole('checkbox', { name: /only be used for non-commercial/ }).check();
          await mock('/api/account/install/administrator', { json: selection.administrator });
          await page.getByLabel('GitHub username', { exact: true }).fill(selection.administrator.login);
          await button(page, 'Look up account').click();
          await page.getByRole('checkbox', { name: /This is the GitHub account/ }).check();
          await page.getByLabel('AWS account ID', { exact: true }).fill(selection.awsAccountId);
          if (method === 'sso') await page.getByLabel('AWS access portal URL').fill('https://example.awsapps.com/start');
          await capture('ready-to-continue', button(page, 'Continue'));
          await button(page, 'Continue').click();
          await capture('approval-instructions', heading(page, 'Approve MAR in your AWS account.'));

          await mock('/api/account/installations/' + fixtureId + '/progress', {
            json: { progress: null, server_time: new Date().toISOString() },
          });
          let release;
          const response = new Promise((done) => { release = done; });
          await mock('/api/account/install', async (route) => {
            await response;
            await route.fulfill({ json: {
              installation_id: fixtureId, installer_interface: 5, revision: 1,
              token: 'd'.repeat(43), release_id: 'a'.repeat(64),
              worker_sha256: 'b'.repeat(64), release_sha256: 'c'.repeat(64),
              template_url: 'https://example.invalid/starter.json', created_at: baseDate, selection,
            } });
          });
          const popup = page.waitForEvent('popup');
          try {
            await button(page, 'Open AWS ↗').click();
            const waiting = await popup;
            await capture('preparing-aws-tab', heading(waiting, 'Preparing your AWS setup…'), { target: waiting });
          } finally {
            release();
          }
          await capture('awaiting-aws-approval', heading(page, 'Approve setup in the AWS tab.'));
        }, options));
    }
  }

  cases.push(scenario('installation/invalid-inputs', '/install?purpose=commercial', async ({ page, capture, mock }) => {
    await mock('/api/account/install/administrator', { status: 404, json: { message: 'That GitHub account could not be found.' } });
    await page.getByLabel('GitHub username', { exact: true }).fill('missing-user');
    await button(page, 'Look up account').click();
    await page.getByLabel('AWS account ID', { exact: true }).fill('1234');
    await page.getByLabel('How do you sign in to AWS?').selectOption('sso');
    await capture('default', page.getByText('That GitHub account could not be found.'));
  }, { profile: 'empty' }));

  const failures = JSON.parse(await readFile(join(website, '../internal/branding/assets/installation-failures.json'), 'utf8'));
  for (const [stage, reason, label] of [
    ...Object.entries(reported).map(([stage, title]) => [stage, undefined, title]),
    ...Object.entries(failures).map(([reason, value]) => ['needs_attention', reason, value.title]),
  ]) {
    cases.push(scenario('installation/progress-' + (reason ?? stage).replaceAll('_', '-'), setupPath + '&step=continue',
      async ({ page, capture, mock, visit }) => {
        await mock('/api/account/installations', { json: { installations: [accounts.unlinked.installations[0]] } });
        await mock('/api/account/installations/' + fixtureId + '/progress', { json: progress(stage, reason) });
        await visit();
        await capture('default', heading(page, label));
      }, { profile: 'unlinked', manualVisit: true }));
  }
  for (const [name, response, title] of [
    ['no-report', { json: { progress: null, server_time: new Date().toISOString() } }, 'Continue your saved AWS setup.'],
    ['stale-report', { json: { ...progress('completing'), progress: {
      ...progress('completing').progress, received_at: new Date(Date.now() - 240_000).toISOString(),
    } } }, 'Waiting for a fresh AWS update'],
    ['unavailable', statusError, 'Automatic status is unavailable'],
  ]) {
    cases.push(scenario('installation/progress-' + name, setupPath + '&step=continue',
      async ({ page, capture, mock, visit }) => {
        await mock('/api/account/installations/' + fixtureId + '/progress', response);
        await visit();
        await capture('default', heading(page, title));
      }, { profile: 'unlinked', manualVisit: true }));
  }
  cases.push(scenario('installation/retry-saved-setup', setupPath, async ({ page, capture }) => {
    await capture('default', heading(page, 'Retry this saved setup'));
    const checked = page.getByRole('checkbox', { name: /I checked AWS/ });
    await checked.check();
    await capture('confirmed', checked);
  }, { profile: 'unlinked' }));
  cases.push(scenario('installation/missing-saved-setup', setupPath + '&step=continue', async ({ page, capture }) => {
    await capture('default', heading(page, 'We couldn’t open this setup'));
  }, { profile: 'empty' }));

  for (const [name, profile] of [['not-reported', 'unlinked'], ['aws-reported', 'pending']]) {
    cases.push(scenario('installation/cleanup-' + name, setupPath + '&step=cleanup', async ({ page, capture, mock, visit }) => {
      await mock('/api/account/installations/' + fixtureId + '/cleanup', {
        json: { ...accounts[profile].installations[0], aws_reported: name === 'aws-reported' },
      });
      await visit();
      await capture('default', page.getByRole('heading', { name: 'Remove the saved setup from MAR' }));
      if (name === 'not-reported') {
        const options = page.getByRole('group', { name: 'Did you choose Create stack in AWS?' });
        for (const [label, state] of [['No, I only opened AWS', 'no'], ['Yes', 'yes'], ['I’m not sure', 'unsure']]) {
          const radio = options.getByRole('radio', { name: label, exact: true });
          await radio.check();
          await capture('aws-stack-created-' + state, radio);
        }
      }
      await page.getByRole('checkbox', { name: /responsible for cleaning up/ }).check();
      await mock('/api/account/installations/remove', { status: 503, json: { message: 'Removal could not be confirmed. Your saved setup is retained.' } });
      await button(page, 'Remove setup from MAR').click();
      await capture('removal-failed', page.getByText('Removal could not be confirmed. Your saved setup is retained.', { exact: true }));
      await mock('/api/account/installations/remove', { json: { installations: [] } });
      await button(page, 'Remove setup from MAR').click();
      await capture('receipt', heading(page, 'Setup removed from MAR.'));
    }, { profile, manualVisit: true }));
  }

  cases.push(scenario('connection/manual-code', '/connect', async ({ page, capture, mock, visit }) => {
    const message = 'Open the approval link from your AWS dashboard while signed in to the associated MAR account.';
    await mock('/api/connect', { status: 403, json: { error: 'approval_required', message } });
    await visit();
    await expect(page.getByRole('alert').filter({ hasText: message })).toBeVisible();
    await capture('default', page.getByLabel('Connection code'));
  }, { profile: 'empty', manualVisit: true }));
  for (const [use, status] of [
    [null, 'pending'], ['commercial', 'pending'], ['noncommercial', 'pending'],
    ['commercial', 'approved'], ['commercial', 'expired'], ['commercial', 'denied'], ['commercial', 'failed'],
  ]) {
    cases.push(scenario('connection/' + (use ?? 'choose-use') + '-' + status, approvalPath,
      async ({ page, capture, mock, visit }) => {
        await mock('/api/connect', {
          json: { link_id: fixtureId, label: installation.label, use, status, expires_at: '2099-01-01T00:00:00Z' },
        });
        await visit();
        await capture('default', heading(page, installation.label));
        if (use !== null) return;
        await page.getByRole('radio', { name: /^Commercial/ }).check();
        await capture('commercial-selected', button(page, 'Approve connection'));
        await page.getByRole('radio', { name: /^Non-commercial/ }).check();
        const confirmation = page.getByRole('checkbox', { name: /I confirm/ });
        await capture('noncommercial-unconfirmed', confirmation);
        await confirmation.check();
        await capture('noncommercial-confirmed', confirmation);
      }, { profile: 'empty', manualVisit: true }));
  }
  for (const [action, title, outcome] of [
    ['approve', 'Approve connection', 'Connection approved'],
    ['deny', 'Decline', 'Connection declined'],
  ]) {
    cases.push(scenario('connection/' + action, approvalPath, async ({ page, capture, mock, visit }) => {
      await mock('/api/connect', {
        json: { link_id: fixtureId, label: installation.label, use: 'commercial', status: 'pending', expires_at: '2099-01-01T00:00:00Z' },
      });
      await mock('/api/connect/' + action, { json: { status: action === 'approve' ? 'approved' : 'denied' } });
      await visit();
      await button(page, title).click();
      await capture('result', heading(page, outcome));
    }, { profile: 'empty', manualVisit: true }));
  }
  for (const [name, response] of [
    ['invalid-code', { status: 404, json: { error: 'link_not_found', message: 'This connection code is invalid or expired.' } }],
    ['unavailable', statusError],
  ]) {
    cases.push(scenario('connection/' + name, approvalPath, async ({ page, capture, mock, visit }) => {
      await mock('/api/connect', response);
      await visit();
      await capture('default', page.getByRole('alert').filter({ hasText: response.json.message }));
    }, { profile: 'empty', manualVisit: true }));
  }

  for (const [name, status, ready] of [
    ['pending', 200, /Confirm fresh temporary download access/],
    ['ready', 200, /Download access renewed/],
    ['denied', 200, /This download request was declined/],
    ['signed-out', 401, /Sign in to your MAR account to continue/],
    ['unavailable', 503, /temporarily unavailable/],
  ]) {
    cases.push(scenario('download-renewal/' + name, renewalPath, async ({ page, capture, mock, visit }) => {
      await mock('/api/account/download-renewal', status === 200
        ? { json: { request_id: fixtureId, revision: 0, installation_revision: 1, installation_id: fixtureId, release_id: 'a'.repeat(64), version: 'v1.2.3', status: name } }
        : { ...statusError, status });
      await visit();
      await capture('default', page.getByText(ready));
    }, { profile: 'empty', manualVisit: true }));
  }
  cases.push(scenario('download-renewal/invalid-link', '/account/download-renewal', undefined, { profile: 'empty' }));
  return cases;
}

const detailTitles = {
  setup_started: 'AWS setup has started',
  installing: 'AWS setup is running',
  github_setup: 'Ready to connect GitHub',
  github_connecting: 'GitHub setup',
  confirm_installation: 'GitHub is connected',
  completing: 'Installing review infrastructure',
  aws_complete: 'AWS installation complete',
  needs_attention: 'Review resources need attention',
};

function progress(stage, reason = stage === 'needs_attention' ? 'review_infrastructure_failed' : undefined) {
  const now = new Date().toISOString();
  return {
    server_time: now,
    progress: {
      stage, reason, sequence: 1, observed_at: now, received_at: now,
      ...(reason === 'review_infrastructure_failed' ? { completed_steps: 2 } : {}),
    },
  };
}
