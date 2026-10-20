# Private scheduled reporter: no Function URL and no AWS credentials are sent.
# Canonical progress stays in customer SSM. A failed report is retried by the
# next scheduled invocation; it never stops the installation workflow.
STAGES = {
    "starting": "setup_started", "verifying_administrator": "installing",
    "waiting_github": "installing", "downloading": "installing",
    "installing": "installing", "connect_github": "github_setup",
    "connecting_github": "github_connecting", "confirm_installation": "confirm_installation",
    "completing": "completing", "complete": "aws_complete",
    "paused": "needs_attention", "failed": "needs_attention",
}


HANDOFF = re.compile(r"v1\.[A-Za-z0-9_-]{60,1400}")


def handler(_event, _context):
    try:
        # The schedule may fire before the private starter creates its records.
        if read("control") is None:
            return {"status": "waiting_for_setup"}
        c = control()
        result = aws_client("ssm").get_parameter(Name=PREFIX + "progress", WithDecryption=True)["Parameter"]
        state = json.loads(result["Value"])
        sequence = result["Version"]
        if state.get("release") != c["release"] or state.get("phase") not in STAGES or not isinstance(sequence, int) or sequence < 1:
            raise RuntimeError("Canonical installation progress is invalid; inspect retained setup state")
        observed = state.get("updated", "")
        if not isinstance(observed, str) or not re.fullmatch(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z", observed):
            raise RuntimeError("Canonical installation progress time is invalid")
        receipt = read("status-delivery")
        if receipt and (receipt.get("release") != c["release"] or not isinstance(receipt.get("sequence"), int)):
            raise RuntimeError("Saved status delivery does not match this installation")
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
            # Forward only the opaque browser-key envelope; MAR cannot read it.
            outcome = read("bootstrap-outcome")
            if outcome and outcome.get("installation") == c["installation"] and outcome.get("release") == c["release"] and isinstance(outcome.get("handoff"), str) and HANDOFF.fullmatch(outcome["handoff"]):
                report["handoff"] = outcome["handoff"]
            status, response, _headers = vendor("status", report, key)
            if status != 200 or not isinstance(response.get("accepted"), bool):
                # Do not print provider responses, credentials or arbitrary state.
                print(json.dumps({"event": "installation_status_delivery_failed", "level": "ERROR", "http_status": status, "action": "Automatic retry is scheduled. If authorization remains rejected, renew download access through ContinueSetup; installation work is retained."}))
                raise RuntimeError("Limited status delivery failed; automatic retry is scheduled")
            write("status-delivery", {"release": c["release"], "sequence": sequence}, True)
        if state["phase"] == "complete":
            # Stop periodic activity once final AWS completion was acknowledged.
            aws_client("events").disable_rule(Name=os.environ["MAR_STATUS_RULE"])
        return {"status": "delivered"}
    except Exception as error:
        print(json.dumps({"event": "installation_status_reporter_failed", "level": "ERROR", "error_type": type(error).__name__, "action": "Inspect the status reporter and retained progress; the next scheduled run retries delivery. Installation work is independent."}))
        raise RuntimeError("Installation status could not be delivered; inspect the reporter logs. Existing installation work is retained.") from None
