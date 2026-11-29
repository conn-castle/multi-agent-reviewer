import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { main as lookupQualification } from './find-release-qualification.mjs';

const plannerPath = fileURLToPath(new URL('./qualify.mjs', import.meta.url));
const { parts: plannedParts } = JSON.parse(execFileSync(process.execPath, [plannerPath, 'plan'], { encoding: 'utf8' }));
const qualificationJobs = ['changes', ...plannedParts, 'local-integration'];

function qualificationLookupFixture(t, { fixedNow = Date.parse('2026-11-29T00:00:00Z') } = {}) {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'release-qualification-test-'));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const env = {
    GH_TOKEN: 'test-token',
    GITHUB_REPOSITORY: 'owner/repo',
    GITHUB_API_URL: 'https://api.github.com',
    GITHUB_SERVER_URL: 'https://github.com',
    GITHUB_OUTPUT: path.join(directory, 'output'),
    RUNNER_TEMP: directory,
  };
  const receipt = path.join(directory, 'qualification-reuse.json');
  const lines = [];
  const tree = execFileSync('git', ['rev-parse', 'HEAD^{tree}'], { encoding: 'utf8' }).trim();
  const head = 'b'.repeat(40);
  const releaseSha = execFileSync('git', ['rev-parse', 'HEAD'], { encoding: 'utf8' }).trim();
  assert.notEqual(head, releaseSha);
  const run = {
    id: 401,
    run_attempt: 2,
    head_branch: 'feature/nested',
    event: 'push',
    status: 'completed',
    conclusion: 'success',
    created_at: new Date(fixedNow - 60 * 60 * 1000).toISOString(),
    head_sha: head,
    head_commit: { id: head, tree_id: tree },
  };
  const jobs = (source = run) => qualificationJobs.map((name, i) => ({
    id: 501 + i,
    run_id: source.id,
    run_attempt: source.run_attempt,
    head_sha: source.head_sha,
    name,
    status: 'completed',
    conclusion: 'success',
  }));
  return {
    directory,
    env,
    fixedNow,
    lines,
    run,
    receipt,
    jobs,
    releaseSha,
    tree,
    lookup: (fetchImpl, options = {}) => lookupQualification({
      env,
      fetchImpl,
      log: line => lines.push(line),
      now: () => fixedNow,
      ...options,
    }),
  };
}

test('release lookup skips a matching scoped push and reuses a later full attempt with attempt-specific URL', async t => {
  const f = qualificationLookupFixture(t);
  const scoped = { ...f.run, id: 406, run_attempt: 1 };
  const pages = [];
  const checkedAttempts = [];
  const expectedCreatedSince = new Date(f.fixedNow - 7 * 24 * 60 * 60 * 1000).toISOString().slice(0, 10);
  await f.lookup(async (url, request) => {
    assert.equal(url.origin, 'https://api.github.com');
    assert.equal(request.headers.Authorization, 'Bearer test-token');
    if (url.pathname.endsWith('/jobs')) {
      assert.equal(url.search, '?per_page=100');
      checkedAttempts.push(url.pathname);
      const jobs = url.pathname.includes('/406/') ? f.jobs(scoped).map(job =>
        job.name === 'browser' ? { ...job, conclusion: 'skipped' } : job) : f.jobs();
      return Response.json({ total_count: jobs.length, jobs });
    }
    assert.equal(url.pathname, '/repos/owner/repo/actions/workflows/test.yml/runs');
    const page = Number(url.searchParams.get('page'));
    assert.deepEqual(Object.fromEntries(url.searchParams), {
      event: 'push',
      status: 'success',
      per_page: '100',
      created: `>=${expectedCreatedSince}`,
      page: String(page),
    });
    pages.push(page);
    if (page === 1) {
      return Response.json({ workflow_runs: [
        { ...f.run, id: 402, head_commit: { ...f.run.head_commit, tree_id: 'd'.repeat(40) } },
        { ...f.run, id: 403, event: 'pull_request' },
        { ...f.run, id: 404, conclusion: 'failure' },
        { ...f.run, id: 405, status: 'in_progress' },
        scoped,
      ] }, { headers: { Link: '<https://api.github.com/runs?page=2>; rel="next"' } });
    }
    assert.equal(page, 2);
    return Response.json({ workflow_runs: [f.run] });
  });
  assert.deepEqual(pages, [1, 2]);
  assert.deepEqual(checkedAttempts, [
    '/repos/owner/repo/actions/runs/406/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/401/attempts/2/jobs',
  ]);
  const url = 'https://github.com/owner/repo/actions/runs/401/attempts/2';
  assert.equal(fs.readFileSync(f.env.GITHUB_OUTPUT, 'utf8'), `run-id=401\nrun-url=${url}\n`);
  const receipt = JSON.parse(fs.readFileSync(f.receipt, 'utf8'));
  assert.deepEqual(receipt.source, { run_id: 401, run_attempt: 2, run_url: url, head_sha: f.run.head_sha });
  assert.equal(receipt.release_sha, f.releaseSha);
  assert.equal(receipt.tree_sha, f.tree);
  assert.deepEqual(receipt.jobs, f.jobs().map(({ id, name, conclusion }) => ({ id, name, conclusion })));
});

