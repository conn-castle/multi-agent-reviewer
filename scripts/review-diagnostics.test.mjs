import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, writeFileSync, symlinkSync, readFileSync, renameSync, rmSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import { join, resolve } from 'node:path';
import { createHash } from 'node:crypto';
import { gzipSync } from 'node:zlib';
import { inspectRun } from './review-diagnostics.mjs';
import { inspectOutput } from './review-agent-output.mjs';

function fixture(bucketLayout = false) {
  mkdirSync('.agent-layer/tmp', {recursive:true});
  const download=mkdtempSync('.agent-layer/tmp/diagnostics-test-');
  const root=bucketLayout ? join(download,'runs','abcdefghijklmnop') : download;
  mkdirSync(root,{recursive:true});
  writeFileSync(join(root,'run-manifest.json'),JSON.stringify({run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)}));
  const dir=join(root,'providers/grok/review/abcdefghijklmnop/evidence/native');
  mkdirSync(dir,{recursive:true});
  return {root,dir,download};
}

test('offline diagnostics shows the review description bound to the original manifest',()=>{
  const {root}=fixture(true);
  const path='review-description.json';
  const manifest=Buffer.from(JSON.stringify({schema_version:'run-manifest.v2',run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)}));
  writeFileSync(join(root,'run-manifest.json'),manifest);
  const description={schema_version:'review-description.v1',source:'github_preparation',observed_at:'2026-11-22T12:00:00Z',
    run_manifest:{path:'run-manifest.json',size_bytes:manifest.length,sha256:createHash('sha256').update(manifest).digest('hex')},
    title:'  Fork <change> ü  ',author_id:2**53,author_login:'octocat',head_ref:'topic/fork',base_ref:'main',
    base_repository:'acme/widget',unavailable:{head_repository:'not_reported'}};
  assert.equal(inspectRun(root).review_description,undefined);
  writeFileSync(join(root,path),JSON.stringify(description));
  let report=inspectRun(root);
  assert.deepEqual(report.review_description,{path,...description});
  assert.deepEqual(report.gaps,[]);
  for(const invalid of [
    {...description,title:'line\nbreak'},
    {...description,unavailable:{head_repository:'made_up'}},
    {...description,run_manifest:{...description.run_manifest,sha256:'b'.repeat(64)}},
  ]) {
    writeFileSync(join(root,path),JSON.stringify(invalid));
    report=inspectRun(root);
    assert.equal(report.review_description,undefined);
    assert.ok(report.gaps.some(g=>g.path===path));
  }
});

test('offline diagnostics reads workflow facts from the generation-zero end record',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='execution-end/0-0.json', legacy='review-description.json';
  const manifest=Buffer.from(JSON.stringify({schema_version:'run-manifest.v2',run_id:run,head_commit:'a'.repeat(40)}));
  writeFileSync(join(root,'run-manifest.json'),manifest);
  const time='2026-11-22T12:00:00Z';
  const description={schema_version:'review-description.v1',source:'github_preparation',observed_at:time,
    run_manifest:{path:'run-manifest.json',size_bytes:manifest.length,sha256:createHash('sha256').update(manifest).digest('hex')},
    title:'Original preparation',unavailable:{author_id:'not_reported',author_login:'not_reported',head_ref:'not_reported',
      base_ref:'not_reported',head_repository:'not_reported',base_repository:'not_reported'}};
  const instance={reviewer_id:'grok',provider:'grok',attempt_id:'grok000000000000',reconciliation:'recorded',
    extraction:'failed',extraction_report_error:'Lambda.ServiceException'};
  const end={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'SUCCEEDED',
    execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+run,review_description:description,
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
  put(root,legacy,{...description,title:'bad\ntitle'});
  report=inspectRun(root);
  assert.deepEqual(report.review_description,{path,...description});
  assert.deepEqual(report.gaps.map(g=>g.path),[legacy]);
  put(root,recoveredPath,{...redrive,review_description:{...description,title:'Conflicting preparation'}});
  report=inspectRun(root);
  assert.equal(report.review_description,undefined);
  assert.deepEqual(report.gaps,[
    {path:legacy,reason:'review description or its run manifest binding is invalid'},
    {path,reason:'conflicting descriptions'},
    {path:recoveredPath,reason:'conflicting descriptions'},
  ]);
  rmSync(join(root,recoveredPath));
  put(root,legacy,description);
  report=inspectRun(root);
  assert.deepEqual(report.review_description,{path:legacy,...description});
  assert.deepEqual(report.gaps,[]);
  put(root,legacy,{...description,title:'Different legacy observation'});
  report=inspectRun(root);
  assert.equal(report.review_description,undefined);
  assert.deepEqual(report.gaps,[legacy,path].map(path=>({path,reason:'conflicting descriptions'})));
  rmSync(join(root,legacy));
  put(root,path,{...end,review_description:{...description,run_manifest:{...description.run_manifest,sha256:'b'.repeat(64)}}});
  report=inspectRun(root);
  assert.equal(report.review_description,undefined);
  assert.ok(report.gaps.some(g=>g.path===path && g.reason.includes('binding')));
});

