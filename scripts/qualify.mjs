// Candidate qualification, independent of tags/releases. Invoked suites fail
// on missing prerequisites. Never delete services, evidence, or developer data.
// report.json names why a run failed in failure.reason: missing_prerequisite,
// step_failed, spawn_error, candidate_unidentified, candidate_changed,
// incomplete_coverage, or internal_error for an unexpected script fault.
import { spawnSync } from 'node:child_process';
import { closeSync, mkdirSync, mkdtempSync, openSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, resolve, join } from 'node:path';
import { createHash } from 'node:crypto';

const root=resolve(import.meta.dirname,'..');
class QualificationError extends Error {
  constructor(reason,message) { super(message); this.reason=reason; }
}
const fail=(reason,message)=>{ throw new QualificationError(reason,message); };
// The candidate is its tracked files plus the untracked, non-ignored files
// inside a tracked top-level directory or reaching Go. Other untracked paths
// (root files, top-level directories holding no tracked file such as IDE state)
// and nested repositories are local state, not candidate content.
function candidateFiles() {
  const list=(...args)=>{
    const result=spawnSync('git',['ls-files','-z',...args],{cwd:root,encoding:'utf8'});
    if(result.error || result.status!==0) fail('candidate_unidentified','Cannot identify candidate files');
    return result.stdout.split('\0').filter(Boolean);
  };
  const tracked=list('--cached');
  // Untracked nested repositories are listed as directories.
  const others=list('--others','--exclude-standard').filter(file=>!file.endsWith('/'));
  const trees=new Set(tracked.filter(file=>file.includes('/')).map(file=>file.split('/')[0]));
  const reachesGo=goReach([...tracked,...others]);
  const untracked=others.filter(file=>trees.has(file.split('/')[0]) || reachesGo(file));
  return {all:[...new Set([...tracked,...untracked])].sort(),untracked};
}
// Hashes every candidate file the planner says can affect a part, so the
// identity covers exactly the inputs the planner selects parts for.
function candidateHash() {
  const listed=candidateFiles().all;
  const affects=partsAffected(listed);
  const hash=createHash('sha256');
  for(const file of listed) {
    if(!affects(file).length) continue;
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
// Hosted CI runs each part of local qualification on its own runner; plain
// `local` runs every part on one machine. Each Go package runs in exactly one
// part: `remaining` takes every package no other part names. `env` lists
// inputs a part must receive, so a hosted part cannot pass by skipping its
// native coverage. `combine` proves the parts' reports cover local exactly.
const localSteps=['services','go','dashboard-build','website','vet','diagnostics','management-browser'];
const parts={
  'native-cloudstage':{steps:['services','go'],go:['./internal/cloudstage'],env:['MAR_NORMALIZATION_IMAGE','MAR_CLAUDE_IMAGE','MAR_GROK_IMAGE','MAR_ANTIGRAVITY_IMAGE']},
  'native-reviewer':{steps:['services','go'],go:['./internal/reviewer'],env:['MAR_MUSE_BINARY','MAR_CODEX_REVIEW_NATIVE_BINARY']},
  'lifecycle-normalize':{steps:['services','go'],go:['./internal/lifecycle','./internal/normalize']},
  'go':{steps:['services','go','vet'],go:'remaining'},
  'website':{steps:['services','dashboard-build','website']},
  'scripts':{steps:['diagnostics']},
  // The lifecycle browser fixture uses the LocalStack DynamoDB endpoint.
  'browser':{steps:['services','management-browser']},
};
// Branch CI runs only the parts a change can affect; main and releases run
// every part. A changed path selects the parts of the first scope naming it,
// and a path no scope names selects every part. Go discovers packages and
// embedded files anywhere, so a Go file or module file, or any path in or below
// a directory holding a Go file, also selects every part. So does a change to this planner or
// the workflow running it, whatever scopes says. Go parts are never scoped:
// they run together so combine can prove the package partition.
const scopes=[
  // Documentation and agent configuration that no qualification step reads.
  {paths:/^(docs\/(?!redistribution\/)|\.agent-layer\/|[^/]+\.md$)/,parts:[]},
  {paths:/^(website\/|amplify\.yml$)/,parts:['website','browser']},
  {paths:/^browser-tests\//,parts:['browser']},
  {paths:/^infrastructure\//,parts:['scripts']},
];
const git=(...args)=>{
  const result=spawnSync('git',args,{cwd:root,encoding:'utf8'});
  if(result.error || result.status!==0) fail('candidate_unidentified','git '+args[0]+' failed: '+(result.stderr ?? '').trim());
  return result.stdout;
};
// Go discovers packages and embedded files anywhere: given the candidate's
// files, a path reaches Go when it is a Go or module file or lies in or below
// a directory holding a Go file.
function goReach(files) {
  const goDirs=new Set(files.filter(file=>file.endsWith('.go')).map(file=>dirname(file)));
  return path=>path.endsWith('.go') || /(^|\/)go\.(mod|sum|work|work\.sum)$/.test(path)
    || ['.',...path.split('/').slice(0,-1).map((_,i,dirs)=>dirs.slice(0,i+1).join('/'))].some(dir=>goDirs.has(dir));
}
// Returns the parts a change to a path can affect, given the candidate's files.
function partsAffected(files) {
  const reachesGo=goReach(files);
  const planner=['scripts/qualify.mjs','.github/workflows/test.yml'];
  const scope=path=>reachesGo(path) || planner.includes(path) ? undefined : scopes.find(candidate=>candidate.paths.test(path));
  return path=>scope(path)?.parts ?? Object.keys(parts);
}
// Compares the working tree, including untracked candidate files, with the
// merge base of BASE and HEAD. Renames count as a deletion and an addition.
function plan(base) {
  if(base===undefined) return {base:null,parts:Object.keys(parts),changes:[]};
  const mergeBase=git('merge-base',base,'HEAD').trim();
  const files=candidateFiles();
  const changed=[...new Set([
    ...git('diff','--no-renames','--name-only','-z',mergeBase).split('\0'),
    ...files.untracked,
  ].filter(Boolean))].sort();
  const affects=partsAffected(files.all);
  const changes=changed.map(path=>({path,parts:affects(path)}));
  const selected=new Set(changes.flatMap(change=>change.parts));
  return {base:mergeBase,parts:Object.keys(parts).filter(name=>selected.has(name)),changes};
}
const mode=process.argv[2];
const part=mode==='local' && process.argv[3]==='--part' ? process.argv[4] : undefined;
const baseArg=['plan','combine'].includes(mode) && process.argv[3]==='--base';
const base=baseArg ? process.argv[4] : undefined;
if(!['candidate','local','plan','combine','native-corpus','native-containers','native-e2e'].includes(mode) || process.argv[3]==='--part' && mode!=='combine' && !Object.hasOwn(parts,part ?? '') || baseArg && !base || mode==='plan' && process.argv.length!==(baseArg ? 5 : 3) || !['plan','combine'].includes(mode) && process.argv.length!==(part ? 5 : 3) || mode==='combine' && process.argv.length<4) {
  console.error('Usage: node scripts/qualify.mjs candidate|local [--part '+Object.keys(parts).join('|')+']|plan [--base REV]|combine [--base REV] REPORT...|native-corpus|native-containers|native-e2e');
  process.exit(2);
}
if(mode==='candidate') {
  try { console.log(candidateHash()); }
  catch(error) {
    if(!(error instanceof QualificationError)) throw error;
    console.error(error.reason+': '+error.message);
    process.exit(1);
  }
  process.exit(0);
}
if(mode==='plan') {
  try {
    const result=plan(base);
    for(const change of result.changes) console.error(change.path+': '+(change.parts.length ? change.parts.join(' ') : 'no parts'));
    console.log(JSON.stringify({base:result.base,parts:result.parts}));
  } catch(error) {
    if(!(error instanceof QualificationError)) throw error;
    console.error(error.reason+': '+error.message);
    process.exit(1);
  }
  process.exit(0);
}
mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
const directory=mkdtempSync(join(root,'.agent-layer/tmp/qualification-'));
const temporary=join(directory,'tmp');
mkdirSync(temporary,{mode:0o700});
const report={version:1,mode,started:new Date().toISOString(),status:'running',steps:[]};
if(part) report.part=part;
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
  console.error(name+': started');
  try { result=spawnSync(command,args,{cwd:root,env:{...process.env,TMPDIR:temporary,...env},stdio:['ignore',fd,fd]}); }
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
  if(step.coverage_error) fail('incomplete_coverage',name+': '+step.coverage_error);
}
// A skipped test is not a pass; record each one from go test -json events.
// Package-level terminal events prove which packages actually finished.
function goSkips(step,log) {
  step.skipped=[];
  const completed=new Set();
  for(const line of readFileSync(log,'utf8').split('\n')) {
    if(!line.startsWith('{')) continue;
    let event;
    try { event=JSON.parse(line); } catch { continue; }
    if(event.Action==='skip' && event.Test) step.skipped.push({package:event.Package,test:event.Test});
    if(['pass','fail','skip'].includes(event.Action) && !event.Test && event.Package) completed.add(event.Package);
  }
  step.completed_packages=[...completed].sort();
}
function goList(patterns) {
  const result=spawnSync('go',['list',...patterns],{cwd:root,encoding:'utf8',env:{...process.env,TMPDIR:temporary}});
  if(result.error) fail('spawn_error','go list could not be started ('+(result.error.code ?? result.error.name)+')');
  if(result.status!==0) fail('step_failed','go list '+patterns.join(' ')+' failed: '+result.stderr.trim());
  return result.stdout.split('\n').filter(Boolean).sort();
}
// Every package must finish exactly as listed; the remaining part retains the
// complete package list so combine can prove the parts partition it.
function goCoverage(packages) {
  return (step,log)=>{
    goSkips(step,log);
    step.packages=packages;
    if(step.exit===0 && JSON.stringify(step.completed_packages)!==JSON.stringify(packages)) step.coverage_error='packages without a terminal go test event';
  };
}
// Reads part reports by path. Every planned part must have passed exactly once
// on this candidate. Together all parts run each local step once, and planned
// Go parts run each Go package once.
function combine(files,base) {
  const planned=plan(base);
  report.plan={base:planned.base,parts:planned.parts};
  const reports=files.map(file=>{
    let r;
    try { r=JSON.parse(readFileSync(file,'utf8')); }
    catch(error) { fail('incomplete_coverage','Cannot read part report '+file+' ('+(error.code ?? error.name)+')'); }
    // A Go step's package and skip records are its coverage evidence.
    const step=s=>s!==null && typeof s==='object' && (s.name!=='go' || Array.isArray(s.packages) && Array.isArray(s.skipped));
    if(r===null || typeof r!=='object' || r.version!==1 || r.mode!=='local' || !Object.hasOwn(parts,r.part ?? '') || !Array.isArray(r.steps) || !r.steps.every(step)) {
      fail('incomplete_coverage',file+' is not a local part report');
    }
    return {file,report:r};
  });
  report.parts=reports.map(({file,report:r})=>({part:r.part,report:file,status:r.status,candidate:r.candidate}));
  const seen=new Set();
  for(const {file,report:r} of reports) {
    if(!planned.parts.includes(r.part)) fail('incomplete_coverage','Part '+r.part+' was not planned for this change');
    if(seen.has(r.part)) fail('incomplete_coverage','Part '+r.part+' was reported more than once');
    seen.add(r.part);
    if(r.status!=='passed') fail('incomplete_coverage','Part '+r.part+' did not pass');
    if(r.candidate!==report.candidate) fail('incomplete_coverage','Part '+r.part+' qualified a different candidate');
    const names=r.steps.map(step=>step.name);
    if(JSON.stringify(names)!==JSON.stringify(parts[r.part].steps) || r.steps.some(step=>step.exit!==0 || step.error || step.coverage_error)) {
      fail('incomplete_coverage','Part '+r.part+' did not run exactly its steps');
    }
  }
  const missing=planned.parts.filter(name=>!seen.has(name));
  if(missing.length) fail('incomplete_coverage','Missing part reports: '+missing.join(', '));
  // Services start on every runner that needs them and Go packages are split
  // across parts below; every other step runs once.
  const once=name=>name!=='services' && name!=='go';
  const ranSteps=Object.values(parts).flatMap(p=>p.steps).filter(once);
  if(JSON.stringify([...ranSteps].sort())!==JSON.stringify(localSteps.filter(once).sort())) {
    fail('incomplete_coverage','Parts do not run every local step exactly once');
  }
  const goSteps=reports.map(({report:r})=>r.steps.find(step=>step.name==='go')).filter(Boolean);
  if(!goSteps.length) return;
  const goParts=Object.keys(parts).filter(name=>parts[name].go);
  if(!goParts.every(name=>planned.parts.includes(name))) fail('incomplete_coverage','Go parts must be planned together');
  const all=reports.find(({report:r})=>parts[r.part].go==='remaining').report.steps.find(step=>step.name==='go').all_packages;
  const ran=goSteps.flatMap(step=>step.packages);
  if(!Array.isArray(all) || ran.length!==new Set(ran).size || JSON.stringify([...ran].sort())!==JSON.stringify(all)) {
    fail('incomplete_coverage','Go packages were not each run exactly once');
  }
  report.go={packages:all.length,skipped:goSteps.flatMap(step=>step.skipped)};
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
  if(mode==='combine') {
    combine(process.argv.slice(baseArg ? 5 : 3),base);
  } else if(mode==='local') {
    const selected=part ? parts[part] : {steps:localSteps,go:'all'};
    if(part) requireEnv(...selected.env ?? []);
    const steps=new Set(selected.steps);
    if(steps.has('services')) run('services','docker',['compose','-p','mar-qualification','-f','compose.qualification.yaml','up','-d','--wait']);
    if(steps.has('go')) {
      const all=selected.go==='remaining' || selected.go==='all' ? goList(['./...']) : undefined;
      const named=selected.go==='remaining' ? new Set(goList(Object.values(parts).flatMap(p=>Array.isArray(p.go) ? p.go : []))) : undefined;
      const packages=selected.go==='all' ? all : selected.go==='remaining' ? all.filter(pkg=>!named.has(pkg)) : goList(selected.go);
      run('go','go',['test','-race','-json',...(selected.go==='all' ? ['./...'] : packages),'-count=1'],{
        MAR_SERVICE_QUALIFICATION:'1',MAR_QUALIFICATION_S3_ENDPOINT:'http://127.0.0.1:14566',
        MAR_QUALIFICATION_DYNAMODB_ENDPOINT:'http://127.0.0.1:14566',
        MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT:'http://127.0.0.1:14566',
        MAR_DATABASE_URL:'postgres://mar:mar@127.0.0.1:15433/mar_qualification?sslmode=disable',
        MAR_NATIVE_QUALIFICATION:'0',MAR_NATIVE_E2E:'0',MAR_NATIVE_CONTAINERS:'0',
      },(step,log)=>{
        goCoverage(packages)(step,log);
        if(selected.go==='remaining') step.all_packages=all;
      });
    }
    if(steps.has('dashboard-build')) run('dashboard-build','node',['website/scripts/build-dashboard.mjs','--check']);
    // Reuse the qualification database; the ordinary website command skips
    // this public integration boundary when no disposable endpoint is set.
    if(steps.has('website')) run('website','npm',['test','--prefix','website'],{
      MAR_TEST_DYNAMODB_ENDPOINT:'http://127.0.0.1:14566',
    });
    if(steps.has('vet')) run('vet','go',['vet','./...']);
    if(steps.has('diagnostics')) run('diagnostics','node',['--test','scripts/review-diagnostics.test.mjs','scripts/qualify.test.mjs','scripts/qualify-images.test.mjs','scripts/check-rds-ca.test.mjs','scripts/check-cli-upgrades.test.mjs','scripts/package-release.test.mjs','scripts/public-release.test.mjs','scripts/public-artifacts.test.mjs']);
    if(steps.has('management-browser')) run('management-browser','npm',['test','--prefix','browser-tests']);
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
