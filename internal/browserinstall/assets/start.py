# Private CloudFormation entry point. No HTTP Function URL invokes this handler.
# The shared control.py asset is prepended when packaging this function.


def respond(event, status, reason="", data=None):
    body = json.dumps({"Status": status, "Reason": reason,
        "PhysicalResourceId": "mar-browser-installation", "StackId": event["StackId"],
        "RequestId": event["RequestId"], "LogicalResourceId": event["LogicalResourceId"],
        "NoEcho": False, "Data": data or {}}).encode()
    request = urllib.request.Request(event["ResponseURL"], data=body, method="PUT", headers={"Content-Type": ""})
    with urllib.request.urlopen(request, timeout=20) as response:
        if response.status != 200:
            raise RuntimeError("CloudFormation response was not accepted")


# Only these initial, never-started records may be replaced during a new Create.
WORK_EVIDENCE = ["identity", "cache", "execution", "build", "selection", "bootstrap-outcome", "github-connected", "complete", "setup-renewal-execution"]


def replacement_allowed(previous, proposed):
    if not isinstance(previous, dict) or previous.get("installer_interface") != 5 or any(previous.get(key) != proposed.get(key) for key in ["installation", "release", "admin"]):
        return False
    if any(previous.get(key) != proposed.get(key) for key in ["worker_sha256", "release_sha256"]):
        return False
    prior = previous.get("execution", "")
    prefix = os.environ["MAR_INSTALL_WORKFLOW"].replace(":stateMachine:", ":execution:") + ":"
    if not isinstance(prior, str) or not prior.startswith(prefix) or not re.fullmatch(r"[A-Za-z0-9_-]{1,80}", prior[len(prefix):]):
        return False
    # Service errors and malformed responses are never evidence of absence.
    if describe(prior) is not None or describe(proposed["execution"]) is not None:
        return False
    return no_work(proposed, previous)


def no_work(proposed, previous=None):
    if any(read(key) is not None for key in WORK_EVIDENCE):
        return False
    saved_progress = read("progress")
    if saved_progress is not None and (not isinstance(saved_progress, dict) or saved_progress.get("phase") != "starting" or saved_progress.get("release") != proposed["release"]):
        return False
    if saved_progress and saved_progress.get("execution") not in [None, proposed["execution"], (previous or {}).get("execution")]:
        return False
    if read("workflow") not in [None, os.environ["MAR_INSTALL_WORKFLOW"]]:
        return False
    saved_grant = read("download-authorization")
    if saved_grant is not None and (not isinstance(saved_grant, dict) or saved_grant.get("installation_id") != proposed["installation"] or saved_grant.get("release_id") != proposed["release"] or not isinstance(saved_grant.get("token"), str) or not TOKEN.fullmatch(saved_grant["token"])):
        return False
    for name in ["MultiAgentReviewer", "MarAssets"]:
        try:
            aws_client("cloudformation").describe_stacks(StackName=name)
        except ClientError as error:
            detail = error.response["Error"]
            if detail["Code"] == "ValidationError" and "does not exist" in detail.get("Message", ""):
                continue
            log_aws("CloudFormation.DescribeStacks", error)
            raise RuntimeError("Retained application absence could not be established") from None
        return False
    return True


def retained_guidance():
    return ("Automatic control replacement is blocked; all data was preserved. Ask MAR support to inventory "
        "/multi-agent-reviewer/setup/{control,attempt,progress,workflow,download-authorization,identity,cache,execution,build,selection,bootstrap-outcome,github-connected,complete,setup-renewal-execution}, "
        "the exact execution ARN in control.execution, and MultiAgentReviewer/MarAssets stacks. "
        "Resume existing work if present; do not delete setup/*, App credentials, cache or application data.")


