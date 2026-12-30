# Public progress surface with its own setup-token cookie, CSRF and CSP.
import html
import secrets
import uuid
from urllib.parse import urlsplit
from http.cookies import SimpleCookie

COOKIE = "__Host-mar-install-progress"


def renewal_record(c, create=False):
    identity = uuid.uuid5(uuid.NAMESPACE_URL, c["execution"] + ":download")
    for _ in range(128):
        key = "renewal/" + str(identity)
        saved = read(key)
        if saved is None:
            if not create:
                return None, None
            saved = {"id": str(uuid.uuid4()), "secret": secrets.token_urlsafe(32), "expires": int(time.time()) + 600}
            if not write(key, saved):
                saved = read(key)
        # The SSM reservation slot is deterministic and private. The public
        # request is a random v4 UUID, matching the vendor machine contract.
        next_identity = uuid.uuid5(identity, "next:" + saved["secret"])
        if saved["expires"] > time.time():
            if not saved.get("denied"):
                return key, saved
            if not create and read("renewal/" + str(next_identity)) is None:
                return key, saved
        identity = next_identity
    raise RuntimeError("Download renewal history exceeds its safety bound")


class RenewalProofMissing(RuntimeError):
    # Immutable controls without a valid proof: retrying cannot repair them.
    message = "These AWS installation controls cannot request download renewal. Contact MAR support; AWS work is retained."


def request_renewal(c):
    # The immutable controls carry the proof derived at Create from the original
    # download authorization; this function never holds that bearer itself.
    proof = c.get("renewal_proof")
    if not isinstance(proof, str) or not TOKEN.fullmatch(proof):
        raise RenewalProofMissing(RenewalProofMissing.message)
    key, saved = renewal_record(c, True)
    status, value, _ = vendor("renewal", {"request_id": saved["id"], "installation_id": c["installation"], "release_id": c["release"], "claim_digest": hashlib.sha256(saved["secret"].encode()).hexdigest(), "renewal_proof": proof})
    # MAR has no verifier for this proof; retrying cannot change that.
    if status == 401 and value.get("error") == "renewal_proof":
        raise RenewalProofMissing(RenewalProofMissing.message)
    if status != 201 or value.get("request_id") != saved["id"] or value.get("approval_url") != VENDOR + "/account/download-renewal?id=" + saved["id"]:
        raise RuntimeError("Download request was not confirmed. Retry this same action; AWS work is retained.")
    saved["registered"] = True
    write(key, saved, True)
    return value["approval_url"]


def manual_renewal():
    arn = read("setup-renewal-execution")
    if arn is None:
        return None
    prefix = os.environ["MAR_INSTALL_WORKFLOW"].replace(":stateMachine:", ":execution:") + ":"
    if not isinstance(arn, str) or not arn.startswith(prefix) or not re.fullmatch(r"[A-Za-z0-9_-]{1,80}", arn[len(prefix):]):
        raise RuntimeError("AWS setup renewal execution identity is invalid")
    state = describe(arn)
    if state is None:
        raise RuntimeError("AWS setup renewal start is unconfirmed. Inspect that exact execution before resuming.")
    return state


def resume(c, exact=None, phase=lambda *_: None):
    # Once endpoints are verified, later phases belong to the authenticated
    # dashboard. This public setup authority cannot start github/complete.
    if read("bootstrap-outcome"):
        return None
    renewal = manual_renewal()
    if renewal and renewal["status"] == "RUNNING":
        return renewal["executionArn"]
    if exact:
        state = describe(exact)
        if state is None:
            phase("launch_installation_workflow", exact)
            return start_exact(exact)
        return exact
    arn, state = latest_bootstrap(c, True)
    if state is not None and state["status"] == "RUNNING":
        return arn
    phase("launch_installation_workflow", arn)
    return start_exact(arn)


