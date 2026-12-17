import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { readFileSync, mkdtempSync, rmSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
const root = resolve(import.meta.dirname, ".."),
  { build } = createRequire(
    new URL("../website/package.json", import.meta.url),
  )("esbuild");
let server, origin, directory;
test.beforeAll(async () => {
  directory = mkdtempSync(join(tmpdir(), "installation-intro-browser-"));
  const outfile = join(directory, "app.js");
  await build({
    stdin: {
      contents: `import React from 'react';import{createRoot}from'react-dom/client';import InstallationIntro from './components/InstallationIntro';import Cleanup from './components/InstallationCleanup';const params=new URLSearchParams(location.search);const purpose=params.get("purpose");createRoot(document.getElementById('app')).render(<div className="shell"><main>{params.get("step")==="cleanup"?<Cleanup id={params.get("installation")}/>:<InstallationIntro continueSetup={params.get("step") === "continue"} installationId={params.get("installation") ?? undefined} initialPurpose={purpose === "commercial" || purpose === "noncommercial" ? purpose : ""}/> }</main></div>);`,
      resolveDir: join(root, "website"),
      loader: "tsx",
    },
    outfile,
    bundle: true,
    platform: "browser",
    jsx: "automatic",
  });
  server = createServer((req, res) => {
    const path = new URL(req.url, "http://localhost").pathname;
    if (path === "/app.js") {
      res.setHeader("Content-Type", "text/javascript");
      res.end(readFileSync(outfile));
    } else if (path === "/styles.css") {
      res.setHeader("Content-Type", "text/css");
      res.end(["website/app/globals.css","website/app/account/account.css","website/app/install/install.css"].map(path=>readFileSync(join(root,path),"utf8")).join("\n"));
    } else if (path.startsWith("/fonts/") && /^\/fonts\/[\w.-]+$/.test(path)) {
      res.end(readFileSync(join(root, "website/public", path)));
    } else {
      res.setHeader("Content-Type", "text/html");
      res.end(
        '<!doctype html><html lang="en"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/styles.css"><div id="app"></div><script src="/app.js"></script></html>',
      );
    }
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  origin = `http://127.0.0.1:${server.address().port}`;
});
test.afterAll(async () => {
  if (server) await new Promise((done) => server.close(done));
  if (directory) rmSync(directory, { recursive: true, force: true });
});

const id="c39b4041-1eb8-4811-9654-23ebd3e24a43";
const selection={administrator:{id:123,login:"fixture"},awsAccountId:"012345678901",region:"us-east-1"};
async function api(page){
 const state={saved:false,removed:false,starts:[],reads:0,progress:null,removeStatus:200,installerInterface:5};
 const installation=()=>({id,label:"",status:state.removed?"removed":"unlinked",use:"noncommercial",revision:0,created_at:"2026-10-21T12:00:00Z",aws_stage:state.progress?.stage??null,aws_reported:Boolean(state.progress),selection,cleanup_available:!state.removed});
 await page.route("**/api/account",r=>r.fulfill({json:{account:{id:"account",revision:0}}}));
 await page.route("**/api/account/install/administrator",r=>r.fulfill({json:{id:123,login:"fixture"}}));
 await page.route("**/api/account/installations",r=>r.fulfill({json:{installations:state.saved&&!state.removed?[installation()]:[]}}));
 await page.route(`**/api/account/installations/${id}/progress`,r=>{state.reads++;return r.fulfill({json:{progress:state.progress,server_time:new Date().toISOString()}})});
 await page.route(`**/api/account/installations/${id}/cleanup`,r=>r.fulfill({json:installation()}));
 await page.route("**/api/account/installations/remove",r=>{
  if(state.removeStatus!==200)return r.fulfill({status:state.removeStatus,json:{message:"Removal could not be confirmed. Your saved setup is retained."}});
  expect(r.request().postDataJSON()).toEqual({installation_id:id,revision:0,confirmed:true});state.removed=true;return r.fulfill({json:{installations:[]}});
 });
 await page.route("**/api/account/install",r=>{state.starts.push(r.request().postDataJSON());state.saved=true;return r.fulfill({json:{installation_id:id,token:"d".repeat(43),installer_interface:state.installerInterface,revision:0,release_id:"a".repeat(64),worker_sha256:"b".repeat(64),release_sha256:"c".repeat(64),template_url:"https://assets.s3.us-east-1.amazonaws.com/starter.json",created_at:installation().created_at,selection}})});
 state.report=stage=>state.progress={stage,sequence:(state.progress?.sequence??0)+1,observed_at:new Date().toISOString(),received_at:new Date().toISOString()};
 return state;
}
async function details(page){
 await page.getByRole("radio",{name:/^Non-commercial use/}).check();
 await page.getByRole("checkbox",{name:"This installation will only be used for non-commercial projects.",exact:true}).check();
 await page.getByRole("textbox",{name:"GitHub username",exact:true}).fill("fixture");
 await page.getByRole("button",{name:"Look up account",exact:true}).click();
 await page.getByRole("checkbox",{name:"This is the GitHub account that will set up MAR.",exact:true}).check();
 await page.getByRole("textbox",{name:"AWS account ID",exact:true}).fill(selection.awsAccountId);
}

function handoff(token){
 const dir=mkdtempSync(join(tmpdir(),"setup-handoff-current-"));
 try{
  const result=spawnSync("go",["test","-tags=browserfixture","./internal/browserinstall","-run","^TestWriteSetupHandoffFixture$","-count=1"],{cwd:root,encoding:"utf8",timeout:30000,env:{...process.env,MAR_BROWSER_FIXTURE_DIR:dir,MAR_HANDOFF_TOKEN:token,MAR_HANDOFF_INSTALLATION:id,MAR_HANDOFF_RELEASE:"a".repeat(64),MAR_HANDOFF_REGION:selection.region}});
  expect(result.status,result.stdout+result.stderr).toBe(0);
  return JSON.parse(readFileSync(join(dir,"handoff.json"),"utf8"));
 }finally{
  rmSync(dir,{recursive:true,force:true});
 }
}

test("AWS approval saves one identifiable setup, resumes after reload, and completion stays at the end of Prepare AWS",async({page,context})=>{
 const state=await api(page);
 await context.route("https://*.console.aws.amazon.com/**",r=>r.fulfill({body:"AWS approval boundary",contentType:"text/html"}));
 await page.goto(origin+"/install");await details(page);
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Approve MAR in your AWS account.",exact:true})).toBeVisible();
 expect(state.starts).toHaveLength(0);
 await expect(page.getByText("Sign in to AWS account",{exact:false})).toBeVisible();
 await expect(page.getByText("CREATE_COMPLETE",{exact:true})).toBeVisible();
 const popup=context.waitForEvent("page");
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 const aws=await popup;await expect(aws).toHaveURL(/console\.aws\.amazon\.com/);
 expect(decodeURIComponent(aws.url())).toContain("param_ExpectedAWSAccount=012345678901");const params=new URLSearchParams(new URL(aws.url()).hash.split("?")[1]);expect(params.get("param_ReleaseSHA256")).toBe("c".repeat(64));expect(params.has("param_BundleSHA256")).toBe(false);const sealed=handoff(params.get("param_SetupToken"));await aws.close();
 await expect(page.getByRole("heading",{name:"Waiting for AWS approval…",exact:true})).toBeVisible();
 expect(state.starts).toEqual([{use:"noncommercial",confirmed:true,admin_id:123,region:"us-east-1",aws_account_id:"012345678901"}]);
 await page.reload();await expect(page.getByRole("heading",{name:"Waiting for AWS approval…",exact:true})).toBeVisible();expect(state.starts).toHaveLength(1);
 state.report("installing");await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Preparing your MAR dashboard.",exact:true})).toBeVisible();
 await expect(page.getByRole("progressbar")).toBeVisible();
 await page.clock.install();await page.clock.fastForward(6000);
 await expect(page.getByRole("button",{name:"Refresh status",exact:true})).toBeVisible();
 state.report("github_setup");state.progress.handoff=sealed.valid;await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Your MAR dashboard is ready.",exact:true})).toBeVisible();
 await expect(page.getByText("Step 1 of 3 · Prepare AWS",{exact:true})).toBeVisible();
 await expect(page.getByRole("button",{name:"Continue to GitHub setup ↗",exact:true})).toBeEnabled();
 await expect(page.getByText(/approve App creation on GitHub/)).toBeVisible();
 const checked=state.reads;await page.clock.fastForward(60000);expect(state.reads).toBe(checked);
 await expect(page).toHaveURL(`${origin}/install?installation=${id}&step=continue`);
});

test("the reserved AWS tab waits at phone width, isolated from MAR, until the setup handoff",async({browser})=>{
 const context=await browser.newContext({viewport:{width:390,height:844},isMobile:true,hasTouch:true});
 try{
  const page=await context.newPage();
  await api(page);
  let release;const saved=new Promise(done=>release=done);
  await page.route("**/api/account/install",async r=>{await saved;return r.fallback();});
  await context.route("https://*.console.aws.amazon.com/**",r=>r.fulfill({body:"AWS approval boundary",contentType:"text/html"}));
  await page.goto(origin+"/install");await details(page);
  await page.getByRole("button",{name:"Continue",exact:true}).click();
  const popup=context.waitForEvent("page");
  await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
  const aws=await popup;
  await expect(aws.getByRole("heading",{name:"Preparing your AWS setup…",exact:true})).toBeVisible();
  expect(await aws.evaluate(()=>({opener:window.opener,width:innerWidth,scroll:document.documentElement.scrollWidth}))).toEqual({opener:null,width:390,scroll:390});
  release();
  await expect(aws).toHaveURL(/console\.aws\.amazon\.com/);
 }finally{await context.close();}
});

test("the AWS access portal field aligns with the other AWS fields on phones", async ({
  page,
}) => {
  await page.setViewportSize({ width: 520, height: 844 });
  await api(page);
  await page.goto(origin + "/install");
  await details(page);
  await page
    .getByRole("radio", { name: /AWS access portal \(SSO\)/ })
    .check();

  const account = await page
    .getByRole("textbox", { name: "AWS account ID", exact: true })
    .boundingBox();
  const portal = await page
    .getByRole("textbox", { name: "AWS access portal URL", exact: true })
    .boundingBox();
  expect(portal).toMatchObject({ x: account.x, width: account.width });
});

test("invalid SSO details and duplicate AWS destinations retain the form and offer the existing setup",async({page})=>{
 const state=await api(page);await page.goto(origin+"/install");await details(page);
 await page.getByRole("radio",{name:/AWS access portal \(SSO\)/}).check();
 await page.getByRole("textbox",{name:"AWS access portal URL",exact:true}).fill("https://attacker.example/start");
 await page.getByRole("button",{name:"Continue",exact:true}).click();expect(state.starts).toHaveLength(0);await expect(page.getByRole("alert")).toBeVisible();
 await page.getByRole("textbox",{name:"AWS access portal URL",exact:true}).fill("https://example.awsapps.com/start");
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 const ssoLink=page.getByRole("link",{name:/Sign in through your AWS access portal.*example\.awsapps\.com/});
 await expect(ssoLink).toBeVisible();
 await expect(ssoLink).toHaveAttribute("href","https://example.awsapps.com/start/#/console?account_id=012345678901");
 await expect(ssoLink).toHaveAttribute("target","_blank");
 await expect(ssoLink).toHaveAttribute("rel",/\bnoopener\b/);
 await expect(ssoLink).toHaveAttribute("rel",/\bnoreferrer\b/);
 await expect(page.getByText(/Already signed in\? Skip to Open AWS\./)).toBeVisible();
 await expect(page.getByText(/verify account 012345678901/)).toBeVisible();
 await expect(page.getByRole("button",{name:"Open AWS ↗",exact:true})).toHaveCount(1);
 expect(state.starts).toHaveLength(0);
 await page.getByRole("button",{name:"Edit details",exact:true}).click();
 await page.getByRole("radio",{name:/AWS console \(IAM user or root\)/}).check();
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 await page.route("**/api/account/install",r=>r.fulfill({status:409,json:{error:"installation_exists",installation_id:id,message:"This AWS account already has a saved setup. Continue that installation."}}));
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 await expect(page.getByRole("alert")).toContainText("already has a saved setup");
 await expect(page.getByRole("link",{name:"Continue existing installation",exact:true})).toHaveAttribute("href",`/install?installation=${id}&step=continue`);
});

test("SSO Option 3 links Step 1 to the portal account selector, opens Quick Create directly, and survives reload",async({page,context})=>{
 const state=await api(page);
 await context.route("https://*.console.aws.amazon.com/**",r=>r.fulfill({body:"AWS approval boundary",contentType:"text/html"}));
 await page.goto(origin+"/install");
 await details(page);
 await page.getByRole("radio",{name:/AWS access portal \(SSO\)/}).check();
 await page.getByRole("textbox",{name:"AWS access portal URL",exact:true}).fill("https://example.awsapps.com/start");
 await page.getByRole("button",{name:"Continue",exact:true}).click();

 const expectedPortalHref="https://example.awsapps.com/start/#/console?account_id=012345678901";
 const step1Link=page.getByRole("link",{name:/Sign in through your AWS access portal.*example\.awsapps\.com/});
 await expect(step1Link).toBeVisible();
 await expect(step1Link).toHaveAttribute("href",expectedPortalHref);
 await expect(step1Link).toHaveAttribute("target","_blank");
 await expect(step1Link).toHaveAttribute("rel",/\bnoopener\b/);
 await expect(step1Link).toHaveAttribute("rel",/\bnoreferrer\b/);
 await expect(page.getByText(/Already signed in\? Skip to Open AWS\./)).toBeVisible();
 await expect(page.getByText(/verify account 012345678901/)).toBeVisible();
 await expect(page.getByRole("button",{name:"Open AWS ↗",exact:true})).toHaveCount(1);

 const popup=context.waitForEvent("page");
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 const aws=await popup;
 await expect(aws).toHaveURL(/^https:\/\/us-east-1\.console\.aws\.amazon\.com\/cloudformation\/home\?region=us-east-1#\/stacks\/create\/review\?/);
 const opened=new URL(aws.url());
 expect(opened.hostname).not.toContain("awsapps.com");
 expect(opened.search).toBe("?region=us-east-1");
 const openedParams=new URLSearchParams(opened.hash.slice("#/stacks/create/review?".length));
 expect(openedParams.get("param_DownloadToken")).toBe("d".repeat(43));
 expect(openedParams.get("param_SetupToken")).toMatch(/^[A-Za-z0-9_-]{43}$/);
 expect(openedParams.get("param_ExpectedAWSAccount")).toBe("012345678901");
 await aws.close();

 await expect(page).toHaveURL(`${origin}/install?installation=${id}&step=continue`);
 await page.reload();
 await expect(page.getByRole("heading",{name:"Waiting for AWS approval…",exact:true})).toBeVisible();
 await expect(step1Link).toBeVisible();
 await expect(step1Link).toHaveAttribute("href",expectedPortalHref);
 await expect(page.getByRole("button",{name:"Open AWS ↗",exact:true})).toHaveCount(1);
 expect(state.starts).toHaveLength(1);

 const reopenedPopup=context.waitForEvent("page");
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 const reopened=await reopenedPopup;
 await expect(reopened).toHaveURL(opened.href);
 await reopened.close();
});

test("SSO launch without portalUrl renders Step 1 as plain text while keeping Open AWS and account verification",async({page})=>{
 const state=await api(page);state.saved=true;
 const token="s".repeat(43),release="a".repeat(64);
 const approvalParams=new URLSearchParams({templateURL:"https://assets.s3.us-east-1.amazonaws.com/starter.json",stackName:"MultiAgentReviewerSetup",param_InstallationID:id,param_ReleaseID:release,param_ExpectedAWSAccount:"012345678901",param_SetupToken:token});
 const approval=`https://us-east-1.console.aws.amazon.com/cloudformation/home?region=us-east-1#/stacks/create/review?${approvalParams}`;
 await page.addInitScript(({id,token,release,approval})=>{
  sessionStorage.setItem("mar-install-launch:"+id,JSON.stringify({token,region:"us-east-1",release,step:3,accountId:"012345678901",admin:"fixture",mode:"sso",approval,approvedAt:Date.now()}));
 },{id,token,release,approval});
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 await expect(page.getByRole("heading",{name:"Waiting for AWS approval…",exact:true})).toBeVisible();
 await expect(page.getByText(/Sign in through your AWS access portal/)).toBeVisible();
 await expect(page.getByRole("link",{name:/Sign in through your AWS access portal/})).toHaveCount(0);
 await expect(page.getByText(/Already signed in\? Skip to Open AWS\./)).toBeVisible();
 await expect(page.getByText(/verify account 012345678901/)).toBeVisible();
 await expect(page.getByRole("button",{name:"Open AWS ↗",exact:true})).toHaveCount(1);
});

test("cleanup gives scoped AWS instructions, retains failed removal, and keeps the receipt available after reload on mobile",async({page})=>{
 await page.setViewportSize({width:390,height:844});const state=await api(page);state.saved=true;
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByRole("heading",{name:"Clean up an unfinished setup.",exact:true})).toBeVisible();
 await expect(page.getByRole("radio")).toHaveCount(0);
 await expect(page.getByLabel("Cleanup destination").getByText(selection.awsAccountId,{exact:true})).toBeVisible();
 await expect(page.getByRole("heading",{name:"You can remove this saved setup.",exact:true})).toBeVisible();
 const awsStepsToggle=page.getByText("Created resources in AWS? View AWS cleanup steps",{exact:true});
 await expect(awsStepsToggle).toBeVisible();
 const setupStackLink=page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true});
 await expect(setupStackLink).toBeHidden();
 await expect(page.getByRole("heading",{name:"Delete the MAR stacks",exact:true})).toBeHidden();
 await awsStepsToggle.click();
 await expect(setupStackLink).toBeVisible();
 await expect(setupStackLink).toHaveAttribute("href",/us-east-1.*MultiAgentReviewerSetup/);
 await expect(page.getByRole("heading",{name:"Delete the MAR stacks",exact:true})).toBeVisible();
 await expect(page.getByRole("button",{name:"Remove setup from MAR",exact:true})).toBeDisabled();
 await page.getByRole("checkbox",{name:/I understand that I’m responsible/}).check();state.removeStatus=503;
 await page.getByRole("button",{name:"Remove setup from MAR",exact:true}).click();await expect(page.getByRole("alert")).toContainText("could not be confirmed");expect(state.removed).toBe(false);
 state.removeStatus=200;await page.getByRole("button",{name:"Remove setup from MAR",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Setup removed from MAR.",exact:true})).toBeVisible();
 await page.reload();await expect(page.getByRole("heading",{name:"Setup removed from MAR.",exact:true})).toBeVisible();
 await page.getByText("Still need to clean up AWS? View AWS cleanup steps",{exact:true}).click();
 await expect(page.getByRole("heading",{name:"Remove resources AWS kept",exact:true})).toBeVisible();
 expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBe(true);
});

test("only a fresh authenticated handoff for this browser enables Continue and it navigates in the installation tab",async({page,context})=>{
 const state=await api(page);state.saved=true;const token="s".repeat(43),sealed=handoff(token);
 await page.addInitScript(({id,token})=>{if(location.pathname==="/install")sessionStorage.setItem("mar-install-launch:"+id,JSON.stringify({token,region:"us-east-1",release:"a".repeat(64),step:3,accountId:"012345678901",admin:"fixture",mode:"console"}))},{id,token});
 state.report("github_setup");state.progress.handoff=sealed.invalid.tampered;
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 const proceed=page.getByRole("button",{name:"Continue to GitHub setup ↗",exact:true});
 for(const invalid of Object.values(sealed.invalid)){
  state.report("github_setup");state.progress.handoff=invalid;
  await page.getByRole("button",{name:"Refresh status",exact:true}).click();
  await expect(proceed).toBeDisabled();await expect(page.getByText(/couldn’t verify the AWS setup link/)).toBeVisible();
  await expect(page.getByText("Open the setup stack in AWS and choose ContinueSetup from Outputs.",{exact:true})).toBeVisible();
 }

 state.report("github_setup");state.progress.handoff=sealed.expired;
 await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(proceed).toBeDisabled();await expect(page.getByText(/private setup link expired/)).toBeVisible();
 state.report("github_connecting");state.progress.handoff=sealed.valid;
 await page.getByRole("button",{name:"Refresh status",exact:true}).click();await expect(proceed).toBeEnabled();
 await expect(page.getByRole("heading",{name:"GitHub setup.",exact:true})).toBeVisible();
 const tabs=context.pages().length;await context.route("https://*.lambda-url.*.on.aws/**",r=>r.fulfill({body:"Customer AWS boundary",contentType:"text/html"}));
 await proceed.click();await expect(page).toHaveURL(sealed.url);expect(context.pages()).toHaveLength(tabs);
});

test("AWS-reported setup always shows resource cleanup instructions",async({page})=>{
 const state=await api(page);state.saved=true;state.report("installing");
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByText("AWS reported progress for this setup. Follow these cleanup steps before starting again.",{exact:true})).toBeVisible();
 await expect(page.getByRole("radio")).toHaveCount(0);
 await expect(page.getByText("Created resources in AWS? View AWS cleanup steps",{exact:true})).toHaveCount(0);
 await expect(page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true})).toBeVisible();
 await expect(page.getByRole("heading",{name:"Delete the MAR stacks",exact:true})).toBeVisible();
});

