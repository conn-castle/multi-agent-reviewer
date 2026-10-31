// Diagnostic identity of COPY inputs and declared pinned stage bind inputs,
// not a BuildKit cache checksum.
// Resolved bases/frontend/builder and cache scopes remain in the existing
// build-push-action logs and .dockerbuild records. Selected import DAG is unknown.
import {createHash} from 'node:crypto';
import {execFileSync} from 'node:child_process';
import {existsSync, lstatSync, mkdirSync, readFileSync, readdirSync, readlinkSync, writeFileSync} from 'node:fs';
import {basename, join, relative, resolve} from 'node:path';
import {pathToFileURL} from 'node:url';

const roots=['cmd','docs/redistribution','go.mod','go.sum','internal','schemas'];
const pinnedAdd=/^ADD --checksum=sha256:([a-f0-9]{64})(?: --chmod=0[0-7]{3})? https:\/\/\S+ (\S+)$/;
const hash=bytes=>createHash('sha256').update(bytes).digest('hex');
const fail=(reason,path)=>{throw Object.assign(new Error(reason),{reason,path});};

export function captureBuildInputs(root) {
  const ignore=readFileSync(join(root,'.dockerignore'));
  const dockerfile=readFileSync(join(root,'docker/Dockerfile'));
  if(existsSync(join(root,'docker/Dockerfile.dockerignore'))) fail('unsupported_dockerfile_ignore');
  // Deliberately bounded to today's COPY roots and four recursive exclusions.
  // Literal exclusions outside those roots are irrelevant. Fail on other rules
  // rather than claim to implement Docker's pattern language.
  const exclusions=[];
  for(const line of ignore.toString('utf8').split('\n')) {
    const pattern=line.trim();
    if(!pattern || pattern.startsWith('#')) continue;
    if(['**/*_test.go','**/testdata','**/__pycache__','**/*.py[cod]'].includes(pattern)) exclusions.push(pattern);
    else if(!/^[\w.-]+(?:\/[\w.-]+)*$/.test(pattern) || pattern.split('/').some(part=>['.','..'].includes(part)) || roots.some(root=>pattern===root || root.startsWith(pattern+'/') || pattern.startsWith(root+'/'))) fail('unsupported_dockerignore');
  }
  // Default Dockerfile escaping only: comments and empty continuation lines
  // disappear before folding, and continuation fragments concatenate verbatim.
  // Other escape directives and heredocs require parsing outside this contract.
  const instructions=[];
  let pending='', continuing=false;
  for(const physical of dockerfile.toString('utf8').replace(/^\uFEFF/,'').split(/\r?\n/)) {
    // Unicode folding can split a builder flag that BuildKit keeps intact.
    // Reject that unsupported form before comments, trimming or normalization.
    if(/[^\S\x00-\x7f]/u.test(physical)) fail('unsupported_dockerfile_whitespace');
    const syntax=physical.trim().match(/^#\s*syntax\s*=\s*(.*?)\s*$/i);
    if(syntax && syntax[1]!=='docker/dockerfile:1.7') fail('unsupported_dockerfile_syntax');
    const escape=physical.trim().match(/^#\s*escape\s*=\s*(.*?)\s*$/i);
    if(escape && escape[1]!=='\\') fail('unsupported_dockerfile_escape');
    if(!physical.trim() || physical.trimStart().startsWith('#')) continue;
    const line=continuing ? physical : physical.trimStart();
    continuing=/(?:[^\\]|^)\\[ \t]*$/.test(line);
    pending+=continuing ? line.replace(/\\[ \t]*$/,'') : line;
    if(continuing) continue;
    instructions.push(pending.trim().replace(/\s+/g,' ').replace(/^\S+/,word=>word.toUpperCase()));
    pending='';
  }
  if(continuing) fail('unsupported_dockerfile_continuation');
  if(instructions.some(line=>/^(?:RUN|ADD|COPY)\s.*<</.test(line))) fail('unsupported_dockerfile_heredoc');
  // ONBUILD registers a downstream trigger; it is outside today's contract.
  if(instructions.some(line=>/^ONBUILD\b/.test(line))) fail('unsupported_onbuild_inputs');
  // Today's ADD instructions only fetch checksum-pinned HTTPS artifacts.
  // Refuse local, mixed-source or unsupported forms instead of omitting inputs.
  if(instructions.some(line=>/^ADD\b/.test(line) && !pinnedAdd.test(line))) fail('unsupported_add_inputs');
  const copies=[], earlierStages=new Set(), archives=new Map(), stage_bind_inputs=[];
  const absoluteFile=path=>/^\/[\w/.-]+$/.test(path) && path.split('/').slice(1).every(part=>part && part!=='.' && part!=='..');
  let stage, stageTouched=false, emptyBase=false;
  for(const line of instructions) {
    if(!/^(?:ADD|ARG|CMD|COPY|ENTRYPOINT|ENV|EXPOSE|FROM|HEALTHCHECK|LABEL|MAINTAINER|ONBUILD|RUN|SHELL|STOPSIGNAL|USER|VOLUME|WORKDIR)(?: |$)/.test(line)) fail('unsupported_dockerfile_instruction');
    if(!/^FROM\b/.test(line)) {
      // An empty base rules out an inherited directory at the ADD destination.
      // Any other instruction invalidates this bounded file provenance proof.
      const add=line.match(pinnedAdd);
      if(stage && emptyBase && !stageTouched && add && absoluteFile(add[2])) archives.set(stage,{source:add[2],sha256:add[1]});
      else if(stage) archives.delete(stage);
      stageTouched=true;
    }
    if(/^FROM\b/.test(line)) {
      if(stage) earlierStages.add(stage);
      const from=line.match(/^FROM (?:--platform=\S+ )?(\S+)(?: AS ([\w.-]+))?$/i);
      if(!from) fail('unsupported_stage_inputs');
      stage=from[2]?.toLowerCase();
      if(stage && earlierStages.has(stage)) fail('unsupported_stage_inputs');
      stageTouched=false;
      emptyBase=from[1]==='scratch';
    } else if(/^COPY\b/.test(line)) {
      if(line.startsWith('COPY --from=')) {
        const from=line.match(/^COPY --from=([\w.-]+)(?: --chmod=0[0-7]{3})? \/\S+ \/\S+$/);
        if(!from || !earlierStages.has(from[1].toLowerCase())) fail('unsupported_copy_source');
      } else copies.push(line);
    } else if(/^RUN\b/.test(line)) {
      // Keep cache mounts context-free. Bind mounts must explicitly name an
      // earlier immutable archive stage; default/context/writable binds fail.
      for(const flag of line.slice(4).split(' ')) {
        if(!flag.startsWith('--')) break;
        if(/^--mount=type=cache(?:,(?:id|target|dst|destination|sharing|mode|uid|gid|source)=[\w/.-]+|,(?:ro|readonly))*$/.test(flag)) continue;
        const bind=flag.match(/^--mount=type=bind,from=([\w.-]+),source=([^,]+),target=([^,]+)(?:,(?:ro|readonly))?$/);
        const from=bind?.[1].toLowerCase(), archive=archives.get(from);
        if(!stage || !bind || !earlierStages.has(from) || !archive || bind[2]!==archive.source || !absoluteFile(bind[3])) fail('unsupported_run_inputs');
        stage_bind_inputs.push({stage,from,source:archive.source,target:bind[3],sha256:archive.sha256,readonly:true});
      }
    }
  }
  // Runnable provider targets can each copy the same schemas and redistribution notices after native
  // installation. Capture that source once; the Dockerfile hash retains every
  // copy and its position. All destinations and other inputs remain bounded.
  if(JSON.stringify(copies.slice(0,3))!==JSON.stringify(['COPY go.mod go.sum ./','COPY cmd ./cmd','COPY internal ./internal']) || copies.length<4 || copies.slice(3).some(line=>!['COPY schemas /opt/mar/schemas','COPY docs/redistribution /usr/share/doc/mar/third-party'].includes(line))) fail('unsupported_copy_roots');
  const records=[];
  let bytes=0;
  function visit(path) {
    const name=basename(path);
    if(exclusions.includes('**/*_test.go') && name.endsWith('_test.go')) return;
    if(exclusions.includes('**/testdata') && name==='testdata') return;
    if(exclusions.includes('**/__pycache__') && name==='__pycache__') return;
    // Docker's * matches any basename prefix; [cod] is exactly c, o or d.
    if(exclusions.includes('**/*.py[cod]') && /\.py[cod]$/.test(name)) return;
    if(records.length>=10000) fail('input_record_limit');
    const full=join(root,path), stat=lstatSync(full);
    const record={path,mode:(stat.mode & 0o7777).toString(8).padStart(4,'0')};
    if(stat.isDirectory()) record.type='directory';
    else if(stat.isFile()) {
      bytes+=stat.size;
      if(bytes>128*1024*1024) fail('input_byte_limit');
      Object.assign(record,{type:'file',bytes:stat.size,sha256:hash(readFileSync(full))});
    } else if(stat.isSymbolicLink()) {
      // Do not traverse links or retain possibly credential-bearing targets.
      Object.assign(record,{type:'symlink',target_sha256:hash(readlinkSync(full,{encoding:'buffer'}))});
    } else fail('unsupported_input_type',path);
    records.push(record);
    if(stat.isDirectory()) {
      const names=readdirSync(full,{encoding:'buffer'}).map(name=>{
        const text=name.toString('utf8');
        if(!Buffer.from(text).equals(name)) fail('unsupported_path_encoding',path);
        return text;
      }).sort();
      for(const child of names) visit(path+'/'+child);
    }
  }
  for(const path of roots) {
    const stat=lstatSync(join(root,path));
    if(path.startsWith('go.') ? !stat.isFile() : !stat.isDirectory()) fail('unsupported_copy_root_type',path);
    visit(path);
  }
  records.sort((a,b)=>a.path<b.path ? -1 : a.path>b.path ? 1 : 0);
  const controls={dockerignore_sha256:hash(ignore),dockerfile_sha256:hash(dockerfile)};
  return {controls,roots,exclusions,records,stage_bind_inputs,native_inventory_sha256:hash(readFileSync(join(root,"internal/install/native-tools.json"))),inputs_sha256:hash(JSON.stringify({controls,records,stage_bind_inputs}))};
}

export function main(root=resolve(import.meta.dirname,'..')) {
  const started=performance.now();
  const output=join(root,'.agent-layer/tmp/ci-build-evidence/build-inputs.json');
  mkdirSync(join(root,'.agent-layer/tmp/ci-build-evidence'),{recursive:true});
  const report={version:1,status:'collecting',semantics:'COPY-root filesystem metadata/content hashes and declared checksum-pinned read-only archive stage mounts; symlinks are not traversed; not an exact BuildKit checksum or atomic filesystem snapshot.',
    build_records:'Existing build-push-action logs/.dockerbuild artifacts retain resolved dependencies, builder/frontend versions and import scopes. Selected imported cache-index key/ref/DAG is not captured.'};
  writeFileSync(output,JSON.stringify(report,null,2)+'\n');
  let reason='input_read_failed';
  try {
    Object.assign(report,captureBuildInputs(root));
    reason='source_read_failed';
    const git=args=>execFileSync('git',args,{cwd:root,encoding:'utf8',timeout:10000,maxBuffer:4096,stdio:['ignore','pipe','pipe']}).trim();
    report.source={sha:git(['rev-parse','HEAD']),tree:git(['rev-parse','HEAD^{tree}']),
      event:process.env.GITHUB_EVENT_NAME ?? null,ref:process.env.GITHUB_REF ?? null,workflow_sha:process.env.GITHUB_SHA ?? null};
    report.status='passed';
  } catch(error) {
    report.status='failed';
    // Never retain exception messages, command output, environment or contents.
    const path=typeof error.path==='string' ? relative(root,error.path) : undefined;
    report.failure={reason:error.reason ?? reason,path:error.reason ? error.path : reason==='input_read_failed' && path && !path.startsWith('..') ? path : undefined,
      code:typeof error.code==='string' && /^[A-Z0-9_]+$/.test(error.code) ? error.code : undefined};
  }
  report.elapsed_ms=Math.round(performance.now()-started);
  const json=JSON.stringify(report,null,2)+'\n';
  if(Buffer.byteLength(json)>4*1024*1024) {
    report.status='failed';report.failure={reason:'manifest_size_limit'};delete report.records;
  }
  writeFileSync(output,JSON.stringify(report,null,2)+'\n');
  console.log(JSON.stringify({status:report.status,records:report.records?.length,inputs_sha256:report.inputs_sha256,elapsed_ms:report.elapsed_ms,failure:report.failure}));
  return report.status==='passed' ? 0 : 1;
}

if(process.argv[1] && import.meta.url===pathToFileURL(resolve(process.argv[1])).href) {
  try {process.exitCode=main();}
  catch {console.error('ci_build_evidence_write_failed');process.exitCode=1;}
}
