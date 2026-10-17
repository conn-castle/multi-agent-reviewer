import { test, expect } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
const root=resolve(import.meta.dirname,'..');
let server,origin;
test.beforeAll(async()=>{
 mkdirSync(join(root,'.agent-layer/tmp'),{recursive:true});
 const dir=mkdtempSync(join(root,'.agent-layer/tmp/installation-browser-'));
 const generated=spawnSync('go',['test','-tags','browserfixture','./internal/githubonboarding','-run','^TestWriteBrowserSetupFixture$','-count=1'],{cwd:root,env:{...process.env,MAR_BROWSER_FIXTURE_DIR:dir},encoding:'utf8'});
 if(generated.error||generated.status!==0)throw new Error(`setup fixture generation failed: ${generated.error?.message??generated.stderr}`);
 const html=readFileSync(join(dir,'browser-setup.html'));
 const headers=JSON.parse(readFileSync(join(dir,'browser-setup.headers.json'),'utf8'));
 server=createServer((request,response)=>{if(request.method==='POST'){response.writeHead(200,{'Content-Type':'text/html'});response.end('Owner lookup submitted');return;}response.writeHead(200,{...headers,'Content-Type':'text/html; charset=utf-8'});response.end(html);});
 await new Promise(done=>server.listen(0,'127.0.0.1',done));origin=`http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async()=>{if(server)await new Promise(done=>server.close(done));});
test('customer setup forms preserve browser Origin for the real owner lookup submission',async({page})=>{
 await page.goto(`${origin}/setup`);
 await page.getByLabel('Create the GitHub App for').selectOption('Organization');
 await page.getByRole('textbox',{name:'GitHub account name'}).fill('example-org');
 const submitted=page.waitForRequest(r=>r.method()==='POST'&&new URL(r.url()).pathname==='/setup/lookup');
 await page.getByRole('button',{name:'Look up account',exact:true}).click();
 expect((await submitted).headers().origin).toBe(origin);
 await expect(page.getByText('Owner lookup submitted')).toBeVisible();
});
