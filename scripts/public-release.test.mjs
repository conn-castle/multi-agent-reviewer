import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { targets, parseImages, validPublicAlias } from './package-release.mjs';
import { buildPins, checkRedistribution, sourceDependencies } from './release-redistribution.mjs';
import { validatePublisher, refuseTagConflict, validatePublished, candidateTag } from './publish-public-release.mjs';
import { publisherTemplate } from './public-publisher-template.mjs';
const digest = 'sha256:' + 'a'.repeat(64);
const hash = bytes => 'sha256:' + createHash('sha256').update(bytes).digest('hex');
const source = fs.readFileSync('docker/Dockerfile', 'utf8');
const revision = 'c'.repeat(40), release = 'v1.2.3';
fs.mkdirSync('.agent-layer/tmp', { recursive: true });
const fixtureAudit = { status: 'cleared', evidence: 'Synthetic test fixture only; no actual redistribution permission', notices: ['docs/redistribution/NOTICE-test.txt'] };
function syntheticClearance(root, dockerfile = source) {
  for (const file of ['go.mod', 'go.sum']) fs.copyFileSync(file, `${root}/${file}`);
  fs.mkdirSync(`${root}/docs/redistribution`, { recursive: true });
  fs.writeFileSync(`${root}/docs/redistribution/NOTICE-test.txt`, 'Synthetic test notice, never actual clearance.');
  const dependencies = sourceDependencies(fs.readFileSync(`${root}/go.mod`), fs.readFileSync(`${root}/go.sum`, 'utf8'));
  return { dockerfile_sha256: hash(dockerfile).slice(7), base_and_system_audit: fixtureAudit, source_dependency_audit: { ...dependencies, ...fixtureAudit, modules: dependencies.modules.map(pin => ({ ...pin, ...fixtureAudit })) }, components: buildPins(dockerfile).map(pin => ({ ...pin, ...fixtureAudit })) };
}
test('canonical aliases use AWS RegistryAlias grammar across publisher and packaging', () => {
  for (const alias of ['ab', 'verifiedalias', 'conn-castle', 'conn.castle', 'conn_castle', 'a'.repeat(50), 'ab-1.c_d']) {
    assert.ok(validPublicAlias(alias));
    const images = Object.fromEntries(targets.map(t => [t, `public.ecr.aws/${alias}/mar/${t}@${digest}`]));
    assert.deepEqual(parseImages(JSON.stringify(images)), images);
    const identity = { Account: '555566667777' };
    const registries = { registries: [{ registryId: identity.Account, aliases: [{ name: alias, status: 'ACTIVE' }] }] };
    const repositories = { repositories: targets.map(t => ({ registryId: identity.Account, repositoryName: `mar/${t}`, repositoryUri: `public.ecr.aws/${alias}/mar/${t}`, repositoryArn: `arn:aws:ecr-public::${identity.Account}:repository/mar/${t}` })) };
    validatePublisher(identity, registries, repositories, alias);
    for (const account of ['111122223333', '333344445555', '']) assert.throws(() => validatePublisher({ Account: account }, registries, repositories, alias), /account/);
    assert.throws(() => validatePublisher(identity, registries, repositories, 'guessedalias'), /alias/);
    assert.throws(() => validatePublisher(identity, registries, { repositories: repositories.repositories.slice(1) }, alias), /repository/);
  }
  for (const alias of ['a', 'a'.repeat(51), '1alias', 'Alias', 'ab-', 'ab..cd', 'ab_-cd', 'a-b', 'ab:tag', 'ab@sha256:x', 'ab\n', 'ab\r', '']) {
    assert.equal(validPublicAlias(alias), false, alias);
    assert.throws(() => parseImages(JSON.stringify(Object.fromEntries(targets.map(t => [t, `public.ecr.aws/${alias}/mar/${t}@${digest}`])))), /invalid/);
    assert.throws(() => validatePublisher({Account:'555566667777'}, {}, {}, alias), /account/);
  }
  const images = Object.fromEntries(targets.map(t => [t, `public.ecr.aws/verifiedalias/mar/${t}@${digest}`]));
  for (const ref of [`ghcr.io/vendor/mar/codex@${digest}`, `public.ecr.aws/other/mar/codex@${digest}`, `public.ecr.aws/verifiedalias/mar/trusted@${digest}`, `public.ecr.aws/verifiedalias/mar/codex:latest@${digest}`]) assert.throws(() => parseImages(JSON.stringify({ ...images, codex: ref })), /invalid/);
  assert.doesNotThrow(() => refuseTagConflict(null, digest, 'codex'));
  assert.doesNotThrow(() => refuseTagConflict(digest, digest, 'codex'));
  assert.throws(() => refuseTagConflict('sha256:' + 'b'.repeat(64), digest, 'codex'), /refusing overwrite/);
});
function validManifest() {
  return { schemaVersion: 2, mediaType: 'application/vnd.docker.distribution.manifest.v2+json', config: { mediaType: 'application/vnd.docker.container.image.v1+json', digest, size: 123 }, layers: [{ mediaType: 'application/vnd.docker.image.rootfs.diff.tar.gzip', digest, size: 456 }] };
}
test('manifest verification hashes exact raw bytes and requires schema2 Docker descriptors', () => {
  const raw = Buffer.from(JSON.stringify(validManifest(), null, 2) + '\n');
  validatePublished(raw, hash(raw));
  assert.throws(() => validatePublished(Buffer.concat([raw, Buffer.from('\n')]), hash(raw)), /SHA256/);
  for (const change of [m => delete m.schemaVersion, m => m.schemaVersion = 1, m => m.mediaType = 'application/vnd.oci.image.index.v1+json', m => m.config.mediaType = 'application/vnd.oci.image.config.v1+json', m => m.layers[0].mediaType = 'application/vnd.oci.image.layer.v1.tar+gzip', m => delete m.layers[0].digest, m => m.config.digest = [digest], m => m.layers[0].digest += "\n", m => m.config.size = -1, m => m.layers[0].size = 1.5, m => m.layers = [null]]) {
    const manifest = validManifest(); change(manifest);
    const bytes = Buffer.from(JSON.stringify(manifest));
    assert.throws(() => validatePublished(bytes, hash(bytes)), /schema2/);
  }
});
test('scratch archive stages preserve the final image notice requirement',()=>{
  const root=fs.mkdtempSync(path.resolve('.agent-layer/tmp/scratch-notice-'));
  const archives=source+'\nFROM scratch AS archive-fixture\nADD --checksum=sha256:'+ 'a'.repeat(64)+' https://example.invalid/archive /input\n';
  assert.doesNotThrow(()=>checkRedistribution(archives,syntheticClearance(root,archives),root));
  const missing=archives.replace('FROM runtime-deps AS codex\n','FROM scratch AS codex\n');
  assert.notEqual(missing,archives);
  assert.throws(()=>checkRedistribution(missing,syntheticClearance(root,missing),root),/Notice lineage: codex must receive/);
});

