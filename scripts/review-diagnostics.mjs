// Read-only, offline operator report from a downloaded runs/<run-id> S3 tree.
// Never prints native text, prompts, invocation arguments or credential material.
import { readFileSync, opendirSync, lstatSync, realpathSync } from 'node:fs';
import { resolve, relative, dirname, basename, join, sep } from 'node:path';
import { createHash } from 'node:crypto';
import { pathToFileURL } from 'node:url';

const digest = body => createHash('sha256').update(body).digest('hex');
const identity = value => typeof value === 'string' && /^[a-zA-Z0-9_./:+@ -]{1,250}$/.test(value) ? value : undefined;
const timestamp = value => typeof value === 'string' && /^\d{4}-\d\d-\d\dT[\d:.+-]+Z?$/.test(value) ? value : undefined;
const number = value => Number.isFinite(value) && value >= 0 ? value : undefined;
const evidenceChunkName = /^\d{6}-(stdout|stderr|stdin|invocation|process|diagnostic-\d+|finding-artifact|dispatch-(prompt|prompt\.txt|provider\.(stdout|stderr|events)|result\.md|worker\.log|dispatch\.json))$/;

export function inspectRun(directory) {
  const root = resolve(directory);
  if (!lstatSync(root).isDirectory() || lstatSync(root).isSymbolicLink()) throw Error('Run root must be a real directory');
  const report = { version: 'review-diagnostics.v1', run: basename(root), attempts: [], calls: [], captures: [], launches: [], reconciliations: [], stages: [], tasks: [], gaps: [], limitations: ['Native text and prompts are not included.', 'Unknown durations are not zero; parallel intervals must not be added.', 'A process exit of zero is not proof of a valid or published review.'] };
  function read(file, limit) {
    const p = resolve(file), rel = relative(root, p);
    if (rel.startsWith('..'+sep) || rel === '..' || !rel) throw Error('Evidence path escapes run');
    const actual=relative(realpathSync(root),realpathSync(p));
    if(actual==='..' || actual.startsWith('..'+sep)) throw Error('Evidence path escapes run');
    const st = lstatSync(p);
    if (!st.isFile() || st.isSymbolicLink() || st.size > limit) throw Error('Evidence is not a bounded regular file');
    return readFileSync(p);
  }
  function checked(file, size, hash) {
    const body=read(file, 32*1024*1024);
    if (body.length!==size || digest(body)!==hash) throw Error('Evidence size/hash mismatch');
    return body;
  }
  function loadJSON(file) {
    try { return JSON.parse(read(file,32*1024*1024)); }
    catch { return undefined; }
  }
  const runDoc=loadJSON(join(root,'run-manifest.json'));
  const runIdentity=identity(runDoc?.run_id);
  function referencedIndex(ref, source) {
    if (!ref || typeof ref !== 'object') return;
    if (typeof ref.path !== 'string' || !ref.path) {
      report.gaps.push({path:source, reason:'referenced evidence index missing'});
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
    const expected='providers/'+owner?.provider+'/review/'+owner?.provider_attempt_id+'/evidence/launch/';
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
  const maxTraversalDepth = 128, maxTraversalEntries = 100000;
  let traversalEntries = 0, traversalStopped = false;
  function visit(dir, depth) {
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
          report.gaps.push({path:relative(root,dir),reason:'evidence traversal entry limit reached'});
          traversalStopped=true;
          return;
        }
        traversalEntries++;
        entries.push(entry);
      }
    } finally { handle.closeSync(); }
    const hasChunks=entries.some(e=>evidenceChunkName.test(e.name));
    if(hasChunks && !entries.some(e=>e.name==='index.json')) report.gaps.push({path:relative(root,dir),reason:'terminal evidence index missing; retained chunks may be partial'});
    for (const entry of entries) {
      if(traversalStopped) return;
      const file=join(dir,entry.name), path=relative(root,file);
      if(entry.isSymbolicLink()) { report.gaps.push({path,reason:'symlink refused'});continue; }
      if(entry.isDirectory()) {visit(file, depth + 1);continue;}
      const canonicalPath=path.split(sep).join('/');
      const reconciliationFile=/^providers\/(codex|claude|antigravity|grok)\/review\/[a-z0-9]{16}\/evidence\/reconciliation-failures\/[^/]+\.json$/.test(canonicalPath);
      if(!reconciliationFile && !['manifest.json','run-manifest.json','index.json','call-log','task.json'].includes(entry.name) && !/^\d+\.json$/.test(entry.name)) continue;
      try {
        const obj=JSON.parse(read(file,32*1024*1024));
        if(reconciliationFile) {
          const match=/^providers\/(codex|claude|antigravity|grok)\/review\/([a-z0-9]{16})\/evidence\/reconciliation-failures\/([0-2])-([a-zA-Z0-9-]{1,128})\.json$/.exec(canonicalPath);
          if(!match || !runIdentity || obj.schema_version!=='provider-reconciliation-failure.v1' || obj.run_id!==runIdentity || obj.provider!==match[1] || obj.provider_attempt_id!==match[2] || obj.launch_attempt!==Number(match[3]) || obj.correlation_id!==match[4] || obj.path!==canonicalPath) {
            report.gaps.push({path,reason:'reconciliation failure evidence identity invalid'});
            continue;
          }
          report.reconciliations.push({path,provider:obj.provider,attempt:obj.provider_attempt_id,launch_attempt:obj.launch_attempt,recorded:timestamp(obj.recorded_at),execution:identity(obj.execution_arn),correlation:obj.correlation_id,workflow_error:identity(obj.workflow_error),phase:identity(obj.phase),code:identity(obj.code),service:identity(obj.service?.service),operation:identity(obj.service?.operation),service_code:identity(obj.service?.code),http_status:number(obj.service?.http_status),request:identity(obj.service?.request_id),transport:identity(obj.service?.transport)});
        } else if(entry.name==='run-manifest.json') {
          report.run=identity(obj.run_id); report.head=identity(obj.head_commit); report.prepared=timestamp(obj.prepared_at);
        } else if(entry.name==='manifest.json' && obj.schema_version) {
          const providerAttempt=typeof obj.schema_version==='string' && obj.schema_version.startsWith('provider-attempt-manifest');
          const runMatched=!providerAttempt || Boolean(runIdentity) && obj.run_id===runIdentity;
          if(providerAttempt && !runMatched) report.gaps.push({path,reason:'provider attempt run identity invalid'});
          report.attempts.push({path,schema:identity(obj.schema_version),provider:identity(obj.provider),reviewer_id:identity(obj.reviewer_id ?? obj.provider),review_intensity:identity(obj.review_intensity),attempt:identity(obj.provider_attempt_id ?? obj.normalization_attempt_id),outcome:identity(obj.outcome),classification:identity(obj.classification),model:identity(obj.model),reasoning:identity(obj.reasoning),started:timestamp(obj.started_at),completed:timestamp(obj.completed_at),elapsed_ms:number(obj.elapsed_ms),failure_detail_available:typeof obj.failure==='string',run:runMatched?identity(obj.run_id):undefined});
          if(['normalization-attempt-manifest.v5','normalization-attempt-manifest.v6'].includes(obj.schema_version) && obj.call_log && obj.call_log.path!=='call-log') {
            report.gaps.push({path,reason:'normalization call-log reference invalid'});
            continue;
          }
          for(const key of ['native_output','normalized_output','call_log','model_input','instruction','output_schema']) {
            const ref=obj[key]; if(ref) checked(join(dirname(file),ref.path),ref.size_bytes,ref.sha256);
          }
          if(obj.schema_version==='provider-attempt-manifest.v3' && obj.recorded_by==='orchestration') referencedObject(obj.launch_evidence,path,obj);
          else if(['normalization-attempt-manifest.v5','normalization-attempt-manifest.v6'].includes(obj.schema_version) && obj.call_log) {
            // Normalization retains a separate capture for each extraction,
            // grouping or correction call, not one top-level native capture.
            const calls=JSON.parse(read(join(dirname(file),obj.call_log.path),32*1024*1024));
            if(!Array.isArray(calls) || !calls.length || calls.some(c=>!c?.execution_evidence)) report.gaps.push({path,reason:'normalization call evidence missing'});
          }
          else if(!obj.execution_evidence) report.gaps.push({path, reason:'referenced evidence index missing'});
          else referencedIndex(obj.execution_evidence, path);
        } else if(obj.schema_version==='provider-launch-evidence.v1') {
          report.launches.push({path,provider:identity(obj.provider),attempt:identity(obj.provider_attempt_id),launch_attempt:number(obj.launch_attempt),recorded:timestamp(obj.recorded_at),error:identity(obj.error),original_request:identity(obj.original_request_id),task:identity(obj.task?.task_arn),stop_code:identity(obj.task?.stop_code),stopped:timestamp(obj.task?.stopped_at),pull_started:timestamp(obj.task?.pull_started_at),pull_stopped:timestamp(obj.task?.pull_stopped_at),image:identity(obj.expected_image),probe_status:identity(obj.ecr_probe?.status),probe_request:identity(obj.ecr_probe?.request_id),probe_latency_ms:number(obj.ecr_probe?.latency_ms),retryable:obj.retryable===true,retry_reason:identity(obj.retry_reason)});
        } else if(entry.name==='index.json' && obj.version!=='execution-evidence.v1') {
          if(hasChunks) report.gaps.push({path,reason:'unrecognized terminal evidence index'});
        } else if(entry.name==='index.json') {
          const capture={path,complete:obj.complete===true,native_outcome:identity(obj.native_outcome),exit_code:Number.isInteger(obj.exit_code)?obj.exit_code:undefined,started:timestamp(obj.started),completed:timestamp(obj.finished),elapsed_ms:number(obj.elapsed_ms),native_started:timestamp(obj.native_started),native_finished:timestamp(obj.native_finished),native_elapsed_ms:number(obj.native_elapsed_ms),first_output:timestamp(obj.first_output_observed),last_output:timestamp(obj.last_output_observed),capture_finished:timestamp(obj.capture_finished),native_version:identity(obj.native_version),chunks:obj.chunks?.length ?? 0,uploads:[],integrity:'not_verified'};
          report.captures.push(capture);
          capture.requested_model=identity(obj.requested_model);
          capture.requested_reasoning=identity(obj.requested_reasoning);
          capture.requested_review_intensity=identity(obj.requested_review_intensity);
          capture.process_diagnostics = { available: false, samples: 0, unavailable: [] };
          if(Array.isArray(obj.invocations)) capture.invocations=obj.invocations.map(inv=>({number:number(inv.number),started:timestamp(inv.started),completed:timestamp(inv.finished),elapsed_ms:number(inv.elapsed_ms),exit_code:Number.isInteger(inv.exit_code)?inv.exit_code:undefined,signal:identity(inv.signal),outcome:identity(inv.outcome),native_status:identity(inv.native_status),conversation_id:identity(inv.conversation_id)}));
          for(const chunk of obj.chunks ?? []) {
            const name=basename(chunk.key);
            if(!evidenceChunkName.test(name)) throw Error('Invalid evidence chunk identity');
            checked(join(dirname(file),name),chunk.bytes,chunk.sha256);
            if(chunk.stream==='process') {
              capture.process_diagnostics.available=true;
              for(const line of readFileSync(join(dirname(file),name),'utf8').trim().split('\n')) {
                const event=JSON.parse(line);
                if(event.event==='sample') {
                  capture.process_diagnostics.samples++;
                  for(const item of event.unavailable ?? []) {
                    if(event.after_wait===true && ['native_process_group','native_process_stat'].includes(item)) continue;
                    const safe=identity(item);
                    if(safe && !capture.process_diagnostics.unavailable.includes(safe)) capture.process_diagnostics.unavailable.push(safe);
                  }
                }
              }
            }
            capture.uploads.push({stream:identity(chunk.stream),invocation:number(chunk.invocation),bytes:number(chunk.bytes),queued:timestamp(chunk.time),committed:timestamp(chunk.committed_at),upload_ms:number(chunk.upload_ms)});
          }
          capture.integrity='verified';
          if(!capture.complete) report.gaps.push({path,reason:identity(obj.gap) ?? 'capture incomplete',details: (obj.gaps ?? []).map(g=>({reason:identity(g.reason),stream:identity(g.stream),offset:number(g.offset_bytes),invocation:number(g.invocation)}))});
        } else if(entry.name==='call-log' && Array.isArray(obj)) {
          for(const c of obj) {
            report.calls.push({path,call:identity(c.call_id),operation:identity(c.operation),classification:identity(c.classification),started:timestamp(c.started),completed:timestamp(c.completed),elapsed_ms:number(c.elapsed_ms),queue_ms:number(c.queue_ms),validation_failure:typeof c.validation_failure==='string'});
            referencedIndex(c.execution_evidence, path);
          }
        } else if(obj.version==='stage-timing.v1') {
          report.stages.push({path,name:identity(obj.name),phase:identity(obj.phase),time:timestamp(obj.time),duration_ms:number(obj.duration_ms),outcome:identity(obj.outcome)});
        } else if(entry.name==='task.json') {
          report.tasks.push({path,task:identity(obj.TaskARN),family:identity(obj.Family),revision:identity(obj.Revision),pull_started:timestamp(obj.PullStartedAt),pull_stopped:timestamp(obj.PullStoppedAt),containers:(obj.Containers ?? []).map(c=>({created:timestamp(c.CreatedAt),started:timestamp(c.StartedAt),finished:timestamp(c.FinishedAt),image:identity(c.Image),digest:identity(c.ImageID)}))});
        }
      } catch(error) {report.gaps.push({path,reason: ['Evidence size/hash mismatch','Evidence path escapes run','Evidence is not a bounded regular file','Invalid evidence chunk identity'].includes(error.message) ? error.message : 'evidence missing or invalid'});}
    }
  }
  visit(root, 0);
  for(const failure of report.reconciliations) {
    const completed=Boolean(runIdentity) && report.attempts.some(attempt=>attempt.run===runIdentity && attempt.provider===failure.provider && attempt.attempt===failure.attempt && ['success','failed'].includes(attempt.outcome));
    if(!completed) report.gaps.push({path:failure.path,reason:'provider completion missing after reconciliation failure'});
  }
  if(!report.head) report.gaps.push({path:'run-manifest.json',reason:'No verified preparation snapshot in downloaded evidence'});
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
  if(process.argv.length!==3) { console.error('Usage: node scripts/review-diagnostics.mjs <downloaded-run-directory>');process.exitCode=2; }
  else { try {const report=inspectRun(process.argv[2]);process.stdout.write(JSON.stringify(report,null,2)+'\n');if(report.gaps.length)process.exitCode=1;} catch {console.error('Could not inspect run directory; verify path and read access.');process.exitCode=2;} }
}
