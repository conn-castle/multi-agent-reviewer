import {after, test} from 'node:test';
import {createRequire} from 'node:module';
import assert from 'node:assert/strict';
import {spawn, spawnSync} from 'node:child_process';
import {copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync} from 'node:fs';
import {createHash} from 'node:crypto';
import {tmpdir} from 'node:os';
import {join, resolve} from 'node:path';
import {setTimeout as delay} from 'node:timers/promises';

const root=resolve(import.meta.dirname,'..');
const scratch=mkdtempSync(join(tmpdir(),'mar-qualify-images-test-'));
after(()=>rmSync(scratch,{recursive:true,force:true}));
const real=process.env.MAR_DOCKER_LIFECYCLE_TEST==='1';
const ownerLabel='org.conn-castle.mar.qualification-run';
const binaryFixture='#!/bin/sh\nprintf "fixture binary"\n';
// The fake is a Docker protocol fixture, not a second lifecycle implementation.
// Failures include export-before-client-failure and native removal conflicts.
const fakeDocker=`#!${process.execPath}
import {readFileSync,writeFileSync,copyFileSync} from 'node:fs';
import {createHash} from 'node:crypto';
import {execFileSync} from 'node:child_process';
const file=process.env.FAKE_DOCKER_STATE, s=JSON.parse(readFileSync(file)), a=process.argv.slice(2);
const option=n=>a[a.indexOf(n)+1];
const done=(code=0)=>{writeFileSync(file,JSON.stringify(s));process.exit(code)};
const byRef=ref=>s.images[ref] ?? Object.values(s.images).find(i=>i.Id===ref);
if(a[0]==='build') {
  const ref=option('--tag'),target=option('--target'),tagTarget=ref.split(':').pop();
  (s.builds ??=[]).push({target,tagTarget,args:a});
  if(process.env.FAIL_BUILD===tagTarget && !process.env.EXPORT_FAILED_BUILD) done(19);
  const [key,value]=option('--label').split('=');
  const image={Id:'sha256:'+createHash('sha256').update(ref).digest('hex'),Config:{Labels:{[key]:value}}};
  s.images[ref]=image;
  writeFileSync(option('--iidfile'),image.Id);
  if(process.env.HOLD_BUILD===tagTarget) {
    writeFileSync(file,JSON.stringify(s));writeFileSync(process.env.BUILD_READY,'ready');
    process.on('SIGTERM',()=>done(19));setInterval(()=>{},1000);
  } else done(process.env.FAIL_BUILD===tagTarget?19:0);
}
else if(a[1]==='inspect') {
  const value=a[0]==='image'?byRef(a[2]):s.containers[a[2]];
  if(!value) {console.error('Error: No such '+a[0]+': '+a[2]);done(1)}
  console.log(JSON.stringify([value]));done();
}
else if(a[0]==='create') {
  const name=option('--name'), image=byRef(a.at(-1));
  const labels={}; if(a.includes('--label')) {const [key,value]=option('--label').split('=');labels[key]=value}
  s.containers[name]={Id:name,Image:image.Id,Config:{Labels:labels}};console.log(name);done();
}
else if(a[0]==='cp') {
  const archive=execFileSync('tar',['-cf','-','fixture.txt']);
  const failed=process.env.FAIL_EXTRACT && a[1].includes('-extract-'+process.env.FAIL_EXTRACT+':');
  process.stdout.write(failed?archive.subarray(0,1024):archive,()=>done(failed?32:0));
}
else if(a[0]==='tag') {s.images[a[2]]=byRef(a[1]);done()}
else if(a[0]==='container' && a[1]==='ls') {
  const id=option('--filter').split('=')[1];
  console.log(Object.values(s.containers).filter(c=>c.Image===id).map(c=>c.Id).join('\\n'));done();
}
else if(a[0]==='container' && a[1]==='rm') {delete s.containers[a[2]];done()}
else if(a[0]==='image' && a[1]==='rm') {
  if(!a.includes('--no-prune') || a.includes('--force') || a.includes('-f')) throw Error('unsafe removal');
  if(process.env.FAIL_REMOVE) {console.error('injected removal failure');done(31)}
  delete s.images[a.at(-1)];done();
}
else throw Error('Unexpected Docker call '+JSON.stringify(a));
`;

function fixture(useReal=false) {
  const repo=mkdtempSync(join(scratch,'qualification-input-test-'));
  const artifacts=join(repo,'.tmp');
  mkdirSync(artifacts);
  mkdirSync(join(repo,'scripts')); mkdirSync(join(repo,'docker')); mkdirSync(join(repo,'bin'));
  copyFileSync(join(root,'scripts/qualify-images.mjs'),join(repo,'scripts/qualify-images.mjs'));
  // Lifecycle boundary stub: actual fresh HTTP behavior is tested in check-rds-ca.test.mjs.
  writeFileSync(join(repo,'scripts/check-rds-ca.mjs'),`import {writeFileSync} from 'node:fs';
writeFileSync('rds-checked','checked');
if(process.env.FAIL_RDS_CHECK) {console.error('injected RDS mismatch');process.exit(17);}
`);
  // No downloads, service ports, native accounts or shared image inputs.
  writeFileSync(join(repo,'docker/Dockerfile'),`FROM scratch AS runtime-base
COPY data.txt /fixture.txt
COPY fixture.txt /opt/providers/codex/vendor/bin/codex
COPY fixture.txt /opt/providers/muse/muse
CMD ["/unused"]
FROM runtime-base AS trusted
`);
  writeFileSync(join(repo,'fixture.txt'),binaryFixture,{mode:0o755});
  writeFileSync(join(repo,'data.txt'),'consumer output evidence\n');
  const state=join(repo,'state.json');
  writeFileSync(state,JSON.stringify({images:{'unrelated:keep':{Id:'sha256:'+'a'.repeat(64),Config:{Labels:{}}}},containers:{}}));
  if(!useReal) writeFileSync(join(repo,'bin/docker'),fakeDocker,{mode:0o755});
  // Fake engineering boundary: these tests own lifecycle/cleanup, while Go
  // tests qualify native acquisition and deterministic runtime assembly.
  writeFileSync(join(repo,'bin/go'),`#!/bin/sh
while [ "$1" != "-o" ]; do shift; done
cp "${repo}/bin/native-worker" "$2"
chmod 755 "$2"
`,{mode:0o755});
  writeFileSync(join(repo,'bin/native-worker'),`#!${process.execPath}
const fs=require('node:fs'),cp=require('node:child_process'),crypto=require('node:crypto');
const a=process.argv.slice(2),arg=n=>a[a.indexOf(n)+1],base=arg('--base'),tag=arg('--tag');
let config;
if(${useReal}) {cp.execFileSync('docker',['tag',base,tag]);config=JSON.parse(cp.execFileSync('docker',['image','inspect',tag]))[0].Id}
else {const f=process.env.FAKE_DOCKER_STATE,s=JSON.parse(fs.readFileSync(f));const img=structuredClone(s.images[base]);img.Id='sha256:'+crypto.createHash('sha256').update(tag).digest('hex');s.images[tag]=img;fs.writeFileSync(f,JSON.stringify(s));config=img.Id}
fs.writeFileSync(arg('--out'),JSON.stringify({config,local_id:config,manifest:'sha256:'+'d'.repeat(64),layers:[]}));
`,{mode:0o755});
  const env={...process.env,FAKE_DOCKER_STATE:state,PATH:join(repo,'bin')+':'+process.env.PATH,TMPDIR:artifacts,RUNNER_TEMP:artifacts};
  delete env.MAR_QUALIFICATION_ARTIFACT_ROOT;
  return {repo,env,state,runs:[],script:join(repo,'scripts/qualify-images.mjs')};
}
function invoke(f,body,{targets='grok',env={}}={}) {
  const consumer=join(f.repo,'consumer-'+Math.random().toString(16).slice(2)+'.mjs');
  writeFileSync(consumer,body);
  const result=spawnSync(process.execPath,[f.script,'--targets',targets,'--',process.execPath,consumer],{
    cwd:f.repo,env:{...f.env,...env},encoding:'utf8',timeout:120000});
  const outcome=evidence(result);f.runs.push(outcome);return outcome;
}
function evidence(result) {
  const directory=result.stdout.match(/^Image qualification evidence: (.+)$/m)?.[1];
  assert.ok(directory,result.stderr);
  const report=JSON.parse(readFileSync(join(directory,'report.json'),'utf8'));
  return {result,directory,report};
}
function remaining(f) { return JSON.parse(readFileSync(f.state)); }
const inspectConsumer=`import {execFileSync} from 'node:child_process';
const image=JSON.parse(execFileSync('docker',['image','inspect',process.env.MAR_GROK_IMAGE]))[0];
if(!image.Id.startsWith('sha256:')) throw Error('missing immutable candidate');
`;

