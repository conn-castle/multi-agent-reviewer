import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { readFileSync, mkdtempSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { join, resolve } from "node:path";
const root = resolve(import.meta.dirname, ".."),
  { build } = createRequire(
    new URL("../website/package.json", import.meta.url),
  )("esbuild");
let server, origin;
test.beforeAll(async () => {
  const directory = mkdtempSync(
      join(root, ".agent-layer/tmp/installation-intro-browser-"),
    ),
    outfile = join(directory, "app.js");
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
  await new Promise((done) => server.close(done));
});

const id="c39b4041-1eb8-4811-9654-23ebd3e24a43";
const selection={administrator:{id:123,login:"fixture"},awsAccountId:"012345678901",region:"us-east-1"};
async function api(page){
 const state={saved:false,removed:false,starts:[],reads:0,progress:null,removeStatus:200};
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
 await page.route("**/api/account/install",r=>{state.starts.push(r.request().postDataJSON());state.saved=true;return r.fulfill({json:{installation_id:id,token:"d".repeat(43),installer_interface:4,revision:0,release_id:"a".repeat(64),worker_sha256:"b".repeat(64),bundle_sha256:"c".repeat(64),template_url:"https://assets.s3.us-east-1.amazonaws.com/starter.json",created_at:installation().created_at,selection}})});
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
 const dir=mkdtempSync(join(root,".agent-layer/tmp/setup-handoff-current-"));
 const result=spawnSync("go",["test","-tags=browserfixture","./internal/browserinstall","-run","^TestWriteSetupHandoffFixture$","-count=1"],{cwd:root,encoding:"utf8",timeout:30000,env:{...process.env,MAR_BROWSER_FIXTURE_DIR:dir,MAR_HANDOFF_TOKEN:token,MAR_HANDOFF_INSTALLATION:id,MAR_HANDOFF_RELEASE:"a".repeat(64),MAR_HANDOFF_REGION:selection.region}});
 expect(result.status,result.stdout+result.stderr).toBe(0);
 return JSON.parse(readFileSync(join(dir,"handoff.json"),"utf8"));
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
 expect(decodeURIComponent(aws.url())).toContain("param_ExpectedAWSAccount=012345678901");const params=new URLSearchParams(new URL(aws.url()).hash.split("?")[1]);const sealed=handoff(params.get("param_SetupToken"));await aws.close();
 await expect(page.getByRole("heading",{name:"Approve setup in the AWS tab.",exact:true})).toBeVisible();
 expect(state.starts).toEqual([{use:"noncommercial",confirmed:true,admin_id:123,region:"us-east-1",aws_account_id:"012345678901"}]);
 await page.reload();await expect(page.getByRole("heading",{name:"Approve setup in the AWS tab.",exact:true})).toBeVisible();expect(state.starts).toHaveLength(1);
 state.report("installing");await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Preparing your MAR dashboard.",exact:true})).toBeVisible();
 await expect(page.getByRole("progressbar")).toBeVisible();
 await page.clock.install();await page.clock.fastForward(6000);
 await expect(page.getByRole("button",{name:"Refresh status",exact:true})).toBeVisible();
 state.report("github_setup");state.progress.handoff=sealed.valid;await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Your MAR dashboard is ready.",exact:true})).toBeVisible();
 await expect(page.getByText("Step 1 of 3 · Prepare AWS",{exact:true})).toBeVisible();
 await expect(page.getByRole("button",{name:"Continue →",exact:true})).toBeEnabled();
 const checked=state.reads;await page.clock.fastForward(60000);expect(state.reads).toBe(checked);
 await expect(page).toHaveURL(`${origin}/install?installation=${id}&step=continue`);
});

test("invalid SSO details and duplicate AWS destinations retain the form and offer the existing setup",async({page})=>{
 const state=await api(page);await page.goto(origin+"/install");await details(page);
 await page.getByRole("combobox",{name:"How do you sign in to AWS?",exact:true}).selectOption("sso");
 await page.getByRole("textbox",{name:"AWS access portal URL",exact:true}).fill("https://attacker.example/start");
 await page.getByRole("button",{name:"Continue",exact:true}).click();expect(state.starts).toHaveLength(0);await expect(page.getByRole("alert")).toBeVisible();
 await page.getByRole("textbox",{name:"AWS access portal URL",exact:true}).fill("https://example.awsapps.com/start");
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 await expect(page.getByText(/Sign in through your AWS access portal.*example.awsapps.com/)).toBeVisible();
 expect(state.starts).toHaveLength(0);
 await page.getByRole("button",{name:"Edit details",exact:true}).click();
 await page.getByRole("combobox",{name:"How do you sign in to AWS?",exact:true}).selectOption("console");
 await page.getByRole("button",{name:"Continue",exact:true}).click();
 await page.route("**/api/account/install",r=>r.fulfill({status:409,json:{error:"installation_exists",installation_id:id,message:"This AWS account already has a saved setup. Continue that installation."}}));
 await page.getByRole("button",{name:"Open AWS ↗",exact:true}).click();
 await expect(page.getByRole("alert")).toContainText("already has a saved setup");
 await expect(page.getByRole("link",{name:"Continue existing installation",exact:true})).toHaveAttribute("href",`/install?installation=${id}&step=continue`);
});

