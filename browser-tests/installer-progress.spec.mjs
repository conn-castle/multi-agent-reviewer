import { test, expect } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

const root = resolve(import.meta.dirname, '..');
function progressResponse(event) {
  const result = spawnSync('python3', ['-B', '-c', `
import json,sys
sys.path.insert(0,'internal/browserinstall/assets')
from start_test import Controls
fixture=Controls();fixture.setUp()
try:
    control=fixture.create();mod=fixture.modules['progress']
    fixture.aws.executions[control['execution']]['status']='FAILED'
    mod.progress('paused','Installation paused; AWS work retained.',control['release'])
    print('MAR_RESULT '+json.dumps(mod.handler(json.load(sys.stdin),None)))
finally:
    fixture.doCleanups()
`], { cwd: root, input:JSON.stringify(event), encoding: 'utf8', timeout:10000 });
  if (result.status !== 0) throw new Error(result.stderr);
  // Handlers also log to stdout, so the result line carries a marker.
  return JSON.parse(result.stdout.split("\n").find(line => line.startsWith("MAR_RESULT ")).slice(11));
}

test('actual progress handler cookie is accepted only by its host and protects fragment exchange and CSRF Resume', async ({ page, context }) => {
  const domain = 'example.lambda-url.us-east-1.on.aws', origin = 'https://'+domain;
  let sessions = 0, resumed = 0;
  const token = 's'.repeat(43), urls = [];
  await page.route(origin+'/**', async route => {
    const request = route.request(), url = new URL(request.url());
    const headers = { ...await request.allHeaders(), host:url.host };
    urls.push(request.url());
    expect(url.search).toBe('');
    expect(url.hash).toBe('');
    if (url.pathname === '/session') {
      sessions++;
      expect(await page.evaluate(() => location.hash)).toBe('');
      expect(request.method()).toBe('POST');
      expect(request.postDataJSON()).toEqual({ token });
      expect(headers['x-mar-setup']).toBe('1');
      expect(headers['origin']).toBe(origin);
    }
    if (url.pathname === '/resume' && headers['x-mar-csrf'] !== 'bad') {
      resumed++;
      expect(request.method()).toBe('POST');
      expect(request.postDataJSON()).toEqual({});
      expect(headers.cookie).toBe('__Host-mar-install-progress='+token);
      expect(headers['origin']).toBe(origin);
    }
    const response = progressResponse({requestContext:{http:{method:request.method()},domainName:domain},rawPath:url.pathname,headers,
      cookies:headers.cookie ? [headers.cookie] : [], body:request.postData()});
    if (url.pathname === '/session') {
      expect(response.headers['Set-Cookie']).toContain('; HttpOnly; Secure; SameSite=Strict;');
      expect(response.headers['Set-Cookie']).not.toMatch(/domain=/i);
    }
    return route.fulfill({status:response.statusCode,headers:response.headers,body:response.body});
  });
  await page.goto(origin+'/#token='+token);
  await expect(page.getByRole('button',{name:'Resume installation'})).toBeVisible();
  expect(page.url()).toBe(origin+'/');
  expect(sessions).toBe(1);
  const cookies = await context.cookies(origin);
  expect(cookies).toHaveLength(1);
  expect(cookies[0]).toMatchObject({name:'__Host-mar-install-progress',domain,path:'/',secure:true,httpOnly:true,sameSite:'Strict'});
  expect(await context.cookies('http://'+domain)).toHaveLength(0);
  // Inspect actual browser transmission: Playwright's cookies(url) filter
  // matches domain suffixes even for host-only cookies.
  const probe=await context.newPage();
  await probe.route('**/*',async route => {
    expect((await route.request().allHeaders()).cookie).toBeUndefined();
    await route.fulfill({contentType:'text/html',body:'Cookie isolation probe'});
  });
  await probe.goto('https://child.'+domain);
  await probe.goto('http://'+domain);
  await probe.close();
  expect(await page.evaluate(() => document.cookie)).toBe('');
  const rejected = await page.evaluate(async () => (await fetch('/resume',{method:'POST',headers:{'Content-Type':'application/json','X-MAR-CSRF':'bad'},body:'{}'})).status);
  expect(rejected).toBe(403);
  await page.getByRole('button',{name:'Resume installation'}).click();
  await expect.poll(() => resumed).toBe(1);
  await expect(page.getByRole('button',{name:'Resume installation'})).toBeEnabled();
  expect(urls.every(url => !url.includes(token))).toBe(true);
  expect(await page.locator('body').textContent()).not.toContain(token);
  await context.clearCookies();
  await page.reload();
  await expect(page.getByRole('button',{name:'Resume installation'})).toHaveCount(0);
  await expect(page.getByText('Open ContinueSetup in your AWS setup stack Outputs to authorize progress access.')).toBeVisible();
});

