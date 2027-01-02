import {after, test} from 'node:test';
import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import {chmodSync, copyFileSync, existsSync, readFileSync, readdirSync, mkdtempSync, mkdirSync, rmSync, symlinkSync, truncateSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {resolve, join} from 'node:path';
import {captureBuildInputs} from './ci-build-evidence.mjs';

const root=resolve(import.meta.dirname,'..');
const gitPath=spawnSync('sh',['-c','command -v git'],{encoding:'utf8'}).stdout.trim();
const scratch=mkdtempSync(join(tmpdir(),'mar-qualify-test-'));
after(()=>rmSync(scratch,{recursive:true,force:true}));

function childEnv(extra={}) {
  const env={...process.env,...extra};
  delete env.MAR_QUALIFICATION_ARTIFACT_ROOT;
  delete env.MAR_CI_BUILD_EVIDENCE_ROOT;
  return env;
}

// Each case runs a copy of qualify.mjs, tracked as in a real checkout, in its
// own Git repository with a PATH holding only git and the stubs it names, so
// steps never touch this checkout and an absent stub is a real spawn failure.
function candidate(stubs) {
  const work=mkdtempSync(join(scratch,'qualification-script-test-'));
  const repo=join(work,'repo'), bin=join(work,'bin'), evidence=join(work,'evidence');
  mkdirSync(join(repo,'scripts'),{recursive:true});
  mkdirSync(bin);
  copyFileSync(join(root,'scripts/qualify.mjs'),join(repo,'scripts/qualify.mjs'));
  assert.equal(spawnSync(gitPath,['init','-q'],{cwd:repo}).status,0);
  assert.equal(spawnSync(gitPath,['add','scripts/qualify.mjs'],{cwd:repo}).status,0);
  symlinkSync(gitPath,join(bin,'git'));
  for(const [name,body] of Object.entries(stubs)) writeFileSync(join(bin,name),'#!/bin/sh\n'+body+'\n',{mode:0o755});
  return {repo,bin,evidence};
}

function qualify({repo,bin,evidence},mode,env={}) {
  const result=spawnSync(process.execPath,[join(repo,'scripts/qualify.mjs'),...[mode].flat()],{cwd:repo,encoding:'utf8',env:childEnv({PATH:bin,RUNNER_TEMP:evidence,...env})});
  const directory=result.stdout.match(/^Qualification evidence: (.+)$/m)?.[1];
  assert.ok(directory,'must print the retained report directory');
  return {result,directory,report:JSON.parse(readFileSync(join(directory,'report.json'),'utf8'))};
}

test('candidate inspection reports the same identity as qualification without running steps',()=>{
  const repo=candidate({});
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'candidate'],{
    cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
  assert.equal(result.status,0,result.stderr);
  assert.match(result.stdout,/^[a-f0-9]{64}\n$/);
  assert.equal(existsSync(repo.evidence),false,'inspection must not create reports or start services');
  assert.equal(existsSync(join(repo.repo,'.agent-layer')),false,'inspection must not create reports or start services');
  const {report}=qualify(repo,'native-corpus',{MAR_QUALIFICATION_MODEL:''});
  assert.equal(report.candidate,result.stdout.trim());
});

test('candidate identity includes configuration, native recipe inputs and shipped notices',()=>{
  const repo=candidate({});
  const identity=()=>{
    const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'candidate'],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
    assert.equal(result.status,0,result.stderr);return result.stdout.trim();
  };
  const before=identity();
  mkdirSync(join(repo.repo,'config'),{recursive:true});
  writeFileSync(join(repo.repo,'config/fixture.json'),'{"fixture":true}');
  assert.equal(spawnSync(gitPath,['add','config/fixture.json'],{cwd:repo.repo}).status,0);
  const configured=identity();assert.notEqual(configured,before);
  mkdirSync(join(repo.repo,'docs/redistribution'),{recursive:true});
  writeFileSync(join(repo.repo,'docs/redistribution/NOTICE.txt'),'Synthetic notice for identity test');
  assert.equal(spawnSync(gitPath,['add','docs/redistribution/NOTICE.txt'],{cwd:repo.repo}).status,0);
  assert.notEqual(identity(),configured);
});

// Editor/IDE state and scratch clones outside the tracked tree are not
// candidate content, so they never fail a run as candidate_changed; new files
// inside the tracked tree and Go files anywhere are.
test('candidate identity covers untracked files in the tracked tree and Go, but not local state or nested repositories',()=>{
  const repo=candidate({});
  const identity=()=>{
    const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'candidate'],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
    assert.equal(result.status,0,result.stderr);return result.stdout.trim();
  };
  const nested=dir=>{
    mkdirSync(join(repo.repo,dir),{recursive:true});
    assert.equal(spawnSync(gitPath,['init','-q'],{cwd:join(repo.repo,dir)}).status,0);
    writeFileSync(join(repo.repo,dir,'main.go'),'package scratch\n');
  };
  const before=identity();
  writeFileSync(join(repo.repo,'.envrc'),'export A=1\n');
  mkdirSync(join(repo.repo,'.idea'));
  writeFileSync(join(repo.repo,'.idea/workspace.xml'),'<project/>');
  nested('scratch-repo');
  nested('scripts/clone');
  assert.equal(identity(),before);
  writeFileSync(join(repo.repo,'.idea/workspace.xml'),'<project changed="true"/>');
  writeFileSync(join(repo.repo,'scratch-repo/main.go'),'package changed\n');
  writeFileSync(join(repo.repo,'scripts/clone/main.go'),'package changed\n');
  assert.equal(identity(),before,'local state and nested repositories may change during a run');
  writeFileSync(join(repo.repo,'scripts/new.mjs'),'');
  const added=identity();assert.notEqual(added,before,'a new file in the tracked tree is candidate content');
  mkdirSync(join(repo.repo,'tools'));
  writeFileSync(join(repo.repo,'tools/embedded.txt'),'');
  assert.equal(identity(),added);
  writeFileSync(join(repo.repo,'tools/main.go'),'package main\n');
  const go=identity();assert.notEqual(go,added,'Go discovers packages outside the tracked tree');
  writeFileSync(join(repo.repo,'tools/embedded.txt'),'changed');
  assert.notEqual(identity(),go,'files beside an untracked Go file can be embedded');
});

test('candidate inspection outside a Git repository fails by reason without a stack trace',()=>{
  const repo=candidate({});
  const outside=join(repo.repo,'..','outside');
  const outsideEvidence=join(repo.repo,'..','outside-evidence');
  mkdirSync(join(outside,'scripts'),{recursive:true});
  copyFileSync(join(repo.repo,'scripts/qualify.mjs'),join(outside,'scripts/qualify.mjs'));
  const result=spawnSync(process.execPath,[join(outside,'scripts/qualify.mjs'),'candidate'],{
    cwd:outside,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:outsideEvidence,GIT_CEILING_DIRECTORIES:resolve(outside,'..')})});
  assert.equal(result.status,1);
  assert.equal(result.stdout,'');
  assert.equal(result.stderr,'candidate_unidentified: Cannot identify candidate files\n');
  assert.equal(existsSync(outsideEvidence),false);
  assert.equal(existsSync(join(outside,'.agent-layer')),false);
});

