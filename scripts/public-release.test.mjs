import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { targets, parseImages, validPublicAlias } from './package-release.mjs';
import { main as lookupQualification } from './find-release-qualification.mjs';
import { validatePublisher, refuseTagConflict, validatePublished, candidateTag, checkBaseInstructions } from './publish-public-release.mjs';
const digest = 'sha256:' + 'a'.repeat(64);
const hash = bytes => 'sha256:' + createHash('sha256').update(bytes).digest('hex');
const source = fs.readFileSync('docker/Dockerfile', 'utf8');
const revision = 'c'.repeat(40), release = 'v1.2.3';
fs.mkdirSync('.agent-layer/tmp', { recursive: true });

const qualificationJobs = ['changes', 'native-cloudstage', 'native-reviewer', 'lifecycle-normalize',
  'go', 'website', 'scripts', 'browser', 'local-integration'];

function qualificationLookupFixture(t) {
  const directory = fs.mkdtempSync('.agent-layer/tmp/release-qualification-test-');
  t.after(() => fs.rmSync(directory, { recursive: true }));
  const env = {
    GH_TOKEN: 'test-token',
    GITHUB_REPOSITORY: 'owner/repo',
    GITHUB_API_URL: 'https://api.github.com',
    GITHUB_SERVER_URL: 'https://github.com',
    GITHUB_OUTPUT: path.join(directory, 'output'),
    RUNNER_TEMP: directory,
  };
  const receipt = path.join(directory, 'qualification-reuse.json');
  const lines = [];
  const tree = execFileSync('git', ['rev-parse', 'HEAD^{tree}'], { encoding: 'utf8' }).trim();
  const head = 'b'.repeat(40);
  const releaseSha = execFileSync('git', ['rev-parse', 'HEAD'], { encoding: 'utf8' }).trim();
  assert.notEqual(head, releaseSha);
  const run = {
    id: 401, run_attempt: 2, head_branch: 'feature/nested', event: 'push', status: 'completed', conclusion: 'success',
    head_sha: head, head_commit: { id: head, tree_id: tree },
  };
  const jobs = (source = run) => qualificationJobs.map((name, i) => ({
    id: 501 + i, run_id: source.id, run_attempt: source.run_attempt, head_sha: source.head_sha,
    name, status: 'completed', conclusion: 'success',
  }));
  return { env, lines, run, receipt, jobs, releaseSha, tree,
    lookup: fetchImpl => lookupQualification({ env, fetchImpl, log: line => lines.push(line) }) };
}

test('release lookup skips a matching scoped push and reuses a later full attempt for the same tree', async t => {
  const f = qualificationLookupFixture(t);
  const scoped = { ...f.run, id: 406, run_attempt: 1 };
  const pages = [];
  const checkedAttempts = [];
  await f.lookup(async (url, request) => {
    assert.equal(url.origin, 'https://api.github.com');
    assert.equal(request.headers.Authorization, 'Bearer test-token');
    if (url.pathname.endsWith('/jobs')) {
      assert.equal(url.search, '?per_page=100');
      checkedAttempts.push(url.pathname);
      const jobs = url.pathname.includes('/406/') ? f.jobs(scoped).map(job =>
        job.name === 'browser' ? { ...job, conclusion: 'skipped' } : job) : f.jobs();
      return Response.json({ total_count: jobs.length, jobs });
    }
    assert.equal(url.pathname, '/repos/owner/repo/actions/workflows/test.yml/runs');
    const page = Number(url.searchParams.get('page'));
    assert.deepEqual(Object.fromEntries(url.searchParams), { event: 'push', status: 'success', per_page: '100', page: String(page) });
    pages.push(page);
    if (page === 1) {
      return Response.json({ workflow_runs: [
        { ...f.run, id: 402, head_commit: { ...f.run.head_commit, tree_id: 'd'.repeat(40) } },
        { ...f.run, id: 403, event: 'pull_request' },
        { ...f.run, id: 404, conclusion: 'failure' },
        { ...f.run, id: 405, status: 'in_progress' },
        scoped,
      ] }, { headers: { Link: '<https://api.github.com/runs?page=2>; rel="next"' } });
    }
    assert.equal(page, 2);
    return Response.json({ workflow_runs: [f.run] });
  });
  assert.deepEqual(pages, [1, 2]);
  assert.deepEqual(checkedAttempts, [
    '/repos/owner/repo/actions/runs/406/attempts/1/jobs',
    '/repos/owner/repo/actions/runs/401/attempts/2/jobs',
  ]);
  const url = 'https://github.com/owner/repo/actions/runs/401';
  assert.equal(fs.readFileSync(f.env.GITHUB_OUTPUT, 'utf8'), `run-id=401\nrun-url=${url}\n`);
  const receipt = JSON.parse(fs.readFileSync(f.receipt, 'utf8'));
  assert.deepEqual(receipt.source, { run_id: 401, run_attempt: 2, run_url: url, head_sha: f.run.head_sha });
  assert.equal(receipt.release_sha, f.releaseSha);
  assert.equal(receipt.tree_sha, f.tree);
  assert.deepEqual(receipt.jobs, f.jobs().map(({ id, name, conclusion }) => ({ id, name, conclusion })));
});

