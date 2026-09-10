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

export function inspectRun(directory) {
  const root = resolve(directory);
  if (!lstatSync(root).isDirectory() || lstatSync(root).isSymbolicLink()) throw Error('Run root must be a real directory');
  const report = { version: 'review-diagnostics.v1', run: basename(root), attempts: [], calls: [], captures: [], stages: [], tasks: [], gaps: [], limitations: ['Native text and prompts are not included.', 'Unknown durations are not zero; parallel intervals must not be added.', 'A process exit of zero is not proof of a valid or published review.'] };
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
        const manifest=JSON.parse(read(join(root,'run-manifest.json'),32*1024*1024));
        if(typeof manifest.run_id!=='string' || !/^[a-z0-9]{16}$/.test(manifest.run_id) || !path.startsWith('runs/'+manifest.run_id+'/')) throw Error('Evidence path escapes run');
        path=path.slice(('runs/'+manifest.run_id+'/').length);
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
    const hasChunks=entries.some(e=>/^\d{6}-(stdout|stderr|stdin|invocation|diagnostic-\d+)$/.test(e.name));
    if(hasChunks && !entries.some(e=>e.name==='index.json')) report.gaps.push({path:relative(root,dir),reason:'terminal evidence index missing; retained chunks may be partial'});
    for (const entry of entries) {
      if(traversalStopped) return;
      const file=join(dir,entry.name), path=relative(root,file);
      if(entry.isSymbolicLink()) { report.gaps.push({path,reason:'symlink refused'});continue; }
      if(entry.isDirectory()) {visit(file, depth + 1);continue;}
      if(!['manifest.json','run-manifest.json','index.json','call-log','task.json'].includes(entry.name) && !/^\d{4}\.json$/.test(entry.name)) continue;
      try {
        const obj=JSON.parse(read(file,32*1024*1024));
        if(entry.name==='run-manifest.json') {
          report.run=identity(obj.run_id); report.head=identity(obj.head_commit); report.prepared=timestamp(obj.prepared_at);
        } else if(entry.name==='manifest.json' && obj.schema_version) {
          report.attempts.push({path,schema:identity(obj.schema_version),provider:identity(obj.provider),attempt:identity(obj.provider_attempt_id ?? obj.normalization_attempt_id),outcome:identity(obj.outcome),classification:identity(obj.classification),model:identity(obj.model),reasoning:identity(obj.reasoning),started:timestamp(obj.started_at),completed:timestamp(obj.completed_at),elapsed_ms:number(obj.elapsed_ms),failure_detail_available:typeof obj.failure==='string'});
          for(const key of ['native_output','normalized_output','call_log','model_input','instruction','output_schema']) {
            const ref=obj[key]; if(ref) checked(join(dirname(file),ref.path),ref.size_bytes,ref.sha256);
          }
          if(!obj.execution_evidence) report.gaps.push({path, reason:'referenced evidence index missing'});
          else referencedIndex(obj.execution_evidence, path);
        } else if(entry.name==='index.json' && obj.version!=='execution-evidence.v1') {
          if(hasChunks) report.gaps.push({path,reason:'unrecognized terminal evidence index'});
        } else if(entry.name==='index.json') {
          const capture={path,complete:obj.complete===true,native_outcome:identity(obj.native_outcome),exit_code:Number.isInteger(obj.exit_code)?obj.exit_code:undefined,started:timestamp(obj.started),completed:timestamp(obj.finished),elapsed_ms:number(obj.elapsed_ms),native_started:timestamp(obj.native_started),native_finished:timestamp(obj.native_finished),native_elapsed_ms:number(obj.native_elapsed_ms),first_output:timestamp(obj.first_output_observed),last_output:timestamp(obj.last_output_observed),capture_finished:timestamp(obj.capture_finished),native_version:identity(obj.native_version),chunks:obj.chunks?.length ?? 0,uploads:[],integrity:'not_verified'};
          report.captures.push(capture);
          for(const chunk of obj.chunks ?? []) {
            const name=basename(chunk.key);
            if(!/^\d{6}-(stdout|stderr|stdin|invocation|diagnostic-\d+)$/.test(name)) throw Error('Invalid evidence chunk identity');
            checked(join(dirname(file),name),chunk.bytes,chunk.sha256);
            capture.uploads.push({stream:identity(chunk.stream),bytes:number(chunk.bytes),queued:timestamp(chunk.time),committed:timestamp(chunk.committed_at),upload_ms:number(chunk.upload_ms)});
          }
          capture.integrity='verified';
          if(!capture.complete) report.gaps.push({path,reason:identity(obj.gap) ?? 'capture incomplete',details: (obj.gaps ?? []).map(g=>({reason:identity(g.reason),stream:identity(g.stream),offset:number(g.offset_bytes)}))});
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
