import {test} from 'node:test';
import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import {chmodSync, copyFileSync, existsSync, readFileSync, readdirSync, mkdtempSync, mkdirSync, symlinkSync, truncateSync, writeFileSync} from 'node:fs';
import {resolve, join} from 'node:path';
import {captureBuildInputs} from './ci-build-evidence.mjs';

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

test('candidate identity includes configuration, native recipe inputs and shipped notices',()=>{
  const repo=candidate({});
  const identity=()=>{
    const result=spawnSync(process.execPath,[join(repo.repo,'scripts/qualify.mjs'),'candidate'],{cwd:repo.repo,encoding:'utf8',env:{...process.env,PATH:repo.bin}});
    assert.equal(result.status,0,result.stderr);return result.stdout.trim();
  };
  const before=identity();
  mkdirSync(join(repo.repo,'config'),{recursive:true});
  writeFileSync(join(repo.repo,'config/fixture.json'),'{"fixture":true}');
  const configured=identity();assert.notEqual(configured,before);
  mkdirSync(join(repo.repo,'docs/redistribution'),{recursive:true});
  writeFileSync(join(repo.repo,'docs/redistribution/NOTICE.txt'),'Synthetic notice for identity test');
  assert.notEqual(identity(),configured);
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

function buildInputsFixture({omitModule=false}={}) {
  const parent=join(root,'.agent-layer/tmp/ci-build-evidence');
  mkdirSync(parent,{recursive:true});
  const repo=mkdtempSync(join(parent,'inputs-test-'));
  for(const name of ['cmd','internal','schemas','scripts','docker']) mkdirSync(join(repo,name));
  mkdirSync(join(repo,'docs/redistribution'),{recursive:true});
  writeFileSync(join(repo,'docs/redistribution/NOTICE-test.txt'),'Synthetic notice fixture');
  for(const name of ['.dockerignore','docker/Dockerfile','scripts/ci-build-evidence.mjs','scripts/dockerfile-instructions.mjs']) copyFileSync(join(root,name),join(repo,name));
  if(!omitModule) writeFileSync(join(repo,'go.mod'),'module fixture\n');
  writeFileSync(join(repo,'go.sum'),'');
  writeFileSync(join(repo,'internal/main.go'),'package fixture\n');
  mkdirSync(join(repo,'internal/install'));writeFileSync(join(repo,'internal/install/native-tools.json'),'{"schema":1}');
  return repo;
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
  writeFileSync(join(repo,'internal/assets/legacy.pyo'),'added');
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8'});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
  const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
  assert.equal(result.status,1,result.stderr);
  const raw=readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8');
  const report=JSON.parse(raw);
  assert.equal(report.status,'failed');
  assert.equal(report.failure.reason,'input_byte_limit');
  assert.equal(report.records,undefined);
  assert.equal(report.inputs_sha256,undefined);
  assert.ok(!raw.includes('secret-oversized-source-value'));
});

test('build input evidence CLI retains safe failure evidence and returns nonzero',()=>{
  const repo=buildInputsFixture({omitModule:true});
  const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{
    cwd:repo,encoding:'utf8',env:{...process.env,GH_TOKEN:'secret-env-value'}});
  assert.equal(result.status,1);
  const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
  const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{
    cwd:repo,encoding:'utf8',env:{...process.env,GH_TOKEN:'secret-env-value',GITHUB_EVENT_NAME:'push',GITHUB_REF:'refs/heads/fixture',GITHUB_SHA:'a'.repeat(40)}});
  assert.equal(result.status,0,result.stderr);
  const raw=readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8');
  const report=JSON.parse(raw);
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,0,result.stdout+result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
  const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
  assert.equal(result.status,1,result.stdout+result.stderr);
  const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,source);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
    const result=spawnSync(process.execPath,[join(repo,'scripts/ci-build-evidence.mjs')],{cwd:repo,encoding:'utf8',timeout:10000});
    assert.equal(result.status,1,result.stderr);
    const report=JSON.parse(readFileSync(join(repo,'.agent-layer/tmp/ci-build-evidence/build-inputs.json'),'utf8'));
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
