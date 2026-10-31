import {test} from 'node:test';
import assert from 'node:assert/strict';
import {spawn, spawnSync} from 'node:child_process';
import {copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, statSync, writeFileSync} from 'node:fs';
import {createHash} from 'node:crypto';
import {join, resolve} from 'node:path';
import {setTimeout as delay} from 'node:timers/promises';

const root=resolve(import.meta.dirname,'..');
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
  const ref=option('--tag'),target=option('--target');
  if(process.env.FAIL_BUILD===target && !process.env.EXPORT_FAILED_BUILD) done(19);
  const [key,value]=option('--label').split('=');
  const image={Id:'sha256:'+createHash('sha256').update(ref).digest('hex'),Config:{Labels:{[key]:value}}};
  s.images[ref]=image;
  writeFileSync(option('--iidfile'),image.Id);
  if(process.env.HOLD_BUILD===target) {
    writeFileSync(file,JSON.stringify(s));writeFileSync(process.env.BUILD_READY,'ready');
    process.on('SIGTERM',()=>done(19));setInterval(()=>{},1000);
  } else done(process.env.FAIL_BUILD===target?19:0);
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
  mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
  const repo=mkdtempSync(join(root,'.agent-layer/tmp/qualification-input-test-'));
  mkdirSync(join(repo,'scripts')); mkdirSync(join(repo,'docker')); mkdirSync(join(repo,'bin'));
  copyFileSync(join(root,'scripts/qualify-images.mjs'),join(repo,'scripts/qualify-images.mjs'));
  // No downloads, service ports, native accounts or shared image inputs.
  writeFileSync(join(repo,'docker/Dockerfile'),`FROM scratch AS grok
COPY data.txt /fixture.txt
COPY fixture.txt /opt/providers/codex/vendor/bin/codex
COPY fixture.txt /opt/providers/muse/muse
CMD ["/unused"]
FROM grok AS codex
FROM grok AS antigravity
FROM grok AS muse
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
  const env={...process.env,FAKE_DOCKER_STATE:state,PATH:join(repo,'bin')+':'+process.env.PATH};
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
import {writeFileSync} from 'node:fs';
if(process.argv[2]!=='local') throw Error('wrong qualification mode');
if(!process.env.TMPDIR?.startsWith(process.cwd()+'/')) throw Error('scratch must stay in this checkout');
for(const key of ['MAR_NORMALIZATION_IMAGE','MAR_GROK_IMAGE','MAR_ANTIGRAVITY_IMAGE','MAR_MUSE_IMAGE']) {
  if(!process.env[key]?.startsWith('sha256:')) throw Error('missing candidate '+key);
}
writeFileSync('qualified','done');
`);
  const result=spawnSync(process.execPath,[f.script],{cwd:f.repo,env:f.env,encoding:'utf8',timeout:120000});
  assert.equal(result.status,0,result.stderr);
  const {report}=evidence(result);
  assert.ok(existsSync(join(f.repo,'qualified')));
  assert.equal(report.images.length,4);
  assert.ok(report.cleanup.every(item=>item.status==='removed'));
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
        assert.ok(readdirSync(run.directory).every(name=>statSync(join(run.directory,name)).isDirectory() || !(statSync(join(run.directory,name)).mode & 0o111)),'native ordinary runs must retain no executable files');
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
      retire.push({reference:heldImage.reference,id:heldImage.id});
      const partial=invoke(f,'throw Error("must not run")',{targets:'grok,claude'}); // absent second target
      assert.notEqual(partial.result.status,0);
      assert.ok(partial.report.cleanup.every(item=>['removed','absent'].includes(item.status)));
      const failedConsumer=invoke(f,'process.exit(27)',{targets:'codex,muse'});
      assert.equal(failedConsumer.result.status,27,failedConsumer.result.stderr);
      assert.ok(failedConsumer.report.cleanup.every(item=>item.status==='removed'));
      assert.ok(failedConsumer.report.inputs.every(input=>!existsSync(input.path)));
      const incomplete=fixture(true);
      writeFileSync(join(incomplete.repo,'docker/Dockerfile'),`FROM scratch AS codex
COPY fixture.txt /opt/providers/codex/vendor/bin/codex
CMD ["/unused"]
FROM scratch AS muse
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