def check_renewal(c, phase=lambda *_: None):
    key, saved = renewal_record(c)
    if not saved:
        return "expired"
    if saved.get("denied"):
        return "denied"
    if saved.get("delivered"):
        return "ready"
    if saved.get("execution"):
        resume(c, saved["execution"], phase)
        return "ready"
    status, value, _ = vendor("renewal", {"request_id": saved["id"], "claim_secret": saved["secret"]})
    if status == 202 and value.get("status") == "pending":
        return "pending"
    if status in [403, 410]:
        saved["denied"] = True
        write(key, saved, True)
        return "expired"
    if status != 200 or value.get("status") != "ready" or value.get("installation_id") != c["installation"] or value.get("release_id") != c["release"] or not TOKEN.fullmatch(value.get("token", "")) or not isinstance(value.get("expires_at"), int) or not time.time() < value["expires_at"] <= time.time() + 8 * 3600 + 60:
        raise RuntimeError("Fresh download delivery is unconfirmed. Retry the same request; no AWS work was replaced.")
    # Persist the private bearer before recording/starting the deterministic
    # execution. Repeat claims return the same bearer after a lost response.
    phase("commit_download_renewal")
    write("download-authorization", {key: value[key] for key in ["token", "installation_id", "release_id", "expires_at"]}, True)
    if setup_link(c):
        saved["delivered"] = True
        write(key, saved, True)
        return "ready"
    renewal = manual_renewal()
    if renewal and renewal["status"] == "RUNNING":
        # Continue private polling until that exact workflow finishes. The
        # persisted fresh grant can already be used by its loader/preflight.
        return "pending"
    arn, _ = latest_bootstrap(c, True)
    saved["execution"] = arn
    write(key, saved, True)
    resume(c, arn, phase)
    return "ready"


def setup_link(c):
    saved = read("bootstrap-outcome")
    if saved is None:
        return None
    if saved.get("release") != c["release"] or saved.get("installation") != c["installation"]:
        raise RuntimeError("Dashboard readiness does not match the frozen installation")
    url = urlsplit(saved.get("management_url", ""))
    region = os.environ["AWS_REGION"]
    if url.scheme != "https" or not re.fullmatch(r"[a-z0-9]+\.lambda-url\." + re.escape(region) + r"\.on\.aws", url.netloc) or url.path not in ["", "/"] or url.query or url.fragment:
        raise RuntimeError("Verified dashboard URL is invalid")
    return url.geturl().rstrip("/") + "/setup?token=" + os.environ["MAR_SETUP_TOKEN"]


def page(nonce, content, csrf="", active=False, pending=False, attention=False):
    # Clear fragments synchronously before fetching, refreshing or navigating.
    script = '''const fragment = new URLSearchParams(location.hash.slice(1));
const token = fragment.get('token');
if (location.hash) history.replaceState(null, '', location.pathname);
async function post(path) {
  const response = await fetch(path, {method:'POST',headers:{'Content-Type':'application/json','X-MAR-CSRF':document.body.dataset.csrf},body:'{}'});
  if (!response.ok) { document.getElementById('notice').textContent = await response.text(); return false; }
  return true;
}
if (token) {
  fetch('/session', {method:'POST',headers:{'Content-Type':'application/json','X-MAR-Setup':'1'},body:JSON.stringify({token})}).then(response => {
    if (response.ok) location.replace('/'); else document.getElementById('notice').textContent='This setup link is invalid or expired. Reopen ContinueSetup in AWS; renew setup authority through the AWS workflow if expired.';
  }).catch(() => { document.getElementById('notice').textContent='Setup access could not be confirmed. Reopen ContinueSetup in AWS.'; });
} else {
  for (const button of document.querySelectorAll('button[data-action]')) button.addEventListener('click', async () => { button.disabled=true; try { if (await post(button.dataset.action)) location.reload(); } finally { button.disabled=false; } });
'''
    if pending:
        script += "setTimeout(async () => { if (await post('/check')) location.reload(); }, 5000);"
    elif active:
        script += "setTimeout(() => location.reload(), 10000);"
    script += "}"
    title = "Setup needs attention." if attention else ("AWS setup is running." if active else "Continue your installation.")
    loader = '<span class="spinner" aria-hidden="true"></span>' if active else ""
    region = os.environ["AWS_REGION"]
    console = "https://" + region + ".console.aws.amazon.com/"
    recovery_links = ('<nav class="recovery-links" aria-label="AWS setup recovery"><a target="_blank" rel="noopener noreferrer" href="' + console + 'states/home?region=' + region + '">Find installation workflow ↗</a>'
                      '<a target="_blank" rel="noopener noreferrer" href="' + console + 'codesuite/codebuild/projects/MultiAgentReviewerInstaller/history?region=' + region + '">Open build logs ↗</a>'
                      '<a target="_blank" rel="noopener noreferrer" href="' + console + 'cloudformation/home?region=' + region + '#/stacks/stackinfo?stackId=MultiAgentReviewerSetup">Open setup stack ↗</a></nav>')
    # CSRF material is supplied only after the setup cookie was verified.
    account_context = '<p class="quiet-note">AWS account ' + html.escape(os.environ["MAR_EXPECTED_ACCOUNT"]) + ' · ' + html.escape(region) + '</p>' if csrf else ""
    checked = datetime.now(timezone.utc).strftime("%H:%M:%S UTC")
    status_footer = '<div class="status-footer"><p class="muted" aria-live="off">Checked ' + checked + (' · Updates automatically' if active or pending else '') + '</p><a class="text-button" href="/">↻ Refresh status</a></div>'
    extra_css = '.panel>h2{display:flex;align-items:center;gap:12px;font:400 32px/1.2 var(--serif);margin:0 0 20px}@media(max-width:700px){.panel>h2{align-items:flex-start}}.site-label{max-width:260px}.panel p{overflow-wrap:anywhere}.panel button{margin:8px 12px 8px 0}.panel>a{display:inline-block;margin:8px 12px 16px 0}#notice:empty{display:none}'
    return f'''<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>MAR installation progress</title><link rel="icon" href="{JOURNEY_LOGO}" type="image/svg+xml">
<style nonce="{nonce}">{JOURNEY_CSS}{extra_css}</style></head>
<body class="aws-wizard" data-csrf="{html.escape(csrf, quote=True)}">
<header><span class="brand"><img src="{JOURNEY_LOGO}" alt="" width="58" height="58"><span class="wordmark"><span>multi-agent</span><span>reviewer</span></span></span>
<span class="site-context"><span class="site-label">Your AWS account</span><a href="{VENDOR}/account#installations" target="_blank" rel="noopener noreferrer">Your installations ↗</a></span></header>
<main><p class="overline">Your AWS installation</p><h1>Installation progress</h1>
<p class="intro">Continue your saved setup, or recover a step that needs attention. Your AWS work is kept.</p>{account_context}
<section class="panel" aria-label="AWS setup recovery"><p class="step-label">Prepare AWS → Connect GitHub → Finish setup</p>
<h2>{loader}{title}</h2><p id="notice" role="status"></p>{content}{recovery_links}{status_footer}</section></main>
<footer><div><span>Multi-Agent Reviewer</span><span>Runs in your AWS account. Your credentials stay there.</span></div></footer>
<script nonce="{nonce}">{script}</script></body></html>'''