test('an unknown mode prints usage naming every command without creating evidence',()=>{
  const repo=candidate({});
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'unknown'],{
    cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
  assert.equal(result.status,2);
  assert.equal(result.stderr,'Usage: node scripts/qualify.mjs candidate|local [--part native-cloudstage|native-reviewer|lifecycle-normalize|go|website|scripts|browser]|plan [--base REV]|combine [--base REV] REPORT...|native-corpus\n');
  assert.equal(existsSync(repo.evidence),false);
  assert.equal(existsSync(join(repo.repo,'.agent-layer')),false);
});

test('unreadable native settings retain a terminal failure report without invoking providers',()=>{
  const repo=candidate({});
  const {result,report}=qualify(repo,'native-corpus',{MAR_QUALIFICATION_SETTINGS:join(repo.repo,'missing.json')});
  assert.equal(result.status,1);
  assert.equal(report.status,'failed');
  assert.ok(report.completed);
  assert.deepEqual(report.steps,[],'must not start native or service work');
  assert.equal(report.failure.reason,'missing_prerequisite');
  assert.ok(!result.stderr.includes('at Object.'),'must use the handled failure path');
});

test('a missing prerequisite is reported by reason before any step',()=>{
  const repo=candidate({});
  const {result,report}=qualify(repo,'native-corpus',{MAR_QUALIFICATION_MODEL:''});
  assert.equal(result.status,1);
  assert.deepEqual(report.steps,[]);
  assert.deepEqual(report.failure,{reason:'missing_prerequisite',message:'Missing MAR_QUALIFICATION_MODEL'});
});

test('a failed local step records its exit and step_failed',()=>{
  const repo=candidate({docker:'exit 1'});
  const {result,report}=qualify(repo,'local');
  assert.equal(result.status,1);
  assert.equal(report.status,'failed');
  assert.equal(report.steps.length,1);
  assert.equal(report.steps[0].name,'services');
  assert.equal(report.steps[0].exit,1);
  assert.equal(report.failure.reason,'step_failed');
});

test('a command that cannot start is a spawn_error, not a step failure',()=>{
  const repo=candidate({docker:'exit 0',go:'exit 0'});
  const {result,report}=qualify(repo,'local');
  assert.equal(result.status,1);
  const dashboard=report.steps.find(step=>step.name==='dashboard-build');
  assert.equal(dashboard.error,'ENOENT');
  assert.equal(dashboard.exit,null);
  assert.equal(report.failure.reason,'spawn_error');
});

test('a candidate change during qualification is candidate_changed',()=>{
  const repo=candidate({docker:': > scripts/changed-during-qualification.mjs',go:'exit 0',node:'exit 0',npm:'exit 0'});
  const {result,report}=qualify(repo,'local');
  assert.equal(result.status,1);
  assert.ok(report.steps.every(step=>step.exit===0));
  assert.equal(report.failure.reason,'candidate_changed');
});

test('skipped Go tests are recorded, not hidden inside a pass',()=>{
  const events=[
    {Action:'run',Package:'example/pkg',Test:'TestNeedsDocker'},
    {Action:'skip',Package:'example/pkg',Test:'TestNeedsDocker'},
    {Action:'skip',Package:'example/empty'},
    {Action:'pass',Package:'example/pkg',Test:'TestPlain'},
    {Action:'pass',Package:'example/pkg'},
  ].map(event=>"'"+JSON.stringify(event)+"'").join(' ');
  // printf is a shell builtin; the stub PATH holds no other tools.
  const repo=candidate({docker:'exit 0',node:'exit 0',npm:'exit 0',go:'if [ "$1" = list ]; then printf \'%s\\n\' example/empty example/pkg; fi\nif [ "$1" = test ]; then printf \'%s\\n\' '+events+'; fi\nexit 0'});
  const {result,directory,report}=qualify(repo,'local');
  assert.equal(result.status,0,result.stderr);
  assert.equal(report.status,'passed');
  assert.equal(report.failure,undefined);
  const go=report.steps.find(step=>step.name==='go');
  assert.deepEqual(go.skipped,[{package:'example/pkg',test:'TestNeedsDocker'}]);
  assert.ok(readFileSync(join(directory,'go.log'),'utf8').includes('"Action":"skip"'),'raw go test -json output is retained');
});

test('local qualification runs every script test file and the management browser suite',()=>{
  const repo=candidate({docker:'exit 0',go:'exit 0',node:'printf \'%s\\n\' "$@" > "${0%/*}/node-args"',npm:'printf \'%s\\n\' "$@" > "${0%/*}/npm-args"'});
  const {result,report}=qualify(repo,'local');
  assert.equal(result.status,0,result.stderr);
  const ran=readFileSync(join(repo.bin,'node-args'),'utf8').trim().split('\n').filter(arg=>arg!=='--test').sort();
  const expected=readdirSync(join(root,'scripts')).filter(name=>name.endsWith('.test.mjs')).map(name=>'scripts/'+name).sort();
  assert.deepEqual(ran,expected);
  assert.deepEqual(readFileSync(join(repo.bin,'npm-args'),'utf8').trim().split('\n'),['test','--prefix','browser-tests']);
  assert.ok(report.steps.some(step=>step.name==='management-browser' && step.exit===0));
});

// The stub module has packages named by hosted parts plus two only the
// remaining part may run; test events report each package go test received.
const partGo=`if [ "$1" = list ]; then
  shift
  if [ "$1" = ./... ]; then set -- ./cmd/a ./internal/b ./internal/cloudstage ./internal/lifecycle ./internal/findings ./internal/reviewer; fi
  for p in "$@"; do printf 'm/%s\\n' "\${p#./}"; done
  exit 0
fi
if [ "$1" = test ]; then
  for p in "$@"; do case "$p" in -*|test|"$OMIT") ;; *) printf '{"Action":"pass","Package":"%s"}\\n' "$p";; esac; done
fi
exit 0`;
const nativeInputs={MAR_NORMALIZATION_IMAGE:'codex',MAR_CLAUDE_IMAGE:'claude',MAR_GROK_IMAGE:'grok',MAR_ANTIGRAVITY_IMAGE:'antigravity',MAR_MUSE_BINARY:'/muse',MAR_CODEX_REVIEW_NATIVE_BINARY:'/codex'};
const partNames=['native-cloudstage','native-reviewer','lifecycle-normalize','go','website','scripts','browser'];
function partReports(prepare=()=>{}) {
  const repo=candidate({docker:'exit 0',node:'exit 0',npm:'exit 0',go:partGo});
  prepare(repo);
  const reports={};
  for(const part of partNames) {
    const {result,directory,report}=qualify(repo,['local','--part',part],nativeInputs);
    assert.equal(result.status,0,result.stderr);
    assert.equal(report.part,part);
    reports[part]={file:join(directory,'report.json'),report};
  }
  return {repo,reports};
}
const combine=(repo,files)=>qualify(repo,['combine',...files]);

