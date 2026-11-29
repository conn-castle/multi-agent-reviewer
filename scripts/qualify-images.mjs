// Own local candidate builds and their foreground consumers together. CI and
// callers of qualify.mjs may still supply externally owned images separately.
import {spawn} from 'node:child_process';
import {closeSync, fchmodSync, fstatSync, lstatSync, mkdirSync, mkdtempSync, openSync, readFileSync, readSync, renameSync, unlinkSync, writeFileSync, writeSync} from 'node:fs';
import {join, resolve} from 'node:path';
import {createHash, randomUUID} from 'node:crypto';
import {constants, tmpdir} from 'node:os';
import {constants as fileConstants} from 'node:fs';
import {setTimeout as delay} from 'node:timers/promises';

const root=resolve(import.meta.dirname,'..');
const variables={codex:'MAR_NORMALIZATION_IMAGE',grok:'MAR_GROK_IMAGE',antigravity:'MAR_ANTIGRAVITY_IMAGE',muse:'MAR_MUSE_IMAGE',
  trusted:'MAR_TRUSTED_IMAGE',claude:'MAR_CLAUDE_IMAGE',management:'MAR_MANAGEMENT_IMAGE',webhook:'MAR_WEBHOOK_IMAGE','review-status':'MAR_REVIEW_STATUS_IMAGE'};
const args=process.argv.slice(2);
let targets=['trusted','codex','claude','grok','antigravity','muse'];
if(args[0]==='--targets') { args.shift(); targets=(args.shift() ?? '').split(','); }
if(args.length && args[0]!=='--' || targets.some(target=>!Object.hasOwn(variables,target)) || new Set(targets).size!==targets.length) {
  console.error('Usage: node scripts/qualify-images.mjs [--targets target,...] [-- COMMAND [ARG...]]');
  process.exit(2);
}
if(args[0]==='--') args.shift();
if(!args.length) args.push(process.execPath,join(root,'scripts/qualify.mjs'),'local');
const artifactRoot=resolve(process.env.MAR_QUALIFICATION_ARTIFACT_ROOT || process.env.RUNNER_TEMP || tmpdir());
mkdirSync(artifactRoot,{recursive:true});
const directory=mkdtempSync(join(artifactRoot,'qualification-images-'));
const temporary=join(directory,'tmp');
mkdirSync(temporary,{mode:0o700});
const inherited={...process.env,TMPDIR:temporary};
const owner=randomUUID();
const ownerLabel='org.conn-castle.mar.qualification-run';
const report={version:1,owner,status:'running',started:new Date().toISOString(),images:[],bases:[],inputs:[],steps:[],cleanup:[]};
const inputDirectory=lstatSync(directory,{bigint:true});
const save=()=>{
  writeFileSync(join(directory,'report.json.tmp'),JSON.stringify(report,null,2)+'\n',{mode:0o600});
  renameSync(join(directory,'report.json.tmp'),join(directory,'report.json'));
};
save();
console.log('Image qualification evidence: '+directory);
let active, interrupted, cleaning=false, unsafe=false;
for(const [signal,code] of [['SIGINT',130],['SIGTERM',143],['SIGHUP',129]]) {
  process.on(signal,()=>{
    interrupted ??= {signal,code};
    if(active && !cleaning) active.stop(signal);
  });
}
const groupExists=pid=>{
  try { process.kill(-pid,0); return true; }
  catch(error) { if(error.code==='ESRCH') return false; throw error; }
};
function signalGroup(pid,signal) {
  try { process.kill(-pid,signal); } catch(error) { if(error.code!=='ESRCH') throw error; }
}
function failure(message,code=1) { return Object.assign(new Error(message),{exitCode:code}); }

