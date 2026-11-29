import { after, test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, writeFileSync, symlinkSync, readFileSync, renameSync, rmSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { createHash } from 'node:crypto';
import { gzipSync } from 'node:zlib';
import { inspectRun } from './review-diagnostics.mjs';

const scratch=mkdtempSync(join(tmpdir(),'mar-diagnostics-test-'));
after(()=>rmSync(scratch,{recursive:true,force:true}));

function fixture(bucketLayout = false) {
  const download=mkdtempSync(join(scratch,'diagnostics-test-'));
  const root=bucketLayout ? join(download,'runs','abcdefghijklmnop') : download;
  mkdirSync(root,{recursive:true});
  putPrepare(root);
  return {root,download};
}

function putPrepare(root, fields={}) {
  const manifest={schema_version:'run-manifest.v2',run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40),
    artifacts:[{path:'checkout.tar.gz',size_bytes:3,sha256:'c'.repeat(64)},{path:'diff.patch',size_bytes:0,sha256:sha('')}],
    ...fields};
  const raw=Buffer.from(JSON.stringify(manifest));
  put(root,'prepare/result.json.gz',gzipSync(JSON.stringify({
    schema_version:'prepare-result.v1',run_manifest:raw.toString('base64'),measurements:{events:[]},diff:'',
  })));
  return raw;
}


test('offline diagnostics reads workflow facts from the generation-zero end record',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='execution-end/0-0.json';
  const manifest=putPrepare(root,{schema_version:'run-manifest.v2',run_id:run,head_commit:'a'.repeat(40)});
  const time='2026-11-22T12:00:00Z';
  const description={schema_version:'review-description.v1',source:'github_preparation',observed_at:time,
    run_manifest:{path:'run-manifest.json',size_bytes:manifest.length,sha256:createHash('sha256').update(manifest).digest('hex')},
    title:'  Fork <change> ü  ',author_id:2**53,author_login:'octocat',head_ref:'topic/fork',base_ref:'main',
    base_repository:'acme/widget',unavailable:{head_repository:'not_reported'}};
  const instance={reviewer_id:'grok',provider:'grok',attempt_id:'grok000000000000',reconciliation:'recorded',
    extraction:'failed',extraction_report_error:'Lambda.ServiceException'};
  const end={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'SUCCEEDED',
    tasks:[],control_states:[],execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+run,review_description:description,
    history:[
      {id:1,previous:0,type:'ExecutionStarted',time},
      {id:2,previous:1,type:'TaskStateEntered',state:'ReviewMachineReportJoined',time,join_results:{received_count:1,instances:[instance]}},
      {id:3,previous:2,type:'ExecutionSucceeded',time},
    ]};
  put(root,path,end);
  let report=inspectRun(root);
  assert.deepEqual(report.review_description,{path,...description});
  assert.equal(report.workflow.path,path);
  assert.equal(report.workflow.tasks[0].state,'ReviewMachineReportJoined');
  assert.equal(report.joins.length,1);
  assert.equal(report.joins[0].decision,'passed');
  assert.equal(report.joins[0].expected,1);
  assert.equal(report.joins[0].received,1);
  assert.equal(report.joins[0].instances[0].extraction_report_error,'Lambda.ServiceException');
  assert.deepEqual(report.gaps,[]);
  const recoveredPath='execution-end/0-1.json';
  const redrive={...end,status:'SUCCEEDED',redrive_count:1,history:[
    end.history[0],
    {...end.history[1],join_results:undefined,unavailable:{join_results:'execution_data_truncated'}},
    {...end.history[2],type:'ExecutionFailed'},
    {id:4,previous:3,type:'ExecutionRedriven',time},
    {id:5,previous:4,type:'ExecutionSucceeded',time},
  ]};
  put(root,recoveredPath,redrive);
  report=inspectRun(root);
  assert.deepEqual(report.review_description,{path,...description});
  assert.equal(report.joins[0].path,path);
  assert.deepEqual(report.gaps,[]);
  put(root,recoveredPath,{...redrive,review_description:{...description,title:'Conflicting observation'}});
  report=inspectRun(root);
  assert.equal(report.review_description,undefined);
  assert.deepEqual(report.gaps.map(g=>g.reason),['conflicting descriptions','conflicting descriptions']);
  put(root,recoveredPath,redrive);
  for(const invalid of [{...description,title:'line\nbreak'}, {...description,unavailable:{head_repository:'made_up'}}]) {
    put(root,path,{...end,review_description:invalid});
    assert.deepEqual(inspectRun(root).review_description,{path:recoveredPath,...description});
    assert.ok(inspectRun(root).gaps.some(g=>g.path===path && g.reason.includes('binding')));
  }
  put(root,path,{...end,review_description:{...description,run_manifest:{...description.run_manifest,sha256:'b'.repeat(64)}}});
  report=inspectRun(root);
  assert.deepEqual(report.review_description,{path:recoveredPath,...description});
  assert.ok(report.gaps.some(g=>g.path===path && g.reason.includes('binding')));
});

test('offline workflow timings use the longest cut of each execution',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', time='2026-11-22T12:00:00Z';
  const prefix='arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:';
  const first={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'FAILED',
    tasks:[],control_states:[],execution_arn:prefix+run,history:[
      {id:1,previous:0,type:'ExecutionStarted',time},
      {id:2,previous:1,type:'TaskStateEntered',state:'ReviewMachineCodexReview1',reviewer:'codex',time},
      {id:3,previous:2,type:'TaskFailed',time},
      {id:4,previous:3,type:'ExecutionFailed',time},
    ]};
  const redrive={...first,redrive_count:1,history:[...first.history,
    {id:5,previous:4,type:'ExecutionRedriven',time},{id:6,previous:5,type:'ExecutionFailed',time}
  ]};
  const resumed={...first,generation:1,status:'SUCCEEDED',execution_arn:prefix+'resume-'+run+'-1',history:[
    {id:1,previous:0,type:'ExecutionStarted',time},
    {id:2,previous:1,type:'TaskStateEntered',state:'ReviewMachineExtract',reviewer:'grok',time},
    {id:3,previous:2,type:'TaskScheduled',time},
    {id:4,previous:3,type:'TaskSubmitted',time},
    {id:5,previous:4,type:'TaskStarted',time:'2026-11-22T12:00:01Z'},
    {id:6,previous:5,type:'TaskSucceeded',time:'2026-11-22T12:00:03Z'},
    {id:7,previous:6,type:'ExecutionSucceeded',time:'2026-11-22T12:00:04Z'},
  ]};
  put(root,'execution-end/0-0.json',first);
  put(root,'execution-end/0-1.json',redrive);
  put(root,'execution-end/1-0.json',resumed);
  const report=inspectRun(root);
  assert.deepEqual(report.workflows.map(({path,generation,attempt,execution_arn})=>({path,generation,attempt,execution_arn})),[
    {path:'execution-end/0-1.json',generation:0,attempt:1,execution_arn:first.execution_arn},
    {path:'execution-end/1-0.json',generation:1,attempt:0,execution_arn:resumed.execution_arn},
  ]);
  assert.deepEqual(report.workflow,{path:'execution-end/0-1.json',tasks:report.workflows[0].tasks});
  assert.equal(report.workflow.tasks[0].state,'ReviewMachineCodexReview1');
  assert.equal(report.workflow.tasks[0].outcome,'failed');
  assert.equal(report.workflows[1].tasks[0].state,'ReviewMachineExtract');
  assert.equal(report.workflows[1].tasks[0].started_to_completed_ms,2000);
  assert.deepEqual(report.gaps,[]);
});

test('Publish diagnostics reads committed fixture facts without rounding the ID or time',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='publish/0-0/result.json';
  const id='4611686018427387905', url='https://example.invalid/reviews/'+run;
  const time='2026-11-22T12:00:00.123456Z';
  const body={schema_version:'publish-result.v2',run_id:run,generation:0,redrive_count:0,outcome:'skipped',
    classification:'success',fixture:true,github_review_id:id,github_review_url:url,publisher_login:'fixture',
    finalized_at:time,history_run_id:run,marker:`<!-- mar-review run="${run}" -->`,
    measurements:{events:[{version:'stage-timing.v1',stage:'finalize',run_id:run,name:'stage',phase:'completed',time,elapsed_ms:12}]}};
  put(root,path,body);
  put(root,'publish/0-1/result.json',{...body,redrive_count:1,outcome:'published',fixture:false,github_review_id:'451',
    github_review_url:'https://example.invalid/reviews/451',publisher_login:'mar-test',finalized_at:'2024-02-29T12:00:00Z'});
  const report=inspectRun(root);
  assert.equal(report.version,'review-diagnostics.v3');
  assert.deepEqual(report.gaps,[]);
  const [synthetic, real]=report.publish_results;
  assert.deepEqual([synthetic.fixture_review_id,synthetic.fixture_review_url,synthetic.fixture_publisher_login,synthetic.finalized_at],
    [id,url,'fixture',time]);
  assert.deepEqual([synthetic.github_review_id,synthetic.github_review_url,synthetic.publisher_login],
    [undefined,undefined,undefined]);
  assert.deepEqual([real.github_review_id,real.github_review_url,real.publisher_login,real.finalized_at],
    ['451','https://example.invalid/reviews/451','mar-test','2024-02-29T12:00:00Z']);

  for (const fields of [
    ...['2026-02-30T12:00:00Z','2026-11-22T24:00:00Z','2026-11-22T12:00:00+00:00',
      '2026-11-22T12:00:00.1234567Z','0001-01-01T00:00:00.000000Z','0000-01-01T00:00:00Z'].map(finalized_at=>({finalized_at})),
    {github_review_url:url+'\0'}, {publisher_login:'fixture\0'}, {GitHub_Review_URL:'x'},
  ]) {
    put(root,path,{...body,...fields});
    const invalid=inspectRun(root);
    assert.deepEqual(invalid.publish_results.map(r=>r.github_review_id),['451']);
    assert.deepEqual(invalid.gaps,[{path,reason:'publish result identity or schema invalid'}]);
  }
});