test('all builds and native extraction precede consumers; repeated runs retire names and retain evidence',()=>{
  const f=fixture();
  for(let n=0;n<2;n++) {
    const {result,report,directory}=invoke(f,inspectConsumer+`
import {readFileSync} from 'node:fs';
for(const key of ['MAR_CODEX_REVIEW_NATIVE_BINARY','MAR_MUSE_BINARY']) {
  if(readFileSync(process.env[key],'utf8')!==${JSON.stringify(binaryFixture)}) throw Error('missing native binary');
  if(execFileSync(process.env[key],{encoding:'utf8'})!=='fixture binary') throw Error('input is not executable');
}
`,{targets:'codex,grok,antigravity,muse'});
    assert.equal(result.status,0,result.stderr);
    assert.equal(report.images.length,4);
    assert.equal(report.cleanup.length,10);
    assert.ok(report.cleanup.every(item=>item.status==='removed'));
    assert.equal(existsSync(join(directory,'codex')),false);
    assert.equal(existsSync(join(directory,'muse')),false);
    assert.equal(report.inputs.length,2);
    assert.ok(report.inputs.every(input=>input.complete && input.fingerprint.sha256===createHash('sha256').update(binaryFixture).digest('hex')));
    assert.ok(report.inputs.every(input=>input.source.startsWith('/opt/providers/') && input.image.startsWith('sha256:')));
    assert.ok(readdirSync(directory).every(name=>statSync(join(directory,name)).isDirectory() || statSync(join(directory,name)).size<50000),'only small evidence may remain');
    assert.ok(readdirSync(directory).every(name=>name==='worker' || statSync(join(directory,name)).isDirectory() || !(statSync(join(directory,name)).mode & 0o111)),'only the exact preparation worker may remain executable');
    assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
    assert.deepEqual(remaining(f).containers,{});
  }
});

test('the normal command builds the full candidate and invokes local qualification with its inputs',()=>{
  const f=fixture();
  writeFileSync(join(f.repo,'scripts/qualify.mjs'),`
import {writeFileSync,readFileSync} from 'node:fs';
import {execFileSync} from 'node:child_process';
if(process.argv[2]!=='local') throw Error('wrong qualification mode');
if(!process.env.TMPDIR?.startsWith(process.cwd()+'/')) throw Error('scratch must stay in this checkout');
for(const key of ['MAR_TRUSTED_IMAGE','MAR_NORMALIZATION_IMAGE','MAR_CLAUDE_IMAGE','MAR_GROK_IMAGE','MAR_ANTIGRAVITY_IMAGE','MAR_MUSE_IMAGE']) {
  if(!process.env[key]?.startsWith('sha256:')) throw Error('missing candidate '+key);
}
const report=JSON.parse(readFileSync(process.env.MAR_QUALIFICATION_IMAGES_REPORT));
const trusted=report.images.find(image=>image.target==='trusted');
if(process.env.MAR_TRUSTED_IMAGE!==trusted?.id) throw Error('trusted input is not the built immutable identity');
const inspected=JSON.parse(execFileSync('docker',['image','inspect',process.env.MAR_TRUSTED_IMAGE]))[0];
if(inspected.Id!==trusted.id) throw Error('trusted input unavailable');
writeFileSync('qualified','done');
`);
  const result=spawnSync(process.execPath,[f.script],{cwd:f.repo,env:f.env,encoding:'utf8',timeout:120000});
  assert.equal(result.status,0,result.stderr);
  const {report}=evidence(result);
  assert.ok(existsSync(join(f.repo,'qualified')));
  assert.equal(report.images.length,6);
  assert.equal(report.steps[0].name,'verify-rds-ca');
  assert.equal(report.steps[0].exit,0);
  assert.ok(existsSync(join(f.repo,'rds-checked')));
  for(const build of remaining(f).builds) {
    assert.equal(build.args.some(arg=>arg==='--no-cache' || arg.startsWith('--no-cache=')),false,'never disable the whole build cache');
    assert.equal(build.args.includes('--no-cache-filter'),false,'all stages retain caching');
  }
  assert.deepEqual(report.images.map(image=>image.target),['trusted','codex','claude','grok','antigravity','muse']);
  assert.equal(report.bases.length,5,'trusted uses the base-only path, not provider preparation');
  assert.ok(report.bases.every(image=>image.target!=='trusted'));
  assert.equal(report.inputs.length,2);
  assert.equal(report.cleanup.length,13);
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
  assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
  assert.deepEqual(remaining(f).containers,{});
});