test('download approval uses the existing MAR session and one confirmation without GitHub or secret input', async ({ page }) => {
  const { createRequire } = await import('node:module');
  const { build } = createRequire(new URL('../website/package.json',import.meta.url))('esbuild');
  const id = 'c39b4041-1eb8-4811-9654-23ebd3e24a43';
  const bundle = await build({ stdin: { contents: `import React from 'react';import{createRoot}from'react-dom/client';import Approval from './components/DownloadRenewalApproval';createRoot(document.getElementById('app')).render(<Approval id="${id}"/>);`, resolveDir:resolve(root,'website'), loader:'tsx' }, write:false, bundle:true, platform:'browser', jsx:'automatic' });
  const origin = 'https://multiagentreviewer.test';
  let approved = 0, denied = false;
  await page.route(origin+'/**', async route => {
    const request=route.request(), url=new URL(request.url());
    if (url.pathname==='/app.js') return route.fulfill({ contentType:'text/javascript', body:bundle.outputFiles[0].text });
    if (url.pathname==='/api/account/download-renewal') {
      if (request.method()==='GET') return route.fulfill({ json:{ request_id:id, revision:0, installation_revision:2, installation_id:id, release_id:'a'.repeat(64), version:'v1.2.3', status:denied ? 'denied' : 'pending' } });
      expect(request.method()).toBe('POST');
      expect(request.headers()['origin']).toBe(origin);
      expect(request.postDataJSON()).toEqual({ request_id:id, revision:0, installation_revision:2, confirmed:true });
      approved++;
      return route.fulfill({ json:{ status:'ready' } });
    }
    // The page's own site stylesheets inside the public frame it renders in.
    if (url.pathname==='/styles.css') return route.fulfill({ contentType:'text/css', body:['website/app/globals.css','website/app/account/account.css'].map(path => readFileSync(resolve(root,path),'utf8')).join('\n') });
    if (/^\/fonts\/[\w.-]+$/.test(url.pathname)) return route.fulfill({ body:readFileSync(resolve(root,'website/public'+url.pathname)) });
    expect(url.pathname).toBe('/account/download-renewal');
    return route.fulfill({ contentType:'text/html', body:'<!doctype html><html lang="en"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/styles.css"><div class="shell"><main id="main"><div id="app"></div></main></div><script src="/app.js"></script></html>' });
  });
  await page.goto(origin+'/account/download-renewal?id='+id);
  await expect(page.getByRole('button',{name:'Renew download access',exact:true})).toBeVisible();
  await expect(page.getByRole('heading',{level:1,name:'Renew download access'})).toBeVisible();
  // Full identifiers stay readable and wrap within a phone-width page.
  await expect(page.getByText('Saved release: v1.2.3',{exact:true})).toBeVisible();
  // The version and action lead; exact identifiers wait behind a disclosure
  // that opens before the action at phone width without overflowing.
  await page.setViewportSize({width:390,height:844});
  const identifiers = page.getByText('Installation and release identifiers',{exact:true});
  await expect(page.getByText(id,{exact:true})).toBeHidden();
  expect((await page.getByRole('button',{name:'Renew download access',exact:true}).boundingBox()).y).toBeLessThan((await identifiers.boundingBox()).y);
  await identifiers.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('definition').filter({hasText:id})).toBeVisible();
  await expect(page.getByRole('definition').filter({hasText:'a'.repeat(64)})).toHaveText('a'.repeat(64));
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  await expect(page.getByRole('textbox')).toHaveCount(0);
  // Renewal itself never sends the user to GitHub; the site frame may link it.
  const approval = page.getByRole('region',{name:'Renew download access',exact:true});
  await expect(approval).toBeVisible();
  await expect(approval.getByRole('link',{name:/GitHub/i})).toHaveCount(0);
  await page.getByRole('button',{name:'Renew download access',exact:true}).click();
  await expect(page.getByRole('status')).toContainText('Return to AWS installation progress');
  expect(approved).toBe(1);
  await expect(page.getByRole('button')).toHaveCount(0);
  denied = true;
  await page.reload();
  await expect(page.getByRole('status')).toContainText('declined');
  await expect(page.getByRole('button')).toHaveCount(0);
});