test('Publish diagnostics requires exact field names and rejects an empty history ID',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='publish/0-0/result.json';
  const body={schema_version:'publish-result.v2',run_id:run,generation:0,redrive_count:0,outcome:'failed',
    classification:'finalizer_failed',failure_phase:'database',
    measurements:{events:[{version:'stage-timing.v1',stage:'finalize',run_id:run,name:'stage',phase:'completed',
      time:'2026-11-22T12:00:00Z',elapsed_ms:12}],
      task:{version:'task-timing.v1',TaskARN:'arn:aws:ecs:us-east-1:123456789012:task/cluster/publish',
        Containers:[{KnownStatus:'RUNNING'}]}},
    resources:{sample_count:3,Fixture:12,nested:{History_Run_ID:'free form'}}};
  put(root,path,body);
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.publish_results.map(r=>[r.outcome,r.history_run_id,r.resources.sample_count]),
    [['failed',undefined,3]]);
  for (const [location,key,value] of [
    [[], 'Schema_Version','unknown-publish-schema'],
    [[], 'Fixture',true],
    [[], 'History_Run_ID',run],
    [[], 'history_run_id',''],
    [['measurements'], 'Events',[]],
    [['measurements','events',0], 'Elapsed_MS',12],
    [['measurements','task'], 'taskarn','arn:aws:ecs:us-east-1:123456789012:task/cluster/other'],
    [['measurements','task','Containers',0], 'knownstatus','STOPPED'],
  ]) {
    const alias=structuredClone(body);
    location.reduce((current,member)=>current[member],alias)[key]=value;
    put(root,path,alias);
    const invalid=inspectRun(root);
    assert.deepEqual(invalid.publish_results,[]);
    assert.deepEqual(invalid.gaps,[{path,reason:'publish result identity or schema invalid'}]);
  }
});