test('offline workflow timings use the longest cut of each execution',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', time='2026-11-22T12:00:00Z';
  const prefix='arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:';
  const first={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'FAILED',
    execution_arn:prefix+run,history:[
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

test('offline diagnostics keeps legacy workflow timings when the original end has no tasks',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', time='2026-11-22T12:00:00Z';
  const path='execution-end/0-0.json', legacyPath='status/history/aaaaaaaaaaaaaaaa.json';
  const end={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'SUCCEEDED',
    execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+run,history:[]};
  put(root,path,end);
  assert.deepEqual(inspectRun(root).workflow,{path,tasks:[]});

  put(root,legacyPath,{version:'workflow-timing.v2',events:[
    {id:1,previous:0,type:'TaskStateEntered',state:'ReviewMachineExtract',time},
    {id:2,previous:1,type:'TaskStarted',time},
    {id:3,previous:2,type:'TaskSucceeded',time:'2026-11-22T12:00:02Z'},
  ]});
  for(const history of [[],[{id:1,previous:0,type:'ExecutionStarted',time}]]) {
    put(root,path,{...end,history});
    const report=inspectRun(root);
    assert.equal(report.workflow.path,legacyPath);
    assert.equal(report.workflow.tasks[0].started_to_completed_ms,2000);
    assert.deepEqual(report.workflows,[{execution_arn:end.execution_arn,generation:0,attempt:0,path,tasks:[]}]);
  }

  put(root,path,{...end,history:[{id:1,previous:0,type:'TaskStateEntered',state:'ReviewMachineNormalize',time}]});
  const report=inspectRun(root);
  assert.equal(report.workflow.path,path);
  assert.equal(report.workflow.tasks[0].state,'ReviewMachineNormalize');
});

test('offline diagnostics reads legacy join reconciliation without extraction',()=>{
  const {root}=fixture(true);
  const path='status/join/abcdefghijklmnop.json';
  put(root,path,{version:'review-join.v1',decision:'blocked',expected_count:2,received_count:1,instances:[
    {reviewer_id:'codex',provider:'codex',attempt_id:'codexattempt0001',outcome:'unreconciled'},
    {reviewer_id:'grok',provider:'grok',attempt_id:'grokattempt00001',outcome:'missing'},
  ]});
  const report=inspectRun(root);
  assert.deepEqual(report.joins[0].instances,[
    {reviewer_id:'codex',provider:'codex',attempt:'codexattempt0001',reconciliation:'unreconciled'},
    {reviewer_id:'grok',provider:'grok',attempt:'grokattempt00001',reconciliation:'missing'},
  ]);
  assert.equal(report.joins[0].decision,'blocked');
  assert.equal(report.joins[0].expected,2);
  assert.equal(report.joins[0].received,1);
});

test('offline diagnostics reports invalid legacy join counts and outcomes as gaps',()=>{
  const {root}=fixture(true);
  const path='status/join/abcdefghijklmnop.json';
  const known={version:'review-join.v1',decision:'blocked',expected_count:2,received_count:1,instances:[
    {reviewer_id:'codex',provider:'codex',attempt_id:'codexattempt0001',outcome:'unreconciled'},
    {reviewer_id:'grok',provider:'grok',attempt_id:'grokattempt00001',outcome:'missing'},
  ]};
  for(const edit of [
    {expected_count:0,received_count:0,instances:[]},
    {expected_count:3}, {received_count:-1}, {received_count:0.5},
    {instances:[{...known.instances[0],outcome:'bogus'},known.instances[1]]},
    {instances:known.instances.toReversed()},
    {instances:[known.instances[0],{...known.instances[1],outcome:'recorded'}]},
  ]) {
    put(root,path,{...known,...edit});
    const report=inspectRun(root);
    assert.deepEqual(report.joins,[]);
    assert.deepEqual(report.gaps,[{path,reason:'join evidence invalid'}]);
  }

  // Older reporters counted extra results while storing only roster entries.
  put(root,path,{...known,received_count:3,instances:[known.instances[0],{...known.instances[1],outcome:'recorded'}]});
  const report=inspectRun(root);
  assert.equal(report.joins[0].received,3);
  assert.deepEqual(report.gaps,[]);
});

test('Publish diagnostics reads the result and keeps historical timing',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='publish/2-1/result.json', time='2026-11-22T12:00:00Z';
  const taskARN='arn:aws:ecs:us-east-1:123456789012:task/cluster/publish';
  const oldARN='arn:aws:ecs:us-east-1:123456789012:task/cluster/older';
  const event={version:'stage-timing.v1',stage:'finalize',run_id:run,phase:'completed',time,elapsed_ms:12};
  const body={schema_version:'publish-result.v1',run_id:run,generation:2,redrive_count:1,outcome:'published',classification:'success',
    github_review_id:451,marker:`<!-- mar-review run="${run}" -->`,history_run_id:run,inline_comments:0,
    measurements:{task:{version:'task-timing.v1',TaskARN:taskARN,PullStartedAt:time},
      events:[{...event,name:'github_query',request_id:'test-request',duration_ms:12},{...event,name:'stage'}]},
    resources:{sample_count:3}};
  put(root,path,body);
  const old='finalization/timing/abcdefghijklmnop';
  put(root,old+'/task.json',{version:'task-timing.v1',TaskARN:oldARN});
  put(root,old+'/0001.json',{...event,name:'database_history_write',duration_ms:10});
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.publish_results.map(r=>[r.path,r.outcome,r.github_review_id,r.history_run_id,r.inline_comments,r.resources.sample_count]),
    [[path,'published','451',run,0,3]]);
  assert.deepEqual(report.stages.filter(s=>s.duration_ms!==undefined).map(s=>[s.name,s.duration_ms,s.request_id]),
    [['database_history_write',10,undefined],['github_query',12,'test-request']]);
  assert.deepEqual(report.tasks.map(t=>[t.task,t.pull_started]),[[oldARN,undefined],[taskARN,time]]);
  put(root,old+'/task.json',{version:'task-timing.v1',TaskARN:taskARN});
  report=inspectRun(root);
  assert.deepEqual(report.publish_results,[]);
  assert.deepEqual(report.stages.map(s=>[s.path,s.stage]),[[old+'/0001.json','publish']]);
  assert.deepEqual(report.gaps,[{path,reason:'publish result and legacy timing describe the same task'}]);
  put(root,path,{...body,redrive_count:0});
  report=inspectRun(root);
  assert.deepEqual(report.publish_results,[]);
  assert.deepEqual(report.gaps,[{path,reason:'publish result identity or schema invalid'}]);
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

test('Publish diagnostics requires exact field names and accepts an empty history ID on failure',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', path='publish/0-0/result.json';
  const body={schema_version:'publish-result.v2',run_id:run,generation:0,redrive_count:0,outcome:'failed',
    classification:'finalizer_failed',failure_phase:'database',history_run_id:'',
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
    [[], 'Schema_Version','publish-result.v1'],
    [[], 'Fixture',true],
    [[], 'History_Run_ID',run],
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

test('Publish diagnostics leaves historical timing unattributed when history lacks a task ARN',()=>{
  const {root}=fixture(true);
  const run='abcdefghijklmnop', time='2026-11-22T12:00:00Z';
  const history=[
    {id:1,previous:0,type:'ExecutionStarted'},
    {id:2,previous:1,type:'TaskStateEntered',state:'ReviewMachineFinalize'},
    {id:3,previous:2,type:'TaskScheduled'},
    {id:4,previous:3,type:'TaskSubmitted'},
    {id:5,previous:4,type:'TaskSucceeded'},
    {id:6,previous:5,type:'ExecutionSucceeded'},
  ];
  const end={schema_version:'execution-end.v1',run_id:run,generation:0,redrive_count:0,status:'SUCCEEDED',
    execution_arn:`arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:${run}`,history,
    tasks:[{submitted_event_id:4,state:'ReviewMachineFinalize',unavailable:{task_arn:'not_reported'}}]};
  put(root,'execution-end/0-0.json',end);
  let report=inspectRun(root);
  assert.equal(report.execution_ends.length,1);
  assert.deepEqual(report.gaps,[]);
  const path='finalization/timing/abcdefghijklmnop/0001.json';
  put(root,path,{version:'stage-timing.v1',stage:'finalize',run_id:run,name:'stage',phase:'completed',time,elapsed_ms:12});
  report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.stages.map(s=>[s.path,s.attribution]),[[path,'unattributed']]);

  const expected='arn:aws:ecs:us-east-1:123456789012:task/cluster/publish';
  put(root,'execution-end/0-0.json',{...end,tasks:[{submitted_event_id:4,state:'ReviewMachineFinalize',task_arn:expected}]});
  const resultPath='publish/0-0/result.json';
  const legacyResult={schema_version:'publish-result.v1',run_id:run,generation:0,redrive_count:0,outcome:'skipped',
    classification:'no_publishable_review',history_run_id:run,measurements:{
      task:{version:'task-timing.v1',TaskARN:expected+'2'},
      events:[{version:'stage-timing.v1',stage:'finalize',run_id:run,name:'stage',phase:'completed',time,elapsed_ms:12}],
    }};
  for (const github_review_id of [undefined,0,null]) {
    put(root,resultPath,{...legacyResult,github_review_id});
    report=inspectRun(root);
    assert.deepEqual(report.publish_results.map(r=>[r.path,r.github_review_id]),[[resultPath,undefined]]);
    assert.deepEqual(report.gaps,[]);
  }
});

test('legacy Publish does not hide a missing Resume result and any launch of an attempt can own its result',()=>{
  const {root,download}=fixture(true);
  const run='abcdefghijklmnop';
  const arn=id=>'arn:aws:ecs:us-east-1:123456789012:task/cluster/'+id;
  const launch=(state,type)=>[
    {type:'TaskStateEntered',state:'ReviewMachine'+state}, {type:'TaskScheduled'},
    {type:'TaskSubmitted'}, {type},
  ];
  const end=(generation,redrive,status,events,tasks)=>put(root,`execution-end/${generation}-${redrive}.json`,{
    schema_version:'execution-end.v1',run_id:run,generation,redrive_count:redrive,status,
    execution_arn:`arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:${generation ? 'resume-'+run+'-'+generation : run}`,
    history:events.map((event,i)=>({id:i+1,previous:i,...event})),tasks,
  });
  const submitted=(id,state,task)=>({submitted_event_id:id,state:'ReviewMachine'+state,task_arn:arn(task)});
  const initial={type:'ExecutionStarted'}, succeeded={type:'ExecutionSucceeded'};
  end(0,0,'SUCCEEDED',[initial,...launch('Finalize','TaskSucceeded'),succeeded],[submitted(4,'Finalize','legacy')]);
  const legacy='finalization/timing/abcdefghijklmnop/task.json';
  put(root,legacy,{version:'task-timing.v1',TaskARN:arn('legacy')});
  const resume=[initial,...launch('Finalize','TaskFailed'),...launch('FinalizeRetry2','TaskFailed'),{type:'ExecutionFailed'}];
  end(1,0,'FAILED',resume,[submitted(4,'Finalize','earlier'),submitted(8,'FinalizeRetry2','later')]);
  end(1,1,'SUCCEEDED',[...resume,{type:'ExecutionRedriven'},...launch('Finalize','TaskFailed'),...launch('FinalizeRetry2','TaskSucceeded'),succeeded],
    [submitted(14,'Finalize','redrive'),{submitted_event_id:18,state:'ReviewMachineFinalizeRetry2',unavailable:{task_arn:'execution_data_truncated'}}]);

  const result={schema_version:'publish-result.v1',run_id:run,generation:1,redrive_count:0,
    outcome:'failed',classification:'finalizer_failed',failure_phase:'github',measurements:{
      task:{version:'task-timing.v1',TaskARN:arn('earlier')},
      events:[{version:'stage-timing.v1',stage:'finalize',run_id:run,name:'stage',phase:'completed',time:'2026-11-22T12:00:00Z',elapsed_ms:12}],
    }};
  const present='publish/1-0/result.json', absent='publish/1-1/result.json';
  const rejectedWithinTrace='finalization/timing/abcdefghijklmnop/0001.json';
  put(root,rejectedWithinTrace,{version:'invalid'});
  const rejectedGap={path:rejectedWithinTrace,reason:'legacy publish timing invalid'};
  put(root,present,result);
  let report=inspectRun(root);
  assert.deepEqual(report.publish_results.map(r=>r.path),[present]);
  assert.equal(report.tasks.find(t=>t.path===legacy)?.generation,0);
  assert.deepEqual(report.gaps,[rejectedGap,{path:absent,reason:'publish result missing'}]);

  const rejected='finalization/timing/task.json';
  put(root,rejected,{version:'task-timing.v1',TaskARN:'invalid'});
  assert.deepEqual(inspectRun(root).gaps.sort((a,b)=>a.path.localeCompare(b.path)),
    [rejectedGap,{path:rejected,reason:'legacy publish timing invalid'}]);
  rmSync(join(root,rejected));
  rmSync(join(root,rejectedWithinTrace));

  const unattributed='finalization/timing/bcdefghijklmnopq/0001.json';
  put(root,unattributed,result.measurements.events[0]);
  report=inspectRun(root);
  assert.equal(report.stages.find(s=>s.path===unattributed)?.attribution,'unattributed');
  assert.deepEqual(report.gaps,[]);
  rmSync(join(root,unattributed));

  // The collector cannot tell which generation an inaccessible legacy tree describes.
  for (const path of ['finalization/timing','finalization']) {
    const link=join(root,path), saved=join(download,'saved-legacy');
    renameSync(link,saved);
    symlinkSync(resolve(saved),link);
    assert.deepEqual(inspectRun(root).gaps,[{path,reason:'symlink refused'}]);
    rmSync(link);
    renameSync(saved,link);
  }

  put(root,absent,{...result,redrive_count:1,outcome:'published',classification:'success',failure_phase:undefined,
    github_review_id:451,history_run_id:run,marker:`<!-- mar-review run="${run}" -->`,
    measurements:{...result.measurements,task:{version:'task-timing.v1',TaskARN:arn('unreportedRetry')}}});
  report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.publish_results.map(r=>[r.path,r.github_review_id,r.history_run_id]),
    [[present,undefined,undefined],[absent,'451',run]]);

  put(root,absent,{...result,redrive_count:1});
  report=inspectRun(root);
  assert.deepEqual(report.publish_results.map(r=>r.path),[present]);
  assert.deepEqual(report.gaps,[{path:absent,reason:'publish task identity does not match the execution attempt'}]);
});

test('superseded attempt manifest schemas are explicit gaps, never decoded attempts',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'providers/grok/review/abcdefghijklmnop/manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v2',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'success'}));
  mkdirSync(join(root,'normalization/ponmlkjihgfedcba'),{recursive:true});
  writeFileSync(join(root,'normalization/ponmlkjihgfedcba/manifest.json'),JSON.stringify({schema_version:'normalization-attempt-manifest.v6',normalization_attempt_id:'ponmlkjihgfedcba',outcome:'success'}));
  const report=inspectRun(root);
  for(const path of ['providers/grok/review/abcdefghijklmnop/manifest.json','normalization/ponmlkjihgfedcba/manifest.json'])
    assert.ok(report.gaps.some(g=>g.path===path && g.reason==='attempt manifest schema unsupported'),path);
  assert.deepEqual(report.attempts,[]);
});

