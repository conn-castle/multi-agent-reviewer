// Official ECR Public publisher. No repository creation, policy changes or deletes.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createHash } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { isDeepStrictEqual } from 'node:util';
import { targets, validPublicAlias } from './package-release.mjs';
import { validateArtifactDestination, stackName, vendorAccount } from './publish-public-artifacts.mjs';

const source = 'https://github.com/conn-castle/multi-agent-reviewer';
const dockerManifest = 'application/vnd.docker.distribution.manifest.v2+json';
// A registry listing can lag the publisher's own tag write: read again every
// five seconds, 13 reads in all, before reporting the tag as not visible.
const tagReadbackReads = 13;
const tagReadbackIntervalSeconds = 5;
const releaseImagesRoot = env => path.resolve(env.MAR_RELEASE_IMAGES_DIR || path.join(env.RUNNER_TEMP || os.tmpdir(), 'release-images'));
const sha256 = bytes => 'sha256:' + createHash('sha256').update(bytes).digest('hex');
const isDigest = digest => typeof digest === 'string' && digest.length === 71 && /^sha256:[a-f0-9]{64}$/.test(digest);
function run(command, args, { seconds = 120, ...options } = {}) {
  try {
    return execFileSync('timeout', ['-k', '30s', `${seconds}s`, command, ...args], { encoding: 'utf8', timeout: (seconds + 35) * 1000, maxBuffer: 8 << 20, ...options });
  } catch (error) {
    if (error.status === 124 || error.status === 137 || error.code === 'ETIMEDOUT') throw new Error(`${command} ${args.slice(0, 2).join(' ')} exceeded its ${seconds}s bound; preserve candidate records and retry the same release/revision`, { cause: error });
    throw error;
  }
}
function aws(args, receipt) {
  const raw = run('aws', [...args, '--region', 'us-east-1', '--output', 'json', '--no-cli-pager']);
  if (receipt) fs.writeFileSync(receipt, raw);
  return JSON.parse(raw);
}
// Read-only qualification under the actual OIDC role, before any image build or
// push. Keep raw CLI observations, including empty inventories, for review.
export function recordPublisherInventory(env = process.env) {
  const account = vendorAccount(env);
  if (!/^refs\/tags\/v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/.test(env.GITHUB_REF ?? '') || !/^[a-f0-9]{40}$/.test(env.GITHUB_SHA ?? '') || !/^\d+$/.test(env.GITHUB_RUN_ID ?? '') || !/^\d+$/.test(env.GITHUB_RUN_ATTEMPT ?? '')) throw new Error('Inventory probe requires the exact tagged workflow revision and run identity');
  const directory = path.join(releaseImagesRoot(env), 'publisher-inventory');
  fs.mkdirSync(directory, { recursive: true });
  const version = run('aws', ['--version']);
  if (!version.trim()) throw new Error('AWS CLI version output is unavailable');
  fs.writeFileSync(`${directory}/aws-version.txt`, version);
  const identity = aws(['sts', 'get-caller-identity'], `${directory}/identity.json`);
  if (identity.Account !== account || identity.Arn !== `arn:aws:sts::${account}:assumed-role/MarECRPublicPublisher/mar-release-${env.GITHUB_RUN_ID}`) throw new Error('Inventory probe requires the intended vendor OIDC publisher identity');
  validateArtifactDestination(aws(['cloudformation', 'describe-stacks', '--stack-name', stackName], `${directory}/artifact-stack.json`), account);
  const inventories = [];
  for (const target of targets) {
    const inventory = aws(['ecr-public', 'describe-images', '--registry-id', account, '--repository-name', `mar/${target}`], `${directory}/${target}.json`);
    if (!Array.isArray(inventory.imageDetails) || inventory.nextToken || inventory.NextToken) throw new Error(`${target}: incomplete or malformed inventory; publication refused`);
    inventories.push({ target, count: inventory.imageDetails.length });
  }
  fs.writeFileSync(`${directory}/context.json`, JSON.stringify({ ref: env.GITHUB_REF, sha: env.GITHUB_SHA, run_id: env.GITHUB_RUN_ID, run_attempt: env.GITHUB_RUN_ATTEMPT, pagination: 'AWS CLI automatic pagination; no item limit or image-ID filter', inventories }) + '\n');
}
export function validatePublisher(identity, registries, repositories, alias, account) {
  if (!validPublicAlias(alias) || identity.Account !== account) throw new Error('Publisher requires the configured AWS account and actual public alias');
  if (!registries.registries?.some(r => r.registryId === account && r.aliases?.some(a => a.name === alias && a.status === 'ACTIVE'))) throw new Error('Configured ECR Public alias is not ACTIVE in the exact publisher account; do not guess an alias');
  for (const target of targets) {
    const repo = repositories.repositories?.find(r => r.repositoryName === `mar/${target}`);
    if (repo?.registryId !== account || repo.repositoryUri !== `public.ecr.aws/${alias}/mar/${target}` || repo.repositoryArn !== `arn:aws:ecr-public::${account}:repository/mar/${target}`) throw new Error(`Preexisting public repository identity mismatch: mar/${target}`);
  }
}
export function validatePublished(raw, digest) {
  if (!Buffer.isBuffer(raw) || !isDigest(digest) || sha256(raw) !== digest) throw new Error('Published raw manifest SHA256 differs from pinned digest');
  const manifest = JSON.parse(raw.toString('utf8'));
  const descriptor = (value, mediaType) => value && value.mediaType === mediaType && isDigest(value.digest) && Number.isSafeInteger(value.size) && value.size > 0;
  if (manifest?.schemaVersion !== 2 || manifest.mediaType !== dockerManifest || !descriptor(manifest.config, 'application/vnd.docker.container.image.v1+json') || !Array.isArray(manifest.layers) || !manifest.layers.every(layer => descriptor(layer, 'application/vnd.docker.image.rootfs.diff.tar.gzip'))) throw new Error('Published image must be a Docker v2 schema2 single-platform manifest with valid Docker config/layer descriptors');
}
function tagDigest(account, target, tag) {
  // DescribeImages is paginated by AWS CLI; errors never mean absence.
  const result = aws(['ecr-public', 'describe-images', '--registry-id', account, '--repository-name', `mar/${target}`]);
  if (!Array.isArray(result.imageDetails)) throw new Error(`${target}: registry image inventory is invalid; refusing to infer tag absence`);
  const matching = result.imageDetails.filter(image => image.imageTags?.includes(tag));
  if (matching.length > 1 || (matching.length === 1 && !isDigest(matching[0].imageDigest))) throw new Error(`${target}: registry tag identity is invalid`);
  return matching[0]?.imageDigest ?? null;
}
function waitForWrittenTag(account, target, tag) {
  for (let read = 1; ; read++) {
    const digest = tagDigest(account, target, tag);
    if (digest !== null || read === tagReadbackReads) return digest;
    run('sleep', [String(tagReadbackIntervalSeconds)], { seconds: tagReadbackIntervalSeconds + 5 });
  }
}
export function refuseTagConflict(existing, wanted, target) {
  if (existing && existing !== wanted) throw new Error(`${target}: public release tag already names a different digest; refusing overwrite`);
}
export function candidateTag(tag, revision) {
  return 'candidate-' + createHash('sha256').update(JSON.stringify([tag, revision])).digest('hex');
}
function labelsFor(target, tag, revision) {
  return { 'org.opencontainers.image.source': source, 'org.opencontainers.image.revision': revision, 'org.opencontainers.image.version': tag, 'com.multiagentreviewer.target': target };
}
function verifyImage(alias, target, digest, labels) {
  const ref = `public.ecr.aws/${alias}/mar/${target}@${digest}`;
  // buildx prints original raw bytes without adding a newline. Never trim them.
  const raw = run('docker', ['buildx', 'imagetools', 'inspect', '--raw', ref], { encoding: null });
  validatePublished(raw, digest);
  const config = JSON.parse(run('docker', ['buildx', 'imagetools', 'inspect', '--format', '{{json .Image}}', ref]));
  if (config.os !== 'linux' || config.architecture !== 'amd64') throw new Error(`${target}: published platform must be linux/amd64`);
  for (const [key, value] of Object.entries(labels)) if (config.config?.Labels?.[key] !== value) throw new Error(`${target}: candidate source label mismatch: ${key}; preserve the candidate and investigate`);
  return raw;
}
const stageForTarget = target => ['codex', 'claude', 'antigravity', 'grok', 'muse'].includes(target) ? 'runtime-base' : target;
// Mechanical source checks complement the exact image layer scan; ordinary
// notices remain inherited by every shipped target, with no clearance ledger.
export function checkBaseInstructions(text) {
 const stages=new Map();let current;
 const logical=text.replace(/\\\n/g,' ').split('\n');
 for(const raw of logical) {
  const line=raw.trim();if(!line || line.startsWith('#'))continue;
  const from=line.match(/^FROM (?:--platform=\S+ )?(\S+) AS (\S+)$/i);
  if(from){current={notice:stages.get(from[1])?.notice??false};stages.set(from[2],current);continue;}
  if(line==='COPY docs/redistribution /usr/share/doc/mar/third-party')current.notice=true;
  if(/^ADD /.test(line) && !/^ADD --checksum=sha256:[a-f0-9]{64}\s/.test(line))throw Error('ADD requires an exact checksum');
  if(/^(?:ADD|RUN) /.test(line) && /(?:codex|claude-code-releases|antigravity-public|x.ai\/cli|lookaside.facebook.com)/.test(line))throw Error('Public bases must not acquire provider payloads');
 }
 for(const target of targets)if(!stages.get(stageForTarget(target))?.notice)throw Error('Notice lineage: '+target+' must receive ordinary third-party notices');
}