test("returning without the original AWS tab gives resume choices without a guessed sign-in method or timer",async({page})=>{
 const state=await api(page);state.saved=true;
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 await expect(page.getByRole("heading",{name:"Continue your saved AWS setup.",exact:true})).toBeVisible();
 await expect(page.getByRole("link",{name:"Review AWS setup details",exact:true})).toHaveAttribute("href",`/install?installation=${id}`);
 await expect(page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true})).toBeVisible();
 await expect(page.getByRole("progressbar")).toHaveCount(0);
 await expect(page.getByLabel("Installation details").getByText("AWS sign-in",{exact:true})).toHaveCount(0);
 expect(state.starts).toHaveLength(0);
});


test("recovery guide keeps confirmed steps, names the setup stack, and shows Finish setup's usual range through a retry and reload",async({page})=>{
 const state=await api(page);state.saved=true;
 const report=(stage,extra)=>{const now=new Date().toISOString();state.progress={stage,sequence:(state.progress?.sequence??0)+1,observed_at:now,received_at:now,...extra};};
 report("needs_attention",{reason:"review_infrastructure_failed",completed_steps:2});
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 const steps=page.getByRole("list",{name:"Installation progress"}),refresh=page.getByRole("button",{name:"Refresh status",exact:true});
 // The same completed and blocked steps and reason as the account details.
 await expect(page.getByRole("heading",{name:"Review resources need attention",exact:true})).toBeVisible();
 await expect(steps.getByText("Complete",{exact:true})).toHaveCount(2);
 await expect(steps.locator("li.blocked")).toContainText("Finish setup");
 await expect(steps.locator("li.blocked")).toContainText("Needs attention");
 await expect(page.getByText("Step 3 of 3 · Finish setup",{exact:true})).toBeVisible();
 await expect(page.getByText("Open ContinueSetup from your AWS setup stack Outputs. Retry Finish setup once it’s fixed and any rollback ends.",{exact:true})).toBeVisible();
 await expect(page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true})).toHaveAttribute("href",/^https:\/\/us-east-1\.console\.aws\.amazon\.com\/cloudformation\//);
 // An old report keeps the last confirmed steps.
 state.progress={...state.progress,received_at:new Date(Date.now()-240000).toISOString()};
 await refresh.click();
 await expect(page.getByRole("heading",{name:"Waiting for a fresh AWS update",exact:true})).toBeVisible();
 await expect(steps.getByText("Complete",{exact:true})).toHaveCount(2);
 // It asks for a current check in AWS, not the old report's retry.
 await expect(page.getByText("The last report, more than three minutes old, needed attention. Open ContinueSetup from your AWS setup stack Outputs to check the current state, and follow its instructions before any retry.",{exact:true})).toBeVisible();
 await expect(page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true})).toBeVisible();
 await expect(page.getByText(/Retry Finish setup|does not mean installation failed/)).toHaveCount(0);
 // The retry keeps them; this page can't see the AWS execution's start, so it
 // shows only the usual range, also after a reload.
 report("completing",{completed_steps:2});
 await refresh.click();
 for(const reloaded of [false,true]){
  if(reloaded)await page.reload();
  await expect(page.getByRole("heading",{name:"Finishing setup in AWS.",exact:true})).toBeVisible();
  await expect(steps.getByText("Complete",{exact:true})).toHaveCount(2);
  await expect(steps.locator("li.blocked")).toHaveCount(0);
  await expect(page.getByText("Usually about 9–14 minutes",{exact:true})).toBeVisible();
  await expect(page.getByRole("progressbar")).toHaveCount(0);
 }
});

