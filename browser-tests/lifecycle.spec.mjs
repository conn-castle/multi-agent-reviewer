import { test, expect } from '@playwright/test';
import { spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, createWriteStream } from 'node:fs';
import { join, resolve } from 'node:path';
const root=resolve(import.meta.dirname,'..');
let child,origin,log,fixtureExit;
test.beforeAll(async()=>{
 const artifacts=process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR||join(root,'.agent-layer/tmp');mkdirSync(artifacts,{recursive:true});
 const directory=mkdtempSync(join(artifacts,'lifecycle-browser-'));log=createWriteStream(join(directory,'server.log'));
 child=spawn('timeout',['-k','30s','270s','go','test','-tags=browserfixture','./internal/lifecycle','-run','^TestLifecycleBrowserServer$','-count=1','-timeout=4m','-v'],{cwd:root,env:{...process.env,MAR_LIFECYCLE_BROWSER_SERVER:'1',MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT:process.env.MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT||'http://127.0.0.1:14566'},stdio:['ignore','pipe','pipe']});
 fixtureExit=new Promise(done=>child.once('close',(code,signal)=>done({code,signal})));
 origin=await new Promise((done,reject)=>{let output='';const timer=setTimeout(()=>reject(Error('Lifecycle fixture startup timed out')),45000);child.stdout.on('data',chunk=>{log.write(chunk);output+=chunk;const match=output.match(/LIFECYCLE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/);if(match){clearTimeout(timer);done(match[1]);}});child.stderr.on('data',chunk=>log.write(chunk));child.once('error',reject);child.once('exit',code=>{clearTimeout(timer);reject(Error('Lifecycle fixture exited '+code));});});
});
test.afterAll(async()=>{
 test.setTimeout(45000);
 try {if(origin)await fetch(origin+'/__fixture__/stop',{signal:AbortSignal.timeout(5000)});}
 finally {
  if(child){if(!origin&&child.exitCode===null)child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGTERM'),10000);try{const result=await fixtureExit;expect(result.code,'fixture process must stop and join').toBe(0);}finally{clearTimeout(timer);if(log)await new Promise(done=>log.end(done));}}
 }
});
async function fixture(path){const r=await fetch(origin+'/__fixture__/'+path);expect(r.ok).toBeTruthy();}
async function owner(page){await fixture('reset');await page.goto(origin+'/__fixture__/owner');}
async function tick(page){await fixture('tick');await page.reload();}
async function status(page){return page.evaluate(async()=>{const r=await fetch('/api/status');if(!r.ok)throw Error('Status failed '+r.status);return r.json();});}
async function advanceTo(page,phase){
 await expect.poll(async()=>{if((await status(page)).phase!==phase)await fixture('tick');return(await status(page)).phase;},{timeout:10000}).toBe(phase);
 await page.reload();
}

function nextStep(page){return page.locator('.guidance > div').filter({has:page.locator('dt', {hasText:/^Next$/})}).locator('dd');}
async function usableNext(page){await expect(nextStep(page)).toHaveText(/\S/);await expect(page.getByRole('button',{name:'Cancel update',exact:true})).toHaveCount(0);}
async function preview(page,name){if(process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR)await page.screenshot({path:join(process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR,name+'.png'),fullPage:true});}

test('compact owner page, disclosures and slow Start show busy before the ordinary POST replies',async({page})=>{
 await owner(page);await expect(page.locator('dl[aria-label="Installation details"]')).toContainText('@owner');await expect(page.locator('.installation-summary')).toContainText('v1.0.0 → v1.2.3');await expect(page.locator('.milestones')).toHaveCount(1);await expect(page.locator('[aria-current="step"]')).toHaveCount(0);await usableNext(page);
 await expect(page.getByText(/AWS backup and storage charges/)).not.toBeVisible();await page.getByText('Backup and recovery details',{exact:true}).click();await expect(page.getByText(/AWS backup and storage charges/)).toBeVisible();await expect(page.getByText(/Backups expire 60 days/)).toBeVisible();await expect(page.getByText(/It is not rollback/)).toBeVisible();await page.getByText('Backup and recovery details',{exact:true}).click();
 await expect(page.getByText('Synthetic fixture release notes.',{exact:true})).not.toBeVisible();await page.getByText('Release notes · v1.2.3',{exact:true}).click();await expect(page.getByText('Synthetic fixture release notes.',{exact:true})).toBeVisible();await page.getByText('Release notes · v1.2.3',{exact:true}).click();
 await expect(page.getByRole('link',{name:'Recovery guide'})).not.toBeVisible();await page.getByText('More options',{exact:true}).click();await expect(page.getByRole('link',{name:'Recovery guide'})).toBeVisible();await expect(page.locator('form[action="/auth/logout"] input[name="csrf"]')).toHaveValue(/.+/);await page.getByText('More options',{exact:true}).click();
 for(const width of [1440,390]){await page.setViewportSize({width,height:1000});expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();await preview(page,'ready-'+width);}
 await fixture('slow-start');let replies=0,posts=0;page.on('response',r=>{if(r.url().endsWith('/actions/start'))replies++;});page.on('request',r=>{if(r.url().endsWith('/actions/start')&&r.method()==='POST')posts++;});
 let busy;
 await page.exposeFunction('observePendingSubmit',state=>{busy=state;});
 await page.evaluate(()=>document.addEventListener('submit',()=>{
  // Observe after a paint opportunity, while the slow server still holds the
  // POST. A binding reports the DOM without Playwright waiting for navigation.
  requestAnimationFrame(()=>{
   const form=document.querySelector('form[action="/actions/start"]'),button=form.querySelector('button');
   window.observePendingSubmit({label:button.textContent,disabled:button.disabled,busy:form.getAttribute('aria-busy'),feedback:document.getElementById('action-feedback').textContent,visible:button.getBoundingClientRect().height>0});
   form.requestSubmit();
  });
 },{once:true}));
 await page.getByRole('button',{name:'Start update',exact:true}).click({noWaitAfter:true});
 await expect.poll(()=>busy,{timeout:1000}).toMatchObject({label:'Starting update…',disabled:true,busy:'true',visible:true});expect(replies).toBe(0);expect(busy.feedback).toContain('Waiting for confirmation');
 await expect(page.getByRole('heading',{name:'Preparing review tools',exact:true})).toBeVisible();expect(posts).toBe(1);await expect(page.getByText(/Reviews continue on your current version/)).toBeVisible();await usableNext(page);await preview(page,'preparing-mobile');
});

test('same-phase native progress and subsequent phases update automatically through completion',async({page})=>{
 test.setTimeout(140000);
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();
 await fixture('progress');await expect(page.locator('.progress')).toHaveText(/Review tools prepared: 1 of \d+\./,{timeout:10000});await usableNext(page);
 await fixture('download-retry');await expect(page.locator('.progress')).toHaveText('Download interrupted. Retrying automatically.',{timeout:10000});
 for(const [phase,heading] of [['drain','Waiting for running work.'],['backup','Backing up your installation.'],['plan','Checking the update plan.'],['apply','Updating MAR.'],['verify','Verifying before reopening.'],['complete','Update complete.']]){
  await expect.poll(async()=>{if((await status(page)).phase!==phase)await fixture('tick');return(await status(page)).phase;},{timeout:10000}).toBe(phase);
  await expect(page.getByRole('heading',{name:heading,exact:true})).toBeVisible({timeout:10000});await usableNext(page);
  if(phase==='drain'){await expect(page.getByText('New reviews are paused.',{exact:true})).toBeVisible();await fixture('intent');await expect(page.locator('main')).toHaveAttribute('data-pending','1',{timeout:10000});}
  if(phase==='backup'){
   const stable=await status(page);
   for(const [stage,work] of [['backup-history','Recording review history before backup.'],['backup-credentials','Recording saved credentials before backup.'],['backup-inventory','Recording stored artifacts before backup.'],['backup-settings','Saving encrypted settings.'],['backup-copies','Backup copies ready: 1 of 4.'],['backup-copy-ready','Backup copies ready: 2 of 4.']]){
    await fixture(stage);await expect(page.locator('.progress')).toHaveText(work,{timeout:10000});
    expect(await status(page)).toMatchObject({phase:'backup',revision:stable.revision});await expect(page.locator('main')).toHaveAttribute('data-revision',String(stable.revision));await usableNext(page);
   }
   for(const width of [1440,390]){await page.setViewportSize({width,height:1000});expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();await preview(page,'backup-progress-'+width);}
  }
  if(phase==='verify'){
   const stable=await status(page);
   for(const [stage,work] of [['verify-progress','Preservation checks passed: 2 of 5. Checking stored artifacts.'],['verify-health','Preservation checks passed: 5 of 5. Checking installation health.']]){
    await fixture(stage);await expect(page.locator('.progress')).toHaveText(work,{timeout:10000});
    expect(await status(page)).toMatchObject({phase:'verify',revision:stable.revision});await expect(page.locator('main')).toHaveAttribute('data-revision',String(stable.revision));await usableNext(page);
   }
   await expect(page.getByRole('heading',{name:'Update complete.',exact:true})).toHaveCount(0);
   for(const width of [1440,390]){await page.setViewportSize({width,height:1000});expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();await preview(page,'verification-progress-'+width);}
  }
 }
 await expect(page.locator('.milestones .done')).toHaveCount(3);
});

test('backup failure has a useful Next, recovery navigation, and owner retry while admins stay read-only',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'backup');await fixture('fail');await page.reload();await usableNext(page);
 await expect(page.getByRole('button',{name:'Try backup again'})).toBeVisible();await expect(page.locator('.milestones li').first()).toContainText('Needs attention');
 await page.getByText('More options',{exact:true}).click();await page.getByRole('link',{name:'Recovery guide',exact:true}).click();await expect(page.locator('.recovery-details')).toHaveAttribute('open','');await expect(page.getByRole('link',{name:'View AWS execution events and logs'})).toHaveAttribute('href',/console.aws.amazon.com/);
 await page.goto(origin+'/__fixture__/admin');await expect(page.getByRole('button',{name:'Try backup again'})).toHaveCount(0);await usableNext(page);
 await page.goto(origin+'/__fixture__/owner');await page.getByRole('button',{name:'Try backup again'}).click();expect((await status(page)).phase).toBe('drain');await usableNext(page);
});

