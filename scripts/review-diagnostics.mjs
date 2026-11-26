// Read-only, offline operator report from a downloaded runs/<run-id> S3 tree.
// Never prints native text, prompts or invocation arguments. It prints the
// pull request title, author, branch and repository names from the review
// description, which the recorder credential-screens before
// writing; this script applies no credential screen to any record.
import { readFileSync, opendirSync, lstatSync, realpathSync } from 'node:fs';
import { resolve, relative, dirname, basename, join, sep } from 'node:path';
import { createHash } from 'node:crypto';
import { gunzipSync, inflateRawSync } from 'node:zlib';
import { pathToFileURL } from 'node:url';
import { outputStep, inspectOutput, checkOutputReference } from './review-agent-output.mjs';

const MiB = 1024 * 1024;
const reviewerIdentity = '([a-z][a-z0-9_-]{0,63})/([a-z0-9]{16})';
const reviewIdentity = '(codex|claude|antigravity|grok|muse)/'+reviewerIdentity;
const resultKey = new RegExp('^review/' + reviewIdentity + '/result\\.json\\.gz$');
const normalizeKey = new RegExp('^normalize/' + reviewerIdentity + '/result\\.json\\.gz$');
const consolidateKey = /^consolidate\/([a-z0-9]{16})\/result\.json\.gz$/;
const sealedKey = new RegExp('^(?:review/' + reviewIdentity + '|normalize/' + reviewerIdentity + '|consolidate/[a-z0-9]{16})/output/(\\d{6})\\.gz$');
const legacyReviewKey = /^providers\/(codex|claude|antigravity|grok|muse)\/review\/([a-z0-9]{16})\/manifest\.json$/;
const reconciliationKey = new RegExp('^(?:providers/(codex|claude|antigravity|grok|muse)/review/([a-z0-9]{16})|review/' + reviewIdentity + ')/evidence/reconciliation-failures/([0-2])-([a-zA-Z0-9-]{1,128})\\.json$');
function gzipJSON(body, limit) {
  return JSON.parse(new TextDecoder('utf-8', {fatal:true}).decode(gunzipSync(body, {maxOutputLength:limit})));
}
function base64(value) {
  if(typeof value!=='string') throw Error('Invalid sealed capture encoding');
  const body=Buffer.from(value,'base64');
  if(body.toString('base64')!==value) throw Error('Invalid sealed capture encoding');
  return body;
}
function sealedPart(body, sequence, bytes, owner) {
  const part=gzipJSON(body,16*MiB);
  const id=part.identity ?? {};
  if(part.schema_version!=='agent-output-part.v2' || (sequence!==undefined && part.sequence!==sequence) ||
    !(ecsTaskARN(id.ecs_task_arn) && id.local_invocation_id===undefined ||
      id.ecs_task_arn===undefined && /^[a-z0-9]{16}$/.test(id.local_invocation_id ?? '')) ||
    owner && (id.ecs_task_arn!==owner.ecs_task_arn || id.local_invocation_id!==owner.local_invocation_id) ||
    !Array.isArray(part.records) && part.records!==null) throw Error('Invalid sealed capture identity');
  let total=0, prior=0;
  const records=(part.records ?? []).map(r=>{
    const data=base64(r.data);
    if(!Number.isSafeInteger(r.sequence) || r.sequence<1 || prior && r.sequence!==prior+1 ||
      !/^[a-z][a-z0-9.-]{0,63}$/.test(r.stream ?? '') || data.length===0) throw Error('Invalid sealed capture record');
    prior=r.sequence;
    total+=data.length;
    return {...r,data};
  });
  if(total>4*MiB || bytes!==undefined && total!==bytes) throw Error('Invalid sealed capture size');
  return {identity:id,sequence:part.sequence,records,total};
}
const digest = body => createHash('sha256').update(body).digest('hex');
const identity = value => typeof value === 'string' && /^[a-zA-Z0-9_./:+@ -]{1,250}$/.test(value) ? value : undefined;
const timestamp = value => typeof value === 'string' && /^\d{4}-\d\d-\d\dT[\d:.+-]+Z?$/.test(value) ? value : undefined;
const number = value => Number.isFinite(value) && value >= 0 ? value : undefined;
const safeErrorCode = error => { const value=error?.code ?? error?.name; return typeof value==='string' && /^[A-Za-z][A-Za-z0-9_]{0,63}$/.test(value) ? value : 'unknown'; };
// MAR-authored prose (for example a retained failure detail): a bounded string
// without control characters, otherwise withheld.
const authoredText = value => typeof value === 'string' && value.length >= 1 && value.length <= 2048 && !/[\u0000-\u001f\u007f]/.test(value) ? value : undefined;
const unavailableReasons = new Set(['not_reported','not_applicable','withheld','invalid','execution_data_truncated','not_categorised']);
function unavailable(value, fields) {
  if (!value || typeof value !== 'object') return undefined;
  return Object.fromEntries(fields.filter(key=>unavailableReasons.has(value[key])).map(key=>[key,value[key]]));
}