test('complete redistribution gate binds source dependency licenses, exact pins and every notice lineage', () => {
  const root = fs.mkdtempSync(path.resolve('.agent-layer/tmp/issue98-clearance-'));
  const synthetic = syntheticClearance(root);
  const real = JSON.parse(fs.readFileSync('config/release-redistribution.json'));
  assert.throws(() => checkRedistribution(source, real), /BLOCKED before first push/);
  assert.doesNotThrow(() => checkRedistribution(source, synthetic, root));
  for (const index of synthetic.components.keys()) {
    const missing = structuredClone(synthetic); missing.components[index].status = 'blocked';
    assert.throws(() => checkRedistribution(source, missing, root), /uncleared exact pin/);
  }
  fs.writeFileSync(`${root}/docs/redistribution/README.md`, 'placeholder');
  fs.writeFileSync(`${root}/docs/redistribution/empty.txt`, '');
  fs.symlinkSync('NOTICE-test.txt', `${root}/docs/redistribution/symlink.txt`);
  for (const notices of [[], ['docs/redistribution/missing.txt'], ['docs/redistribution/README.md'], ['docs/redistribution/./README.md'], ['docs/redistribution/symlink.txt'], ['docs/redistribution/empty.txt'], ['docs/redistribution/'], ['docs/redistribution/../outside.txt'], ['/etc/passwd']]) {
    const invalid = structuredClone(synthetic); invalid.base_and_system_audit.notices = notices;
    assert.throws(() => checkRedistribution(source, invalid, root), /Base-image\/system-package/);
  }
  const blank = structuredClone(synthetic); blank.base_and_system_audit.evidence = ' ';
  assert.throws(() => checkRedistribution(source, blank, root), /Base-image\/system-package/);
  const deps = structuredClone(synthetic); deps.source_dependency_audit.modules[0].notices = [];
  assert.throws(() => checkRedistribution(source, deps, root), /Go module/);
  const missing = structuredClone(synthetic); missing.source_dependency_audit.modules.pop();
  assert.throws(() => checkRedistribution(source, missing, root), /Go module/);
  for (const file of ['go.mod', 'go.sum']) {
    const original = fs.readFileSync(`${root}/${file}`); fs.appendFileSync(`${root}/${file}`, '\n');
    assert.throws(() => checkRedistribution(source, synthetic, root), /Go source dependencies changed/);
    fs.writeFileSync(`${root}/${file}`, original);
  }
  const codexPin = source.match(/^ENV MAR_NATIVE_VERSION=codex-(\S+)$/m)[1];
  const changedVersion = source.replace(`codex-${codexPin}`, `codex-${codexPin}-audit-mutation`);
  assert.notEqual(changedVersion, source);
  assert.throws(() => checkRedistribution(changedVersion, synthetic, root), /Dockerfile changed/);
  assert.throws(() => checkRedistribution(source.replace(synthetic.components[0].sha256, 'b'.repeat(64)), synthetic, root), /uncleared exact pin/);
  for (const stage of ['management', 'webhook', 'review-status', 'runtime-deps']) {
    const changed = source.replace(new RegExp(`( AS ${stage}\\n)COPY docs/redistribution /usr/share/doc/mar/third-party\\n`), '$1');
    assert.notEqual(changed, source);
    const updated = { ...synthetic, dockerfile_sha256: hash(changed).slice(7) };
    assert.throws(() => checkRedistribution(changed, updated, root), /Notice lineage/);
  }
  for (const changed of [source.replace('FROM runtime-deps AS codex', 'FROM missing-stage AS codex'), source.replace('--from=build', '--from=missing-stage'), source.replace('COPY docs/redistribution', 'COPY --from=build docs/redistribution'), source + '\nONBUILD COPY arbitrary /\n']) assert.throws(() => checkRedistribution(changed, synthetic, root), /Notice lineage/);
});
test('generated infrastructure has observed immutable repository subject and only exact push repositories', () => {
  const template = publisherTemplate();
  const generated = spawnSync(process.execPath, ['scripts/public-publisher-template.mjs'], { encoding: 'utf8', timeout: 10000 });
  assert.equal(generated.status, 0, generated.stderr);
  assert.deepEqual(JSON.parse(generated.stdout), template);
  assert.equal(generated.stdout, fs.readFileSync('infrastructure/ecr-public-publisher.json', 'utf8'));
  const repos = Object.values(template.Resources).filter(r => r.Type === 'AWS::ECR::PublicRepository');
  assert.deepEqual(repos.map(r => r.Properties.RepositoryName), targets.map(t => `mar/${t}`));
  assert.ok(repos.every(r => r.DeletionPolicy === 'Retain' && r.UpdateReplacePolicy === 'Retain'));
  const role = template.Resources.PublisherRole.Properties, trust = role.AssumeRolePolicyDocument.Statement[0];
  assert.equal(trust.Condition.StringEquals['token.actions.githubusercontent.com:aud'], 'sts.amazonaws.com');
  assert.equal(trust.Condition.StringLike['token.actions.githubusercontent.com:sub'], 'repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v*');
  assert.equal(role.Policies[0].PolicyDocument.Statement.find(s => s.Action.includes('ecr-public:PutImage')).Resource.length, 9);
  assert.doesNotMatch(JSON.stringify(role), /CreateRepository|Delete|SetRepositoryPolicy|job_workflow_ref/);
});

