import { test, expect } from '@playwright/test';
import { spawn } from 'node:child_process';
import { mkdirSync, mkdtempSync, createWriteStream, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
const root=resolve(import.meta.dirname,'..');
let child,origin,log,fixtureExit,directory,customArtifacts;
test.beforeAll(async()=>{
 customArtifacts=process.env.MAR_LIFECYCLE_BROWSER_ARTIFACT_DIR;
 const artifacts=customArtifacts||tmpdir();mkdirSync(artifacts,{recursive:true});
 directory=mkdtempSync(join(artifacts,'lifecycle-browser-'));log=createWriteStream(join(directory,'server.log'));
 child=spawn('timeout',['-k','30s','270s','go','test','-tags=browserfixture','./internal/lifecycle','-run','^TestLifecycleBrowserServer$','-count=1','-timeout=4m','-v'],{cwd:root,env:{...process.env,MAR_LIFECYCLE_BROWSER_SERVER:'1'},stdio:['ignore','pipe','pipe']});
 fixtureExit=new Promise(done=>child.once('close',(code,signal)=>done({code,signal})));
 origin=await new Promise((done,reject)=>{let output='';const timer=setTimeout(()=>reject(Error('Lifecycle fixture startup timed out')),45000);child.stdout.on('data',chunk=>{log.write(chunk);output+=chunk;const match=output.match(/LIFECYCLE_BROWSER_URL=(http:\/\/127\.0\.0\.1:\d+)/);if(match){clearTimeout(timer);done(match[1]);}});child.stderr.on('data',chunk=>log.write(chunk));child.once('error',reject);child.once('exit',code=>{clearTimeout(timer);reject(Error('Lifecycle fixture exited '+code));});});
});
test.afterAll(async()=>{
 test.setTimeout(45000);
 try {if(origin)await fetch(origin+'/__fixture__/stop',{signal:AbortSignal.timeout(5000)});}
 finally {
  if(child){if(!origin&&child.exitCode===null)child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGTERM'),10000);try{const result=await fixtureExit;expect(result.code,'fixture process must stop and join').toBe(0);}finally{clearTimeout(timer);if(log)await new Promise(done=>log.end(done));if(!customArtifacts&&directory)rmSync(directory,{recursive:true,force:true});}}
 }
});
async function fixture(path){const r=await fetch(origin+'/__fixture__/'+path);expect(r.ok,await r.text()).toBeTruthy();}
const steps=['Prepare','Pause reviews','Back up','Update','Check','Resume'];
async function current(page){return page.locator('[aria-current="step"]');}

test('update sign-in accepts only one submission while connecting',async({page})=>{
 await page.goto(origin+'/?visual=sign-in');
 const form=page.locator('[data-sign-in-form]');
 const submissions=await form.evaluate(form=>{
  const accepted=[];
  form.addEventListener('submit',event=>{
   accepted.push(!event.defaultPrevented);
   event.preventDefault();
  });
  form.requestSubmit();
  form.requestSubmit();
  return accepted;
 });
 expect(submissions).toEqual([true,false]);
 await expect(form.getByRole('button',{name:'Connecting to GitHub…'})).toBeDisabled();
});

test('the owner starts an update and the page follows the six steps without reloading by hand',async({page})=>{
 test.setTimeout(90000);
 await fixture('reset');await page.goto(origin+'/');
 for(const label of steps)await expect(page.locator('.milestones')).toContainText(label);
 await expect(page.locator('.installation-summary')).toContainText('v1.0.0 → v1.2.3');
 await page.getByRole('button',{name:'Start update',exact:true}).click();
 await expect(await current(page)).toContainText('Prepare');
 await expect(page.getByRole('button',{name:'Start update',exact:true})).toHaveCount(0);
 await expect(page.getByText('Updates automatically.',{exact:false})).toBeVisible();
 // Resume reopens reviews in the same call that finishes the update.
 for(const label of steps.slice(1,5)){
  await fixture('next');
  await expect(await current(page)).toContainText(label,{timeout:15000});
 }
 await fixture('next');
 await expect(page.getByText('MAR v1.2.3 is installed.')).toBeVisible({timeout:15000});
 // With no newer release, the steps show the finished update, not a new one.
 await expect(page.getByRole('heading',{name:'MAR is up to date.'})).toBeVisible();
 await expect(page.locator('.milestones li')).toHaveText(steps.map(label=>'✓'+label+'Complete'));
});

test('a failed check keeps reviews paused and offers Run checks again',async({page})=>{
 test.setTimeout(60000);
 await fixture('reset');await page.goto(origin+'/');
 await page.getByRole('button',{name:'Start update',exact:true}).click();
 for(let i=0;i<3;i++)await fixture('next');
 await fixture('unhealthy');await fixture('next');await page.reload();
 await expect(page.getByRole('status').first()).toContainText('a check failed');
 await expect(page.getByText('https://webhook.test/health did not respond')).toBeVisible();
 await expect(page.getByText('New reviews are paused.')).toBeVisible();
 await fixture('healthy');
 await page.getByRole('button',{name:'Run checks again',exact:true}).click();
 await expect(await current(page)).toContainText('Check');
 await fixture('next');await fixture('next');
 await expect(page.getByText('MAR v1.2.3 is installed.')).toBeVisible({timeout:15000});
});

test('an open update page shows when the update status cannot be read',async({page})=>{
 test.setTimeout(60000);
 await fixture('reset');await page.goto(origin+'/');
 await page.getByRole('button',{name:'Start update',exact:true}).click();
 await fixture('next');
 await expect(await current(page)).toContainText('Pause reviews',{timeout:15000});
 await fixture('unreadable');
 const notice=page.getByRole('alert').filter({hasText:'status could not be read'});
 await expect(notice).toBeVisible({timeout:15000});
 // The full execution ID wraps inside the notice on a phone.
 await page.setViewportSize({width:390,height:844});
 await expect(notice).toContainText(/\(execution [0-9a-f-]{20,}\)/);
 expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
 const box=await notice.boundingBox(),text=await notice.locator('span').boundingBox();
 expect(box.x+box.width).toBeLessThanOrEqual(390);expect(text.x+text.width).toBeLessThanOrEqual(box.x+box.width);
 await fixture('readable');
 await expect(page.getByText('status could not be read',{exact:false})).toHaveCount(0,{timeout:15000});
});