test('release lookup accepts carried-over passing jobs from earlier attempts and rejects invalid attempts or incomplete plans', async t => {
  const f = qualificationLookupFixture(t);
  const jobs = f.jobs();
  // Attempt 2 reusing passing job from attempt 1 must succeed.
  const carriedOver = jobs.map(job => job.name === 'go' ? { ...job, run_attempt: 1 } : job);
  await f.lookup(url => url.pathname.endsWith('/jobs')
    ? Response.json({ total_count: carriedOver.length, jobs: carriedOver })
    : Response.json({ workflow_runs: [f.run] }));
  const expectedUrl = 'https://github.com/owner/repo/actions/runs/401/attempts/2';
  assert.equal(fs.readFileSync(f.env.GITHUB_OUTPUT, 'utf8'), `run-id=401\nrun-url=${expectedUrl}\n`);
  assert.equal(JSON.parse(fs.readFileSync(f.receipt, 'utf8')).source.run_url, expectedUrl);

  // Clean outputs before verifying negative cases.
  fs.rmSync(f.env.GITHUB_OUTPUT);
  fs.rmSync(f.receipt);

  for (const evidence of [
    jobs.map(job => ['changes', 'local-integration'].includes(job.name) ? job : { ...job, conclusion: 'skipped' }),
    jobs.filter(job => job.name !== 'local-integration'),
    jobs.map(job => job.name === 'go' ? { ...job, run_attempt: 3 } : job),
    jobs.map(job => job.name === 'go' ? { ...job, run_attempt: 0 } : job),
    jobs.map(job => job.name === 'go' ? { ...job, run_attempt: -1 } : job),
    jobs.map(job => job.name === 'go' ? { ...job, head_sha: f.releaseSha } : job),
    jobs.map(job => job.name === 'go' ? { ...job, status: 'in_progress' } : job),
    [...jobs, jobs[0]],
  ]) {
    await f.lookup(url => url.pathname.endsWith('/jobs')
      ? Response.json({ total_count: evidence.length, jobs: evidence })
      : Response.json({ workflow_runs: [f.run] }));
    assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
    assert.equal(fs.existsSync(f.receipt), false);
  }
  assert.match(f.lines.join('\n'), /No fully qualified Tests push run matched tree .* Running full qualification/);
});