test('apply and checks retries preserve the operation and reach verified completion',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();const operation=(await status(page)).operation_id;await advanceTo(page,'apply');await usableNext(page);await tick(page);await fixture('fail');await page.reload();await usableNext(page);
 await expect(page.getByRole('button',{name:'Resume update'})).toBeVisible();await page.getByRole('button',{name:'Resume update'}).click();await tick(page);expect((await status(page)).operation_id).toBe(operation);await expect(page.getByRole('heading',{name:'Verifying before reopening.'})).toBeVisible();await usableNext(page);
 await fixture('fail');await page.reload();await usableNext(page);await expect(page.getByRole('button',{name:'Run checks again'})).toBeVisible();await page.getByRole('button',{name:'Run checks again'}).click();await tick(page);expect((await status(page)).operation_id).toBe(operation);await expect(page.getByRole('heading',{name:'Update complete.'})).toBeVisible();
});

test('responsive failures and stale polling stay readable without claiming fresh success',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'backup');await fixture('fail');await page.reload();
 await expect(page.locator('.notice.warning svg')).toHaveCount(1);
 for(const width of [375,768,1440]){await page.setViewportSize({width,height:1000});expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();expect(await page.locator('.notice.warning svg').evaluate(e=>e.getBoundingClientRect().width)).toBe(22);await preview(page,'backup-failed-'+width);}
 await page.route('**/api/status',route=>route.abort());await expect(page.locator('#update-freshness')).toContainText('Last reported',{timeout:10000});
});