for(const [reason,title,action] of [
 // An unknown or private code reaches MAR without a reason.
 [undefined,"Prepare AWS needs attention","Open ContinueSetup from your AWS setup stack Outputs and follow its recovery steps before any retry."],
 ["application_exists","MAR already exists in this AWS account","Open the existing MultiAgentReviewer stack’s Outputs → ManagementUrl in AWS. Don’t resume this setup or create another GitHub App."],
 ["connection_proof_conflict","MAR couldn’t confirm the original account link","Contact MAR support. Don’t create another GitHub App or repeatedly resume."],
])test(`${reason ?? "an unreported reason"} sends the guide to its safe recovery, not a resume`,async({page})=>{
 const state=await api(page);state.saved=true;
 const now=new Date().toISOString();state.progress={stage:"needs_attention",...(reason&&{reason}),sequence:1,observed_at:now,received_at:now};
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 await expect(page.getByRole("heading",{name:title,exact:true})).toBeVisible();
 const steps=page.getByRole("list",{name:"Installation progress"});
 await expect(steps.getByText("Complete",{exact:true})).toHaveCount(0);
 await expect(steps.locator("li.blocked")).toContainText("Prepare AWS");
 await expect(steps.getByText("Not complete",{exact:true})).toHaveCount(2);
 const guidance=page.locator(".journey-guidance");
 await expect(guidance.getByText(action,{exact:true})).toBeVisible();
 await expect(guidance).not.toContainText(/resume Prepare AWS|then resume|choose Resume/i);
 await expect(page.getByRole("button",{name:/resume/i})).toHaveCount(0);
 const setupStack=page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true});
 if(reason==="application_exists"){
  // The existing application's own stack, never the paused setup stack.
  await expect(page.getByRole("link",{name:"Open the MultiAgentReviewer stack in AWS ↗",exact:true})).toHaveAttribute("href","https://us-east-1.console.aws.amazon.com/cloudformation/home?region=us-east-1#/stacks?filteringText=MultiAgentReviewer&filteringStatus=active&viewNested=true");
  await expect(setupStack).toHaveCount(0);
  await expect(guidance).toContainText("This setup stays paused and doesn’t change the existing installation.");
 }else await expect(setupStack).toBeVisible();
});