def handler(event, _context):
    request = event.get("requestContext", {})
    mode = {"/": "page", "/session": "session", "/resume": "resume",
            "/renew": "renew", "/check": "check"}.get(event.get("rawPath", "/"), "unknown")
    def phase(operation, execution=None):
        work_log("installer_progress", operation, _context, mode=mode,
                 http_request=request.get("requestId"), execution=execution)
    if request.get("http", {}).get("method") == "POST" and mode in ("session", "resume", "renew"):
        phase("invocation_start")
    nonce = secrets.token_urlsafe(24)
    headers = {"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff", "Content-Security-Policy": "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'nonce-" + nonce + "'; img-src data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"}
    def reply(status, body):
        if event.get("requestContext", {}).get("http", {}).get("method") == "GET" and event.get("rawPath", "/") == "/" and not body.startswith("<!doctype html>"):
            body = page(nonce, '<p role="alert">' + html.escape(body) + '</p>', attention=status >= 400)
        return {"statusCode": status, "headers": headers, "body": body}
    try:
        method = event["requestContext"]["http"]["method"]
        path = event.get("rawPath", "/")
        supplied = {key.lower(): value for key, value in event.get("headers", {}).items()}
        domain = event["requestContext"]["domainName"]
        if not re.fullmatch(r"[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.on\.aws", domain) or supplied.get("host") != domain or event.get("rawQueryString"):
            return reply(400, "Invalid progress request.")
        attempt = read("attempt")
        if not attempt or attempt.get("expires", 0) <= time.time():
            return reply(403, page(nonce, '<p>Setup access is missing or expired after 24 hours. In the AWS console, confirm no installation execution is running, then start the existing workflow with <code>{"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}</code>. This renews setup access only; reopen ContinueSetup, then renew downloads if needed. Never change the approved administrator or release.</p>'))
        if method == "POST":
            if supplied.get("origin") != "https://" + domain or supplied.get("content-type", "").split(";")[0] != "application/json" or event.get("isBase64Encoded") or len(event.get("body") or "") > 4096:
                return reply(403, "Invalid progress request origin or body.")
        if path == "/session" and method == "POST":
            body = json.loads(event.get("body") or "{}")
            token = body.get("token", "")
            if set(body) != {"token"} or supplied.get("x-mar-setup") != "1" or not TOKEN.fullmatch(token) or not hmac.compare_digest(digest(token), attempt["digest"]):
                return reply(403, "Invalid setup authorization.")
            headers["Set-Cookie"] = COOKIE + "=" + token + "; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=" + str(max(0, int(attempt["expires"] - time.time())))
            return reply(200, "Setup access confirmed.")
        cookies = SimpleCookie()
        cookies.load("; ".join(event.get("cookies", [])))
        token = cookies[COOKIE].value if COOKIE in cookies else ""
        authorized = TOKEN.fullmatch(token) and hmac.compare_digest(digest(token), attempt["digest"])
        if not authorized:
            return reply(200 if method == "GET" and path == "/" else 403, page(nonce, "<p>Open ContinueSetup in your AWS setup stack Outputs to authorize progress access.</p>"))
        c = control()
        csrf = hmac.new(token.encode(), b"mar-install-progress-csrf", hashlib.sha256).hexdigest()
        if method == "POST":
            if not hmac.compare_digest(supplied.get("x-mar-csrf", ""), csrf) or json.loads(event.get("body") or "{}") != {}:
                return reply(403, "Invalid progress action.")
            if path == "/resume":
                resume(c, phase=phase)
            elif path == "/renew":
                phase("register_download_renewal")
                request_renewal(c)
            elif path == "/check":
                check_renewal(c, phase)
            else:
                return reply(404, "Unknown progress action.")
            return reply(200, "Progress action accepted.")
        if method != "GET" or path != "/":
            return reply(404, "Unknown progress page.")
        state = read("progress")
        if not state or state.get("release") != c["release"]:
            return reply(503, "Installation progress is unavailable. Inspect the AWS workflow; missing progress is not installation completion.")
        arn, execution = latest_bootstrap(c)
        renewal_execution = manual_renewal()
        if renewal_execution and renewal_execution["status"] == "RUNNING":
            execution = renewal_execution
        link = setup_link(c)
        content = '<p>' + html.escape(state.get("message", "")) + '</p>'
        if state.get("retry_at"):
            content += '<p>Next automatic retry: ' + html.escape(state["retry_at"]) + '</p>'
        active = bool(execution and execution["status"] == "RUNNING")
        if link:
            content += '<p>AWS dashboard endpoints are verified. Continue GitHub setup and sign in as the AWS-approved administrator to complete installation.</p><a href="' + html.escape(link, quote=True) + '">Continue GitHub setup</a>'
            active = False
        elif active:
            content += '<p>AWS work is active, including any scheduled wait. Closing this browser does not cancel it.</p>'
        else:
            content += '<p>The application is not yet verified ready. Check the AWS workflow and build logs below before resuming.</p>'
            if state.get("reason") != "download_expired":
                content += '<button data-action="/resume">Resume installation</button>'
        key, renewal = renewal_record(c)
        pending = bool(renewal and renewal.get("registered") and not renewal.get("execution") and not renewal.get("delivered") and not renewal.get("denied"))
        if pending:
            content += '<p>Awaiting owner approval. This request expires in about ' + str(max(0, int((renewal["expires"] - time.time()) / 60))) + ' minutes.</p><a target="_blank" rel="noreferrer noopener" href="' + VENDOR + '/account/download-renewal?id=' + renewal["id"] + '">Renew download access in MAR</a><button data-action="/check">Check download approval</button>'
        else:
            if renewal and renewal.get("denied"):
                content += '<p>The download renewal was declined or expired. Choose Renew download access to create a new request; your AWS work is retained.</p>'
            content += '<details' + (' open' if state.get("reason") == "download_expired" else '') + '><summary>Download access expired?</summary><p>Approve fresh download access with your normal MAR sign-in. Your existing AWS work and original approval are kept.</p><button class="secondary" data-action="/renew">Renew download access</button></details>'
        content += '<p class="quiet-note">Closing this tab does not cancel your setup. Continue later from Your installations or your AWS setup stack’s ContinueSetup output.</p>'
        return reply(200, page(nonce, content, csrf, active, pending, attention=state.get("phase") in ["paused", "failed"]))
    except RenewalProofMissing:
        # Deterministic, so it gets the fixed support action instead of retry.
        app_log.error(json.dumps({"event": "installer_progress_failed", "error_code": "renewal_proof_missing"}))
        return reply(409, RenewalProofMissing.message)
    except Exception as error:
        # Never expose exceptions, upstream bodies, cookies, bearer or claim values.
        app_log.error(json.dumps({"event": "installer_progress_failed", "error_type": type(error).__name__}))
        return reply(503, "Installation action could not be confirmed. Retry the same action to reconcile it; inspect AWS workflow logs if it persists. Existing work is retained.")
