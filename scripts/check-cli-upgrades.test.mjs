import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {approvedBypass, bypassLabel, checkFreshness, latestVersion, main, pinnedVersions, sources} from './check-cli-upgrades.mjs';

const dockerfile = readFileSync(new URL('../docker/Dockerfile',import.meta.url),'utf8');
const pins = pinnedVersions(dockerfile);
function response(name, v) {
  if (name === 'codex') return JSON.stringify({version:v});
  if (name === 'muse') return JSON.stringify({channel:'muse-stable',state:'public',version:v,manifest_url:`https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=${v}&file=manifest.json`});
  if (name === 'gh' || name === 'al') return JSON.stringify({tag_name:`v${v}`,draft:false,prerelease:false});
  if (name === 'antigravity') return JSON.stringify({version:v.split('-')[0],url:`https://storage.googleapis.com/antigravity-public/antigravity-cli/${v}/linux-x64/cli_linux_x64.tar.gz`});
  return v+'\n';
}
const nameOf = url => Object.keys(sources).find(key => sources[key] === url);
const staleVersion = name => name === 'antigravity' ? '99.0.0-123' : '99.0.0';
test('current artifacts pass; each independently stale CLI fails', async () => {
  for (const stale of [null,...Object.keys(sources)]) {
    const result = await checkFreshness(dockerfile, async url => {
      const name = nameOf(url);
      return response(name, name === stale ? staleVersion(name) : pins[name]);
    });
    assert.deepEqual(result.filter(r=>r.reason!=='current').map(r=>[r.cli,r.reason]), stale ? [[stale,'stale']] : []);
  }
});
test('lookup failures and malformed metadata fail closed while checking siblings', async () => {
  const results = await checkFreshness(dockerfile, async url => {
    if (url === sources.grok) throw Object.assign(Error('HTTP 503 from x.ai'),{reason:'lookup_http',http_status:503,host:'x.ai'});
    return '<html>not release metadata</html>';
  });
  assert.equal(results.length,7);
  const byName = Object.fromEntries(results.map(r=>[r.cli,r]));
  assert.equal(byName.grok.reason,'lookup_http');
  assert.equal(byName.grok.http_status,503);
  for (const name of ['codex','antigravity','al','gh','muse']) assert.deepEqual([byName[name].reason,byName[name].detail],['invalid_metadata',`Invalid ${name} release metadata`]);
  assert.equal(byName.claude.reason,'invalid_metadata');
  assert.ok(!JSON.stringify(results).includes('<html>'), 'upstream body must not reach results');
});
test('native inventory pins match exact artifacts; Docker al/gh pins remain mandatory',()=>{
 const inventory=JSON.parse(readFileSync(new URL('../internal/install/native-tools.json',import.meta.url),'utf8'));
 const changed=structuredClone(inventory);changed.providers.codex.version='99.0.0';
 assert.throws(()=>pinnedVersions(dockerfile,changed),{reason:'pin_mismatch'});
 delete inventory.providers.claude;assert.throws(()=>pinnedVersions(dockerfile,inventory),{reason:'invalid_pin'});
 assert.throws(()=>pinnedVersions(dockerfile.replace('https://github.com/cli/cli/releases/download/v','https://example.invalid/v')),{reason:'invalid_pin'});
});
test('Antigravity build changes are significant; release feeds reject invalid releases', () => {
  assert.equal(latestVersion('antigravity',response('antigravity','1.2.7-456')), '1.2.7-456');
  assert.throws(()=>latestVersion('al',JSON.stringify({tag_name:'v1.2.3',draft:true})), {reason:'invalid_metadata',message:/published/});
  assert.throws(()=>latestVersion('gh',JSON.stringify({tag_name:'v1.2.3',prerelease:true})), /published/);
  assert.throws(()=>latestVersion('grok','version unknown'), {reason:'invalid_metadata',message:'Invalid grok release metadata'});
  assert.throws(()=>latestVersion('antigravity','{"version":"1.2.7","url":"https://example.com/binary"}'), /manifest/);
  assert.throws(()=>latestVersion('codex','null'), {reason:'invalid_metadata'});
  // Node's JSON.parse message quotes the input; it must not survive.
  assert.throws(()=>latestVersion('codex','<html>secret page</html>'), error => error.message === 'Invalid codex release metadata');
});
const env = {GITHUB_REPOSITORY:'owner/repo',GITHUB_EVENT_NAME:'pull_request'};
const event = {number:12,pull_request:{head:{sha:'head'}}};
test('live PR label state controls bypass, including label removal', async () => {
  for (const labels of [[],[{name:bypassLabel}],[{name:'other'}]]) {
    assert.deepEqual(await approvedBypass(event,env,async url => {
      assert.equal(url,'https://api.github.com/repos/owner/repo/pulls/12');
      return {head:{sha:'head'},labels};
    }),labels.some(l=>l.name===bypassLabel) ? {pr:12,sha:'head'} : null);
  }
  await assert.rejects(approvedBypass(event,env,async()=>({head:{sha:'new'},labels:[{name:bypassLabel}]})),{reason:'pr_head_changed'});
  await assert.rejects(approvedBypass(event,env,async()=>({message:'Not Found'})),{reason:'invalid_metadata'});
  await assert.rejects(approvedBypass(event,env,async()=>{throw Error('403');}),/403/);
});
test('release bypass requires an exact merged commit in this repository', async () => {
  const release = {...env,GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/tags/v1.0.0',GITHUB_SHA:'merge'};
  const pr = {number:7,merged_at:'2026-09-21',merge_commit_sha:'merge',base:{repo:{full_name:'owner/repo'}},labels:[{name:bypassLabel}]};
  for (const [record,expected] of [[pr,{pr:7,sha:'merge'}],[{...pr,merged_at:null},null],[{...pr,merge_commit_sha:'other'},null],[{...pr,labels:[]},null],[{...pr,base:{repo:{full_name:'fork/repo'}}},null]]) {
    assert.deepEqual(await approvedBypass({},release,async()=>[record]),expected);
  }
  assert.equal(await approvedBypass({},release,async()=>[]),null);
  let calls=0;
  assert.deepEqual(await approvedBypass({},release,async()=>++calls===1 ? Array(100).fill({...pr,labels:[]}) : [pr]),{pr:7,sha:'merge'});
  assert.equal(calls,2);
  assert.equal(await approvedBypass({}, {...release,GITHUB_REF:'refs/heads/main'},async()=>assert.fail('branch pushes cannot use a waiver')),null);
});

// main() runs the production read, logging and exit decision against a fake network.
const eventPath = '/github/event.json';
const actions = {GITHUB_RUN_ID:'901',GITHUB_RUN_ATTEMPT:'2',GITHUB_SHA:'mergesha',GITHUB_REPOSITORY:'owner/repo',GH_TOKEN:'token-value'};
const prEnv = {...actions,GITHUB_EVENT_NAME:'pull_request',GITHUB_REF:'refs/pull/12/merge',GITHUB_EVENT_PATH:eventPath};
async function runMain({env:runEnv=prEnv, eventBody=event, upstream=()=>undefined, pulls, docker=dockerfile}={}) {
  const lines = [], requests = [];
  const code = await main({
    env: runEnv,
    readFile: file => String(file) === eventPath ? (typeof eventBody === 'string' ? eventBody : JSON.stringify(eventBody)) : docker,
    write: line => lines.push(line),
    fetchImpl: async (url, init) => {
      requests.push({url, init});
      const name = nameOf(url);
      if (!name) return pulls(url);
      const custom = upstream(name);
      if (custom instanceof Error) throw custom;
      return custom ?? new Response(response(name, pins[name]));
    },
  });
  return {code, requests, raw:lines.join('\n'), records:lines.map(line => JSON.parse(line))};
}
const labeled = labels => async () => new Response(JSON.stringify({head:{sha:'head'},labels}));
const record = (records, msg, cli) => records.find(r => r.msg === msg && (!cli || r.cli === cli));

test('main logs one correlated JSON line per CLI and passes without a bypass lookup when current', async t => {
  const timeout = t.mock.method(AbortSignal, 'timeout');
  const {code, requests, records} = await runMain({pulls: () => assert.fail('bypass must not be looked up when every CLI is current')});
  assert.deepEqual(timeout.mock.calls.map(call => call.arguments), requests.map(() => [30_000]), 'each request has a 30 s budget');
  assert.equal(code,0);
  assert.equal(records.filter(r=>r.msg==='cli_freshness').length,7);
  assert.deepEqual(record(records,'cli_freshness','codex'),{level:'INFO',msg:'cli_freshness',run_id:'901',run_attempt:'2',event:'pull_request',ref:'refs/pull/12/merge',sha:'mergesha',pr:12,head_sha:'head',cli:'codex',pinned:pins.codex,latest:pins.codex,reason:'current'});
  assert.equal(record(records,'cli_freshness_passed').level,'INFO');
  for (const {url, init} of requests) {
    assert.equal(init.headers.Authorization, new URL(url).hostname === 'api.github.com' ? 'Bearer token-value' : undefined, url);
    assert.ok(init.signal instanceof AbortSignal && !init.signal.aborted, url);
  }
  assert.ok(requests.some(r => new URL(r.url).hostname !== 'api.github.com'));
});

test('main differentiates HTTP, network, timeout and metadata failures without upstream text', async () => {
  const cause = Object.assign(Error('getaddrinfo ENOTFOUND x.ai secret-host-detail'),{code:'ENOTFOUND'});
  const failures = {
    grok: Object.assign(new TypeError('fetch failed'),{cause}),
    claude: new DOMException('The operation was aborted due to timeout','TimeoutError'),
    gh: new Response('<html>rate limited body</html>',{status:503}),
    codex: new Response('<html>not metadata</html>'),
  };
  const {code, raw, records} = await runMain({upstream: name => failures[name], pulls: labeled([])});
  assert.equal(code,1);
  const pick = (cli, ...keys) => Object.fromEntries(keys.map(key => [key, record(records,'cli_freshness',cli)[key]]));
  assert.deepEqual(pick('grok','level','reason','host','code','detail'),{level:'WARN',reason:'lookup_network',host:'x.ai',code:'ENOTFOUND',detail:'Lookup failed for x.ai'});
  assert.deepEqual(pick('claude','reason','host','detail'),{reason:'lookup_timeout',host:'downloads.claude.ai',detail:'Lookup failed for downloads.claude.ai'});
  assert.deepEqual(pick('gh','reason','http_status','host','detail'),{reason:'lookup_http',http_status:503,host:'api.github.com',detail:'HTTP 503 from api.github.com'});
  assert.deepEqual(pick('codex','reason','detail'),{reason:'invalid_metadata',detail:'Invalid codex release metadata'});
  assert.equal(record(records,'cli_freshness','al').reason,'current');
  const failed = record(records,'cli_freshness_failed');
  assert.deepEqual([failed.level,failed.reason,failed.stale,failed.unverified.sort()],['ERROR','not_current',[],['claude','codex','gh','grok']]);
  for (const text of ['<html>','fetch failed','getaddrinfo','secret-host-detail','aborted due to timeout','token-value']) assert.ok(!raw.includes(text), text);
});

test('main logs stale results before honoring a human PR waiver', async () => {
  const {code, records, requests} = await runMain({upstream: name => name === 'codex' ? new Response(response('codex','99.0.0')) : undefined, pulls: labeled([{name:bypassLabel}])});
  assert.equal(code,0);
  assert.deepEqual([record(records,'cli_freshness','codex').level,record(records,'cli_freshness','codex').reason,record(records,'cli_freshness','codex').latest],['WARN','stale','99.0.0']);
  const waived = record(records,'cli_freshness_waived');
  assert.deepEqual([waived.level,waived.label,waived.waiver_pr,waived.waiver_sha,waived.stale,waived.unverified,waived.run_id,waived.pr],['WARN',bypassLabel,12,'head',['codex'],[],'901',12]);
  assert.ok(records.findIndex(r=>r.msg==='cli_freshness') < records.findIndex(r=>r.msg==='cli_freshness_waived'));
  assert.ok(requests.some(r => r.url === 'https://api.github.com/repos/owner/repo/pulls/12'));
});

test('main fails a stale CLI without a waiver, and a tag waiver names its merged PR', async () => {
  const stale = name => name === 'grok' ? new Response('99.0.0\n') : undefined;
  const tagEnv = {...actions,GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/tags/v1.0.0',GITHUB_EVENT_PATH:eventPath};
  const release = {env:tagEnv, eventBody:{ref:tagEnv.GITHUB_REF}, upstream: stale};
  for (const input of [
    {env:prEnv, upstream: stale, pulls: labeled([])},
    {...release, pulls: async () => new Response('[]')},
  ]) {
    const unlabeled = await runMain(input);
    assert.equal(unlabeled.code,1);
    assert.deepEqual(record(unlabeled.records,'cli_freshness_failed').stale,['grok']);
    assert.equal(record(unlabeled.records,'cli_freshness_waived'),undefined);
  }

  const merged = {number:7,merged_at:'2026-09-21',merge_commit_sha:'mergesha',base:{repo:{full_name:'owner/repo'}},labels:[{name:bypassLabel}]};
  const tag = await runMain({...release, pulls: async url => {
    assert.equal(url,'https://api.github.com/repos/owner/repo/commits/mergesha/pulls?per_page=100&page=1');
    return new Response(JSON.stringify([merged]));
  }});
  assert.equal(tag.code,0);
  const waived = record(tag.records,'cli_freshness_waived');
  assert.deepEqual([waived.waiver_pr,waived.waiver_sha,waived.pr,waived.event],[7,'mergesha',undefined,'push']);

  const local = await runMain({env:{}, upstream: stale, pulls: () => assert.fail('no event, no waiver lookup')});
  assert.equal(local.code,1);

  const branch = await runMain({
    env:{...actions,GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/heads/candidate',GITHUB_EVENT_PATH:eventPath},
    eventBody:{ref:'refs/heads/candidate'}, upstream:stale,
    pulls:() => assert.fail('branch push cannot look up a waiver'),
  });
  assert.equal(branch.code,1);
  assert.deepEqual(record(branch.records,'cli_freshness_failed').stale,['grok']);
  assert.equal(record(branch.records,'cli_bypass_lookup_failed'),undefined);
});

test('main reports a failed waiver lookup with its reason and correlation', async () => {
  const {code, records} = await runMain({upstream: name => name === 'al' ? new Response('{"tag_name":"v99.0.0"}') : undefined, pulls: async () => new Response('{"message":"Resource not accessible"}',{status:403})});
  assert.equal(code,1);
  const failed = record(records,'cli_bypass_lookup_failed');
  assert.deepEqual([failed.level,failed.reason,failed.http_status,failed.host,failed.event,failed.pr,failed.run_id,failed.stale],['ERROR','lookup_http',403,'api.github.com','pull_request',12,'901',['al']]);
  assert.ok(!JSON.stringify(records).includes('Resource not accessible'));
});

test('main fails Dockerfile pin errors even when a waiver is applied', async () => {
  const broken = dockerfile.replace(`https://github.com/cli/cli/releases/download/v${pins.gh}/`,'https://example.invalid/');
  const {code, records, requests} = await runMain({docker:broken, pulls: labeled([{name:bypassLabel}])});
  assert.equal(code,1);
  const failed = record(records,'cli_freshness_failed');
  assert.deepEqual([failed.level,failed.reason,failed.detail],['ERROR','invalid_pin','Expected one gh pin in Dockerfile']);
  assert.equal(requests.length,0);
});

test('main fails closed on an unreadable event payload', async () => {
  for (const eventBody of ['{"number":', 'null']) {
    const {code, records} = await runMain({eventBody});
    assert.equal(code,1);
    assert.deepEqual([record(records,'cli_freshness_failed').reason,record(records,'cli_freshness_failed').detail],['invalid_event','Cannot read the GitHub event payload']);
  }
});

test('unexpected gate errors retain a safe category without logging arbitrary error text', async () => {
  const lines = [];
  const code = await main({
    env: {},
    readFile: () => { throw new Error('private filesystem path and token-value'); },
    write: line => lines.push(line),
  });
  assert.equal(code, 1);
  assert.deepEqual(lines.map(line => JSON.parse(line)), [{
    level: 'ERROR', msg: 'cli_freshness_failed',
    reason: 'unexpected_error', detail: 'Unexpected freshness-gate failure', error_type: 'Error',
  }]);
  assert.ok(!lines.join('\n').includes('private filesystem path and token-value'));
});