test("signed-out retry returns through sign-in to the same saved setup without starting another",async({page})=>{
 const state=await api(page);state.saved=true;let signedIn=false;
 await page.route("**/api/account",r=>signedIn?r.fallback():r.fulfill({status:401,json:{error:"sign_in_required",message:"Sign in to continue."}}));
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 const link=page.getByRole("link",{name:"Sign in and continue",exact:true});
 await expect(link).toBeVisible();
 const target=new URL(await link.getAttribute("href"),origin).searchParams.get("redirect_url");
 expect(target).toBe(`/install?installation=${id}&step=continue`);
 signedIn=true;
 await page.goto(origin+target);
 await expect(page.getByRole("heading",{name:"Continue your saved AWS setup.",exact:true})).toBeVisible();
 expect(state.starts).toHaveLength(0);
});
test("unreported installation cleanup explains the missing AWS setup without retired CLI instructions",async({page})=>{
 await api(page);
 await page.route(`**/api/account/installations/${id}/cleanup`, r=>r.fulfill({json:{id,revision:0,status:"pending",selection:null,label:"My saved setup",aws_reported:false,created_at:"2026-10-21T12:00:00Z"}}));
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByText("Installation progress has not reported an AWS setup. Check the selected account before removing resources.",{exact:true})).toBeVisible();
 await expect(page.getByText("MultiAgentReviewerSetup",{exact:true})).toHaveCount(0);
 await expect(page.getByText("Use the AWS account and region selected for this installation.",{exact:false})).toBeVisible();
 await expect(page.locator(".cleanup-steps li").filter({has:page.getByRole("heading",{name:"Find the setup and stop its work",exact:true})}).getByText("MultiAgentReviewer",{exact:true})).toBeVisible();
 await expect(page.getByText("Stop a setup that started running",{exact:true})).toHaveCount(0);
});