test('Consolidate verifies Agent Layer call captures without inventing a top-level capture',()=>{
  const {root}=fixture();
  const attempt='normalization/ponmlkjihgfedcba', capture=attempt+'/evidence/extract-0-call-01';
  mkdirSync(join(root,capture),{recursive:true});
  const artifact=Buffer.from('private native transcript');
  const kinds=['dispatch-prompt','dispatch-prompt.txt','dispatch-provider.stdout','dispatch-provider.stderr','dispatch-provider.events','dispatch-result.md','dispatch-worker.log','dispatch-dispatch.json','finding-artifact','group-artifact'];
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
    writeFileSync(join(root,attempt,'manifest.json'),JSON.stringify({schema_version:'normalization-attempt-manifest.v7',call_log:{path:'call-log',size_bytes:log.length,sha256:createHash('sha256').update(log).digest('hex')}}));
  }
  manifest([{call_id:'extract-0-call-01',execution_evidence:ref}]);
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.captures[0].integrity,'verified');
  assert.equal(report.captures[0].chunks,kinds.length);
  assert.ok(!JSON.stringify(report).includes('private native transcript'));
  // Still reject genuine missing references and corrupt retained content.
  manifest([{call_id:'extract-0-call-01'}]);
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='consolidate call evidence missing'));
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
  writeFileSync(join(root,attempt,'manifest.json'),JSON.stringify({schema_version:'normalization-attempt-manifest.v7',call_log:{path:'native-output',size_bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}}));
  const gaps=inspectRun(root).gaps.filter(g=>g.path===attempt+'/manifest.json');
  assert.deepEqual(gaps,[{path:attempt+'/manifest.json',reason:'consolidate call-log reference invalid'}]);
});

test('dispatch-only and group-only partial captures still report a missing terminal index',()=>{
  for(const stream of ['dispatch-provider.events','group-artifact']) {
    const {root,dir}=fixture();
    writeFileSync(join(dir,'000001-'+stream),'partial');
    assert.ok(inspectRun(root).gaps.some(g=>g.reason.startsWith('terminal evidence index missing')));
  }
});

test('Muse trace chunks retain index and hash validation without exposing private content',()=>{
  const {root,dir}=fixture();
  const name='000001-muse-trace-1', body=Buffer.from('private Muse workflow trace');
  const chunkPath=join(dir,name);
  writeFileSync(chunkPath,body);
  assert.ok(inspectRun(root).gaps.some(g=>g.reason.startsWith('terminal evidence index missing')));
  const index={version:'execution-evidence.v1',complete:true,chunks:[{
    stream:'muse-trace-1',key:'native/'+name,bytes:body.length,sha256:createHash('sha256').update(body).digest('hex'),
  }]};
  writeFileSync(join(dir,'index.json'),JSON.stringify(index));
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.captures[0].integrity,'verified');
  assert.ok(!JSON.stringify(report).includes(body.toString()));
  writeFileSync(chunkPath,'corrupted');
  report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
  assert.equal(report.captures[0].integrity,'not_verified');
  for(const invalid of ['000001-muse-trace','000001-muse-trace-1-extra','000001-arbitrary-trace-1']) {
    writeFileSync(join(dir,'index.json'),JSON.stringify({...index,chunks:[{...index.chunks[0],key:'native/'+invalid}]}));
    assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Invalid evidence chunk identity'));
  }
});

test('Muse accounting exposes per-model counters and withholds unknown totals',()=>{
  const {root,dir}=fixture();
  const body=Buffer.from('private Muse session records'), name='000001-muse-session-1';
  writeFileSync(join(dir,name),body);
  const counters={input_tokens:13,cached_input_tokens:3,cache_write_input_tokens:0,output_tokens:7,reasoning_output_tokens:2,total_tokens:20};
  const usage={status:'complete',request_count:1,observed:counters,total:counters,models:[{model:'muse-fixture',request_count:1,observed:counters}]};
  const index={version:'execution-evidence.v1',provider:'muse',operation:'review',complete:true,muse_review_usage:usage,chunks:[{stream:'muse-session-1',key:'native/'+name,bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}]};
  const save=value=>writeFileSync(join(dir,'index.json'),JSON.stringify(value));
  save(index);
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.captures[0].muse_review_usage.status,'complete');
  assert.deepEqual(report.captures[0].muse_review_usage.total,counters);
  assert.equal(report.captures[0].muse_review_usage.models[0].model,'muse-fixture');
  assert.ok(!JSON.stringify(report).includes(body.toString()));
  for(const status of ['partial','unavailable']) {
    save({...index,muse_review_usage:{...usage,status,total:undefined,reasons:['child_session_usage_missing']}});
    const accounting=inspectRun(root).captures[0].muse_review_usage;
    assert.equal(accounting.status,status);
    assert.equal(accounting.total,undefined);
  }
  save({...index,muse_review_usage:undefined});
  assert.equal(inspectRun(root).captures[0].muse_review_usage.status,'unavailable');
  save({...index,muse_review_usage:{...usage,models:[{...usage.models[0],request_count:2}]}});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Invalid Muse usage counters'));
  // Workflow children can route to other models; per-model counters must sum to the run.
  const half={input_tokens:6,cached_input_tokens:1,cache_write_input_tokens:0,output_tokens:3,reasoning_output_tokens:1,total_tokens:9};
  const rest={input_tokens:7,cached_input_tokens:2,cache_write_input_tokens:0,output_tokens:4,reasoning_output_tokens:1,total_tokens:11};
  const split={...usage,request_count:2,models:[{model:'muse-child',request_count:1,observed:rest},{model:'muse-fixture',request_count:1,observed:half}]};
  save({...index,muse_review_usage:split});
  report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.captures[0].muse_review_usage.models.map(m=>[m.model,m.requests]),[['muse-child',1],['muse-fixture',1]]);
  assert.deepEqual(report.captures[0].muse_review_usage.total,counters);
  save({...index,muse_review_usage:{...split,models:[split.models[0],{...split.models[1],observed:{...half,output_tokens:4,total_tokens:10}}]}});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Invalid Muse usage counters'));
  save({...index,muse_review_usage:{...usage,status:'partial'}});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Unknown Muse usage has a complete total'));
  save({...index,muse_review_usage:{...usage,total:undefined}});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Incomplete Muse usage marked complete'));
});