export function main(env = process.env) {
  const account = vendorAccount(env);
 checkBaseInstructions(fs.readFileSync("docker/Dockerfile","utf8"));
  const alias = env.MAR_ECR_PUBLIC_ALIAS, tag = env.TAG, revision = env.GITHUB_SHA;
  if (typeof tag !== 'string' || tag !== tag.trim() || !/^v\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$/.test(tag ?? '')) throw new Error('TAG must be a release version');
  if (typeof revision !== 'string' || revision.length !== 40 || !/^[a-f0-9]{40}$/.test(revision)) throw new Error('GITHUB_SHA must identify the exact 40-character source revision');
  validatePublisher(aws(['sts', 'get-caller-identity']), aws(['ecr-public', 'describe-registries']), aws(['ecr-public', 'describe-repositories', '--registry-id', account, '--repository-names', ...targets.map(t => `mar/${t}`)]), alias, account);
  const password = run('aws', ['ecr-public', 'get-login-password', '--region', 'us-east-1'], { stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  if (!password) throw new Error('ECR Public returned no login password');
  run('docker', ['login', 'public.ecr.aws', '--username', 'AWS', '--password-stdin'], { input: password, stdio: ['pipe', 'ignore', 'pipe'] });
  const candidate = candidateTag(tag, revision);
  const imagesRoot = releaseImagesRoot(env);
  const out = path.join(imagesRoot, candidate);
  fs.mkdirSync(out, { recursive: true });
  const worker=`${out}/worker`;
  if(!fs.existsSync(worker))run('go',['build','-trimpath','-buildvcs=false','-o',worker,'./cmd/browser-install'],{seconds:240,stdio:'inherit',env:{...process.env,CGO_ENABLED:'0',GOOS:'linux',GOARCH:'amd64'}});
  const digests = {};
  for (const target of targets) {
    const labels = labelsFor(target, tag, revision);
    const recordFile = `${out}/${target}.json`;
    const recordExists = fs.existsSync(recordFile);
    const saved = recordExists ? JSON.parse(fs.readFileSync(recordFile)) : null;
    if (recordExists && (!saved || !isDigest(saved.digest) || !isDeepStrictEqual(saved, { target, candidate, digest: saved.digest, release: tag, revision, source, labels }))) throw new Error(`${target}: saved candidate provenance differs; preserve records and investigate`);
    let digest = tagDigest(account, target, candidate);
    if (saved && digest !== saved.digest) throw new Error(`${target}: saved candidate pin is missing or changed in the registry; refusing rebuild or repin`);
    if (!digest) {
      const local=`mar-publication-${candidate}:${target}`;
      run('docker',['buildx','build','--platform','linux/amd64','--provenance=false','--sbom=false','--target',stageForTarget(target),'--file','docker/Dockerfile','--tag',local,...Object.entries(labels).flatMap(([key,value])=>['--label',`${key}=${value}`]),'--load','.'],{seconds:1800,stdio:'inherit'});
      run(worker,['internal-native','publish-base','--base',local,'--destination',`public.ecr.aws/${alias}/mar/${target}:${candidate}`,'--out',`${out}/${target}.build.json`],{seconds:1800,stdio:'inherit'});
      const built=JSON.parse(fs.readFileSync(`${out}/${target}.build.json`)).manifest;
      const mismatch = `${target}: candidate push digest differs from build metadata; preserve state and investigate`;
      if (!isDigest(built)) throw new Error(mismatch);
      digest = waitForWrittenTag(account, target, candidate);
      if (digest === null) throw new Error(`${target}: candidate tag ${candidate} was not visible after ${tagReadbackReads} reads; preserve state and investigate`);
      if (built !== digest) throw new Error(mismatch);
    }
    const raw = verifyImage(alias, target, digest, labels);
    fs.writeFileSync(`${out}/${target}.manifest.json`, raw);
    fs.writeFileSync(recordFile, JSON.stringify({ target, candidate, digest, release: tag, revision, source, labels }));
    digests[target] = digest;
  }
  // ALL candidates are verified, then ALL version tags checked before promotion.
  for (const target of targets) refuseTagConflict(tagDigest(account, target, tag), digests[target], target);
  for (const target of targets) {
    const current = tagDigest(account, target, tag);
    refuseTagConflict(current, digests[target], target);
    let confirmed = current;
    if (!current) {
      aws(['ecr-public', 'put-image', '--registry-id', account, '--repository-name', `mar/${target}`, '--image-manifest', `file://${out}/${target}.manifest.json`, '--image-digest', digests[target], '--image-tag', tag]);
      confirmed = waitForWrittenTag(account, target, tag);
      if (confirmed === null) throw new Error(`${target}: promoted release tag ${tag} was not visible after ${tagReadbackReads} reads`);
    }
    if (confirmed !== digests[target]) throw new Error(`${target}: promoted release tag differs from verified candidate`);
    verifyImage(alias, target, digests[target], labelsFor(target, tag, revision));
  }
  fs.writeFileSync(path.join(imagesRoot, 'images.json'), JSON.stringify(Object.fromEntries(targets.map(target => [target, `public.ecr.aws/${alias}/mar/${target}@${digests[target]}`]))));
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const args = process.argv.slice(2);
    if (args.length === 1 && args[0] === '--probe') recordPublisherInventory();
    else if (args.length === 0) main();
    else throw new Error('Usage: node scripts/publish-public-release.mjs [--probe]');
  } catch (e) { console.error(e.message); process.exitCode = 1; }
}