test("returning after GitHub completion continues directly to the AWS dashboard",async({page,context})=>{
 const state=await api(page);state.saved=true;const token="s".repeat(43),sealed=handoff(token);
 await page.addInitScript(({id,token})=>sessionStorage.setItem("mar-install-launch:"+id,JSON.stringify({token,region:"us-east-1",release:"a".repeat(64),step:3,accountId:"012345678901",admin:"fixture",mode:"console"})),{id,token});
 state.report("confirm_installation");state.progress.handoff=sealed.valid;
 await context.route("https://*.lambda-url.*.on.aws/**",r=>r.fulfill({body:"AWS dashboard sign-in boundary",contentType:"text/html"}));
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 await expect(page.getByText("Step 2 of 3 · Connect GitHub",{exact:true})).toBeVisible();
 await page.getByRole("button",{name:"Continue ↗",exact:true}).click();
 await expect(page).toHaveURL(new URL(sealed.url).origin+"/");expect(context.pages()).toHaveLength(1);
});


test("unsupported installer response keeps AWS unopened and refuses old archive pins",async({page,context})=>{
 const state=await api(page);state.installerInterface=4;
 let awsRequests=0;
 await context.route("https://*.console.aws.amazon.com/**",r=>{awsRequests++;return r.fulfill({body:"unexpected AWS request"})});
 await page.goto(origin+"/install");await details(page);
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 await expect(page.getByRole("alert")).toBeVisible();
 expect(awsRequests).toBe(0);
 await expect(page.getByRole("heading",{name:"Approve MAR in your AWS account.",exact:true})).toBeVisible();
});
for (const direct of [false, true]) {
  test(direct ? "old installation continuation links redirect to the reported dashboard" : "unreported dashboard recovery opens the application Outputs tab", async ({ page }) => {
    await api(page);
    const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
    await page.route("**/api/account/installations", route => route.fulfill({ json: { installations: [{ id, label: "AWS installation", status: "connected", use: "noncommercial", revision: 1, created_at: "2026-10-21T12:00:00Z", aws_stage: "aws_complete", selection, cleanup_available: false, ...(direct ? { details: { github_account: { id: 42, login: "installed-org", type: "Organization" }, dashboard_url: dashboard } } : {}) }] } }));
    await page.route(dashboard, route => route.fulfill({ contentType: "text/html", body: "<h1>Installed workspace</h1>" }));
    await page.goto(origin + `/install?installation=${id}&step=continue`);
    if (direct) {
      await expect(page).toHaveURL(dashboard);
      await expect(page.getByRole("heading", { name: "Installed workspace" })).toBeVisible();
    } else {
      await expect(page.getByRole("link", { name: "Open dashboard link in AWS Outputs ↗" })).toHaveAttribute("href", "https://us-east-1.console.aws.amazon.com/cloudformation/home?region=us-east-1#/stacks/outputs?stackId=MultiAgentReviewer");
      await expect(page.getByText(/Homepage URL/)).toBeVisible();
      await expect(page.getByText(/Open update/)).toHaveCount(0);
      await expect(page.getByText(/has not reported its dashboard address yet/)).toBeVisible();
    }
  });
}

