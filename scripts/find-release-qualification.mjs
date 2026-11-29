import { execFileSync } from 'node:child_process';
import { appendFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const gitSha = /^[a-f0-9]{40}$/;
const positiveId = value => Number.isSafeInteger(value) && value > 0;
class BudgetExceededError extends Error {}

export async function main({
  env = process.env,
  fetchImpl = fetch,
  log = console.log,
  now = Date.now,
  maxAgeMs = 7 * 24 * 60 * 60 * 1000,
  maxPages = 5,
  maxJobPages = 5,
  requestTimeoutMs = 10_000,
  totalBudgetMs = 45_000,
} = {}) {
  const { GH_TOKEN, GITHUB_REPOSITORY, GITHUB_API_URL, GITHUB_SERVER_URL,
    GITHUB_OUTPUT, RUNNER_TEMP } = env;
  if (!GH_TOKEN || !/^[\w.-]+\/[\w.-]+$/.test(GITHUB_REPOSITORY ?? '') ||
      !GITHUB_API_URL || !GITHUB_SERVER_URL || !GITHUB_OUTPUT || !RUNNER_TEMP) {
    throw new Error('Missing GitHub Actions lookup configuration');
  }
  const commandOptions = { encoding: 'utf8', timeout: 5000 };
  const [releaseSha, tree] = execFileSync('git', ['rev-parse', 'HEAD', 'HEAD^{tree}'], commandOptions).trim().split('\n');
  if (!gitSha.test(releaseSha) || !gitSha.test(tree)) throw new Error('Could not resolve the tagged commit and tree');

  const planner = fileURLToPath(new URL('./qualify.mjs', import.meta.url));
  const { parts } = JSON.parse(execFileSync(process.execPath, [planner, 'plan'], commandOptions));
  if (!Array.isArray(parts) || parts.length === 0) throw new Error('Could not resolve the full qualification plan');
  const requiredJobs = new Set(['changes', ...parts, 'local-integration']);
  const actionsAPI = `${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}/actions`;
  const startMs = now();
  const deadline = startMs + totalBudgetMs;
  const cutoffMs = startMs - maxAgeMs;
  const createdSince = new Date(cutoffMs).toISOString().slice(0, 10);
  const runsURL = new URL(`${actionsAPI}/workflows/test.yml/runs`);
  runsURL.search = 'event=push&status=success&per_page=100';
  runsURL.searchParams.set('created', `>=${createdSince}`);

  async function lookup(url, description) {
    const remaining = deadline - now();
    if (remaining <= 0) throw new BudgetExceededError('Qualification lookup time budget exceeded');
    const request = {
      headers: { Accept: 'application/vnd.github+json', Authorization: `Bearer ${GH_TOKEN}` },
      redirect: 'error',
      signal: AbortSignal.timeout(Math.min(requestTimeoutMs, remaining)),
    };
    let response;
    try {
      response = await fetchImpl(url, request);
    } catch (error) {
      if (now() >= deadline) throw new BudgetExceededError('Qualification lookup time budget exceeded');
      if (error?.name === 'TimeoutError' || error?.name === 'AbortError') {
        throw new Error(`${description} timed out`);
      }
      throw new Error(`${description} failed: ${error?.message ?? error?.name ?? 'request error'}`);
    }
    if (!response.ok) throw new Error(`${description} returned HTTP ${response.status}`);
    let data;
    try {
      data = await response.json();
    } catch (error) {
      if (now() >= deadline) throw new BudgetExceededError('Qualification lookup time budget exceeded');
      if (error?.name === 'TimeoutError' || error?.name === 'AbortError') {
        throw new Error(`${description} timed out`);
      }
      throw new Error(`Invalid JSON returned for ${description}`);
    }
    return { data, hasNext: Boolean(response.headers.get('link')?.includes('rel="next"')) };
  }

  let exhaustedPages = false;
  try {
    for (let page = 1; page <= maxPages; page++) {
      if (now() >= deadline) throw new BudgetExceededError('Qualification lookup time budget exceeded');
      runsURL.searchParams.set('page', page);
      const { data, hasNext } = await lookup(runsURL, `Tests run lookup (page ${page})`);
      if (!Array.isArray(data?.workflow_runs)) throw new Error(`Missing Tests runs (page ${page})`);
      if (data.workflow_runs.length === 0) break;
      const matches = data.workflow_runs.filter(run => {
        if (!(run?.event === 'push' && run.status === 'completed' && run.conclusion === 'success' &&
            positiveId(run.id) && positiveId(run.run_attempt) &&
            gitSha.test(run.head_sha) && run.head_commit?.id === run.head_sha && run.head_commit.tree_id === tree)) {
          return false;
        }
        if (typeof run.created_at !== 'string') return false;
        const createdAt = Date.parse(run.created_at);
        return Number.isFinite(createdAt) && createdAt >= cutoffMs;
      });
      for (const run of matches) {
        if (now() >= deadline) throw new BudgetExceededError('Qualification lookup time budget exceeded');
        // A matching tree can have a successful scoped run. Require the full
        // tag plan's jobs and its combined coverage proof in the same or earlier
        // attempt (GitHub carries forward passing jobs across run attempts).
        let matchedJobs;
        try {
          const allJobs = [];
          let expectedTotal;
          let moreJobs = false;
          for (let jobPage = 1; jobPage <= maxJobPages; jobPage++) {
            if (now() >= deadline) throw new BudgetExceededError('Qualification lookup time budget exceeded');
            const jobsURL = new URL(`${actionsAPI}/runs/${run.id}/attempts/${run.run_attempt}/jobs`);
            jobsURL.search = jobPage === 1 ? 'per_page=100' : `per_page=100&page=${jobPage}`;
            const { data: evidence, hasNext: hasNextJobs } = await lookup(
              jobsURL,
              `Tests jobs for run ${run.id} attempt ${run.run_attempt} (page ${jobPage})`,
            );
            if (!Array.isArray(evidence?.jobs) || !Number.isSafeInteger(evidence?.total_count) || evidence.total_count < 0) {
              throw new Error(`Incomplete Tests job list for run ${run.id} attempt ${run.run_attempt}`);
            }
            if (expectedTotal === undefined) expectedTotal = evidence.total_count;
            else if (evidence.total_count !== expectedTotal) {
              throw new Error(`Inconsistent Tests job count for run ${run.id} attempt ${run.run_attempt}`);
            }
            allJobs.push(...evidence.jobs);
            moreJobs = Boolean(hasNextJobs);
            if (!moreJobs) break;
          }
          if (moreJobs || allJobs.length !== expectedTotal) {
            throw new Error(`Incomplete Tests job list for run ${run.id} attempt ${run.run_attempt}`);
          }
          const jobs = allJobs.filter(job => requiredJobs.has(job?.name));
          if (jobs.length !== requiredJobs.size || new Set(jobs.map(job => job.name)).size !== requiredJobs.size ||
              !jobs.every(job => job.run_id === run.id &&
                positiveId(job.run_attempt) && job.run_attempt <= run.run_attempt &&
                job.head_sha === run.head_sha && positiveId(job.id) &&
                job.status === 'completed' && job.conclusion === 'success')) {
            log(`Tests run ${run.id} attempt ${run.run_attempt} lacks passing evidence for the full plan.`);
            continue;
          }
          matchedJobs = jobs;
        } catch (error) {
          if (error instanceof BudgetExceededError) throw error;
          log(`Skipping Tests run ${run.id} attempt ${run.run_attempt}: ${error.message}`);
          continue;
        }
        const url = `${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${run.id}/attempts/${run.run_attempt}`;
        const receipt = {
          version: 1, release_sha: releaseSha, tree_sha: tree,
          source: { run_id: run.id, run_attempt: run.run_attempt, run_url: url, head_sha: run.head_sha },
          jobs: matchedJobs.map(({ id, name, conclusion }) => ({ id, name, conclusion })),
        };
        writeFileSync(join(RUNNER_TEMP, 'qualification-reuse.json'), JSON.stringify(receipt, null, 2) + '\n');
        appendFileSync(GITHUB_OUTPUT, `run-id=${run.id}\nrun-url=${url}\n`);
        return;
      }
      const allTooOld = data.workflow_runs.every(run => {
        if (typeof run?.created_at !== 'string') return false;
        const createdAt = Date.parse(run.created_at);
        return Number.isFinite(createdAt) && createdAt < cutoffMs;
      });
      if (allTooOld) {
        log(`Reached Tests run freshness window (${createdSince}) on page ${page}. Stopping search.`);
        break;
      }
      if (!hasNext) break;
      if (page === maxPages) exhaustedPages = true;
    }
  } catch (error) {
    if (error instanceof BudgetExceededError) {
      log('Qualification lookup time budget exceeded. Running full qualification.');
      return;
    }
    throw error;
  }
  if (exhaustedPages) {
    log(`Reached Tests run page limit (${maxPages}) without a qualified match. Running full qualification.`);
    return;
  }
  log(`No fully qualified Tests push run matched tree ${tree}. Running full qualification.`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await main();
  } catch (error) {
    console.error(`Qualification lookup failed. Running full qualification. ${error.message}`);
    process.exitCode = 1;
  }
}