test('hosted parts run only their steps and together cover every local step and Go package once',()=>{
  const {repo,reports}=partReports();
  const steps=Object.fromEntries(partNames.map(part=>[part,reports[part].report.steps.map(step=>step.name)]));
  assert.deepEqual(steps,{
    'native-cloudstage':['services','go'],'native-reviewer':['services','go'],'lifecycle-normalize':['services','go'],
    go:['services','go','vet'],website:['services','dashboard-build','website'],scripts:['diagnostics'],browser:['services','management-browser'],
  });
  const packages=part=>reports[part].report.steps.find(step=>step.name==='go').packages;
  assert.deepEqual(packages('native-cloudstage'),['m/internal/cloudstage']);
  assert.deepEqual(packages('native-reviewer'),['m/internal/reviewer']);
  assert.deepEqual(packages('lifecycle-normalize'),['m/internal/findings','m/internal/lifecycle']);
  assert.deepEqual(packages('go'),['m/cmd/a','m/internal/b'],'every unnamed package must run in the remaining part');
  const {result,report}=combine(repo,partNames.map(part=>reports[part].file));
  assert.equal(result.status,0,result.stderr);
  assert.equal(report.status,'passed');
  assert.equal(report.go.packages,6);
});

test('combine rejects missing, duplicated, failed, stale and package-incomplete part evidence',()=>{
  const {repo,reports}=partReports();
  const files=partNames.map(part=>reports[part].file);
  const rejects=(list,message)=>{
    const {result,report}=combine(repo,list);
    assert.equal(result.status,1);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,'incomplete_coverage');
    assert.match(report.failure.message,message);
  };
  rejects(files.slice(0,-1),/Missing part reports: browser/);
  rejects([...files,files[0]],/more than once/);
  const altered=(part,change)=>{
    const copy=reports[part].file+'.altered.json';
    const report=structuredClone(reports[part].report);change(report);
    writeFileSync(copy,JSON.stringify(report));
    return files.map(file=>file===reports[part].file ? copy : file);
  };
  rejects(altered('browser',r=>{r.status='failed';}),/browser did not pass/);
  rejects(altered('website',r=>{r.steps.pop();}),/website did not run exactly its steps/);
  rejects(altered('lifecycle-normalize',r=>{r.steps[1].packages=['m/internal/lifecycle'];}),/each run exactly once/);
  rejects(altered('go',r=>{r.steps[1].packages.push('m/internal/reviewer');}),/each run exactly once/);
  const goReport=JSON.parse(readFileSync(reports.go.file,'utf8'));
  const withoutSkips=structuredClone(goReport);delete withoutSkips.steps[1].skipped;
  const withoutPackages=structuredClone(goReport);delete withoutPackages.steps[1].packages;
  for(const malformed of ['null','{}','{"version":1,"mode":"local","part":"go","steps":[null]}',JSON.stringify(withoutSkips),JSON.stringify(withoutPackages)]) {
    const copy=reports.go.file+'.malformed.json';
    writeFileSync(copy,malformed);
    rejects(files.map(file=>file===reports.go.file ? copy : file),/is not a local part report/);
  }
  writeFileSync(join(repo.repo,'scripts/changed-after-parts.mjs'),'');
  rejects(files,/qualified a different candidate/);
});

// The candidate identity covers every path the planner treats as an input:
// editing one after the parts ran invalidates their evidence, while
// documentation no part reads does not.
test('combine rejects part reports after an edit to any planned input and accepts them after documentation edits',()=>{
  const tracked=['amplify.yml','.dockerignore','.gitignore','Makefile','docs/guide.md','README.md'];
  const {repo,reports}=partReports(repo=>{
    for(const file of tracked) write(repo,file,'original\n');
    gitIn(repo,'add','--',...tracked);
  });
  const files=partNames.map(part=>reports[part].file);
  const accepted=()=>{
    const {result,report}=combine(repo,files);
    assert.equal(result.status,0,result.stderr);
    assert.equal(report.status,'passed');
  };
  accepted();
  for(const file of ['docs/guide.md','README.md']) write(repo,file,'edited after the parts ran\n');
  accepted();
  for(const [file,original] of [['amplify.yml','original\n'],['.dockerignore','original\n'],['.gitignore','original\n'],['Makefile','original\n'],['docs/tool/main.go',undefined]]) {
    write(repo,file,'edited after the parts ran\n');
    const {result,report}=combine(repo,files);
    assert.equal(result.status,1,file);
    assert.equal(report.failure.reason,'incomplete_coverage');
    assert.match(report.failure.message,/qualified a different candidate/,file);
    if(original===undefined) rmSync(join(repo.repo,file)); else write(repo,file,original);
    accepted();
  }
});

test('a hosted native part fails before services when its native inputs are missing',()=>{
  for(const [part,key] of [['native-reviewer','MAR_MUSE_BINARY'],['native-cloudstage','MAR_CLAUDE_IMAGE']]) {
    const repo=candidate({docker:'exit 1',go:partGo});
    const {result,report}=qualify(repo,['local','--part',part],{...nativeInputs,[key]:''});
    assert.equal(result.status,1);
    assert.deepEqual(report.steps,[]);
    assert.deepEqual(report.failure,{reason:'missing_prerequisite',message:'Missing '+key});
  }
});

test('a Go package without a terminal test event fails coverage even when go test exits zero',()=>{
  const repo=candidate({docker:'exit 0',go:partGo});
  const {result,report}=qualify(repo,['local','--part','go'],{OMIT:'m/internal/b'});
  assert.equal(result.status,1);
  assert.equal(report.failure.reason,'incomplete_coverage');
  assert.deepEqual(report.steps.map(step=>step.name),['services','go'],'vet must not run after a coverage failure');
  assert.deepEqual(report.steps[1].completed_packages,['m/cmd/a']);
});

test('an unknown part prints usage without creating evidence',()=>{
  const repo=candidate({});
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'local','--part','unknown'],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
  assert.equal(result.status,2);
  assert.match(result.stderr,/^Usage: /);
  assert.equal(existsSync(repo.evidence),false);
  assert.equal(existsSync(join(repo.repo,'.agent-layer')),false);
});

test('unrecognized local arguments print usage instead of running the whole suite',()=>{
  const repo=candidate({});
  for(const args of [['local','--prat','go'],['local','--part=go'],['local','--part','go','extra'],['native-corpus','--base','main'],['candidate','extra'],['candidate','--part','go']]) {
    const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),...args],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
    assert.equal(result.status,2,args.join(' '));
    assert.match(result.stderr,/^Usage: /);
  }
  assert.equal(existsSync(repo.evidence),false);
  assert.equal(existsSync(join(repo.repo,'.agent-layer')),false);
});

const gitIn=(repo,...args)=>{
  const result=spawnSync(gitPath,['-c','user.name=t','-c','user.email=t@example.com',...args],{cwd:repo.repo,encoding:'utf8'});
  assert.equal(result.status,0,result.stderr);
  return result.stdout.trim();
};
function write(repo,file,body='') {
  mkdirSync(join(repo.repo,file,'..'),{recursive:true});
  writeFileSync(join(repo.repo,file),body);
}
// The base commit holds one file in each area a branch might change.
const areas=['docs/guide.md','docs/redistribution/NOTICE','.agent-layer/config.toml','README.md','website/page.tsx','website/lib/release-catalog-document.ts','amplify.yml','browser-tests/a.spec.mjs','infrastructure/stack.ts','internal/a/a.go','scripts/tool.mjs','.github/workflows/test.yml','compose.qualification.yaml'];
function branch(stubs={}) {
  const repo=candidate(stubs);
  for(const file of areas) write(repo,file,'base\n');
  gitIn(repo,'add','-A');
  gitIn(repo,'commit','-q','-m','base');
  return {repo,base:gitIn(repo,'rev-parse','HEAD')};
}
function plan(repo,...args) {
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'plan',...args],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})});
  return {result,plan:result.status===0 ? JSON.parse(result.stdout) : undefined};
}