test('retained reconciliation failures surface correlation and missing completion without private text',()=>{
  const {root,dir}=fixture();
  const rel='providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  const record={schema_version:'provider-reconciliation-failure.v2',detail:'provider attempt manifest could not be written',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed',service:{service:'S3',operation:'PutObject',code:'AccessDenied',http_status:403,request_id:'s3-request',transport:'service',message:'private SDK text'},cause:'private Cause',Environment:{secret:'private token'}};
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
  assert.ok(report.gaps.some(g=>g.reason==='review attempt run identity invalid'));
  assert.ok(report.gaps.some(g=>g.reason==='provider completion missing after reconciliation failure'));
  record.run_id='ponmlkjihgfedcba';
  writeFileSync(join(root,rel),JSON.stringify(record));
  report=inspectRun(root);
  assert.equal(report.reconciliations.length,0);
  assert.ok(report.gaps.some(g=>g.reason==='reconciliation failure evidence identity invalid'));
});

test('v2 reconciliation failures surface the reviewer instance and bounded authored detail',()=>{
  const {root}=fixture();
  const rel='providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  const record={schema_version:'provider-reconciliation-failure.v2',run_id:'abcdefghijklmnop',provider:'grok',reviewer_id:'grok-strict',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed',detail:'provider attempt manifest could not be written',service:{service:'S3',operation:'PutObject',code:'AccessDenied',http_status:403,request_id:'s3-request',transport:'service'}};
  writeFileSync(join(root,rel),JSON.stringify(record));
  let report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.equal(report.reconciliations[0].reviewer_id,'grok-strict');
  assert.equal(report.reconciliations[0].detail,'provider attempt manifest could not be written');
  assert.equal(report.reconciliations[0].code,'manifest_write_failed');
  assert.ok(!report.gaps.some(g=>g.reason==='reconciliation failure evidence identity invalid'));
  assert.ok(!report.gaps.some(g=>g.reason==='reconciliation failure detail missing or invalid'));
  // The reviewer instance is optional in v2.
  const {reviewer_id:_omitted,...withoutReviewer}=record;
  writeFileSync(join(root,rel),JSON.stringify(withoutReviewer));
  report=inspectRun(root);
  assert.equal(report.reconciliations.length,1);
  assert.equal(report.reconciliations[0].reviewer_id,undefined);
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
    schema_version:'provider-attempt-manifest.v3',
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
    schema_version:'provider-attempt-manifest.v3',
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

test('invalid run-manifest is a gap not a crash',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'run-manifest.json'),'{');
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify({schema_version:'provider-attempt-manifest.v3',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'failed'}));
  const report=inspectRun(root);
  assert.ok(report.gaps.length>0);
  assert.ok(report.gaps.some(g=>g.path==='run-manifest.json' && g.reason==='evidence JSON invalid'));
});

test('undefined run identities do not satisfy provider completion matching',()=>{
  const {root}=fixture();
  writeFileSync(join(root,'run-manifest.json'),JSON.stringify({head_commit:'a'.repeat(40)}));
  const rel='providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures/0-request-123.json';
  mkdirSync(join(root,'providers/grok/review/abcdefghijklmnop/evidence/reconciliation-failures'),{recursive:true});
  writeFileSync(join(root,rel),JSON.stringify({schema_version:'provider-reconciliation-failure.v2',detail:'provider attempt manifest could not be written',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',launch_attempt:0,correlation_id:'request-123',path:rel,workflow_error:'ECS.AccessDeniedException',phase:'provider_manifest_persistence',code:'manifest_write_failed'}));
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
    schema_version:'provider-attempt-manifest.v3',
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

const sha=body=>createHash('sha256').update(body).digest('hex');
function put(root,path,body) {
  mkdirSync(join(root,path,'..'),{recursive:true});
  const bytes=Buffer.isBuffer(body)?body:Buffer.from(typeof body==='string'?body:JSON.stringify(body));
  writeFileSync(join(root,path),bytes);
  return {path,size_bytes:bytes.length,sha256:sha(bytes)};
}
const run='abcdefghijklmnop', norm='normattempt00001', attempt='codexattempt0001';
// A successful native review plus its own committed extraction record.
function extractionRun({extraction=true}={}) {
  const {root}=fixture();
  const reviewDir='providers/codex/review/'+attempt;
  const capture=put(root,reviewDir+'/evidence/native/index.json',{version:'execution-evidence.v1',complete:true,chunks:[]});
  const native=put(root,reviewDir+'/native-output','PRIVATE native review prose\n');
  put(root,reviewDir+'/manifest.json',{schema_version:'provider-attempt-manifest.v3',run_id:run,provider:'codex',provider_attempt_id:attempt,outcome:'success',classification:'success',native_output:{path:'native-output',size_bytes:native.size_bytes,sha256:native.sha256},execution_evidence:{...capture,complete:true}});
  if(!extraction) return {root};
  const dir='extraction/codex/'+norm;
  const evidence=put(root,dir+'/evidence/call-01/index.json',{version:'execution-evidence.v1',complete:true,chunks:[]});
  const ref={...evidence,path:'runs/'+run+'/'+evidence.path,complete:true};
  const rel=obj=>({...obj,path:obj.path.slice(dir.length+1)});
  const instruction=rel(put(root,dir+'/instruction','PRIVATE prompt'));
  const callLog=rel(put(root,dir+'/call-log',[{call_id:'call-01',operation:'extract',classification:'success',execution_evidence:ref}]));
  const output=rel(put(root,dir+'/extraction-output','{"PRIVATE":"comment"}'));
  const manifest={schema_version:'extraction-attempt-manifest.v1',run_id:run,provider:'codex',provider_attempt_id:attempt,normalization_attempt_id:norm,outcome:'success',classification:'success',started_at:'2026-09-22T12:00:00Z',completed_at:'2026-09-22T12:02:00Z',elapsed_ms:120000,instruction:{...instruction,version:'source-extraction.v5'},extraction_output:output,call_log:callLog,execution_evidence:ref};
  return {root,dir,manifest,write:()=>put(root,dir+'/manifest.json',manifest)};
}

test('successful native review requires its verified Normalize record',()=>{
  const {root,write,manifest}=extractionRun();
  write();
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  const normalize=report.attempts.find(a=>a.stage==='normalize');
  assert.equal(normalize.reviewer_id,'codex');
  assert.equal(normalize.attempt,attempt);
  assert.equal(normalize.normalization_attempt,norm);
  assert.ok(report.calls.some(c=>c.operation==='extract'));
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  // Corrupt retained output is never accepted as a verified extraction.
  writeFileSync(join(root,'extraction/codex/'+norm+'/extraction-output'),'{"tampered":true}');
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
  // A record at another reviewer's prefix is not this branch's extraction.
  const {root:moved}=extractionRun({extraction:false});
  put(moved,'extraction/claude/'+norm+'/manifest.json',manifest);
  report=inspectRun(moved);
  assert.ok(report.gaps.some(g=>g.reason==='normalize attempt identity invalid'));
  assert.ok(report.gaps.some(g=>g.reason==='normalize record missing for successful native review'));
});

test('every successful native review requires a Normalize record',()=>{
  const {root}=extractionRun({extraction:false});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='normalize record missing for successful native review' && g.path==='providers/codex/review/'+attempt+'/manifest.json'));

});

test('orchestration-recorded Normalize failure retains task identity without its cause',()=>{
  const {root,dir}=extractionRun();
  const evidence=put(root,dir+'/launch-evidence',{schema_version:'extraction-launch-evidence.v1',recorded_at:'2026-09-22T12:03:00Z',run_id:run,provider:'codex',provider_attempt_id:attempt,normalization_attempt_id:norm,execution_arn:'arn:aws:states:us-east-1:123456789012:execution:review:x',task_arn:'arn:aws:ecs:us-east-1:123456789012:task/review/abc',error:'States.TaskFailed',cause:'PRIVATE cause'});
  const manifest={schema_version:'extraction-attempt-manifest.v1',run_id:run,provider:'codex',provider_attempt_id:attempt,normalization_attempt_id:norm,outcome:'failed',classification:'launch_failed',started_at:'2026-09-22T12:03:00Z',completed_at:'2026-09-22T12:03:00Z',elapsed_ms:0,recorded_by:'orchestration',launch_evidence:evidence};
  put(root,dir+'/manifest.json',manifest);
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.attempts.find(a=>a.stage==='normalize').classification,'launch_failed');
  assert.deepEqual([report.launches[0].stage,report.launches[0].task,report.launches[0].attempt,report.launches[0].normalization_attempt],['normalize','arn:aws:ecs:us-east-1:123456789012:task/review/abc',attempt,norm]);
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  put(root,dir+'/manifest.json',{...manifest,launch_evidence:{...evidence,sha256:'0'.repeat(64)}});
  report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
});

test('fidelity warnings are listed by identity with evidence, never as gaps or reason text',()=>{
  const {root,write}=extractionRun();
  const extraction=write();
  const dir='normalization/'+norm;
  const warning={finding_id:'codex-entry-1',provider:'codex',provider_attempt_id:attempt,extraction,group_representative:'codex-entry-1',selected:true,reason:'PRIVATE model judgment'};
  const rel=obj=>({...obj,path:obj.path.slice(dir.length+1)});
  const writeGrouping=warnings=>{
    const warningsRef=rel(put(root,dir+'/warnings',{schema_version:'fidelity-warnings.v1',run_id:run,normalization_attempt_id:norm,warnings}));
    // Zero findings make no grouping call: an empty call log is valid in v7.
    put(root,dir+'/manifest.json',{schema_version:'normalization-attempt-manifest.v7',run_id:run,normalization_attempt_id:norm,outcome:'success',classification:'success',call_log:rel(put(root,dir+'/call-log','[]\n')),warnings:warningsRef});
  };
  writeGrouping([warning,{...warning,finding_id:'codex-entry-2',selected:false}]);
  let report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.warnings.map(w=>[w.finding_id,w.reviewer_id,w.selected,w.group_representative,w.extraction_evidence,w.reason_available]),[['codex-entry-1','codex',true,'codex-entry-1','verified',true],['codex-entry-2','codex',false,'codex-entry-1','verified',true]]);
  assert.equal(report.warnings[0].path,dir+'/warnings');
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
  writeGrouping([{...warning,extraction:{...extraction,sha256:'0'.repeat(64)}}]);
  report=inspectRun(root);
  assert.ok(report.gaps.some(g=>g.reason==='fidelity warning Normalize evidence missing'));
  writeGrouping([]);
  writeFileSync(join(root,dir+'/warnings'),'{"tampered":true}');
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='Evidence size/hash mismatch'));
});

