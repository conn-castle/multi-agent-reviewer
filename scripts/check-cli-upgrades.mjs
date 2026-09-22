// Read-only freshness gate. Dockerfile remains the source of pinned versions.
import {readFileSync} from 'node:fs';
import {pathToFileURL} from 'node:url';

export const bypassLabel = 'bypass-cli-upgrade';
export const sources = {
  codex: 'https://registry.npmjs.org/@openai/codex/latest',
  claude: 'https://downloads.claude.ai/claude-code-releases/latest',
  antigravity: 'https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json',
  grok: 'https://x.ai/cli/stable',
  al: 'https://api.github.com/repos/conn-castle/agent-layer/releases/latest',
  gh: 'https://api.github.com/repos/cli/cli/releases/latest',
};

function version(value) {
  if (typeof value !== 'string' || !/^\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?$/.test(value)) throw Error('Invalid upstream or pinned version');
  return value;
}

export function pinnedVersions(dockerfile) {
  const pins = {};
  for (const name of ['codex','claude','antigravity','grok']) {
    const matches = [...dockerfile.matchAll(new RegExp(`^ENV MAR_NATIVE_VERSION=${name}-(\\S+)$`, 'gm'))];
    if (matches.length !== 1) throw Error(`Expected one ${name} pin in Dockerfile`);
    pins[name] = version(matches[0][1]);
  }
  for (const [name, repo] of [['al','conn-castle/agent-layer'],['gh','cli/cli']]) {
    const matches = [...dockerfile.matchAll(new RegExp(`https://github.com/${repo}/releases/download/v([^/]+)/`, 'g'))];
    if (matches.length !== 1) throw Error(`Expected one ${name} download pin in Dockerfile`);
    pins[name] = version(matches[0][1]);
  }
  // Check the installed artifact matches the reported native version, too.
  const artifacts = {
    codex: `https://registry.npmjs.org/@openai/codex/-/codex-${pins.codex}-linux-x64.tgz`,
    claude: `https://downloads.claude.ai/claude-code-releases/${pins.claude}/linux-x64/claude`,
    antigravity: `https://storage.googleapis.com/antigravity-public/antigravity-cli/${pins.antigravity}/linux-x64/cli_linux_x64.tar.gz`,
    grok: `https://x.ai/cli/grok-${pins.grok}-linux-x86_64`,
  };
  for (const [name,url] of Object.entries(artifacts)) {
    if (!dockerfile.split(/\s+/).includes(url)) throw Error(`${name} download does not match its reported version`);
  }
  return pins;
}

export function latestVersion(name, text) {
  if (name === 'codex') return version(JSON.parse(text).version);
  if (name === 'al' || name === 'gh') {
    const release = JSON.parse(text);
    if (release.draft || release.prerelease) throw Error('Expected a published non-prerelease');
    return version(release.tag_name?.replace(/^v/, ''));
  }
  if (name === 'antigravity') {
    const manifest = JSON.parse(text);
    const match = /^https:\/\/storage.googleapis.com\/antigravity-public\/antigravity-cli\/([^/]+)\/linux-x64\/cli_linux_x64.tar.gz$/.exec(manifest.url);
    if (!match || !match[1].startsWith(version(manifest.version) + '-')) throw Error('Invalid Antigravity release manifest');
    return version(match[1]); // Include build ID: same semantic version may be rebuilt.
  }
  return version(text.trim());
}

export async function checkFreshness(dockerfile, read) {
  const pins = pinnedVersions(dockerfile);
  return Promise.all(Object.entries(sources).map(async ([name,url]) => {
    try {
      const latest = latestVersion(name, await read(url));
      return {name, pinned:pins[name], latest, ok:pins[name] === latest};
    } catch (error) {
      return {name, pinned:pins[name], ok:false, error:error.message};
    }
  }));
}

export function hasBypass(pr) {
  return Array.isArray(pr.labels) && pr.labels.some(label => label.name === bypassLabel);
}

export async function approvedBypass(event, env, json) {
  const repo = env.GITHUB_REPOSITORY;
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo ?? '')) throw Error('Missing repository identity');
  const api = `https://api.github.com/repos/${repo}`;
  if (env.GITHUB_EVENT_NAME === 'pull_request') {
    if (!Number.isSafeInteger(event.number)) throw Error('Missing PR number');
    const pr = await json(`${api}/pulls/${event.number}`);
    if (pr.head.sha !== event.pull_request.head.sha) throw Error('PR changed during this check; rerun on the current head');
    return hasBypass(pr);
  }
  if (env.GITHUB_EVENT_NAME !== 'push' || !env.GITHUB_REF?.startsWith('refs/tags/v')) throw Error('Unsupported gate event');
  // A tag cannot inherit an exception from an unrelated or unmerged PR.
  for (let page=1; ; page++) {
    const pulls = await json(`${api}/commits/${env.GITHUB_SHA}/pulls?per_page=100&page=${page}`);
    if (!Array.isArray(pulls)) throw Error('Invalid associated PR response');
    for (const pr of pulls) {
      if (pr.merged_at && pr.merge_commit_sha === env.GITHUB_SHA && pr.base.repo.full_name === repo && hasBypass(pr)) return true;
    }
    if (pulls.length < 100) return false;
  }
}

async function main() {
  const read = async url => {
    const headers = {'Accept':'application/json'};
    if (new URL(url).hostname === 'api.github.com' && process.env.GH_TOKEN) headers.Authorization = `Bearer ${process.env.GH_TOKEN}`;
    const response = await fetch(url, {headers, signal:AbortSignal.timeout(30_000)});
    if (!response.ok) throw Error(`HTTP ${response.status} from ${new URL(url).hostname}`);
    return response.text();
  };
  if (process.env.GITHUB_EVENT_PATH) {
    const event = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH,'utf8'));
    if (await approvedBypass(event, process.env, async url => JSON.parse(await read(url)))) {
      console.log(`CLI freshness waived by ${bypassLabel}. Other checks remain required.`);
      return;
    }
  }
  const results = await checkFreshness(readFileSync(new URL('../docker/Dockerfile',import.meta.url),'utf8'), read);
  for (const r of results) console.log(`${r.ok ? 'PASS' : 'FAIL'} ${r.name}: pinned ${r.pinned}; upstream ${r.latest ?? r.error}`);
  if (results.some(r => !r.ok)) throw Error(`Update CLI pins and checksums, then qualify the new images. Only a human may apply ${bypassLabel} to waive freshness.`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main().catch(error => { console.error(error.message); process.exitCode=1; });
