import { test, expect } from '@playwright/test';
import { spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, createWriteStream } from 'node:fs';
import { join, resolve } from 'node:path';
const root=resolve(import.meta.dirname,'..');
let child,origin,log,fixtureExit;
test.beforeAll(async()=>{
 const artifacts=process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR||join(root,'.agent-layer/tmp');mkdirSync(artifacts,{recursive:true});
 const directory=mkdtempSync(join(artifacts,'lifecycle-browser-'));log=createWriteStream(join(directory,'server.log'));
 child=spawn('timeout',['-k','30s','150s','go','test','-tags=browserfixture','./internal/lifecycle','-run','^TestLifecycleBrowserServer$','-count=1','-timeout=3m','-v'],{cwd:root,env:{...process.env,MAR_LIFECYCLE_BROWSER_SERVER:'1',MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT:process.env.MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT||'http://127.0.0.1:14566'},stdio:['ignore','pipe','pipe']});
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

test('independent owner page uses one Journey, pre-start states, live waiting count and safe cancellation',async({page})=>{
 await owner(page);await expect(page.locator('dl[aria-label="Installation details"]')).toContainText('@owner');await expect(page.getByRole('button',{name:'Start update',exact:true})).toBeVisible();await expect(page.locator('.milestones')).toHaveCount(1);await expect(page.locator('[aria-current="step"]')).toHaveCount(0);
 await page.getByRole('button',{name:'Start update',exact:true}).click();await expect(page.getByRole('heading',{name:'Preparing review tools',exact:true})).toBeVisible();await expect(page.getByText('New reviews are paused.',{exact:true})).toHaveCount(0);await expect(page.getByRole('button',{name:'Start update',exact:true})).toHaveCount(0);
 await advanceTo(page,'drain');await expect(page.getByRole('heading',{name:'Preparing your update.'})).toBeVisible();await expect(page.getByText('New reviews are paused.',{exact:true})).toBeVisible();
 await fixture('intent');await expect(page.locator('main')).toHaveAttribute('data-pending','1',{timeout:10000});
 await page.getByRole('button',{name:'Cancel update',exact:true}).click();await expect(page.getByRole('heading',{name:'Canceling update.'})).toBeVisible();await tick(page);
 await expect(page.getByText(/Update canceled. No release changes were applied/)).toBeVisible();await expect(page.getByRole('button',{name:'Start update',exact:true})).toBeVisible();await expect(page.locator('[aria-current="step"]')).toHaveCount(0);
});
test('backup failure cancel wakes same operation; owner retry labels match phase and admins stay read-only',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'backup');await fixture('fail');await page.reload();
 await expect(page.getByRole('button',{name:'Try backup again'})).toBeVisible();await expect(page.locator('.milestones li').first()).toContainText('Needs attention');await page.getByRole('link',{name:'Recovery guide'}).click();await expect(page.locator('details')).toHaveAttribute('open','');await expect(page.getByRole('link',{name:'View AWS execution events and logs'})).toHaveAttribute('href',/console.aws.amazon.com/);
 await page.goto(origin+'/__fixture__/admin');await expect(page.getByRole('button',{name:'Try backup again'})).toHaveCount(0);await expect(page.getByRole('button',{name:'Cancel update'})).toHaveCount(0);
 await page.goto(origin+'/__fixture__/owner');await page.getByRole('button',{name:'Cancel update'}).click();await expect(page.getByRole('heading',{name:'Canceling update.'})).toBeVisible();await tick(page);await expect(page.getByRole('button',{name:'Start update',exact:true})).toBeVisible();
});
test('apply and checks retry preserve operation, cancellation boundary, and verified completion',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();const operation=(await status(page)).operation_id;await advanceTo(page,'apply');
 await expect(page.getByRole('heading',{name:'Updating MAR.'})).toBeVisible();await expect(page.getByRole('button',{name:'Cancel update'})).toBeVisible();await tick(page);await expect(page.getByRole('button',{name:'Cancel update'})).toHaveCount(0);await fixture('fail');await page.reload();await expect(page.getByRole('button',{name:'Resume update'})).toBeVisible();await page.getByRole('button',{name:'Resume update'}).click();await tick(page);
 expect((await status(page)).operation_id).toBe(operation);await expect(page.getByRole('heading',{name:'Verifying before reopening.'})).toBeVisible();await fixture('fail');await page.reload();await expect(page.getByRole('button',{name:'Run checks again'})).toBeVisible();await page.getByRole('button',{name:'Run checks again'}).click();await tick(page);expect((await status(page)).operation_id).toBe(operation);await expect(page.getByRole('heading',{name:'Update complete.'})).toBeVisible();await expect(page.locator('.milestones .done')).toHaveCount(3);
});
test('responsive warning uses shared notice and alert triangle; stale polling never claims fresh success',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'backup');await fixture('fail');await page.reload();
 await expect(page.locator('.notice.warning svg')).toHaveCount(1);
 for(const width of [375,768,1440]){await page.setViewportSize({width,height:900});expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBeTruthy();expect(await page.locator('.notice.warning svg').evaluate(e=>e.getBoundingClientRect().width)).toBe(22);}
 await page.route('**/api/status',route=>route.abort());await expect(page.locator('#update-freshness')).toContainText('Last reported',{timeout:10000});
});

test('planning failure uses preparation needs-attention and retries fresh plans while cancel stays available',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();await advanceTo(page,'plan');
 await fixture('fail');await page.reload();await expect(page.getByRole('heading',{name:'Preparation needs attention.'})).toBeVisible();await expect(page.getByRole('button',{name:'Cancel update'})).toBeVisible();await expect(page.locator('.milestones li').first()).toContainText('Needs attention');
 await page.getByRole('button',{name:'Try preparation again'}).click();await tick(page);await expect(page.getByRole('heading',{name:'Updating MAR.'})).toBeVisible();await expect(page.getByRole('button',{name:'Cancel update'})).toBeVisible();
});

test('preparation failure keeps reviews running and owner retry retains the operation before handoff',async({page})=>{
 await owner(page);await page.getByRole('button',{name:'Start update',exact:true}).click();const operation=(await status(page)).operation_id;
 await fixture('fail');await page.reload();expect((await status(page)).phase).toBe('prepare_failed');
 await expect(page.getByText('Couldn’t prepare review tools. Your current version is still running.',{exact:true})).toBeVisible();await expect(page.getByText('New reviews are paused.',{exact:true})).toHaveCount(0);
 await page.goto(origin+'/__fixture__/admin');await expect(page.getByRole('button',{name:'Try preparation again'})).toHaveCount(0);await expect(page.getByRole('button',{name:'Cancel update'})).toHaveCount(0);
 await page.goto(origin+'/__fixture__/owner');await page.getByRole('button',{name:'Try preparation again'}).click();expect((await status(page)).operation_id).toBe(operation);expect((await status(page)).phase).toBe('prepare');
 await expect(page.getByRole('heading',{name:'Preparing review tools',exact:true})).toBeVisible();await expect(page.getByText('New reviews are paused.',{exact:true})).toHaveCount(0);
 await advanceTo(page,'drain');await expect(page.getByText('New reviews are paused.',{exact:true})).toBeVisible();
 await page.getByRole('button',{name:'Cancel update',exact:true}).click();await tick(page);expect((await status(page)).phase).toBe('canceled');
});