test("signed-out installation page links back to home instead of account", async ({ page }) => {
  await page.route("**/api/account", (r) =>
    r.fulfill({ status: 401, json: { error: "sign_in_required", message: "Sign in to continue." } }),
  );
  await page.goto(origin + "/install");
  await expect(page.getByRole("heading", { name: "First, sign in to MAR.", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "← Back to home", exact: true })).toHaveAttribute("href", "/");
  await expect(page.getByRole("link", { name: "← Your installations", exact: true })).toHaveCount(0);
});

for (const status of ["connected", "disconnected"]) {
  test(`repair and recovery link for ${status} installation shows dashboard and uninstall removal guidance without crashing`, async ({ page }) => {
    await api(page);
    const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
    await page.route("**/api/account/installations", (route) =>
      route.fulfill({
        json: {
          installations: [
            {
              id,
              label: "AWS installation",
              status,
              use: "commercial",
              revision: 1,
              created_at: "2026-10-21T12:00:00Z",
              aws_stage: "aws_complete",
              selection,
              cleanup_available: false,
              details: {
                github_account: { id: 42, login: "installed-org", type: "Organization" },
                dashboard_url: dashboard,
                lifecycle_url: "https://update123.lambda-url.us-east-1.on.aws/",
              },
            },
          ],
        },
      }),
    );
    await page.goto(origin + `/install?installation=${id}`);
    await expect(page).toHaveURL(origin + `/install?installation=${id}`);
    for (const [name, href] of [
      ["Open AWS dashboard ↗", dashboard],
      ["Open update ↗", "https://update123.lambda-url.us-east-1.on.aws/"],
    ]) {
      const link = page.getByRole("link", { name, exact: true });
      await expect(link).toHaveAttribute("href", href);
      await expect(link).toHaveAttribute("target", "_blank");
      await expect(link).toHaveAttribute("rel", "noopener noreferrer");
    }
    await expect(page.getByText(/Homepage URL/)).toBeVisible();
    await expect(page.getByText(/More options → Open review dashboard/)).toBeVisible();
    await expect(page.getByRole("heading", { name: "Uninstalled MAR from AWS?", exact: true })).toBeVisible();
    await expect(page.getByRole("link", { name: "Manage in Installations", exact: true })).toHaveAttribute("href", "/account#installations");
  });
}