test('v2 reconciliation failures surface the reviewer instance and bounded authored detail',()=>{
  const {root}=fixture();
  const rel='review/grok/grok-strict/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'review/grok/grok-strict/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  const record={schema_version:'provider-reconciliation-failure.v2',run_id:'abcdefghijklmnop',provider:'grok',reviewer_id:'grok-strict',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed',detail:'provider attempt manifest could not be written',service:{service:'S3',operation:'PutObject',code:'AccessDenied',http_status:403,request_id:'s3-request',transport:'service'}};
  writeFileSync(join(root,rel),JSON.stringify(record));
  let report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.equal(report.reconciliations[0].reviewer_id,'grok-strict');
  assert.equal(report.reconciliations[0].detail,'provider attempt manifest could not be written');
  assert.equal(report.reconciliations[0].code,'manifest_write_failed');
  assert.ok(!report.gaps.some(g=>g.reason==='reconciliation failure evidence identity invalid'));
  assert.ok(!report.gaps.some(g=>g.reason==='reconciliation failure detail missing or invalid'));
  // The detail is required: one that is absent or not bounded authored text
  // is withheld, not printed, and named as a gap.
  for(const detail of [undefined,'line one\nline two','x'.repeat(2049),'',{text:'private'}]) {
    writeFileSync(join(root,rel),JSON.stringify({...record,detail}));
    report=inspectRun(root);
    assert.equal(report.reconciliations.length,1);
    assert.equal(report.reconciliations[0].detail,undefined);
    assert.ok(report.gaps.some(g=>g.path===rel && g.reason==='reconciliation failure detail missing or invalid'));
    assert.ok(!JSON.stringify(report).includes('private'));
  }

});

test('launch attempt bounds stay synchronized across artifact layers',()=>{
  const launch=JSON.parse(readFileSync('schemas/provider-launch-evidence.v1.schema.json','utf8'));
  const failure=JSON.parse(readFileSync('schemas/provider-reconciliation-failure.v2.schema.json','utf8'));
  assert.equal(launch.properties.launch_attempt.maximum,2);
  assert.equal(launch.properties.launch_attempt.minimum,0);
  assert.equal(failure.properties.launch_attempt.maximum,2);
  assert.equal(failure.properties.launch_attempt.minimum,0);
  assert.equal(failure.properties.path.pattern.includes('[0-2]'),true);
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

const sha=body=>createHash('sha256').update(body).digest('hex');
function put(root,path,body) {
  mkdirSync(join(root,path,'..'),{recursive:true});
  const bytes=Buffer.isBuffer(body)?body:Buffer.from(typeof body==='string'?body:JSON.stringify(body));
  writeFileSync(join(root,path),bytes);
  return {path,size_bytes:bytes.length,sha256:sha(bytes)};
}
const attempt='codexattempt0001';
test('the CLI names the failure code when a run directory cannot be inspected',()=>{
  const script=join(import.meta.dirname,'review-diagnostics.mjs');
  const result=spawnSync(process.execPath,[script,join(scratch,'diagnostics-test-missing-run')],{encoding:'utf8'});
  assert.equal(result.status,2);
  const record=JSON.parse(result.stderr.trim());
  assert.equal(record.msg,'review_diagnostics_failed');
  assert.equal(record.reason,'inspection_failed');
  assert.equal(record.error_code,'ENOENT');
});


test('offline diagnostics shows each execution ending and joins ECS stop facts by ARN',()=>{
  const {root,download}=fixture(true);
  putPrepare(root,{schema_version:'run-manifest.v2',run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)});
  const task='arn:aws:ecs:us-east-1:123456789012:task/review/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
  const machine='arn:aws:states:us-east-1:123456789012:stateMachine:review';
  const execution='arn:aws:states:us-east-1:123456789012:execution:review:resume-abcdefghijklmnop-2';
  const taskDigest=createHash('sha256').update(task).digest('hex');
  const stopPath='ecs-stop-reports/'+taskDigest+'.json';
  const reportWithout=inspectRun(root);
  assert.deepEqual(reportWithout.stop_reports,[]);
  assert.deepEqual(reportWithout.execution_ends,[]);
  put(download,stopPath,{schema_version:'ecs-stop-report.v1',cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:task,
    task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',group:execution,
    stop_code:'EssentialContainerExited',exit_code:0,stopped_reason:'essential_container_exited',container_reason:'CannotPullContainerError',
    created_at:'2026-11-20T11:00:00Z',started_at:'2026-11-20T11:01:00Z',pull_started_at:'2026-11-20T11:00:15Z',
    pull_stopped_at:'2026-11-20T11:00:45Z',stopping_at:'2026-11-20T11:02:00Z',stopped_at:'2026-11-20T11:02:01Z',overrides:'PRIVATE_TOKEN'});
  const ending={schema_version:'execution-end.v1',run_id:'abcdefghijklmnop',execution_arn:execution,execution_name:'resume-abcdefghijklmnop-2',
    state_machine_arn:machine,status:'SUCCEEDED',redrive_count:0,started_at:'2026-11-20T11:00:00Z',stopped_at:'2026-11-20T11:02:02Z',
    history:[{id:1,previous:0,type:'TaskStateEntered',state:'Step (retry) #2',time:'2026-11-20T11:00:00Z',input:'PRIVATE_TOKEN'},
      {id:2,previous:1,type:'TaskSubmitted',time:'2026-11-20T11:00:01Z',unavailable:{reviewer:'withheld',state:'withheld'}},
      {id:3,previous:2,type:'TaskFailed',time:'2026-11-20T11:00:02Z',error:'States.TaskFailed'},
      {id:4,previous:2,type:'TaskSucceeded',time:'2026-11-20T11:00:03Z',task_arn:task,committed_result_sha256:'ab'.repeat(32)},
      {id:5,previous:2,type:'TaskSucceeded',time:'2026-11-20T11:00:04Z',
        unavailable:{task_arn:'execution_data_truncated',committed_result_sha256:'execution_data_truncated'}}],
    tasks:[{task_arn:task,state:'ReviewMachineFinalize',launch_ordinal:0,submitted_event_id:2}],control_states:[],
    unavailable:{error:'not_reported',cause:'not_reported',admission_outcome:'not_applicable'}};
  put(root,'execution-end/2-0.json',{...ending,generation:2});
  // A redriven execution keeps one record per terminal attempt.
  const original={...ending,execution_arn:'arn:aws:states:us-east-1:123456789012:execution:review:abcdefghijklmnop',execution_name:'abcdefghijklmnop'};
  put(root,'execution-end/0-1.json',{...original,generation:0,redrive_count:1,
    history:[...ending.history,{id:6,previous:5,type:'ExecutionRedriven',time:'2026-11-20T11:01:30Z'}]});
  put(root,'execution-end/0-0.json',{...original,generation:0,status:'FAILED',error:'States.TaskFailed',cause:'PRIVATE_TOKEN'});
  // An attempt number its history does not reach, and a record naming
  // another execution than its generation's, are gaps rather than endings.
  put(root,'execution-end/0-3.json',{...original,generation:0,redrive_count:undefined});
  put(root,'execution-end/1-0.json',{...ending,generation:1});
  // Half a callback binding is a gap, as in the recorder's reader.
  const half=(row,index)=>{
    const history=structuredClone(ending.history);
    history[index]={...history[index],...row};
    return {...ending,generation:2,redrive_count:1,history:[...history,{id:6,previous:5,type:'ExecutionRedriven',time:'2026-11-20T11:01:30Z'}]};
  };
  put(root,'execution-end/2-1.json',half({task_arn:undefined},3));
  put(root,'execution-end/2-2.json',{...half({unavailable:{task_arn:'not_reported'}},4),redrive_count:2,
    history:[...half({unavailable:{task_arn:'not_reported'}},4).history,{id:7,previous:6,type:'ExecutionRedriven',time:'2026-11-20T11:01:40Z'}]});
  // A stop report from another run's execution is not this run's task.
  const foreignTask='arn:aws:ecs:us-east-1:123456789012:task/review/dddddddddddddddddddddddddddddddd';
  put(download,'ecs-stop-reports/'+createHash('sha256').update(foreignTask).digest('hex')+'.json',{schema_version:'ecs-stop-report.v1',
    cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:foreignTask,
    task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',
    group:'arn:aws:states:us-east-1:123456789012:execution:review:resume-ponmlkjihgfedcba-2',stopped_at:'2026-11-20T11:02:01Z',
    unavailable:{stop_code:'not_reported',exit_code:'not_reported',container_reason:'not_reported',stopped_reason:'not_reported'}});
  const report=inspectRun(root);
  assert.deepEqual(report.execution_ends.map(e=>[e.generation,e.attempt,e.status]),[[0,0,'FAILED'],[0,1,'SUCCEEDED'],[2,0,'SUCCEEDED']]);
  assert.equal(report.stop_reports.length,1);
  assert.equal(report.unrelated_stop_reports,1);
  assert.equal(report.execution_ends[2].tasks[0].task_arn,report.stop_reports[0].task_arn);
  assert.equal(report.execution_ends[2].tasks[0].launch_ordinal,0);
  assert.equal(report.execution_ends[2].history[0].previous,0);
  assert.equal(report.execution_ends[2].history[0].state,'Step (retry) #2');
  assert.equal(report.execution_ends[2].history[2].error,'States.TaskFailed');
  assert.deepEqual([report.execution_ends[2].history[3].task_arn,report.execution_ends[2].history[3].committed_result_sha256],[task,'ab'.repeat(32)]);
  assert.deepEqual(report.execution_ends[2].history[4].unavailable,{task_arn:'execution_data_truncated',committed_result_sha256:'execution_data_truncated'});
  assert.equal(report.execution_ends[2].redrive_count,0);
  assert.equal(report.stop_reports[0].exit_code,0);
  assert.equal(report.stop_reports[0].stopped_reason,'essential_container_exited');
  assert.equal(report.stop_reports[0].container_reason,'CannotPullContainerError');
  assert.equal(report.stop_reports[0].pull_stopped_at,'2026-11-20T11:00:45Z');
  assert.equal(report.stop_reports[0].stopping_at,'2026-11-20T11:02:00Z');
  assert.ok(!('unavailable' in JSON.parse(JSON.stringify(report.stop_reports[0]))),'a report with every fact names no gaps');
  assert.ok(!JSON.stringify(report).includes('PRIVATE_TOKEN'));
  assert.deepEqual(report.execution_ends[2].history[1].unavailable,{reviewer:'withheld',state:'withheld'});
  assert.deepEqual([...report.gaps].sort((a,b)=>a.path.localeCompare(b.path)),[{path:'execution-end/0-3.json',reason:'execution end record identity or schema invalid'},
    {path:'execution-end/1-0.json',reason:'execution end record names another execution than its run and generation'},
    {path:'execution-end/2-1.json',reason:'execution end record identity or schema invalid'},
    {path:'execution-end/2-2.json',reason:'execution end record identity or schema invalid'}]);
  for (const name of ['0-3','1-0','2-1','2-2']) rmSync(join(root,'execution-end/'+name+'.json'));

  const uncategorised='arn:aws:ecs:us-east-1:123456789012:task/review/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb';
  const other='ecs-stop-reports/'+createHash('sha256').update(uncategorised).digest('hex')+'.json';
  const base={schema_version:'ecs-stop-report.v1',cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',
    task_arn:uncategorised,task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',group:execution,
    stopped_at:'2026-11-20T11:02:01Z',unavailable:{container_reason:'not_categorised'}};
  put(download,other,base);
  assert.equal(inspectRun(root).stop_reports.find(stop=>stop.path===other).unavailable.container_reason,'not_categorised');
  // A task stopped because its Step Functions state was aborted.
  put(download,other,{...base,stop_code:'UserInitiated',stopped_reason:'task_state_aborted'});
  assert.equal(inspectRun(root).stop_reports.find(stop=>stop.path===other).stopped_reason,'task_state_aborted');
  put(download,other,base);
  const invalid=fixture().root;
  put(invalid,other,{...base,container_reason:'CannotPullContainerError: PRIVATE'});
  assert.deepEqual(inspectRun(invalid).stop_reports,[]);

});

test('offline diagnostics lists a stop report with a gap when the run identity is unknown',()=>{
  const task='arn:aws:ecs:us-east-1:123456789012:task/review/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';
  const path='ecs-stop-reports/'+createHash('sha256').update(task).digest('hex')+'.json';
  const {root}=fixture();
  rmSync(join(root,'prepare/result.json.gz'));
  put(root,path,{schema_version:'ecs-stop-report.v1',cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:task,
    task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',
    group:'arn:aws:states:us-east-1:123456789012:execution:review:ponmlkjihgfedcba',stopped_at:'2026-11-20T11:02:01Z'});
  const report=inspectRun(root);
  assert.deepEqual(report.stop_reports.map(stop=>stop.task_arn),[task]);
  assert.equal(report.unrelated_stop_reports,0);
  assert.ok(report.gaps.some(gap=>gap.path===path && gap.reason==='run identity unknown; ECS stop report not matched to the run'));
});

test('offline diagnostics refuses symlinked bucket-level stop prefixes',()=>{
  const {root,download}=fixture(true);
  symlinkSync('runs',join(download,'ecs-stop-reports'),'dir');
  const report=inspectRun(root);
  assert.deepEqual(report.stop_reports,[]);
  assert.deepEqual(report.gaps,[{path:'ecs-stop-reports',reason:'symlink refused'}]);
});

test('offline diagnostics refuses an ECS stop report without a valid stop time',()=>{
  const task='arn:aws:ecs:us-east-1:123456789012:task/review/cccccccccccccccccccccccccccccccc';
  const taskDigest=createHash('sha256').update(task).digest('hex');
  const identityFields={cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:task,
    group:'arn:aws:states:us-east-1:123456789012:execution:review:abcdefghijklmnop',task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',
    stop_code:'EssentialContainerExited'};
  const path='ecs-stop-reports/'+taskDigest+'.json';
  const body={schema_version:'ecs-stop-report.v1',...identityFields};
  const {root:valid}=fixture();
  put(valid,path,{...body,stopped_at:'2026-11-20T11:02:01Z'});
  assert.deepEqual(inspectRun(valid).stop_reports.map(stop=>stop.stopped_at),['2026-11-20T11:02:01Z']);
  for(const [name,stoppedAt] of [['absent',undefined],['empty',''],['not a time','yesterday'],['impossible date','2026-13-45T99:99:99Z'],['not a string',1763636521]]) {
    const {root}=fixture();
    put(root,path,{...body,stopped_at:stoppedAt});
    const report=inspectRun(root);
    assert.deepEqual(report.stop_reports,[],name);
    assert.deepEqual(report.gaps,[{path,reason:'ECS stop report identity or schema invalid'}],name);
  }
});

test('execution ends require a manifest or a matching downloaded run path',()=>{
  const version='execution-end.v1', run='abcdefghijklmnop', foreign='ponmlkjihgfedcba';
  const {root}=fixture(), downloaded=join(root,'runs',run), arbitrary=join(root,'arbitrary');
  function body(run_id) {
    return {tasks:[],control_states:[],schema_version:version,run_id,generation:0,redrive_count:0,status:'SUCCEEDED',history:[],
      execution_arn:'arn:aws:states:us-east-1:123456789012:execution:Review:'+run_id};
  }
  put(arbitrary,'execution-end/0-0.json',body(run));
  assert.deepEqual(inspectRun(arbitrary).execution_ends,[]);
  put(downloaded,'execution-end/0-0.json',body(foreign));
  assert.deepEqual(inspectRun(downloaded).execution_ends,[]);
  put(downloaded,'execution-end/0-0.json',body(run));
  assert.equal(inspectRun(downloaded).execution_ends[0].run_id,run);
  // The record's redrive count must name the attempt in its key.
  put(downloaded,'execution-end/0-1.json',{...body(run),redrive_count:0});
  assert.deepEqual(inspectRun(downloaded).execution_ends.map(e=>e.attempt),[0]);
});

function prepareEvidenceFixture({root}=fixture(true)) {
  const run='abcdefghijklmnop';
  const head='a'.repeat(40), base='b'.repeat(40);
  const diff=Buffer.from('diff --git a/readme b/readme\n');
  const checksum=bytes=>createHash('sha256').update(bytes).digest('hex');
  const manifest=Buffer.from(JSON.stringify({
    schema_version:'run-manifest.v2', run_id:run, head_commit:head, base_commit:base, repository:{id:1},
    artifacts:[{path:'checkout.tar.gz',size_bytes:3,sha256:'c'.repeat(64)},
      {path:'diff.patch',size_bytes:diff.length,sha256:checksum(diff)}],
  },null,2)+'\n');
  const resultPath='prepare/result.json.gz';
  const result=join(root,resultPath), observed='2026-11-22T12:00:00Z';
  const task='arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef';
  const body={schema_version:'prepare-result.v1',run_manifest:manifest.toString('base64'),
    measurements:{events:[{version:'stage-timing.v1',run_id:run,stage:'prepare',name:'commit_snapshot',
      phase:'completed',time:observed,duration_ms:17,outcome:'success'}],
    task:{version:'task-timing.v1',TaskARN:task,PullStartedAt:observed,Containers:[{StartedAt:observed}]}},
    diff:diff.toString('base64')};
  mkdirSync(join(root,'prepare'),{recursive:true});
  writeFileSync(result,gzipSync(JSON.stringify(body)));
  return {root, result, resultPath, observed, task, manifest, checksum, head, body};
}

test('offline diagnostics verifies the embedded run manifest, diff and Prepare timings',()=>{
  const {root, result, resultPath, observed, task, manifest, checksum, head, body}=prepareEvidenceFixture();
  const description={schema_version:'review-description.v1',source:'github_preparation',observed_at:observed,
    run_manifest:{path:'run-manifest.json',size_bytes:manifest.length,sha256:checksum(manifest)},
    title:'Synthetic title',unavailable:{author_id:'not_reported',author_login:'not_reported',
      head_ref:'not_reported',base_ref:'not_reported',head_repository:'not_reported',base_repository:'not_reported'}};
  const endPath='execution-end/0-0.json', run='abcdefghijklmnop';
  put(root,endPath,{schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'SUCCEEDED',
    execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+run,
    tasks:[],control_states:[],history:[],review_description:description});
  const recorded=inspectRun(root);
  assert.deepEqual(recorded.gaps,[]);
  assert.deepEqual(recorded.review_description,{path:endPath,...description});
  assert.equal(recorded.head,head);
  assert.equal(recorded.stages[0].duration_ms,17);
  assert.equal(recorded.tasks[0].task,task);
  assert.equal(recorded.tasks[0].pull_started,observed);

  writeFileSync(result,gzipSync(JSON.stringify({...body,diff:Buffer.from('another diff').toString('base64')})));
  const corrupt=inspectRun(root);
  assert.equal(corrupt.head,undefined);
  assert.ok(corrupt.gaps.some(g=>g.path===resultPath && g.reason.includes('invalid')));
});

test('offline diagnostics requires one complete gzip member for Prepare',()=>{
  const {root,result,resultPath}=prepareEvidenceFixture();
  const valid=readFileSync(result);
  const empty=gzipSync(Buffer.alloc(0));
  const corrupt=Buffer.from(valid);
  corrupt[corrupt.length-8]^=1;
  for(const bytes of [
    Buffer.concat([valid,empty]),
    Buffer.concat([empty,valid]),
    Buffer.concat([valid,Buffer.from([0])]),
    Buffer.concat([valid,Buffer.from('trailing')]),
    corrupt,
  ]) {
    writeFileSync(result,bytes);
    const report=inspectRun(root);
    assert.equal(report.head,undefined);
    assert.ok(report.gaps.some(g=>g.path===resultPath && g.reason.includes('invalid')));
  }

  // Optional extra data, filename and comment are valid gzip headers.
  const header=Buffer.from(valid.subarray(0,10));
  header[3]=0x04|0x08|0x10;
  writeFileSync(result,Buffer.concat([header,Buffer.from([1,0,42]),Buffer.from('prepare\0comment\0'),valid.subarray(10)]));
  assert.deepEqual(inspectRun(root).gaps,[]);
});

test('offline diagnostics reports malformed Prepare task containers as gaps',()=>{
  const {root,result,resultPath,body,task}=prepareEvidenceFixture();
  for(const Containers of [{}, [null], [7], [[]]]) {
    writeFileSync(result,gzipSync(JSON.stringify({...body,
      measurements:{...body.measurements,task:{...body.measurements.task,Containers}}})));
    const report=inspectRun(root);
    assert.ok(report.gaps.some(g=>g.path===resultPath && g.reason.includes('invalid')));
    assert.deepEqual(report.tasks,[]);
  }
  // Marshal both omitted metadata and a nil Go slice.
  for(const Containers of [undefined,null]) {
    writeFileSync(result,gzipSync(JSON.stringify({...body,
      measurements:{...body.measurements,task:{...body.measurements.task,Containers}}})));
    const report=inspectRun(root);
    assert.deepEqual(report.gaps,[]);
    assert.equal(report.tasks[0].task,task);
    assert.deepEqual(report.tasks[0].containers,[]);
  }
});

test('offline diagnostics projects only validated admission checkpoint fields',()=>{
  const {root}=fixture(true);
  rmSync(join(root,'prepare/result.json.gz'));
  const head='a'.repeat(40), base='b'.repeat(40);
  const checkpoint={ordinal:2,head:'c'.repeat(40),base};
  put(root,'admission.json',{schema_version:'admission.v2',input_sha256:'d'.repeat(64),repository_id:1,
    admission:{run_id:'abcdefghijklmnop',head,base,rejection:'review_limit_reached',
      checkpoint:{...checkpoint,native_output:'private native transcript',metadata:{token:'private token'}}}});
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.admission,{head,outcome:'review_limit_reached',checkpoint});
});

test('Review diagnostics discovers an orphaned full part',()=>{
  const {root}=fixture();
  const identity={local_invocation_id:'localinvocation1'};
  const data=Buffer.alloc(4*1024*1024,0x41);
  const path='review/codex/codex/'+attempt+'/output/000001.gz';
  put(root,path,gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',identity,sequence:1,
    records:[{sequence:1,stream:'stdout',invocation:1,data:data.toString('base64')}]})));
  const report=inspectRun(root);
  assert.deepEqual(report.attempts,[]);
  assert.equal(report.captures[0].screened_bytes,data.length);
  assert.equal(report.captures[0].local_invocation,'localinvocation1');
  assert.ok(report.gaps.some(g=>g.reason==='sealed capture part has no committed result inventory'));
});

