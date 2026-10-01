// Refresh the management selector catalog from the pinned Agent Layer CLI.
import { execFileSync } from 'node:child_process';
import { writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const output = resolve(root, 'internal/management/reviewer-options.json');
const raw = execFileSync('al', ['dispatch', 'options'], { cwd: root, encoding: 'utf8' });
const agents = JSON.parse(raw).agents;
const providers = {};
const modelID = /^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$/;
const effortID = /^[a-z][a-z0-9_-]{0,31}$/;
for (const name of ['codex', 'claude', 'antigravity', 'grok', 'muse']) {
  const agent = agents.find(candidate => candidate.agent === name);
  if (!agent?.model?.supported) throw new Error(`Agent Layer did not report model options for ${name}`);
  if (name !== 'grok' && !agent.model.suggestions?.length) throw new Error(`${name} model discovery is unavailable; refresh the catalog with its native CLI installed`);
  const models = [...new Set([...(agent.model.suggestions || []), agent.model.configured].filter(value => typeof value === 'string' && modelID.test(value)))];
  // MAR can set native Antigravity effort for non-Gemini models even though
  // Agent Layer's Gemini variants encode effort in the model name.
  const efforts = (name === 'antigravity' ? ['low', 'medium', 'high'] : agent.reasoning_effort?.suggestions || []).filter(value => typeof value === 'string' && effortID.test(value));
  if (!models.length || !efforts.length) throw new Error(`Agent Layer did not provide usable choices for ${name}`);
  providers[name] = { models, efforts };
}
writeFileSync(output, JSON.stringify({ schema_version: 1, providers }, null, 2) + '\n');