test("continue link for disconnected installation does not auto-redirect to deleted dashboard and offers removal guidance", async ({ page }) => {
  await api(page);
  const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({
      json: {
        installations: [
          {
            id,
            label: "AWS installation",
            status: "disconnected",
            use: "commercial",
            revision: 1,
            created_at: "2026-10-21T12:00:00Z",
            aws_stage: "aws_complete",
            selection,
            cleanup_available: false,
            details: {
              github_account: { id: 42, login: "installed-org", type: "Organization" },
              dashboard_url: dashboard,
            },
          },
        ],
      },
    }),
  );
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await expect(page).toHaveURL(origin + `/install?installation=${id}&step=continue`);
  await expect(page.getByRole("heading", { name: "Manage or remove this installation.", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "Open AWS dashboard ↗", exact: true })).toHaveAttribute("href", dashboard);
  await expect(page.getByRole("link", { name: "Manage in Installations", exact: true })).toHaveAttribute("href", "/account#installations");
});

test("continue link for connection_incomplete installation with dashboard_url shows repair copy instead of dashboard link recovery", async ({ page }) => {
  await api(page);
  const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({
      json: {
        installations: [
          {
            id,
            label: "AWS installation",
            status: "connection_incomplete",
            use: "commercial",
            revision: 1,
            created_at: "2026-10-21T12:00:00Z",
            aws_stage: "aws_complete",
            selection,
            cleanup_available: false,
            details: {
              github_account: { id: 42, login: "installed-org", type: "Organization" },
              dashboard_url: dashboard,
            },
          },
        ],
      },
    }),
  );
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await expect(page.getByRole("heading", { name: "Repair or remove this installation.", exact: true })).toBeVisible();
  await expect(page.getByText(/Open the existing AWS dashboard if MAR is still deployed, or disconnect and remove this saved entry/)).toBeVisible();
  await expect(page.getByText(/Recover your dashboard link\.|has not reported its dashboard address yet/)).toHaveCount(0);
  await expect(page.getByRole("link", { name: "Open AWS dashboard ↗", exact: true })).toHaveAttribute("href", dashboard);
  await expect(page.getByText(/open Installations, choose Disconnect, and then choose Remove/)).toBeVisible();
});

