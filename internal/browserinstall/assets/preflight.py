# Private short workflow tasks. No deployment authority and no billable waits.
import secrets
from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest


def normalize(value, arn):
    prefix = os.environ["MAR_INSTALL_WORKFLOW"].replace(":stateMachine:", ":execution:") + ":"
    if not isinstance(arn, str) or not arn.startswith(prefix) or not re.fullmatch(r"[A-Za-z0-9_-]{1,80}", arn[len(prefix):]):
        raise RuntimeError("Invalid execution binding")
    if not isinstance(value, dict) or set(value) - {"env"}:
        raise RuntimeError("Unsupported workflow input")
    variables = {}
    allowed = {"MAR_BROWSER_PHASE", "MAR_INSTALL_EXECUTION", "MAR_CFN_REQUEST_ID"}
    for item in value.get("env", []):
        if not isinstance(item, dict) or set(item) != {"Name", "Value", "Type"} or item["Name"] not in allowed or item["Name"] in variables or item["Type"] != "PLAINTEXT" or not isinstance(item["Value"], str):
            raise RuntimeError("Unsupported workflow environment override")
        variables[item["Name"]] = item["Value"]
    phase = variables.get("MAR_BROWSER_PHASE", "bootstrap")
    request = variables.get("MAR_CFN_REQUEST_ID", arn.rsplit(":", 1)[1])
    if phase not in ["bootstrap", "github", "complete"] or not re.fullmatch(r"[A-Za-z0-9_-]{1,100}", request) or variables.get("MAR_INSTALL_EXECUTION", arn) != arn:
        raise RuntimeError("Invalid workflow phase or request binding")
    return {"phase": phase, "request": request, "execution": arn, "count": 0, "started": int(time.time()), "env": [
        {"Name": "MAR_BROWSER_PHASE", "Value": phase, "Type": "PLAINTEXT"},
        {"Name": "MAR_CFN_REQUEST_ID", "Value": request, "Type": "PLAINTEXT"},
        {"Name": "MAR_INSTALL_EXECUTION", "Value": arn, "Type": "PLAINTEXT"}]}


def pause(c, code, message):
    progress("paused", message, c["release"], reason=code, execution=c["execution"])
    return {"status": "paused"}


def connection_secret():
    name = "/multi-agent-reviewer/license/setup-link/" + os.environ["MAR_INSTALLATION_ID"]
    client = aws_client("ssm")
    try:
        parameter = client.get_parameter(Name=name, WithDecryption=True)["Parameter"]
        if parameter.get("Type") != "SecureString":
            raise RuntimeError("Private account-link authorization is not encrypted")
        value = parameter["Value"]
    except ClientError as error:
        if error.response["Error"]["Code"] != "ParameterNotFound":
            log_aws("SSM.ReadSetupLink", error)
            raise RuntimeError("Private account-link authorization could not be read") from None
        value = secrets.token_urlsafe(32)
        try:
            client.put_parameter(Name=name, Value=value, Type="SecureString", Overwrite=False)
        except ClientError as error:
            if error.response["Error"]["Code"] != "ParameterAlreadyExists":
                log_aws("SSM.CreateSetupLink", error)
                raise RuntimeError("Private account-link authorization could not be saved") from None
            parameter = client.get_parameter(Name=name, WithDecryption=True)["Parameter"]
            if parameter.get("Type") != "SecureString":
                raise RuntimeError("Private account-link authorization is not encrypted")
            value = parameter["Value"]
    if not TOKEN.fullmatch(value):
        raise RuntimeError("Private account-link authorization is invalid")
    return value


def account_identity(c, digest):
    region = os.environ["AWS_REGION"]
    session = boto3.Session()
    request = AWSRequest(method="GET", url=f"https://sts.{region}.amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15", headers={"x-mar-installation": f"{c['installation']}:{c['release']}:{digest}"})
    SigV4Auth(session.get_credentials().get_frozen_credentials(), "sts", region).add_auth(request)
    return {key.lower(): value for key, value in request.headers.items()}


