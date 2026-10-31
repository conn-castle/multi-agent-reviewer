// Read-only freshness gate. Native inventory and Dockerfile al/gh pins are canonical.
// Every result is one JSON line on stderr. msg is a stable event name, reason
// separates current, stale, lookup and metadata problems, and GitHub Actions
// identifiers correlate each line with its run, commit and PR.
import {readFileSync} from 'node:fs';
import {pathToFileURL} from 'node:url';

export const bypassLabel = 'bypass-cli-upgrade';
export const sources = {
  codex: 'https://registry.npmjs.org/@openai/codex/latest',
  claude: 'https://downloads.claude.ai/claude-code-releases/latest',
  antigravity: 'https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json',
  grok: 'https://x.ai/cli/stable',
  muse: 'https://api.meta.ai/muse-code/channels/muse-stable',
  al: 'https://api.github.com/repos/conn-castle/agent-layer/releases/latest',
  gh: 'https://api.github.com/repos/cli/cli/releases/latest',
};

// Gate errors carry MAR-authored text and allowlisted metadata only; upstream
// bodies and Node network messages never reach the log.
function gateError(message, fields) {
  return Object.assign(Error(message), fields);
}

function failureFields(error) {
  if (!error?.reason) {
    return {
      reason: 'unexpected_error', detail: 'Unexpected freshness-gate failure',
      error_type: error instanceof TypeError ? 'TypeError' : error instanceof SyntaxError ? 'SyntaxError' : error instanceof Error ? 'Error' : 'non_error',
    };
  }
  return {
    reason: error.reason, detail: error.message,
    http_status: error.http_status, host: error.host, code: error.code,
  };
}

function isVersion(value) {
  return typeof value === 'string' && /^\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?$/.test(value);
}

export function pinnedVersions(dockerfile, inventory=JSON.parse(readFileSync(new URL("../internal/install/native-tools.json",import.meta.url),"utf8"))) {
  const pins = {};
  const pin = (name, matches) => {
    if (matches.length !== 1) throw gateError(`Expected one ${name} pin in Dockerfile`, {reason:'invalid_pin'});
    if (!isVersion(matches[0][1])) throw gateError(`Invalid pinned ${name} version`, {reason:'invalid_pin'});
    pins[name] = matches[0][1];
  };
  for (const name of ['codex','claude','antigravity','grok','muse']) {
    const tool=inventory?.providers?.[name];
    if(!tool || !isVersion(tool.version) || !/^[a-f0-9]{64}$/.test(tool.sha256)) throw gateError(`Invalid pinned ${name} native inventory`,{reason:'invalid_pin'});
    pins[name]=tool.version;
  }
  for (const [name, repo] of [['al','conn-castle/agent-layer'],['gh','cli/cli']]) {
    pin(name, [...dockerfile.matchAll(new RegExp(`https://github.com/${repo}/releases/download/v([^/]+)/`, 'g'))]);
  }
  // Check the installed artifact matches the reported native version, too.
  const artifacts = {
    codex: `https://registry.npmjs.org/@openai/codex/-/codex-${pins.codex}-linux-x64.tgz`,
    claude: `https://downloads.claude.ai/claude-code-releases/${pins.claude}/linux-x64/claude`,
    antigravity: `https://storage.googleapis.com/antigravity-public/antigravity-cli/${pins.antigravity}/linux-x64/cli_linux_x64.tar.gz`,
    grok: `https://x.ai/cli/grok-${pins.grok}-linux-x86_64`,
    muse: `https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=${pins.muse}&file=muse-x86-linux`,
  };
  for (const [name,url] of Object.entries(artifacts)) {
    if (inventory.providers[name].url!==url) throw gateError(`${name} download does not match its reported version`, {reason:'pin_mismatch'});
  }
  return pins;
}