// Isolated real publisher entry point with fake AWS/Docker executables. State
// survives invocations so tests observe interrupted pushes and promotion retries.
function publisherFixture(mode, dockerfile = source) {
  const root = fs.mkdtempSync(path.resolve('.agent-layer/tmp/issue98-publisher-cli-'));
  for (const dir of ['bin', 'docker', 'config']) fs.mkdirSync(`${root}/${dir}`, { recursive: true });
  fs.writeFileSync(`${root}/docker/Dockerfile`, dockerfile);
  fs.writeFileSync(`${root}/config/release-redistribution.json`, JSON.stringify(syntheticClearance(root, dockerfile)));
  fs.writeFileSync(`${root}/state.json`, JSON.stringify({ events: [], images: {}, mode, failed: false }));
  const driver = `#!/usr/bin/env node
const fs=require('node:fs'),crypto=require('node:crypto'),{spawnSync}=require('node:child_process');
const a=process.argv.slice(2), name=require('node:path').basename(process.argv[1]);
const file='state.json', state=JSON.parse(fs.readFileSync(file)), mode=state.mode;
const save=()=>fs.writeFileSync(file,JSON.stringify(state)), output=x=>process.stdout.write(JSON.stringify(x));
const arg=k=>a[a.indexOf(k)+1], hash=x=>'sha256:'+crypto.createHash('sha256').update(x).digest('hex');
if(name==='timeout') {
 state.events.push({kind:'bound',seconds:a[2],command:a.slice(3,6)});save();
 if(mode==='buildtimeout'&&a[3]==='docker'&&a[5]==='build')process.exit(124);
 const child=spawnSync(a[3],a.slice(4),{stdio:'inherit'});process.exit(child.status??1);
}
const target=(arg('--repository-name')??'').replace('mar/','');
const repo=t=>state.images[t]??={tags:{}};
if(name==='aws') {
 switch(a[1]) {
 case 'get-caller-identity': output({Account:'555566667777'});break;
 case 'describe-registries': output({registries:[{registryId:'555566667777',aliases:[{name:'test-alias',status:'ACTIVE'}]}]});break;
 case 'describe-repositories':output({repositories:${JSON.stringify(targets)}.map(t=>({registryId:'555566667777',repositoryName:'mar/'+t,repositoryUri:'public.ecr.aws/test-alias/mar/'+t,repositoryArn:'arn:aws:ecr-public::555566667777:repository/mar/'+t}))});break;
 case 'get-login-password':process.stdout.write('synthetic-test-password');break;
 case 'describe-images':{
  const r=repo(target);
  if(mode==='conflict-last'&&target==='management')r.tags['v1.2.3']='sha256:'+'b'.repeat(64);
  output({imageDetails:Object.entries(r.tags).map(([tag,digest])=>({imageTags:[tag],imageDigest:digest}))});break;}
 case 'put-image':{
  const r=repo(target), raw=fs.readFileSync(arg('--image-manifest').replace('file://',''));
  if(hash(raw)!==arg('--image-digest')||raw.toString()!==r.raw)throw Error('promotion must use exact candidate manifest bytes and expected digest');
  const tag=arg('--image-tag');if(!tag||tag.startsWith('candidate-'))throw Error('version tag required');
  if(r.tags[tag]&&r.tags[tag]!==arg('--image-digest'))throw Error('would overwrite');
  r.tags[tag]=arg('--image-digest');state.events.push({kind:'promote',target,tag,digest:r.tags[tag]});save();
  if(mode==='partial'&&!state.failed&&target==='codex'){state.failed=true;save();process.exit(1);}
  output({image:{imageId:{imageDigest:r.tags[tag]}}});break;}
 default:throw Error('Unexpected AWS call '+a.join(' '));
 }
} else if(name==='docker') {
 if(a[0]==='login'){}else if(a[0]==='buildx'&&a[1]==='build') {
  const t=arg('--target'),r=repo(t),tag=arg('--tag').split(':').pop();
  if(!tag.startsWith('candidate-')||Object.hasOwn(r.tags,tag))throw Error('candidate overwrite or release-tag build forbidden');
  if(!a.includes('--output=type=image,push=true,oci-mediatypes=false')||!a.includes('--provenance=false')||!a.includes('--sbom=false')||arg('--platform')!=='linux/amd64')throw Error('invalid exporter');
  const labels={};for(let i=0;i<a.length;i++)if(a[i]==='--label'){const [key,...value]=a[i+1].split('=');labels[key]=value.join('=');}
  const d='sha256:'+'a'.repeat(64),m={schemaVersion:2,mediaType:'application/vnd.docker.distribution.manifest.v2+json',config:{mediaType:'application/vnd.docker.container.image.v1+json',digest:d,size:123},layers:[{mediaType:'application/vnd.docker.image.rootfs.diff.tar.gzip',digest:d,size:456}]};
  if(mode==='schema')delete m.schemaVersion;
  if(mode==='oci-config')m.config.mediaType='application/vnd.oci.image.config.v1+json';
  if(mode==='oci-layer')m.layers[0].mediaType='application/vnd.oci.image.layer.v1.tar+gzip';
  if(mode==='descriptor')delete m.layers[0].size;
  r.raw=JSON.stringify(m,null,2)+'\\n';r.config={os:'linux',architecture:'amd64',config:{Labels:labels}};
  r.tags[tag]=hash(r.raw);state.events.push({kind:'build',target:t,tag,digest:r.tags[tag]});save();
  if(mode==='interrupted'&&!state.failed){state.failed=true;save();process.exit(1);}
  fs.mkdirSync(require('node:path').dirname(arg('--metadata-file')),{recursive:true});fs.writeFileSync(arg('--metadata-file'),JSON.stringify({'containerimage.digest':r.tags[tag]}));
 }else if(a[0]==='buildx'&&a[1]==='imagetools') {
  const ref=a.at(-1),t=ref.split('/').pop().split('@')[0],r=repo(t);
  if(!Object.values(r.tags).includes(ref.split('@')[1]))throw Error('unknown digest');
  if(a.includes('--raw'))process.stdout.write(r.raw+(mode==='corrupt'?'\\n':''));
  else {const c=structuredClone(r.config);if(mode==='labels')c.config.Labels['org.opencontainers.image.revision']='wrong';if(mode==='platform')c.architecture='arm64';output(c);}
 } else throw Error('Unexpected Docker call '+a.join(' '));
} else throw Error('Unexpected fixture '+name);
save();
`;
  for (const name of ['aws', 'docker', 'timeout']) fs.writeFileSync(`${root}/bin/${name}`, driver, { mode: 0o755 });
  const invoke = () => spawnSync(process.execPath, [path.resolve('scripts/publish-public-release.mjs')], { cwd: root, encoding: 'utf8', timeout: 60000, env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, MAR_ECR_PUBLIC_ALIAS: 'test-alias', TAG: release, GITHUB_SHA: revision } });
  return { root, invoke, read: () => JSON.parse(fs.readFileSync(`${root}/state.json`)) };
}
test('publisher single-build immutable candidates promote exact bytes and reuse all pins on unchanged retry', () => {
  const f = publisherFixture('valid');
  const result = f.invoke(); assert.equal(result.status, 0, result.stderr);
  let state = f.read();
  assert.equal(state.events.filter(e => e.kind === 'build').length, 9);
  assert.equal(state.events.filter(e => e.kind === 'promote').length, 9);
  assert.ok(state.events.filter(e => e.kind === 'build').every(e => e.tag === candidateTag(release, revision)));
  assert.notEqual(candidateTag(release, revision), candidateTag(release, 'd'.repeat(40)));
  const bounds = state.events.filter(e => e.kind === 'bound');
  assert.ok(bounds.filter(e => e.command.join(' ') === 'docker buildx build').every(e => e.seconds === '1800s'));
  assert.ok(bounds.filter(e => e.command.join(' ') !== 'docker buildx build').every(e => e.seconds === '120s'));
  const pins = structuredClone(state.images);
  const retry = f.invoke(); assert.equal(retry.status, 0, retry.stderr);
  state = f.read();
  assert.deepEqual(state.images, pins);
  assert.equal(state.events.filter(e => e.kind === 'build').length, 9);
  assert.equal(state.events.filter(e => e.kind === 'promote').length, 9);
  const images = JSON.parse(fs.readFileSync(`${f.root}/.agent-layer/tmp/release-images/images.json`));
  assert.deepEqual(Object.keys(images), targets);
  for (const target of targets) {
    const record = JSON.parse(fs.readFileSync(`${f.root}/.agent-layer/tmp/release-images/${candidateTag(release, revision)}/${target}.json`));
    assert.equal(record.digest, state.images[target].tags[release]);
    assert.equal(record.revision, revision);
    assert.equal(record.labels['com.multiagentreviewer.target'], target);
  }
});
test('saved candidate records refuse remote tag drift or disappearance without rebuilding or repinning', () => {
  const f = publisherFixture('valid');
  const first = f.invoke(); assert.equal(first.status, 0, first.stderr);
  const state = f.read(), before = state.events.length;
  const recordPath = `${f.root}/.agent-layer/tmp/release-images/${candidateTag(release, revision)}/trusted.json`;
  const saved = fs.readFileSync(recordPath, 'utf8');
  const pins = structuredClone(state.images);
  for (const value of [null, 'sha256:' + 'b'.repeat(64)]) {
    state.images = structuredClone(pins);
    const tags = state.images.trusted.tags;
    if (value === null) delete tags[candidateTag(release, revision)];
    else tags[candidateTag(release, revision)] = value;
    fs.writeFileSync(`${f.root}/state.json`, JSON.stringify(state));
    const retry = f.invoke(); assert.equal(retry.status, 1); assert.match(retry.stderr, /saved candidate pin is missing or changed/);
    assert.equal(f.read().events.slice(before).filter(e => ['build', 'promote'].includes(e.kind)).length, 0);
    assert.equal(fs.readFileSync(recordPath, 'utf8'), saved);
  }
});
test('publisher verifies all candidates and refuses last-target version conflict before ANY promotion', () => {
  const f = publisherFixture('conflict-last'), result = f.invoke();
  assert.equal(result.status, 1); assert.match(result.stderr, /refusing overwrite/);
  assert.equal(f.read().events.filter(e => e.kind === 'build').length, 9);
  assert.equal(f.read().events.filter(e => e.kind === 'promote').length, 0);
});
test('publisher resumes interrupted candidate push and partial promotion without any rebuild or tag move', () => {
  for (const mode of ['interrupted', 'partial']) {
    const f = publisherFixture(mode), first = f.invoke(); assert.equal(first.status, 1, mode);
    const before = f.read(), pins = Object.fromEntries(Object.entries(before.images).map(([t, r]) => [t, { ...r.tags }]));
    const retry = f.invoke(); assert.equal(retry.status, 0, retry.stderr);
    const state = f.read();
    assert.equal(state.events.filter(e => e.kind === 'build').length, 9, mode);
    assert.equal(state.events.filter(e => e.kind === 'promote').length, 9, mode);
    for (const [target, tags] of Object.entries(pins)) for (const [tag, value] of Object.entries(tags)) assert.equal(state.images[target].tags[tag], value);
  }
});
test('publisher rejects corrupt bytes, unsupported descriptors/platform and mismatched source labels before promotion', () => {
  for (const [mode, message] of [['corrupt', /SHA256/], ['schema', /schema2/], ['oci-config', /schema2/], ['oci-layer', /schema2/], ['descriptor', /schema2/], ['labels', /source label mismatch/], ['platform', /linux\/amd64/], ['buildtimeout', /1800s bound/]]) {
    const f = publisherFixture(mode), result = f.invoke();
    assert.equal(result.status, 1, mode); assert.match(result.stderr, message);
    assert.equal(f.read().events.filter(e => e.kind === 'promote').length, 0);
    if (mode === 'labels') {
      const retry = f.invoke(); assert.equal(retry.status, 1); assert.match(retry.stderr, message);
      assert.equal(f.read().events.filter(e => e.kind === 'build').length, 1, 'existing mismatched candidate must never be rebuilt');
    }
  }
});
test('notice removal blocks actual publisher before cloud authentication or any candidate push even with refreshed checksum', () => {
  for (const stage of ['management', 'runtime-deps']) {
    const changed = source.replace(new RegExp(`( AS ${stage}\\n)COPY docs/redistribution /usr/share/doc/mar/third-party\\n`), '$1');
    const f = publisherFixture('valid', changed), result = f.invoke();
    assert.equal(result.status, 1); assert.match(result.stderr, /Notice lineage/);
    assert.deepEqual(f.read().events, []);
  }
});