def renewal_proof(token):
    # Proof of this Create's original download authority, used only to request
    # an owner-approved download renewal. Its label separates it from the
    # status-only key, so neither value can be derived from the other.
    download_hash = hashlib.sha256(token.encode()).hexdigest()
    return base64.urlsafe_b64encode(hashlib.sha256(("mar-download-renewal-v1\0" + download_hash).encode()).digest()).decode().rstrip("=")


def initial_records(proposed, properties, replace=False):
    write("attempt", {"digest": proposed["setup_digest"], "expires": int(time.time()) + 86400}, replace)
    write("progress", {"phase": "starting", "message": "AWS installation controls are ready. Verifying the approved administrator.", "release": proposed["release"], "execution": proposed["execution"], "updated": stamp()}, replace)
    write("workflow", os.environ["MAR_INSTALL_WORKFLOW"], replace)
    if replace:
        # No inferred grant expiry: this marker uses only the fresh Create token
        # until the vendor establishes its actual deadline. It supersedes an old
        # expired override without reviving or extending that older bearer.
        write("download-authorization", {"token": properties["DownloadToken"], "installation_id": proposed["installation"], "release_id": proposed["release"], "expires_at": 0, "initial": True}, True)


def existing_account_installation(stack_id):
    # Inspect actual stacks in enabled regions; service failure is never absence.
    from concurrent.futures import ThreadPoolExecutor
    regions = aws_client("ec2").describe_regions()["Regions"]
    names = ["MultiAgentReviewer", "MultiAgentReviewerSetup"]
    current_region = os.environ["AWS_REGION"]
    saved = read("control")
    own_control = saved and saved.get("installation") == os.environ["MAR_INSTALLATION_ID"] and saved.get("release") == os.environ["MAR_RELEASE_ID"] and saved.get("admin") == int(os.environ["MAR_INITIAL_ADMIN_ID"])
    def inspect(item):
        region, name = item
        if region == current_region and own_control:
            # Existing immutable-control and exact-execution guards below govern
            # replay/recovery of this installation, including a lost CFN reply.
            return None
        client = clients[region]
        try:
            result = client.describe_stacks(StackName=name)
        except ClientError as error:
            detail = error.response["Error"]
            if detail.get("Code") == "ValidationError" and "does not exist" in detail.get("Message", ""):
                return None
            log_aws("CloudFormation.InspectAccountInstallation", error)
            raise RuntimeError("Existing installation could not be inspected in " + region) from None
        stacks = result.get("Stacks")
        if not isinstance(stacks, list) or not stacks:
            raise RuntimeError("AWS did not establish installation absence in " + region)
        if any(stack.get("StackId") != stack_id for stack in stacks):
            return region, name
        return None
    if not regions or any(not re.fullmatch(r"[a-z]{2}-[a-z]+-\d+", row.get("RegionName", "")) for row in regions):
        raise RuntimeError("Enabled AWS regions could not be established")
    # Boto3 clients are thread-safe; constructing clients through its shared
    # default session inside worker threads is not. Create them on this thread.
    clients = {row["RegionName"]: boto3.client("cloudformation", region_name=row["RegionName"], config=Config(connect_timeout=2, read_timeout=5, retries={"total_max_attempts": 2, "mode": "standard"})) for row in regions}
    with ThreadPoolExecutor(max_workers=6) as pool:
        for found in pool.map(inspect, [(region["RegionName"], name) for region in regions for name in names]):
            if found:
                return found
    return None