export function latestVersion(name, text) {
  const invalid = message => gateError(message ?? `Invalid ${name} release metadata`, {reason:'invalid_metadata'});
  let latest;
  if (name === 'claude' || name === 'grok') {
    latest = text.trim();
  } else {
    let data;
    try { data = JSON.parse(text); } catch { throw invalid(); }
    if (data === null || typeof data !== 'object') throw invalid();
    if (name === 'codex') latest = data.version;
    if (name === 'muse') {
      if (data.channel !== 'muse-stable' || data.state !== 'public') throw invalid('Expected a public stable Muse release');
      latest = data.version;
      if (data.manifest_url !== `https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=${latest}&file=manifest.json`) throw invalid('Invalid Muse release manifest');
    }
    if (name === 'al' || name === 'gh') {
      if (data.draft || data.prerelease) throw invalid(`Expected a published non-prerelease ${name} release`);
      latest = typeof data.tag_name === 'string' ? data.tag_name.replace(/^v/, '') : undefined;
    }
    if (name === 'antigravity') {
      const match = /^https:\/\/storage\.googleapis\.com\/antigravity-public\/antigravity-cli\/([^/]+)\/linux-x64\/cli_linux_x64\.tar\.gz$/.exec(typeof data.url === 'string' ? data.url : '');
      if (!match || !isVersion(data.version) || !match[1].startsWith(data.version + '-')) throw invalid('Invalid Antigravity release manifest');
      latest = match[1]; // Include build ID: same semantic version may be rebuilt.
    }
  }
  if (!isVersion(latest)) throw invalid();
  return latest;
}

export async function checkFreshness(dockerfile, read) {
  const pins = pinnedVersions(dockerfile);
  return Promise.all(Object.entries(sources).map(async ([cli,url]) => {
    try {
      const latest = latestVersion(cli, await read(url));
      return {cli, pinned:pins[cli], latest, reason:pins[cli] === latest ? 'current' : 'stale'};
    } catch (error) {
      return {cli, pinned:pins[cli], ...failureFields(error)};
    }
  }));
}

export function hasBypass(pr) {
  return Array.isArray(pr.labels) && pr.labels.some(label => label.name === bypassLabel);
}

// Returns the PR and commit that supply an applied human waiver, or null.
export async function approvedBypass(event, env, json) {
  const repo = env.GITHUB_REPOSITORY;
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo ?? '')) throw gateError('Missing repository identity', {reason:'invalid_event'});
  const api = `https://api.github.com/repos/${repo}`;
  if (env.GITHUB_EVENT_NAME === 'pull_request') {
    if (!Number.isSafeInteger(event.number)) throw gateError('Missing PR number', {reason:'invalid_event'});
    const pr = await json(`${api}/pulls/${event.number}`);
    if (typeof pr?.head?.sha !== 'string') throw gateError('Invalid PR response', {reason:'invalid_metadata', host:'api.github.com'});
    if (pr.head.sha !== event.pull_request?.head?.sha) throw gateError('PR changed during this check; rerun on the current head', {reason:'pr_head_changed'});
    return hasBypass(pr) ? {pr:event.number, sha:pr.head.sha} : null;
  }
  if (env.GITHUB_EVENT_NAME === 'push' && env.GITHUB_REF?.startsWith('refs/heads/')) return null;
  if (env.GITHUB_EVENT_NAME !== 'push' || !env.GITHUB_REF?.startsWith('refs/tags/v')) throw gateError('Unsupported gate event', {reason:'unsupported_event'});
  // A tag cannot inherit an exception from an unrelated or unmerged PR.
  for (let page=1; ; page++) {
    const pulls = await json(`${api}/commits/${env.GITHUB_SHA}/pulls?per_page=100&page=${page}`);
    if (!Array.isArray(pulls)) throw gateError('Invalid associated PR response', {reason:'invalid_metadata', host:'api.github.com'});
    for (const pr of pulls) {
      if (pr?.merged_at && pr.merge_commit_sha === env.GITHUB_SHA && pr.base?.repo?.full_name === repo && hasBypass(pr)) return {pr:pr.number, sha:env.GITHUB_SHA};
    }
    if (pulls.length < 100) return null;
  }
}