test('failed local Review result reports a missing handoff with an empty part inventory',()=>{
  const {root}=fixture(), path='review/codex/codex/'+attempt+'/result.json.gz';
  const gap='local capture handoff is missing', time='2026-11-24T10:00:00Z';
  put(root,path,gzipSync(JSON.stringify({schema_version:'review-result.v1',
    manifest:{schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'codex',provider_attempt_id:attempt,
      model:'test-model',reasoning:'high',started_at:time,completed_at:time,elapsed_ms:0,outcome:'failed',classification:'launch_failed',
      execution_evidence:{path,complete:false,gap}},
    measurements:{events:[],task_unavailable:'metadata_endpoint_unavailable'},
    native_output:null,
    capture:{metadata:{version:'execution-evidence.v1',provider:'codex',operation:'review',requested_model:'test-model',
      requested_reasoning:'high',complete:false,gap,gaps:[{reason:gap}]},
      identity:{local_invocation_id:'localinvocation1'},parts:[],retained_bytes:0,ceiling_discarded_bytes:0,final_part:null}})));
  const report=inspectRun(root);
  assert.deepEqual(report.attempts.map(a=>[a.path,a.outcome,a.classification]),[[path,'failed','launch_failed']]);
  assert.deepEqual(report.captures.map(c=>[c.path,c.complete,c.integrity]),[[path,false,'verified']]);
  assert.ok(report.gaps.some(g=>g.path===path && g.reason===gap));
});

test('offline Review retains the native outcome when a linked full part is absent or corrupt',()=>{
  const {root}=fixture(), dir='review/codex/codex/'+attempt, path=dir+'/result.json.gz';
  const key=dir+'/output/000001.gz', time='2026-11-24T10:00:00Z', native=Buffer.from('A completed native review.\n');
  const identity={local_invocation_id:'localinvocation1'};
  const part=gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',identity,sequence:1,
    records:[{sequence:1,stream:'stdout',data:Buffer.alloc(4*1024*1024,0x41).toString('base64')}]}));
  const final=gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',identity,sequence:2,records:[]}));
  const hash=body=>createHash('sha256').update(body).digest('hex');
  put(root,path,gzipSync(JSON.stringify({schema_version:'review-result.v1',
    manifest:{schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'codex',provider_attempt_id:attempt,
      model:'test-model',reasoning:'high',started_at:time,completed_at:time,elapsed_ms:0,outcome:'success',classification:'success',
      native_output:{size_bytes:native.length,sha256:hash(native)},execution_evidence:{path,complete:true}},
    measurements:{events:[],task_unavailable:'metadata_endpoint_unavailable'},
    native_output:native.toString('base64'),
    capture:{metadata:{version:'execution-evidence.v1',provider:'codex',operation:'review',requested_model:'test-model',
      requested_reasoning:'high',complete:true},identity,
      parts:[{sequence:1,screened_bytes:4*1024*1024,size_bytes:part.length,sha256:hash(part)}],
      retained_bytes:4*1024*1024,ceiling_discarded_bytes:0,final_part:final.toString('base64')}})));
  const verify=(reason)=>{
    const report=inspectRun(root);
    assert.deepEqual(report.attempts.map(a=>[a.path,a.outcome,a.classification]),[[path,'success','success']]);
    assert.deepEqual(report.captures.filter(c=>c.path===path).map(c=>[c.complete,c.integrity]),[[false,'not_verified']]);
    assert.deepEqual(report.gaps.filter(g=>g.path===key),[{path:key,reason}]);
    assert.ok(!report.captures.some(c=>c.path===key));
  };
  verify('sealed capture part is missing');
  put(root,key,gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',identity,sequence:1,
    records:[{sequence:1,stream:'stdout',data:Buffer.alloc(4*1024*1024,0x42).toString('base64')}]})));
  verify('Evidence size/hash mismatch');
});

function reviewCaptureFixture(provider='codex') {
  const {root}=fixture(), dir='review/'+provider+'/'+provider+'/'+attempt, path=dir+'/result.json.gz';
  const time='2026-11-24T10:00:00Z', native=Buffer.from('A completed native review.\n');
  const identity={local_invocation_id:'localinvocation1'};
  const hash=body=>createHash('sha256').update(body).digest('hex');
  const encodedPart=(sequence,records)=>gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',identity,sequence,
    records:records.map(r=>({...r,data:r.data.toString('base64')}))}));
  const capture={metadata:{version:'execution-evidence.v1',provider,operation:'review',requested_model:'test-model',
    requested_reasoning:'high',complete:true},identity,parts:[],retained_bytes:0,ceiling_discarded_bytes:0};
  const result={schema_version:'review-result.v1',
    manifest:{schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider,provider_attempt_id:attempt,
      model:'test-model',reasoning:'high',started_at:time,completed_at:time,elapsed_ms:0,outcome:'success',classification:'success',
      native_output:{size_bytes:native.length,sha256:hash(native)},execution_evidence:{path,complete:true}},
    measurements:{events:[],task_unavailable:'metadata_endpoint_unavailable'},native_output:native.toString('base64'),capture};
  return {root,dir,path,result,capture,encodedPart,hash,
    write:()=>put(root,path,gzipSync(JSON.stringify(result)))};
}

test('offline Review resumes process sampling at a newline after a missing part',()=>{
  const {root,dir,path,result,capture,encodedPart,hash,write}=reviewCaptureFixture();
  const first=Buffer.from('{"event":"sample"}\n{"event":');
  const last=Buffer.from('invalid suffix}\n{"event":"sample"}\n');
  const size=4*1024*1024;
  const p=encodedPart(1,[{sequence:1,stream:'stdout',data:Buffer.alloc(size-first.length,0x41)},
    {sequence:2,stream:'process',invocation:1,data:first}]);
  put(root,dir+'/output/000001.gz',p);
  capture.parts=[{sequence:1,screened_bytes:size,size_bytes:p.length,sha256:hash(p)},
    {sequence:2,screened_bytes:size,size_bytes:1,sha256:hash(Buffer.alloc(1))}];
  capture.final_part=encodedPart(3,[{sequence:4,stream:'process',invocation:1,continued:true,data:last}]).toString('base64');
  capture.retained_bytes=2*size+last.length;
  write();

  const report=inspectRun(root);
  const retained=report.captures.find(c=>c.path===path);
  assert.equal(retained.process_diagnostics.samples,2);
  assert.equal(retained.complete,false);
  assert.equal(retained.integrity,'not_verified');
  assert.deepEqual(report.gaps.filter(g=>g.path===dir+'/output/000002.gz'),
    [{path:dir+'/output/000002.gz',reason:'sealed capture part is missing'}]);

  // A producer can also record the gap by omitting the lost part from its
  // inventory and placing the terminal part later in the sequence.
  result.manifest.execution_evidence.complete=capture.metadata.complete=false;
  result.manifest.execution_evidence.gap=capture.metadata.gap='sealed capture part storage failed';
  capture.parts.pop();
  capture.retained_bytes=size+last.length;
  write();
  const incomplete=inspectRun(root).captures.find(c=>c.path===path);
  assert.equal(incomplete.process_diagnostics.samples,2);
  assert.equal(incomplete.complete,false);

  // The first post-gap record can also start at a known record boundary.
  const intact=Buffer.from('{"event":"sample"}\n');
  for(const missing of [true,false]) {
    capture.final_part=encodedPart(3,[{sequence:4,stream:'process',invocation:1,data:intact}]).toString('base64');
    if(missing) capture.parts.push({sequence:2,screened_bytes:size,size_bytes:1,sha256:hash(Buffer.alloc(1))});
    capture.retained_bytes=capture.parts.length*size+intact.length;
    write();
    const intactCapture=inspectRun(root).captures.find(c=>c.path===path);
    assert.equal(intactCapture.process_diagnostics.samples,2);
    if(missing) capture.parts.pop();
  }
});