def handler(event, _context):
    request_type = event.get("RequestType")
    mode = request_type if request_type in ("Create", "Update", "Delete") else "unknown"
    def phase(operation, execution=None):
        work_log("installer_starter", operation, _context, mode=mode,
                 resource_request=event.get("RequestId"), execution=execution)
    phase("invocation_start")
    if event["RequestType"] not in ["Create", "Update", "Delete"]:
        respond(event, "FAILED", "Unsupported CloudFormation operation; retained controls were preserved.")
        return
    if event["RequestType"] == "Delete":
        respond(event, "SUCCESS")
        return
    properties = event["ResourceProperties"]
    phase("verify_installation_ownership")
    try:
        previous = read("control")
        if previous is not None:
            validate_control(previous)
    except RuntimeError:
        respond(event, "FAILED", "Unsupported installer approval or saved controls could not be read or validated. Preserve all AWS state; inspect saved controls and SSM permissions, and request an operator-reviewed restart/migration to interface5; do not delete controls or repin the release.")
        return
    if any(not re.fullmatch(r"[a-f0-9]{64}", properties.get(key, "")) for key in ["WorkerSHA256", "ReleaseSHA256"]):
        respond(event, "FAILED", "Unsupported installer approval or saved controls. Preserve all AWS state and request an operator-reviewed restart/migration to interface5; do not repin the release.")
        return
    if event["RequestType"] == "Update":
        old = event.get("OldResourceProperties", {})
        if any(properties.get(key) != old.get(key) for key in ["Release", "Administrator", "InstallationID", "DownloadToken", "SetupToken", "WorkerSHA256", "ReleaseSHA256"]):
            respond(event, "FAILED", "Installation approval is immutable. Resume through ContinueSetup; a stack update cannot replace its administrator, release or authorizations.")
            return
        c = control()
    else:
        try:
            existing = existing_account_installation(event["StackId"])
        except Exception as error:
            if isinstance(error, ClientError): log_aws("AWS.InspectExistingInstallation", error)
            respond(event, "FAILED", "Existing MAR installations could not be checked account-wide. No setup state was changed. Inspect the starter AWS inspection access and retry the same setup; do not remove existing resources.")
            return
        if existing:
            respond(event, "FAILED", "MAR supports one installation per AWS account across all regions. Existing setup was found in " + existing[0] + " (" + existing[1] + "). Continue or repair that installation from its original setup stack. Existing data and controls were preserved.")
            return
        request = event["RequestId"]
        if not re.fullmatch(r"[A-Za-z0-9_-]{1,100}", request):
            respond(event, "FAILED", "Invalid installation request identity")
            return
        proposed = {"installer_interface": 5, "installation": properties["InstallationID"], "release": properties["Release"],
            "admin": int(properties["Administrator"]), "execution": execution_arn("bootstrap-" + request),
            "setup_digest": digest(properties["SetupToken"]), "progress_url": os.environ["MAR_PROGRESS_URL"],
            "renewal_proof": renewal_proof(properties["DownloadToken"]),
            "created": int(time.time()),
            **{key: properties[field] for key, field in [("worker_sha256", "WorkerSHA256"), ("release_sha256", "ReleaseSHA256")]}}
        if read("control") is None and (any(read(key) is not None for key in ["attempt", "progress", "workflow", "download-authorization"]) or not no_work(proposed)):
            respond(event, "FAILED", retained_guidance())
            return
        if not write("control", proposed):
            previous = read("control")
            if not isinstance(previous, dict) or {k: v for k, v in previous.items() if k != "created"} != {k: v for k, v in proposed.items() if k != "created"}:
                if not replacement_allowed(previous, proposed):
                    respond(event, "FAILED", retained_guidance())
                    return
                # Save replacement records before publishing control. A lost
                # write response can safely repeat this same guarded Create.
                initial_records(proposed, properties, True)
                write("control", proposed, True)
        c = control()
        initial_records(proposed, properties)
        attempt = read("attempt")
        if not attempt or attempt.get("digest") != proposed["setup_digest"] or not isinstance(attempt.get("expires"), int):
            respond(event, "FAILED", "Existing setup authority does not match this immutable approval. Inspect retained setup records.")
            return
        # These records exist before a worker or identity, including outages.
        phase("launch_installation_workflow", c["execution"])
        start_exact(c["execution"])
    respond(event, "SUCCESS", data={"SetupURL": os.environ["MAR_PROGRESS_URL"] + "#token=" + properties["SetupToken"]})
