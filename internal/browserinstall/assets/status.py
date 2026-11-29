# Private scheduled reporter: no Function URL and no AWS credentials are sent.
# Canonical progress stays in customer SSM. A failed report is retried by the
# next scheduled invocation; it never stops the installation workflow.
STAGES = {
    "starting": "setup_started", "verifying_administrator": "installing",
    "waiting_github": "installing", "downloading": "installing",
    "installing": "installing", "connect_github": "github_setup",
    "connecting_github": "github_connecting", "awaiting_github_app": "github_connecting",
    "awaiting_github_repositories": "github_connecting", "verifying_github_repositories": "github_connecting",
    "confirm_installation": "confirm_installation",
    "completing": "completing", "linking_account": "completing", "complete": "aws_complete",
    "paused": "needs_attention", "failed": "needs_attention",
}


HANDOFF = re.compile(r"v1\.[A-Za-z0-9_-]{60,1400}")
# Phases of automatic AWS work the user is watching. Other phases wait on the
# user or on recovery: one report a minute keeps their heartbeat fresh. Until
# connect_github carries the private setup link, the wizard is still waiting
# on AWS for it (for the first ten minutes of that phase).
ACTIVE = {"starting", "verifying_administrator", "downloading", "installing", "connecting_github", "verifying_github_repositories", "completing", "linking_account"}