test('an explicit trusted target verifies the bundle before its cached build',()=>{
  const f=fixture();
  const {result,report}=invoke(f,"if(!process.env.MAR_TRUSTED_IMAGE?.startsWith('sha256:')) throw Error('missing trusted image');",{targets:'trusted'});
  assert.equal(result.status,0,result.stderr);
  const [build]=remaining(f).builds;
  assert.equal(build.target,'trusted');
  assert.equal(report.steps[0].name,'verify-rds-ca');
  assert.ok(existsSync(join(f.repo,'rds-checked')));
  assert.equal(build.args.includes('--no-cache-filter'),false);
  assert.equal(build.args.some(arg=>arg==='--no-cache' || arg.startsWith('--no-cache=')),false);
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
});


test('RDS verification failure blocks default and explicit trusted builds, including a warm second run',()=>{
  for(const targets of [undefined,'trusted']) {
    const f=fixture();
    // Retain successful fake build history to model an already warm builder.
    assert.equal(invoke(f,"",{targets:'trusted'}).result.status,0);
    const before=remaining(f).builds.length;
    const consumer=join(f.repo,'must-not-run.mjs');
    writeFileSync(consumer,"throw Error('consumer must not run');");
    const result=spawnSync(process.execPath,[f.script,...(targets?['--targets',targets]:[]),'--',process.execPath,consumer],{
      cwd:f.repo,env:{...f.env,FAIL_RDS_CHECK:'1'},encoding:'utf8',timeout:120000});
    assert.equal(result.status,17,result.stderr);
    const {report}=evidence(result);
    assert.equal(remaining(f).builds.length,before,'no build may reuse a warm cache after failed verification');
    assert.deepEqual(report.images,[]);
    assert.deepEqual(report.cleanup,[]);
    assert.deepEqual(report.steps.map(step=>step.name),['verify-rds-ca']);
    assert.match(readFileSync(report.steps[0].log,'utf8'),/injected RDS mismatch/);
    assert.equal(report.status,'failed');
  }
});

test('provider-only selection skips RDS verification even when the checker would fail',()=>{
  const f=fixture();
  const {result,report}=invoke(f,inspectConsumer,{env:{FAIL_RDS_CHECK:'1'}});
  assert.equal(result.status,0,result.stderr);
  assert.equal(existsSync(join(f.repo,'rds-checked')),false);
  assert.equal(report.steps.some(step=>step.name==='verify-rds-ca'),false);
});

test('a trusted build failure blocks default qualification and retires only its exact owned export',()=>{
  for(const exported of [false,true]) {
    const f=fixture();
    writeFileSync(join(f.repo,'scripts/qualify.mjs'),"throw Error('consumer must not run');");
    const result=spawnSync(process.execPath,[f.script],{
      cwd:f.repo,env:{...f.env,FAIL_BUILD:'trusted',...(exported?{EXPORT_FAILED_BUILD:'1'}:{})},encoding:'utf8',timeout:120000,
    });
    assert.equal(result.status,19,result.stderr);
    const {report,directory}=evidence(result);
    assert.equal(report.status,'failed');
    assert.equal(report.exit_code,19);
    assert.match(report.failure,/build-trusted failed/);
    assert.deepEqual(report.images.map(image=>image.target),['trusted']);
    assert.deepEqual(report.bases,[]);
    assert.deepEqual(report.inputs,[]);
    assert.equal(report.steps.some(step=>step.name==='consumers'),false);
    const build=report.steps.find(step=>step.name==='build-trusted');
    assert.equal(build.exit,19);
    assert.ok(existsSync(build.log));
    assert.ok(existsSync(join(directory,'report.json')));
    assert.deepEqual(report.cleanup,[{reference:report.images[0].reference,status:exported?'removed':'absent'}]);
    assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
    assert.deepEqual(remaining(f).containers,{});
  }
});

test('a consumer that cannot start still retires built images',()=>{
  const f=fixture();
  const result=spawnSync(process.execPath,[f.script,'--targets','grok','--',join(f.repo,'absent-command')],{cwd:f.repo,env:f.env,encoding:'utf8',timeout:120000});
  assert.equal(result.status,1,result.stderr);
  const {report}=evidence(result);
  assert.equal(report.steps.find(step=>step.name==='consumers').error,'ENOENT');
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
});

test('consumer failure keeps its exit code even when cleanup fails, and never reports success',()=>{
  for(const cleanupFails of [false,true]) {
    const f=fixture();
    const {result,report}=invoke(f,'process.exit(23)',{env:cleanupFails?{FAIL_REMOVE:'1'}:{}});
    assert.equal(result.status,23,result.stderr);
    assert.equal(report.status,'failed');
    assert.match(report.failure,/consumers failed/);
    assert.equal(Boolean(report.cleanup[0].error),cleanupFails);
  }
  const f=fixture();
  const {result,report}=invoke(f,'',{env:{FAIL_REMOVE:'1'}});
  assert.equal(result.status,1,result.stderr);
  assert.equal(report.status,'failed');
  assert.ok(report.cleanup[0].error);
  const signaled=invoke(f,"process.kill(process.pid,'SIGTERM')",{env:{FAIL_REMOVE:'1'}});
  assert.equal(signaled.result.status,143,signaled.result.stderr);
  assert.ok(signaled.report.cleanup[0].error);
});

test('unwritable final evidence fails visibly without replacing a consumer failure',()=>{
  for(const code of [0,23]) {
    const f=fixture(),consumer=join(f.repo,'break-report.mjs');
    writeFileSync(consumer,`
import {renameSync,mkdirSync} from 'node:fs';
const path=process.env.MAR_QUALIFICATION_IMAGES_REPORT;
renameSync(path,path+'.before-failure');mkdirSync(path);process.exit(${code});
`);
    const result=spawnSync(process.execPath,[f.script,'--targets','grok','--',process.execPath,consumer],{cwd:f.repo,env:f.env,encoding:'utf8',timeout:120000});
    assert.equal(result.status,code || 1,result.stderr);
    assert.match(result.stderr,/Cannot save final image qualification evidence/);
    assert.match(result.stderr,/Cleanup failed/);
  }
});

test('partial builds clean previous images and failed-client exports without starting consumers',()=>{
  for(const exported of [false,true]) {
    const f=fixture();
    const {result,report}=invoke(f,'throw Error("must not run")',{targets:'codex,grok,muse',env:{FAIL_BUILD:'grok',...(exported?{EXPORT_FAILED_BUILD:'1'}:{})}});
    assert.equal(result.status,19,result.stderr);
    assert.deepEqual(report.images.map(image=>image.target),['codex','grok']);
    assert.equal(report.steps.some(step=>step.name==='consumers'),false);
    assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
  }
});

