// Candidate qualification, independent of tags/releases. Invoked suites fail
// on missing prerequisites. Never delete services, evidence, or developer data.
// report.json names why a run failed in failure.reason: missing_prerequisite,
// step_failed, spawn_error, candidate_unidentified, candidate_changed, or
// internal_error for an unexpected script fault.
import { spawnSync } from 'node:child_process';
import { closeSync, mkdirSync, mkdtempSync, openSync, readFileSync, writeFileSync } from 'node:fs';
import { resolve, join } from 'node:path';
import { createHash } from 'node:crypto';

const root=resolve(import.meta.dirname,'..');
class QualificationError extends Error {
  constructor(reason,message) { super(message); this.reason=reason; }
}
const fail=(reason,message)=>{ throw new QualificationError(reason,message); };
function candidateHash() {
  const files=spawnSync('git',['ls-files','-z','--cached','--others','--exclude-standard'],{cwd:root,encoding:'utf8'});
  if(files.status!==0) fail('candidate_unidentified','Cannot identify candidate files');
  const hash=createHash('sha256');
  for(const file of [...new Set(files.stdout.split('\0').filter(Boolean))].sort()) {
    if(!/^(config\/|docs\/redistribution\/|browser-tests\/|website\/|cmd\/|internal\/|schemas\/|docker\/|infrastructure\/|scripts\/|fixtures\/|compose|go\.|\.github\/)/.test(file)) continue;
    hash.update(file+'\0');
    try { hash.update('present\0').update(readFileSync(join(root,file))); }
    catch(error) {
      if(error.code!=='ENOENT') throw error;
      // Unstaged tracked deletions remain in git ls-files --cached.
      hash.update('deleted\0');
    }
  }
  return hash.digest('hex');
}
if(process.argv[2]==='candidate') {
  try { console.log(candidateHash()); }
  catch(error) {
    if(!(error instanceof QualificationError)) throw error;
    console.error(error.reason+': '+error.message);
    process.exit(1);
  }
  process.exit(0);
}
const mode=process.argv[2];
if(!['local','native-corpus','native-containers','native-e2e'].includes(mode)) {
  console.error('Usage: node scripts/qualify.mjs candidate|local|native-corpus|native-containers|native-e2e');
  process.exit(2);
}
mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
const directory=mkdtempSync(join(root,'.agent-layer/tmp/qualification-'));
const temporary=join(directory,'tmp');
mkdirSync(temporary,{mode:0o700});
const report={version:1,mode,started:new Date().toISOString(),status:'running',steps:[]};
if(mode==='native-corpus') report.selection={model:process.env.MAR_QUALIFICATION_MODEL,reasoning:process.env.MAR_QUALIFICATION_REASONING};
const reportFile=join(directory,'report.json');
const save=()=>writeFileSync(reportFile,JSON.stringify(report,null,2)+'\n',{mode:0o600});
save();
console.log('Qualification evidence: '+directory);
function requireEnv(...keys) {
  for(const key of keys) if(!process.env[key]) fail('missing_prerequisite','Missing '+key);
}
// Step output streams straight to its retained log, so no output size limit
// can truncate the evidence or fail the step.
function run(name,command,args,env={},inspect) {
  const start=Date.now();
  const log=join(directory,name+'.log');
  const fd=openSync(log,'w',0o600);
  let result;
  // Steps never inherit the opt-in live lifecycle test's AWS-mutating mode.
  const {MAR_LIFECYCLE_MODE,MAR_LIFECYCLE_EVIDENCE_DIR,...inherited}=process.env;
  console.error(name+': started');
  try { result=spawnSync(command,args,{cwd:root,env:{...inherited,TMPDIR:temporary,...env},stdio:['ignore',fd,fd]}); }
  finally { closeSync(fd); }
  const step={name,exit:result.status,signal:result.signal,elapsed_ms:Date.now()-start};
  if(result.error) step.error=result.error.code ?? result.error.name;
  console.error(name+': completed '+(!result.error && step.exit===0?'PASS':'FAIL')+' elapsed_ms='+step.elapsed_ms+' exit='+step.exit);
  if(inspect && !result.error) inspect(step,log);
  report.steps.push(step);
  const skipped=step.skipped?.length ? ' ('+step.skipped.length+' skipped)' : '';
  console.log(name+': '+(!result.error && result.status===0?'PASS':'FAIL')+skipped);
  save();
  if(result.error) fail('spawn_error',name+' could not be started ('+step.error+')');
  if(result.status!==0) fail('step_failed',name+' failed; inspect its retained log');
}
// A skipped test is not a pass; record each one from go test -json events.
function goSkips(step,log) {
  step.skipped=[];
  for(const line of readFileSync(log,'utf8').split('\n')) {
    if(!line.startsWith('{')) continue;
    let event;
    try { event=JSON.parse(line); } catch { continue; }
    if(event.Action==='skip' && event.Test) step.skipped.push({package:event.Package,test:event.Test});
  }
}
try {
  report.candidate=candidateHash();
  if(mode!=='local' && process.env.MAR_QUALIFICATION_SETTINGS) {
    let settings;
    try { settings=readFileSync(process.env.MAR_QUALIFICATION_SETTINGS); }
    catch(error) { fail('missing_prerequisite','MAR_QUALIFICATION_SETTINGS could not be read ('+(error.code ?? error.name)+')'); }
    report.settings_sha256=createHash('sha256').update(settings).digest('hex');
  }
  save();
  if(mode==='local') {
    run('services','docker',['compose','-p','mar-qualification','-f','compose.qualification.yaml','up','-d','--wait']);
    run('go','go',['test','-race','-json','./...','-count=1'],{
      MAR_SERVICE_QUALIFICATION:'1',MAR_QUALIFICATION_S3_ENDPOINT:'http://127.0.0.1:14566',
      MAR_QUALIFICATION_DYNAMODB_ENDPOINT:'http://127.0.0.1:14566',
      MAR_DATABASE_URL:'postgres://mar:mar@127.0.0.1:15433/mar_qualification?sslmode=disable',
      MAR_NATIVE_QUALIFICATION:'0',MAR_NATIVE_E2E:'0',MAR_NATIVE_CONTAINERS:'0',
    },goSkips);
    run('dashboard-build','node',['website/scripts/build-dashboard.mjs','--check']);
    // Reuse the qualification database; the ordinary website command skips
    // this public integration boundary when no disposable endpoint is set.
    run('website','npm',['test','--prefix','website'],{
      MAR_TEST_DYNAMODB_ENDPOINT:'http://127.0.0.1:14566',
    });
    run('vet','go',['vet','./...']);
    // The opt-in live lifecycle test is excluded from default builds.
    run('vet-live','go',['vet','-tags','live','./internal/install']);
    run('diagnostics','node',['--test','scripts/review-diagnostics.test.mjs','scripts/qualify.test.mjs','scripts/qualify-images.test.mjs','scripts/check-cli-upgrades.test.mjs','scripts/package-release.test.mjs','scripts/public-release.test.mjs']);
    run('management-browser','npm',['test','--prefix','browser-tests']);
  } else if(mode==='native-corpus') {
    requireEnv('MAR_QUALIFICATION_MODEL','MAR_QUALIFICATION_REASONING','MAR_QUALIFICATION_AUTH');
    run('native-corpus','go',['test','./internal/normalize','-run','^TestNativePR24Qualification$','-count=1','-v','-timeout=12m'],{MAR_NATIVE_QUALIFICATION:'1'});
  } else if(mode==='native-containers') {
    requireEnv('MAR_QUALIFICATION_SETTINGS','MAR_CLAUDE_SETUP_TOKEN_FILE');
    run('native-containers','go',['test','./internal/demo','-run','^TestNativeContainerQualification$','-count=1','-v','-timeout=45m'],{MAR_NATIVE_CONTAINERS:'1'});
  } else {
    requireEnv('MAR_QUALIFICATION_REPOSITORY','MAR_QUALIFICATION_PR','MAR_QUALIFICATION_SETTINGS','MAR_CLAUDE_SETUP_TOKEN_FILE');
    run('services','docker',['compose','-p','mar-qualification','-f','compose.qualification.yaml','up','-d','--wait']);
    run('native-e2e','go',['test','./internal/reviewpr','-run','^TestNativeEndToEndQualification$','-count=1','-v','-timeout=45m'],{
      MAR_NATIVE_E2E:'1',MAR_DATABASE_URL:'postgres://mar:mar@127.0.0.1:15433/mar_qualification?sslmode=disable',
    });
  }
  if(candidateHash()!==report.candidate) fail('candidate_changed','Candidate changed during qualification; this is not final-candidate evidence');
  report.status='passed';
} catch(error) {
  report.status='failed';
  report.failure={reason:error instanceof QualificationError ? error.reason : 'internal_error',message:error.message};
  console.error(error.message);
  process.exitCode=1;
} finally {
  report.completed=new Date().toISOString();save();
}
