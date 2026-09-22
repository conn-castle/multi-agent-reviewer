import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {approvedBypass, bypassLabel, checkFreshness, latestVersion, pinnedVersions, sources} from './check-cli-upgrades.mjs';

const dockerfile = readFileSync(new URL('../docker/Dockerfile',import.meta.url),'utf8');
const pins = pinnedVersions(dockerfile);
function response(name, v) {
  if (name === 'codex') return JSON.stringify({version:v});
  if (name === 'gh' || name === 'al') return JSON.stringify({tag_name:`v${v}`,draft:false,prerelease:false});
  if (name === 'antigravity') return JSON.stringify({version:v.split('-')[0],url:`https://storage.googleapis.com/antigravity-public/antigravity-cli/${v}/linux-x64/cli_linux_x64.tar.gz`});
  return v+'\n';
}
test('current artifacts pass; each independently stale CLI fails', async () => {
  for (const stale of [null,...Object.keys(sources)]) {
    const result = await checkFreshness(dockerfile, async url => {
      const name = Object.keys(sources).find(key => sources[key] === url);
      return response(name, name === stale ? (name === 'antigravity' ? '99.0.0-123' : '99.0.0') : pins[name]);
    });
    assert.deepEqual(result.filter(r=>!r.ok).map(r=>r.name), stale ? [stale] : []);
  }
});
test('lookup failures and malformed metadata fail closed while checking siblings', async () => {
  const results = await checkFreshness(dockerfile, async url => {
    if (url === sources.grok) throw Error('HTTP 503');
    return '<html>not release metadata</html>';
  });
  assert.equal(results.length,6);
  assert.ok(results.every(r=>!r.ok && r.error));
});
test('pins match installed artifacts; duplicate and missing pins fail', () => {
  assert.throws(()=>pinnedVersions(dockerfile.replace(`ENV MAR_NATIVE_VERSION=codex-${pins.codex}`, 'ENV MAR_NATIVE_VERSION=codex-99.0.0')), /download/);
  assert.throws(()=>pinnedVersions(dockerfile+`\nENV MAR_NATIVE_VERSION=grok-${pins.grok}\n`), /one grok pin/);
  assert.throws(()=>pinnedVersions(dockerfile.replace(/^ENV MAR_NATIVE_VERSION=claude-.*\n/m,'')), /one claude pin/);
});
test('Antigravity build changes are significant; release feeds reject invalid releases', () => {
  assert.equal(latestVersion('antigravity',response('antigravity','1.2.7-456')), '1.2.7-456');
  assert.throws(()=>latestVersion('al',JSON.stringify({tag_name:'v1.2.3',draft:true})), /published/);
  assert.throws(()=>latestVersion('gh',JSON.stringify({tag_name:'v1.2.3',prerelease:true})), /published/);
  assert.throws(()=>latestVersion('grok','version unknown'), /Invalid/);
  assert.throws(()=>latestVersion('antigravity','{"version":"1.2.7","url":"https://example.com/binary"}'), /manifest/);
});
const env = {GITHUB_REPOSITORY:'owner/repo',GITHUB_EVENT_NAME:'pull_request'};
const event = {number:12,pull_request:{head:{sha:'head'}}};
test('live PR label state controls bypass, including label removal', async () => {
  for (const labels of [[],[{name:bypassLabel}],[{name:'other'}]]) {
    assert.equal(await approvedBypass(event,env,async url => {
      assert.equal(url,'https://api.github.com/repos/owner/repo/pulls/12');
      return {head:{sha:'head'},labels};
    }),labels.some(l=>l.name===bypassLabel));
  }
  await assert.rejects(approvedBypass(event,env,async()=>({head:{sha:'new'},labels:[{name:bypassLabel}]})),/PR changed/);
  await assert.rejects(approvedBypass(event,env,async()=>{throw Error('403');}),/403/);
});
test('release bypass requires an exact merged commit in this repository', async () => {
  const release = {...env,GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/tags/v1.0.0',GITHUB_SHA:'merge'};
  const pr = {merged_at:'2026-09-21',merge_commit_sha:'merge',base:{repo:{full_name:'owner/repo'}},labels:[{name:bypassLabel}]};
  for (const [record,expected] of [[pr,true],[{...pr,merged_at:null},false],[{...pr,merge_commit_sha:'other'},false],[{...pr,labels:[]},false],[{...pr,base:{repo:{full_name:'fork/repo'}}},false]]) {
    assert.equal(await approvedBypass({},release,async()=>[record]),expected);
  }
  assert.equal(await approvedBypass({},release,async()=>[]),false);
  let calls=0;
  assert.equal(await approvedBypass({},release,async()=>++calls===1 ? Array(100).fill({...pr,labels:[]}) : [pr]),true);
  assert.equal(calls,2);
  await assert.rejects(approvedBypass({}, {...release,GITHUB_REF:'refs/heads/main'},async()=>[pr]),/Unsupported/);
});