test("cleanup-available unfinished installation offers Clean up setup instead of Disconnect then Remove", async ({ page }) => {
  await api(page);
  const dashboard = "https://workspace123.lambda-url.us-east-1.on.aws/";
  let withDashboard = false;
  await page.route("**/api/account/installations", (route) =>
    route.fulfill({
      json: {
        installations: [
          {
            id,
            label: "AWS installation",
            status: "connection_incomplete",
            use: "commercial",
            revision: 1,
            created_at: "2026-10-21T12:00:00Z",
            aws_stage: "aws_complete",
            selection,
            cleanup_available: true,
            ...(withDashboard
              ? {
                  details: {
                    github_account: { id: 42, login: "installed-org", type: "Organization" },
                    dashboard_url: dashboard,
                  },
                }
              : {}),
          },
        ],
      },
    }),
  );
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await expect(page.getByRole("heading", { name: "Recover your dashboard link.", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "Clean up setup", exact: true })).toHaveAttribute("href", `/install?installation=${id}&step=cleanup`);
  await expect(page.getByRole("link", { name: "Manage in Installations", exact: true })).toHaveAttribute("href", "/account#installations");
  await expect(page.getByText(/open Clean up setup to release this AWS account ID/)).toBeVisible();
  await expect(page.getByText(/choose Disconnect/)).toHaveCount(0);

  withDashboard = true;
  await page.reload();
  await expect(page.getByRole("heading", { name: "Repair or remove this installation.", exact: true })).toBeVisible();
  await expect(page.getByText(/clean up this unfinished setup if you already uninstalled it from AWS/)).toBeVisible();
  await expect(page.getByRole("link", { name: "Clean up setup", exact: true })).toHaveAttribute("href", `/install?installation=${id}&step=cleanup`);
  await expect(page.getByText(/choose Disconnect/)).toHaveCount(0);
});

test("aws_complete resolves reported dashboard_url in a fresh tab and queues Refresh status lookups", async ({ page }) => {
  await api(page);
  const dashboard = "https://workspace456.lambda-url.us-east-1.on.aws/";
  let reportedDashboard = false;
  let installationsRequests = 0;
  let releaseHeldLookup;
  const heldLookup = new Promise((resolve) => {
    releaseHeldLookup = resolve;
  });
  const now = new Date().toISOString();
  await page.route("**/api/account/installations", async (route) => {
    const requestNumber = ++installationsRequests;
    const isInitialDashboardLookup = requestNumber === 2;
    if (isInitialDashboardLookup) await heldLookup;
    const includeDashboard = !isInitialDashboardLookup && reportedDashboard;
    return route.fulfill({
      json: {
        installations: [
          {
            id,
            label: "AWS installation",
            status: "unlinked",
            use: "commercial",
            revision: 1,
            created_at: "2026-10-21T12:00:00Z",
            aws_stage: "aws_complete",
            selection,
            cleanup_available: false,
            ...(includeDashboard
              ? {
                  details: {
                    github_account: { id: 42, login: "installed-org", type: "Organization" },
                    dashboard_url: dashboard,
                  },
                }
              : {}),
          },
        ],
      },
    });
  });
  await page.route(`**/api/account/installations/${id}/progress`, (route) =>
    route.fulfill({
      json: {
        server_time: now,
        progress: {
          stage: "aws_complete",
          completed_steps: 3,
          sequence: 9,
          observed_at: now,
          received_at: now,
        },
      },
    }),
  );

  // Without reported dashboard_url, falls back to AWS setup stack link while initial lookup is in flight.
  await page.goto(origin + `/install?installation=${id}&step=continue`);
  await expect(page.getByRole("heading", { name: "Your AWS resources are ready.", exact: true })).toBeVisible();
  await expect.poll(() => installationsRequests).toBeGreaterThanOrEqual(2);
  await expect(page.getByRole("link", { name: "Open the setup stack in AWS ↗", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: /Open your MAR dashboard/ })).toHaveCount(0);

  // Clicking Refresh status while the first dashboard lookup is still pending queues a follow-up lookup
  // that runs automatically when the first empty response finishes and promotes the direct dashboard CTA.
  const lookupsBefore = installationsRequests;
  reportedDashboard = true;
  const refreshButton = page.getByRole("button", { name: "Refresh status", exact: true });
  const refreshResponse = page.waitForResponse(`**/api/account/installations/${id}/progress`);
  await refreshButton.click();
  await refreshResponse;
  await expect(refreshButton).toHaveAttribute("aria-disabled", "false");
  releaseHeldLookup();
  await expect.poll(() => installationsRequests).toBeGreaterThan(lookupsBefore);
  const dashLink = page.getByRole("link", { name: "Open your MAR dashboard (opens in a new tab)", exact: true });
  await expect(dashLink).toBeVisible();
  await expect(dashLink).toHaveAttribute("href", dashboard);
  await expect(dashLink).toHaveAttribute("target", "_blank");
});