test('release lookup supports bounded multi-page job listings and skips candidates with mismatched counts or page-cap overflow', async t => {
  const f = qualificationLookupFixture(t);
  const allJobs = f.jobs();
  const split = Math.ceil(allJobs.length / 2);
  const page1 = allJobs.slice(0, split);
  const page2 = allJobs.slice(split);

  const jobPagesRequested = [];
  await f.lookup(url => {
    if (!url.pathname.endsWith('/jobs')) return Response.json({ workflow_runs: [f.run] });
    const page = Number(url.searchParams.get('page') ?? '1');
    jobPagesRequested.push(page);
    if (page === 1) {
      return Response.json(
        { total_count: allJobs.length, jobs: page1 },
        { headers: { Link: '<https://api.github.com/jobs?page=2>; rel="next"' } },
      );
    }
    return Response.json({ total_count: allJobs.length, jobs: page2 });
  });
  assert.deepEqual(jobPagesRequested, [1, 2]);
  assert.equal(fs.existsSync(f.receipt), true);
  fs.rmSync(f.env.GITHUB_OUTPUT);
  fs.rmSync(f.receipt);

  // Exceeding maxJobPages skips the candidate cleanly instead of failing.
  await f.lookup(url => {
    if (!url.pathname.endsWith('/jobs')) return Response.json({ workflow_runs: [f.run] });
    return Response.json(
      { total_count: allJobs.length, jobs: page1 },
      { headers: { Link: '<https://api.github.com/jobs?page=2>; rel="next"' } },
    );
  }, { maxJobPages: 1 });
  assert.equal(fs.existsSync(f.receipt), false);
  assert.match(f.lines.join('\n'), /Skipping Tests run 401 attempt 2: Incomplete Tests job list/);

  // Changing total_count between pages skips the candidate cleanly.
  await f.lookup(url => {
    if (!url.pathname.endsWith('/jobs')) return Response.json({ workflow_runs: [f.run] });
    const page = Number(url.searchParams.get('page') ?? '1');
    if (page === 1) {
      return Response.json(
        { total_count: allJobs.length, jobs: page1 },
        { headers: { Link: '<https://api.github.com/jobs?page=2>; rel="next"' } },
      );
    }
    return Response.json({ total_count: allJobs.length + 1, jobs: page2 });
  });
  assert.equal(fs.existsSync(f.receipt), false);
  assert.match(f.lines.join('\n'), /Skipping Tests run 401 attempt 2: Inconsistent Tests job count/);
});

test('release lookup skips single failing candidate job lookups and continues to the next candidate, while failing on outer runs errors', async t => {
  const f = qualificationLookupFixture(t);
  const badCandidate1 = { ...f.run, id: 410, run_attempt: 1 };
  const badCandidate2 = { ...f.run, id: 411, run_attempt: 1 };
  const badCandidate3 = { ...f.run, id: 412, run_attempt: 1 };
  const badCandidate4 = { ...f.run, id: 413, run_attempt: 1 };
  const goodCandidate = { ...f.run, id: 414, run_attempt: 3 };

  const checked = [];
  await f.lookup(async url => {
    if (!url.pathname.endsWith('/jobs')) {
      return Response.json({ workflow_runs: [badCandidate1, badCandidate2, badCandidate3, badCandidate4, goodCandidate] });
    }
    checked.push(url.pathname);
    if (url.pathname.includes('/410/')) return new Response(null, { status: 503 });
    if (url.pathname.includes('/411/')) return new Response('{invalid-json', { status: 200 });
    if (url.pathname.includes('/412/')) return Response.json({ total_count: f.jobs().length + 1, jobs: f.jobs(badCandidate3) });
    if (url.pathname.includes('/413/')) throw new TypeError('socket hang up');
    return Response.json({ total_count: f.jobs().length, jobs: f.jobs(goodCandidate) });
  });

  assert.deepEqual(checked, [
    '/repos/owner/repo/actions/runs/410/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/411/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/412/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/413/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/414/attempts/3/jobs',
  ]);
  const outputUrl = 'https://github.com/owner/repo/actions/runs/414/attempts/3';
  assert.equal(fs.readFileSync(f.env.GITHUB_OUTPUT, 'utf8'), `run-id=414\nrun-url=${outputUrl}\n`);
  const logs = f.lines.join('\n');
  assert.match(logs, /Skipping Tests run 410 attempt 1: .*HTTP 503/);
  assert.match(logs, /Skipping Tests run 411 attempt 1: Invalid JSON/);
  assert.match(logs, /Skipping Tests run 412 attempt 1: Incomplete Tests job list/);
  assert.match(logs, /Skipping Tests run 413 attempt 1: .*socket hang up/);

  // Outer /runs failures or malformed responses still reject.
  await assert.rejects(f.lookup(() => new Response(null, { status: 403 })), /HTTP 403/);
  await assert.rejects(f.lookup(() => Response.json({ message: 'unexpected structure' })), /Missing Tests runs/);
});