// Asynchronous children allow signal handlers to forward interruption to the
// entire foreground process group, then await it before considering retirement.
async function run(name,command,argv,{env=inherited,capture=false,allowFailure=false,timeout=60000,outputFd}={}) {
  if(interrupted && !cleaning) throw failure('Interrupted by '+interrupted.signal,interrupted.code);
  const log=join(directory,String(report.steps.length).padStart(3,'0')+'-'+name+'.log');
  const fd=openSync(log,'w',0o600);
  let child, timer, killTimer, timedOut=false, output='', outputError;
  const start=Date.now();
  const result=await new Promise(resolveResult=>{
    child=spawn(command,argv,{cwd:root,env,detached:true,stdio:['ignore',capture?'pipe':(outputFd ?? fd),fd]});
    active={stop(signal) {
      if(!child.pid) return;
      signalGroup(child.pid,signal);
      killTimer ??= setTimeout(()=>signalGroup(child.pid,'SIGKILL'),10000);
    }};
    child.stdout?.on('data',data=>{
      output+=data;
      try { writeSync(fd,data); }
      catch(error) { outputError ??= error.code ?? error.name; }
    });
    timer=setTimeout(()=>{
      timedOut=true;
      active.stop('SIGTERM');
    },timeout);
    child.once('error',error=>resolveResult({exit:null,error:error.code}));
    child.once('close',(exit,signal)=>resolveResult({exit,signal}));
  });
  clearTimeout(timer); clearTimeout(killTimer); closeSync(fd); active=undefined;
  if(outputError) result.error='capture_log_write_failed_'+outputError;
  // A command returning with background children has not finished its consumers.
  // Stop only this command's group, and fail closed if termination is unproven.
  if(child.pid && groupExists(child.pid)) {
    signalGroup(child.pid,'SIGTERM');
    for(let n=0;n<50 && groupExists(child.pid);n++) await delay(100);
    if(groupExists(child.pid)) signalGroup(child.pid,'SIGKILL');
    for(let n=0;n<20 && groupExists(child.pid);n++) await delay(100);
    if(groupExists(child.pid)) unsafe=true;
    result.error='background_children';
  }
  const commandExit=interrupted?.code ?? (result.exit || (result.signal ? 128+constants.signals[result.signal] : 1));
  report.steps.push({name,log,elapsed_ms:Date.now()-start,...result,timed_out:timedOut});
  try { save(); }
  catch(error) { throw failure('Cannot save '+name+' evidence: '+error.message,commandExit); }
  if(timedOut || interrupted && !cleaning || !allowFailure && (result.exit!==0 || result.error)) {
    throw failure(name+' failed; inspect '+log,commandExit);
  }
  return {...result,output,log};
}
async function docker(name,argv,options) { return run(name,'docker',argv,options); }
async function inspect(kind,ref) {
  const result=await docker('inspect-'+kind,[kind,'inspect',ref],{capture:true,allowFailure:true});
  if(result.exit===0 && !result.error) return JSON.parse(result.output)[0];
  // An absent reference is different from an unavailable daemon or client.
  if(result.exit!==null && /No such (image|container|object):/i.test(readFileSync(result.log,'utf8'))) return null;
  throw failure('Cannot inspect '+ref+'; inspect '+result.log);
}
let extraction;
let exitCode=0;
try {
  const env={...inherited,MAR_QUALIFICATION_IMAGES_REPORT:join(directory,'report.json')};
  if(targets.includes('trusted')) await run('verify-rds-ca',process.execPath,[join(root,'scripts/check-rds-ca.mjs')],{timeout:45000});
  const worker=join(directory,'worker');
  await run('build-worker','go',['build','-trimpath','-buildvcs=false','-o',worker,'./cmd/browser-install'],{env:{...inherited,CGO_ENABLED:'0',GOOS:'linux',GOARCH:'amd64'},timeout:240000});
  for(const target of targets) {
    const reference='mar-qualification-'+owner+':'+target;
    if(await inspect('image',reference)) throw failure('Refusing preexisting reference '+reference);
    // Register before starting the build: export may succeed even if the client
    // fails before returning or writing its iidfile.
    const image={target,reference}; report.images.push(image); save();
    const iidfile=join(directory,target+'.iid');
    const stage=['codex','claude','grok','antigravity','muse'].includes(target)?'runtime-base':target;
    await docker('build-'+target,['build','--platform','linux/amd64','--target',stage,'--tag',reference,
      '--label',ownerLabel+'='+owner,'--iidfile',iidfile,'--file','docker/Dockerfile','.'],{timeout:30*60*1000});
    const built=await inspect('image',reference);
    if(!built || built.Config.Labels?.[ownerLabel]!==owner || built.Id!==readFileSync(iidfile,'utf8').trim()) {
      throw failure('Build identity could not be verified for '+reference);
    }
    image.id=built.Id; save();
    // The exact worker assembles the runnable runtime from this exact base.
    // Its report distinguishes manifest/config identities across Docker load.
    if(['codex','claude','antigravity','grok','muse'].includes(target)) {
      const runtime={target,reference:reference+'-runtime'};
      report.bases.push({...image});image.reference=runtime.reference;delete image.id;save();
      const identityFile=join(directory,target+'-runtime.json');
      await run('prepare-'+target,worker,['internal-native','prepare-local','--base',reference,'--target',target,'--tag',runtime.reference,'--out',identityFile],{timeout:10*60*1000});
      const prepared=await inspect('image',runtime.reference);
      const identity=JSON.parse(readFileSync(identityFile,'utf8'));
      if(!prepared || prepared.Id!==identity.local_id || prepared.Config.Labels?.[ownerLabel]!==owner)throw failure('Prepared runtime identity mismatch');
      image.reference=runtime.reference;image.id=prepared.Id;image.runtime_identity=identity;
      env[variables[target]]=image.id;save();
    } else env[variables[target]]=image.id;
  }
  for(const [target,source,variable] of [
    ['codex','/opt/providers/codex/vendor/bin/codex','MAR_CODEX_REVIEW_NATIVE_BINARY'],
    ['muse','/opt/providers/muse/muse','MAR_MUSE_BINARY'],
  ]) {
    const image=report.images.find(image=>image.target===target);
    if(!image) continue;
    extraction={name:'mar-qualification-'+owner+'-extract-'+target,image:image.id};
    await docker('extract-create',['create','--name',extraction.name,'--label',ownerLabel+'='+owner,image.id],{capture:true});
    const destination=join(directory,target);
    // Reserve a new inode before Docker writes, so even a partial extraction
    // can be identified without claiming an existing or substituted file.
    const fd=openSync(destination,fileConstants.O_CREAT|fileConstants.O_EXCL|fileConstants.O_RDWR|fileConstants.O_NOFOLLOW,0o600);
    const created=fstatSync(fd,{bigint:true});
    const input={target,path:destination,image:image.id,source,complete:false,created:{dev:String(created.dev),ino:String(created.ino),uid:String(created.uid)}};
    report.inputs.push(input);
    let recordingError;
    try {
      save();
      // Stream through tar to our exclusive descriptor: docker cp's ordinary
      // path extraction may replace an existing inode. No archive is retained.
      await run('extract-copy','bash',['-o','pipefail','-c','docker cp "$1" - | tar -xOf -','mar-extract',extraction.name+':'+source],{outputFd:fd,timeout:10*60*1000});
      fchmodSync(fd,0o700);
      input.complete=true;
    } finally {
      // Never replace an extraction failure with an evidence/close failure.
      try {
        if(unsafe) throw failure('Extraction process termination unconfirmed');
        input.fingerprint=inputFingerprint(fd);
        if(input.fingerprint.identity.dev!==input.created.dev || input.fingerprint.identity.ino!==input.created.ino ||
          JSON.stringify(inputIdentity(lstatSync(destination,{bigint:true})))!==JSON.stringify(input.fingerprint.identity)) {
          throw failure('Extracted input was replaced or changed during capture');
        }
      } catch(error) { recordingError=error; input.recording_error=error.message; }
      try { closeSync(fd); }
      catch(error) { recordingError ??= error; input.recording_error ??= error.message; }
    }
    if(recordingError) throw recordingError;
    save();
    await retireExtraction();
    env[variable]=destination;
  }
  await run('consumers',args[0],args.slice(1),{env,timeout:60*60*1000});
} catch(error) {
  exitCode=error.exitCode ?? 1;
  report.failure=error.message;
  console.error(error.message);
} finally {
  cleaning=true;
  if(extraction) {
    try { await retireExtraction(); }
    catch(error) { report.cleanup.push({container:extraction.name,error:error.message}); }
  }
  for(const input of report.inputs) {
    const outcome={input:input.path};
    try {
      if(unsafe) throw failure('Foreground process-group termination unconfirmed; preserving input');
      const parent=lstatSync(directory,{bigint:true});
      if(!parent.isDirectory() || parent.dev!==inputDirectory.dev || parent.ino!==inputDirectory.ino || parent.uid!==inputDirectory.uid || parent.mode!==inputDirectory.mode) throw failure('Input directory changed; preserving input');
      let current;
      try { current=lstatSync(input.path,{bigint:true}); }
      catch(error) { if(error.code!=='ENOENT') throw error; outcome.status='absent'; continue; }
      if(input.recording_error || !input.fingerprint || !current.isFile() ||
        JSON.stringify(inputIdentity(current))!==JSON.stringify(input.fingerprint.identity)) throw failure('Input changed or ownership unconfirmed; preserving '+input.path);
      const fd=openSync(input.path,fileConstants.O_RDONLY|fileConstants.O_NOFOLLOW|fileConstants.O_NONBLOCK);
      let verified;
      try { verified=inputFingerprint(fd); } finally { closeSync(fd); }
      if(JSON.stringify(verified)!==JSON.stringify(input.fingerprint)) throw failure('Input changed; preserving '+input.path);
      // fuser also catches visible same-user consumers outside the group.
      // Exit 1 with no diagnostics means unused; missing/failed inspection is
      // never treated as permission to delete. Do not kill external consumers.
      const use=await run('input-users','fuser',['-I',input.path],{capture:true,allowFailure:true});
      if(use.exit!==1 || use.error || use.output.trim() || readFileSync(use.log,'utf8').trim()) throw failure('Input in use or inspection unconfirmed; preserving '+input.path+'; inspect '+use.log);
      if(JSON.stringify(inputIdentity(lstatSync(input.path,{bigint:true})))!==JSON.stringify(input.fingerprint.identity)) throw failure('Input changed; preserving '+input.path);
      unlinkSync(input.path);
      outcome.status='removed';
    } catch(error) { outcome.error=error.message; }
    finally {
      report.cleanup.push(outcome);
      try { save(); } catch(error) { outcome.error ??= 'Cannot save input cleanup evidence: '+error.message; }
    }
  }
  for(const image of [...report.images,...report.bases]) {
    const outcome={reference:image.reference};
    try {
      if(unsafe) throw failure('Foreground process-group termination unconfirmed; preserving image');
      const current=await inspect('image',image.reference);
      if(!current) { outcome.status='absent'; continue; }
      if(current.Config.Labels?.[ownerLabel]!==owner || image.id && current.Id!==image.id) {
        throw failure('Reference changed; preserving '+image.reference);
      }
      image.id ??= current.Id; save();
      // Never remove a container or retire an image with remaining consumers,
      // including stopped containers or consumers launched outside our group.
      const consumers=await docker('remaining-consumers',['container','ls','--all','--quiet','--filter','ancestor='+image.id],{capture:true});
      if(consumers.output.trim()) throw failure('Containers still use '+image.reference+'; preserving image');
      // Recheck directly before the non-forced native operation. Raw Docker
      // alias mutations must not race this check/removal (no Docker CAS API).
      const verified=await inspect('image',image.reference);
      if(!verified || verified.Id!==image.id) throw failure('Reference changed; preserving '+image.reference);
      await docker('remove-image',['image','rm','--no-prune',image.reference]);
      if(await inspect('image',image.reference)) throw failure('Reference still present after removal: '+image.reference);
      outcome.status='removed';
    } catch(error) { outcome.error=error.message; }
    finally {
      report.cleanup.push(outcome);
      try { save(); }
      catch(error) { outcome.error ??= 'Cannot save cleanup evidence: '+error.message; }
    }
  }
  const errors=report.cleanup.filter(item=>item.error);
  for(const item of errors) console.error('Cleanup failed: '+item.error);
  exitCode=exitCode || interrupted?.code || (errors.length ? 1 : 0);
  report.status=exitCode ? 'failed' : 'passed';
  report.exit_code=exitCode;
  if(interrupted) report.interrupted=interrupted.signal;
  report.completed=new Date().toISOString();
  process.exitCode=exitCode;
  try { save(); }
  catch(error) {
    console.error('Cannot save final image qualification evidence: '+error.message);
    process.exitCode ||= 1;
  }
}
async function retireExtraction() {
  const container=await inspect('container',extraction.name);
  if(container) {
    if(container.Config.Labels?.[ownerLabel]!==owner || container.Image!==extraction.image) throw failure('Extraction container changed; preserving '+extraction.name);
    await docker('extract-remove',['container','rm',container.Id]);
    if(await inspect('container',extraction.name)) throw failure('Extraction container removal unconfirmed');
  }
  extraction=undefined;
}

function inputIdentity(stat) {
  return Object.fromEntries(['dev','ino','uid','mode','nlink','size','mtimeNs','ctimeNs'].map(key=>[key,String(stat[key])]));
}
function inputFingerprint(fd) {
  const before=fstatSync(fd,{bigint:true});
  if(!before.isFile() || before.uid!==BigInt(process.getuid()) || before.nlink!==1n || before.size>BigInt(Number.MAX_SAFE_INTEGER)) throw failure('Input is not a private owned regular file');
  const hash=createHash('sha256'),buffer=Buffer.alloc(1024*1024);
  for(let position=0;position<Number(before.size);) {
    const count=readSync(fd,buffer,0,Math.min(buffer.length,Number(before.size)-position),position);
    if(!count) throw failure('Input truncated during hashing');
    hash.update(buffer.subarray(0,count)); position+=count;
  }
  const identity=inputIdentity(fstatSync(fd,{bigint:true}));
  if(JSON.stringify(identity)!==JSON.stringify(inputIdentity(before))) throw failure('Input changed during hashing');
  return {identity,sha256:hash.digest('hex')};
}