test('consumer failure retires executable inputs but keeps their lightweight provenance',()=>{
  const f=fixture();
  const {result,report}=invoke(f,`
import {execFileSync} from 'node:child_process';
for(const key of ['MAR_CODEX_REVIEW_NATIVE_BINARY','MAR_MUSE_BINARY']) {
  if(execFileSync(process.env[key],{encoding:'utf8'})!=='fixture binary') throw Error('unavailable input');
}
process.exit(23);
`,{targets:'codex,muse'});
  assert.equal(result.status,23,result.stderr);
  assert.equal(report.inputs.length,2);
  assert.ok(report.inputs.every(input=>!existsSync(input.path) && input.complete && input.fingerprint.sha256));
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
});

test('caller-owned binaries and consumer-generated evidence are excluded from retirement',()=>{
  const f=fixture(),external=join(f.repo,'caller-binary');
  writeFileSync(external,binaryFixture,{mode:0o755});
  const {result,report,directory}=invoke(f,`
import {execFileSync} from 'node:child_process';
import {writeFileSync} from 'node:fs';
import {dirname,join} from 'node:path';
if(execFileSync(process.env.MAR_MUSE_BINARY,{encoding:'utf8'})!=='fixture binary') throw Error('caller input unavailable');
writeFileSync(join(dirname(process.env.MAR_QUALIFICATION_IMAGES_REPORT),'consumer-evidence.txt'),'retained output');
`,{targets:'codex',env:{MAR_MUSE_BINARY:external}});
  assert.equal(result.status,0,result.stderr);
  assert.equal(readFileSync(external,'utf8'),binaryFixture);
  assert.equal(readFileSync(join(directory,'consumer-evidence.txt'),'utf8'),'retained output');
  assert.equal(report.inputs.length,1);
  assert.equal(existsSync(report.inputs[0].path),false);
});

test('failed extraction retires captured partial inputs without starting consumers',()=>{
  const f=fixture();
  const payload=binaryFixture+'#'+'x'.repeat(4096)+'\n';
  writeFileSync(join(f.repo,'fixture.txt'),payload);
  const {result,report}=invoke(f,'throw Error("must not run")',{targets:'codex,muse',env:{FAIL_EXTRACT:'muse'}});
  assert.notEqual(result.status,0,result.stderr);
  assert.equal(report.steps.some(step=>step.name==='consumers'),false);
  assert.equal(report.inputs[0].complete,true);
  const partial=report.inputs.find(input=>input.target==='muse');
  assert.equal(partial.complete,false);
  assert.equal(Number(partial.fingerprint.identity.size),512);
  assert.equal(partial.fingerprint.sha256,createHash('sha256').update(payload.slice(0,512)).digest('hex'));
  assert.ok(report.inputs.every(input=>!existsSync(input.path)));
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
  assert.deepEqual(remaining(f).containers,{});
});

test('changed, replaced, linked and ambiguous inputs survive while unchanged sibling inputs retire',()=>{
  const changes=[
    "writeFileSync(input,'changed input')",
    "writeFileSync(input+'.replacement',readFileSync(input));renameSync(input+'.replacement',input)",
    "writeFileSync(input+'.other','external evidence');unlinkSync(input);symlinkSync(input+'.other',input)",
    "linkSync(input,input+'.alias')",
    "unlinkSync(input);mkdirSync(input)",
  ];
  for(const [index,change] of changes.entries()) {
    const f=fixture();
    const {result,report}=invoke(f,`
import {writeFileSync,readFileSync,renameSync,unlinkSync,symlinkSync,linkSync,mkdirSync} from 'node:fs';
const input=process.env.MAR_CODEX_REVIEW_NATIVE_BINARY;
${change};process.exit(${index===0?23:0});
`,{targets:'codex,muse'});
    assert.equal(result.status,index===0?23:1,result.stderr);
    const codex=report.inputs.find(input=>input.target==='codex'),muse=report.inputs.find(input=>input.target==='muse');
    assert.ok(existsSync(codex.path),'changed/ambiguous input must survive');
    assert.equal(existsSync(muse.path),false,'unchanged sibling must still retire');
    assert.match(report.cleanup.find(item=>item.input===codex.path).error,/Input changed or ownership unconfirmed/);
    assert.equal(report.status,'failed');
    if(index===2) assert.equal(readFileSync(codex.path+'.other','utf8'),'external evidence');
  }
});

test('unconfirmed native input-use inspection is a cleanup failure and preserves the consumer status',()=>{
  for(const code of [0,23]) {
    const f=fixture();
    writeFileSync(join(f.repo,'bin/fuser'),'#!/bin/sh\necho "inspection unavailable" >&2\nexit 2\n',{mode:0o755});
    const {result,report}=invoke(f,'process.exit('+code+')',{targets:'codex,muse'});
    assert.equal(result.status,code || 1,result.stderr);
    assert.ok(report.inputs.every(input=>existsSync(input.path)));
    assert.ok(report.cleanup.filter(item=>item.input).every(item=>/inspection unconfirmed/.test(item.error)));
    assert.match(result.stderr,/Cleanup failed: Input in use or inspection unconfirmed/);
    assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
  }
});

test('an external process holding an input is preserved and prevents its retirement',async()=>{
  const f=fixture(),location=join(f.repo,'input-location'),ready=join(f.repo,'holder-ready');
  const holderFile=join(f.repo,'holder.mjs');
  writeFileSync(holderFile,`
import {existsSync,readFileSync,openSync,closeSync,writeFileSync} from 'node:fs';
let fd;
const timer=setInterval(()=>{
  if(fd===undefined && existsSync(${JSON.stringify(location)})) {
    fd=openSync(readFileSync(${JSON.stringify(location)},'utf8'),'r');writeFileSync(${JSON.stringify(ready)},'ready');
  }
},20);
process.on('SIGTERM',()=>{clearInterval(timer);if(fd!==undefined)closeSync(fd);process.exit(0)});
setTimeout(()=>process.exit(81),60000).unref();
`);
  const holder=spawn(process.execPath,[holderFile],{stdio:'ignore'});
  const stopped=new Promise(resolveDone=>holder.once('close',resolveDone));
  try {
    const {result,report}=invoke(f,`
import {writeFileSync,existsSync} from 'node:fs';
writeFileSync(${JSON.stringify(location)},process.env.MAR_CODEX_REVIEW_NATIVE_BINARY);
for(let n=0;n<500 && !existsSync(${JSON.stringify(ready)});n++)await new Promise(resolve=>setTimeout(resolve,20));
if(!existsSync(${JSON.stringify(ready)}))throw Error('holder did not open input');
`,{targets:'codex'});
    assert.equal(result.status,1,result.stderr);
    assert.ok(existsSync(ready),'external holder must have opened the input');
    assert.ok(existsSync(report.inputs[0].path));
    assert.match(report.cleanup.find(item=>item.input).error,/Input in use or inspection unconfirmed/);
    assert.equal(holder.exitCode,null,'cleanup must not kill external consumers');
  } finally { holder.kill('SIGTERM'); await stopped; }
});