test('workflow history attributes launch and run timing to each branch stage',()=>{
  const {root,write}=extractionRun();
  write();
  const events=[
    {id:1,previous:0,type:'MapIterationStarted',time:'2026-09-22T12:00:00Z',reviewer:'codex'},
    {id:2,previous:1,type:'TaskStateEntered',state:'ReviewMachineExtract',time:'2026-09-22T12:00:01Z',reviewer:'codex'},
    {id:3,previous:2,type:'TaskScheduled',time:'2026-09-22T12:00:02Z',reviewer:'codex'},
    {id:4,previous:3,type:'TaskStarted',time:'2026-09-22T12:00:05Z',reviewer:'codex'},
    {id:5,previous:4,type:'TaskFailed',time:'2026-09-22T12:01:05Z',reviewer:'codex'},
    {id:6,previous:5,type:'TaskStateEntered',state:'ReviewMachineNormalize',time:'2026-09-22T12:02:00Z'},
  ];
  put(root,'status/history/aaaaaaaaaaaaaaaa.json',{version:'workflow-timing.v2',events:events.slice(0,3)});
  put(root,'status/history/bbbbbbbbbbbbbbbb.json',{version:'workflow-timing.v2',events});
  put(root,'status/join/cccccccccccccccc.json',{version:'review-join.v2',decision:'passed',expected_count:1,received_count:1,instances:[{reviewer_id:'codex',provider:'codex',attempt_id:attempt,reconciliation:'recorded',extraction:'failed',extraction_report_error:'Lambda.ServiceException',manifest:'x',extraction_manifest:'y'}]});
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.equal(report.workflow.path,'status/history/bbbbbbbbbbbbbbbb.json');
  assert.deepEqual(report.workflow.tasks[0],{state:'ReviewMachineExtract',reviewer_id:'codex',entered:'2026-09-22T12:00:01Z',scheduled:'2026-09-22T12:00:02Z',started:'2026-09-22T12:00:05Z',completed:'2026-09-22T12:01:05Z',outcome:'failed',scheduled_to_started_ms:3000,started_to_completed_ms:60000});
  assert.equal(report.workflow.tasks[1].reviewer_id,undefined);
  assert.deepEqual(report.joins[0].instances[0],{reviewer_id:'codex',provider:'codex',attempt,reconciliation:'recorded',extraction:'failed',extraction_report_error:'Lambda.ServiceException',unreconciled_error:undefined,invalid_reason:undefined});
  put(root,'status/history/dddddddddddddddd.json',{version:'workflow-timing.v1',events});
  assert.ok(inspectRun(root).gaps.some(g=>g.reason==='workflow timing evidence invalid'));
});

test('join instances surface the unreconciled workflow error and invalid-branch reason',()=>{
  const {root,write}=extractionRun();
  write();
  put(root,'status/join/cccccccccccccccc.json',{version:'review-join.v2',decision:'blocked',expected_count:2,received_count:2,instances:[
    {reviewer_id:'codex',provider:'codex',attempt_id:attempt,reconciliation:'unreconciled',extraction:'skipped_native_failure',unreconciled_error:'States.Timeout'},
    {reviewer_id:'grok',provider:'grok',attempt_id:attempt,reconciliation:'invalid',extraction:'invalid',invalid_reason:'identity_mismatch'},
    {reviewer_id:'claude',provider:'claude',attempt_id:attempt,reconciliation:'unreconciled',extraction:'skipped_native_failure',unreconciled_error:'raw\ncause text',invalid_reason:'x'.repeat(251)},
  ]});
  const [codex,grok,unsafe]=inspectRun(root).joins[0].instances;
  assert.equal(codex.unreconciled_error,'States.Timeout');
  assert.equal(codex.invalid_reason,undefined);
  assert.equal(grok.invalid_reason,'identity_mismatch');
  assert.equal(grok.unreconciled_error,undefined);
  assert.equal(unsafe.unreconciled_error,undefined);
  assert.equal(unsafe.invalid_reason,undefined);
});

test('inspection failures are told apart without their error text',()=>{
  const {root}=fixture();
  const attempt=join(root,'providers/grok/review/abcdefghijklmnop');
  mkdirSync(attempt,{recursive:true});
  const manifest={schema_version:'provider-attempt-manifest.v3',run_id:'abcdefghijklmnop',provider:'grok',provider_attempt_id:'abcdefghijklmnop',outcome:'success',native_output:{path:'native-output',size_bytes:1,sha256:'0'.repeat(64)}};
  writeFileSync(join(attempt,'manifest.json'),JSON.stringify(manifest));
  const bug=join(root,'providers/codex/review/abcdefghijklmnop');
  mkdirSync(bug,{recursive:true});
  writeFileSync(join(bug,'manifest.json'),JSON.stringify({...manifest,provider:'codex',native_output:{path:7,size_bytes:1,sha256:'0'.repeat(64)}}));
  const bad=join(root,'providers/claude/review/abcdefghijklmnop');
  mkdirSync(bad,{recursive:true});
  writeFileSync(join(bad,'manifest.json'),'{"schema_version":');
  const gaps=inspectRun(root).gaps;
  const reason=provider=>gaps.filter(g=>g.path===join('providers',provider,'review/abcdefghijklmnop/manifest.json')).map(g=>g.reason);
  assert.ok(reason('grok').includes('evidence missing'),reason('grok').join());
  assert.ok(reason('codex').includes('evidence inspection failed: TypeError'),reason('codex').join());
  assert.ok(reason('claude').includes('evidence JSON invalid'),reason('claude').join());
});

test('the CLI names the failure code when a run directory cannot be inspected',()=>{
  const script=join(import.meta.dirname,'review-diagnostics.mjs');
  const result=spawnSync(process.execPath,[script,join(import.meta.dirname,'..','.agent-layer/tmp/diagnostics-test-missing-run')],{encoding:'utf8'});
  assert.equal(result.status,2);
  const record=JSON.parse(result.stderr.trim());
  assert.equal(record.msg,'review_diagnostics_failed');
  assert.equal(record.reason,'inspection_failed');
  assert.equal(record.error_code,'ENOENT');
});