test('without a base, the change plan selects every part',()=>{
  const {repo}=branch();
  write(repo,'docs/guide.md','changed\n');
  const {result,plan:selected}=plan(repo);
  assert.equal(result.status,0,result.stderr);
  assert.deepEqual(selected,{base:null,parts:partNames});
  assert.equal(existsSync(repo.evidence),false,'planning creates no evidence');
  assert.equal(existsSync(join(repo.repo,'.agent-layer/tmp')),false,'planning creates no evidence');
});

// Planning and the candidate identity share one definition of the candidate's
// files: untracked local state selects nothing, untracked tree files do.
test('untracked local state outside the tracked tree selects no parts, while an untracked file in it does',()=>{
  const {repo,base}=branch();
  write(repo,'.envrc','export A=1\n');
  write(repo,'.idea/workspace.xml','<project/>');
  mkdirSync(join(repo.repo,'scratch-repo'));
  assert.equal(spawnSync(gitPath,['init','-q'],{cwd:join(repo.repo,'scratch-repo')}).status,0);
  write(repo,'scratch-repo/main.go','package scratch\n');
  let {result,plan:selected}=plan(repo,'--base',base);
  assert.equal(result.status,0,result.stderr);
  assert.deepEqual(selected,{base,parts:[]});
  write(repo,'infrastructure/new.ts','');
  ({result,plan:selected}=plan(repo,'--base',base));
  assert.equal(result.status,0,result.stderr);
  assert.deepEqual(selected,{base,parts:['scripts']});
});

test('a branch selects only the parts its changes can affect, and anything unscoped selects every part',()=>{
  const cases=[
    [['docs/guide.md','.agent-layer/config.toml','README.md'],[]],
    [['website/page.tsx'],['website','browser']],
    [['website/lib/release-catalog-document.ts'],['website','scripts','browser']],
    [['amplify.yml'],['website','browser']],
    [['browser-tests/a.spec.mjs'],['browser']],
    [['infrastructure/stack.ts'],['scripts']],
    [['website/page.tsx','infrastructure/stack.ts','docs/guide.md'],['website','scripts','browser']],
    [['docs/redistribution/NOTICE'],partNames],
    [['internal/a/a.go'],partNames],
    [['scripts/tool.mjs'],partNames],
    [['.github/workflows/test.yml'],partNames],
    [['compose.qualification.yaml'],partNames],
  ];
  for(const [files,expected] of cases) {
    const {repo,base}=branch();
    for(const file of files) write(repo,file,'changed\n');
    gitIn(repo,'commit','-q','-am','change');
    const {result,plan:selected}=plan(repo,'--base',base);
    assert.equal(result.status,0,result.stderr);
    assert.deepEqual(selected,{base,parts:expected},files.join(' '));
    for(const file of files) assert.match(result.stderr,new RegExp('^'+file.replaceAll('.','\\.')+': ','m'),'each change is traced to its parts');
  }
});

test('a Go or module file, or a change beside or below a Go file, selects every part even inside a scoped area',()=>{
  for(const [setup,files] of [
    [[],['docs/example/example_test.go']],
    [['website/fixture/main.go'],['website/fixture/main.go']],
    [['website/fixture/main.go'],['website/fixture/page.html']],
    [['website/fixture/main.go'],['website/fixture/assets/logo.svg']],
    [['doc.go'],['docs/guide.md']],
    [[],['infrastructure/go.mod']],
    [[],['docs/tool/go.work']],
  ]) {
    const {repo}=branch();
    for(const file of setup) write(repo,file,'package fixture\n');
    gitIn(repo,'add','-A');
    gitIn(repo,'commit','-q','--allow-empty','-m','setup');
    const base=gitIn(repo,'rev-parse','HEAD');
    for(const file of files) write(repo,file,'changed\n');
    const {result,plan:selected}=plan(repo,'--base',base);
    assert.equal(result.status,0,result.stderr);
    assert.deepEqual(selected.parts,partNames,files.join(' '));
  }
  const {repo}=branch();
  write(repo,'website/fixture/main.go','package fixture\n');
  gitIn(repo,'add','-A');
  gitIn(repo,'commit','-q','-m','setup');
  const base=gitIn(repo,'rev-parse','HEAD');
  write(repo,'website/page.tsx','changed\n');
  assert.deepEqual(plan(repo,'--base',base).plan.parts,['website','browser'],'a Go directory does not widen its parents');
});

test('a change to the planner or its workflow selects every part even if scopes would skip it',()=>{
  for(const file of ['scripts/qualify.mjs','.github/workflows/test.yml']) {
    let {repo,base}=branch();
    // A scope regression in the planner must not certify its own change or a
    // later workflow change.
    const planner=join(repo.repo,'scripts/qualify.mjs');
    writeFileSync(planner,readFileSync(planner,'utf8').replace('const scopes=[','const scopes=[\n  {paths:/^(scripts|\\.github)\\//,parts:[]},'));
    if(file!=='scripts/qualify.mjs') {
      gitIn(repo,'commit','-q','-am','planner');
      base=gitIn(repo,'rev-parse','HEAD');
      write(repo,file,'changed\n');
    }
    const {result,plan:selected}=plan(repo,'--base',base);
    assert.equal(result.status,0,result.stderr);
    assert.deepEqual(selected.parts,partNames,file);
  }
});

test('combine refuses Go parts planned apart',()=>{
  const {repo}=branch({docker:'exit 0',node:'exit 0',npm:'exit 0',go:partGo});
  const planner=join(repo.repo,'scripts/qualify.mjs');
  writeFileSync(planner,readFileSync(planner,'utf8').replace('const scopes=[','const scopes=[\n  {paths:/^fixtures\\//,parts:[\'native-reviewer\']},'));
  gitIn(repo,'commit','-q','-am','planner');
  const changed=gitIn(repo,'rev-parse','HEAD');
  write(repo,'fixtures/a.json','{}\n');
  gitIn(repo,'add','-A');
  gitIn(repo,'commit','-q','-m','fixture');
  const report=qualify(repo,['local','--part','native-reviewer'],nativeInputs).directory+'/report.json';
  const {result,report:combined}=qualify(repo,['combine','--base',changed,report]);
  assert.equal(result.status,1);
  assert.equal(combined.failure.message,'Go parts must be planned together');
});

test('the plan counts deletions, renames out of an area, uncommitted and untracked changes',()=>{
  const each=[
    repo=>gitIn(repo,'rm','-q','internal/a/a.go'),
    repo=>gitIn(repo,'mv','internal/a/a.go','docs/a.go.md'),
    repo=>write(repo,'internal/a/a.go','uncommitted\n'),
    repo=>write(repo,'internal/new.go','untracked\n'),
  ];
  for(const change of each) {
    const {repo,base}=branch();
    change(repo);
    const {result,plan:selected}=plan(repo,'--base',base);
    assert.equal(result.status,0,result.stderr);
    assert.deepEqual(selected.parts,partNames);
  }
  const {repo,base}=branch();
  gitIn(repo,'checkout','-q','-b','other');
  write(repo,'internal/a/a.go','on another branch\n');
  gitIn(repo,'commit','-q','-am','other');
  gitIn(repo,'checkout','-q','-');
  gitIn(repo,'checkout','-q','-b','feature',base);
  write(repo,'docs/guide.md','feature\n');
  gitIn(repo,'commit','-q','-am','feature');
  const {plan:selected}=plan(repo,'--base','other');
  assert.deepEqual(selected,{base,parts:[]},'changes on the base side of the merge base are not the branch\'s');
});