def verify(state):
    c = control()
    c["execution"] = state.get("execution", c["execution"])
    identity = read("identity")
    if identity is not None:
        admin = identity.get("admin", {})
        if identity.get("account") != os.environ["MAR_EXPECTED_ACCOUNT"] or identity.get("region") != os.environ["AWS_REGION"] or identity.get("release") != c["release"] or admin.get("id") != c["admin"] or admin.get("type") != "User" or not USERNAME.fullmatch(admin.get("login", "")) or "--" in admin["login"]:
            return pause(c, "identity_mismatch", "Saved identity differs from AWS approval. Inspect setup records; do not replace the administrator or release.")
        return {"status": "ready"}
    progress("verifying_administrator", "Verifying the exact GitHub administrator approved in AWS.", c["release"], execution=c["execution"])
    try:
        application = aws_client("cloudformation").describe_stacks(StackName="MultiAgentReviewer")
    except ClientError as error:
        detail = error.response["Error"]
        if detail["Code"] != "ValidationError" or "does not exist" not in detail.get("Message", ""):
            log_aws("CloudFormation.DescribeStacks", error)
            raise RuntimeError("Existing application could not be inspected") from None
    else:
        if application.get("Stacks"):
            return pause(c, "application_exists", "An application already exists without this setup identity. Open its dashboard from the MultiAgentReviewer stack's Outputs → ManagementUrl; automatic adoption is blocked.")
        return pause(c, "application_inspection_invalid", "AWS did not establish application absence. Inspect CloudFormation access before resuming; automatic identity adoption is blocked.")
    token = download_token(c)
    if token is None:
        return pause(c, "download_expired", "Download authorization expired. Renew download access below; your AWS work is retained.")
    digest = hashlib.sha256(connection_secret().encode()).hexdigest()
    status, profile, headers = vendor("profile", {"installation_id": c["installation"], "release_id": c["release"], "admin_id": c["admin"], "connection_hash": digest, "aws_identity": account_identity(c, digest)}, token)
    if status == 200:
        if profile.get("id") != c["admin"] or not isinstance(profile.get("id"), int) or isinstance(profile.get("id"), bool) or profile.get("type") != "User" or not USERNAME.fullmatch(profile.get("login", "")) or "--" in profile["login"] or profile.get("installation_id") != c["installation"] or profile.get("release_id") != c["release"] or not isinstance(profile.get("expires_at"), int) or profile["expires_at"] <= time.time():
            return pause(c, "profile_invalid", "MAR returned a profile inconsistent with AWS approval. Contact MAR support; administrator verification is blocked.")
        # Retain only the existing short-lived grant and its verified deadline
        # for exact public organization selection in the customer dashboard.
        # Atomic create only: an existing record is this token, the starter's
        # marker (whose deadline stays unknown locally; MAR enforces it) or a
        # renewal published during this check. Only renewal replaces.
        write("download-authorization", {"token": token, "installation_id": c["installation"], "release_id": c["release"], "expires_at": profile["expires_at"]})
        identity = {"account": os.environ["MAR_EXPECTED_ACCOUNT"], "region": os.environ["AWS_REGION"], "release": c["release"], "admin": {key: profile[key] for key in ["id", "login", "type"]}}
        if not write("identity", identity) and read("identity") != identity:
            return pause(c, "identity_conflict", "Another setup identity exists. Inspect the immutable AWS approval.")
        return {"status": "ready"}
    code = profile.get("error", "profile_unavailable")
    if not isinstance(code, str) or not re.fullmatch(r"[a-z_]{1,64}", code):
        code = "profile_unavailable"
    if code in ["connection_proof_conflict", "connection_binding"]:
        return pause(c, code, "MAR could not confirm the original account link for this setup. Keep existing AWS resources and contact MAR support; do not create another GitHub App or repeatedly resume.")
    if code == "connection_aws_identity":
        return pause(c, code, "AWS could not verify this setup in the selected account. Check the account and regional AWS identity access, then resume the existing workflow.")
    if status == 401:
        return pause(c, "download_expired", "Download authorization is invalid or expired. Renew download access below.")
    retryable = code in ["github_limit", "vendor_limit", "github_unavailable", "download_unavailable", "connection_aws_unavailable"] and status in [429, 503]
    delay = headers.get("retry-after", "")
    if "retry-after" not in headers and status == 503 and code in ["github_unavailable", "download_unavailable", "connection_aws_unavailable"]:
        delay = "60"
    if retryable and re.fullmatch(r"[0-9]{1,6}", delay):
        now = int(time.time())
        retry = now + max(1, int(delay)) + secrets.randbelow(20) + 1
        attempt = read("attempt")
        expires = profile.get("expires_at", 0)
        binding = profile.get("installation_id") == c["installation"] and profile.get("release_id") == c["release"]
        known = binding and isinstance(expires, int) and not isinstance(expires, bool) and expires > 0
        saved = read("download-authorization")
        if not known and saved and saved.get("installation_id") == c["installation"] and saved.get("release_id") == c["release"] and saved.get("token") == token and isinstance(saved.get("expires_at"), int) and saved["expires_at"] > 0:
            expires = saved["expires_at"]
            known = True
        # A transport/HTML 5xx may obscure validity. Allow at most three short
        # automatic retries, never infer or extend a credential's expiry. The
        # next authoritative 401 always pauses. Explicit rate timing is retained.
        uncertain = not known and code in ["github_unavailable", "download_unavailable"] and state.get("unknown_retries", 0) < 3
        limit = min(attempt["expires"], state["started"] + 8 * 3600)
        if known:
            limit = min(limit, expires)
        if (known or uncertain) and state["count"] < 48 and retry < limit - 60:
            if uncertain:
                state["unknown_retries"] = state.get("unknown_retries", 0) + 1
            when = datetime.fromtimestamp(retry, timezone.utc).isoformat().replace("+00:00", "Z")
            progress("waiting_github", "Waiting for the profile service. AWS will retry automatically at the displayed time.", c["release"], reason=code, retry_at=when, execution=c["execution"])
            return {"status": "waiting", "retry_at": when}
    messages = {
        "github_configuration": "MAR public-profile authentication is unavailable. Contact MAR support, then Resume after configuration is repaired. Your AWS work is retained.",
        "github_not_found": "The AWS-approved GitHub administrator was not found. Check the original account and approval with MAR support; this installation keeps its fixed administrator.",
        "github_bot": "The AWS-approved GitHub identity is a bot, not a personal administrator. Check the original approval with MAR support; this installation keeps its fixed administrator.",
        "github_organization": "The AWS-approved GitHub identity is an organization, not a personal administrator. Check the original approval with MAR support.",
        "github_response_invalid": "MAR received an invalid public profile. Administrator verification is blocked; contact MAR support before resuming.",
        "github_retry_unusable": "GitHub returned no usable retry time. Automatic retries are paused; Resume later after service recovery.",
        "download_binding": "Download access does not match this installation and release. Renew download access for the original installation; contact MAR support if it persists.",
        "github_limit": "The required GitHub retry cannot fit within temporary authorization or the automatic attempt budget. Resume later or renew expired download access; AWS work is retained.",
        "vendor_limit": "The MAR profile retry cannot fit within temporary authorization or the automatic attempt budget. Resume later or renew expired download access; AWS work is retained.",
    }
    message = messages.get(code, "Administrator verification paused because service availability or download validity could not be confirmed. Resume after service recovery, or renew expired download access. AWS work is retained.")
    return pause(c, code, message)