test('release lookup requires all parts and the coverage proof to pass in the matching attempt', async t => {
  const f = qualificationLookupFixture(t);
  const jobs = f.jobs();
  for (const evidence of [
    jobs.map(job => ['changes', 'local-integration'].includes(job.name) ? job : { ...job, conclusion: 'skipped' }),
    jobs.filter(job => job.name !== 'local-integration'),
    jobs.map(job => job.name === 'go' ? { ...job, run_attempt: 1 } : job),
    jobs.map(job => job.name === 'go' ? { ...job, head_sha: f.releaseSha } : job),
    jobs.map(job => job.name === 'go' ? { ...job, status: 'in_progress' } : job),
    [...jobs, jobs[0]],
  ]) {
    await f.lookup(url => url.pathname.endsWith('/jobs')
      ? Response.json({ total_count: evidence.length, jobs: evidence })
      : Response.json({ workflow_runs: [f.run] }));
    assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
    assert.equal(fs.existsSync(f.receipt), false);
  }
  assert.match(f.lines.join('\n'), /No fully qualified Tests push run matched tree .* Running full qualification/);
});

test('release lookup leaves reuse unset for no match or lookup errors', async t => {
  const f = qualificationLookupFixture(t);
  await f.lookup(() => Response.json({ workflow_runs: [
    { ...f.run, head_commit: { id: f.run.head_sha } },
    { ...f.run, head_commit: { ...f.run.head_commit, id: 'c'.repeat(40) } },
  ] }));
  await assert.rejects(f.lookup(() => new Response(null, { status: 403 })), /HTTP 403/);
  await assert.rejects(f.lookup(() => Response.json({ message: 'unexpected structure' })), /Missing Tests runs/);
  for (const response of [
    () => new Response(null, { status: 503 }),
    () => Response.json({ total_count: f.jobs().length + 1, jobs: f.jobs() }),
  ]) {
    await assert.rejects(f.lookup(url => url.pathname.endsWith('/jobs')
      ? response() : Response.json({ workflow_runs: [f.run] })), /Tests jobs.*HTTP 503|Incomplete Tests job list/);
  }
  assert.equal(fs.existsSync(f.env.GITHUB_OUTPUT), false);
  assert.equal(fs.existsSync(f.receipt), false);
});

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
test('public bases retain ordinary notice inheritance and checksum-pinned remaining ADD inputs',()=>{
 checkBaseInstructions(source);
 for(const stage of ['management','runtime-deps']) {
  const changed=source.replace(new RegExp(`( AS ${stage}\\n)COPY docs/redistribution /usr/share/doc/mar/third-party\\n`),'$1');
  assert.notEqual(changed,source);assert.throws(()=>checkBaseInstructions(changed),/Notice lineage/);
 }
 assert.throws(()=>checkBaseInstructions(source+'\nADD https://example.invalid/a /input\n'),/checksum/);
 assert.throws(()=>checkBaseInstructions(source+'\nADD --checksum=sha256:'+'a'.repeat(64)+' https://x.ai/cli/grok-1 /grok\n'),/provider payload/);
});

