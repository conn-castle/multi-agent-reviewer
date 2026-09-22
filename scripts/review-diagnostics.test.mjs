import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, writeFileSync, symlinkSync, readFileSync } from 'node:fs';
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

test('normalization verifies Agent Layer call captures without inventing a top-level capture',()=>{
  const {root}=fixture();
  const attempt='normalization/ponmlkjihgfedcba', capture=attempt+'/evidence/extract-0-call-01';
  mkdirSync(join(root,capture),{recursive:true});
  const artifact=Buffer.from('private native transcript');
  const kinds=['dispatch-prompt','dispatch-prompt.txt','dispatch-provider.stdout','dispatch-provider.stderr','dispatch-provider.events','dispatch-result.md','dispatch-worker.log','dispatch-dispatch.json','finding-artifact'];
  const chunks=kinds.map((stream,i)=>{
    const key=`runs/abcdefghijklmnop/${capture}/${String(i+1).padStart(6,'0')}-${stream}`;
    writeFileSync(join(root,key.slice('runs/abcdefghijklmnop/'.length)),artifact);
    return {key,stream,bytes:artifact.length,sha256:createHash('sha256').update(artifact).digest('hex')};
  });
  const index=Buffer.from(JSON.stringify({version:'execution-evidence.v1',complete:true,chunks}));
  writeFileSync(join(root,capture,'index.json'),index);
  const ref={path:`runs/abcdefghijklmnop/${capture}/index.json`,complete:true,size_bytes:index.length,sha256:createHash('sha256').update(index).digest('hex')};
  function manifest(calls) {
    const log=Buffer.from(JSON.stringify(calls));
    writeFileSync(join(root,attempt,'call-log'),log);
    writeFileSync(join(root,attempt,'manifest.json'),JSON.stringify({schema_version:'normalization-attempt-manifest.v6',call_log:{path:'call-log',size_bytes:log.length,sha256:createHash('sha256').update(log).digest('hex')}}));
  }
  manifest([{call_id:'extract-0-call-01',execution_evidence:ref}]);
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.captures[0].integrity,'verified');
  assert.equal(report.captures[0].chunks,kinds.length);
  assert.ok(!JSON.stringify(report).includes('private native transcript'));
  // Still reject genuine missing references and corrupt retained content.
  manifest([{call_id:'extract-0-call-01'}]);
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='normalization call evidence missing'));
  manifest([{call_id:'extract-0-call-01',execution_evidence:{...ref,path:ref.path.replace('index.json','missing.json')}}]);
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='referenced evidence index missing'));
  manifest([{call_id:'extract-0-call-01',execution_evidence:ref}]);
  writeFileSync(join(root,capture,'000001-dispatch-prompt'),'corrupt');
  report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
  assert.equal(report.captures[0].integrity,'not_verified');
});

test('invalid normalization call-log identity is rejected before parsing its sibling',()=>{
  const {root}=fixture();
  const attempt='normalization/ponmlkjihgfedcba';
  mkdirSync(join(root,attempt),{recursive:true});
  const body=Buffer.from('not JSON');
  writeFileSync(join(root,attempt,'native-output'),body);
  writeFileSync(join(root,attempt,'manifest.json'),JSON.stringify({schema_version:'normalization-attempt-manifest.v6',call_log:{path:'native-output',size_bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}}));
  const gaps=inspectRun(root).gaps.filter(g=>g.path===attempt+'/manifest.json');
  assert.deepEqual(gaps,[{path:attempt+'/manifest.json',reason:'normalization call-log reference invalid'}]);
});

test('dispatch-only partial captures still report a missing terminal index',()=>{
  const {root,dir}=fixture();
  writeFileSync(join(dir,'000001-dispatch-provider.events'),'partial');
  assert.ok(inspectRun(root).gaps.some(g=>g.reason.startsWith('terminal evidence index missing')));
});