test('an unresolvable base fails the plan by reason',()=>{
  const {repo}=branch();
  const {result}=plan(repo,'--base','missing');
  assert.equal(result.status,1);
  assert.match(result.stderr,/^candidate_unidentified: git merge-base failed/m);
  assert.equal(spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'plan','--base'],{cwd:repo.repo,encoding:'utf8',env:childEnv({PATH:repo.bin,RUNNER_TEMP:repo.evidence})}).status,2);
});

test('combine accepts exactly the planned parts for a branch, and every part without a base',()=>{
  const {repo,base}=branch({docker:'exit 0',node:'exit 0',npm:'exit 0',go:partGo});
  write(repo,'website/page.tsx','changed\n');
  write(repo,'infrastructure/stack.ts','changed\n');
  gitIn(repo,'commit','-q','-am','change');
  const reports=Object.fromEntries(partNames.map(part=>[part,qualify(repo,['local','--part',part],nativeInputs).directory+'/report.json']));
  const planned=['website','scripts','browser'].map(part=>reports[part]);
  const accepted=qualify(repo,['combine','--base',base,...planned]);
  assert.equal(accepted.result.status,0,accepted.result.stderr);
  assert.deepEqual(accepted.report.plan,{base,parts:['website','scripts','browser']});
  const rejects=(args,message)=>{
    const {result,report}=qualify(repo,['combine',...args]);
    assert.equal(result.status,1);
    assert.equal(report.failure.reason,'incomplete_coverage');
    assert.match(report.failure.message,message);
  };
  rejects(['--base',base,...planned.slice(1)],/Missing part reports: website/);
  rejects(['--base',base,...planned,reports.go],/Part go was not planned/);
  rejects(planned,/Missing part reports: native-cloudstage/);
  const full=qualify(repo,['combine',...partNames.map(part=>reports[part])]);
  assert.equal(full.result.status,0,full.result.stderr);
  assert.deepEqual(full.report.plan,{base:null,parts:partNames});
});

test('a branch changing nothing qualification reads passes combine without part reports',()=>{
  const {repo,base}=branch();
  write(repo,'docs/guide.md','changed\n');
  gitIn(repo,'commit','-q','-am','docs');
  const {result,report}=qualify(repo,['combine','--base',base]);
  assert.equal(result.status,0,result.stderr);
  assert.deepEqual(report.plan,{base,parts:[]});
  write(repo,'internal/a/a.go','changed\n');
  gitIn(repo,'commit','-q','-am','code');
  const code=qualify(repo,['combine','--base',base]);
  assert.equal(code.result.status,1);
  assert.match(code.report.failure.message,/Missing part reports: native-cloudstage, native-reviewer, lifecycle-normalize, go, website, scripts, browser/);
});

function buildInputsFixture({omitModule=false}={}) {
  const repo=mkdtempSync(join(scratch,'inputs-test-'));
  for(const name of ['cmd','internal','schemas','scripts','docker']) mkdirSync(join(repo,name));
  mkdirSync(join(repo,'docs/redistribution'),{recursive:true});
  writeFileSync(join(repo,'docs/redistribution/NOTICE-test.txt'),'Synthetic notice fixture');
  for(const name of ['.dockerignore','docker/Dockerfile','scripts/ci-build-evidence.mjs','scripts/dockerfile-instructions.mjs']) copyFileSync(join(root,name),join(repo,name));
  if(!omitModule) writeFileSync(join(repo,'go.mod'),'module fixture\n');
  writeFileSync(join(repo,'go.sum'),'');
  writeFileSync(join(repo,'internal/main.go'),'package fixture\n');
  mkdirSync(join(repo,'internal/install'));writeFileSync(join(repo,'internal/install/native-tools.json'),'{"schema":1}');
  gitIn({repo},'init','-q');
  gitIn({repo},'add','-A');
  gitIn({repo},'commit','-q','-m','fixture');
  return repo;
}

function runBuildEvidence(repo, extraEnv={}) {
  const temp=mkdtempSync(join(scratch,'evidence-out-'));
  const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{
    cwd:repo,encoding:'utf8',timeout:10000,env:childEnv({RUNNER_TEMP:temp,...extraEnv}),
  });
  const raw=readFileSync(join(temp,'ci-build-evidence/build-inputs.json'),'utf8');
  return {result,raw,report:JSON.parse(raw)};
}

test('build input evidence is sorted, deterministic and invariant under excluded edits',()=>{
  const repo=buildInputsFixture();
  mkdirSync(join(repo,'internal/nested'));
  mkdirSync(join(repo,'internal/nested/testdata'));
  writeFileSync(join(repo,'internal/nested/example_test.go'),'excluded before');
  writeFileSync(join(repo,'internal/nested/testdata/fixture'),'excluded before');
  const before=captureBuildInputs(repo);
  writeFileSync(join(repo,'internal/nested/example_test.go'),'excluded after');
  writeFileSync(join(repo,'internal/nested/testdata/fixture'),'excluded after');
  assert.deepEqual(captureBuildInputs(repo),before);
  assert.deepEqual(before.records.map(record=>record.path),before.records.map(record=>record.path).sort());
  assert.ok(before.records.some(record=>record.path==='internal/nested' && record.type==='directory'));
  assert.ok(!before.records.some(record=>record.path.includes('testdata') || record.path.endsWith('_test.go')));
});

test('build input evidence includes shipped notices and refuses filters hiding them',()=>{
  const repo=buildInputsFixture();
  const before=captureBuildInputs(repo);
  assert.ok(before.records.some(record=>record.path==='docs/redistribution/NOTICE-test.txt'));
  writeFileSync(join(repo,'docs/redistribution/NOTICE-test.txt'),'Changed synthetic notice');
  assert.notEqual(captureBuildInputs(repo).inputs_sha256,before.inputs_sha256);
  const ignore=readFileSync(join(repo,'.dockerignore'),'utf8');
  for(const filter of ['docs','docs/redistribution','docs/redistribution/NOTICE-test.txt']) {
    writeFileSync(join(repo,'.dockerignore'),ignore+'\n'+filter+'\n');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_dockerignore'});
  }
});