test('offline Review marks invalid final parts incomplete and names validation failures',()=>{
  const {root,path,result,capture,encodedPart,write}=reviewCaptureFixture();
  for(const [part,size,reason] of [
    [Buffer.from('not gzip').toString('base64'),0,'Invalid final capture part'],
    [encodedPart(1,[]).toString('base64'),1,'Invalid sealed capture size'],
  ]) {
    capture.final_part=part;
    capture.retained_bytes=size;
    write();
    const report=inspectRun(root);
    assert.deepEqual(report.attempts.map(a=>a.outcome),['success']);
    assert.deepEqual(report.captures.map(c=>[c.complete,c.integrity]),[[false,'not_verified']]);
    assert.ok(report.gaps.some(g=>g.path===path && g.reason===reason));
  }
  result.measurements={events:null};
  write();
  const report=inspectRun(root);
  assert.deepEqual(report.attempts.map(a=>a.outcome),['success']);
  assert.ok(report.gaps.some(g=>g.path===path && g.reason==='Review result measurements invalid'));
});

test('offline Review withholds certified usage when the final capture part fails',()=>{
  for(const provider of ['codex','muse']) {
    const {root,path,capture,encodedPart,write}=reviewCaptureFixture(provider);
    const observed={input_tokens:10,cached_input_tokens:2,cache_write_input_tokens:0,
      output_tokens:5,reasoning_output_tokens:0,total_tokens:15};
    capture.metadata[provider+'_review_usage']={status:'complete',request_count:1,observed,total:observed};
    if(provider==='muse') capture.metadata.muse_review_usage.models=[{model:'test-model',request_count:1,observed}];
    capture.final_part=encodedPart(1,[]).toString('base64');
    write();
    assert.deepEqual(inspectRun(root).captures[0][provider+'_review_usage'].total,observed);
    for(const final of [null,Buffer.from('invalid gzip').toString('base64')]) {
      capture.final_part=final;
      write();
      const report=inspectRun(root);
      const evidence=report.captures.find(c=>c.path===path);
      assert.deepEqual(report.attempts.map(a=>a.outcome),['success']);
      assert.equal(evidence.integrity,'not_verified');
      assert.equal(evidence.complete,false);
      assert.equal(evidence[provider+'_review_usage'].status,'partial');
      assert.equal(evidence[provider+'_review_usage'].total,undefined);
      assert.deepEqual(evidence[provider+'_review_usage'].observed,observed);
    }
  }
});

test('offline Review keeps intact samples when an incomplete capture ends mid-line',()=>{
  const {root,dir,path,result,capture,encodedPart,hash,write}=reviewCaptureFixture();
  const size=4*1024*1024, gap='capture interrupted';
  result.manifest.execution_evidence={path,complete:false,gap};
  Object.assign(capture.metadata,{complete:false,gap});
  const intact=Buffer.from('{"event":"sample"}\n'), fragment=Buffer.from('{"event":');
  for(const embedded of [false,true]) {
    const full=encodedPart(1,[{sequence:1,stream:'stderr',data:Buffer.alloc(size-intact.length-(embedded?0:fragment.length),0x41)},
      {sequence:2,stream:'process',invocation:1,data:intact},
      ...(!embedded?[{sequence:3,stream:'process',invocation:1,data:fragment,continues:true}]:[])]);
    put(root,dir+'/output/000001.gz',full);
    capture.parts=[{sequence:1,screened_bytes:size,size_bytes:full.length,sha256:hash(full)}];
    capture.final_part=embedded ? encodedPart(2,[{sequence:3,stream:'process',invocation:1,data:fragment}]).toString('base64') : null;
    capture.retained_bytes=size+(embedded?fragment.length:0);
    write();
    const report=inspectRun(root);
    assert.deepEqual(report.attempts.map(a=>a.outcome),['success']);
    const evidence=report.captures.find(c=>c.path===path);
    assert.equal(evidence.integrity,'verified');
    assert.equal(evidence.complete,false);
    assert.equal(evidence.process_diagnostics.samples,1);
    assert.ok(report.gaps.some(g=>g.path===path && g.reason===gap));
    assert.ok(!report.gaps.some(g=>g.path===path && g.reason==='evidence JSON invalid'));
  }
});

test('findings results expose calls and measurements',()=>{
  const run='abcdefghijklmnop', model='fixture-model';
  const {root}=fixture();
  putPrepare(root,{schema_version:'run-manifest.v2',run_id:run,head_commit:'a'.repeat(40)});
  const encode=doc=>gzipSync(JSON.stringify(doc));
  const base={run_id:run,normalization_attempt_id:attempt,agent:'codex',model,reasoning:'low',outcome:'failed',classification:'native_failed'};
  const call=Buffer.from(JSON.stringify([{agent:'codex',operation:'group',sequence:1,call_id:'consolidate-call-01',classification:'native_failed',
    input:'private input',input_sha256:sha('private input'),output:'private output',output_sha256:sha('private output')}]));
  const normPath='normalize/codex/'+attempt+'/result.json.gz', conPath='consolidate/'+attempt+'/result.json.gz';
  const measurements={events:[{name:'verify_inputs',stage:'consolidate',elapsed_ms:15}]};
  put(root,normPath,encode({schema_version:'normalize-result.v1',
    manifest:{...base,schema_version:'extraction-attempt-manifest.v1',provider:'codex',provider_attempt_id:attempt},
    instruction:null,findings:null,capture:null,measurements,call_log:null}));
  const doc={schema_version:'consolidate-result.v1',
    manifest:{...base,schema_version:'normalization-attempt-manifest.v7',
      call_log:{path:'call-log',size_bytes:call.length,sha256:createHash('sha256').update(call).digest('hex')}},
    warnings:null,instruction:null,output_schema:null,output:null,capture:null,measurements,call_log:call.toString('base64')};
  put(root,conPath,encode(doc));
  let report=inspectRun(root);
  assert.deepEqual(report.attempts.map(a=>[a.path,a.stage]).sort(),[[conPath,'consolidate'],[normPath,'normalize']]);
  const {resultPath}=prepareEvidenceFixture({root});
  report=inspectRun(root);
  assert.deepEqual(report.attempts.map(a=>[a.path,a.stage]).sort(),[[conPath,'consolidate'],[normPath,'normalize']]);
  assert.ok(report.stages.some(s=>s.path===resultPath && s.stage==='prepare'));
  assert.deepEqual(report.calls.map(c=>[c.path,c.call]),[[conPath,'consolidate-call-01']]);
  assert.ok(report.gaps.some(g=>g.path===conPath && g.reason==='consolidate call evidence missing'));
  assert.ok(!report.gaps.some(g=>g.path===normPath && g.reason==='normalize call evidence missing'));
  const callRecord=JSON.parse(call)[0];
  const setCalls=calls=>{
    const bytes=Buffer.from(JSON.stringify(calls));
    put(root,conPath,encode({...doc,manifest:{...doc.manifest,call_log:{path:'call-log',size_bytes:bytes.length,sha256:sha(bytes)}},
      call_log:bytes.toString('base64')}));
  };
  for(const changed of [
    {input_sha256:undefined},{input_sha256:sha('wrong input')},
    {output_sha256:undefined},{output_sha256:sha('wrong output')},{output:undefined},
    {input:undefined,input_sha256:'invalid'},
    {input:'replacement \uFFFD',input_sha256:'invalid'},
    {discarded_sha256:callRecord.output_sha256},
    {output:undefined,discarded_sha256:sha('wrong discarded output')},
  ]) {
    setCalls([callRecord,{...callRecord,sequence:2,...changed}]);
    const invalid=inspectRun(root);
    assert.deepEqual(invalid.calls,[]);
    assert.ok(!invalid.attempts.some(a=>a.path===conPath));
    assert.ok(invalid.gaps.some(g=>g.path===conPath && g.reason==='Embedded call input or output identity is invalid'));
  }
  for(const retainedInput of [
    {input:undefined},
    {input:undefined,input_sha256:sha('')},
    {input:'',input_sha256:sha('')},
    {input:'source \uFFFD',input_sha256:sha(Buffer.concat([Buffer.from('source '),Buffer.of(0xe9)]))},
    {input:'source \uFFFD',input_sha256:sha('source \uFFFD')},
  ]) {
    setCalls([{...callRecord,...retainedInput}]);
    const valid=inspectRun(root);
    assert.deepEqual(valid.calls.map(c=>c.call),['consolidate-call-01']);
    assert.ok(valid.attempts.some(a=>a.path===conPath));
  }
  setCalls([{...callRecord,output:undefined,discarded_sha256:callRecord.output_sha256}]);
  assert.deepEqual(inspectRun(root).calls.map(c=>c.call),['consolidate-call-01']);
  setCalls([callRecord,{...callRecord,sequence:3,call_id:'consolidate-call-03'}]);
  let invalid=inspectRun(root);
  assert.deepEqual(invalid.calls,[]);
  assert.ok(!invalid.attempts.some(a=>a.path===conPath));
  setCalls([callRecord,{...callRecord,sequence:2,call_id:'consolidate-call-02'}]);
  assert.deepEqual(inspectRun(root).calls.map(c=>c.call),['consolidate-call-01','consolidate-call-02']);
  setCalls([]);
  assert.ok(!inspectRun(root).gaps.some(g=>g.path===conPath && g.reason==='consolidate call evidence missing'));
  put(root,conPath,encode({...doc,measurements:{}}));
  invalid=inspectRun(root);
  assert.deepEqual(invalid.calls,[]);
  assert.ok(!invalid.attempts.some(a=>a.path===conPath));
  assert.equal(report.stages.filter(s=>s.name==='verify_inputs').length,2);
  assert.ok(!JSON.stringify(report).includes('private input'));
  put(root,conPath,encode({...doc,
    manifest:{...doc.manifest,execution_evidence:{path:conPath,complete:true}},
    capture:{metadata:{provider:'claude',operation:'group',version:'execution-evidence.v1',complete:true,
      requested_model:model,requested_reasoning:'low'},parts:[],ceiling_discarded_bytes:0},
    measurements:{task:{TaskARN:'arn:aws:ecs:us-east-1:123456789012:task/cluster/abc'},
      events:[{...measurements.events[0],time:'2000-01-01T00:00:00Z'}]}}));
  invalid=inspectRun(root);
  assert.ok(invalid.gaps.some(g=>g.path===conPath && g.reason==='Review result capture identity invalid'));
  for(const entries of [invalid.attempts,invalid.calls,invalid.stages,invalid.tasks,invalid.review_measurements]) {
    assert.ok(!entries.some(entry=>entry.path===conPath));
  }
  assert.ok(!JSON.stringify(invalid.latency).includes('2000-01-01'));
  put(root,conPath,encode({...doc,call_log:Buffer.from('tampered').toString('base64')}));
  report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.path===conPath && g.reason==='Evidence size/hash mismatch'));
  put(root,conPath,encode(doc));

});