for(const mode of ['headers','body']){
 test('status polling aborts stalled '+mode+' and resumes without overlapping requests or POSTs',async({page})=>{
  await owner(page);await fixture('stall-status-'+mode);
  const active=new Set(),headers=new Set(),messages=[];let maximumActive=0,requests=0,posts=0;
  const isStatus=request=>new URL(request.url()).pathname==='/api/status';
  page.on('request',request=>{if(request.method()==='POST')posts++;if(isStatus(request)){requests++;active.add(request);maximumActive=Math.max(maximumActive,active.size);}});
  page.on('requestfinished',request=>active.delete(request));page.on('requestfailed',request=>active.delete(request));
  page.on('response',response=>{if(isStatus(response.request()))headers.add(response.request());});
  // Retain rendered status changes even if the next successful interval runs
  // immediately after the deadline and replaces the warning quickly.
  await page.exposeFunction('recordPollStatus',text=>messages.push(text));
  await page.locator('#update-freshness').evaluate(element=>{
   new MutationObserver(()=>window.recordPollStatus(element.textContent)).observe(element,{childList:true,subtree:true,characterData:true});
  });
  const firstRequest=page.waitForRequest(isStatus);
  const aborted=page.waitForEvent('requestfailed',{predicate:isStatus});
  const stalled=await firstRequest;
  const recovered=page.waitForResponse(response=>isStatus(response.request())&&response.request()!==stalled,{timeout:20000});
  // Headers really arrive in one case; neither response completes until the
  // real browser AbortController cancels the request or its pending body read.
  if(mode==='body')await expect.poll(()=>headers.has(stalled)).toBe(true);
  else expect(headers.has(stalled)).toBe(false);
  await expect.poll(()=>messages.some(text=>text.startsWith('Last reported status.')),{timeout:15000}).toBe(true);
  expect(messages.find(text=>text.startsWith('Last reported status.'))).toContain('do not assume the update has stopped or resumed.');
  expect((await aborted).failure().errorText).toContain('ABORTED');
  expect(headers.has(stalled)).toBe(mode==='body');
  const response=await recovered;
  expect(response.status()).toBe(200);expect(await response.finished()).toBeNull();
  await expect(page.locator('#update-freshness')).toHaveText('Checked just now. No change reported.');
  expect(requests).toBe(2);expect(maximumActive).toBe(1);expect(posts).toBe(0);
 });
}