test('other aliases survive, while reassigned temporary references fail closed',()=>{
  const f=fixture();
  const {result,report}=invoke(f,inspectConsumer+`
execFileSync('docker',['tag',image.Id,'retained:alias']);
`);
  assert.equal(result.status,0,result.stderr);
  assert.deepEqual(Object.keys(remaining(f).images).sort(),['retained:alias','unrelated:keep']);
  const changed=fixture();
  const outcome=invoke(changed,`
import {execFileSync} from 'node:child_process';
import {readFileSync} from 'node:fs';
const report=JSON.parse(readFileSync(process.env.MAR_QUALIFICATION_IMAGES_REPORT));
execFileSync('docker',['tag','unrelated:keep',report.images[0].reference]);
`);
  assert.equal(outcome.result.status,1,outcome.result.stderr);
  assert.match(outcome.report.cleanup[0].error,/Reference changed/);
  assert.equal(remaining(changed).images[outcome.report.images[0].reference].Id,'sha256:'+'a'.repeat(64));
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
});

test('remaining external container consumers are preserved and prevent image retirement',()=>{
  const f=fixture();
  const {result,report}=invoke(f,inspectConsumer+`execFileSync('docker',['create','--name','external-consumer',image.Id]);`);
  assert.equal(result.status,1,result.stderr);
  assert.match(report.cleanup[0].error,/Containers still use/);
  assert.ok(remaining(f).containers['external-consumer']);
  assert.ok(remaining(f).images[report.images[0].reference]);
});

async function interruptedRun(useReal,signal,targets='grok') {
  const f=fixture(useReal),ready=join(f.repo,'ready'),stopped=join(f.repo,'stopped');
  const consumer=join(f.repo,'wait.mjs');
  writeFileSync(consumer,`import {writeFileSync} from 'node:fs';
process.on('${signal}',()=>{writeFileSync(${JSON.stringify(stopped)},'finished');process.exit(0)});
writeFileSync(${JSON.stringify(ready)},'ready');setInterval(()=>{},1000);`);
  const child=spawn(process.execPath,[f.script,'--targets',targets,'--',process.execPath,consumer],{cwd:f.repo,env:f.env,stdio:['ignore','pipe','pipe']});
  let stdout='',stderr=''; child.stdout.on('data',data=>stdout+=data); child.stderr.on('data',data=>stderr+=data);
  const finished=new Promise(resolveDone=>child.on('close',(status,signal)=>resolveDone({status,signal})));
  try {
    for(let n=0;n<600 && !existsSync(ready) && child.exitCode===null;n++) await delay(100);
    assert.ok(existsSync(ready),'consumer must start: '+stderr);
    child.kill(signal);
  } finally { if(!existsSync(ready)) child.kill('SIGTERM'); }
  const result={...await finished,stdout,stderr};
  assert.equal(result.status,signal==='SIGTERM'?143:130,stderr);
  assert.ok(existsSync(stopped),'consumer signal handler must finish before cleanup');
  const outcome=evidence(result);
  assert.ok(outcome.report.cleanup.every(item=>item.status==='removed'),JSON.stringify(outcome.report));
  assert.ok(outcome.report.inputs.every(input=>!existsSync(input.path)));
  return outcome;
}
test('SIGTERM and SIGINT await consumer interruption before cleanup',async()=>{
  await interruptedRun(false,'SIGTERM','codex,muse'); await interruptedRun(false,'SIGINT');
});

test('interruption during a build retires an exported image even before the build client returns',async()=>{
  const f=fixture(),ready=join(f.repo,'build-ready');
  const child=spawn(process.execPath,[f.script,'--targets','grok','--',process.execPath,'-e','throw Error("must not run")'],{
    cwd:f.repo,env:{...f.env,HOLD_BUILD:'grok',BUILD_READY:ready}});
  let stdout='',stderr='';child.stdout.on('data',data=>stdout+=data);child.stderr.on('data',data=>stderr+=data);
  const finished=new Promise(resolveDone=>child.on('close',status=>resolveDone(status)));
  try {
    for(let n=0;n<600 && !existsSync(ready) && child.exitCode===null;n++) await delay(100);
    assert.ok(existsSync(ready),stderr);
  } finally { child.kill('SIGTERM'); }
  const status=await finished;
  assert.equal(status,143,stderr);
  const {report}=evidence({status,stdout,stderr});
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
  assert.equal(report.steps.some(step=>step.name==='consumers'),false);
  assert.deepEqual(Object.keys(remaining(f).images),['unrelated:keep']);
});