const diagnosticsRun='abcdefghijklmnop';
const diagnosticTime='2026-11-24T10:00:00Z';
const diagnosticTask=name=>'arn:aws:ecs:us-east-1:123456789012:task/cluster/'+name;
const envelope=(root,path,value)=>put(root,path,gzipSync(JSON.stringify(value)));
const counters=(input=0,output=0)=>({input_tokens:input,cached_input_tokens:0,cache_write_input_tokens:0,
  output_tokens:output,reasoning_output_tokens:0,total_tokens:input+output});

function currentEnd(root, generation, redrive, history, tasks=[], status='SUCCEEDED') {
  const name=generation?'resume-'+diagnosticsRun+'-'+generation:diagnosticsRun;
  return put(root,`execution-end/${generation}-${redrive}.json`,{
    schema_version:'execution-end.v1',run_id:diagnosticsRun,generation,redrive_count:redrive,status,
    execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+name,
    history:history.map((e,i)=>({id:i+1,previous:i,time:diagnosticTime,...e})),tasks,control_states:[],
  });
}

function currentPublish(generation,redrive_count,task) {
  const event={version:'stage-timing.v1',stage:'finalize',run_id:diagnosticsRun,phase:'completed',time:diagnosticTime,elapsed_ms:12};
  return {schema_version:'publish-result.v2',run_id:diagnosticsRun,generation,redrive_count,outcome:'failed',
    classification:'finalizer_failed',failure_phase:'github',
    measurements:{task:{version:'task-timing.v1',TaskARN:task,PullStartedAt:diagnosticTime},
      events:[{...event,name:'github_query',request_id:'test-request',duration_ms:12},{...event,name:'stage'}]},
    resources:{sample_count:3}};
}

test('Publish v2 projects retained request, resource and task timings and binds the result key',()=>{
  const {root}=fixture(true), path='publish/2-1/result.json';
  const task=diagnosticTask('publish');
  const body={...currentPublish(2,1,task),outcome:'published',classification:'success',failure_phase:undefined,
    github_review_id:'451',github_review_url:'https://example.invalid/review/451',publisher_login:'mar-app',
    history_run_id:diagnosticsRun,marker:`<!-- mar-review run="${diagnosticsRun}" -->`,finalized_at:diagnosticTime,inline_comments:0};
  put(root,path,body);
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.publish_results.map(r=>[r.path,r.github_review_id,r.history_run_id,r.inline_comments,r.resources.sample_count]),
    [[path,'451',diagnosticsRun,0,3]]);
  assert.deepEqual(report.stages.map(s=>[s.stage,s.name,s.duration_ms,s.request_id]),[
    ['publish','github_query',12,'test-request'],['publish','stage',undefined,undefined],
  ]);
  assert.deepEqual(report.tasks.map(s=>[s.path,s.task,s.pull_started]),[[path,task,diagnosticTime]]);
  put(root,path,{...body,redrive_count:0});
  assert.deepEqual(inspectRun(root).gaps,[{path,reason:'publish result identity or schema invalid'}]);
  assert.deepEqual(inspectRun(root).publish_results,[]);
});

test('Publish joins earlier launches and requires the completed Resume redrive result',()=>{
  const {root}=fixture(true);
  const launch=(state,type)=>[{type:'TaskStateEntered',state:'ReviewMachine'+state},
    {type:'TaskScheduled'},{type:'TaskSubmitted'},{type}];
  const submitted=(id,state,task)=>({submitted_event_id:id,state:'ReviewMachine'+state,task_arn:diagnosticTask(task)});
  const initial={type:'ExecutionStarted'}, success={type:'ExecutionSucceeded'};
  currentEnd(root,0,0,[initial,...launch('Finalize','TaskSucceeded'),success],[submitted(4,'Finalize','original')]);
  const resume=[initial,...launch('Finalize','TaskFailed'),...launch('FinalizeRetry2','TaskFailed'),{type:'ExecutionFailed'}];
  currentEnd(root,1,0,resume,[submitted(4,'Finalize','first'),submitted(8,'FinalizeRetry2','last')],'FAILED');
  currentEnd(root,1,1,[...resume,{type:'ExecutionRedriven'},...launch('Finalize','TaskFailed'),...launch('FinalizeRetry2','TaskSucceeded'),success],
    [...[submitted(4,'Finalize','first'),submitted(8,'FinalizeRetry2','last')], submitted(14,'Finalize','redrive')]);
  const original='publish/0-0/result.json', present='publish/1-0/result.json', next='publish/1-1/result.json';
  const result=currentPublish(1,0,diagnosticTask('first'));
  put(root,original,currentPublish(0,0,diagnosticTask('original')));
  put(root,present,result);
  let report=inspectRun(root);
  assert.deepEqual(report.publish_results.map(r=>r.path),[original,present]);
  assert.deepEqual(report.gaps,[{path:next,reason:'publish result missing'}]);
  put(root,next,currentPublish(1,1,diagnosticTask('redrive')));
  report=inspectRun(root);
  assert.deepEqual(report.publish_results.map(r=>r.path),[original,present,next]);
  assert.deepEqual(report.gaps,[]);
  put(root,next,{...result,redrive_count:1});
  report=inspectRun(root);
  assert.deepEqual(report.publish_results.map(r=>r.path),[original,present]);
  assert.deepEqual(report.gaps,[{path:next,reason:'publish task identity does not match the execution attempt'}]);
});

function inlineReview(f, records=[]) {
  f.capture.retained_bytes=records.reduce((sum,r)=>sum+r.data.length,0);
  f.capture.final_part=f.encodedPart(1,records.map((r,i)=>({sequence:i+1,invocation:1,time:diagnosticTime,...r}))).toString('base64');
  f.write();
}

function failedReview(f) {
  Object.assign(f.result.manifest,{outcome:'failed',classification:'invalid_output'});
  delete f.result.manifest.native_output;
  f.result.native_output=null;
}

test('sealed Review retains verified native timing, Muse streams and recovery invocations without private output',()=>{
  const f=reviewCaptureFixture('muse');
  failedReview(f);
  const m=f.capture.metadata;
  Object.assign(m,{native_outcome:'success',exit_code:0,native_version:'muse/1.2.3',native_started:'2026-11-24T10:00:01Z',
    native_finished:'2026-11-24T10:00:05Z',native_elapsed_ms:4000,first_output_observed:'2026-11-24T10:00:02Z',
    invocations:[{number:1,elapsed_ms:2000,outcome:'native_failed',native_status:'ERROR'},
      {number:2,elapsed_ms:1000,outcome:'success',native_status:'SUCCESS'}]});
  Object.assign(f.result.measurements,{resources:{samples:3,cpu_unavailable:'metadata_read_failed',private_text:'PRIVATE resource'},
    process:{samples:2,scope:'native',unavailable:'missing_pid'}});
  const process=Buffer.from(JSON.stringify({event:'sample',unavailable:['memory.events'],private_text:'PRIVATE process'})+'\n');
  inlineReview(f,[{stream:'muse-trace-1',data:Buffer.from('PRIVATE native diagnostic')},
    {stream:'diagnostic-1',invocation:2,data:Buffer.from('PRIVATE recovered diagnostic')},
    {stream:'process',invocation:2,data:process}]);
  const report=inspectRun(f.root), [capture]=report.captures;
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.attempts.map(a=>[a.path,a.provider,a.attempt,a.model,a.reasoning,a.outcome]),
    [[f.path,'muse',attempt,'test-model','high','failed']]);
  assert.deepEqual([capture.complete,capture.integrity,capture.native_outcome,capture.native_version,capture.exit_code,capture.native_elapsed_ms],
    [true,'verified','success','muse/1.2.3',0,4000]);
  assert.equal(capture.first_output,'2026-11-24T10:00:02Z');
  assert.deepEqual(capture.invocations.map(i=>[i.native_status,i.elapsed_ms]),[['ERROR',2000],['SUCCESS',1000]]);
  assert.deepEqual(capture.uploads.map(i=>[i.stream,i.invocation]),[['muse-trace-1',1],['diagnostic-1',2],['process',2]]);
  assert.deepEqual(capture.process_diagnostics,{available:true,samples:1,unavailable:['memory.events']});
  assert.equal(report.review_measurements[0].resources.cpu_unavailable,'metadata_read_failed');
  assert.equal(report.review_measurements[0].process.unavailable,'missing_pid');
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  // Current record and metadata version checks apply before claiming integrity.
  m.version='execution-evidence.unknown';
  f.write();
  assert.ok(inspectRun(f.root).gaps.some(g=>g.path===f.path));
  assert.deepEqual(inspectRun(f.root).captures,[]);
});

test('sealed Codex accounting distinguishes unknown usage, certified zero and partial usage',()=>{
  const f=reviewCaptureFixture();
  failedReview(f);
  inlineReview(f,[{stream:'stdout',data:Buffer.from('PRIVATE native usage')}]);
  const m=f.capture.metadata;
  assert.deepEqual(inspectRun(f.root).captures[0].codex_review_usage,{status:'unavailable',reasons:['session_accounting_not_captured']});
  const zero=counters(), observed=counters(10,2);
  const complete={status:'complete',request_count:1,observed:zero,total:zero};
  m.codex_review_usage=complete;
  f.write();
  let report=inspectRun(f.root);
  assert.equal(report.captures[0].codex_review_usage.requests,1);
  assert.deepEqual(report.captures[0].codex_review_usage.total,zero);
  m.codex_review_usage={status:'partial',reasons:['session_incomplete'],request_count:1,observed};
  f.write();
  assert.deepEqual(inspectRun(f.root).captures[0].codex_review_usage,
    {status:'partial',requests:1,reasons:['session_incomplete'],observed,total:undefined});
  for(const [usage,reason] of [
    [{status:'unrecognized'},'Invalid Codex usage status'],
    [{status:'partial',observed:{...zero,cache_write_input_tokens:-1}},'Invalid Codex usage counters'],
    [{status:'partial',observed:{...zero,input_tokens:0.5}},'Invalid Codex usage counters'],
    [{...complete,request_count:0},'Incomplete Codex usage marked complete'],
    [{status:'partial',observed:zero,total:zero},'Unknown Codex usage has a complete total'],
  ]) {
    m.codex_review_usage=usage;
    f.write();
    report=inspectRun(f.root);
    assert.equal(report.captures[0].integrity,'verified');
    assert.equal(report.captures[0].codex_review_usage,undefined);
    assert.deepEqual(report.gaps,[{path:f.path,reason}]);
  }
  const gap='native diagnostic cumulative byte limit exceeded';
  Object.assign(m,{complete:false,gap,gaps:[
    {reason:gap,stream:'diagnostic-2',offset_bytes:123,invocation:1},
    {reason:gap,stream:'stdout',offset_bytes:4,invocation:2},
  ],codex_review_usage:{...complete,observed,total:observed}});
  Object.assign(f.result.manifest.execution_evidence,{complete:false,gap});
  f.write();
  report=inspectRun(f.root);
  assert.equal(report.captures[0].integrity,'verified');
  assert.deepEqual(report.captures[0].codex_review_usage,{status:'partial',reasons:[],requests:1,observed,total:undefined});
  m.codex_review_usage={status:'partial',observed:{...zero,input_tokens:1.5}};
  f.write();
  report=inspectRun(f.root);
  assert.equal(report.captures[0].integrity,'verified');
  assert.ok(report.gaps.some(g=>g.reason==='Invalid Codex usage counters'));
  assert.deepEqual(report.gaps.find(g=>g.reason===gap).details,[
    {reason:gap,stream:'diagnostic-2',offset:123,invocation:1},{reason:gap,stream:'stdout',offset:4,invocation:2},
  ]);
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
});