test('Codex review accounting distinguishes retained known zero from unavailable legacy zero and partial usage',()=>{
  const {root,dir}=fixture();
  const native=Buffer.from('{"type":"turn.completed","usage":{"input_tokens":0,"output_tokens":0}}\n');
  const name='000001-stdout';writeFileSync(join(dir,name),native);
  const index={version:'execution-evidence.v1',provider:'codex',operation:'review',complete:true,chunks:[{stream:'stdout',key:'native/'+name,bytes:native.length,sha256:createHash('sha256').update(native).digest('hex')}]};
  const save=()=>writeFileSync(join(dir,'index.json'),JSON.stringify(index));
  save();assert.equal(inspectRun(root).captures[0].codex_review_usage.status,'unavailable');
  const zero={input_tokens:0,cached_input_tokens:0,cache_write_input_tokens:0,output_tokens:0,reasoning_output_tokens:0,total_tokens:0};
  index.codex_review_usage={status:'complete',request_count:1,observed:zero,total:zero};
  save();let report=inspectRun(root);
  assert.deepEqual(report.captures[0].codex_review_usage.total,zero);
  assert.equal(report.captures[0].codex_review_usage.status,'complete');
  // Existing captures with the earlier request array remain inspectable.
  index.codex_review_usage={status:'complete',requests:[{response_id:'private-response-detail'}],observed:zero,total:zero};
  save();report=inspectRun(root);
  assert.equal(report.captures[0].codex_review_usage.requests,1);
  assert.ok(!JSON.stringify(report).includes('private-response-detail'));
  index.codex_review_usage={status:'partial',reasons:['session_incomplete'],request_count:1,observed:{...zero,input_tokens:10,total_tokens:10}};
  save();report=inspectRun(root);
  assert.equal(report.captures[0].codex_review_usage.status,'partial');
  assert.equal(report.captures[0].codex_review_usage.observed.input_tokens,10);
  assert.equal(report.captures[0].codex_review_usage.total,undefined);
  for(const [usage,reason] of [
    [{status:'unrecognized'},'Invalid Codex usage status'],
    [{status:'partial',observed:{...zero,cache_write_input_tokens:-1}},'Invalid Codex usage counters'],
    [{status:'partial',observed:{...zero,input_tokens:0.5}},'Invalid Codex usage counters'],
    [{status:'complete',request_count:0,observed:zero,total:zero},'Incomplete Codex usage marked complete'],
    [{status:'partial',observed:zero,total:zero},'Unknown Codex usage has a complete total'],
  ]) {
    index.codex_review_usage=usage;save();report=inspectRun(root);
    assert.equal(report.captures[0].integrity,'verified');
    assert.equal(report.captures[0].codex_review_usage,undefined);
    assert.ok(report.gaps.some(g=>g.reason===reason),reason);
  }
  // Corrupt source evidence never exposes a verified complete usage summary.
  index.codex_review_usage={status:'complete',request_count:1,observed:zero,total:zero};save();
  writeFileSync(join(dir,name),'corrupt');report=inspectRun(root);
  assert.equal(report.captures[0].integrity,'not_verified');
  assert.equal(report.captures[0].codex_review_usage,undefined);
});


test('complete Codex usage in an incomplete capture is reported as partial without a total',()=>{
  const {root}=fixture();
  const dir=join(root,'providers/codex/review/abcdefghijklmnop/evidence/native');
  mkdirSync(dir,{recursive:true});
  const body=Buffer.from('{"type":"turn.completed"}\n');
  const key='000001-stdout';writeFileSync(join(dir,key),body);
  const counters={input_tokens:10,cached_input_tokens:4,cache_write_input_tokens:1,output_tokens:2,reasoning_output_tokens:1,total_tokens:12};
  writeFileSync(join(dir,'index.json'),JSON.stringify({
    version:'execution-evidence.v1',provider:'codex',operation:'review',complete:false,
    gap:'native diagnostic cumulative byte limit exceeded',
    chunks:[{key,stream:'stdout',bytes:body.length,sha256:createHash('sha256').update(body).digest('hex')}],
    codex_review_usage:{status:'complete',request_count:1,observed:counters,total:counters},
  }));
  const report=inspectRun(root);
  assert.equal(report.captures[0].integrity,'verified');
  assert.equal(report.captures[0].codex_review_usage.status,'partial');
  assert.equal(report.captures[0].codex_review_usage.total,undefined);
  assert.deepEqual(report.captures[0].codex_review_usage.observed,counters);
  assert.ok(report.gaps.some(g=>g.reason==='native diagnostic cumulative byte limit exceeded'));
});

test('invalid Codex summary preserves independent capture gap and details',()=>{
 const {root,dir}=fixture();
 const chunk=Buffer.from('{"type":"thread.started"}\n');
 const key='000001-stdout';writeFileSync(join(dir,key),chunk);
 writeFileSync(join(dir,'index.json'),JSON.stringify({version:'execution-evidence.v1',provider:'codex',operation:'review',complete:false,gap:'native diagnostic cumulative byte limit exceeded',gaps:[{reason:'native diagnostic cumulative byte limit exceeded',stream:'diagnostic-2',offset_bytes:123,invocation:0}],chunks:[{key,stream:'stdout',bytes:chunk.length,sha256:createHash('sha256').update(chunk).digest('hex')}],codex_review_usage:{status:'partial',observed:{input_tokens:1.5}}}));
 const report=inspectRun(root);
 assert.equal(report.captures[0].integrity,'verified');
 assert.ok(report.gaps.some(g=>g.reason==='Invalid Codex usage counters'));
 assert.deepEqual(report.gaps.find(g=>g.reason==='native diagnostic cumulative byte limit exceeded')?.details,[{reason:'native diagnostic cumulative byte limit exceeded',stream:'diagnostic-2',offset:123,invocation:0}]);
});

const outputTask='arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef';
function outputFixture(root, step, schema='agent-output.v1', taskARN=outputTask) {
  const task = Buffer.from(taskARN).toString('base64url');
  const folder = step+'/evidence/agent-output/1/'+task+'/';
  const raw = Buffer.from('{"stream":"stdout","data":"UFJJVkFURQo=","call":1,"invocation":1}\n');
  const first = gzipSync(raw);
  const finalLine = JSON.stringify({
    schema_version:schema,
    parts:[
      { number:1, sha256:sha(first), size_bytes:first.length },
      { number:2, sha256:sha(Buffer.alloc(0)), size_bytes:0 },
    ],
    kept_bytes:8, dropped_bytes:0,
  })+'\n';
  const final = gzipSync(finalLine);
  return {
    folder,
    first:()=>put(root,folder+'000001-'+sha(first)+'.gz',first),
    final:()=>put(root,folder+'000002-'+sha(final)+'.gz',final),
  };
}

test('diagnostics verifies a pre-Resume index and new extraction and grouping parts in the same run', () => {
  const {root,dir,manifest,write} = extractionRun();
  const capture = outputFixture(root,dir);
  capture.first();
  manifest.execution_evidence = {...capture.final(),complete:true};
  const calls = [{call_id:'call-01',operation:'extract',classification:'success',
    execution_evidence:{...manifest.execution_evidence,path:'runs/'+run+'/'+manifest.execution_evidence.path}}];
  const log = put(root,dir+'/call-log',calls);
  manifest.call_log = {...log,path:'call-log'};
  write();
  const combining = 'normalization/'+norm;
  const grouped = outputFixture(root,combining);
  grouped.first();
  const groupingRef = {...grouped.final(),complete:true};
  const groupingLog = put(root,combining+'/call-log',[{call_id:'group-01',operation:'group',execution_evidence:groupingRef}]);
  put(root,combining+'/manifest.json',{schema_version:'normalization-attempt-manifest.v7',call_log:{...groupingLog,path:'call-log'}});

  const report = inspectRun(root);
  assert.deepEqual(report.gaps, []);
  assert.ok(report.captures.some(c=>c.path==='providers/codex/review/'+attempt+'/evidence/native/index.json' && c.integrity==='verified'));
  const parts = report.captures.filter(c=>c.schema==='agent-output.v1');
  assert.equal(parts.length, 2);
  for (const capture of parts) {
    assert.equal(capture.complete, true);
    assert.equal(capture.verified_kept_bytes, 8);
    assert.equal(capture.dropped_bytes, 0);
  }
  assert.ok(!JSON.stringify(report).includes('PRIVATE'));
});

test('diagnostics discovers killed, missing, tampered and unsupported parts without a manifest', () => {
  for (const kind of ['killed','hole','digest mismatch','unknown version']) {
    const {root} = fixture();
    const step = 'normalization/'+norm;
    const capture = outputFixture(root,step,kind==='unknown version'?'agent-output.v2':undefined);
    if (kind!=='hole') {
      const first = capture.first();
      if (kind==='digest mismatch') writeFileSync(join(root,first.path),'wrong object body');
    }
    if (kind!=='killed') capture.final();
    const report = inspectRun(root);
    const [result] = report.captures;
    assert.equal(result.complete, false, kind);
    assert.equal(result.integrity, 'not_verified', kind);
    const details = report.gaps.map(({reason,first_part,last_part})=>[reason,first_part,last_part]);
    switch (kind) {
      case 'killed': assert.deepEqual(details,[['missing_terminal',undefined,undefined]]); break;
      case 'hole': assert.deepEqual(details,[['missing_part',1,1]]); break;
      case 'digest mismatch': assert.deepEqual(details,[['digest_mismatch',1,1]]); break;
      case 'unknown version': assert.deepEqual(details,[['missing_terminal',undefined,undefined],['unsupported_terminal_schema',2,2]]); break;
    }
  }
});