test('release lookup enforces search freshness window and maxPages cap', async t => {
  const f = qualificationLookupFixture(t);
  const maxAgeMs = 7 * 24 * 60 * 60 * 1000;
  const staleRun = { ...f.run, id: 420, created_at: new Date(f.fixedNow - maxAgeMs - 1000).toISOString() };
  const missingDateRun = { ...f.run, id: 421, created_at: undefined };
  const invalidDateRun = { ...f.run, id: 422, created_at: 'not-a-date' };

  // Non-matching runs + stale/invalid runs stop early when all runs on a page are older than cutoff.
  const stalePages = [];
  await f.lookup(url => {
    assert.equal(url.pathname, '/repos/owner/repo/actions/workflows/test.yml/runs');
    stalePages.push(Number(url.searchParams.get('page')));
    return Response.json(
      { workflow_runs: [staleRun] },
      { headers: { Link: '<https://api.github.com/runs?page=2>; rel="next"' } },
    );
  }, { maxAgeMs, maxPages: 5 });
  assert.deepEqual(stalePages, [1]);
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);

  // Missing/invalid created_at runs are never matched.
  await f.lookup(url => {
    assert.equal(url.pathname, '/repos/owner/repo/actions/workflows/test.yml/runs');
    return Response.json({ workflow_runs: [missingDateRun, invalidDateRun] });
  }, { maxAgeMs, maxPages: 5 });
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);

  // maxPages bounds pagination even when rel="next" continues with recent unrelated runs.
  const cappedPages = [];
  const unrelatedRecent = { ...f.run, id: 423, head_commit: { id: f.run.head_sha, tree_id: 'e'.repeat(40) } };
  await f.lookup(url => {
    cappedPages.push(Number(url.searchParams.get('page')));
    return Response.json(
      { workflow_runs: [unrelatedRecent] },
      { headers: { Link: '<https://api.github.com/runs?page=99>; rel="next"' } },
    );
  }, { maxAgeMs, maxPages: 3 });
  assert.deepEqual(cappedPages, [1, 2, 3]);
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);
  assert.match(f.lines.join('\n'), /Reached Tests run page limit \(3\)/);
});

test('release lookup uses fresh per-request timeout signals and exits cleanly when total budget is exceeded', async t => {
  const f = qualificationLookupFixture(t);
  let currentNow = f.fixedNow;
  const timeoutDurations = [];
  const seenSignals = [];
  t.mock.method(AbortSignal, 'timeout', ms => {
    timeoutDurations.push(ms);
    const controller = new AbortController();
    return controller.signal;
  });

  const timedOutCandidate = { ...f.run, id: 430, run_attempt: 1 };
  const survivingCandidate = { ...f.run, id: 431, run_attempt: 1 };

  // Candidate 1 experiences a per-request TimeoutError; Candidate 2 gets a fresh signal and succeeds.
  await f.lookup(async (url, request) => {
    seenSignals.push(request.signal);
    if (!url.pathname.endsWith('/jobs')) {
      currentNow += 1_000;
      return Response.json({ workflow_runs: [timedOutCandidate, survivingCandidate] });
    }
    if (url.pathname.includes('/430/')) {
      currentNow += 10_000;
      const err = new DOMException('The operation timed out.', 'TimeoutError');
      throw err;
    }
    currentNow += 500;
    return Response.json({ total_count: f.jobs().length, jobs: f.jobs(survivingCandidate) });
  }, { now: () => currentNow, requestTimeoutMs: 10_000, totalBudgetMs: 45_000 });

  assert.equal(seenSignals.length, 3);
  assert.notEqual(seenSignals[0], seenSignals[1]);
  assert.notEqual(seenSignals[1], seenSignals[2]);
  assert.deepEqual(timeoutDurations, [10_000, 10_000, 10_000]);
  assert.equal(fs.existsSync(f.receipt), true);
  fs.rmSync(f.env.GITHUB_OUTPUT);
  fs.rmSync(f.receipt);

  // Remaining budget shrinks request timeout, and exhausting totalBudgetMs exits cleanly (no throw, no outputs).
  let budgetNow = f.fixedNow;
  timeoutDurations.length = 0;
  f.lines.length = 0;
  await f.lookup(async (url) => {
    if (!url.pathname.endsWith('/jobs')) {
      budgetNow += 40_000;
      return Response.json({ workflow_runs: [timedOutCandidate, survivingCandidate] });
    }
    budgetNow += 5_000;
    throw new DOMException('The operation timed out.', 'TimeoutError');
  }, { now: () => budgetNow, requestTimeoutMs: 10_000, totalBudgetMs: 45_000 });

  assert.deepEqual(timeoutDurations, [10_000, 5_000]);
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);
  assert.match(f.lines.join('\n'), /Qualification lookup time budget exceeded\. Running full qualification\./);
});

