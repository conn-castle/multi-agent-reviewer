// Candidate qualification, independent of tags/releases. Invoked suites fail
// on missing prerequisites. Never delete services, evidence, or developer data.
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { resolve, join } from 'node:path';
import { createHash } from 'node:crypto';

const mode=process.argv[2];
if(!['local','native-corpus','native-containers','native-e2e'].includes(mode)) {
  console.error('Usage: node scripts/qualify.mjs local|native-corpus|native-containers|native-e2e');
  process.exit(2);
}
const root=resolve(import.meta.dirname,'..');
mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
const directory=mkdtempSync(join(root,'.agent-layer/tmp/qualification-'));
const temporary=join(directory,'tmp');
mkdirSync(temporary,{mode:0o700});
function candidateHash() {
  const files=spawnSync('git',['ls-files','-z','--cached','--others','--exclude-standard'],{cwd:root,encoding:'utf8'});
  if(files.status!==0) throw Error('Cannot identify candidate files');
  const hash=createHash('sha256');
  for(const file of [...new Set(files.stdout.split('\0').filter(Boolean))].sort()) {
    if(!/^(cmd\/|internal\/|schemas\/|docker\/|infrastructure\/|scripts\/|fixtures\/|compose|go\.|\.github\/)/.test(file)) continue;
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
const report={version:1,mode,started:new Date().toISOString(),status:'running',steps:[]};
if(mode==='native-corpus') report.selection={model:process.env.MAR_QUALIFICATION_MODEL,reasoning:process.env.MAR_QUALIFICATION_REASONING};
const reportFile=join(directory,'report.json');
const save=()=>writeFileSync(reportFile,JSON.stringify(report,null,2)+'\n',{mode:0o600});
save();
console.log('Qualification evidence: '+directory);
function run(name,command,args,env={}) {
  const start=Date.now();
  const result=spawnSync(command,args,{cwd:root,env:{...process.env,TMPDIR:temporary,...env},encoding:'utf8',maxBuffer:32*1024*1024});
  writeFileSync(join(directory,name+'.log'),(result.stdout??'')+(result.stderr??''),{mode:0o600});
  report.steps.push({name,exit:result.status,signal:result.signal,elapsed_ms:Date.now()-start});
  console.log(name+': '+(result.status===0?'PASS':'FAIL'));
  save();
  if(result.error || result.status!==0) throw Error(name+' failed; inspect its retained log');
}
try {
  report.candidate=candidateHash();
  if(mode!=='local' && process.env.MAR_QUALIFICATION_SETTINGS) report.settings_sha256=createHash('sha256').update(readFileSync(process.env.MAR_QUALIFICATION_SETTINGS)).digest('hex');
  save();
  if(mode==='local') {
    run('services','docker',['compose','-p','mar-qualification','-f','compose.qualification.yaml','up','-d','--wait']);
    run('go','go',['test','-race','./...','-count=1'],{
      MAR_SERVICE_QUALIFICATION:'1',MAR_QUALIFICATION_S3_ENDPOINT:'http://127.0.0.1:14566',
      MAR_QUALIFICATION_DYNAMODB_ENDPOINT:'http://127.0.0.1:14566',
      MAR_DATABASE_URL:'postgres://mar:mar@127.0.0.1:15433/mar_qualification?sslmode=disable',
      MAR_NATIVE_QUALIFICATION:'0',MAR_NATIVE_E2E:'0',MAR_NATIVE_CONTAINERS:'0',
    });
    run('vet','go',['vet','./...']);
    run('diagnostics','node',['--test','scripts/review-diagnostics.test.mjs','scripts/qualify.test.mjs','scripts/check-cli-upgrades.test.mjs']);
  } else if(mode==='native-corpus') {
    for(const key of ['MAR_QUALIFICATION_MODEL','MAR_QUALIFICATION_REASONING','MAR_QUALIFICATION_AUTH']) {
      if(!process.env[key]) throw Error('Missing '+key);
    }
    run('native-corpus','go',['test','./internal/normalize','-run','^TestNativePR24Qualification$','-count=1','-v','-timeout=12m'],{MAR_NATIVE_QUALIFICATION:'1'});
  } else if(mode==='native-containers') {
    if(!process.env.MAR_QUALIFICATION_SETTINGS) throw Error('Missing MAR_QUALIFICATION_SETTINGS');
    if(!process.env.MAR_CLAUDE_SETUP_TOKEN_FILE) throw Error('Missing MAR_CLAUDE_SETUP_TOKEN_FILE');
    run('native-containers','go',['test','./internal/demo','-run','^TestNativeContainerQualification$','-count=1','-v','-timeout=45m'],{MAR_NATIVE_CONTAINERS:'1'});
  } else {
    for(const key of ['MAR_QUALIFICATION_REPOSITORY','MAR_QUALIFICATION_PR','MAR_QUALIFICATION_SETTINGS','MAR_CLAUDE_SETUP_TOKEN_FILE']) {
      if(!process.env[key]) throw Error('Missing '+key);
    }
    run('services','docker',['compose','-p','mar-qualification','-f','compose.qualification.yaml','up','-d','--wait']);
    run('native-e2e','go',['test','./internal/reviewpr','-run','^TestNativeEndToEndQualification$','-count=1','-v','-timeout=45m'],{
      MAR_NATIVE_E2E:'1',MAR_DATABASE_URL:'postgres://mar:mar@127.0.0.1:15433/mar_qualification?sslmode=disable',
    });
  }
  if(candidateHash()!==report.candidate) throw Error('Candidate changed during qualification; this is not final-candidate evidence');
  report.status='passed';
} catch(error) {
  report.status='failed';
  console.error(error.message);
  process.exitCode=1;
} finally {
  report.completed=new Date().toISOString();save();
}