test("cleanup gives scoped AWS instructions, retains failed removal, and keeps the receipt available after reload on mobile",async({page})=>{
 await page.setViewportSize({width:390,height:844});const state=await api(page);state.saved=true;
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByRole("heading",{name:"Clean up an unfinished setup.",exact:true})).toBeVisible();
 await expect(page.getByRole("link",{name:"Open the setup stack in AWS ↗",exact:true})).toHaveAttribute("href",/us-east-1.*MultiAgentReviewerSetup/);
 await expect(page.getByLabel("Cleanup destination").getByText(selection.awsAccountId,{exact:true})).toBeVisible();
 await expect(page.getByRole("button",{name:"Remove setup from MAR",exact:true})).toBeDisabled();
 await page.getByRole("radio",{name:"No, I only opened AWS",exact:true}).check();
 await expect(page.getByRole("heading",{name:"You can remove this saved setup.",exact:true})).toBeVisible();
 await page.getByRole("checkbox",{name:/I understand that I’m responsible/}).check();state.removeStatus=503;
 await page.getByRole("button",{name:"Remove setup from MAR",exact:true}).click();await expect(page.getByRole("alert")).toContainText("could not be confirmed");expect(state.removed).toBe(false);
 state.removeStatus=200;await page.getByRole("button",{name:"Remove setup from MAR",exact:true}).click();
 await expect(page.getByRole("heading",{name:"Setup removed from MAR.",exact:true})).toBeVisible();
 await page.reload();await expect(page.getByRole("heading",{name:"Setup removed from MAR.",exact:true})).toBeVisible();
 await expect(page.getByRole("heading",{name:"Remove resources AWS kept",exact:true})).toBeVisible();
 expect(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth)).toBe(true);
});

test("only a fresh authenticated handoff for this browser enables Continue and it navigates in the installation tab",async({page,context})=>{
 const state=await api(page);state.saved=true;const token="s".repeat(43),sealed=handoff(token);
 await page.addInitScript(({id,token})=>{if(location.pathname==="/install")sessionStorage.setItem("mar-install-launch:"+id,JSON.stringify({token,region:"us-east-1",release:"a".repeat(64),step:3,accountId:"012345678901",admin:"fixture",mode:"console"}))},{id,token});
 state.report("github_setup");state.progress.handoff=sealed.invalid.tampered;
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 const proceed=page.getByRole("button",{name:"Continue →",exact:true});
 for(const invalid of Object.values(sealed.invalid)){
  state.report("github_setup");state.progress.handoff=invalid;
  await page.getByRole("button",{name:"Refresh status",exact:true}).click();
  await expect(proceed).toBeDisabled();await expect(page.getByText(/couldn’t verify the AWS setup link/)).toBeVisible();
 }

 state.report("github_setup");state.progress.handoff=sealed.expired;
 await page.getByRole("button",{name:"Refresh status",exact:true}).click();
 await expect(proceed).toBeDisabled();await expect(page.getByText(/private setup link expired/)).toBeVisible();
 state.report("github_setup");state.progress.handoff=sealed.valid;
 await page.getByRole("button",{name:"Refresh status",exact:true}).click();await expect(proceed).toBeEnabled();
 const tabs=context.pages().length;await context.route("https://*.lambda-url.*.on.aws/**",r=>r.fulfill({body:"Customer AWS boundary",contentType:"text/html"}));
 await proceed.click();await expect(page).toHaveURL(sealed.url);expect(context.pages()).toHaveLength(tabs);
});

test("AWS-reported setup always shows resource cleanup instructions",async({page})=>{
 const state=await api(page);state.saved=true;state.report("installing");
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByText("AWS reported progress for this setup. Follow these cleanup steps before starting again.",{exact:true})).toBeVisible();
 await expect(page.getByRole("radio",{name:"No, I only opened AWS",exact:true})).toHaveCount(0);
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
test("CLI cleanup stops the local installer and points to its application stack",async({page})=>{
 await api(page);
 await page.route(`**/api/account/installations/${id}/cleanup`, r=>r.fulfill({json:{id,revision:0,status:"pending",selection:null,label:"My CLI setup",aws_reported:false,created_at:"2026-10-21T12:00:00Z"}}));
 await page.goto(`${origin}/install?installation=${id}&step=cleanup`);
 await expect(page.getByText("Stop the local MAR installer in your terminal before deleting AWS resources.",{exact:true})).toBeVisible();
 await expect(page.getByText("MultiAgentReviewerSetup",{exact:true})).toHaveCount(0);
 await page.getByRole("combobox",{name:"Where did you run the installer?",exact:true}).selectOption("us-east-1");
 await expect(page.getByRole("link",{name:"Open the application stack in AWS ↗",exact:true})).toHaveAttribute("href",/MultiAgentReviewer/);
 await expect(page.getByText("Stop a setup that started running",{exact:true})).toHaveCount(0);
});

test("returning after GitHub completion continues directly to the AWS dashboard",async({page,context})=>{
 const state=await api(page);state.saved=true;const token="s".repeat(43),sealed=handoff(token);
 await page.addInitScript(({id,token})=>sessionStorage.setItem("mar-install-launch:"+id,JSON.stringify({token,region:"us-east-1",release:"a".repeat(64),step:3,accountId:"012345678901",admin:"fixture",mode:"console"})),{id,token});
 state.report("confirm_installation");state.progress.handoff=sealed.valid;
 await context.route("https://*.lambda-url.*.on.aws/**",r=>r.fulfill({body:"AWS dashboard sign-in boundary",contentType:"text/html"}));
 await page.goto(`${origin}/install?installation=${id}&step=continue`);
 await expect(page.getByText("Step 2 of 3 · Connect GitHub",{exact:true})).toBeVisible();
 await page.getByRole("button",{name:"Continue →",exact:true}).click();
 await expect(page).toHaveURL(new URL(sealed.url).origin+"/");expect(context.pages()).toHaveLength(1);
});
