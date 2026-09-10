import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, writeFileSync, symlinkSync } from 'node:fs';
import { join } from 'node:path';
import { createHash } from 'node:crypto';
import { inspectRun } from './review-diagnostics.mjs';

function fixture() {
  mkdirSync('.agent-layer/tmp', {recursive:true});
  const root=mkdtempSync('.agent-layer/tmp/diagnostics-test-');
  writeFileSync(join(root,'run-manifest.json'),JSON.stringify({run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)}));
  const dir=join(root,'providers/grok/review/abcdefghijklmnop/evidence/native');
  mkdirSync(dir,{recursive:true});
  return {root,dir};
}

test('reports verified capture without printing native content',()=>{
  const {root,dir}=fixture(), body=Buffer.from('private native text, not report content\n');
  writeFileSync(join(dir,'000001-stdout'),body);
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',complete:true,native_outcome:'success',exit_code:0,chunks:[{key:'native/000001-stdout',bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}]}));
  const report=inspectRun(root);
  assert.equal(report.captures[0].integrity,'verified');
  assert.equal(report.gaps.length,0);
  assert.ok(!JSON.stringify(report).includes('private native text'));
});

test('corrupt chunks never report verified integrity',()=>{
  const {root,dir}=fixture();
  writeFileSync(join(dir,'000001-stdout'),'wrong');
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',complete:true,chunks:[{key:'native/000001-stdout',bytes:5,sha256:'0'.repeat(64)}]}));
  const report=inspectRun(root);
  assert.equal(report.captures[0].integrity,'not_verified');
  assert.ok(report.gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
});

test('partial captures and symlinks are explicit gaps',()=>{
  const {root,dir}=fixture();
  writeFileSync(join(dir,'000001-stdout'),'partial');
  symlinkSync('/dev/null',join(dir,'000002-stderr'));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason.startsWith('terminal evidence index missing')));
  assert.ok(report.gaps.some(g=>g.reason==='symlink refused'));
});

test('unrecognized terminal evidence index is an explicit gap',()=>{
  for (const index of [{version:'execution-evidence.v0',complete:true,chunks:[]}, {complete:true,chunks:[]}]) {
    const {root,dir}=fixture();
    writeFileSync(join(dir,'000001-stdout'),'partial');
    writeFileSync(join(dir,'index.json'),JSON.stringify(index));
    const report=inspectRun(root);
    assert.equal(report.captures.length,0);
    assert.ok(report.gaps.some(g=>g.reason==='unrecognized terminal evidence index'));
  }
});

test('complete execution_evidence without a downloaded index is a gap',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({
    schema_version:'provider-attempt-manifest.v2',
    provider:'grok',
    provider_attempt_id:'abcdefghijklmnop',
    execution_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/native/index.json',complete:true,size_bytes:2,sha256:'0'.repeat(64)}
  }));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='referenced evidence index missing' || g.reason==='Evidence is not a bounded regular file' || g.reason==='Evidence size/hash mismatch'));
});

test('provider manifest without execution_evidence is a declared gap',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({
    schema_version:'provider-attempt-manifest.v2',
    provider:'grok',
    provider_attempt_id:'abcdefghijklmnop'
  }));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='referenced evidence index missing'));
});

test('incomplete execution_evidence without an index is a declared gap',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({
    schema_version:'provider-attempt-manifest.v2',
    provider:'grok',
    provider_attempt_id:'abcdefghijklmnop',
    execution_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/native/index.json',complete:false,gap:'capture incomplete'}
  }));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='capture incomplete'));
  assert.ok(report.gaps.some(g=>g.reason==='referenced evidence index missing'));
  assert.equal(report.captures.length,0);
});

test('call-log execution_evidence without a downloaded index is a gap',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'call-log'),JSON.stringify([{
    call_id:'extract-0-call-01',
    execution_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/call-01/index.json',complete:true}
  }]));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='referenced evidence index missing' || g.reason==='Evidence is not a bounded regular file'));
});

test('hosted call evidence uses a full S3 key for this run, not a local path',()=>{
  const {root,dir}=fixture();
  const body=Buffer.from(JSON.stringify({version:'execution-evidence.v1',complete:true,chunks:[]}));
  writeFileSync(join(dir,'index.json'),body);
  const ref={path:'runs/abcdefghijklmnop/providers/grok/review/abcdefghijklmnop/evidence/native/index.json',complete:true,size_bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')};
  writeFileSync(join(root,'call-log'),JSON.stringify([{call_id:'extract-0-call-01',execution_evidence:ref}]));
  assert.deepEqual(inspectRun(root).gaps,[]);
  ref.path=ref.path.replace('runs/abcdefghijklmnop/','runs/otherreview00001/');
  writeFileSync(join(root,'call-log'),JSON.stringify([{execution_evidence:ref}]));
  assert.ok(inspectRun(root).gaps.length>0,'must not borrow another run identity');
});

test('deep evidence trees stop with an explicit traversal gap',()=>{
  const {root}=fixture();
  let nested=root;
  for(let i=0;i<129;i++) { nested=join(nested,'n'); mkdirSync(nested); }
  writeFileSync(join(nested,'000001-stdout'),'partial');
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='evidence traversal depth limit reached'));
  assert.equal(report.captures.length,0);
});

test('latency envelope does not add parallel work and exposes process timing',()=>{
  const {root,dir}=fixture();
  const start='2026-09-09T10:00:00Z',end='2026-09-09T10:00:20Z';
  for(const [i,time] of [start,end].entries()) writeFileSync(join(root,`000${i}.json`),JSON.stringify({version:'stage-timing.v1',name:'stage',time}));
  writeFileSync(join(root,'call-log'),JSON.stringify([{completed:'2026-09-09T10:00:10Z'},{completed:'2026-09-09T10:00:15Z'}]));
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',complete:true,native_started:start,native_finished:end,native_elapsed_ms:20000,chunks:[]}));
  const report=inspectRun(root);
  assert.equal(report.latency.observed_elapsed_ms,20000);
  assert.equal(report.latency.after_last_model_call_ms,5000);
  assert.equal(report.captures[0].native_elapsed_ms,20000);
});