test('canonical infrastructure has observed immutable repository subject and only exact push repositories', () => {
  const template = JSON.parse(fs.readFileSync('infrastructure/ecr-public-publisher.json', 'utf8'));
  assert.deepEqual(template.Parameters, {
    AccountsTableArn: {
      Type: 'String',
      AllowedPattern: 'arn:aws:dynamodb:us-east-1:555566667777:table/[A-Za-z0-9_.-]+',
      Description: 'Existing website Accounts table, verified before deployment.',
    },
    StarterBucketName: {
      Type: 'String',
      AllowedPattern: '[a-z0-9][a-z0-9-]{1,61}[a-z0-9]',
      Description: 'Existing installation-distribution Downloads bucket; never replace or clear.',
    },
  });
  // A new resource or attached policy expands the reviewed publisher boundary.
  assert.deepEqual(Object.fromEntries(Object.entries(template.Resources).map(([name, resource]) => [name, resource.Type])), {
    ...Object.fromEntries(targets.map((_, i) => [`Repository${i}`, 'AWS::ECR::PublicRepository'])),
    PublisherRole: 'AWS::IAM::Role',
    ReleaseWithdrawalRole: 'AWS::IAM::Role',
    PackageReaderRole: 'AWS::IAM::Role',
    GitHubOIDC: 'AWS::IAM::OIDCProvider',
    ArtifactBucket: 'AWS::S3::Bucket',
    ArtifactOAC: 'AWS::CloudFront::OriginAccessControl',
    ArtifactDistribution: 'AWS::CloudFront::Distribution',
    ArtifactBucketPolicy: 'AWS::S3::BucketPolicy',
  });
  const repos = Object.values(template.Resources).filter(r => r.Type === 'AWS::ECR::PublicRepository');
  assert.deepEqual(repos.map(r => r.Properties.RepositoryName), targets.map(t => `mar/${t}`));
  assert.ok(repos.every(r => r.DeletionPolicy === 'Retain' && r.UpdateReplacePolicy === 'Retain'));
  const role = template.Resources.PublisherRole.Properties, trust = role.AssumeRolePolicyDocument.Statement[0];
  assert.equal(role.MaxSessionDuration, 3600);
  assert.equal(role.AssumeRolePolicyDocument.Statement.length, 1);
  assert.equal(trust.Effect, 'Allow');
  assert.equal(trust.Action, 'sts:AssumeRoleWithWebIdentity');
  assert.deepEqual(role.Policies.map(policy => policy.PolicyName), ['PublishExactRepositories', 'PublishOriginalArtifacts']);
  assert.equal(role.ManagedPolicyArns, undefined);
  const provider = template.Resources.GitHubOIDC;
  assert.equal(provider.Type, 'AWS::IAM::OIDCProvider');
  assert.equal(provider.DeletionPolicy, 'Retain');
  assert.equal(provider.UpdateReplacePolicy, 'Retain');
  assert.deepEqual(provider.Properties, { Url: 'https://token.actions.githubusercontent.com', ClientIdList: ['sts.amazonaws.com'] });
  assert.deepEqual(trust.Principal, { Federated: { Ref: 'GitHubOIDC' } });
  assert.equal(trust.Condition.StringEquals['token.actions.githubusercontent.com:aud'], 'sts.amazonaws.com');
  assert.deepEqual(trust.Condition.StringLike['token.actions.githubusercontent.com:sub'], [
    'repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v*',
  ]);
  const statements = role.Policies[0].PolicyDocument.Statement;
  assert.equal(statements.length, 3);
  assert.deepEqual(statements[0], {
    Effect: 'Allow',
    Action: ['ecr-public:GetAuthorizationToken', 'ecr-public:DescribeRegistries'],
    Resource: '*',
  });
  // ECR Public login must authorize its bearer dependency without caller context.
  assert.deepEqual(statements.filter(s => s.Action === 'sts:GetServiceBearerToken'), [
    { Effect: 'Allow', Action: 'sts:GetServiceBearerToken', Resource: '*' },
  ]);
  const writes = statements.find(s => s.Action.includes('ecr-public:PutImage'));
  assert.deepEqual(writes, {
    Effect: 'Allow',
    Action: [
      'ecr-public:DescribeRepositories', 'ecr-public:DescribeImages',
      'ecr-public:BatchCheckLayerAvailability', 'ecr-public:InitiateLayerUpload',
      'ecr-public:UploadLayerPart', 'ecr-public:CompleteLayerUpload', 'ecr-public:PutImage',
    ],
    Resource: targets.map(t => `arn:aws:ecr-public::555566667777:repository/mar/${t}`),
  });
  assert.doesNotMatch(JSON.stringify(role), /CreateRepository|Delete|SetRepositoryPolicy|job_workflow_ref/);

  assert.deepEqual(template.Resources.ReleaseWithdrawalRole, {
    Type: 'AWS::IAM::Role',
    DeletionPolicy: 'Retain',
    UpdateReplacePolicy: 'Retain',
    Properties: {
      RoleName: 'MarReleaseWithdrawal',
      MaxSessionDuration: 3600,
      AssumeRolePolicyDocument: {
        Version: '2012-10-17',
        Statement: [{
          Effect: 'Allow',
          Principal: { Federated: { Ref: 'GitHubOIDC' } },
          Action: 'sts:AssumeRoleWithWebIdentity',
          Condition: {
            StringEquals: {
              'token.actions.githubusercontent.com:aud': 'sts.amazonaws.com',
              'token.actions.githubusercontent.com:sub': 'repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/heads/main',
            },
          },
        }],
      },
      Policies: [{
        PolicyName: 'WithdrawReservedReleaseCatalog',
        PolicyDocument: {
          Version: '2012-10-17',
          Statement: [{
            Effect: 'Allow',
            Action: ['dynamodb:GetItem', 'dynamodb:PutItem'],
            Resource: { Ref: 'AccountsTableArn' },
            Condition: { 'ForAllValues:StringEquals': { 'dynamodb:LeadingKeys': ['release-catalog'] } },
          }],
        },
      }],
    },
  });
  assert.deepEqual(template.Outputs.AccountsTableArn.Value, { Ref: 'AccountsTableArn' });
  assert.deepEqual(template.Outputs.StarterBucketName.Value, { Ref: 'StarterBucketName' });
  assert.deepEqual(template.Outputs.ReleaseWithdrawalRoleArn.Value, { 'Fn::GetAtt': ['ReleaseWithdrawalRole', 'Arn'] });
});

