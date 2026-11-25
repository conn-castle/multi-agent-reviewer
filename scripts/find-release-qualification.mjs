import { execFileSync } from 'node:child_process';
import { appendFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const gitSha = /^[a-f0-9]{40}$/;
const positiveId = value => Number.isSafeInteger(value) && value > 0;

export async function main({ env = process.env, fetchImpl = fetch, log = console.log } = {}) {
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
  const runsURL = new URL(`${actionsAPI}/workflows/test.yml/runs`);
  runsURL.search = 'event=push&status=success&per_page=100';
  const request = {
    headers: { Accept: 'application/vnd.github+json', Authorization: `Bearer ${GH_TOKEN}` },
    redirect: 'error',
    signal: AbortSignal.timeout(45_000),
  };
  async function lookup(url, description) {
    const response = await fetchImpl(url, request);
    if (!response.ok) throw new Error(`${description} returned HTTP ${response.status}`);
    let data;
    try {
      data = await response.json();
    } catch {
      throw new Error(`Invalid JSON returned for ${description}`);
    }
    return { data, hasNext: response.headers.get('link')?.includes('rel="next"') };
  }
  for (let page = 1; ; page++) {
    runsURL.searchParams.set('page', page);
    const { data, hasNext } = await lookup(runsURL, `Tests run lookup (page ${page})`);
    if (!Array.isArray(data?.workflow_runs)) throw new Error(`Missing Tests runs (page ${page})`);
    const matches = data.workflow_runs.filter(run =>
      run?.event === 'push' && run.status === 'completed' && run.conclusion === 'success' &&
      positiveId(run.id) && positiveId(run.run_attempt) &&
      gitSha.test(run.head_sha) && run.head_commit?.id === run.head_sha && run.head_commit.tree_id === tree);
    for (const run of matches) {
      // A matching tree can have a successful scoped run. Require the full
      // tag plan's jobs and its combined coverage proof in the same attempt.
      const jobsURL = new URL(`${actionsAPI}/runs/${run.id}/attempts/${run.run_attempt}/jobs?per_page=100`);
      const { data: evidence, hasNext: moreJobs } = await lookup(jobsURL, `Tests jobs for run ${run.id} attempt ${run.run_attempt}`);
      if (!Array.isArray(evidence?.jobs) || moreJobs || evidence.jobs.length !== evidence.total_count) {
        throw new Error(`Incomplete Tests job list for run ${run.id} attempt ${run.run_attempt}`);
      }
      const jobs = evidence.jobs.filter(job => requiredJobs.has(job?.name));
      if (jobs.length !== requiredJobs.size || new Set(jobs.map(job => job.name)).size !== requiredJobs.size ||
          !jobs.every(job => job.run_id === run.id && job.run_attempt === run.run_attempt &&
            job.head_sha === run.head_sha && positiveId(job.id) &&
            job.status === 'completed' && job.conclusion === 'success')) {
        log(`Tests run ${run.id} attempt ${run.run_attempt} lacks passing evidence for the full plan.`);
        continue;
      }
      const url = `${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${run.id}`;
      const receipt = {
        version: 1, release_sha: releaseSha, tree_sha: tree,
        source: { run_id: run.id, run_attempt: run.run_attempt, run_url: url, head_sha: run.head_sha },
        jobs: jobs.map(({ id, name, conclusion }) => ({ id, name, conclusion })),
      };
      writeFileSync(join(RUNNER_TEMP, 'qualification-reuse.json'), JSON.stringify(receipt, null, 2) + '\n');
      appendFileSync(GITHUB_OUTPUT, `run-id=${run.id}\nrun-url=${url}\n`);
      return;
    }
    if (!hasNext) break;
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