test('diagnostics reports a stray output key for its own sequence and still verifies the others', () => {
  const {root} = fixture();
  const step = 'normalization/'+norm;
  const otherTask = outputTask.replace('task/review/0','task/review/4');
  const verified = outputFixture(root,step);
  verified.first();
  verified.final();
  const stray = outputFixture(root,step,undefined,otherTask);
  put(root,stray.folder+'tmp.json','{}');
  put(root,stray.folder+'x\u0001','{}');
  put(root,step+'/evidence/agent-output/notes.txt','stray');
  const report = inspectRun(root);
  // Sequences follow launch ordinal and task ARN, not the encoded folder name.
  assert.deepEqual(report.captures.map(c=>[c.task,c.complete,c.integrity]),[[outputTask,true,'verified'],[otherTask,false,'not_verified']]);
  assert.deepEqual(report.gaps.map(({path,reason})=>[path,reason]),[
    [step+'/evidence/agent-output/','invalid_part_key'],
    [stray.folder,'invalid_part_key'],
    [stray.folder,'invalid_part_key'],
    [stray.folder,'missing_terminal'],
  ]);
});

test('diagnostics refuses a symlinked output part', () => {
  const {root} = fixture();
  const step = 'normalization/'+norm;
  const capture = outputFixture(root,step);
  const first = capture.first();
  const outside = mkdtempSync('.agent-layer/tmp/diagnostics-outside-');
  writeFileSync(join(outside,'part.gz'),readFileSync(join(root,first.path)));
  rmSync(join(root,first.path));
  symlinkSync(join(process.cwd(),outside,'part.gz'),join(root,first.path));
  capture.final();
  const report = inspectRun(root);
  assert.ok(report.gaps.some(g=>g.path===first.path && g.reason==='symlink refused'));
  assert.equal(report.captures[0].complete,false);
});

test('diagnostics keeps the gap text of an incomplete output reference', () => {
  const {root,manifest,write} = extractionRun();
  const capture = outputFixture(root,'extraction/codex/'+norm);
  capture.first();
  manifest.execution_evidence = {path:capture.folder,complete:false,gap:'writer drained before seal'};
  write();
  const report = inspectRun(root);
  assert.ok(report.gaps.some(g=>g.path==='extraction/codex/'+norm+'/manifest.json' && g.reason==='writer drained before seal'));
});

test('diagnostics bounds the declared kept bytes when a listed part is missing', () => {
  const maxPlainBytes = 4*1024*1024;
  for (const [kept,mismatch] of [[8+50,false],[8+maxPlainBytes,false],[7,true],[8+maxPlainBytes+1,true]]) {
    const {root} = fixture();
    const step = 'normalization/'+norm;
    const capture = outputFixture(root,step);
    const first = capture.first();
    const line = JSON.stringify({schema_version:'agent-output.v1',parts:[
      {number:1,sha256:first.sha256,size_bytes:first.size_bytes},
      {number:2,sha256:sha('missing part'),size_bytes:100},
      {number:3,sha256:sha(Buffer.alloc(0)),size_bytes:0},
    ],kept_bytes:kept,dropped_bytes:0})+'\n';
    const final = gzipSync(line);
    put(root,capture.folder+'000003-'+sha(final)+'.gz',final);
    const details = inspectRun(root).gaps.map(({reason,first_part,last_part})=>[reason,first_part,last_part]);
    const expected = [['missing_part',2,2]];
    if (mismatch) expected.push(['kept_size_mismatch',3,3]);
    assert.deepEqual(details,expected,String(kept));
  }
});

test('diagnostics reports every gap of a sequence with very many damaged parts', () => {
  const task = Buffer.from(outputTask).toString('base64url');
  const folder = 'normalization/'+norm+'/evidence/agent-output/0/'+task+'/';
  const paths = [];
  for (let n = 2; n <= 300000; n += 2) paths.push(folder+String(n).padStart(6,'0')+'-'+'0'.repeat(64)+'.gz');
  const report = {captures:[],gaps:[]};
  inspectOutput(paths,()=>Buffer.from('wrong'),report);
  assert.equal(report.captures.length,1);
  assert.equal(report.gaps.length,2*paths.length+1);
  assert.deepEqual(report.gaps.at(-1),{path:folder,reason:'digest_mismatch',first_part:300000,last_part:300000});
});

test('diagnostics lists the dropped-bytes gap after the gaps of its sequence', () => {
  const {root} = fixture();
  const capture = outputFixture(root,'normalization/'+norm);
  const first = gzipSync('{"stream":"stdout","data":"UFJJVkFURQo="}\n');
  const line = JSON.stringify({schema_version:'agent-output.v1',parts:[
    {number:1,sha256:sha(first),size_bytes:first.length},
    {number:2,sha256:sha(Buffer.alloc(0)),size_bytes:0},
  ],kept_bytes:8,dropped_bytes:5})+'\n';
  const final = gzipSync(line);
  put(root,capture.folder+'000002-'+sha(final)+'.gz',final);
  const report = inspectRun(root);
  assert.deepEqual(report.gaps.map(({path,reason,first_part})=>[path,reason,first_part]),[
    [capture.folder,'missing_part',1],
    [capture.folder,'capture dropped bytes',undefined],
  ]);
  assert.deepEqual([report.captures[0].complete,report.captures[0].dropped_bytes],[false,5]);
});

test('offline diagnostics shows each execution ending and joins ECS stop facts by ARN',()=>{
  const {root,download}=fixture(true);
  put(root,'run-manifest.json',{schema_version:'run-manifest.v2',run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)});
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
  put(root,'execution-end/0-0.json',{...original,generation:0,status:'FAILED',error:'ReleaseInterrupted',cause:'PRIVATE_TOKEN'});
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

  // The v1 receipt beside the report is still read; neither schema is read at
  // the other's key.
  const receipt={version:'ecs-stopped.v1',cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:task,group:execution,
    task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',stopped_at:'2026-11-20T11:02:01Z',stop_code:'EssentialContainerExited'};
  put(download,'ecs-stopped/'+taskDigest+'.json',receipt);
  const both=inspectRun(root);
  const v1=both.stop_reports.find(stop=>stop.path==='ecs-stopped/'+taskDigest+'.json');
  assert.deepEqual(v1,{path:'ecs-stopped/'+taskDigest+'.json',task_arn:task,cluster_arn:receipt.cluster_arn,group:execution,
    task_definition_arn:receipt.task_definition_arn,stop_code:'EssentialContainerExited',stopped_at:'2026-11-20T11:02:01Z',version:'ecs-stopped.v1'});
  assert.equal(both.stop_reports.find(stop=>stop.path===stopPath).schema_version,'ecs-stop-report.v1');
  assert.deepEqual(both.gaps,[]);
  const swapped=fixture().root;
  put(swapped,'ecs-stop-reports/'+taskDigest+'.json',receipt);
  put(swapped,'ecs-stopped/'+taskDigest+'.json',{...receipt,version:undefined,schema_version:'ecs-stop-report.v1'});
  const misplaced=inspectRun(swapped);
  assert.deepEqual(misplaced.stop_reports,[]);
  assert.deepEqual(misplaced.gaps.map(gap=>gap.reason),['ECS stop report identity or schema invalid','ECS stop report identity or schema invalid']);
});