test('package reader trusts only the immutable environment subject and grants read-only base and release artifact access', () => {
  const template = JSON.parse(fs.readFileSync('infrastructure/ecr-public-publisher.json', 'utf8'));
  const subject = 'repo:conn-castle@256624241/multi-agent-reviewer@1355324347:environment:release-package-reader';
  assert.deepEqual(template.Resources.PackageReaderRole, {
    Type: 'AWS::IAM::Role',
    Properties: {
      RoleName: 'MarECRPublicReader', MaxSessionDuration: 3600,
      AssumeRolePolicyDocument: { Version: '2012-10-17', Statement: [{
        Effect: 'Allow', Principal: { Federated: { Ref: 'GitHubOIDC' } }, Action: 'sts:AssumeRoleWithWebIdentity',
        Condition: { StringEquals: {
          'token.actions.githubusercontent.com:aud': 'sts.amazonaws.com',
          'token.actions.githubusercontent.com:sub': subject,
        } },
      }] },
      Policies: [{ PolicyName: 'ReadPublicBases', PolicyDocument: { Version: '2012-10-17', Statement: [
        { Effect: 'Allow', Action: ['ecr-public:GetAuthorizationToken', 'sts:GetServiceBearerToken'], Resource: '*' },
        { Effect: 'Allow', Action: 'cloudformation:DescribeStacks', Resource: 'arn:aws:cloudformation:us-east-1:555566667777:stack/mar-ecr-public-publisher/*' },
        { Effect: 'Allow', Action: 's3:GetObject', Resource: { 'Fn::Sub': '${ArtifactBucket.Arn}/releases/*' } },
        { Effect: 'Allow', Action: 's3:ListBucket', Resource: { 'Fn::GetAtt': ['ArtifactBucket', 'Arn'] } },
      ] } }],
    },
  });
  assert.doesNotMatch(JSON.stringify(template.Resources.PackageReaderRole), /PutObject|Delete|PutImage|qualification|AccountsTableArn|StarterBucketName/);
  assert.deepEqual(template.Outputs.PackageReaderRoleArn.Value, { 'Fn::GetAtt': ['PackageReaderRole', 'Arn'] });
  const publisherSub = template.Resources.PublisherRole.Properties.AssumeRolePolicyDocument.Statement[0].Condition.StringLike['token.actions.githubusercontent.com:sub'];
  const publisherSubjects = Array.isArray(publisherSub) ? publisherSub : [publisherSub];
  assert.equal(publisherSubjects.length, 1);
  const pattern = new RegExp('^' + publisherSubjects[0].replace(/[.+?^${}()|[\]\\]/g, '\\$&').replaceAll('*', '.*') + '$');
  assert.equal(pattern.test(subject), false, 'environment reader can assume publisher');
  assert.equal(pattern.test(template.Resources.ReleaseWithdrawalRole.Properties.AssumeRolePolicyDocument.Statement[0].Condition.StringEquals['token.actions.githubusercontent.com:sub']), false, 'main branch withdrawal role can assume publisher');
  assert.equal(pattern.test('repo:conn-castle@256624241/multi-agent-reviewer@1355324347:ref:refs/tags/v1.2.3'), true);
});

