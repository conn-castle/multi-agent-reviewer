// No public push may precede clearance of the complete, exact build input set.
import fs from 'node:fs';
import { createHash } from 'node:crypto';
import { pathToFileURL } from 'node:url';
import { targets } from './package-release.mjs';

export function buildPins(dockerfile) {
  const pins = [];
  let stage = '';
  for (const instruction of dockerfile.replace(/\\\n\s*/g, ' ').split('\n')) {
    if (instruction.startsWith('FROM ')) stage = instruction.match(/ AS (\S+)$/)?.[1] ?? '';
    if (instruction.startsWith('ADD ')) {
      const checksum = instruction.match(/--checksum=sha256:([a-f0-9]{64})\b/)?.[1];
      const url = instruction.match(/https:\/\/\S+/)?.[0];
      if (!checksum || !url) throw new Error(`Unpinned ADD in ${stage}: explicit URL/checksum audit required`);
      pins.push({ stage, url, sha256: checksum });
    }
  }
  if (!pins.length) throw new Error('No binary pins found; build-input audit required');
  return pins;
}
// Deliberately limited to the named stages and instructions in this Dockerfile.
// Unknown stage syntax fails closed instead of guessing notice inheritance.
export function checkNoticeLineage(dockerfile) {
  const stages = new Map();
  let stage;
  for (const raw of dockerfile.replace(/\\\n\s*/g, ' ').split('\n')) {
    const line = raw.trim();
    if (!line || line.startsWith('#')) continue;
    const instruction = line.split(/\s/)[0];
    if (instruction === 'FROM') {
      const match = line.match(/^FROM (?:--platform=linux\/amd64 )?(\S+) AS ([a-z][a-z0-9-]*)$/);
      if (!match || stages.has(match[2])) throw new Error('Notice lineage: unsupported or duplicate FROM stage');
      const [, parent, name] = match;
      if (parent !== 'scratch' && !stages.has(parent) && !/[/:]/.test(parent)) throw new Error(`Notice lineage: unknown parent stage ${parent}`);
      stage = { notices: stages.get(parent)?.notices ?? false };
      stages.set(name, stage);
    } else {
      if (!stage || !['COPY', 'ADD', 'RUN', 'ENV', 'WORKDIR', 'CMD', 'ENTRYPOINT'].includes(instruction)) throw new Error(`Notice lineage: unsupported instruction ${instruction}`);
      if (instruction === 'COPY' || instruction === 'ADD') {
        const from = line.match(/--from=(\S+)/)?.[1];
        if (from && !stages.has(from)) throw new Error(`Notice lineage: unknown COPY stage ${from}`);
        if (line === 'COPY docs/redistribution /usr/share/doc/mar/third-party') stage.notices = true;
        else if (line.includes('docs/redistribution') || line.includes('/usr/share/doc')) throw new Error('Notice lineage: unsupported notice COPY/ADD; use the explicit notice directory COPY');
      }
    }
  }
  for (const target of targets) if (!stages.get(target)?.notices) throw new Error(`Notice lineage: ${target} must receive docs/redistribution at /usr/share/doc/mar/third-party through COPY or FROM inheritance`);
}
export function sourceDependencies(goMod, goSum) {
  return {
    go_mod_sha256: createHash('sha256').update(goMod).digest('hex'),
    go_sum_sha256: createHash('sha256').update(goSum).digest('hex'),
    modules: [...new Set(goSum.trim().split('\n').map(line => line.split(/\s+/).slice(0, 2).join(' ').replace(/\/go\.mod$/, '')))].sort().map(pin => {
      const [module, version] = pin.split(' ');
      if (!module || !version) throw new Error('Invalid go.sum source dependency inventory');
      return { module, version };
    }),
  };
}
function validNotices(notices, root) {
  return Array.isArray(notices) && notices.length > 0 && notices.every(p => {
    if (typeof p !== 'string' || !p.startsWith('docs/redistribution/') || p.includes('..') || p === 'docs/redistribution/README.md') return false;
    try {
      const file = `${root}/${p}`;
      const stat = fs.lstatSync(file);
      // Symlinks, directories, empty files and the audit placeholder are not notices.
      const directory = fs.realpathSync(root) + '/docs/redistribution/';
      const resolved = fs.realpathSync(file);
      return stat.isFile() && stat.size > 0 && resolved.startsWith(directory) && resolved !== directory + 'README.md';
    } catch { return false; }
  });
}
function validAudit(audit, root) {
  return audit?.status === 'cleared' && typeof audit.evidence === 'string' && audit.evidence.trim().length > 0 && validNotices(audit.notices, root);
}
export function checkRedistribution(dockerfile, clearance, root = process.cwd()) {
  const sha = createHash('sha256').update(dockerfile).digest('hex');
  const errors = [];
  checkNoticeLineage(dockerfile);
  const dependencies = sourceDependencies(fs.readFileSync(`${root}/go.mod`), fs.readFileSync(`${root}/go.sum`, 'utf8'));
  const audit = clearance.source_dependency_audit;
  if (audit?.go_mod_sha256 !== dependencies.go_mod_sha256 || audit?.go_sum_sha256 !== dependencies.go_sum_sha256) errors.push('Go source dependencies changed: re-audit go.mod/go.sum licenses and NOTICE inventory');
  if (!validAudit(audit, root) || !Array.isArray(audit.modules) || audit.modules.length !== dependencies.modules.length || dependencies.modules.some(pin => {
    const entries = audit.modules.filter(entry => entry.module === pin.module && entry.version === pin.version);
    return entries.length !== 1 || !validAudit(entries[0], root);
  })) errors.push('Go module source dependency license/NOTICE audit and exact complete inventory required');
  if (clearance.dockerfile_sha256 !== sha) errors.push('Dockerfile changed: audit all version/URL/checksum pins, base images, system packages and notices again');
  const pins = buildPins(dockerfile);
  if (!Array.isArray(clearance.components) || clearance.components.length !== pins.length) errors.push('Exact complete component clearance inventory required');
  for (const pin of pins) {
    const entries = (clearance.components ?? []).filter(e => e.stage === pin.stage && e.url === pin.url && e.sha256 === pin.sha256);
    const entry = entries[0];
    if (entries.length !== 1 || !validAudit(entry, root)) {
      errors.push(`${pin.stage}: uncleared exact pin ${pin.url} sha256:${pin.sha256}; record redistribution evidence and ship applicable licenses/notices (includes al, gh and Codex)`);
    }
  }
  if (!validAudit(clearance.base_and_system_audit, root)) errors.push('Base-image/system-package redistribution audit and notices required');
  if (errors.length) throw new Error(`Public publication BLOCKED before first push:\n${errors.join('\n')}\nSee docs/ecr-public-distribution.md; download access is not redistribution permission.`);
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try { checkRedistribution(fs.readFileSync('docker/Dockerfile','utf8'), JSON.parse(fs.readFileSync('config/release-redistribution.json','utf8'))); }
  catch (e) { console.error(e.message); process.exitCode = 1; }
}