test('real Docker: repeat consumption, concurrent runs, native extraction, alias and container safety, partial builds and interruption',
  {skip:!real,timeout:240000},async()=>{
    const f=fixture(true),retire=[];
    const docker=argv=>{
      const r=spawnSync('docker',argv,{cwd:f.repo,env:f.env,encoding:'utf8',timeout:30000});
      assert.equal(r.status,0,r.stderr);return r.stdout.trim();
    };
    // Resources intentionally retained by safety cases are retired explicitly
    // after their last test consumer, never by pruning or forced removal.
    try {
      for(let n=0;n<2;n++) {
        const run=invoke(f,inspectConsumer+`
const name='mar-test-consumer-'+image.Config.Labels[${JSON.stringify(ownerLabel)}];
for(const key of ['MAR_CODEX_REVIEW_NATIVE_BINARY','MAR_MUSE_BINARY']) {
  if(execFileSync(process.env[key],{encoding:'utf8'})!=='fixture binary') throw Error('native input unavailable');
}
execFileSync('docker',['create','--name',name,'--label',${JSON.stringify(ownerLabel)}+'='+image.Config.Labels[${JSON.stringify(ownerLabel)}],image.Id]);
execFileSync('docker',['cp',name+':/fixture.txt',process.env.MAR_QUALIFICATION_IMAGES_REPORT+'.copied']);
execFileSync('docker',['container','rm',name]);
`,{targets:'codex,grok,antigravity,muse'});
        assert.equal(run.result.status,0,run.result.stderr);
        assert.equal(readFileSync(join(run.directory,'report.json.copied'),'utf8'),'consumer output evidence\n');
        assert.ok(run.report.inputs.every(input=>!existsSync(input.path)),'native executable inputs must retire');
        assert.ok(readdirSync(run.directory).every(name=>name==='worker' || statSync(join(run.directory,name)).isDirectory() || !(statSync(join(run.directory,name)).mode & 0o111)),'only the exact preparation worker may remain executable');
        assert.ok(run.report.cleanup.every(item=>item.status==='removed'));
      }
      const alias='mar-test-retained-'+Date.now()+':alias';
      const aliased=invoke(f,inspectConsumer+`execFileSync('docker',['tag',image.Id,${JSON.stringify(alias)}]);`);
      retire.push({reference:alias,id:aliased.report.images[0].id});
      assert.equal(aliased.result.status,0,aliased.result.stderr);
      assert.equal(JSON.parse(docker(['image','inspect',alias]))[0].Id,aliased.report.images[0].id);
      const changed=invoke(f,`
import {execFileSync} from 'node:child_process';import {readFileSync} from 'node:fs';
const report=JSON.parse(readFileSync(process.env.MAR_QUALIFICATION_IMAGES_REPORT));
execFileSync('docker',['tag',${JSON.stringify(alias)},report.images[0].reference]);
`);
      retire.push({reference:changed.report.images[0].reference,id:aliased.report.images[0].id});
      assert.equal(changed.result.status,1,changed.result.stderr);
      assert.match(changed.report.cleanup[0].error,/Reference changed/);
      const held=invoke(f,inspectConsumer+`
execFileSync('docker',['create','--name','mar-test-held-'+image.Config.Labels[${JSON.stringify(ownerLabel)}],image.Id]);
`);
      const heldImage=held.report.images[0],heldName='mar-test-held-'+held.report.owner;
      assert.equal(held.result.status,1,held.result.stderr);
      assert.match(held.report.cleanup[0].error,/Containers still use/);
      docker(['container','rm',heldName]);
      for(const base of held.report.bases) retire.push({reference:base.reference,id:base.id});
      retire.push({reference:heldImage.reference,id:heldImage.id});
      const partial=invoke(f,'throw Error("must not run")',{targets:'grok,claude'}); // absent second target
      assert.notEqual(partial.result.status,0);
      assert.ok(partial.report.cleanup.every(item=>['removed','absent'].includes(item.status)));
      const failedConsumer=invoke(f,'process.exit(27)',{targets:'codex,muse'});
      assert.equal(failedConsumer.result.status,27,failedConsumer.result.stderr);
      assert.ok(failedConsumer.report.cleanup.every(item=>item.status==='removed'));
      assert.ok(failedConsumer.report.inputs.every(input=>!existsSync(input.path)));
      const incomplete=fixture(true);
      writeFileSync(join(incomplete.repo,'docker/Dockerfile'),`FROM scratch AS runtime-base
COPY fixture.txt /opt/providers/codex/vendor/bin/codex
CMD ["/unused"]
`);
      const missing=invoke(incomplete,'throw Error("must not run")',{targets:'codex,muse'});
      assert.notEqual(missing.result.status,0);
      assert.equal(missing.report.inputs[1].complete,false);
      assert.equal(missing.report.inputs[1].fingerprint.identity.size,'0');
      assert.ok(missing.report.inputs.every(input=>!existsSync(input.path)));
      assert.ok(missing.report.cleanup.every(item=>item.status==='removed'));
      await interruptedRun(true,'SIGTERM','codex,muse');
      // Two live commands overlap in one checkout; neither can retire the
      // other's immutable image or temporary reference.
      const concurrent=async()=>{
        const script=join(f.repo,'overlap-'+Math.random()+'.mjs');
        writeFileSync(script,inspectConsumer+`await new Promise(resolve=>setTimeout(resolve,500));execFileSync('docker',['image','inspect',image.Id]);`);
        const child=spawn(process.execPath,[f.script,'--targets','grok','--',process.execPath,script],{cwd:f.repo,env:f.env});
        let stdout='',stderr='';child.stdout.on('data',data=>stdout+=data);child.stderr.on('data',data=>stderr+=data);
        const status=await new Promise(resolveDone=>child.on('close',resolveDone));
        const outcome=evidence({status,stdout,stderr});f.runs.push(outcome);assert.equal(status,0,stderr);return outcome;
      };
      const runs=await Promise.all([concurrent(),concurrent()]);
      assert.notEqual(runs[0].report.images[0].reference,runs[1].report.images[0].reference);
      assert.ok(runs.every(run=>run.report.cleanup.every(item=>item.status==='removed')));
    } finally {
      for(const {reference,id} of retire.reverse()) {
        assert.equal(JSON.parse(docker(['image','inspect',reference]))[0].Id,id,'test cleanup must preserve a reassigned alias');
        docker(['image','rm','--no-prune',reference]);
      }
      // Reassigning a temporary tag can leave its original image dangling.
      // Retire that exact disposable fixture ID only when it has no aliases.
      for(const id of new Set(f.runs.flatMap(run=>run.report.images.map(image=>image.id)).filter(Boolean))) {
        const result=spawnSync('docker',['image','inspect',id],{encoding:'utf8',timeout:30000});
        if(result.status!==0) { assert.match(result.stderr,/No such image/i);continue; }
        const image=JSON.parse(result.stdout)[0];
        assert.ok(f.runs.some(run=>run.report.owner===image.Config.Labels[ownerLabel]));
        assert.deepEqual(image.RepoTags ?? [],[],'never retire unrelated fixture aliases');
        docker(['image','rm','--no-prune',id]);
      }
    }
    for(const run of f.runs) assert.equal(docker(['image','ls','--quiet','--filter','label='+ownerLabel+'='+run.report.owner]),'','fixture images must not accumulate');
  });

// Branch pushes use the scoped plan. Release tags use the full plan.
test('the plan step runs every part for main, release tags and unknown refs and narrows only other branches',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/test.yml'),'utf8'));
  const plan=workflow.jobs.changes.steps.find(step=>step.id==='plan').run;
  const directory=mkdtempSync(join(scratch,'plan-step-'));
  const bin=join(directory,'bin');
  mkdirSync(bin);
  writeFileSync(join(bin,'node'),'#!/bin/sh\necho "$*" >> "$PLAN_CALLS"\necho \'{"parts":["go"]}\'\n',{mode:0o755});
  const planned=ref=>{
    const calls=join(directory,'calls');
    writeFileSync(calls,'');
    const result=spawnSync('bash',['-euo','pipefail','-c',plan],{encoding:'utf8',timeout:30000,
      env:{PATH:bin+':'+process.env.PATH,GITHUB_REF:ref,GITHUB_OUTPUT:join(directory,'output'),PLAN_CALLS:calls}});
    assert.equal(result.status,0,result.stderr);
    return readFileSync(calls,'utf8').trim();
  };
  for(const ref of ['refs/heads/main','refs/tags/v0.1.0-alpha.45','refs/tags/main','refs/pull/7/merge',''])
    assert.equal(planned(ref),'scripts/qualify.mjs plan',ref);
  for(const ref of ['refs/heads/fix/a-change','refs/heads/mainline','refs/heads/release/v1'])
    assert.equal(planned(ref),'scripts/qualify.mjs plan --base origin/main',ref);
});