// GH_TOKEN is sent only to api.github.com; each request has a 30 s budget.
function makeRead(env, fetchImpl) {
  return async url => {
    const host = new URL(url).hostname;
    const headers = {'Accept':'application/json'};
    if (host === 'api.github.com' && env.GH_TOKEN) headers.Authorization = `Bearer ${env.GH_TOKEN}`;
    const lookupFailed = error => gateError(`Lookup failed for ${host}`, {
      reason: error?.name === 'TimeoutError' ? 'lookup_timeout' : 'lookup_network', host,
      code: typeof error?.cause?.code === 'string' && /^[A-Z0-9_]+$/.test(error.cause.code) ? error.cause.code : undefined,
    });
    let response;
    try { response = await fetchImpl(url, {headers, signal:AbortSignal.timeout(30_000)}); } catch (error) { throw lookupFailed(error); }
    if (!response.ok) throw gateError(`HTTP ${response.status} from ${host}`, {reason:'lookup_http', http_status:response.status, host});
    try { return await response.text(); } catch (error) { throw lookupFailed(error); }
  };
}

// Freshness always runs first so every result is logged, even when a waiver
// applies. A waiver covers stale and unverified CLIs, never Dockerfile pin errors.
export async function main({
  env = process.env, fetchImpl = globalThis.fetch,
  readFile = file => readFileSync(file, 'utf8'), write = line => process.stderr.write(line + '\n'),
} = {}) {
  let context = {run_id:env.GITHUB_RUN_ID, run_attempt:env.GITHUB_RUN_ATTEMPT, event:env.GITHUB_EVENT_NAME, ref:env.GITHUB_REF, sha:env.GITHUB_SHA};
  const log = (level, msg, fields) => write(JSON.stringify({level, msg, ...context, ...fields}));
  try {
    let event = {};
    if (env.GITHUB_EVENT_PATH) {
      try { event = JSON.parse(readFile(env.GITHUB_EVENT_PATH)); } catch { event = null; }
      if (event === null || typeof event !== 'object') throw gateError('Cannot read the GitHub event payload', {reason:'invalid_event'});
      context = {...context, pr:Number.isSafeInteger(event.number) ? event.number : undefined, head_sha:event.pull_request?.head?.sha};
    }
    const read = makeRead(env, fetchImpl);
    const results = await checkFreshness(readFile(new URL('../docker/Dockerfile', import.meta.url)), read);
    for (const result of results) log(result.reason === 'current' ? 'INFO' : 'WARN', 'cli_freshness', result);
    const failing = results.filter(result => result.reason !== 'current');
    if (failing.length === 0) {
      log('INFO', 'cli_freshness_passed', {checked:results.length});
      return 0;
    }
    const summary = {
      stale: failing.filter(result => result.reason === 'stale').map(result => result.cli),
      unverified: failing.filter(result => result.reason !== 'stale').map(result => result.cli),
    };
    let waiver = null;
    if (env.GITHUB_EVENT_PATH) {
      try {
        waiver = await approvedBypass(event, env, async url => {
          const text = await read(url);
          try { return JSON.parse(text); } catch { throw gateError('Invalid GitHub API response', {reason:'invalid_metadata', host:'api.github.com'}); }
        });
      } catch (error) {
        log('ERROR', 'cli_bypass_lookup_failed', {...failureFields(error), ...summary});
        return 1;
      }
    }
    if (waiver) {
      log('WARN', 'cli_freshness_waived', {label:bypassLabel, waiver_pr:waiver.pr, waiver_sha:waiver.sha, ...summary, detail:'Only CLI freshness is waived; other checks remain required.'});
      return 0;
    }
    log('ERROR', 'cli_freshness_failed', {reason:'not_current', ...summary, detail:`Update CLI pins and checksums, then qualify the new images. Only a human may apply ${bypassLabel} to waive freshness.`});
    return 1;
  } catch (error) {
    log('ERROR', 'cli_freshness_failed', failureFields(error));
    return 1;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) process.exitCode = await main();