def deliver(context, begin):
    delivery_status = None
    invalid_response = False
    try:
        # The schedule may fire before the private starter creates its records.
        if read("control") is None:
            return {"status": "waiting_for_setup"}
        c = control()
        try:
            result = aws_client("ssm").get_parameter(Name=PREFIX + "progress", WithDecryption=True)["Parameter"]
        except ClientError as error:
            if error.response["Error"]["Code"] == "ParameterNotFound":
                created = c.get("created")
                if type(created) in (int, float) and time.time() - created > 48 * 3600:
                    begin(c.get("execution"))
                    aws_client("events").disable_rule(Name=os.environ["MAR_STATUS_RULE"])
                    work_log("installer_status", "disable_status_schedule", context,
                             event="installation_status_receipt", outcome="inactive",
                             execution=c.get("execution"))
                    return {"status": "inactive", "fast": False}
            raise
        state = json.loads(result["Value"])
        sequence = result["Version"]
        if state.get("release") != c["release"] or state.get("phase") not in STAGES or not isinstance(sequence, int) or sequence < 1:
            raise RuntimeError("Canonical installation progress is invalid; inspect retained setup state")
        observed = state.get("updated", "")
        if not isinstance(observed, str) or not re.fullmatch(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z", observed):
            raise RuntimeError("Canonical installation progress time is invalid")
        if state["phase"] != "complete" and datetime.now(timezone.utc) - datetime.fromisoformat(observed) > timedelta(hours=48):
            begin(state.get("execution"))
            aws_client("events").disable_rule(Name=os.environ["MAR_STATUS_RULE"])
            work_log("installer_status", "disable_status_schedule", context,
                     event="installation_status_receipt", outcome="inactive",
                     execution=state.get("execution"))
            return {"status": "inactive", "fast": False}
        receipt = read("status-delivery")
        if receipt and (receipt.get("release") != c["release"] or not isinstance(receipt.get("sequence"), int)):
            raise RuntimeError("Saved status delivery does not match this installation")
        # This snapshot's completion was stored by MAR only if a delivery of
        # exactly this sequence was accepted, now or earlier.
        acknowledged = bool(receipt) and receipt["sequence"] == sequence
        # Only a snapshot not yet delivered is logged; an unchanged heartbeat
        # sample stays quiet.
        new_snapshot = not receipt or receipt["sequence"] < sequence

        def superseded():
            if new_snapshot:
                work_log("installer_status", "deliver_installation_status", context,
                         event="installation_status_receipt", outcome="superseded",
                         execution=state.get("execution"))
            return {"status": "superseded", "fast": True}
        handoff = False
        if state["phase"] != "complete" or not receipt or receipt["sequence"] < sequence:
            # Reporting has its own purpose and lifetime. Expiry of the download
            # bearer does not expire an already issued status-only capability.
            saved = read("download-authorization")
            token = saved.get("token") if saved else os.environ["MAR_DOWNLOAD_TOKEN"]
            if saved and (saved.get("installation_id") != c["installation"] or saved.get("release_id") != c["release"]):
                raise RuntimeError("Saved download access does not match AWS approval")
            if not isinstance(token, str) or not TOKEN.fullmatch(token):
                raise RuntimeError("Status reporting authorization is invalid")
            download_hash = hashlib.sha256(token.encode()).hexdigest()
            key = base64.urlsafe_b64encode(hashlib.sha256(("mar-installation-status-v1\0" + download_hash).encode()).digest()).decode().rstrip("=")
            report = {"installation_id": c["installation"], "release_id": c["release"], "stage": STAGES[state["phase"]], "sequence": sequence, "observed_at": observed}
            if state["phase"] in ("paused", "failed") and state.get("reason") in PUBLIC_FAILURE_REASONS:
                report["reason"] = state["reason"]
            if state["phase"] == "installing" and state.get("message") in ("Preparing review tools", "Download interrupted. Retrying automatically."):
                report["message"] = state["message"]
            # Forward only the opaque browser-key envelope; MAR cannot read it.
            outcome = read("bootstrap-outcome")
            if outcome and outcome.get("installation") == c["installation"] and outcome.get("release") == c["release"] and isinstance(outcome.get("handoff"), str) and HANDOFF.fullmatch(outcome["handoff"]):
                report["handoff"] = outcome["handoff"]
                handoff = True
            if new_snapshot:
                begin(state.get("execution"))
            try:
                status, response, _headers = vendor("status", report, key)
            except http.client.HTTPException:
                # vendor returns a connection failure (OSError) as a temporary
                # 503; a broken HTTP response is the same transport failure.
                status, response = 503, {"error": "github_unavailable"}
            if status != 200 or not isinstance(response.get("accepted"), bool):
                # vendor reports a body it cannot decode as a 503 that MAR
                # never sent; that is a contract failure, not an outage.
                invalid_response = response.get("error") == "github_response_invalid"
                if not invalid_response:
                    delivery_status = status
                raise RuntimeError("Limited status delivery failed; automatic retry is scheduled")
            if response["accepted"] is not True:
                # MAR already holds a newer sequence (an overlapping invocation
                # or a newer phase). Nothing was stored for this snapshot: keep
                # the receipt and schedule, and report the newest state next.
                return superseded()
            if not receipt or receipt["sequence"] < sequence:
                write("status-delivery", {"release": c["release"], "sequence": sequence}, True)
            acknowledged = True
        if state["phase"] == "complete":
            # Stop periodic activity only once this completion was acknowledged
            # and is still the newest canonical progress.
            latest = aws_client("ssm").get_parameter(Name=PREFIX + "progress", WithDecryption=True)["Parameter"]["Version"]
            if not acknowledged or latest != sequence:
                return superseded()
            begin(state.get("execution"))
            aws_client("events").disable_rule(Name=os.environ["MAR_STATUS_RULE"])
            work_log("installer_status", "disable_status_schedule", context,
                     event="installation_status_receipt", outcome="accepted",
                     execution=state.get("execution"))
        # The private setup link normally follows connect_github within moments.
        # Wait for it closely only for ten minutes after that report: a link
        # that never arrives (expired setup authorization or a mismatched
        # outcome) falls back to the one-a-minute heartbeat.
        awaiting_link = state["phase"] == "connect_github" and not handoff and datetime.now(timezone.utc) - datetime.fromisoformat(observed) < timedelta(minutes=10)
        fast = state["phase"] in ACTIVE or awaiting_link
        return {"status": "complete" if state["phase"] == "complete" else "delivered", "fast": fast}
    except Exception as error:
        # A 200 whose body breaks the contract will not fix itself on retry.
        temporary = delivery_status is not None and (delivery_status == 429 or delivery_status >= 500)
        record = {"event": "installation_status_reporter_failed", "level": "WARNING" if temporary else "ERROR", "error_type": type(error).__name__, "action": "Inspect the status reporter and retained progress; the next scheduled run retries delivery. Installation work is independent."}
        if invalid_response:
            record["reason"] = "response_invalid"
        if delivery_status is not None:
            record["service_http_status"] = delivery_status
            record["delivery_action"] = "Automatic retry is scheduled. If authorization remains rejected, renew download access through ContinueSetup; installation work is retained."
        app_log.log(logging.WARNING if temporary else logging.ERROR, json.dumps(record))
        raise RuntimeError("Installation status could not be delivered; inspect the reporter logs. Existing installation work is retained.") from None


def handler(event, context):
    # EventBridge supports minute schedules. During active AWS work each
    # invocation takes up to six bounded samples, ten seconds apart, so changes
    # need not wait a full minute; a waiting phase reports once a minute.
    # Direct invocations do one delivery. Completion stops both loops and rule.
    scheduled = event.get("source") == "aws.events"
    mode = "scheduled" if scheduled else "direct"
    announced = False
    def begin(execution=None):
        nonlocal announced
        if not announced:
            work_log("installer_status", "invocation_start", context, mode=mode, execution=execution)
            announced = True
    started = time.monotonic()
    result = None
    failure = False
    for sample in range(6 if scheduled else 1):
        if sample:
            delay = started + sample * 10 - time.monotonic()
            if context and context.get_remaining_time_in_millis() < max(0, delay) * 1000 + 15000:
                break
            if delay > 0:
                time.sleep(delay)
        try:
            result = deliver(context, begin)
            failure = False
        except RuntimeError:
            if not scheduled:
                raise
            failure = True
            continue
        # A superseded snapshot keeps sampling: the next one reads the newest
        # state. Before setup records exist the wizard awaits the first report.
        if result["status"] == "complete" or not result.get("fast", True):
            break
    if failure:
        raise RuntimeError("Status delivery is unconfirmed; the next scheduled invocation retries it")
    return result