// Hosted CI supplies externally built images to qualify.mjs parts instead of
// using the wrapper. Every image job verifies the RDS pin before its builds;
// trusted builds cache-only in native-cloudstage: no local part runs it, and
// a release's publishing job builds it for real.
test('hosted image jobs verify RDS first, retire build cache after their builds, export each cache scope once and build trusted without loading it',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/test.yml'),'utf8'));
  const required=workflow.jobs['local-integration'];
  assert.ok(required,'required local-integration job must exist');
  assert.equal(required.if,'always()');
  const imageJobs=Object.entries(workflow.jobs).filter(([,job])=>job.steps.some(step=>step.uses?.startsWith('docker/build-push-action@')));
  assert.deepEqual(imageJobs.map(([name])=>name).sort(),['native-cloudstage','native-reviewer']);
  for(const name of imageJobs.map(([name])=>name)) assert.ok(required.needs.includes(name),name+' must gate local-integration');
  const exporters={}, retirementRuns=new Set();
  let trusted, trustedJob;
  for(const [name,job] of imageJobs) {
    const steps=job.steps;
    const builds=steps.filter(step=>step.uses?.startsWith('docker/build-push-action@'));
    const checks=steps.filter(step=>step.run?.includes('node scripts/check-rds-ca.mjs'));
    assert.equal(checks.length,1,name);
    const check=checks[0];
    assert.equal(check.if,undefined);
    assert.equal(check['continue-on-error'],undefined);
    assert.ok(check['timeout-minutes']<=2);
    assert.equal(check.run,'timeout -k 5s 45s node scripts/check-rds-ca.mjs');
    assert.ok(builds.every(build=>steps.indexOf(check)<steps.indexOf(build)),'fresh verification must precede every image build');
    const builder=steps.find(step=>step.uses?.startsWith('docker/setup-buildx-action@'));
    const codex=builds.find(step=>step.with.tags==='${{ env.MAR_NORMALIZATION_IMAGE }}');
    // Targets share the build and runtime stages: later builds reuse the
    // builder cache, which is reclaimed once after the last build.
    const retirements=steps.filter(step=>step.run?.includes('docker buildx prune'));
    assert.equal(retirements.length,1,name);
    const retirement=retirements[0];
    assert.equal(steps.indexOf(retirement),steps.indexOf(builds.at(-1))+1);
    assert.deepEqual(retirement.env,{QUALIFICATION_BUILDER:'${{ steps.'+builder.id+'.outputs.name }}'});
    assert.ok(retirement['timeout-minutes']<=5);
    retirementRuns.add(retirement.run);
    for(const build of builds) {
      assert.equal(build['continue-on-error'],undefined);
      assert.equal(build.if,undefined);
      assert.equal(build.uses,codex.uses);
      for(const key of ['context','file','platforms']) assert.equal(build.with[key],codex.with[key]);
      const cacheScope=(build.with['cache-from'].match(/scope=qualification-([a-z-]+)/) ?? [])[1];
      if(build.with.target!=='trusted') {
        assert.equal(build.with.target,'runtime-base');
        assert.equal(build.with.load,true);
        assert.equal(build.with.outputs,undefined,'a loaded build sets no separate outputs');
      }
      assert.equal(build.with['no-cache'],undefined,'global cache bypass is not required');
      assert.equal(build.with['no-cache-filters'],undefined,'all builds retain caching');
      assert.ok(build.with['cache-from'].includes('type=gha,scope=qualification-'+cacheScope));
      if(build.with['cache-to']) {
        assert.equal(exporters[cacheScope],undefined,'one job exports each cache scope');
        exporters[cacheScope]=build.with['cache-to'];
      }
      if(build.with.target==='trusted') { trusted=build;trustedJob=job; }
    }
    const prepare=steps.findIndex(step=>step.run?.includes('internal-native prepare-local'));
    assert.ok(steps.indexOf(retirement)<prepare,'preparation follows every build and the cache retirement');
    const consumer=steps.find(step=>step.run?.includes('node scripts/qualify.mjs local --part '+name));
    assert.ok(steps.indexOf(consumer)>prepare);
  }
  assert.equal(retirementRuns.size,1,'image jobs share one retirement command');
  assert.deepEqual(Object.keys(exporters).sort(),['antigravity','codex','grok','muse','trusted']);
  for(const target of Object.keys(exporters)) assert.equal(exporters[target],exporters.codex.replaceAll('qualification-codex','qualification-'+target));
  assert.equal(trustedJob,workflow.jobs['native-cloudstage']);
  assert.equal(trusted.with.outputs,'type=cacheonly');
  for(const key of ['load','tags']) assert.equal(trusted.with[key],undefined,key);
  assert.deepEqual(trusted.with['cache-from'].trim().split('\n'),['type=gha,scope=qualification-trusted','type=gha,scope=qualification-codex']);
});

// Each qualify.mjs part runs in its own job, which local-integration requires.
test('hosted local-integration requires the plan and every planned qualification part job and combines their reports',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/test.yml'),'utf8'));
  const usage=spawnSync(process.execPath,[join(root,'scripts/qualify.mjs'),'unknown'],{encoding:'utf8'}).stderr;
  const parts=usage.match(/local \[--part ([^\]]+)\]/)[1].split('|');
  const partJobs=Object.entries(workflow.jobs).flatMap(([name,job])=>job.steps.flatMap(step=>[...(step.run ?? '').matchAll(/node scripts\/qualify\.mjs local --part (\S+)/g)].map(match=>({name,part:match[1]}))));
  assert.deepEqual(partJobs.map(({part})=>part).sort(),[...parts].sort(),'every part runs in exactly one job');
  for(const {name,part} of partJobs) {
    assert.equal(name,part,'a part job is named after its part');
    assert.equal(workflow.jobs[name].needs,'changes');
    assert.equal(workflow.jobs[name].if,"contains(fromJSON(needs.changes.outputs.parts), '"+part+"')",'a part job runs exactly when planned');
  }
  const plan=workflow.jobs.changes.steps.find(step=>step.id==='plan');
  assert.equal(workflow.jobs.changes.outputs.parts,'${{ steps.plan.outputs.parts }}');
  assert.ok(workflow.jobs.changes.steps[0].with['fetch-depth']===0,'planning needs the merge base');
  const required=workflow.jobs['local-integration'];
  assert.deepEqual([...required.needs].sort(),Object.keys(workflow.jobs).filter(name=>name!=='local-integration').sort());
  assert.equal(required.if,'always()');
  const combine=required.steps.find(step=>step.run?.includes('node scripts/qualify.mjs combine'));
  assert.equal(combine.env.BASE,'${{ needs.changes.outputs.base }}','combine recomputes the plan from the same base');
  assert.ok(required.steps.find(step=>step.uses?.startsWith('actions/checkout@')).with['fetch-depth']===0);
  assert.deepEqual(Object.keys(workflow.on),['push','workflow_call']);
  assert.deepEqual(workflow.on.push,{'branches-ignore':['main']},'branch pushes except main start Tests');
});