test('read-only publisher probe retains complete actual-role inventories and rejects unknown identity or incomplete reads', () => {
  const entry = path.resolve('scripts/publish-public-release.mjs');
  for (const mode of ['empty', 'existing', 'wrong-account', 'wrong-role', 'missing-outputs', 'missing-list', 'incomplete', 'api-error']) {
    const root = fs.mkdtempSync(path.resolve('.agent-layer/tmp/publisher-probe-'));
    fs.mkdirSync(`${root}/bin`);
    fs.writeFileSync(`${root}/bin/aws`, `#!${process.execPath}
const fs = require('node:fs');
const args = process.argv.slice(2), mode = process.env.PROBE_TEST_MODE;
fs.appendFileSync('calls.jsonl', JSON.stringify(args) + '\\n');
if (args[0] === '--version') { console.log('aws-cli/fixture'); process.exit(0); }
if (args[0] === 'sts') {
  console.log(JSON.stringify({Account:mode === 'wrong-account' ? '333344445555' : '555566667777', Arn:mode === 'wrong-role' ? 'arn:aws:sts::555566667777:assumed-role/AdministratorAccess/session' : 'arn:aws:sts::555566667777:assumed-role/MarECRPublicPublisher/mar-release-123'}));
} else if (args[0] === 'cloudformation') {
  console.log(JSON.stringify({Stacks:[{StackName:'mar-ecr-public-publisher',StackId:'arn:aws:cloudformation:us-east-1:555566667777:stack/mar-ecr-public-publisher/fixture-123',StackStatus:'UPDATE_COMPLETE',Outputs:mode==='missing-outputs'?[]:[{OutputKey:'ArtifactBucketName',OutputValue:'fixture-artifact-bucket'},{OutputKey:'ArtifactDistributionDomainName',OutputValue:'d123fixture.cloudfront.net'},{OutputKey:'ArtifactDistributionId',OutputValue:'E123FIXTURE'}]}]}));
} else if (args[0] === 'ecr-public' && args[1] === 'describe-images') {
  if (mode === 'api-error') { console.error('AccessDeniedException'); process.exit(254); }
  console.log(JSON.stringify(mode === 'missing-list' ? {} : {imageDetails:mode === 'existing' ? [{imageDigest:'${digest}'}] : [], ...(mode === 'incomplete' ? {nextToken:'unconsumed-page'} : {})}));
} else { console.error('Unexpected or mutating command'); process.exit(90); }
`, { mode: 0o755 });
    const result = spawnSync(process.execPath, [entry, '--probe'], { cwd: root, encoding: 'utf8', timeout: 15000, env: { ...process.env, PATH: `${root}/bin:${process.env.PATH}`, PROBE_TEST_MODE: mode, GITHUB_REF: 'refs/tags/v1.2.3', GITHUB_SHA: revision, GITHUB_RUN_ID: '123', GITHUB_RUN_ATTEMPT: '1' } });
    const directory = `${root}/.agent-layer/tmp/release-images/publisher-inventory`;
    const calls = fs.readFileSync(`${root}/calls.jsonl`, 'utf8').trim().split('\n').map(JSON.parse);
    assert.ok(calls.every(args => args[0] === '--version' || args[0] === 'sts' || args[0] === 'cloudformation' && args[1] === 'describe-stacks' || args[0] === 'ecr-public' && args[1] === 'describe-images'));
    if (mode === 'empty' || mode === 'existing') {
      assert.equal(result.status, 0, result.stderr);
      const context = JSON.parse(fs.readFileSync(`${directory}/context.json`));
      assert.equal(context.ref, 'refs/tags/v1.2.3');
      assert.equal(context.sha, revision);
      assert.deepEqual(context.inventories, targets.map(target => ({ target, count: mode === 'existing' ? 1 : 0 })));
      assert.equal(fs.readFileSync(`${directory}/aws-version.txt`, 'utf8'), 'aws-cli/fixture\n');
      for (const target of targets) assert.ok(Array.isArray(JSON.parse(fs.readFileSync(`${directory}/${target}.json`)).imageDetails));
      const inventories = calls.filter(args => args[0] === 'ecr-public');
      assert.equal(inventories.length, targets.length);
      assert.ok(inventories.every(args => !args.includes('--image-ids') && !args.includes('--no-paginate') && !args.includes('--max-items')));
    } else {
      assert.equal(result.status, 1, `${mode}: ${result.stderr}`);
      assert.equal(fs.existsSync(`${directory}/context.json`), false);
      if (mode.startsWith('wrong-')) assert.equal(calls.filter(args => args[0] === 'ecr-public').length, 0);
      if (mode === 'missing-outputs') assert.equal(calls.filter(args => args[0] === 'ecr-public').length, 0);
    }
  }
});