const ecsTaskARN = value => typeof value === 'string' && /^arn:aws[a-z-]*:ecs:[a-z0-9-]+:[0-9]{12}:task\/[A-Za-z0-9_-]+\/[A-Za-z0-9]+$/.test(value);
const stopCodes = new Set(['TaskFailedToStart','EssentialContainerExited','UserInitiated','ServiceSchedulerInitiated','SpotInterruption','TerminationNotice','InfrastructureHealth']);
const fixedCategories = new Set(['essential_container_exited','out_of_memory','sign_in_ended','task_state_aborted','workflow_ended']);
const reasonCategory = value => typeof value==='string' && (fixedCategories.has(value) || /^[A-Za-z0-9 ]{1,64}$/.test(value) && /[A-Za-z0-9]/.test(value)) ? value : undefined;
// A failure event's error name and a callback's result digest as the
// recorder stores them.
const executionError = value => typeof value === 'string' && /^[A-Za-z][A-Za-z0-9_.]{0,95}$/.test(value) ? value : undefined;
const sha256Digest = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value) ? value : undefined;
// Step Functions state names as the recorder stores them.
const stateName = value => typeof value === 'string' && /^[A-Za-z0-9_ .#()-]{1,80}$/.test(value) ? value : undefined;
// The run's executions, as the recorder admits them: the original (or legacy
// webhook) execution for generation 0 and resume-<run>-<generation> after it.
// An undefined generation admits any of them.
function runExecution(arn, run, generation) {
  const name = typeof arn === 'string' && run ? arn.slice(arn.lastIndexOf(':')+1) : '';
  const original = name === run || /^github-[a-f0-9]{64}$/.test(name) && name.startsWith('github-'+run);
  if (!name) return false;
  if (generation === undefined) return original || new RegExp(`^resume-${run}-[1-9]\\d*$`).test(name);
  return generation === 0 ? original : name === `resume-${run}-${generation}`;
}
const stopTimes = ['created_at','pull_started_at','pull_stopped_at','started_at','stopping_at','stopped_at'];
const stopFacts = ['stop_code','exit_code','stopped_reason','container_reason',...stopTimes];
const endFacts = ['execution_name','state_machine_arn','started_at','stopped_at','error','cause','redrive_count','admission_outcome','history','tasks','control_states'];
const descriptionPath = 'review-description.json';
const descriptionTextLimits = {title:1024,author_login:100,head_ref:1024,base_ref:1024,head_repository:250,base_repository:250};
const descriptionFields = [...Object.keys(descriptionTextLimits),'author_id'];
const descriptionReasons = new Set(['not_reported','invalid','withheld']);

function reviewDescription(path, obj) {
  const observed=timestamp(obj?.observed_at), ref=obj?.run_manifest, missing=obj?.unavailable;
  if(obj?.schema_version!=='review-description.v1' || obj.source!=='github_preparation' ||
    !observed?.endsWith('Z') || !Number.isFinite(Date.parse(observed)) || ref?.path!=='run-manifest.json' ||
    !Number.isSafeInteger(ref.size_bytes) || ref.size_bytes<=0 || !sha256Digest(ref.sha256) ||
    !missing || typeof missing!=='object' || Array.isArray(missing) ||
    Object.keys(missing).some(key=>!descriptionFields.includes(key))) return undefined;

  const result={path,schema_version:obj.schema_version,source:obj.source,observed_at:observed,
    run_manifest:{path:ref.path,size_bytes:ref.size_bytes,sha256:ref.sha256},unavailable:{}};
  for(const field of descriptionFields) {
    if(!Object.hasOwn(obj,field)) {
      if(!descriptionReasons.has(missing[field])) return undefined;
      result.unavailable[field]=missing[field];
      continue;
    }
    if(Object.hasOwn(missing,field)) return undefined;
    const value=obj[field];
    if(field==='author_id') {
      if(!Number.isInteger(value) || value<=0 || value>2**53) return undefined;
    } else if(typeof value!=='string' || Buffer.byteLength(value)>descriptionTextLimits[field] ||
      /\p{Cc}|\p{Cs}/u.test(value)) return undefined;
    result[field]=value;
  }
  return result;
}

function stopReport(path, obj) {
  const v1=obj?.version==='ecs-stopped.v1', full=obj?.schema_version==='ecs-stop-report.v1';
  if ((!v1 && !full) || !ecsTaskARN(obj.task_arn) || path !== `${v1 ? 'ecs-stopped' : 'ecs-stop-reports'}/${digest(obj.task_arn)}.json` ||
      !identity(obj.cluster_arn) || !identity(obj.group) || !identity(obj.task_definition_arn)) return undefined;
  // Both writers store a stop time; a record without a valid one is not a stop.
  const stoppedAt=timestamp(obj.stopped_at);
  if (!stoppedAt || Number.isNaN(Date.parse(stoppedAt))) return undefined;
  const common={path,task_arn:obj.task_arn,cluster_arn:obj.cluster_arn,group:obj.group,task_definition_arn:obj.task_definition_arn,
    stop_code:identity(obj.stop_code),stopped_at:stoppedAt};
  if (v1) return {...common,version:obj.version};
  const reasons=Object.fromEntries(['stopped_reason','container_reason'].map(key=>[key,reasonCategory(obj[key])]));
  if (Object.keys(reasons).some(key=>Object.hasOwn(obj,key) && reasons[key]===undefined) ||
      (Object.hasOwn(obj,'stop_code') && !stopCodes.has(obj.stop_code))) return undefined;
  const gaps=unavailable(obj.unavailable,stopFacts) ?? {};
  return {...common,schema_version:obj.schema_version,exit_code:Number.isInteger(obj.exit_code) ? obj.exit_code : undefined,
    ...reasons,...Object.fromEntries(stopTimes.map(key=>[key,timestamp(obj[key])])),
    unavailable:Object.keys(gaps).length ? gaps : undefined};
}

// A callback binding is whole, both fields valid or both named unavailable
// for the same reason, as the recorder's reader requires; anything else is a gap.
const partialBinding = e => (e?.task_arn!==undefined || e?.committed_result_sha256!==undefined ||
    e?.unavailable?.task_arn!==undefined || e?.unavailable?.committed_result_sha256!==undefined) &&
  !(ecsTaskARN(e.task_arn) && sha256Digest(e.committed_result_sha256) && e.unavailable?.task_arn===undefined && e.unavailable?.committed_result_sha256===undefined) &&
  !(e.task_arn===undefined && e.committed_result_sha256===undefined && unavailableReasons.has(e.unavailable?.task_arn) &&
    e.unavailable.task_arn===e.unavailable.committed_result_sha256);

function joinInstance(i) {
  return {reviewer_id:identity(i.reviewer_id),provider:identity(i.provider),attempt:identity(i.attempt_id),
    reconciliation:identity(i.reconciliation),extraction:identity(i.extraction),extraction_report_error:identity(i.extraction_report_error),
    unreconciled_error:identity(i.unreconciled_error),invalid_reason:identity(i.invalid_reason)};
}

function validLegacyJoin(obj) {
  return ['passed','blocked','invalid'].includes(obj.decision) &&
    obj.instances.length>0 && Number.isSafeInteger(obj.expected_count) && obj.expected_count===obj.instances.length &&
    Number.isSafeInteger(obj.received_count) && obj.received_count>=0 &&
    obj.instances.every((i,n)=>n<obj.received_count ? ['recorded','unreconciled','invalid'].includes(i?.outcome) : i?.outcome==='missing');
}

function joinResult(event) {
  const state=/^(?:Review|Fixture|ResumeCanary)MachineReport(Joined|Unreconciled)$/.exec(event.state ?? '');
  const join=event.join_results;
  if(join===undefined) return undefined;
  if(event.type!=='TaskStateEntered' || !state || !Number.isSafeInteger(join?.received_count) || join.received_count<0 ||
      !Array.isArray(join.instances) || join.instances.length<1 || join.instances.length>10 ||
      join.instances.some(i=>!identity(i?.reviewer_id) || !identity(i.provider) || !/^[a-z0-9]{16}$/.test(i.attempt_id ?? '') ||
        !['recorded','unreconciled','invalid','missing'].includes(i.reconciliation) ||
        !['recorded','failed','skipped_native_failure','invalid','missing'].includes(i.extraction))) throw Error('Invalid join results');
  return {decision:state[1]==='Joined' ? 'passed' : 'blocked',expected:join.instances.length,
    received:join.received_count,instances:join.instances.map(joinInstance)};
}

function executionEnd(path, generation, attempt, run, obj) {
  if (obj?.schema_version!=='execution-end.v1' || obj.generation!==generation || !Number.isSafeInteger(generation) ||
      !Number.isSafeInteger(attempt) || (obj.redrive_count!==undefined && obj.redrive_count!==attempt) ||
      !Array.isArray(obj.history) || obj.history.filter(e=>e?.type==='ExecutionRedriven').length!==attempt || obj.history.some(partialBinding) ||
      typeof obj.run_id!=='string' || !/^[a-z0-9]{16}$/.test(obj.run_id) || (!run || run!==obj.run_id) ||
      !/^arn:[a-z0-9-]+:states:[a-z0-9-]+:[0-9]{12}:execution:[A-Za-z0-9_-]{1,80}:[A-Za-z0-9_-]{1,80}$/.test(obj.execution_arn ?? '') || !['SUCCEEDED','FAILED','TIMED_OUT','ABORTED'].includes(obj.status)) return undefined;
  const cause=obj.error==='provider_reconciliation_failed' && obj.cause==='one or more provider outcomes could not be authoritatively reconciled' ? obj.cause : undefined;
  return {path,schema_version:obj.schema_version,run_id:obj.run_id,generation,attempt,execution_arn:obj.execution_arn,
    execution_name:identity(obj.execution_name),state_machine_arn:identity(obj.state_machine_arn),status:obj.status,
    started_at:timestamp(obj.started_at),stopped_at:timestamp(obj.stopped_at),error:identity(obj.error),cause,
    redrive_count:number(obj.redrive_count),admission_outcome:identity(obj.admission_outcome),
    history:Array.isArray(obj.history) ? obj.history.map(e=>({id:number(e.id),previous:number(e.previous),type:identity(e.type),
      time:timestamp(e.time),state:stateName(e.state),reviewer:identity(e.reviewer),error:executionError(e.error),
      task_arn:ecsTaskARN(e.task_arn) ? e.task_arn : undefined,committed_result_sha256:sha256Digest(e.committed_result_sha256),
      join_results:joinResult(e),
      unavailable:unavailable(e.unavailable,['time','state','reviewer','error','task_arn','committed_result_sha256','join_results'])})) : undefined,
    tasks:Array.isArray(obj.tasks) ? obj.tasks.map(e=>({submitted_event_id:number(e.submitted_event_id),
      task_arn:ecsTaskARN(e.task_arn) ? e.task_arn : undefined,state:stateName(e.state),launch_ordinal:number(e.launch_ordinal),
      unavailable:unavailable(e.unavailable,['task_arn','state','launch_ordinal'])})) : undefined,
    control_states:Array.isArray(obj.control_states) ? obj.control_states.map(e=>({state:stateName(e.state),
      entered_event_id:number(e.entered_event_id),entered_at:timestamp(e.entered_at),exited_at:timestamp(e.exited_at),
      unavailable:unavailable(e.unavailable,['entered_at','exited_at'])})) : undefined,
    unavailable:unavailable(obj.unavailable,endFacts)};
}

const publishPath = /^publish\/(0|[1-9]\d*)-(0|[1-9]\d*)\/result\.json$/;
const legacyPublishPath = /^(finalization\/timing\/[a-z0-9]{16})\//;
const publishState = /^(ReviewMachine|FixtureMachine|ResumeCanaryMachine)(Publish|Finalize)(Retry[23])?$/;

function stageTiming(path, obj) {
  let stage=identity(obj.stage);
  if(stage==='extract') stage='normalize';
  else if(stage==='normalize' && path.startsWith('normalization/')) stage='consolidate';
  else if(stage==='finalize') stage='publish';
  return {path,stage,reviewer_id:identity(obj.reviewer_id),attempt:identity(obj.attempt_id),
    name:identity(obj.name),phase:identity(obj.phase),time:timestamp(obj.time),elapsed_ms:number(obj.elapsed_ms),duration_ms:number(obj.duration_ms),outcome:identity(obj.outcome),
    operation:identity(obj.operation),resource:identity(obj.resource),request_id:identity(obj.request_id),http_status:number(obj.http_status),
    response_bytes:number(obj.response_bytes),response_sha256:sha256Digest(obj.response_sha256),error_code:identity(obj.error_code)};
}

function taskTiming(path, obj) {
  return {path,task:identity(obj.TaskARN),family:identity(obj.Family),revision:identity(obj.Revision),
    pull_started:timestamp(obj.PullStartedAt),pull_stopped:timestamp(obj.PullStoppedAt),
    containers:(obj.Containers ?? []).map(c=>({created:timestamp(c.CreatedAt),started:timestamp(c.StartedAt),finished:timestamp(c.FinishedAt),
      image:identity(c.Image),digest:identity(c.ImageID)}))};
}

function validFinalizedAt(value) {
  if (typeof value!=='string' || !/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?Z$/.test(value) || value.startsWith('0000-') ||
      /^0001-01-01T00:00:00(?:\.0{1,6})?Z$/.test(value)) return false;
  const time=Date.parse(value);
  return Number.isFinite(time) && new Date(time).toISOString().slice(0,19)===value.slice(0,19);
}

const publishResultKeys=new Set([
  'schema_version','run_id','generation','redrive_count','outcome','classification','failure_phase','fixture',
  'github_review_id','github_review_url','publisher_login','finalized_at','marker','source_findings',
  'inline_comments','fidelity_warnings','history_run_id','measurements','resources',
]);
const publishMeasurementKeys=new Set(['events','task']);
const publishEventKeys=new Set([
  'version','name','phase','time','elapsed_ms','duration_ms','outcome','run_id','stage','operation','resource',
  'request_id','http_status','response_sha256','response_bytes','lambda_request_id','provider','reviewer_id',
  'attempt_id','error_type','message','error_code','deadline_exceeded','cancelled',
]);
const publishTaskKeys=new Set(['version','TaskARN','Family','Revision','PullStartedAt','PullStoppedAt','Containers']);
const publishContainerKeys=new Set(['Image','ImageID','KnownStatus','ExitCode','CreatedAt','StartedAt','FinishedAt']);

function onlyKeys(value, keys) {
  return value!==null && typeof value==='object' && !Array.isArray(value) && Object.keys(value).every(key=>keys.has(key));
}

function publishResult(path, match, run, obj) {
  const generation=Number(match[1]), redrive=Number(match[2]), marker=`<!-- mar-review run="${run}" -->`;
  if (!onlyKeys(obj,publishResultKeys)) return undefined;
  const v2=obj.schema_version==='publish-result.v2';
  const historyRunID=obj.history_run_id==='' ? undefined : obj.history_run_id;
  if (!run || (!v2 && obj?.schema_version!=='publish-result.v1') || obj.run_id!==run || obj.generation!==generation ||
      obj.redrive_count!==redrive || !Number.isSafeInteger(generation) || redrive>0x7fffffff ||
      !identity(obj.classification) || (obj.fixture!==undefined && typeof obj.fixture!=='boolean') ||
      (obj.marker!==undefined && obj.marker!==marker) ||
      (historyRunID!==undefined && historyRunID!==run)) return undefined;
  const recorded=historyRunID===run, fixtureReview=v2 && obj.fixture && recorded;
  const id=!v2 && (obj.github_review_id===null || obj.github_review_id===0) ? undefined : obj.github_review_id;
  const hasReview=id!==undefined;
  if (hasReview) {
    if (!obj.marker || (obj.fixture && !fixtureReview)) return undefined;
    if (v2) {
      if (typeof id!=='string' || !/^[1-9]\d{0,18}$/.test(id) || BigInt(id)>9223372036854775807n) return undefined;
    } else if (!Number.isSafeInteger(id) || id<1) return undefined;
  }
  if (obj.outcome==='published' ? !hasReview || obj.fixture || !recorded || obj.failure_phase!==undefined :
      obj.outcome==='skipped' ? (hasReview && !fixtureReview) || !recorded || obj.failure_phase!==undefined :
      obj.outcome!=='failed' || !identity(obj.failure_phase) || recorded) return undefined;
  const {github_review_url, publisher_login, finalized_at}=obj;
  if (v2 && recorded) {
    if (!validFinalizedAt(finalized_at)) return undefined;
  } else if (finalized_at!==undefined) return undefined;
  if (v2 && recorded && hasReview) {
    if (typeof github_review_url!=='string' || !github_review_url.startsWith('https://') || /[ \t\r\n\0]/.test(github_review_url) ||
        typeof publisher_login!=='string' || !publisher_login || publisher_login.includes('\0')) return undefined;
  } else if (github_review_url!==undefined || publisher_login!==undefined) return undefined;
  const counts=['source_findings','inline_comments','fidelity_warnings'];
  if (counts.some(key=>obj[key]!==undefined && (!Number.isSafeInteger(obj[key]) || obj[key]<0))) return undefined;
  const {events,task}=obj.measurements ?? {};
  if (!onlyKeys(obj.measurements,publishMeasurementKeys) || !Array.isArray(events) || !events.length ||
      events.some((e,i)=>{
        if (!onlyKeys(e,publishEventKeys)) return true;
        const final=e?.name==='stage' && e.phase==='completed' && e.duration_ms===undefined;
        return e?.version!=='stage-timing.v1' || e.run_id!==run || e.stage!=='finalize' || !identity(e.name) ||
          !timestamp(e.time) || number(e.elapsed_ms)===undefined || final!==(i===events.length-1) ||
          (!final && !(e.phase==='started' && e.duration_ms===undefined || e.phase==='completed' && number(e.duration_ms)!==undefined));
      })) return undefined;
  if (task!==undefined) {
    if (!onlyKeys(task,publishTaskKeys) || task.version!=='task-timing.v1' || !ecsTaskARN(task.TaskARN)) return undefined;
    if (task.Containers!=null &&
        (!Array.isArray(task.Containers) || task.Containers.some(container=>!onlyKeys(container,publishContainerKeys)))) return undefined;
  }
  const resources=obj.resources && Object.fromEntries([
    'duration_seconds','sample_count','cpu_sample_count','sampled_seconds','sample_error_count','allocated_vcpu','allocated_memory_mib',
    'memory_peak_bytes','memory_peak_fraction','memory_working_set_peak_bytes','memory_working_set_peak_fraction',
    'memory_working_set_sample_count','cpu_average_fraction','cpu_p95_fraction','cpu_peak_fraction',
  ].filter(key=>number(obj.resources[key])!==undefined).map(key=>[key,obj.resources[key]]));
  const reviewID=hasReview ? String(id) : undefined;
  const publication=obj.fixture
    ? {fixture_review_id:reviewID,fixture_review_url:github_review_url,fixture_publisher_login:publisher_login}
    : {github_review_id:reviewID,github_review_url,publisher_login};
  return {path,generation,redrive_count:redrive,outcome:obj.outcome,classification:obj.classification,
    failure_phase:obj.failure_phase,fixture:obj.fixture===true,...publication,finalized_at,marker:obj.marker,
    history_run_id:historyRunID,...Object.fromEntries(counts.map(key=>[key,obj[key]])),
    resources,task:task ? taskTiming(path,task) : undefined,events:events.map(event=>stageTiming(path,event))};
}

function projectPublish(report, published, seen, rejectedLegacy) {
  const attempts=new Map(), launches=new Map();
  for (const end of report.execution_ends) {
    const submissions=new Map((end.tasks ?? []).map(task=>[task.submitted_event_id,task]));
    const ancestry=new Map();
    let redrive=0;
    for (const event of end.history) {
      if (event.type==='ExecutionRedriven') redrive++;
      const launch=event.type==='TaskStateEntered'
        ? (publishState.test(event.state ?? '') ? {generation:end.generation,redrive_count:redrive} : undefined)
        : ancestry.get(event.previous);
      if (!launch) continue;
      ancestry.set(event.id,launch);
      const path=`publish/${launch.generation}-${launch.redrive_count}/result.json`;
      if (event.type==='TaskScheduled') launch.scheduled=event.id;
      const task=submissions.get(event.id);
      if (task?.task_arn && publishState.test(task.state ?? '')) {
        attempts.set(task.task_arn,path);
      }
      if (event.type==='TaskSucceeded') launch.completed=true;
      if (launch.scheduled && launch.scheduled>=(launches.get(path)?.scheduled ?? 0)) launches.set(path,launch);
    }
  }
  const legacyTasks=new Map();
  for (const task of report.tasks) {
    if (legacyPublishPath.test(task.path)) legacyTasks.set(dirname(task.path),task);
  }
  const legacyARNs=new Set([...legacyTasks.values()].map(task=>task.task));
  const legacyGenerations=new Set();
  let unattributedLegacy=[...rejectedLegacy].some(invocation=>!attempts.has(legacyTasks.get(invocation)?.task));
  for (const timing of [...report.tasks,...report.stages]) {
    if (!legacyPublishPath.test(timing.path)) continue;
    const path=attempts.get(legacyTasks.get(dirname(timing.path))?.task);
    const launch=launches.get(path);
    if (launch) {
      legacyGenerations.add(launch.generation);
      timing.generation=launch.generation;
      timing.redrive_count=launch.redrive_count;
    } else {
      unattributedLegacy=true;
      timing.attribution='unattributed';
    }
  }

  const resultGenerations=new Set();
  for (const {events,task,...result} of published) {
    const recorded=attempts.get(task?.task);
    if (recorded && recorded!==result.path) {
      report.gaps.push({path:result.path,reason:'publish task identity does not match the execution attempt'});
      continue;
    }
    if (task && legacyARNs.has(task.task)) {
      report.gaps.push({path:result.path,reason:'publish result and legacy timing describe the same task'});
      continue;
    }
    resultGenerations.add(result.generation);
    report.publish_results.push(result);
    report.stages.push(...events);
    if (task) report.tasks.push(task);
  }
  // A valid result establishes the layout for its generation. A legacy trace
  // from that generation, or any unattributed legacy timing, leaves absence inconclusive.
  if (!unattributedLegacy) {
    for (const [path,launch] of launches) {
      if (launch.completed && resultGenerations.has(launch.generation) && !legacyGenerations.has(launch.generation) && !seen.has(path)) {
        report.gaps.push({path,reason:'publish result missing'});
      }
    }
  }
  report.publish_results.sort((a,b)=>a.generation-b.generation || a.redrive_count-b.redrive_count);
}
const reconciliationFailureSchemas = ['provider-reconciliation-failure.v2'];
const evidenceChunkName = /^\d{6}-(stdout|stderr|stdin|invocation|process|diagnostic-\d+|muse-(?:trace|session)-\d+|finding-artifact|group-artifact|dispatch-(prompt|prompt\.txt|provider\.(stdout|stderr|events)|result\.md|worker\.log|dispatch\.json))$/;

// Separates an absent file, unparseable JSON and an unexpected inspection
// fault (for example a script bug) without printing the error text.
function inspectionFailure(error) {
  if (error?.code === 'ENOENT') return 'evidence missing';
  if (error instanceof SyntaxError) return 'evidence JSON invalid';
  return 'evidence inspection failed: ' + safeErrorCode({name:error?.name});
}

const reviewDiagnosticErrors = new Set([
  'Review result capture identity invalid', 'Review result measurements invalid',
  'Invalid sealed capture inventory', 'Invalid sealed capture sequence', 'Invalid sealed capture size',
  'Invalid sealed capture identity', 'Invalid sealed capture record', 'Invalid sealed capture encoding',
  'Invalid final capture part', 'Final capture part missing',
  'Embedded call input or output identity is invalid',
]);

const codexUsageErrors = {
  invalidStatus: 'Invalid Codex usage status',
  invalidCounters: 'Invalid Codex usage counters',
  incompleteTotal: 'Incomplete Codex usage marked complete',
  unknownTotal: 'Unknown Codex usage has a complete total',
};

// Counter availability is separate from native outcome and capture integrity.
function nativeUsageSummary(index, provider, captureComplete) {
  const errors=provider==='codex' ? codexUsageErrors : Object.fromEntries(Object.entries(codexUsageErrors).map(([key,value])=>[key,value.replace('Codex','Muse')]));
  const usage=index[provider+'_review_usage'];
  if(!usage) return {status:'unavailable',reasons:['session_accounting_not_captured']};
  if(!['complete','partial','unavailable','invalid'].includes(usage.status)) throw Error(errors.invalidStatus);
  const counters=value=>{
    if(value==null) return undefined;
    const result={};
    for(const key of ['input_tokens','cached_input_tokens','cache_write_input_tokens','output_tokens','reasoning_output_tokens','total_tokens']) {
      if(!Number.isSafeInteger(value[key]) || value[key]<0) throw Error(errors.invalidCounters);
      result[key]=value[key];
    }
    return result;
  };
  const observed=counters(usage.observed), total=counters(usage.total);
  const requestCount=usage.request_count ?? usage.requests?.length ?? 0;
  if(usage.status==='complete' && (!total || !observed || !Number.isSafeInteger(requestCount) || requestCount<=0 || JSON.stringify(total)!==JSON.stringify(observed))) throw Error(errors.incompleteTotal);
  if(usage.status!=='complete' && total) throw Error(errors.unknownTotal);
  let models;
  if(provider==='muse') {
    models=[];
    const names=new Set(), sum=Object.fromEntries(Object.keys(observed ?? {}).map(key=>[key,0]));
    let requests=0;
    for(const model of usage.models ?? []) {
      const name=identity(model.model), value=counters(model.observed);
      if(!name || names.has(name) || !value || !Number.isSafeInteger(model.request_count) || model.request_count<=0) throw Error(errors.invalidCounters);
      names.add(name); requests+=model.request_count;
      for(const key of Object.keys(value)) { sum[key]=(sum[key] ?? 0)+value[key]; if(!Number.isSafeInteger(sum[key])) throw Error(errors.invalidCounters); }
      models.push({model:name,requests:model.request_count,observed:value});
    }
    if(!Number.isSafeInteger(requestCount) || requestCount<0 || requests!==requestCount || (observed && JSON.stringify(sum)!==JSON.stringify(observed))) throw Error(errors.invalidCounters);
  }
  const status=usage.status==='complete' && !captureComplete ? 'partial' : usage.status;
  return {status,reasons:(usage.reasons ?? []).map(identity).filter(Boolean),requests:requestCount,observed,total:status==='complete' ? total : undefined,...(models ? {models} : {})};
}

// gunzipSync validates the header and trailer but accepts concatenated
// members and zero padding. Locate the end of the first deflate stream
// before asking gunzipSync to verify and decode that one member.
function gunzipPrepareResult(body, maxOutputLength) {
  const trailer = body.length - 8;
  if (trailer <= 10 || body.readUInt16LE(0) !== 0x8b1f || body[2] !== 8) {
    throw Error('Invalid gzip header');
  }
  const flags = body[3];
  let offset = 10;
  if (flags & 0x04) {
    if (offset + 2 > trailer) throw Error('Invalid gzip extra data');
    offset += 2 + body.readUInt16LE(offset);
  }
  for (const field of [0x08, 0x10]) {
    if (flags & field) {
      const end = body.indexOf(0, offset);
      if (end < 0 || end >= trailer) throw Error('Invalid gzip header string');
      offset = end + 1;
    }
  }
  if (flags & 0x02) offset += 2;
  if (offset >= trailer) throw Error('Missing gzip payload');

  const deflate = body.subarray(offset, trailer);
  const { engine } = inflateRawSync(deflate, { info: true, maxOutputLength });
  if (engine.bytesWritten !== deflate.length) throw Error('Trailing gzip data');
  return gunzipSync(body, { maxOutputLength });
}

function validTaskContainers(task) {
  // A nil Go slice is serialized as null.
  const containers = task.Containers;
  return containers == null || Array.isArray(containers) &&
    containers.every(container => container !== null && typeof container === 'object' && !Array.isArray(container));
}

export function inspectRun(directory) {
  const root = resolve(directory);
  if (!lstatSync(root).isDirectory() || lstatSync(root).isSymbolicLink()) throw Error('Run root must be a real directory');
  const report = { version: 'review-diagnostics.v3', run: basename(root), attempts: [], calls: [], captures: [], review_measurements: [], publish_results: [], launches: [], reconciliations: [], stages: [], tasks: [], stop_reports: [], unrelated_stop_reports: 0, execution_ends: [], joins: [], warnings: [], gaps: [], limitations: ['Native text, prompts, launch causes and fidelity-warning reasons are not included; warning reasons stay in the referenced protected artifact.', 'Unknown durations are not zero; parallel intervals must not be added.', 'A process exit of zero is not proof of a valid or published review.', 'Workflow task timings come from Step Functions history; ECS provisioning and image pull fall inside started-to-completed and are detailed in Prepare, Review, or Publish results and historical task metadata.', 'A fidelity warning is an advisory model judgment; an empty warning list is not proof of fidelity.'] };
  const published=[], seenPublish=new Set();
  const rejectedLegacy=new Set();
  let legacyWorkflow;
  function read(file, limit, base = root) {
    const p = resolve(file), rel = relative(base, p);
    if (rel.startsWith('..'+sep) || rel === '..' || !rel) throw Error('Evidence path escapes run');
    const actual=relative(realpathSync(base),realpathSync(p));
    if(actual==='..' || actual.startsWith('..'+sep)) throw Error('Evidence path escapes run');
    const st = lstatSync(p);
    if (!st.isFile() || st.isSymbolicLink() || st.size > limit) throw Error('Evidence is not a bounded regular file');
    return readFileSync(p);
  }
  function checked(file, size, hash, limit=32*MiB) {
    const body=read(file,limit);
    if (body.length!==size || digest(body)!==hash) throw Error('Evidence size/hash mismatch');
    return body;
  }
  const pathRun=basename(dirname(root))==='runs' && /^[a-z0-9]{16}$/.test(basename(root)) ? basename(root) : undefined;
  const legacyPath='run-manifest.json', preparePath='prepare/result.json.gz';
  const exists = path => lstatSync(join(root,path),{throwIfNoEntry:false})!==undefined;
  const currentExists=exists(preparePath), legacyExists=exists(legacyPath);
  const commitPath=currentExists ? preparePath : legacyPath;
  let runDoc, manifestBytes, measurements;
  function decodeBytes(encoded, max) {
    if(typeof encoded!=='string' || encoded.length>4*Math.ceil(max/3)) throw Error('Encoded bytes invalid');
    const bytes=Buffer.from(encoded,'base64');
    if(bytes.length>max || bytes.toString('base64')!==encoded) throw Error('Encoded bytes invalid');
    return bytes;
  }
  if(currentExists && legacyExists) {
    report.gaps.push({path:preparePath,reason:'both Prepare result and legacy run manifest are committed'});
  } else if(currentExists) {
    try {
      const maxJSON=16*1024*1024;
      const result=JSON.parse(gunzipPrepareResult(read(join(root,preparePath),maxJSON+64*1024),maxJSON));
      if(result?.schema_version!=='prepare-result.v1' ||
        Object.keys(result).join(',')!=='schema_version,run_manifest,measurements,diff' ||
        !Array.isArray(result.measurements?.events)) throw Error('Prepare result schema invalid');
      const raw=decodeBytes(result.run_manifest,1024*1024), diff=decodeBytes(result.diff,8*1024*1024);
      const doc=JSON.parse(raw);
      const pin=doc?.artifacts?.find(a=>a.path==='diff.patch'), snapshot=doc?.artifacts?.find(a=>a.path==='checkout.tar.gz');
      if(doc?.schema_version!=='run-manifest.v2' || !/^[a-z0-9]{16}$/.test(doc.run_id) ||
        (pathRun && pathRun!==doc.run_id) || !/^[a-f0-9]{40}$/.test(doc.head_commit) ||
        doc.artifacts?.length!==2 || pin?.size_bytes!==diff.length || pin?.sha256!==digest(diff) ||
        !Number.isSafeInteger(snapshot?.size_bytes) || snapshot.size_bytes<0 || !sha256Digest(snapshot.sha256) ||
        result.measurements.events.some(e=>e?.version!=='stage-timing.v1' || e.run_id!==doc.run_id) ||
        (result.measurements.task!==undefined && (result.measurements.task?.version!=='task-timing.v1' ||
          !ecsTaskARN(result.measurements.task.TaskARN) || !validTaskContainers(result.measurements.task)))) throw Error('Prepare result identity invalid');
      runDoc=doc;
      manifestBytes=raw;
      measurements=result.measurements;
    } catch {
      report.gaps.push({path:preparePath,reason:'Prepare result invalid or exceeds size limit'});
    }
  } else if(legacyExists) {
    try {
      manifestBytes=read(join(root,legacyPath),1024*1024);
      runDoc=JSON.parse(manifestBytes);
    } catch {
      report.gaps.push({path:legacyPath,reason:'evidence JSON invalid'});
    }
  }
  const runIdentity=identity(runDoc?.run_id);
  const manifestRun=runDoc?.schema_version==='run-manifest.v2' && /^[a-z0-9]{16}$/.test(runDoc.run_id) &&
    /^[a-f0-9]{40}$/.test(runDoc.head_commit) ? runDoc.run_id : undefined;
  const endRun=manifestRun && pathRun && manifestRun!==pathRun ? undefined : manifestRun ?? pathRun;
  const admissionPath='admission.json';
  if(exists(admissionPath)) {
    try {
      const row=JSON.parse(read(join(root,admissionPath),1024*1024)), a=row?.admission;
      const match=pathRun ?? runIdentity;
      const checkpoint=a?.checkpoint;
      const commit=value=>typeof value==='string' && /^[a-f0-9]{40}$/.test(value);
      if(!['admission.v1','admission.v2'].includes(row?.schema_version) ||
        !sha256Digest(row.input_sha256) || !Number.isSafeInteger(row.repository_id) || row.repository_id<1 ||
        !/^[a-z0-9]{16}$/.test(a?.run_id ?? '') || (match && a.run_id!==match) ||
        !commit(a.head) || !commit(a.base) || a.head===a.base ||
        !['accepted','duplicate_head','review_limit_reached','no_changes'].includes(a.rejection ?? 'accepted') ||
        (checkpoint != null && (!Number.isSafeInteger(checkpoint.ordinal) || checkpoint.ordinal<1 ||
          !commit(checkpoint.head) || !commit(checkpoint.base))) ||
        (manifestRun && (a.rejection || a.head!==runDoc.head_commit || a.base!==runDoc.base_commit ||
          row.repository_id!==runDoc.repository?.id))) throw Error('Admission identity invalid');
      report.admission={head:a.head,outcome:a.rejection ?? 'accepted',checkpoint:checkpoint == null ? checkpoint :
        {ordinal:checkpoint.ordinal,head:checkpoint.head,base:checkpoint.base}};
      report.run=a.run_id;
    } catch {
      report.gaps.push({path:admissionPath,reason:'admission evidence invalid'});
    }
  }
  if(runDoc) {
    report.run=identity(runDoc.run_id);
    report.head=identity(runDoc.head_commit);
    report.prepared=timestamp(runDoc.prepared_at);
  }
  if(measurements) {
    for(const event of measurements.events) report.stages.push(stageTiming(preparePath,event));
    if(measurements.task) report.tasks.push(taskTiming(preparePath,measurements.task));
  }
  function reportCapture(path,obj,loadRecords,isVerified=()=>true) {
    const capture={path,complete:obj.complete===true,native_outcome:identity(obj.native_outcome),exit_code:Number.isInteger(obj.exit_code)?obj.exit_code:undefined,started:timestamp(obj.started),completed:timestamp(obj.finished),elapsed_ms:number(obj.elapsed_ms),native_started:timestamp(obj.native_started),native_finished:timestamp(obj.native_finished),native_elapsed_ms:number(obj.native_elapsed_ms),first_output:timestamp(obj.first_output_observed),last_output:timestamp(obj.last_output_observed),capture_finished:timestamp(obj.capture_finished),native_version:identity(obj.native_version),chunks:obj.chunks?.length ?? 0,uploads:[],integrity:'not_verified'};
    report.captures.push(capture);
    capture.requested_model=identity(obj.requested_model);
    capture.requested_reasoning=identity(obj.requested_reasoning);
    capture.requested_review_intensity=identity(obj.requested_review_intensity);
    capture.process_diagnostics = { available: false, samples: 0, unavailable: [] };
    if(Array.isArray(obj.invocations)) capture.invocations=obj.invocations.map(inv=>({number:number(inv.number),started:timestamp(inv.started),completed:timestamp(inv.finished),elapsed_ms:number(inv.elapsed_ms),exit_code:Number.isInteger(inv.exit_code)?inv.exit_code:undefined,signal:identity(inv.signal),outcome:identity(inv.outcome),native_status:identity(inv.native_status),conversation_id:identity(inv.conversation_id)}));
    capture.chunks=0;
    const process=new Map();
    for(const chunk of loadRecords()) {
      if(chunk===null) {
        process.clear();
        continue;
      }
      capture.chunks++;
      if(chunk.stream==='process') {
        capture.process_diagnostics.available=true;
        const inv=chunk.invocation ?? 0;
        const previous=process.get(inv);
        const orphaned=chunk.continued===true && previous?.continues!==true;
        const lines=((orphaned ? '' : previous?.line ?? '')+chunk.data.toString('utf8')).split('\n');
        if(orphaned) lines.shift();
        if(lines.length) {
          process.set(inv,{line:lines.pop(),continues:chunk.continues===true});
          for(const line of lines) addProcessSample(line);
        }
      }
      capture.uploads.push({stream:identity(chunk.stream),invocation:number(chunk.invocation),bytes:number(chunk.bytes ?? chunk.data.length),queued:timestamp(chunk.time),committed:timestamp(chunk.committed_at),upload_ms:number(chunk.upload_ms)});
    }
    const verified=isVerified();
    capture.complete=capture.complete && verified;
    for(const {line,continues} of process.values()) {
      if(!line.trim() || !capture.complete && continues) continue;
      try { addProcessSample(line); }
      catch(error) {
        if(capture.complete || !(error instanceof SyntaxError)) throw error;
      }
    }
    function addProcessSample(line) {
      const event=JSON.parse(line);
      if(event.event!=='sample') return;
      capture.process_diagnostics.samples++;
      for(const item of event.unavailable ?? []) {
        if(event.after_wait===true && ['native_process_group','native_process_stat'].includes(item)) continue;
        const safe=identity(item);
        if(safe && !capture.process_diagnostics.unavailable.includes(safe)) capture.process_diagnostics.unavailable.push(safe);
      }
    }
    if(verified) capture.integrity='verified';
    if(obj.complete!==true) report.gaps.push({path,reason:identity(obj.gap) ?? 'capture incomplete',details: (obj.gaps ?? []).map(g=>({reason:identity(g.reason),stream:identity(g.stream),offset:number(g.offset_bytes),invocation:number(g.invocation)}))});
    if(obj.provider==='codex' && obj.operation==='review') capture.codex_review_usage=nativeUsageSummary(obj,'codex',capture.complete);
    if(obj.provider==='muse' && obj.operation==='review') capture.muse_review_usage=nativeUsageSummary(obj,'muse',capture.complete);
    return capture;
  }
  function checkReviewResult(result,path,where) {
    const m=result?.manifest ?? {};
    if(result?.schema_version!=='review-result.v1' || m.schema_version!=='provider-attempt-manifest.v3' ||
      m.run_id!==runIdentity || m.provider!==where[1] ||
      (m.reviewer_id || m.provider)!==where[2] || m.provider_attempt_id!==where[3] ||
      !['success','failed'].includes(m.outcome) || (m.outcome==='success')!==(m.classification==='success') ||
      (m.outcome==='success')!==(m.native_output!=null)) throw Error('Review result identity or schema invalid');
    if(exists('providers/'+m.provider+'/review/'+m.provider_attempt_id+'/manifest.json')) throw Error('Both review result layouts exist');
    if(m.native_output) {
      const body=base64(result.native_output);
      if(m.native_output.path!==undefined || body.length<1 || body.length>MiB ||
        body.length!==m.native_output.size_bytes || digest(body)!==m.native_output.sha256) throw Error('Evidence size/hash mismatch');
    } else if(result.native_output!==null) throw Error('Review result contains unlinked native output');
    return m;
  }
  function checkSealedResult(result,path,agent,operation) {
    const m=result.manifest;
    if(Boolean(result.capture)!==Boolean(m.execution_evidence)) throw Error('Review result capture identity invalid');
    const measurements=result.measurements;
    if(!measurements || !Array.isArray(measurements.events) || measurements.events.length>2048) throw Error('Review result measurements invalid');
    if(result.capture) {
      const c=result.capture, ref=m.execution_evidence, metadata=c.metadata;
      if(!metadata || metadata.version!=='execution-evidence.v1' || metadata.provider!==agent || metadata.operation!==operation ||
        metadata.requested_model!==m.model || metadata.requested_reasoning!==m.reasoning || ref.path!==path ||
        ref.complete!==metadata.complete || ref.complete!==(ref.gap===undefined || ref.gap==='') ||
        ref.size_bytes!==undefined || ref.sha256!==undefined || (ref.gap ?? '')!==(metadata.gap ?? '') || !Array.isArray(c.parts) ||
        c.parts.length>32 || !Number.isSafeInteger(c.ceiling_discarded_bytes) || c.ceiling_discarded_bytes<0) throw Error('Review result capture identity invalid');
    }
    const task=measurements.task ? taskTiming(path,measurements.task) : undefined;
    const stages=measurements.events.map(event=>stageTiming(path,event));
    if(result.capture) {
      const c=result.capture, metadata=c.metadata;
      const partDir=dirname(path)+'/output/';
      let partMissingOrInvalid=false;
      const capture=reportCapture(path,metadata,function* () {
        let bytes=0, nextRecord=1;
        function verifySequence(p) {
          if((metadata.complete || p.sequence<=c.parts.length) && nextRecord!==undefined &&
            p.records.length && p.records[0].sequence!==nextRecord) throw Error('Invalid sealed capture sequence');
          if(p.records.length) nextRecord=p.records.at(-1).sequence+1;
        }
        for(const [i,part] of c.parts.entries()) {
          const n=i+1, key=partDir+String(n).padStart(6,'0')+'.gz';
          bytes+=4*MiB;
          inventoriedSealed.add(key);
          let decoded;
          try {
            if(part?.sequence!==n || part.screened_bytes!==4*MiB || !c.identity) throw Error('Invalid sealed capture inventory');
            const raw=checked(join(root,key),part.size_bytes,part.sha256);
            decoded=sealedPart(raw,n,4*MiB,c.identity);
            verifySequence(decoded);
          } catch(error) {
            const reason=error.code==='ENOENT'?'sealed capture part is missing':
              error.message==='Evidence size/hash mismatch'?error.message:'sealed capture part is invalid';
            report.gaps.push({path:key,reason});
            partMissingOrInvalid=true;
            nextRecord=undefined;
            yield null;
            continue;
          }
          yield* decoded.records;
        }
        let final, finalFollowsGap=false;
        try {
          if(c.final_part) {
            final=sealedPart(base64(c.final_part), undefined, undefined, c.identity);
            const firstFullPart=operation!=='review' && c.calls?.length>0 && c.parts.length===0 && final.sequence===1;
            if((final.total===4*MiB && !firstFullPart) || final.sequence<c.parts.length+1 || final.sequence>33 ||
              metadata.complete && final.sequence!==c.parts.length+1) throw Error('Invalid final capture part');
            finalFollowsGap=final.sequence!==c.parts.length+1 ||
              (nextRecord!==undefined && final.records.length>0 && final.records[0].sequence!==nextRecord);
            verifySequence(final);
            bytes+=final.total;
          } else if(metadata.complete) throw Error('Final capture part missing');
          if(bytes!==c.retained_bytes || bytes>128*MiB) throw Error('Invalid sealed capture size');
        } catch(error) {
          report.gaps.push({path,reason:reviewDiagnosticErrors.has(error.message)?error.message:'Invalid final capture part'});
          partMissingOrInvalid=true;
          yield null;
          return;
        }
        if(finalFollowsGap) yield null;
        if(final) yield* final.records;
      },()=>!partMissingOrInvalid);
      capture.ceiling_discarded_bytes=c.ceiling_discarded_bytes;
      if(c.storage_discarded_bytes!==undefined) capture.storage_discarded_bytes=number(c.storage_discarded_bytes);
    }
    const resources=measurements.resources ?? {}, processSummary=measurements.process ?? {};
    report.review_measurements.push({path,
      task_unavailable:identity(measurements.task_unavailable),
      omitted_events:number(measurements.omitted_events),
      resources:{samples:number(resources.samples),cpu_samples:number(resources.cpu_samples),sample_errors:number(resources.sample_errors),
        peak_memory_bytes:number(resources.peak_memory_bytes),aggregate_cpu_nanoseconds:number(resources.aggregate_cpu_nanoseconds),
        sampled_seconds:number(resources.sampled_seconds),unavailable:identity(resources.unavailable),cpu_unavailable:identity(resources.cpu_unavailable)},
      process:{scope:identity(processSummary.scope),samples:number(processSummary.samples),peak_memory_bytes:number(processSummary.peak_memory_bytes),
        cpu_microseconds:number(processSummary.cpu_microseconds),unavailable:identity(processSummary.unavailable)}});
    if(task) report.tasks.push(task);
    report.stages.push(...stages);
  }
  const sealedFiles=[], inventoriedSealed=new Set();
  const descriptions=[];
  function inspectDescription(path, obj, attempt) {
    const description=reviewDescription(path,obj);
    if(!description || !manifestRun || manifestRun!==endRun) throw Error('Invalid description identity');
    const ref=description.run_manifest;
    if(manifestBytes?.length!==ref.size_bytes || digest(manifestBytes)!==ref.sha256) throw Error('Invalid run manifest binding');
    descriptions.push({description,attempt});
  }
  function checkFindingsResult(result,path,normalization,where) {
    const m=result?.manifest ?? {}, key=m.reviewer_id ?? m.provider;
    const stage=normalization ? 'normalize' : 'consolidate';
    const oldPath=normalization ? 'extraction/'+where[1]+'/'+where[2]+'/manifest.json' : 'normalization/'+where[1]+'/manifest.json';
    if(exists(oldPath)) throw Error('Both findings result layouts exist');
    if(result?.schema_version!==stage+'-result.v1' ||
      m.schema_version!==(normalization ? 'extraction-attempt-manifest.v1' : 'normalization-attempt-manifest.v7') ||
      !runIdentity || m.run_id!==runIdentity || m.normalization_attempt_id!==(normalization ? where[2] : where[1]) ||
      normalization && (key!==where[1] || !/^(codex|claude|antigravity|grok|muse)$/.test(m.provider ?? '') ||
        !/^[a-z0-9]{16}$/.test(m.provider_attempt_id ?? '')) ||
      !['success','failed'].includes(m.outcome) || (m.outcome==='success')!==(m.classification==='success')) {
      throw Error('Findings result identity or schema invalid');
    }
    const members=normalization ?
      [['instruction','instruction',MiB],['findings','extraction_output',MiB],['call_log','call_log',32*MiB]] :
      [['instruction','instruction',MiB],['output_schema','output_schema',MiB],['output','normalized_output',MiB],['warnings','warnings',4*MiB],['call_log','call_log',32*MiB]];
    const embedded={};
    for(const [member,name,limit] of members) {
      const ref=m[name];
      if(ref) {
        const body=base64(result[member]);
        if(body.length<1 || body.length>limit || body.length!==ref.size_bytes || digest(body)!==ref.sha256) {
          throw Error('Evidence size/hash mismatch');
        }
        embedded[member]=body;
      } else if(result[member]!==null) throw Error('Findings result contains an unlinked member');
    }
    if(m.outcome==='success' && (!embedded.instruction || !embedded.call_log ||
      (normalization ? !embedded.findings || !result.capture : !embedded.warnings || !embedded.output_schema || !embedded.output))) {
      throw Error('Successful findings result is incomplete');
    }
    const calls=embedded.call_log ? JSON.parse(embedded.call_log) : [];
    if(!Array.isArray(calls)) throw Error('Findings result call log is invalid');
    for(const [i,c] of calls.entries()) {
      const input=c.input, output=c.output ?? '', discarded=c.discarded_sha256 ?? '', outputSHA=c.output_sha256 ?? '';
      // Archived input text may contain replacements from Go's JSON encoder.
      // With a replacement character, only the digest shape is verifiable.
      if(!sha256Digest(c.input_sha256) ||
        input!==undefined && (typeof input!=='string' || !input.includes('\uFFFD') && digest(input)!==c.input_sha256) ||
        typeof output!=='string' || output!=='' && digest(output)!==outputSHA ||
        discarded!=='' && (!sha256Digest(discarded) || output!=='' || discarded!==outputSHA) ||
        output==='' && discarded==='' && outputSHA!=='') {
        throw Error('Embedded call input or output identity is invalid');
      }
      if(c.sequence!==i+1 || c.agent!==m.agent || c.operation!==(normalization?'extract':'group') ||
        c.execution_evidence && (c.execution_evidence.path!==path || !(result.capture?.calls?.some(call=>call.call===c.sequence) || result.capture?.metadata?.gap==='findings capture could not be retained'))) {
        throw Error('Findings result call provenance is invalid');
      }
    }
    checkSealedResult(result,path,m.agent,normalization?'extract':'group');
    if(embedded.warnings) fidelityWarnings(null,m,path,embedded.warnings);
    if(calls.some(c=>!c.execution_evidence)) {
      report.gaps.push({path,reason:stage+' call evidence missing'});
    }
    for(const c of calls) recordCall(path,c);
    return m;
  }
  function recordCall(path,c) {
    report.calls.push({path,call:identity(c.call_id),operation:identity(c.operation),classification:identity(c.classification),started:timestamp(c.started),completed:timestamp(c.completed),elapsed_ms:number(c.elapsed_ms),validation_failure:typeof c.validation_failure==='string'});
  }
  function referencedIndex(ref, source) {
    if (!ref || typeof ref !== 'object') return;
    if (typeof ref.path !== 'string' || !ref.path) {
      report.gaps.push({path:source, reason:'referenced evidence index missing'});
      return;
    }
    if (outputStep(ref.path) !== undefined) {
      let path = ref.path;
      if (path.startsWith('runs/') && /^[a-z0-9]{16}$/.test(runDoc?.run_id ?? '') && path.startsWith('runs/'+runDoc.run_id+'/')) {
        path = path.slice(('runs/'+runDoc.run_id+'/').length);
      }
      const reason = checkOutputReference(ref, path, dirname(source).split(sep).join('/'), readOutputPart, identity(ref.gap) ?? 'capture incomplete');
      if (reason) report.gaps.push({path:source, reason});
      return;
    }
    if (ref.complete !== true) {
      report.gaps.push({path:source, reason:identity(ref.gap) ?? 'capture incomplete'});
      if (!(Number.isInteger(ref.size_bytes) && ref.size_bytes > 0 && typeof ref.sha256 === 'string' && /^[a-f0-9]{64}$/.test(ref.sha256))) {
        report.gaps.push({path:source, reason:'referenced evidence index missing'});
        return;
      }
    }
    try {
      // Hosted normalizer references retain the complete S3 key; provider
      // manifests use run-relative paths. Strip only the canonical run prefix.
      let path = ref.path;
      if(path.startsWith('runs/')) {
        if(typeof runDoc?.run_id!=='string' || !/^[a-z0-9]{16}$/.test(runDoc.run_id) || !path.startsWith('runs/'+runDoc.run_id+'/')) throw Error('Evidence path escapes run');
        path=path.slice(('runs/'+runDoc.run_id+'/').length);
      }
      const file = join(root, path);
      if (Number.isInteger(ref.size_bytes) && ref.size_bytes > 0 && typeof ref.sha256 === 'string' && /^[a-f0-9]{64}$/.test(ref.sha256)) {
        checked(file, ref.size_bytes, ref.sha256);
      } else {
        read(file, 32*1024*1024);
      }
    } catch (error) {
      report.gaps.push({path:source, reason: ['Evidence size/hash mismatch','Evidence path escapes run','Evidence is not a bounded regular file','Invalid evidence chunk identity'].includes(error.message) ? error.message : 'referenced evidence index missing'});
    }
  }
  function referencedObject(ref, source, owner) {
    if(!ref || typeof ref.path!=='string' || !Number.isInteger(ref.size_bytes) || ref.size_bytes<1 || typeof ref.sha256!=='string' || !/^[a-f0-9]{64}$/.test(ref.sha256)) {
      report.gaps.push({path:source,reason:'referenced launch evidence missing'});
      return;
    }
    const expected=(resultKey.test(source) ? 'review/'+owner?.provider+'/'+(owner?.reviewer_id ?? owner?.provider)+'/'+owner?.provider_attempt_id : 'providers/'+owner?.provider+'/review/'+owner?.provider_attempt_id)+'/evidence/launch/';
    if(!ref.path.startsWith(expected) || !/^[0-2]\.json$/.test(ref.path.slice(expected.length))) {
      report.gaps.push({path:source,reason:'referenced launch evidence identity invalid'});
      return;
    }
    try {
      const body=checked(join(root,ref.path),ref.size_bytes,ref.sha256);
      const evidence=JSON.parse(body);
      const launch=Number(ref.path.slice(expected.length,-5));
      if(evidence.schema_version!=='provider-launch-evidence.v1' || evidence.run_id!==owner.run_id || evidence.provider!==owner.provider || evidence.provider_attempt_id!==owner.provider_attempt_id || evidence.launch_attempt!==launch) throw Error('Launch evidence linkage mismatch');
    }
    catch(error) { report.gaps.push({path:source,reason:['Evidence size/hash mismatch','Evidence path escapes run','Evidence is not a bounded regular file'].includes(error.message)?error.message:'referenced launch evidence missing'}); }
  }
  function normalizationLaunch(ref, source, owner) {
    const expected=dirname(source)+'/launch-evidence';
    if(!ref || ref.path!==expected || !Number.isInteger(ref.size_bytes) || ref.size_bytes<1 || typeof ref.sha256!=='string' || !/^[a-f0-9]{64}$/.test(ref.sha256)) {
      report.gaps.push({path:source,reason:'referenced launch evidence identity invalid'});
      return;
    }
    try {
      const evidence=JSON.parse(checked(join(root,ref.path),ref.size_bytes,ref.sha256));
      if(evidence.schema_version!=='extraction-launch-evidence.v1' || evidence.run_id!==owner.run_id || evidence.provider!==owner.provider || (evidence.reviewer_id ?? evidence.provider)!==(owner.reviewer_id ?? owner.provider) || evidence.provider_attempt_id!==owner.provider_attempt_id || evidence.normalization_attempt_id!==owner.normalization_attempt_id) throw Error('Launch evidence linkage mismatch');
      report.launches.push({path:ref.path,stage:'normalize',provider:identity(evidence.provider),reviewer_id:identity(evidence.reviewer_id ?? evidence.provider),attempt:identity(evidence.provider_attempt_id),normalization_attempt:identity(evidence.normalization_attempt_id),recorded:timestamp(evidence.recorded_at),execution:identity(evidence.execution_arn),error:identity(evidence.error),task:identity(evidence.task_arn),cause_withheld:evidence.cause_withheld===true});
    }
    catch(error) { report.gaps.push({path:source,reason:['Evidence size/hash mismatch','Evidence path escapes run','Evidence is not a bounded regular file'].includes(error.message)?error.message:'referenced launch evidence missing'}); }
  }
  // Warnings are advisory and never gaps. Identities and evidence locations
  // are reported; the model-authored reason stays in the protected artifact.
  function fidelityWarnings(file, owner, source, embedded) {
    let doc;
    try { doc=JSON.parse(embedded ?? read(file,32*MiB)); } catch { report.gaps.push({path:source,reason:'fidelity warnings missing or invalid'}); return; }
    if(doc?.schema_version!=='fidelity-warnings.v1' || !runIdentity || doc.run_id!==runIdentity || doc.normalization_attempt_id!==owner.normalization_attempt_id || !Array.isArray(doc.warnings)) {
      report.gaps.push({path:source,reason:'fidelity warnings identity invalid'});
      return;
    }
    const path=file ? relative(root,file).split(sep).join('/') : source;
    for(const w of doc.warnings) {
      const key=w?.reviewer_id ?? w?.provider, stem=key+'/'+owner.normalization_attempt_id;
      const oldPath='extraction/'+stem+'/manifest.json', newPath='normalize/'+stem+'/result.json.gz';
      const expected=w?.extraction?.path===newPath ? newPath : oldPath;
      let extraction='verified';
      if(!/^[a-z][a-z0-9_-]{0,63}$/.test(key ?? '') || w?.extraction?.path!==expected || exists(oldPath) && exists(newPath)) { extraction='invalid'; report.gaps.push({path,reason:'fidelity warning Normalize identity invalid'}); }
      else try { checked(join(root,expected),w.extraction.size_bytes,w.extraction.sha256,expected===newPath ? 64*MiB : MiB); }
      catch { extraction='missing'; report.gaps.push({path,reason:'fidelity warning Normalize evidence missing'}); }
      report.warnings.push({path,finding_id:identity(w?.finding_id),reviewer_id:identity(key),provider:identity(w?.provider),attempt:identity(w?.provider_attempt_id),normalization_attempt:identity(owner.normalization_attempt_id),group_representative:identity(w?.group_representative),selected:w?.selected===true,extraction:expected,extraction_evidence:extraction,reason_available:typeof w?.reason==='string' && w.reason.trim()!==''});
    }
  }
  const maxTraversalDepth = 128, maxTraversalEntries = 100000;
  const outputPaths = [];
  const readOutputPart = (path, limit) => read(join(root, path), limit);
  let traversalEntries = 0, traversalStopped = false;
  function visit(dir, depth, stopPrefix = '') {
    if(traversalStopped) return;
    if(depth > maxTraversalDepth) {
      report.gaps.push({path:relative(root,dir),reason:'evidence traversal depth limit reached'});
      traversalStopped = true;
      return;
    }
    const entries=[];
    const handle=opendirSync(dir);
    try {
      for(;;) {
        const entry=handle.readSync();
        if(entry===null) break;
        if(traversalEntries>=maxTraversalEntries) {
          report.gaps.push({path:stopPrefix || relative(root,dir),reason:'evidence traversal entry limit reached'});
          traversalStopped=true;
          return;
        }
        traversalEntries++;
        entries.push(entry);
      }
    } finally { handle.closeSync(); }
    const hasChunks=entries.some(e=>evidenceChunkName.test(e.name));
    if(!stopPrefix && hasChunks && !entries.some(e=>e.name==='index.json')) report.gaps.push({path:relative(root,dir),reason:'terminal evidence index missing; retained chunks may be partial'});
    for (const entry of entries) {
      if(traversalStopped) return;
      const file=join(dir,entry.name), path=stopPrefix ? join(stopPrefix,entry.name) : relative(root,file);
      const canonicalPath=path.split(sep).join('/');
      const legacyTiming=!stopPrefix && canonicalPath.startsWith('finalization/timing/');
      if(entry.isSymbolicLink()) {
        if(legacyTiming || !stopPrefix && ['finalization','finalization/timing'].includes(canonicalPath)) {
          rejectedLegacy.add(legacyPublishPath.exec(canonicalPath)?.[1]);
        }
        report.gaps.push({path,reason:'symlink refused'});
        continue;
      }
      if(entry.isDirectory() && !(legacyTiming && entry.name.endsWith('.json'))) {
        if(!stopPrefix) visit(file, depth + 1);
        continue;
      }
      if(stopPrefix && !/^[a-f0-9]{64}\.json$/.test(entry.name)) continue;
      if (outputStep(canonicalPath) !== undefined) {
        outputPaths.push(canonicalPath);
        continue;
      }
      if (!stopPrefix && canonicalPath.startsWith('publish/')) {
        const match=publishPath.exec(canonicalPath);
        let result;
        if (match) {
          seenPublish.add(canonicalPath);
          try { result=publishResult(canonicalPath,match,endRun,JSON.parse(read(file,1024*1024))); }
          catch { /* Report malformed or unreadable results with the same gap. */ }
        }
        if (result) published.push(result);
        else report.gaps.push({path,reason:'publish result identity or schema invalid'});
        continue;
      }
      if (legacyTiming) {
        try {
          if (!/^finalization\/timing\/[a-z0-9]{16}\/(task\.json|0*[1-9]\d*\.json)$/.test(canonicalPath)) throw Error();
          const obj=JSON.parse(read(file,1024*1024));
          if (entry.name==='task.json') {
            if (obj?.version!=='task-timing.v1' || !ecsTaskARN(obj.TaskARN)) throw Error();
            report.tasks.push(taskTiming(path,obj));
          } else {
            const run=endRun ?? runIdentity;
            if (obj?.version!=='stage-timing.v1' || run && obj.run_id!==run || obj.stage!=='finalize' ||
                !timestamp(obj.time) || !['started','completed'].includes(obj.phase)) throw Error();
            report.stages.push(stageTiming(path,obj));
          }
        } catch {
          rejectedLegacy.add(legacyPublishPath.exec(canonicalPath)?.[1]);
          report.gaps.push({path,reason:'legacy publish timing invalid'});
        }
        continue;
      }
      const reviewResult=resultKey.exec(canonicalPath), normalizeResult=normalizeKey.exec(canonicalPath), consolidateResult=consolidateKey.exec(canonicalPath), sealed=sealedKey.exec(canonicalPath);
      const findingsResult=normalizeResult ?? consolidateResult;
      if(sealed) { sealedFiles.push({path:canonicalPath,n:Number(sealed.at(-1))}); continue; }
      const reconciliationFile=reconciliationKey.exec(canonicalPath);
      const statusFile=/^status\/(history|join)\/[a-z0-9]{16}\.json$/.exec(canonicalPath);
      const stopFile=/^ecs-stop(ped|-reports)\/[a-f0-9]{64}\.json$/.test(canonicalPath);
      const endFile=/^execution-end\/(0|[1-9]\d*)-(0|[1-9]\d*)\.json$/.exec(canonicalPath);
      if(!stopPrefix && canonicalPath===descriptionPath) {
        try {
          const body=read(file,32*1024);
          inspectDescription(canonicalPath,JSON.parse(new TextDecoder('utf-8',{fatal:true}).decode(body)));
        } catch {
          report.gaps.push({path,reason:'review description or its run manifest binding is invalid'});
        }
        continue;
      }
      if(!reviewResult && !findingsResult && !stopFile && !endFile && !reconciliationFile && !statusFile && !['manifest.json','index.json','call-log','task.json'].includes(entry.name) && !/^\d+\.json$/.test(entry.name)) continue;
      try {
        const result=reviewResult ? gzipJSON(read(file,24*MiB),32*MiB) : findingsResult ? gzipJSON(read(file,64*MiB),80*MiB) : undefined;
        const obj=reviewResult ? checkReviewResult(result,canonicalPath,reviewResult) :
          findingsResult ? checkFindingsResult(result,canonicalPath,Boolean(normalizeResult),findingsResult) :
          JSON.parse(read(file,stopFile ? 16*1024 : 32*MiB,stopPrefix ? dir : root));
        if(stopFile) {
          const stop=stopReport(canonicalPath,obj);
          if(stop && endRun && !runExecution(stop.group,endRun)) report.unrelated_stop_reports++;
          else if(stop) {
            report.stop_reports.push(stop);
            if(!endRun) report.gaps.push({path:canonicalPath,reason:'run identity unknown; ECS stop report not matched to the run'});
          } else report.gaps.push({path:canonicalPath,reason:'ECS stop report identity or schema invalid'});
        } else if(endFile) {
          const end=executionEnd(canonicalPath,Number(endFile[1]),Number(endFile[2]),endRun,obj);
          if(end && !runExecution(end.execution_arn,end.run_id,end.generation)) report.gaps.push({path:canonicalPath,reason:'execution end record names another execution than its run and generation'});
          else if(end) {
            report.execution_ends.push(end);
            if(Object.hasOwn(obj,'review_description')) {
              try {
                if(end.generation!==0) throw Error('Invalid description generation');
                inspectDescription(canonicalPath,obj.review_description,end.attempt);
              } catch {
                report.gaps.push({path,reason:'review description or its run manifest binding is invalid'});
              }
            }
          }
          else report.gaps.push({path:canonicalPath,reason:'execution end record identity or schema invalid'});
        } else if(statusFile?.[1]==='history') {
          if(obj.version!=='workflow-timing.v2' || !Array.isArray(obj.events)) { report.gaps.push({path,reason:'workflow timing evidence invalid'}); continue; }
          // Each report retains a full snapshot; the longest is the latest.
          if(!legacyWorkflow || obj.events.length>legacyWorkflow.events.length) legacyWorkflow={path,events:obj.events};
        } else if(statusFile?.[1]==='join') {
          if(!['review-join.v1','review-join.v2'].includes(obj.version) || !Array.isArray(obj.instances) ||
              obj.version==='review-join.v1' && !validLegacyJoin(obj)) { report.gaps.push({path,reason:'join evidence invalid'}); continue; }
          const instances=obj.instances.map(i=>obj.version==='review-join.v1' ? {
            reviewer_id:identity(i.reviewer_id),provider:identity(i.provider),attempt:identity(i.attempt_id),reconciliation:identity(i.outcome)
          } : joinInstance(i));
          report.joins.push({path,time:timestamp(obj.time),decision:identity(obj.decision),expected:number(obj.expected_count),received:number(obj.received_count),instances});
        } else if(reconciliationFile) {
          const [,provider,oldAttempt,newProvider,reviewer,newAttempt,launch,correlation]=reconciliationFile;
          if(!runIdentity || !reconciliationFailureSchemas.includes(obj.schema_version) || obj.run_id!==runIdentity ||
            (obj.provider!==(provider ?? newProvider) || newProvider && obj.reviewer_id!==reviewer) || obj.provider_attempt_id!==(oldAttempt ?? newAttempt) ||
            obj.launch_attempt!==Number(launch) || obj.correlation_id!==correlation || obj.path!==canonicalPath) {
            report.gaps.push({path,reason:'reconciliation failure evidence identity invalid'});
            continue;
          }
          const detail=authoredText(obj.detail);
          if(detail===undefined) report.gaps.push({path,reason:'reconciliation failure detail missing or invalid'});
          report.reconciliations.push({path,provider:obj.provider,reviewer_id:identity(obj.reviewer_id),detail,attempt:obj.provider_attempt_id,launch_attempt:obj.launch_attempt,recorded:timestamp(obj.recorded_at),execution:identity(obj.execution_arn),correlation:obj.correlation_id,workflow_error:identity(obj.workflow_error),phase:identity(obj.phase),code:identity(obj.code),service:identity(obj.service?.service),operation:identity(obj.service?.operation),service_code:identity(obj.service?.code),http_status:number(obj.service?.http_status),request:identity(obj.service?.request_id),transport:identity(obj.service?.transport)});
        } else if((entry.name==='manifest.json' || reviewResult || findingsResult) && obj.schema_version) {
          const schema=typeof obj.schema_version==='string' ? obj.schema_version : '';
          const providerAttempt=schema==='provider-attempt-manifest.v3';
          const normalizationAttempt=schema==='extraction-attempt-manifest.v1';
          const consolidationAttempt=schema==='normalization-attempt-manifest.v7';
          if(!providerAttempt && !normalizationAttempt && !consolidationAttempt) {
            report.gaps.push({path,reason:'attempt manifest schema unsupported'});
            continue;
          }
          const stage=providerAttempt?'review':normalizationAttempt?'normalize':consolidationAttempt?'consolidate':undefined;
          const runMatched=!(providerAttempt || normalizationAttempt) || Boolean(runIdentity) && obj.run_id===runIdentity;
          if(!runMatched) report.gaps.push({path,reason:stage+' attempt run identity invalid'});
          if(providerAttempt && !reviewResult && legacyReviewKey.test(canonicalPath) &&
            exists('review/'+obj.provider+'/'+(obj.reviewer_id || obj.provider)+'/'+obj.provider_attempt_id+'/result.json.gz')) {
            throw Error('Both review result layouts exist');
          }
          if(normalizationAttempt && !normalizeResult && exists('normalize/'+(obj.reviewer_id ?? obj.provider)+'/'+obj.normalization_attempt_id+'/result.json.gz') ||
            consolidationAttempt && !consolidateResult && exists('consolidate/'+obj.normalization_attempt_id+'/result.json.gz')) {
            report.gaps.push({path,reason:'Both findings result layouts exist'});
            continue;
          }
          if(normalizationAttempt) {
            const where=normalizeResult ?? /^extraction\/([^/]+)\/([a-z0-9]{16})\/manifest\.json$/.exec(canonicalPath);
            if(!where || where[1]!==(obj.reviewer_id ?? obj.provider) || where[2]!==obj.normalization_attempt_id) {
              report.gaps.push({path,reason:'normalize attempt identity invalid'});
              continue;
            }
          }
          report.attempts.push({path,stage,schema:identity(obj.schema_version),provider:identity(obj.provider),reviewer_id:identity(obj.reviewer_id ?? obj.provider),review_intensity:identity(obj.review_intensity),attempt:identity(obj.provider_attempt_id ?? obj.normalization_attempt_id),normalization_attempt:normalizationAttempt?identity(obj.normalization_attempt_id):undefined,outcome:identity(obj.outcome),classification:identity(obj.classification),recorded_by:identity(obj.recorded_by),model:identity(obj.model),reasoning:identity(obj.reasoning),started:timestamp(obj.started_at),completed:timestamp(obj.completed_at),elapsed_ms:number(obj.elapsed_ms),failure_detail_available:typeof obj.failure==='string',run:runMatched?identity(obj.run_id):undefined});
          if(reviewResult) checkSealedResult(result,canonicalPath,obj.provider,'review');
          if((consolidationAttempt || normalizationAttempt) && obj.call_log && obj.call_log.path!=='call-log') {
            report.gaps.push({path,reason:stage+' call-log reference invalid'});
            continue;
          }
          for(const key of ['native_output','normalized_output','call_log','instruction','output_schema','extraction_output','warnings']) {
            const ref=obj[key]; if(ref && !findingsResult && !(reviewResult && key==='native_output')) checked(join(dirname(file),ref.path),ref.size_bytes,ref.sha256);
          }
          if(schema==='provider-attempt-manifest.v3' && obj.recorded_by==='orchestration') referencedObject(obj.launch_evidence,path,obj);
          else if(normalizationAttempt && obj.recorded_by==='orchestration') normalizationLaunch(obj.launch_evidence,path,obj);
          else if(findingsResult) { /* Embedded records were verified together. */ }
          else if(consolidationAttempt) {
            // Consolidate retains per-call captures; zero findings make no call.
            // A failure before any model call has no capture to retain.
            if(obj.call_log) {
              const calls=JSON.parse(read(join(dirname(file),obj.call_log.path),32*1024*1024));
              if(!Array.isArray(calls) || calls.some(c=>!c?.execution_evidence)) report.gaps.push({path,reason:'consolidate call evidence missing'});
            }
            if(obj.warnings) fidelityWarnings(join(dirname(file),obj.warnings.path),obj,path);
          }
          else if(normalizationAttempt) {
            // Captures exist once a model call ran, which the call log records.
            if(obj.call_log && !obj.execution_evidence) report.gaps.push({path,reason:'referenced evidence index missing'});
            else if(obj.execution_evidence) referencedIndex(obj.execution_evidence,path);
          }
          else if(reviewResult) { /* Diagnostics were checked after recording the outcome. */ }
          else if(!obj.execution_evidence) report.gaps.push({path, reason:'referenced evidence index missing'});
          else referencedIndex(obj.execution_evidence, path);
        } else if(obj.schema_version==='provider-launch-evidence.v1') {
          report.launches.push({path,provider:identity(obj.provider),attempt:identity(obj.provider_attempt_id),launch_attempt:number(obj.launch_attempt),recorded:timestamp(obj.recorded_at),error:identity(obj.error),original_request:identity(obj.original_request_id),task:identity(obj.task?.task_arn),stop_code:identity(obj.task?.stop_code),stopped:timestamp(obj.task?.stopped_at),pull_started:timestamp(obj.task?.pull_started_at),pull_stopped:timestamp(obj.task?.pull_stopped_at),image:identity(obj.expected_image),probe_status:identity(obj.ecr_probe?.status),probe_request:identity(obj.ecr_probe?.request_id),probe_latency_ms:number(obj.ecr_probe?.latency_ms),retryable:obj.retryable===true,retry_reason:identity(obj.retry_reason)});
        } else if(entry.name==='index.json' && obj.version!=='execution-evidence.v1') {
          if(hasChunks) report.gaps.push({path,reason:'unrecognized terminal evidence index'});
        } else if(entry.name==='index.json') {
          reportCapture(path,obj,function* () {
            for(const chunk of obj.chunks ?? []) {
              const name=basename(chunk.key);
              if(!evidenceChunkName.test(name)) throw Error('Invalid evidence chunk identity');
              yield {...chunk,data:checked(join(dirname(file),name),chunk.bytes,chunk.sha256)};
            }
          });
        } else if(entry.name==='call-log' && Array.isArray(obj)) {
          for(const c of obj) {
            recordCall(path,c);
            referencedIndex(c.execution_evidence, path);
          }
        } else if(obj.version==='stage-timing.v1') {
          report.stages.push(stageTiming(path,obj));
        } else if(entry.name==='task.json') {
          report.tasks.push(taskTiming(path,obj));
        }
      } catch(error) {report.gaps.push({path,reason: ['Both review result layouts exist','Both findings result layouts exist','Findings result identity or schema invalid','Review result identity or schema invalid','Evidence size/hash mismatch','Evidence path escapes run','Evidence is not a bounded regular file','Invalid evidence chunk identity','Invalid join results',...Object.values(codexUsageErrors),...Object.values(codexUsageErrors).map(value=>value.replace('Codex','Muse'))].includes(error.message) || reviewDiagnosticErrors.has(error.message) ? error.message : inspectionFailure(error)});}
    }
  }
  visit(root, 0);
  if(descriptions.length) {
    descriptions.sort((a,b)=>(a.attempt??-1)-(b.attempt??-1));
    const {description:first}=descriptions[0];
    const observation=({path,...fields})=>JSON.stringify(fields);
    if(descriptions.slice(1).some(d=>observation(d.description)!==observation(first))) {
      for(const {description} of descriptions) report.gaps.push({path:description.path,reason:'conflicting descriptions'});
    } else {
      report.review_description=first;
    }
  }
  report.execution_ends.sort((a,b)=>a.generation-b.generation || a.attempt-b.attempt);
  const recordedJoins=new Map(), missingJoins=new Map(), workflowCuts=new Map();
  for(const end of report.execution_ends) {
    const prior=workflowCuts.get(end.execution_arn);
    if(!prior || end.history.length>=prior.history.length) workflowCuts.set(end.execution_arn,end);
    for(const event of end.history) {
      const key=end.execution_arn+':'+event.id;
      if(event.unavailable?.join_results) missingJoins.set(key,{path:end.path,reason:'join results '+event.unavailable.join_results});
      if(event.join_results) recordedJoins.set(key,{path:end.path,...event.join_results,time:event.time});
    }
  }
  for(const [key,gap] of missingJoins) if(!recordedJoins.has(key)) report.gaps.push(gap);
  report.joins.push(...recordedJoins.values());
  projectPublish(report,published,seenPublish,rejectedLegacy);
  // Stop evidence is keyed by task ARN at the bucket root.
  if(pathRun && !lstatSync(dirname(root)).isSymbolicLink()) {
    const download=dirname(dirname(root));
    for(const prefix of ['ecs-stop-reports','ecs-stopped']) {
      const dir=join(download,prefix), stat=lstatSync(dir,{throwIfNoEntry:false});
      if(stat?.isSymbolicLink()) report.gaps.push({path:prefix,reason:'symlink refused'});
      else if(stat?.isDirectory()) visit(dir,0,prefix);
    }
  }
  for(const {path,n} of sealedFiles) {
    if(inventoriedSealed.has(path)) continue;
    try {
      if(n<1 || n>32) throw Error('Invalid part number');
      const part=sealedPart(read(join(root,path),16*MiB),n,4*MiB);
      report.captures.push({path,complete:false,integrity:'verified',sealed_part:n,screened_bytes:part.total,task:identity(part.identity.ecs_task_arn),local_invocation:identity(part.identity.local_invocation_id)});
      report.gaps.push({path,reason:'sealed capture part has no committed result inventory'});
    } catch {
      report.gaps.push({path,reason:'sealed capture part is invalid'});
    }
  }
  inspectOutput(outputPaths, readOutputPart, report);
  for(const failure of report.reconciliations) {
    const completed=Boolean(runIdentity) && report.attempts.some(attempt=>attempt.run===runIdentity && attempt.provider===failure.provider && attempt.attempt===failure.attempt && ['success','failed'].includes(attempt.outcome));
    if(!completed) report.gaps.push({path:failure.path,reason:'provider completion missing after reconciliation failure'});
  }
  // Every successful native review requires its own Normalize record.
  for(const review of report.attempts.filter(a=>a.stage==='review' && a.run && a.outcome==='success')) {
    if(!report.attempts.some(e=>e.stage==='normalize' && e.run===review.run && e.reviewer_id===review.reviewer_id && e.attempt===review.attempt)) report.gaps.push({path:review.path,reason:'normalize record missing for successful native review'});
  }
  function workflowTiming(path, events) {
    const byId=new Map(), tasks=new Map();
    for(const e of events) if(Number.isInteger(e?.id)) byId.set(e.id,e);
    const ended={TaskSucceeded:'success',TaskFailed:'failed',TaskStartFailed:'failed',TaskSubmitFailed:'failed',TaskTimedOut:'timed_out'};
    for(const e of events) {
      if(e?.type==='TaskStateEntered') { tasks.set(e.id,{state:identity(e.state),reviewer_id:identity(e.reviewer),entered:timestamp(e.time)}); continue; }
      if(e?.type!=='TaskScheduled' && e?.type!=='TaskStarted' && !ended[e?.type]) continue;
      let parent=byId.get(e.previous);
      while(parent && parent.type!=='TaskStateEntered') parent=parent.previous<parent.id ? byId.get(parent.previous) : undefined;
      const task=parent && tasks.get(parent.id);
      if(!task) continue;
      if(e.type==='TaskScheduled') task.scheduled=timestamp(e.time);
      else if(e.type==='TaskStarted') task.started=timestamp(e.time);
      else { task.completed=timestamp(e.time); task.outcome=ended[e.type]; }
    }
    const between=(a,b)=>a && b && Number.isFinite(Date.parse(a)) && Number.isFinite(Date.parse(b)) ? Date.parse(b)-Date.parse(a) : undefined;
    return {path,tasks:[...tasks.values()].map(t=>({...t,scheduled_to_started_ms:between(t.scheduled,t.started),started_to_completed_ms:between(t.started,t.completed)}))};
  }
  if(legacyWorkflow) report.workflow=workflowTiming(legacyWorkflow.path,legacyWorkflow.events);
  if(workflowCuts.size) {
    report.workflows=[...workflowCuts.values()].map(end=>({
      execution_arn:end.execution_arn,generation:end.generation,attempt:end.attempt,...workflowTiming(end.path,end.history)
    }));
    // Keep the original workflow view for existing consumers. Legacy
    // snapshots lack an execution identity and cannot join the per-ARN list.
    const original=report.workflows.find(w=>w.generation===0);
    if(original && (original.tasks.length || !legacyWorkflow)) report.workflow={path:original.path,tasks:original.tasks};
  }
  if(!report.head && (!report.admission || report.admission.outcome==='accepted')) report.gaps.push({path:commitPath,reason:'No verified Prepare snapshot in downloaded evidence'});
  report.stages.sort((a,b)=>(a.time??'').localeCompare(b.time??''));
  report.calls.sort((a,b)=>(a.started??'').localeCompare(b.started??''));
  // Wall-clock envelopes, not sums of nested/parallel spans. Native vendor
  // internals remain unknown; these intervals identify where to inspect next.
  const validTime = value => value && Number.isFinite(Date.parse(value)) && !value.startsWith('0001-') ? Date.parse(value) : undefined;
  const stageTimes=report.stages.map(s=>validTime(s.time)).filter(v=>v!==undefined);
  const callEnds=report.calls.map(c=>validTime(c.completed)).filter(v=>v!==undefined);
  report.latency={basis:'retained stage envelope; not webhook admission or a sum of parallel work'};
  if(stageTimes.length) {
    const first=Math.min(...stageTimes),last=Math.max(...stageTimes);
    report.latency.observed_started=new Date(first).toISOString();
    report.latency.observed_finished=new Date(last).toISOString();
    report.latency.observed_elapsed_ms=last-first;
    if(callEnds.length && Math.max(...callEnds)<=last) report.latency.after_last_model_call_ms=last-Math.max(...callEnds);
  }
  return report;
}

if(process.argv[1] && import.meta.url===pathToFileURL(resolve(process.argv[1])).href) {
  if(process.argv.length!==3) { console.error(JSON.stringify({level:'ERROR',msg:'review_diagnostics_failed',reason:'invalid_arguments',detail:'Usage: node scripts/review-diagnostics.mjs <downloaded-run-directory>'}));process.exitCode=2; }
  else { try {const report=inspectRun(process.argv[2]);process.stdout.write(JSON.stringify(report,null,2)+'\n');if(report.gaps.length)process.exitCode=1;} catch(error) {console.error(JSON.stringify({level:'ERROR',msg:'review_diagnostics_failed',reason:'inspection_failed',detail:'Could not inspect run directory; verify path and read access',error_code:safeErrorCode(error)}));process.exitCode=2;} }
}