test('build input evidence ignores Python cache and bytecode but hashes Python source',()=>{
  const repo=buildInputsFixture();
  mkdirSync(join(repo,'internal/assets/__pycache__'),{recursive:true});
  writeFileSync(join(repo,'internal/assets/tool.py'),'print("source")\n');
  writeFileSync(join(repo,'internal/assets/__pycache__/tool.cpython-314.pyc'),'bytecode before');
  writeFileSync(join(repo,'internal/assets/stale.pyc'),'bytecode before');
  const before=captureBuildInputs(repo);
  writeFileSync(join(repo,'internal/assets/__pycache__/tool.cpython-314.pyc'),'bytecode after');
  writeFileSync(join(repo,'internal/assets/__pycache__/added.cpython-314.opt-1.pyc'),'added');
  writeFileSync(join(repo,'internal/assets/stale.pyc'),'bytecode after');
  writeFileSync(join(repo,'internal/assets/tool.pyo'),'added');
  mkdirSync(join(repo,'cmd/__pycache__'));
  assert.deepEqual(captureBuildInputs(repo),before);
  assert.ok(!before.records.some(record=>record.path.includes('__pycache__') || /\.py[cod]$/.test(record.path)));
  assert.ok(before.records.some(record=>record.path==='internal/assets/tool.py' && record.type==='file'));
  writeFileSync(join(repo,'internal/assets/tool.py'),'print("changed")\n');
  assert.notEqual(captureBuildInputs(repo).inputs_sha256,before.inputs_sha256);
});

test('build input evidence exposes production, untracked and mode changes',()=>{
  const repo=buildInputsFixture();
  let before=captureBuildInputs(repo).inputs_sha256;
  writeFileSync(join(repo,'internal/main.go'),'package changed\n');
  let after=captureBuildInputs(repo);
  assert.notEqual(after.inputs_sha256,before);
  before=after.inputs_sha256;
  writeFileSync(join(repo,'cmd/untracked.go'),'package untracked\n');
  after=captureBuildInputs(repo);
  assert.notEqual(after.inputs_sha256,before);
  assert.ok(after.records.some(record=>record.path==='cmd/untracked.go' && record.type==='file'));
  before=after.inputs_sha256;
  chmodSync(join(repo,'cmd/untracked.go'),0o700);
  after=captureBuildInputs(repo);
  assert.notEqual(after.inputs_sha256,before);
  assert.equal(after.records.find(record=>record.path==='cmd/untracked.go').mode,'0700');
});

test('build input evidence hashes symlink targets without traversing or disclosing them',()=>{
  const first=buildInputsFixture(), second=buildInputsFixture();
  symlinkSync('https://user:secret-link-value@example.invalid/input',join(first,'internal/link'));
  symlinkSync('different-target',join(second,'internal/link'));
  const a=captureBuildInputs(first), b=captureBuildInputs(second);
  assert.notEqual(a.inputs_sha256,b.inputs_sha256);
  const link=a.records.find(record=>record.path==='internal/link');
  assert.equal(link.type,'symlink');
  assert.match(link.target_sha256,/^[a-f0-9]{64}$/);
  assert.ok(!JSON.stringify(a).includes('secret-link-value'));
  assert.ok(!JSON.stringify(a).includes('https://'));
});

test('build input evidence rejects unsupported filters, COPY roots and ignore overrides',()=>{
  for(const rule of ['!internal/main.go','**/*.go','**/*.py','**/*.py[co]','other/../internal']) {
    const repo=buildInputsFixture();
    writeFileSync(join(repo,'.dockerignore'),readFileSync(join(repo,'.dockerignore'),'utf8')+'\n'+rule+'\n');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_dockerignore'});
  }
  const repo=buildInputsFixture();
  writeFileSync(join(repo,'docker/Dockerfile'),readFileSync(join(repo,'docker/Dockerfile'),'utf8')+'\nCOPY fixtures /fixtures\n');
  assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_copy_roots'});
  const override=buildInputsFixture();
  writeFileSync(join(override,'docker/Dockerfile.dockerignore'),'internal\n');
  assert.throws(()=>captureBuildInputs(override),{reason:'unsupported_dockerfile_ignore'});
});

test('build input evidence rejects local ADD sources before and after their content changes',()=>{
  for(const instruction of ['ADD fixtures /fixtures','ADD ["fixtures", "/fixtures"]','ADD --checksum=sha256:'+ 'a'.repeat(64)+' https://example.invalid/artifact fixtures /fixtures']) {
    const repo=buildInputsFixture();
    mkdirSync(join(repo,'fixtures'));
    writeFileSync(join(repo,'fixtures/input'),'before');
    writeFileSync(join(repo,'docker/Dockerfile'),readFileSync(join(repo,'docker/Dockerfile'),'utf8')+'\n'+instruction+'\n');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_add_inputs'});
    writeFileSync(join(repo,'fixtures/input'),'after');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_add_inputs'});
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,'unsupported_add_inputs');
  }
});

test('build input evidence rejects special filesystem inputs before trying to read them',()=>{
  const repo=buildInputsFixture();
  const result=spawnSync('mkfifo',[join(repo,'internal/pipe')],{timeout:10000});
  assert.equal(result.status,0);
  assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_input_type',path:'internal/pipe'});
});

test('build input evidence CLI rejects oversized sparse inputs with retained failure evidence',()=>{
  const repo=buildInputsFixture();
  const input=join(repo,'internal/oversized.go');
  writeFileSync(input,'secret-oversized-source-value');
  truncateSync(input,128*1024*1024+1);
  const {result,raw,report}=runBuildEvidence(repo);
  assert.equal(result.status,1,result.stderr);
  assert.equal(report.status,'failed');
  assert.equal(report.failure.reason,'input_byte_limit');
  assert.equal(report.records,undefined);
  assert.equal(report.inputs_sha256,undefined);
  assert.ok(!raw.includes('secret-oversized-source-value'));
});

test('build input evidence CLI retains safe failure evidence and returns nonzero',()=>{
  const repo=buildInputsFixture({omitModule:true});
  const {result,report}=runBuildEvidence(repo,{GH_TOKEN:'secret-env-value'});
  assert.equal(result.status,1);
  assert.equal(report.status,'failed');
  assert.equal(report.failure.reason,'input_read_failed');
  assert.equal(report.failure.path,'go.mod');
  assert.equal(report.failure.code,'ENOENT');
  assert.ok(!JSON.stringify(report).includes('secret-env-value'));
  assert.ok(!result.stderr.includes('at Object.'));
});

test('build input evidence CLI retains source identity and hashes, never file contents or credentials',()=>{
  const repo=buildInputsFixture();
  writeFileSync(join(repo,'internal/main.go'),'secret-source-value');
  const {result,raw,report}=runBuildEvidence(repo,{GH_TOKEN:'secret-env-value',GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/heads/fixture',GITHUB_SHA:'a'.repeat(40)});
  assert.equal(result.status,0,result.stderr);
  assert.equal(report.status,'passed');
  assert.match(report.source.sha,/^[a-f0-9]{40}$/);
  assert.match(report.source.tree,/^[a-f0-9]{40}$/);
  assert.equal(report.source.ref,'refs/heads/fixture');
  assert.equal(report.source.event,'push');
  assert.equal(report.source.workflow_sha,'a'.repeat(40));
  assert.ok(!raw.includes('secret-source-value'));
  assert.ok(!raw.includes('secret-env-value'));
  assert.ok(!result.stdout.includes('secret-source-value'));
});

test('build input evidence rejects ADD and COPY hidden behind comment-ending backslashes',()=>{
  for(const [instruction,reason] of [['ADD fixtures /fixtures','unsupported_add_inputs'],['COPY fixtures /fixtures','unsupported_copy_roots']]) {
    const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
    writeFileSync(dockerfile,readFileSync(dockerfile,'utf8')+'\n  # ignored comment \\\n'+instruction+'\n');
    mkdirSync(join(repo,'fixtures'));
    for(const content of ['before','after']) {
      writeFileSync(join(repo,'fixtures/input'),content);
      assert.throws(()=>captureBuildInputs(repo),error=>error.reason===reason);
    }
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,reason);
    assert.equal(report.records,undefined);
    assert.equal(report.inputs_sha256,undefined);
  }
});

test('build input evidence folds ADD continuations through empty and comment lines',()=>{
  const pinned='ADD --checksum=sha256:'+ 'a'.repeat(64)+' https://example.invalid/artifact /dest';
  for(const gap of ['\n','  \t\n','# ignored \\\n']) {
    const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
    writeFileSync(dockerfile,readFileSync(dockerfile,'utf8')+'\n'+pinned+' \\\n'+gap+'fixtures /fixtures\n');
    assert.throws(()=>captureBuildInputs(repo),error=>error.reason==='unsupported_add_inputs');
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.failure.reason,'unsupported_add_inputs');
    assert.equal(report.status,'failed');
    assert.equal(report.records,undefined);
  }
  const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
  writeFileSync(dockerfile,readFileSync(dockerfile,'utf8').replace(/\\\n/g,'\\\n\n# continuation comment\n'));
  assert.ok(captureBuildInputs(repo).inputs_sha256,'supported remote ADD still works through empty/comment lines');
});

