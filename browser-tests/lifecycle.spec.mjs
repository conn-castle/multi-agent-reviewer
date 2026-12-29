import { test, expect } from '@playwright/test';
import { browserServer } from './browser-server.mjs';

let origin;
browserServer('lifecycle', url => { origin = url; });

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