test('offline diagnostics lists a stop report with a gap when the run identity is unknown',()=>{
  const task='arn:aws:ecs:us-east-1:123456789012:task/review/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';
  const path='ecs-stop-reports/'+createHash('sha256').update(task).digest('hex')+'.json';
  const {root}=fixture();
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

test('offline diagnostics refuses an ECS stop report or receipt without a valid stop time',()=>{
  const task='arn:aws:ecs:us-east-1:123456789012:task/review/cccccccccccccccccccccccccccccccc';
  const taskDigest=createHash('sha256').update(task).digest('hex');
  const identityFields={cluster_arn:'arn:aws:ecs:us-east-1:123456789012:cluster/review',task_arn:task,
    group:'arn:aws:states:us-east-1:123456789012:execution:review:abcdefghijklmnop',task_definition_arn:'arn:aws:ecs:us-east-1:123456789012:task-definition/host:1',
    stop_code:'EssentialContainerExited'};
  const kinds={'ecs-stop-reports':{schema_version:'ecs-stop-report.v1',...identityFields},'ecs-stopped':{version:'ecs-stopped.v1',...identityFields}};
  for(const [prefix,body] of Object.entries(kinds)) {
    const path=prefix+'/'+taskDigest+'.json';
    const {root:valid}=fixture();
    put(valid,'run-manifest.json',{schema_version:'run-manifest.v2',run_id:'abcdefghijklmnop',head_commit:'a'.repeat(40)});
    put(valid,path,{...body,stopped_at:'2026-11-20T11:02:01Z'});
    assert.deepEqual(inspectRun(valid).stop_reports.map(stop=>stop.stopped_at),['2026-11-20T11:02:01Z'],prefix+' control');
    for(const [name,stoppedAt] of [['absent',undefined],['empty',''],['not a time','yesterday'],['impossible date','2026-13-45T99:99:99Z'],['not a string',1763636521]]) {
      const {root}=fixture();
      put(root,path,{...body,stopped_at:stoppedAt});
      const report=inspectRun(root);
      assert.deepEqual(report.stop_reports,[],prefix+' '+name);
      assert.deepEqual(report.gaps,[{path,reason:'ECS stop report identity or schema invalid'}],prefix+' '+name);
    }
  }
});

test('execution ends require a manifest or a matching downloaded run path',()=>{
  const version='execution-end.v1', run='abcdefghijklmnop', foreign='ponmlkjihgfedcba';
  const {root}=fixture(), downloaded=join(root,'runs',run), arbitrary=join(root,'arbitrary');
  function body(run_id) {
    return {schema_version:version,run_id,generation:0,status:'SUCCEEDED',history:[],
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
  const legacy=join(root,'run-manifest.json'), resultPath='prepare/result.json.gz';
  const result=join(root,resultPath), observed='2026-11-22T12:00:00Z';
  const task='arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef';
  const body={schema_version:'prepare-result.v1',run_manifest:manifest.toString('base64'),
    measurements:{events:[{version:'stage-timing.v1',run_id:run,stage:'prepare',name:'upload_checkout',
      phase:'completed',time:observed,duration_ms:17,outcome:'success'}],
    task:{version:'task-timing.v1',TaskARN:task,PullStartedAt:observed,Containers:[{StartedAt:observed}]}},
    diff:diff.toString('base64')};
  rmSync(legacy);
  mkdirSync(join(root,'prepare'));
  writeFileSync(result,gzipSync(JSON.stringify(body)));
  return {root, legacy, result, resultPath, observed, task, manifest, checksum, head, body};
}

test('offline diagnostics verifies the embedded run manifest, diff and Prepare timings',()=>{
  const {root, legacy, result, resultPath, observed, task, manifest, checksum, head, body}=prepareEvidenceFixture();
  const description={schema_version:'review-description.v1',source:'github_preparation',observed_at:observed,
    run_manifest:{path:'run-manifest.json',size_bytes:manifest.length,sha256:checksum(manifest)},
    title:'Synthetic title',unavailable:{author_id:'not_reported',author_login:'not_reported',
      head_ref:'not_reported',base_ref:'not_reported',head_repository:'not_reported',base_repository:'not_reported'}};
  writeFileSync(join(root,'review-description.json'),JSON.stringify(description));
  writeFileSync(legacy,manifest);
  assert.ok(inspectRun(root).gaps.some(g=>g.path===resultPath && g.reason.includes('both')));
  rmSync(legacy);

  const valid=inspectRun(root);
  assert.deepEqual(valid.gaps,[]);
  assert.equal(valid.head,head);
  assert.equal(valid.review_description.title,description.title);
  assert.equal(valid.stages[0].duration_ms,17);
  assert.equal(valid.tasks[0].task,task);
  assert.equal(valid.tasks[0].pull_started,observed);

  rmSync(join(root,'review-description.json'));
  const endPath='execution-end/0-0.json', run='abcdefghijklmnop';
  put(root,endPath,{schema_version:'execution-end.v1',run_id:run,generation:0,status:'SUCCEEDED',
    execution_arn:'arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:'+run,
    history:[],review_description:description});
  const recorded=inspectRun(root);
  assert.deepEqual(recorded.gaps,[]);
  assert.deepEqual(recorded.review_description,{path:endPath,...description});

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
  rmSync(join(root,'run-manifest.json'));
  const head='a'.repeat(40), base='b'.repeat(40);
  const checkpoint={ordinal:2,head:'c'.repeat(40),base};
  put(root,'admission.json',{schema_version:'admission.v2',input_sha256:'d'.repeat(64),repository_id:1,
    admission:{run_id:'abcdefghijklmnop',head,base,rejection:'review_limit_reached',
      checkpoint:{...checkpoint,native_output:'private native transcript',metadata:{token:'private token'}}}});
  const report=inspectRun(root);
  assert.deepEqual(report.gaps,[]);
  assert.deepEqual(report.admission,{head,outcome:'review_limit_reached',checkpoint});
});

test('Review result projects historical facts and discovers an orphaned full part',()=>{
  const run='abcdefghijklmnop', reviewer='codex';
  const oldDir='providers/codex/review/'+attempt, nextDir='review/codex/codex/'+attempt;
  const old=fixture().root, next=fixture().root;
  const hash=body=>createHash('sha256').update(body).digest('hex');
  const time='2026-11-24T10:00:00Z';
  const body=Buffer.from('Exact UTF-8 native text café.\n');
  const chunk=Buffer.from('safe captured stdout\n');
  const capt={version:'execution-evidence.v1',provider:reviewer,operation:'review',complete:true,
    requested_model:'test-model',requested_reasoning:'high',native_version:'codex-test',
    started:time,finished:time,native_outcome:'success',exit_code:0};
  const m={schema_version:'provider-attempt-manifest.v3',run_id:run,provider:reviewer,
    provider_attempt_id:attempt,model:'test-model',reasoning:'high',started_at:time,
    completed_at:time,elapsed_ms:0,outcome:'success',classification:'success',
    native_output:{path:'native-output',size_bytes:body.length,sha256:hash(body)}};
  const legacyIndex=Buffer.from(JSON.stringify({...capt,chunks:[{key:'000001-stdout',stream:'stdout',
    invocation:1,bytes:chunk.length,sha256:hash(chunk)}]}));
  put(old,oldDir+'/native-output',body);
  put(old,oldDir+'/evidence/native/000001-stdout',chunk);
  put(old,oldDir+'/evidence/native/index.json',legacyIndex);
  put(old,oldDir+'/manifest.json',{...m,execution_evidence:{path:oldDir+'/evidence/native/index.json',
    complete:true,size_bytes:legacyIndex.length,sha256:hash(legacyIndex)}});
  const identity={local_invocation_id:'localinvocation1'};
  const part=(sequence,data)=>gzipSync(JSON.stringify({schema_version:'agent-output-part.v2',
    identity,sequence,records:[{sequence:1,stream:'stdout',invocation:1,data:data.toString('base64')}]}));
  const resultPath=nextDir+'/result.json.gz';
  put(next,resultPath,gzipSync(JSON.stringify({schema_version:'review-result.v1',
    manifest:{...m,native_output:{size_bytes:body.length,sha256:hash(body)},
      execution_evidence:{path:resultPath,complete:true}},
    measurements:{events:[],task_unavailable:'metadata_endpoint_unavailable'},
    native_output:body.toString('base64'),
    capture:{metadata:capt,identity,parts:[],final_part:part(1,chunk).toString('base64'),
      retained_bytes:chunk.length,ceiling_discarded_bytes:0}})));
  const facts=report=>({
    attempts:report.attempts.map(({path,...facts})=>facts),
    captures:report.captures.map(({path,ceiling_discarded_bytes,...facts})=>facts),
  });
  assert.deepEqual(facts(inspectRun(next)),facts(inspectRun(old)));
  const prepare=prepareEvidenceFixture();
  rmSync(join(next,'run-manifest.json'));
  put(next,prepare.resultPath,readFileSync(prepare.result));
  const combined=inspectRun(next);
  assert.deepEqual(facts(combined),facts(inspectRun(old)));
  assert.equal(combined.head,prepare.head);
  assert.ok(combined.stages.some(event=>event.path===prepare.resultPath));
  put(next,oldDir+'/manifest.json',m);
  const conflicted=inspectRun(next);
  assert.equal(conflicted.attempts.length,0);
  assert.ok(conflicted.gaps.some(g=>g.reason==='Both review result layouts exist'));
  rmSync(join(next,oldDir,'manifest.json'));
  rmSync(join(next,resultPath));
  put(next,nextDir+'/output/000001.gz',part(1,Buffer.alloc(4*1024*1024,0x41)));
  const killed=inspectRun(next);
  assert.deepEqual(killed.attempts,[]);
  assert.equal(killed.captures[0].screened_bytes,4*1024*1024);
  assert.equal(killed.captures[0].local_invocation,'localinvocation1');
  assert.ok(killed.gaps.some(g=>g.reason==='sealed capture part has no committed result inventory'));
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

test('findings results expose calls and measurements and reject ambiguous commits',()=>{
  const run='abcdefghijklmnop', model='fixture-model';
  const {root}=fixture();
  put(root,'run-manifest.json',{schema_version:'run-manifest.v2',run_id:run,head_commit:'a'.repeat(40)});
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
  put(root,'normalization/'+attempt+'/manifest.json',doc.manifest);
  report=inspectRun(root);
  assert.ok(!report.attempts.some(a=>a.stage==='consolidate'));
  assert.ok(report.gaps.some(g=>g.reason==='Both findings result layouts exist'));
});