test('build input evidence supports default escaping and rejects unsupported parser forms',()=>{
  const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
  const original=readFileSync(dockerfile,'utf8');
  writeFileSync(dockerfile,'# escape=\\\n'+original.replace(/\\\n/g,'\\ \t\r\n'));
  assert.ok(captureBuildInputs(repo).inputs_sha256);
  // Two backslashes are not a continuation: the following ADD is independent.
  writeFileSync(dockerfile,original+'\nRUN echo escaped \\\\\nADD fixtures /fixtures\n');
  assert.throws(()=>captureBuildInputs(repo),error=>error.reason==='unsupported_add_inputs');
  for(const [suffix,reason] of [['# escape=`\n','unsupported_dockerfile_escape'],['RUN echo unfinished \\','unsupported_dockerfile_continuation'],['RUN <<EOF\nADD fixtures /fixtures\nEOF\n','unsupported_dockerfile_heredoc']]) {
    writeFileSync(dockerfile,suffix.startsWith('#') ? suffix+original : original+'\n'+suffix);
    assert.throws(()=>captureBuildInputs(repo),error=>error.reason===reason);
  }
});

test('build input evidence rejects uncaptured RUN mounts and ONBUILD while retaining cache mounts',()=>{
  const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
  const original=readFileSync(dockerfile,'utf8');
  writeFileSync(dockerfile,original+'\nRUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod,sharing=locked go build ./cmd/reviewer\n');
  assert.ok(captureBuildInputs(repo).inputs_sha256);
  for(const instruction of ['RUN --mount=type=bind,source=fixtures,target=/fx make','RUN --mount=source=fixtures,target=/fx make','RUN --mount=type=cache,target=/cache --mount=target=/fx make','RUN --mount=type=cache,from=assets,target=/fx make','RUN --mount=type=cache,type=bind,target=/fx make','RUN --mount="type=bind,source=fixtures,target=/fx" make']) {
    writeFileSync(dockerfile,original+'\n'+instruction+'\n');
    assert.throws(()=>captureBuildInputs(repo),error=>error.reason==='unsupported_run_inputs');
  }
  writeFileSync(dockerfile,original+'\nONBUILD ADD . /app\n');
  assert.throws(()=>captureBuildInputs(repo),error=>error.reason==='unsupported_onbuild_inputs');
});

function archiveMountFixture() {
  const repo=buildInputsFixture();
  const dockerfile=`FROM debian:stable AS build
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal
COPY schemas /opt/mar/schemas
FROM scratch AS archive
ADD --checksum=sha256:${'a'.repeat(64)} https://example.invalid/native.tgz /tmp/native.tgz
FROM build AS runtime
RUN --mount=type=bind,from=archive,source=/tmp/native.tgz,target=/tmp/install.tgz test -f /tmp/install.tgz
`;
  writeFileSync(join(repo,'docker/Dockerfile'),dockerfile);
  return {repo,dockerfile};
}

test('build input evidence CLI records checksum-pinned read-only archive stage mounts',()=>{
  const {repo,dockerfile}=archiveMountFixture();
  const recorded=[];
  for(const [checksum,readonly] of [['a',''],['b',',readonly']]) {
    writeFileSync(join(repo,'docker/Dockerfile'),dockerfile.replace('a'.repeat(64),checksum.repeat(64)).replace('target=/tmp/install.tgz ','target=/tmp/install.tgz'+readonly+' '));
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,0,result.stdout+result.stderr);
    assert.equal(report.status,'passed');
    assert.deepEqual(report.stage_bind_inputs,[{stage:'runtime',from:'archive',source:'/tmp/native.tgz',target:'/tmp/install.tgz',sha256:checksum.repeat(64),readonly:true}]);
    assert.ok(report.records.some(record=>record.path==='internal/main.go'));
    recorded.push(report);
  }
  assert.notEqual(recorded[0].inputs_sha256,recorded[1].inputs_sha256);
});

test('build input evidence CLI rejects inherited archive destinations',()=>{
  const {repo,dockerfile}=archiveMountFixture();
  // WORKDIR creates a directory; the subsequent COPYs populate it before ADD.
  const inherited=dockerfile.replace(/FROM (?:build|scratch) AS archive/,'FROM build AS archive')
    .replace('COPY go.mod go.sum ./','WORKDIR /tmp/native.tgz\nCOPY go.mod go.sum ./');
  writeFileSync(join(repo,'docker/Dockerfile'),inherited);
  const {result,report}=runBuildEvidence(repo);
  assert.equal(result.status,1,result.stdout+result.stderr);
  assert.equal(report.failure.reason,'unsupported_run_inputs');
  assert.equal(report.stage_bind_inputs,undefined);
  assert.equal(report.inputs_sha256,undefined);
});

test('build input evidence CLI rejects writable, unproven and modified archive mounts',()=>{
  const {repo,dockerfile}=archiveMountFixture();
  const cases=[
    dockerfile.replace('type=bind,from=archive,','type=bind,'),
    dockerfile.replace('type=bind,from=archive,','from=archive,'),
    ...['build','runtime','external','later'].map(from=>dockerfile.replace('from=archive,','from='+from+',')),
    ...[',rw',',readwrite',',from=build'].map(option=>dockerfile.replace('target=/tmp/install.tgz ','target=/tmp/install.tgz'+option+' ')),
    dockerfile.replace('source=/tmp/native.tgz,','source=/tmp/unknown.tgz,'),
    dockerfile.replace('source=/tmp/native.tgz,','source=/tmp/../tmp/native.tgz,'),
    dockerfile.replace('target=/tmp/install.tgz ','target=relative '),
    dockerfile.replace('FROM build AS runtime','RUN printf changed > /tmp/native.tgz\nFROM build AS runtime'),
    dockerfile.replace('FROM build AS runtime','COPY --from=build /other /tmp/native.tgz\nFROM build AS runtime'),
    dockerfile.replace('FROM build AS runtime',`ADD --checksum=sha256:${'b'.repeat(64)} https://example.invalid/other /tmp/other\nFROM build AS runtime`),
    dockerfile.replace('FROM build AS runtime','FROM build AS archive\nFROM build AS runtime'),
  ];
  for(const source of cases) {
    writeFileSync(join(repo,'docker/Dockerfile'),source);
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,source);
    assert.equal(report.status,'failed');
    assert.ok(['unsupported_run_inputs','unsupported_stage_inputs'].includes(report.failure.reason),source);
    assert.equal(report.records,undefined);
    assert.equal(report.stage_bind_inputs,undefined);
    assert.equal(report.inputs_sha256,undefined);
  }
});