def handler(event, _context):
    operation = event.get("operation")
    mode = operation if operation in ("prepare", "verify", "failure", "outcome") else "unknown"
    claimed_state = event.get("state")
    execution = event.get("execution") or (claimed_state.get("execution") if isinstance(claimed_state, dict) else None)
    def phase(name):
        work_log("installer_control", name, _context, mode=mode, execution=execution)
    phase("invocation_start")
    if operation == "prepare":
        phase("prepare_build_handoff")
        state = normalize(event["input"], event["execution"])
        c = control()
        if state["request"] == "setup-link-renewal":
            # This marker is accepted only from AWS workflow authority. The
            # public progress handler never forwards request/env/body input.
            if state["phase"] != "bootstrap":
                raise RuntimeError("Setup renewal requires the bootstrap phase")
            # Publish the exact already-running AWS renewal before making its
            # refreshed authority usable by the public progress surface.
            phase("commit_setup_renewal")
            write("setup-renewal-execution", state["execution"], True)
            write("attempt", {"digest": c["setup_digest"], "expires": int(time.time()) + 86400}, True)
        return state
    if operation == "verify":
        state = event["state"]
        state["count"] += 1
        try:
            phase("verify_administrator")
            state["verification"] = verify(state)
            if state["verification"].get("status") == "ready":
                phase("release_build_handoff")
        except Exception:
            c = control()
            c["execution"] = state.get("execution", c["execution"])
            state["verification"] = pause(c, "preflight_unavailable", "AWS could not complete administrator preflight. Inspect the workflow logs and Resume after correcting access or service availability.")
        return state
    if operation == "failure":
        phase("record_build_failure")
        c = control()
        state = event["state"]
        execution = state.get("execution")
        current = read("progress")
        if state.get("phase") == "bootstrap" and current and current.get("release") == c["release"] and current.get("phase") in ["connect_github", "connecting_github", "awaiting_github_app", "awaiting_github_repositories", "verifying_github_repositories", "confirm_installation", "complete"]:
            code = state.get("build_error")
            allowed = ["CodeBuild.AccountLimitExceededException", "CodeBuild.AccessDeniedException", "CodeBuild.ResourceNotFoundException", "CodeBuild.InvalidInputException", "States.Timeout", "BuildStartFailed"]
            app_log.warning(json.dumps({"event": "installer_bootstrap_failure_preserved_later_progress", "level": "WARNING", "error_code": code if code in allowed else "BuildStartFailed"}))
            return {"status": "paused"}
        if execution and current and current.get("execution") == execution and current.get("release") == c["release"] and current.get("phase") in ["failed", "paused"] and isinstance(current.get("message"), str) and current["message"].strip():
            return {"status": "paused"}
        c["execution"] = execution or c["execution"]
        messages = {
            "CodeBuild.AccountLimitExceededException": "CodeBuild could not start because regional concurrent-build capacity or account quota was exceeded. Wait for capacity or ask your AWS operator to check the CodeBuild concurrent-build quota, then Resume. No build log may exist; completed AWS work is retained.",
            "CodeBuild.AccessDeniedException": "CodeBuild could not start. Ask your AWS operator to check the installer workflow role's codebuild:StartBuild permission for MultiAgentReviewerInstaller, then Resume. No build log may exist.",
            "CodeBuild.ResourceNotFoundException": "CodeBuild could not find MultiAgentReviewerInstaller. Ask your AWS operator to inspect the retained setup stack and project before resuming; preserve existing data. No build log may exist.",
            "CodeBuild.InvalidInputException": "CodeBuild rejected the build-start configuration. Ask your AWS operator to inspect the installer project's configuration and workflow StartBuild event, then Resume. No build log may exist.",
            "States.Timeout": "The CodeBuild task exceeded its time budget, including queue/provisioning time. Inspect the exact workflow task and CodeBuild queue/capacity before resuming; a queued build may have no build log.",
        }
        code = state.get("build_error")
        reason = {"CodeBuild.AccountLimitExceededException": "build_capacity_exceeded", "CodeBuild.AccessDeniedException": "build_access_denied", "CodeBuild.ResourceNotFoundException": "build_project_missing", "CodeBuild.InvalidInputException": "build_configuration_invalid", "States.Timeout": "build_timed_out"}.get(code, "build_failed")
        return pause(c, reason, messages.get(code, "The installation build could not start or stopped before reporting a current failure. Inspect this execution's CodeBuild task status and project capacity/access; a build-start or queue failure may have no build log. Then Resume; completed AWS work is retained."))
    if operation == "outcome":
        phase("verify_build_outcome")
        c = control()
        saved = read("bootstrap-outcome")
        if event["state"]["phase"] != "bootstrap":
            return {"status": "ready"}
        if saved and saved.get("release") == c["release"] and saved.get("installation") == c["installation"]:
            return {"status": "ready"}
        return pause(c, "build_failed", "The installation build stopped before verified dashboard readiness. Inspect workflow/build logs, then Resume. Completed AWS work is retained.")
    raise RuntimeError("Unsupported installer control operation")