test('planning failure offers fresh plan retry and no Cancel option',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'plan');await fixture('fail');await page.reload();await usableNext(page);
 await expect(page.getByRole('heading',{name:'Preparation needs attention.'})).toBeVisible();await expect(page.locator('.milestones li').first()).toContainText('Needs attention');await page.getByRole('button',{name:'Try preparation again'}).click();await tick(page);await expect(page.getByRole('heading',{name:'Updating MAR.'})).toBeVisible();await usableNext(page);
});

test('preparation failure keeps reviews running and retry retains the operation',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();const operation=(await status(page)).operation_id;await fixture('fail');await page.reload();expect((await status(page)).phase).toBe('prepare_failed');await usableNext(page);
 await expect(page.getByText(/Couldn’t prepare review tools. Your current version is still running/)).toBeVisible();await expect(page.getByText('New reviews are paused.',{exact:true})).toHaveCount(0);
 await page.goto(origin+'/__fixture__/admin');await expect(page.getByRole('button',{name:'Try preparation again'})).toHaveCount(0);
 await page.goto(origin+'/__fixture__/owner');await page.getByRole('button',{name:'Try preparation again'}).click();expect((await status(page)).operation_id).toBe(operation);expect((await status(page)).phase).toBe('prepare');await usableNext(page);await expect(page.getByText('New reviews are paused.',{exact:true})).toHaveCount(0);await advanceTo(page,'drain');await expect(page.getByText('New reviews are paused.',{exact:true})).toBeVisible();
});

test('unconfirmed inspection and release readiness block actions; ordinary POST works without script',async({page})=>{
 await owner(page);await fixture('unavailable');await page.reload();await expect(page.getByRole('button',{name:'Start update',exact:true})).toHaveCount(0);await expect(page.getByRole('alert')).toContainText('no qualified release');await usableNext(page);
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await fixture('unconfirmed');await page.reload();await expect(page.getByRole('heading',{name:'Native update status is unconfirmed.'})).toBeVisible();await expect(page.locator('form[action^="/actions/"]')).toHaveCount(0);await expect(page.locator('main')).toHaveAttribute('data-confirmed','false');await usableNext(page);
 await fixture('reset');await page.route('**/assets/update.js',route=>route.abort());await page.goto(origin+'/__fixture__/owner');await page.getByRole('button',{name:'Start update',exact:true}).click();await expect(page.getByRole('heading',{name:'Preparing review tools',exact:true})).toBeVisible();
});