// Isolated real publisher entry point with fake AWS/Docker executables. State
// survives invocations so tests observe interrupted pushes and promotion retries.
function publisherFixture(mode, { dockerfile = source, readback } = {}) {
  const root = fs.mkdtempSync(path.resolve('.agent-layer/tmp/issue98-publisher-cli-'));
  for (const dir of ['bin', 'docker', 'config']) fs.mkdirSync(`${root}/${dir}`, { recursive: true });
  fs.writeFileSync(`${root}/docker/Dockerfile`, dockerfile);
  fs.writeFileSync(`${root}/state.json`, JSON.stringify({ events: [], images: {}, mode, failed: false, readback }));
  const driver = `#!/usr/bin/env node
const fs=require('node:fs'),crypto=require('node:crypto'),{spawnSync}=require('node:child_process');
const a=process.argv.slice(2), name=require('node:path').basename(process.argv[1]);
const file='state.json', state=JSON.parse(fs.readFileSync(file)), mode=state.mode;
const save=()=>fs.writeFileSync(file,JSON.stringify(state)), output=x=>process.stdout.write(JSON.stringify(x));
const arg=k=>a[a.indexOf(k)+1], hash=x=>'sha256:'+crypto.createHash('sha256').update(x).digest('hex');
if(name==='timeout') {
 state.events.push({kind:'bound',seconds:a[2],command:a.slice(3,6)});save();
 if(mode==='buildtimeout'&&a[3]==='docker'&&a[5]==='build')process.exit(124);
 if(a[3]==='sleep')process.exit(0);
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
  const tags={...r.tags};
  const readback=state.readback;
  if(readback?.target===target) {
   const written=state.events.find(e=>e.kind===readback.after&&e.target===target);
   if(written) {
    const listed=readback.digests.length>1?readback.digests.shift():readback.digests[0];
    if(listed===null)delete tags[written.tag];
    else if(listed!=='written')tags[written.tag]=listed;
    state.events.push({kind:'readback',target,digest:tags[written.tag]??null});
   }
  }
  output({imageDetails:Object.entries(tags).map(([tag,digest])=>({imageTags:[tag],imageDigest:digest}))});break;}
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
  if(!arg('--tag').startsWith('mar-publication-candidate-'))throw Error('owned local base required');
  if(!a.includes('--load')||!a.includes('--provenance=false')||!a.includes('--sbom=false')||arg('--platform')!=='linux/amd64')throw Error('invalid exporter');
  const labels={};for(let i=0;i<a.length;i++)if(a[i]==='--label'){const [key,...value]=a[i+1].split('=');labels[key]=value.join('=');}
  const d='sha256:'+'a'.repeat(64),m={schemaVersion:2,mediaType:'application/vnd.docker.distribution.manifest.v2+json',config:{mediaType:'application/vnd.docker.container.image.v1+json',digest:d,size:123},layers:[{mediaType:'application/vnd.docker.image.rootfs.diff.tar.gzip',digest:d,size:456}]};
  if(mode==='schema')delete m.schemaVersion;
  if(mode==='oci-config')m.config.mediaType='application/vnd.oci.image.config.v1+json';
  if(mode==='oci-layer')m.layers[0].mediaType='application/vnd.oci.image.layer.v1.tar+gzip';
  if(mode==='descriptor')delete m.layers[0].size;
  r.raw=JSON.stringify(m,null,2)+'\\n';r.config={os:'linux',architecture:'amd64',config:{Labels:labels}};
  save();
 }else if(a[0]==='buildx'&&a[1]==='imagetools') {
  const ref=a.at(-1),t=ref.split('/').pop().split('@')[0],r=repo(t);
  if(!Object.values(r.tags).includes(ref.split('@')[1]))throw Error('unknown digest');
  if(a.includes('--raw'))process.stdout.write(r.raw+(mode==='corrupt'?'\\n':''));
  else {const c=structuredClone(r.config);if(mode==='labels')c.config.Labels['org.opencontainers.image.revision']='wrong';if(mode==='platform')c.architecture='arm64';output(c);}
 } else throw Error('Unexpected Docker call '+a.join(' '));
 } else if(name==='go') {
 const worker=arg('-o');fs.mkdirSync(require('node:path').dirname(worker),{recursive:true});fs.copyFileSync(__filename,worker);fs.chmodSync(worker,0o755);
} else if(name==='worker') {
 if(a[0]!=='internal-native'||a[1]!=='publish-base')throw Error('expected scanner and same-image transport');
 const t=arg('--base').split(':').pop(),r=repo(t),tag=arg('--destination').split(':').pop();
 if(Object.hasOwn(r.tags,tag))throw Error('candidate overwrite');
 r.tags[tag]=hash(r.raw);state.events.push({kind:'build',target:t,tag,digest:r.tags[tag]});save();
 if(mode==='interrupted'&&!state.failed){state.failed=true;save();process.exit(1);}
 fs.writeFileSync(arg('--out'),JSON.stringify({manifest:r.tags[tag]}));
} else throw Error('Unexpected fixture '+name);
save();
`;
  for (const name of ['aws', 'docker', 'timeout', 'go']) fs.writeFileSync(`${root}/bin/${name}`, driver, { mode: 0o755 });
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
  assert.ok(bounds.filter(e => e.command[0] === 'aws' || e.command.join(' ').startsWith('docker login') || e.command.join(' ').startsWith('docker buildx imagetools')).every(e => e.seconds === '120s'));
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
test('publisher succeeds when the promoted release tag appears after several listings', () => {
  const target = targets[0];
  const f = publisherFixture('valid', { readback: { target, after: 'promote', digests: [null, null, 'written'] } });
  const result = f.invoke();
  assert.equal(result.status, 0, result.stderr);
  const state = f.read();
  assert.deepEqual(state.events.filter(e => e.kind === 'readback').map(e => e.digest), [null, null, state.images[target].tags[release]]);
  assert.deepEqual(state.events.filter(e => e.kind === 'promote').map(e => e.target), targets);
});
test('publisher stops promotion when the written release tag never appears', () => {
  const target = targets[0];
  const f = publisherFixture('valid', { readback: { target, after: 'promote', digests: [null] } });
  const result = f.invoke();
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, /promoted release tag .* was not visible after 13 reads/);
  const { events } = f.read();
  assert.equal(events.filter(e => e.kind === 'readback').length, 13);
  assert.deepEqual(events.filter(e => e.kind === 'promote').map(e => e.target), [target]);
  assert.equal(fs.existsSync(`${f.root}/.agent-layer/tmp/release-images/images.json`), false);
});
test('publisher stops immediately when a promoted release tag appears with a different digest', () => {
  const target = targets[0];
  const f = publisherFixture('valid', { readback: { target, after: 'promote', digests: [null, digest] } });
  const result = f.invoke();
  assert.equal(result.status, 1, result.stderr);
  assert.equal(result.stderr.trim(), `${target}: promoted release tag differs from verified candidate`);
  const { events } = f.read();
  assert.deepEqual(events.filter(e => e.kind === 'readback').map(e => e.digest), [null, digest]);
  assert.deepEqual(events.filter(e => e.kind === 'promote').map(e => e.target), [target]);
});
test('publisher verifies candidates and promotes when a pushed candidate tag appears late', () => {
  const target = targets[0];
  const f = publisherFixture('valid', { readback: { target, after: 'build', digests: [null, null, 'written'] } });
  const result = f.invoke();
  assert.equal(result.status, 0, result.stderr);
  const { events } = f.read();
  const listed = events.filter(e => e.kind === 'readback').map(e => e.digest);
  assert.deepEqual(listed.slice(0, 3), [null, null, events.find(e => e.kind === 'build').digest]);
  assert.deepEqual(events.filter(e => e.kind === 'build').map(e => e.target), targets);
  assert.deepEqual(events.filter(e => e.kind === 'promote').map(e => e.target), targets);
});
test('publisher preserves candidate push metadata and stops when the candidate tag never appears', () => {
  const target = targets[0];
  const f = publisherFixture('valid', { readback: { target, after: 'build', digests: [null] } });
  const result = f.invoke();
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, /candidate tag .* was not visible after 13 reads; preserve state and investigate/);
  const { events } = f.read();
  const candidate = candidateTag(release, revision);
  assert.deepEqual(events.filter(e => e.kind === 'build').map(e => e.target), [target]);
  assert.equal(events.filter(e => e.kind === 'promote').length, 0);
  const metadata = JSON.parse(fs.readFileSync(`${f.root}/.agent-layer/tmp/release-images/${candidate}/${target}.build.json`));
  assert.equal(metadata.manifest, events.find(e => e.kind === 'build').digest);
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
    const f = publisherFixture('valid', { dockerfile: changed }), result = f.invoke();
    assert.equal(result.status, 1); assert.match(result.stderr, /Notice lineage/);
    assert.deepEqual(f.read().events, []);
  }
});