test('retained reconciliation failures surface correlation and missing completion without private text',()=>{
  const {root,dir}=fixture();
  const rel='providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  const record={schema_version:'provider-reconciliation-failure.v1',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed',service:{service:'S3',operation:'PutObject',code:'AccessDenied',http_status:403,request_id:'s3-request',transport:'service',message:'private SDK text'},cause:'private Cause',Environment:{secret:'private token'}};
  writeFileSync(join(root,rel),JSON.stringify(record));
  let report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.equal(report.reconciliations[0].request,'s3-request');
  assert.equal(report.reconciliations[0].correlation,'request-123');
  assert.equal(report.reconciliations[0].service_code,'AccessDenied');
  assert.equal(report.reconciliations[0].workflow_error,'ECS.AccessDeniedException');
  assert.ok(report.gaps.some(g=>g.reason==='provider completion missing after reconciliation failure'));
  assert.ok(!JSON.stringify(report).includes('private'));
  // A later committed outcome preserves the diagnostic history without
  // incorrectly labelling the recovered invocation as missing completion.
  const index=Buffer.from(JSON.stringify({version:'execution-evidence.v1',complete:true,chunks:[]}));
  writeFileSync(join(dir,'index.json'),index);
  writeFileSync(join(root,'providers/grok/review/abcdefghijklmnop/manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'failed',execution_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/native/index.json',complete:true,size_bytes:index.length,sha256:createHash('sha256').update(index).digest('hex')}}));
  report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.equal(report.gaps.length,0);
  writeFileSync(join(root,'providers/grok/review/abcdefghijklmnop/manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',run_id:'ponmlkjihgfedcba',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'failed',execution_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/native/index.json',complete:true,size_bytes:index.length,sha256:createHash('sha256').update(index).digest('hex')}}));
  report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.ok(report.gaps.some(g=>g.reason==='provider attempt run identity invalid'));
  assert.ok(report.gaps.some(g=>g.reason==='provider completion missing after reconciliation failure'));
  record.run_id='ponmlkjihgfedcba';
  writeFileSync(join(root,rel),JSON.stringify(record));
  report=inspectRun(root);
  assert.equal(report.reconciliations.length,0);
  assert.ok(report.gaps.some(g=>g.reason==='reconciliation failure evidence identity invalid'));
});

test('launch attempt bounds stay synchronized across artifact layers',()=>{
  const launch=JSON.parse(readFileSync('schemas/provider-launch-evidence.v1.schema.json','utf8'));
  const failure=JSON.parse(readFileSync('schemas/provider-reconciliation-failure.v1.schema.json','utf8'));
  assert.equal(launch.properties.launch_attempt.maximum,2);
  assert.equal(launch.properties.launch_attempt.minimum,0);
  assert.equal(failure.properties.launch_attempt.maximum,2);
  assert.equal(failure.properties.launch_attempt.minimum,0);
  assert.equal(failure.properties.path.pattern.includes('[0-2]'),true);
});

test('reports verified capture without printing native content',()=>{
  const {root,dir}=fixture(), body=Buffer.from('private native text, not report content\n');
  writeFileSync(join(dir,'000001-stdout'),body);
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',requested_model:'opus',requested_reasoning:'high',requested_review_intensity:'low',complete:true,native_outcome:'success',exit_code:0,chunks:[{key:'native/000001-stdout',bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}]}));
  const report=inspectRun(root);
  assert.equal(report.captures[0].integrity,'verified');
  assert.equal(report.captures[0].requested_model,'opus');
  assert.equal(report.captures[0].requested_reasoning,'high');
  assert.equal(report.captures[0].requested_review_intensity,'low');
  assert.equal(report.gaps.length,0);
  assert.ok(!JSON.stringify(report).includes('private native text'));
});

test('resource evidence reports measurement gaps without exposing arbitrary event data',()=>{
  const {root,dir}=fixture();
  const body=Buffer.from(JSON.stringify({event:'sample',unavailable:['memory.events'],private_text:'DO NOT REPORT'})+'\n');
  writeFileSync(join(dir,'000001-process'),body);
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',complete:true,chunks:[{stream:'process',key:'native/000001-process',bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}]}));
  const report=inspectRun(root);
  assert.deepEqual(report.captures[0].process_diagnostics,{available:true,samples:1,unavailable:['memory.events']});
  assert.equal(report.captures[0].integrity,'verified');
  assert.ok(!JSON.stringify(report).includes('DO NOT REPORT'));
});

