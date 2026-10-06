import {test} from 'node:test';
import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import {copyFileSync, existsSync, readFileSync, readdirSync, mkdtempSync, mkdirSync, symlinkSync, writeFileSync} from 'node:fs';
import {resolve, join} from 'node:path';

const root=resolve(import.meta.dirname,'..');
const gitPath=spawnSync('sh',['-c','command -v git'],{encoding:'utf8'}).stdout.trim();

// Each case runs a copy of qualify.mjs in its own Git repository with a PATH
// holding only git and the stubs it names, so steps never touch this checkout
// and an absent stub is a real spawn failure.
function candidate(stubs) {
  mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
  const work=mkdtempSync(join(root,'.agent-layer/tmp/qualification-script-test-'));
  const repo=join(work,'repo'), bin=join(work,'bin');
  mkdirSync(join(repo,'scripts'),{recursive:true});
  mkdirSync(bin);
  copyFileSync(join(root,'scripts/qualify.mjs'),join(repo,'scripts/qualify.mjs'));
  assert.equal(spawnSync(gitPath,['init','-q'],{cwd:repo}).status,0);
  symlinkSync(gitPath,join(bin,'git'));
  for(const [name,body] of Object.entries(stubs)) writeFileSync(join(bin,name),'#!/bin/sh\n'+body+'\n',{mode:0o755});
  return {repo,bin};
}

function qualify({repo,bin},mode,env={}) {
  const result=spawnSync(process.execPath,[join(repo,'scripts/qualify.mjs'),mode],{cwd:repo,encoding:'utf8',env:{...process.env,PATH:bin,...env}});
  const directory=result.stdout.match(/^Qualification evidence: (.+)$/m)?.[1];
  assert.ok(directory,'must print the retained report directory');
  return {result,directory,report:JSON.parse(readFileSync(join(directory,'report.json'),'utf8'))};
}

test('candidate inspection reports the same identity as qualification without running steps',()=>{
  const repo=candidate({});
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'candidate'],{
    cwd:repo.repo,encoding:'utf8',env:{...process.env,PATH:repo.bin}});
  assert.equal(result.status,0,result.stderr);
  assert.match(result.stdout,/^[a-f0-9]{64}\n$/);
  assert.equal(existsSync(join(repo.repo,'.agent-layer/tmp')),false,'inspection must not create reports or start services');
  const {report}=qualify(repo,'native-e2e',{MAR_QUALIFICATION_REPOSITORY:''});
  assert.equal(report.candidate,result.stdout.trim());
});

test('candidate inspection outside a Git repository fails by reason without a stack trace',()=>{
  const repo=candidate({});
  const outside=join(repo.repo,'..','outside');
  mkdirSync(join(outside,'scripts'),{recursive:true});
  copyFileSync(join(repo.repo,'scripts/qualify.mjs'),join(outside,'scripts/qualify.mjs'));
  const result=spawnSync(process.execPath,[join(outside,'scripts/qualify.mjs'),'candidate'],{
    cwd:outside,encoding:'utf8',env:{...process.env,PATH:repo.bin,GIT_CEILING_DIRECTORIES:resolve(outside,'..')}});
  assert.equal(result.status,1);
  assert.equal(result.stdout,'');
  assert.equal(result.stderr,'candidate_unidentified: Cannot identify candidate files\n');
  assert.equal(existsSync(join(outside,'.agent-layer')),false);
});

test('an unknown mode prints usage naming every command without creating evidence',()=>{
  const repo=candidate({});
  const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'unknown'],{
    cwd:repo.repo,encoding:'utf8',env:{...process.env,PATH:repo.bin}});
  assert.equal(result.status,2);
  assert.equal(result.stderr,'Usage: node scripts/qualify.mjs candidate|local|native-corpus|native-containers|native-e2e\n');
  assert.equal(existsSync(join(repo.repo,'.agent-layer')),false);
});

test('local qualification never passes the live lifecycle mode to its steps',()=>{
  // Shell builtins only; the stub PATH holds no env or grep.
  const record='if [ -n "${MAR_LIFECYCLE_MODE+x}${MAR_LIFECYCLE_EVIDENCE_DIR+x}" ]; then echo "$0" >> "${0%/*}/lifecycle-env"; fi\nexit 0';
  const repo=candidate({docker:record,go:record,node:record,npm:record});
  const {result}=qualify(repo,'local',{MAR_LIFECYCLE_MODE:'apply',MAR_LIFECYCLE_EVIDENCE_DIR:join(repo.repo,'.agent-layer/tmp/live')});
  assert.equal(result.status,0,result.stderr);
  assert.equal(existsSync(join(repo.bin,'lifecycle-env')),false,'a step saw MAR_LIFECYCLE_* variables');
});

test('unreadable native settings retain a terminal failure report without invoking providers',()=>{
  const repo=candidate({});
  const {result,report}=qualify(repo,'native-containers',{MAR_QUALIFICATION_SETTINGS:join(repo.repo,'missing.json')});
  assert.equal(result.status,1);
  assert.equal(report.status,'failed');
  assert.ok(report.completed);
  assert.deepEqual(report.steps,[],'must not start native or service work');
  assert.equal(report.failure.reason,'missing_prerequisite');
  assert.ok(!result.stderr.includes('at Object.'),'must use the handled failure path');
});

test('a missing prerequisite is reported by reason before any step',()=>{
  const repo=candidate({});
  const {result,report}=qualify(repo,'native-e2e',{MAR_QUALIFICATION_REPOSITORY:''});
  assert.equal(result.status,1);
  assert.deepEqual(report.steps,[]);
  assert.deepEqual(report.failure,{reason:'missing_prerequisite',message:'Missing MAR_QUALIFICATION_REPOSITORY'});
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
  const repo=candidate({docker:'exit 0'});
  const {result,report}=qualify(repo,'local');
  assert.equal(result.status,1);
  const go=report.steps.find(step=>step.name==='go');
  assert.equal(go.error,'ENOENT');
  assert.equal(go.exit,null);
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
  ].map(event=>"'"+JSON.stringify(event)+"'").join(' ');
  // printf is a shell builtin; the stub PATH holds no other tools.
  const repo=candidate({docker:'exit 0',node:'exit 0',npm:'exit 0',go:'if [ "$1" = test ]; then printf \'%s\\n\' '+events+'; fi\nexit 0'});
  const {result,directory,report}=qualify(repo,'local');
  assert.equal(result.status,0,result.stderr);
  assert.equal(report.status,'passed');
  assert.equal(report.failure,undefined);
  const go=report.steps.find(step=>step.name==='go');
  assert.deepEqual(go.skipped,[{package:'example/pkg',test:'TestNeedsDocker'}]);
  assert.ok(readFileSync(join(directory,'go.log'),'utf8').includes('"Action":"skip"'),'raw go test -json output is retained');
});

test('local qualification vets the opt-in live lifecycle test build',()=>{
  const repo=candidate({docker:'exit 0',node:'exit 0',npm:'exit 0',go:'echo "$*" >> "${0%/*}/go-calls"'});
  const {result}=qualify(repo,'local');
  assert.equal(result.status,0,result.stderr);
  assert.ok(readFileSync(join(repo.bin,'go-calls'),'utf8').split('\n').includes('vet -tags live ./internal/install'));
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