test('release lookup validates required GitHub Actions configuration', async t => {
  const f = qualificationLookupFixture(t);
  await assert.rejects(
    lookupQualification({ env: { ...f.env, RUNNER_TEMP: '' }, fetchImpl: async () => new Response(null, { status: 500 }) }),
    /Missing GitHub Actions lookup configuration/,
  );
});

test('release lookup ignores runs with missing head_commit, missing tree_id, or mismatched head_commit.id', async t => {
  const f = qualificationLookupFixture(t);
  const checked = [];
  await f.lookup(url => {
    if (url.pathname.endsWith('/jobs')) {
      checked.push(url.pathname);
      return Response.json({ total_count: 0, jobs: [] });
    }
    return Response.json({
      workflow_runs: [
        { ...f.run, id: 440, head_commit: undefined },
        { ...f.run, id: 441, head_commit: { id: f.run.head_sha } },
        { ...f.run, id: 442, head_commit: { id: f.releaseSha, tree_id: f.tree } },
      ],
    });
  });
  assert.deepEqual(checked, []);
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);
});

test('release lookup fails loudly on receipt or GITHUB_OUTPUT write errors instead of skipping to the next candidate', async t => {
  const f = qualificationLookupFixture(t);
  const candidate1 = { ...f.run, id: 450, run_attempt: 1 };
  const candidate2 = { ...f.run, id: 451, run_attempt: 1 };

  // Failure writing GITHUB_OUTPUT (e.g., directory path) must reject immediately without checking candidate2.
  fs.mkdirSync(f.env.GITHUB_OUTPUT);
  const checkedOnOutputErr = [];
  await assert.rejects(
    f.lookup(async url => {
      if (!url.pathname.endsWith('/jobs')) {
        return Response.json({ workflow_runs: [candidate1, candidate2] });
      }
      checkedOnOutputErr.push(url.pathname);
      const source = url.pathname.includes('/450/') ? candidate1 : candidate2;
      return Response.json({ total_count: qualificationJobs.length, jobs: f.jobs(source) });
    }),
    /EISDIR/,
  );
  assert.deepEqual(checkedOnOutputErr, ['/repos/owner/repo/actions/runs/450/attempts/1/jobs']);
  assert.doesNotMatch(f.lines.join('\n'), /Skipping Tests run/);

  // Failure writing qualification-reuse.json (RUNNER_TEMP is a regular file) must also reject immediately.
  const f2 = qualificationLookupFixture(t);
  const fileTemp = path.join(f2.directory, 'not-a-dir');
  fs.writeFileSync(fileTemp, 'file');
  const checkedOnReceiptErr = [];
  await assert.rejects(
    lookupQualification({
      env: { ...f2.env, RUNNER_TEMP: fileTemp },
      fetchImpl: async url => {
        if (!url.pathname.endsWith('/jobs')) {
          return Response.json({ workflow_runs: [candidate1, candidate2] });
        }
        checkedOnReceiptErr.push(url.pathname);
        const source = url.pathname.includes('/450/') ? candidate1 : candidate2;
        return Response.json({ total_count: qualificationJobs.length, jobs: f2.jobs(source) });
      },
      log: line => f2.lines.push(line),
      now: () => f2.fixedNow,
    }),
    /ENOTDIR|EEXIST/,
  );
  assert.deepEqual(checkedOnReceiptErr, ['/repos/owner/repo/actions/runs/450/attempts/1/jobs']);
  assert.doesNotMatch(f2.lines.join('\n'), /Skipping Tests run/);
});