test('renewal reads recover with bounded retries and sign-in; uncertain approvals reconcile saved status before another mutation', async ({ page }) => {
  const { createRequire } = await import('node:module');
  const { build } = createRequire(new URL('../website/package.json',import.meta.url))('esbuild');
  const id = 'c39b4041-1eb8-4811-9654-23ebd3e24a43';
  const bundle = await build({ stdin: { contents: `import React from 'react';import{createRoot}from'react-dom/client';import Approval from './components/DownloadRenewalApproval';createRoot(document.getElementById('app')).render(<Approval id="${id}"/>);`, resolveDir:resolve(root,'website'), loader:'tsx' }, write:false, bundle:true, platform:'browser', jsx:'automatic' });
  const origin='https://multiagentreviewer.test';
  let reads=0, posts=0, failures=1, signedOut=false, status='pending';
  await page.route(origin+'/**', async route => {
    const request=route.request(), path=new URL(request.url()).pathname;
    if(path==='/app.js') return route.fulfill({contentType:'text/javascript',body:bundle.outputFiles[0].text});
    if(path==='/api/account/download-renewal') {
      if(request.method()==='GET') {
        reads++;
        if(signedOut) return route.fulfill({status:401,json:{error:'sign_in_required',message:'Sign in to your MAR account.'}});
        if(failures-->0) return route.fulfill({status:503,json:{message:'Temporary service outage. Retry shortly.'}});
        return route.fulfill({json:{request_id:id,revision:0,installation_revision:2,installation_id:id,release_id:'a'.repeat(64),version:'v1.2.3',status}});
      }
      posts++;status='ready';
      // Server committed; browser lost the response.
      return route.abort('failed');
    }
    return route.fulfill({contentType:'text/html',body:'<!doctype html><div id="app"></div><script src="/app.js"></script>'});
  });
  await page.goto(origin+'/account/download-renewal?id='+id);
  await expect(page.getByRole('button',{name:'Renew download access',exact:true})).toBeVisible();
  expect(reads).toBe(2);
  await page.getByRole('button',{name:'Renew download access',exact:true}).click();
  await expect(page.getByRole('status')).toContainText('Check saved status');
  await expect(page.getByRole('button',{name:'Renew download access',exact:true})).toHaveCount(0);
  expect(posts).toBe(1);
  await page.getByRole('button',{name:'Retry / check saved status'}).click();
  await expect(page.getByRole('status')).toContainText('Download access renewed');
  expect(posts).toBe(1);
  failures=10;reads=0;
  await page.reload();
  await expect(page.getByRole('button',{name:'Retry / check saved status'})).toBeVisible();
  expect(reads).toBe(3);
  failures=0;
  await page.getByRole('button',{name:'Retry / check saved status'}).click();
  await expect(page.getByRole('status')).toContainText('Download access renewed');
  expect(reads).toBe(4);expect(posts).toBe(1);
  signedOut=true;
  await page.reload();
  const signIn=page.getByRole('link',{name:'Sign in and continue'});
  await expect(signIn).toBeVisible();
  const signInURL=new URL(await signIn.getAttribute('href'),origin);
  expect(signInURL.pathname).toBe('/sign-in');
  expect(signInURL.searchParams.get('redirect_url')).toBe('/account/download-renewal?id='+id);
  await expect(page.getByRole('button')).toHaveCount(0);
});

test('download renewal Decline sends confirmed deny=true, handles 503 retry, and clears actions once declined', async ({ page }) => {
  const { createRequire } = await import('node:module');
  const { build } = createRequire(new URL('../website/package.json', import.meta.url))('esbuild');
  const id = 'c39b4041-1eb8-4811-9654-23ebd3e24a43';
  const bundle = await build({ stdin: { contents: `import React from 'react';import{createRoot}from'react-dom/client';import Approval from './components/DownloadRenewalApproval';createRoot(document.getElementById('app')).render(<Approval id="${id}"/>);`, resolveDir: resolve(root, 'website'), loader: 'tsx' }, write: false, bundle: true, platform: 'browser', jsx: 'automatic' });
  const origin = 'https://multiagentreviewer.test';
  let status = 'pending';
  const posts = [];
  let failPost = true;
  await page.route(origin + '/**', async (route) => {
    const request = route.request(), path = new URL(request.url()).pathname;
    if (path === '/app.js') return route.fulfill({ contentType: 'text/javascript', body: bundle.outputFiles[0].text });
    if (path === '/api/account/download-renewal') {
      if (request.method() === 'GET') {
        return route.fulfill({ json: { request_id: id, revision: 0, installation_revision: 2, installation_id: id, release_id: 'a'.repeat(64), version: 'v1.2.3', status } });
      }
      posts.push(request.postDataJSON());
      if (failPost) {
        failPost = false;
        return route.fulfill({ status: 503, json: { message: 'Temporary outage.' } });
      }
      status = 'denied';
      return route.fulfill({ json: { status: 'denied' } });
    }
    return route.fulfill({ contentType: 'text/html', body: '<!doctype html><div id="app"></div><script src="/app.js"></script>' });
  });
  await page.goto(origin + '/account/download-renewal?id=' + id);
  await expect(page.getByRole('button', { name: 'Renew download access', exact: true })).toBeVisible();
  const decline = page.getByRole('button', { name: 'Decline', exact: true });
  await expect(decline).toBeVisible();
  await decline.click();
  await expect(page.getByRole('status')).toContainText('Check saved status');
  await expect(page.getByRole('button', { name: 'Decline', exact: true })).toHaveCount(0);
  await page.getByRole('button', { name: 'Retry / check saved status', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Decline', exact: true })).toBeVisible();
  await page.getByRole('button', { name: 'Decline', exact: true }).click();
  await expect(page.getByRole('status')).toContainText('declined');
  await expect(page.getByRole('button')).toHaveCount(0);
  expect(posts).toEqual([
    { request_id: id, revision: 0, installation_revision: 2, confirmed: true, deny: true },
    { request_id: id, revision: 0, installation_revision: 2, confirmed: true, deny: true },
  ]);
});