test('sealed Muse usage validates its per-model totals and retains an uncertified observation',()=>{
  const f=reviewCaptureFixture('muse');
  failedReview(f);
  const observed=counters(10,7);
  const models=[{model:'muse-a',request_count:1,observed:counters(4,3)},{model:'muse-b',request_count:1,observed:counters(6,4)}];
  const usage={status:'complete',request_count:2,observed,total:observed,models};
  f.capture.metadata.muse_review_usage=usage;
  inlineReview(f);
  const actual=()=>inspectRun(f.root);
  assert.deepEqual(actual().captures[0].muse_review_usage,{status:'complete',requests:2,observed,total:observed,reasons:[],
    models:models.map(m=>({model:m.model,requests:m.request_count,observed:m.observed}))});
  f.capture.metadata.muse_review_usage={...usage,status:'partial',total:undefined,reasons:['child_session_usage_missing']};
  f.write();
  assert.equal(actual().captures[0].muse_review_usage.status,'partial');
  assert.equal(actual().captures[0].muse_review_usage.total,undefined);
  for(const changed of [{request_count:3},{models:[models[0],{...models[1],model:'muse-a'}]},
    {models:[models[0],{...models[1],observed:counters(5,4)}]}]) {
    f.capture.metadata.muse_review_usage={...usage,...changed};
    f.write();
    assert.deepEqual(actual().gaps,[{path:f.path,reason:'Invalid Muse usage counters'}]);
  }
});

function findingsEnvelope(f, stage, {calls=[], outcome='failed', gap, warnings}={}) {
  const normalize=stage==='normalize', operation=normalize?'extract':'group';
  const path=normalize?'normalize/codex/'+attempt+'/result.json.gz':'consolidate/'+attempt+'/result.json.gz';
  const manifest={run_id:diagnosticsRun,normalization_attempt_id:attempt,agent:'codex',model:'test-model',reasoning:'high',
    schema_version:normalize?'extraction-attempt-manifest.v1':'normalization-attempt-manifest.v7',
    ...(normalize?{provider:'codex',provider_attempt_id:attempt}:{}),outcome,classification:outcome==='success'?outcome:'native_failed'};
  const doc={schema_version:normalize?'normalize-result.v1':'consolidate-result.v1',manifest,
    instruction:null,call_log:null,capture:null,measurements:{events:[]},
    ...(normalize?{findings:null}:{warnings:null,output_schema:null,output:null})};
  const embed=(member,value,field=member)=>{
    const bytes=Buffer.isBuffer(value)?value:Buffer.from(typeof value==='string'?value:JSON.stringify(value));
    doc[member]=bytes.toString('base64');
    manifest[field]={path:member,size_bytes:bytes.length,sha256:sha(bytes)};
  };
  const write=()=>envelope(f.root,path,doc);
  if(calls.length || outcome==='success' || gap) {
    const ref={path,complete:!gap,...(gap?{gap}:{})};
    const metadata={version:'execution-evidence.v1',provider:'codex',operation,
      requested_model:'test-model',requested_reasoning:'high',complete:!gap,...(gap?{gap}:{})};
    const bytes=Buffer.from('PRIVATE '+stage+' call stream');
    manifest.execution_evidence=ref;
    doc.capture={metadata,identity:f.capture.identity,parts:[],
      calls:calls.map((_,i)=>({call:i+1,metadata})),
      retained_bytes:bytes.length,ceiling_discarded_bytes:gap?5:0,
      ...(gap?{storage_discarded_bytes:7}:{}),
      final_part:f.encodedPart(1,[{sequence:1,stream:'stdout',invocation:1,call:1,data:bytes}]).toString('base64')};
    embed('call_log',calls.map((fields,i)=>({agent:'codex',operation,sequence:i+1,call_id:stage+'-call-'+(i+1),
      classification:'success',input:'PRIVATE call input',input_sha256:sha('PRIVATE call input'),execution_evidence:ref,...fields})));
  }
  if(outcome==='success') {
    embed('instruction','Instruction');
    if(normalize) embed('findings',{version:'source-extraction.v4',findings:[]},'extraction_output');
    else {
      embed('output_schema',{type:'object'});
      embed('output',{comments:[]},'normalized_output');
    }
  }
  if(warnings) embed('warnings',warnings);
  return {path,doc,write,embed};
}

test('sealed Review, Normalize and Consolidate calls coexist and retain only verified evidence',()=>{
  const f=reviewCaptureFixture();
  const stages=['normalize','consolidate'];
  inlineReview(f,[{stream:'stdout',data:Buffer.from('PRIVATE native review')}]);
  const norm=findingsEnvelope(f,stages[0],{calls:[{}],outcome:'success'}), group=findingsEnvelope(f,stages[1],{calls:[{}]});
  norm.write(); group.write();
  let report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.captures.map(c=>[c.path,c.complete,c.integrity,c.uploads.length]).sort(),[
    [group.path,true,'verified',1],[norm.path,true,'verified',1],[f.path,true,'verified',1],
  ].sort());
  assert.deepEqual(report.calls.map(c=>[c.path,c.call]).sort(),[
    [group.path,'consolidate-call-1'],[norm.path,'normalize-call-1'],
  ].sort());
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));

  const badCall=JSON.parse(Buffer.from(group.doc.call_log,'base64'));
  badCall[0].execution_evidence.path='runs/another-run/'+group.path;
  group.embed('call_log',badCall);
  group.write();
  report=inspectRun(f.root);
  assert.ok(report.gaps.some(g=>g.path===group.path));
  assert.ok(!report.attempts.some(a=>a.path===group.path));
  assert.ok(!report.calls.some(c=>c.path===group.path));
  group.doc.call_log=Buffer.from('not valid call-log JSON').toString('base64');
  group.write();
  report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[{path:group.path,reason:'Evidence size/hash mismatch'}]);
  assert.ok(!report.calls.some(c=>c.path===group.path));
});

test('current incomplete findings capture reports its authored gap and separate loss counters',()=>{
  const f=reviewCaptureFixture();
  const gap='sealed capture part storage failed';
  const group=findingsEnvelope(f,'consolidate',{calls:[{}],gap});
  group.write();
  const report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[{path:group.path,reason:gap,details:[]}]);
  const [capture]=report.captures;
  assert.deepEqual([capture.path,capture.complete,capture.integrity,capture.ceiling_discarded_bytes,capture.storage_discarded_bytes],
    [group.path,false,'verified',5,7]);
  assert.equal(report.calls.length,1);
});

test('each successful Review requires its own verified Normalize result',()=>{
  const f=reviewCaptureFixture();
  inlineReview(f);
  const missing=()=>inspectRun(f.root).gaps.filter(g=>g.reason==='normalize record missing for successful native review');
  assert.deepEqual(missing().map(g=>g.path),[f.path]);
  const norm=findingsEnvelope(f,'normalize',{calls:[{}],outcome:'success'});
  // This record is well-formed but belongs to a different Review attempt.
  norm.doc.manifest.provider_attempt_id='different0000001';
  norm.write();
  assert.deepEqual(missing().map(g=>g.path),[f.path]);
  norm.doc.manifest.provider_attempt_id=attempt;
  norm.write();
  assert.deepEqual(missing(),[]);
  const second=f.path.replace(attempt,'different0000001');
  const review=structuredClone(f.result);
  review.manifest.provider_attempt_id='different0000001';
  review.manifest.execution_evidence.path=second;
  envelope(f.root,second,review);
  assert.deepEqual(missing().map(g=>g.path),[second]);
  norm.doc.manifest.reviewer_id='another';
  norm.write();
  const report=inspectRun(f.root);
  assert.ok(report.gaps.some(g=>g.path===norm.path && g.reason==='Findings result identity or schema invalid'));
  assert.deepEqual(missing().map(g=>g.path).sort(),[f.path,second].sort());
});

test('Review and Normalize orchestration results verify linked launch evidence and withhold private causes',()=>{
  const f=reviewCaptureFixture();
  failedReview(f);
  const review=f.result;
  review.capture=null;
  delete review.manifest.execution_evidence;
  Object.assign(review.manifest,{classification:'launch_failed',recorded_by:'orchestration'});
  const group=findingsEnvelope(f,'normalize');
  Object.assign(group.doc.manifest,{classification:'launch_failed',recorded_by:'orchestration'});
  const launchPath=f.dir+'/evidence/launch/2.json';
  const launch={schema_version:'provider-launch-evidence.v1',run_id:diagnosticsRun,provider:'codex',provider_attempt_id:attempt,
    launch_attempt:2,error:'ECS.AmazonECSException',original_request_id:'launch-request',ecr_probe:{status:'not_found'}};
  const normalizePath=group.path.replace('result.json.gz','launch-evidence');
  const normalizeLaunch={schema_version:'extraction-launch-evidence.v1',run_id:diagnosticsRun,provider:'codex',provider_attempt_id:attempt,
    normalization_attempt_id:attempt,error:'States.TaskFailed',task_arn:diagnosticTask('extract'),cause_withheld:true,cause:'PRIVATE cause'};
  review.manifest.launch_evidence=put(f.root,launchPath,launch);
  group.doc.manifest.launch_evidence=put(f.root,normalizePath,normalizeLaunch);
  f.write(); group.write();
  let report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.captures,[]);
  assert.deepEqual(report.attempts.map(a=>[a.stage,a.classification,a.recorded_by]).sort(),[
    ['normalize','launch_failed','orchestration'],['review','launch_failed','orchestration'],
  ]);
  assert.deepEqual(report.launches.map(l=>[l.path,l.task,l.error,l.original_request,l.cause_withheld]).sort(),[
    [normalizePath,normalizeLaunch.task_arn,'States.TaskFailed',undefined,true],
    [launchPath,undefined,'ECS.AmazonECSException','launch-request',undefined],
  ].sort());
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));

  review.manifest.launch_evidence=put(f.root,launchPath,{...launch,run_id:'different0000001'});
  f.write();
  put(f.root,normalizePath,{...normalizeLaunch,normalization_attempt_id:'different0000001'});
  report=inspectRun(f.root);
  assert.deepEqual(report.gaps.map(g=>[g.path,g.reason]).sort(),[
    [f.path,'referenced launch evidence missing'],[group.path,'Evidence size/hash mismatch'],
  ].sort());
});