test('recovered native interruption stays successful with both invocation diagnostics',()=>{
  const {root,dir}=fixture();
  const chunks=[];
  for(let invocation=1;invocation<=2;invocation++) {
    const name=`00000${invocation}-diagnostic-1`, body=Buffer.from(`private diagnostic ${invocation}\n`);
    writeFileSync(join(dir,name),body);
    chunks.push({invocation,stream:'diagnostic-1',key:`native/${name}`,bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')});
  }
  const invocations=[
    {number:1,started:'2026-09-12T00:00:00Z',finished:'2026-09-12T00:00:02Z',elapsed_ms:2000,exit_code:0,outcome:'native_failed',native_status:'ERROR'},
    {number:2,started:'2026-09-12T00:00:03Z',finished:'2026-09-12T00:00:04Z',elapsed_ms:1000,exit_code:0,outcome:'success',native_status:'SUCCESS'},
  ];
  writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',complete:true,native_outcome:'success',exit_code:0,chunks,invocations}));
  const report=inspectRun(root), capture=report.captures[0];
  assert.equal(capture.integrity,'verified');
  assert.equal(capture.native_outcome,'success');
  assert.deepEqual(capture.invocations.map(i=>i.native_status),['ERROR','SUCCESS']);
  assert.deepEqual(capture.invocations.map(i=>i.elapsed_ms),[2000,1000]);
  assert.deepEqual(capture.uploads.map(i=>i.invocation),[1,2]);
  assert.equal(report.gaps.length,0);
  assert.ok(!JSON.stringify(report).includes('private diagnostic'));
});

test('incomplete capture gaps retain per-invocation offsets',()=>{
  const {root,dir}=fixture();
  writeFileSync(join(dir,'index.json'),JSON.stringify({
    version:'execution-evidence.v1',complete:false,gap:'native record exceeds safe redaction buffer',chunks:[],
    gaps:[
      {reason:'native record exceeds safe redaction buffer',stream:'stdout',offset_bytes:10,invocation:1},
      {reason:'native record exceeds safe redaction buffer',stream:'stdout',offset_bytes:4,invocation:2},
    ]
  }));
  const report=inspectRun(root);
  const captureGap=report.gaps.find(g=>g.reason==='native record exceeds safe redaction buffer');
  assert.ok(captureGap);
  assert.deepEqual(captureGap.details,[
    {reason:'native record exceeds safe redaction buffer',stream:'stdout',offset:10,invocation:1},
    {reason:'native record exceeds safe redaction buffer',stream:'stdout',offset:4,invocation:2},
  ]);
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

test('orchestration manifest verifies launch evidence without inventing native evidence',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/antigravity/review/abcdefghijklmnop');
  const evidence=join(attempt,'evidence/launch');
  mkdirSync(evidence,{recursive:true});
  const body=Buffer.from(JSON.stringify({schema_version:'provider-launch-evidence.v1',run_id:'abcdefghijklmnop',provider:'antigravity',provider_attempt_id:'abcdefghijklmnop',launch_attempt:2,recorded_at:'2026-09-12T04:00:00Z',error:'States.TaskFailed',expected_image:'repo@sha256:'+('a'.repeat(64)),task:{task_arn:'arn:task',stop_code:'TaskFailedToStart',stopped_at:'2026-09-12T03:46:42Z'},ecr_probe:{status:'found',request_id:'request-1',latency_ms:3}}));
  writeFileSync(join(evidence,'2.json'),body);
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({
    schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'antigravity',provider_attempt_id:'abcdefghijklmnop',recorded_by:'orchestration',
    launch_evidence:{path:'providers/antigravity/review/abcdefghijklmnop/evidence/launch/2.json',size_bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}
  }));
  const report=inspectRun(root);
  assert.equal(report.launches.length,1);
  assert.equal(report.launches[0].stop_code,'TaskFailedToStart');
  assert.ok(!report.gaps.some(g=>g.reason==='referenced evidence index missing'));
});

test('legacy orchestration-labelled manifests still require execution evidence',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({
    schema_version:'provider-attempt-manifest.v2',
    provider:'grok',
    provider_attempt_id:'abcdefghijklmnop',
    recorded_by:'orchestration',
    launch_evidence:{path:'providers/grok/review/abcdefghijklmnop/evidence/launch/0.json',size_bytes:2,sha256:'0'.repeat(64)}
  }));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='referenced evidence index missing'));
  assert.equal(report.launches.length,0);
});

test('invalid run-manifest is a gap not a crash',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'run-manifest.json'),'{');
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'failed'}));
  const report=inspectRun(root);
  assert.ok(report.gaps.length>0);
  assert.ok(report.gaps.some(g=>g.reason==='provider attempt run identity invalid' || g.reason==='evidence missing or invalid' || g.reason==='No verified preparation snapshot in downloaded evidence'));
});

test('undefined run identities do not satisfy provider completion matching',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'run-manifest.json'),JSON.stringify({head_commit:'a'.repeat(40)}));
  const rel='providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  writeFileSync(join(root,rel),JSON.stringify({schema_version:'provider-reconciliation-failure.v1',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed'}));
  writeFileSync(join(root,'providers/grok/review/abcdefghijklmnop/manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'failed'}));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='provider completion missing after reconciliation failure') || report.gaps.some(g=>g.reason==='reconciliation failure evidence identity invalid'));
});

test('orchestration manifest rejects launch evidence linked to another run',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/antigravity/review/abcdefghijklmnop');
  const evidence=join(attempt,'evidence/launch');
  mkdirSync(evidence,{recursive:true});
  const body=Buffer.from(JSON.stringify({schema_version:'provider-launch-evidence.v1',run_id:'wrongrunidentity0',provider:'antigravity',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0}));
  writeFileSync(join(evidence,'0.json'),body);
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'antigravity',provider_attempt_id:'abcdefghijklmnop',recorded_by:'orchestration',launch_evidence:{path:'providers/antigravity/review/abcdefghijklmnop/evidence/launch/0.json',size_bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}}));
  const report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='referenced launch evidence missing'));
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