test('CLI freshness keeps the required PR context and runs on branch pushes except main',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/cli-upgrades.yml'),'utf8'));
  assert.deepEqual(workflow.on,{
    pull_request:{types:['opened','synchronize','reopened','labeled','unlabeled']},
    push:{'branches-ignore':['main']},
  });
  assert.equal(workflow.jobs['cli-upgrades'].name,"${{ github.event_name == 'pull_request' && 'CLI upgrades' || 'CLI upgrades (push)' }}");
});

// Runs the real gate step with the needs context GitHub would supply.
test('local-integration passes only when the plan and exactly the planned jobs succeed and the rest were skipped',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/test.yml'),'utf8'));
  const gate=workflow.jobs['local-integration'].steps[0];
  assert.equal(gate.env.NEEDS,'${{ toJSON(needs) }}');
  const parts=workflow.jobs['local-integration'].needs.filter(name=>name!=='changes');
  const run=(planned,results,changes='success')=>spawnSync('bash',['-e','-c',gate.run],{encoding:'utf8',env:{...process.env,NEEDS:JSON.stringify({
    changes:{result:changes,outputs:changes==='success' ? {parts:JSON.stringify(planned)} : {}},
    ...Object.fromEntries(parts.map(name=>[name,{result:results[name] ?? (planned.includes(name) ? 'success' : 'skipped'),outputs:{}}])),
  })}}).status;
  assert.equal(run(parts,{}),0,'every part planned and passed');
  assert.equal(run([],{}),0,'nothing planned and everything skipped');
  assert.equal(run(['website','browser'],{}),0,'planned parts passed and the rest skipped');
  assert.equal(run(['website','browser'],{browser:'skipped'}),1,'a planned part was skipped');
  assert.equal(run(['website','browser'],{browser:'failure'}),1,'a planned part failed');
  assert.equal(run(['website','browser'],{browser:'cancelled'}),1,'a planned part was cancelled');
  assert.equal(run(['website'],{go:'success'}),1,'an unplanned part ran');
  assert.equal(run([],{},'failure'),1,'the plan failed');
});

// The capture runs its real script against a Docker daemon and kernel log that
// fail, as on a wedged runner, and must still exit zero before the upload.
test('service log capture after a failure runs only once services started and survives Docker failures',()=>{
  const yaml=createRequire(join(root,'infrastructure/package.json'))('js-yaml');
  const workflow=yaml.load(readFileSync(join(root,'.github/workflows/test.yml'),'utf8'));
  const name='Record qualification service logs after a failure';
  const captures=Object.entries(workflow.jobs).flatMap(([job,{steps}])=>steps.filter(step=>step.name===name).map(step=>({job,step})));
  assert.deepEqual(captures.map(({job})=>job).sort(),['browser','go','lifecycle-normalize','native-cloudstage','native-reviewer','website'],'every service-backed part captures');
  const {step}=captures[0];
  assert.equal(step.if,'failure()');
  assert.equal(step['continue-on-error'],true);
  for(const {job,step:other} of captures) {
    assert.equal(other.run,step.run,job+' runs the shared capture');
    const steps=workflow.jobs[job].steps;
    assert.ok(steps.indexOf(other)<steps.findIndex(s=>s.name==='Retain qualification part reports and logs'),'capture precedes the upload');
  }
  const work=mkdtempSync(join(scratch,'service-log-capture-test-'));
  const bin=join(work,'bin'), calls=join(work,'calls');
  mkdirSync(bin);
  for(const tool of ['docker','sudo']) writeFileSync(join(bin,tool),'#!/bin/sh\necho "'+tool+' $*" >> "'+calls+'"\necho "'+tool+' unavailable" >&2\nexit 7\n',{mode:0o755});
  const capture=cwd=>spawnSync('bash',['--noprofile','--norc','-eo','pipefail','-c',step.run],{cwd,encoding:'utf8',env:{...process.env,RUNNER_TEMP:cwd,PATH:bin+':'+process.env.PATH}});
  const unstarted=join(work,'unstarted');
  mkdirSync(join(unstarted,'qualification-abc123'),{recursive:true});
  let result=capture(unstarted);
  assert.equal(result.status,0,result.stderr);
  assert.equal(existsSync(calls),false,'no Docker command runs when services never started');
  assert.equal(existsSync(join(unstarted,'qualification-services')),false);
  const started=join(work,'started');
  mkdirSync(join(started,'qualification-abc123'),{recursive:true});
  writeFileSync(join(started,'qualification-abc123/services.log'),'');
  result=capture(started);
  assert.equal(result.status,0,result.stderr);
  const logs=join(started,'qualification-services');
  const state=readFileSync(join(logs,'state.log'),'utf8');
  for(const failure of ['dmesg failed: 7','docker compose ps failed: 7','docker stats failed: 7']) assert.match(state,new RegExp(failure));
  assert.match(readFileSync(join(logs,'compose.log'),'utf8'),/docker compose logs failed: 7/);
  assert.deepEqual(readFileSync(calls,'utf8').trim().split('\n').map(line=>line.split(' ').slice(0,3).join(' ')),
    ['sudo -n dmesg','docker compose -p','docker stats --no-stream','docker compose -p']);
  for(const command of step.run.split('\n').filter(line=>/\b(docker|dmesg)\b/.test(line) && !line.trim().startsWith('if '))) {
    assert.match(command,/timeout -k \S+ \S+ (sudo -n )?(docker|dmesg)/,'every Docker and kernel-log command is bounded: '+command.trim());
  }
});

test('empty RUNNER_TEMP and MAR_QUALIFICATION_ARTIFACT_ROOT fall back to os.tmpdir rather than cwd',()=>{
  const f=fixture();
  const fallbackTmp=mkdtempSync(join(scratch,'empty-env-images-tmpdir-'));
  const consumer=join(f.repo,'consumer-empty-env.mjs');
  writeFileSync(consumer,'');
  const result=spawnSync(process.execPath,[f.script,'--targets','grok','--',process.execPath,consumer],{
    cwd:f.repo,
    env:{...f.env,TMPDIR:fallbackTmp,RUNNER_TEMP:'',MAR_QUALIFICATION_ARTIFACT_ROOT:''},
    encoding:'utf8',
    timeout:120000,
  });
  assert.equal(result.status,0,result.stderr);
  const {directory}=evidence(result);
  assert.ok(directory.startsWith(fallbackTmp+'/'),'empty overrides must write to TMPDIR, not cwd');
  assert.equal(readdirSync(f.repo).some(name=>name.startsWith('qualification-images-')),false);
});