test('fidelity warnings link verified Normalize results and remain advisory without exposing reasons',()=>{
  const f=reviewCaptureFixture();
  const norm=findingsEnvelope(f,'normalize',{calls:[{}],outcome:'success'});
  const extraction=norm.write();
  const warning={finding_id:'codex-entry-1',provider:'codex',provider_attempt_id:attempt,extraction,
    group_representative:'codex-entry-1',selected:true,reason:'PRIVATE model judgment'};
  const warnings={schema_version:'fidelity-warnings.v1',run_id:diagnosticsRun,normalization_attempt_id:attempt,
    warnings:[warning,{...warning,finding_id:'codex-entry-2',selected:false}]};
  const group=findingsEnvelope(f,'consolidate',{outcome:'success',warnings});
  group.write();
  let report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.warnings.map(w=>[w.path,w.finding_id,w.selected,w.extraction,w.extraction_evidence,w.reason_available]),[
    [group.path,'codex-entry-1',true,norm.path,'verified',true],
    [group.path,'codex-entry-2',false,norm.path,'verified',true],
  ]);
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  group.embed('warnings',{...warnings,warnings:[{...warning,extraction:{...extraction,sha256:'0'.repeat(64)}}]});
  group.write();
  report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[{path:group.path,reason:'fidelity warning Normalize evidence missing'}]);
  assert.equal(report.warnings[0].extraction_evidence,'missing');
  group.doc.warnings=Buffer.from('{"tampered":true}').toString('base64');
  group.write();
  assert.deepEqual(inspectRun(f.root).gaps,[{path:group.path,reason:'Evidence size/hash mismatch'}]);
});

test('retained timing measures a wall-clock envelope and time after the last model call',()=>{
  const f=reviewCaptureFixture();
  failedReview(f);
  f.capture.metadata.native_elapsed_ms=4200;
  const event=(time,elapsed_ms)=>({name:'stage',stage:'review',time,elapsed_ms});
  f.result.measurements.events=[event(diagnosticTime,0),event('2026-11-24T10:00:08Z',8000)];
  inlineReview(f);
  const group=findingsEnvelope(f,'consolidate',{calls:[
    {started:'2026-11-24T10:00:02Z',completed:'2026-11-24T10:00:15Z',elapsed_ms:13000},
    {started:'2026-11-24T10:00:03Z',completed:'2026-11-24T10:00:12Z',elapsed_ms:9000},
  ]});
  group.doc.measurements.events=[event('2026-11-24T10:00:20Z',18000)];
  group.write();
  const report=inspectRun(f.root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.captures.find(c=>c.path===f.path).native_elapsed_ms,4200);
  assert.deepEqual(report.latency,{basis:'retained stage envelope; not webhook admission or a sum of parallel work',
    observed_started:'2026-11-24T10:00:00.000Z',observed_finished:'2026-11-24T10:00:20.000Z',
    observed_elapsed_ms:20000,after_last_model_call_ms:5000});
});

test('execution-end history retains branch queue and run timings plus safe joined diagnostics',()=>{
  const {root}=fixture(true);
  const instances=[
    {reviewer_id:'codex',provider:'codex',attempt_id:attempt,reconciliation:'unreconciled',extraction:'skipped_native_failure',unreconciled_error:'States.Timeout'},
    {reviewer_id:'grok',provider:'grok',attempt_id:attempt,reconciliation:'invalid',extraction:'invalid',invalid_reason:'identity_mismatch'},
    {reviewer_id:'claude',provider:'claude',attempt_id:attempt,reconciliation:'unreconciled',extraction:'skipped_native_failure',unreconciled_error:'PRIVATE\ncause',invalid_reason:'x'.repeat(251)},
  ];
  const at=seconds=>new Date(Date.parse(diagnosticTime)+seconds*1000).toISOString();
  const history=[
    {type:'ExecutionStarted'},
    {type:'TaskStateEntered',state:'ReviewMachineExtract',time:at(1),reviewer:'codex'},
    {type:'TaskScheduled',time:at(2)},
    {type:'TaskStarted',time:at(5)},
    {type:'TaskFailed',time:at(65),error:'States.TaskFailed'},
    {type:'TaskStateEntered',state:'ReviewMachineNormalize',time:at(70)},
    {type:'TaskStateEntered',state:'ReviewMachineReportUnreconciled',time:at(72),join_results:{received_count:2,instances}},
    {type:'ExecutionFailed',time:at(73)},
  ];
  const path='execution-end/0-0.json';
  const write=()=>currentEnd(root,0,0,history,[],'FAILED');
  write();
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  const [extract,group]=report.workflow.tasks;
  assert.equal(report.workflow.path,path);
  assert.deepEqual([extract.state,extract.reviewer_id,extract.scheduled_to_started_ms,extract.started_to_completed_ms,extract.outcome],
    ['ReviewMachineExtract','codex',3000,60000,'failed']);
  assert.deepEqual([group.state,group.reviewer_id],['ReviewMachineNormalize',undefined]);
  const [joined]=report.joins;
  assert.deepEqual([joined.decision,joined.expected,joined.received],['blocked',3,2]);
  assert.deepEqual(joined.instances.map(i=>[i.unreconciled_error,i.invalid_reason]),
    [['States.Timeout',undefined],[undefined,'identity_mismatch'],[undefined,undefined]]);
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  for(const join_results of [{instances,received_count:-1},{received_count:2,instances:[{...instances[0],extraction:'unknown'}]}]) {
    history[6].join_results=join_results;
    write();
    const invalid=inspectRun(root);
    assert.deepEqual(invalid.gaps,[{path,reason:'Invalid join results'}]);
    assert.deepEqual(invalid.joins,[]);
  }
});

test('current results distinguish unsupported manifests and sanitized inspection failures',()=>{
  const f=reviewCaptureFixture();
  const norm=findingsEnvelope(f,'normalize'), group=findingsEnvelope(f,'consolidate');
  f.result.manifest.schema_version='provider-attempt-manifest.unknown';
  norm.doc.manifest.schema_version='extraction-attempt-manifest.unknown';
  group.doc.manifest.schema_version='normalization-attempt-manifest.unknown';
  f.write(); norm.write(); group.write();
  let report=inspectRun(f.root);
  assert.deepEqual(report.attempts,[]);
  assert.deepEqual(report.gaps.map(g=>[g.path,g.reason]).sort(),[
    [f.path,'Review result identity or schema invalid'],[norm.path,'Findings result identity or schema invalid'],
    [group.path,'Findings result identity or schema invalid'],
  ].sort());

  put(f.root,f.path,gzipSync('PRIVATE malformed JSON'));
  put(f.root,norm.path,gzipSync(Buffer.from([0xff])));
  report=inspectRun(f.root);
  assert.ok(report.gaps.some(g=>g.path===f.path && g.reason==='evidence JSON invalid'));
  assert.ok(report.gaps.some(g=>g.path===norm.path && g.reason==='evidence inspection failed: TypeError'));
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
});

test('sealed outputs refuse symlinks and isolate a part with an unsupported schema',()=>{
  const f=reviewCaptureFixture();
  failedReview(f);
  const key=f.dir+'/output/000001.gz', unknown=f.dir+'/output/000003.gz';
  const full=f.encodedPart(1,[{sequence:1,stream:'stdout',data:Buffer.alloc(4*1024*1024,0x61)}]);
  const pin=put(f.root,'full.part.gz',full);
  mkdirSync(join(f.root,key,'..'),{recursive:true});
  symlinkSync(join(resolve(f.root),pin.path),join(f.root,key));
  envelope(f.root,unknown,{schema_version:'agent-output-part.unknown',identity:f.capture.identity,sequence:3,records:[]});
  f.capture.parts=[{sequence:1,size_bytes:pin.size_bytes,sha256:pin.sha256}];
  f.capture.retained_bytes=4*1024*1024;
  f.capture.final_part=f.encodedPart(2,[]).toString('base64');
  f.write();
  const report=inspectRun(f.root);
  assert.deepEqual([report.captures[0].integrity,report.captures[0].complete],['not_verified',false]);
  assert.deepEqual(new Set(report.gaps.filter(g=>g.path===key).map(g=>g.reason)),
    new Set(['symlink refused','sealed capture part is invalid']));
  assert.ok(report.gaps.some(g=>g.path===unknown && g.reason==='sealed capture part is invalid'));
});

test('reconciliation failure reports safe correlation until a matching Review result exists',()=>{
  const f=reviewCaptureFixture('grok');
  failedReview(f);
  f.result.capture=null;
  delete f.result.manifest.execution_evidence;
  const path=f.dir+'/evidence/reconciliation-failures/1-request-123.json';
  const record={schema_version:'provider-reconciliation-failure.v2',path,run_id:diagnosticsRun,provider:'grok',reviewer_id:'grok',
    provider_attempt_id:attempt,launch_attempt:1,correlation_id:'request-123',workflow_error:'ECS.AccessDeniedException',
    phase:'provider_manifest_persistence',code:'manifest_write_failed',detail:'Provider result could not be retained.',
    cause:'PRIVATE workflow cause',service:{service:'S3',operation:'PutObject',code:'AccessDenied',http_status:403,
      request_id:'s3-request',transport:'service',message:'PRIVATE error body'}};
  put(f.root,path,record);
  let report=inspectRun(f.root);
  assert.deepEqual(report.reconciliations.map(r=>[r.path,r.attempt,r.launch_attempt,r.correlation,r.service_code,r.request]),
    [[path,attempt,1,'request-123','AccessDenied','s3-request']]);
  assert.deepEqual(report.gaps,[{path,reason:'provider completion missing after reconciliation failure'}]);
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));

  f.result.manifest.run_id='different0000001';
  f.write();
  report=inspectRun(f.root);
  assert.ok(report.gaps.some(g=>g.path===f.path && g.reason==='Review result identity or schema invalid'));
  assert.ok(report.gaps.some(g=>g.path===path && g.reason==='provider completion missing after reconciliation failure'));
  f.result.manifest.run_id=diagnosticsRun;
  f.write();
  assert.deepEqual(inspectRun(f.root).gaps,[]);

  rmSync(join(f.root,'prepare/result.json.gz'));
  report=inspectRun(f.root);
  assert.deepEqual(report.attempts,[]);
  assert.deepEqual(report.reconciliations,[]);
  assert.ok(report.gaps.some(g=>g.path===path && g.reason==='reconciliation failure evidence identity invalid'));
});
