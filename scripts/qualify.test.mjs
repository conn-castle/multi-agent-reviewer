import {test} from 'node:test';
import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import {readFileSync, mkdtempSync, mkdirSync} from 'node:fs';
import {resolve, join} from 'node:path';

test('unreadable native settings retain a terminal failure report without invoking providers',()=>{
  const root=resolve(import.meta.dirname,'..');
  mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
  const work=mkdtempSync(join(root,'.agent-layer/tmp/qualification-script-test-'));
  const result=spawnSync(process.execPath,['scripts/qualify.mjs','native-containers'],{
    cwd:root,encoding:'utf8',env:{...process.env,MAR_QUALIFICATION_SETTINGS:join(work,'missing.json')},
  });
  assert.equal(result.status,1);
  const directory=result.stdout.match(/^Qualification evidence: (.+)$/m)?.[1];
  assert.ok(directory,'must print the retained report directory');
  const report=JSON.parse(readFileSync(join(directory,'report.json'),'utf8'));
  assert.equal(report.status,'failed');
  assert.ok(report.completed);
  assert.deepEqual(report.steps,[],'must not start native or service work');
  assert.ok(!result.stderr.includes('at Object.'),'must use the handled failure path');
});