test('build input evidence permits only earlier known stage COPY sources',()=>{
  const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
  const original=readFileSync(dockerfile,'utf8');
  assert.ok(captureBuildInputs(repo).inputs_sha256,'all current stage copies and pinned downloads remain supported');
  for(const instruction of ['COPY --from=assets /input /x','COPY --from=alpine /input /x','COPY --from=muse /input /x','COPY --from=later /input /x\nFROM alpine AS later','COPY --from=build --from=assets /input /x']) {
    writeFileSync(dockerfile,original+'\n'+instruction+'\n');
    assert.throws(()=>captureBuildInputs(repo),error=>error.reason==='unsupported_copy_source');
  }
});

test('build input evidence normalizes instruction case while retaining raw control hashes',()=>{
  const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
  const before=captureBuildInputs(repo);
  writeFileSync(dockerfile,readFileSync(dockerfile,'utf8').replace(/^(FROM|COPY|ADD|RUN)\b/gm,word=>word.toLowerCase()).replace(/ AS /g,' as '));
  const after=captureBuildInputs(repo);
  assert.deepEqual(after.records,before.records);
  assert.notEqual(after.controls.dockerfile_sha256,before.controls.dockerfile_sha256);
  assert.notEqual(after.inputs_sha256,before.inputs_sha256);
});


test('build input evidence rejects Unicode whitespace before it can conceal RUN bind mounts',()=>{
  for(const whitespace of ['\u2003','\u00a0','\u2028']) {
    const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
    writeFileSync(dockerfile,readFileSync(dockerfile,'utf8')+'\nRUN --mount=type=cache,target=/tmp'+whitespace+',type=bind,source=fixtures,target=/fx true\n');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_dockerfile_whitespace'});
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,'unsupported_dockerfile_whitespace');
    assert.equal(report.records,undefined);
    assert.equal(report.inputs_sha256,undefined);
  }
});

test('build input evidence rejects alternative frontend syntax before reporting captured inputs',()=>{
  for(const syntax of ['docker/dockerfile:1-labs','example.invalid/frontend:latest']) {
    const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
    writeFileSync(dockerfile,readFileSync(dockerfile,'utf8').replace('# syntax=docker/dockerfile:1.7','# syntax='+syntax));
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_dockerfile_syntax'});
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,'unsupported_dockerfile_syntax');
    assert.equal(report.records,undefined);
  }
  const repo=buildInputsFixture();
  assert.ok(captureBuildInputs(repo).inputs_sha256,'the current pinned frontend remains supported');
});

test('build input evidence rejects unknown instruction keywords rather than silently omitting them',()=>{
  for(const instruction of ['FIXTURES /fixtures','unknown --mount=type=bind,source=fixtures,target=/fx true']) {
    const repo=buildInputsFixture(), dockerfile=join(repo,'docker/Dockerfile');
    writeFileSync(dockerfile,readFileSync(dockerfile,'utf8')+'\n'+instruction+'\n');
    assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_dockerfile_instruction'});
    const {result,report}=runBuildEvidence(repo);
    assert.equal(result.status,1,result.stderr);
    assert.equal(report.status,'failed');
    assert.equal(report.failure.reason,'unsupported_dockerfile_instruction');
    assert.equal(report.records,undefined);
  }
});


test('website database integration receives the disposable endpoint and its failure blocks qualification',()=>{
  const repo=candidate({docker:'exit 0',go:'exit 0',node:'exit 0',npm:'if [ "$3" = website ]; then\n  if [ "$MAR_TEST_DYNAMODB_ENDPOINT" != http://127.0.0.1:14566 ]; then exit 91; fi\n  exit 17\nfi\nexit 0'});
  const {result,report}=qualify(repo,'local',{MAR_TEST_DYNAMODB_ENDPOINT:''});
  assert.equal(result.status,1);
  assert.equal(report.status,'failed');
  const step=report.steps.find(step=>step.name==='website');
  assert.equal(step.exit,17,'must invoke the public database suite with a usable endpoint');
  assert.equal(report.failure.reason,'step_failed');
  assert.ok(!report.steps.some(step=>step.name==='management-browser'),'must stop after the failed integration boundary');
});

test('build input evidence captures repeated provider schema copies once and retains Dockerfile identity',()=>{
  const repo=buildInputsFixture();
  writeFileSync(join(repo,'schemas/example.json'),'schema input');
  const before=captureBuildInputs(repo);
  writeFileSync(join(repo,'docker/Dockerfile'),readFileSync(join(repo,'docker/Dockerfile'),'utf8')+'\nCOPY schemas /opt/mar/schemas\n');
  const after=captureBuildInputs(repo);
  assert.deepEqual(after.records,before.records);
  assert.notEqual(after.inputs_sha256,before.inputs_sha256);
  assert.notDeepEqual(after.controls,before.controls);
  writeFileSync(join(repo,'docker/Dockerfile'),readFileSync(join(repo,'docker/Dockerfile'),'utf8')+'\nCOPY schemas /different-path\n');
  assert.throws(()=>captureBuildInputs(repo),{reason:'unsupported_copy_roots'});
});

test('empty RUNNER_TEMP and MAR_* artifact overrides fall back to os.tmpdir rather than cwd',()=>{
  const fallbackTmp=mkdtempSync(join(scratch,'empty-env-tmpdir-'));
  const repo=candidate({});
  const qResult=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'native-corpus'],{
    cwd:repo.repo,encoding:'utf8',
    env:{...process.env,PATH:repo.bin,TMPDIR:fallbackTmp,RUNNER_TEMP:'',MAR_QUALIFICATION_ARTIFACT_ROOT:'',MAR_QUALIFICATION_MODEL:''},
  });
  assert.equal(qResult.status,1);
  const directory=qResult.stdout.match(/^Qualification evidence: (.+)$/m)?.[1];
  assert.ok(directory,'must print the retained report directory');
  assert.ok(directory.startsWith(fallbackTmp+'/'),'empty overrides must write to TMPDIR, not cwd');
  assert.equal(existsSync(join(directory,'report.json')),true);
  assert.deepEqual(readdirSync(repo.repo).sort(),['.git','scripts']);

  const buildRepo=buildInputsFixture();
  const evResult=spawnSync(process.execPath,[join(buildRepo,'scripts/ci-build-evidence.mjs')],{
    cwd:buildRepo,encoding:'utf8',timeout:10000,
    env:{...process.env,TMPDIR:fallbackTmp,RUNNER_TEMP:'',MAR_CI_BUILD_EVIDENCE_ROOT:''},
  });
  assert.equal(evResult.status,0,evResult.stderr);
  assert.equal(existsSync(join(fallbackTmp,'ci-build-evidence/build-inputs.json')),true);
  assert.equal(existsSync(join(buildRepo,'ci-build-evidence')),false);
});
