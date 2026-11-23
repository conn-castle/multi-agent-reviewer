# Shared only by the small customer-owned installer control Lambdas.
import base64
import boto3
import hashlib
import http.client
import hmac
import json
import os
import re
import time
import sys
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone
from botocore.exceptions import ClientError
from botocore.config import Config

progress_log = _app_logger(sys.stderr)

PREFIX = "/multi-agent-reviewer/setup/"
VENDOR = "https://multiagentreviewer.com"
TOKEN = re.compile(r"[A-Za-z0-9_-]{43}\Z")
USERNAME = re.compile(r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?\Z")


def aws_client(service):
    return boto3.client(service, config=Config(connect_timeout=2, read_timeout=5,
        retries={"total_max_attempts": 2, "mode": "standard"}))


def digest(token):
    return base64.urlsafe_b64encode(hashlib.sha256(token.encode()).digest()).decode().rstrip("=")


def log_aws(operation, error):
    detail = error.response.get("Error", {})
    code = detail.get("Code", "unknown")
    request = error.response.get("ResponseMetadata", {}).get("RequestId", "unavailable")
    app_log.error(json.dumps({"event": "installer_aws_failed", "operation": operation,
        "error_code": code if re.fullmatch(r"[A-Za-z0-9_.-]{1,100}", code) else "unknown",
        "service_request_id": request if re.fullmatch(r"[A-Za-z0-9_-]{1,100}", request) else "unavailable"}))


def read(key):
    try:
        result = aws_client("ssm").get_parameter(Name=PREFIX + key, WithDecryption=True)
    except ClientError as error:
        if error.response["Error"]["Code"] == "ParameterNotFound":
            return None
        log_aws("SSM.GetParameter", error)
        raise RuntimeError("Installer state could not be read") from None
    value = result["Parameter"]["Value"]
    if len(value) > 4096:
        raise RuntimeError("Installer state is invalid")
    try:
        decoded = json.loads(value)
    except (ValueError, TypeError):
        raise RuntimeError("Invalid saved installer state; preserve all AWS state and request an operator-reviewed restart/migration; do not repin the release") from None
    if decoded is None:
        raise RuntimeError("Invalid saved installer state; preserve all AWS state and request an operator-reviewed restart/migration; do not repin the release")
    return decoded


def write(key, value, replace=False):
    encoded = json.dumps(value, separators=(",", ":"))
    if len(encoded.encode()) > 4096:
        raise RuntimeError("Installer record exceeds its limit")
    try:
        aws_client("ssm").put_parameter(Name=PREFIX + key, Value=encoded,
            Type="SecureString", Overwrite=replace)
    except ClientError as error:
        if not replace and error.response["Error"]["Code"] == "ParameterAlreadyExists":
            return False
        log_aws("SSM.PutParameter", error)
        raise RuntimeError("Installer state could not be saved") from None
    return True


def stamp():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def progress(phase, message, release, **extra):
    updated = stamp()
    write("progress", dict(phase=phase, message=message, release=release, updated=updated, **extra), True)
    progress_log.info(json.dumps({"event": "installer_progress_updated", "phase": phase, "updated": updated}))


def validate_control(value):
    # Present state is never absence, even for falsy JSON values. Validate the
    # fields consumed by the packaged handlers before they can write or start.
    fields = ["installation", "release", "execution", "setup_digest", "progress_url", "worker_sha256", "release_sha256"]
    if not isinstance(value, dict) or value.get("installer_interface") != 5 or any(not isinstance(value.get(key), str) or not value[key] for key in fields) or type(value.get("admin")) is not int:
        raise RuntimeError("Unsupported installer approval or saved controls; preserve all AWS state and request an operator-reviewed restart/migration to interface5; do not repin the release")


def control():
    value = read("control")
    if value is not None:
        validate_control(value)
    if value is None or value["installation"] != os.environ["MAR_INSTALLATION_ID"] or value["release"] != os.environ["MAR_RELEASE_ID"] or value["admin"] != int(os.environ["MAR_INITIAL_ADMIN_ID"]):
        raise RuntimeError("Frozen installation approval does not match these controls")
    return value


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def vendor(path, value, token=None):
    headers = {"Content-Type": "application/json", "Accept": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(VENDOR + "/api/installation-downloads/" + path,
        data=json.dumps(value).encode(), headers=headers, method="POST")
    try:
        response = urllib.request.build_opener(NoRedirect()).open(request, timeout=12)
    except urllib.error.HTTPError as error:
        response = error
    except (OSError, urllib.error.URLError):
        return 503, {"error": "github_unavailable"}, {"retry-after": "60"}
    with response:
        try:
            raw = response.read(16385)
        except (OSError, http.client.HTTPException):
            return 503, {"error": "github_unavailable"}, {"retry-after": "60"}
        if len(raw) > 16384:
            return 503, {"error": "github_unavailable" if response.code >= 500 else "github_response_invalid"}, {"retry-after": "60"} if response.code >= 500 else {}
        try:
            value = json.loads(raw)
            if not isinstance(value, dict):
                raise ValueError()
        except (ValueError, UnicodeError):
            if response.code >= 500:
                return 503, {"error": "github_unavailable"}, {"retry-after": "60"}
            return 503, {"error": "github_response_invalid"}, {}
        return response.code, value, {key.lower(): val for key, val in response.headers.items()}


def download_token(c):
    saved = read("download-authorization")
    if saved is not None:
        if saved.get("installation_id") != c["installation"] or saved.get("release_id") != c["release"] or not TOKEN.fullmatch(saved.get("token", "")):
            raise RuntimeError("Saved download access does not match AWS approval")
        if saved.get("initial") is True and saved.get("expires_at") == 0 and saved["token"] == os.environ["MAR_DOWNLOAD_TOKEN"]:
            return saved["token"]
        if saved.get("expires_at", 0) <= time.time():
            return None
        return saved["token"]
    return os.environ["MAR_DOWNLOAD_TOKEN"]


def execution_arn(name):
    return os.environ["MAR_INSTALL_WORKFLOW"].replace(":stateMachine:", ":execution:") + ":" + name


def describe(arn):
    try:
        result = aws_client("stepfunctions").describe_execution(executionArn=arn)
    except ClientError as error:
        if error.response["Error"]["Code"] == "ExecutionDoesNotExist":
            return None
        log_aws("StepFunctions.DescribeExecution", error)
        raise RuntimeError("Installation execution could not be checked") from None
    if result.get("executionArn") != arn or result.get("stateMachineArn") != os.environ["MAR_INSTALL_WORKFLOW"]:
        raise RuntimeError("AWS returned an unexpected installation execution")
    if result.get("status") not in ["RUNNING", "SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED"]:
        raise RuntimeError("AWS returned an unknown execution status")
    return result


def bootstrap_input(arn):
    return json.dumps({"env": [
        {"Name": "MAR_BROWSER_PHASE", "Value": "bootstrap", "Type": "PLAINTEXT"},
        {"Name": "MAR_CFN_REQUEST_ID", "Value": arn.rsplit(":", 1)[1], "Type": "PLAINTEXT"},
        {"Name": "MAR_INSTALL_EXECUTION", "Value": arn, "Type": "PLAINTEXT"},
    ]}, separators=(",", ":"))


def start_exact(arn, value=None):
    encoded = value if value is not None else bootstrap_input(arn)
    try:
        result = aws_client("stepfunctions").start_execution(
            stateMachineArn=os.environ["MAR_INSTALL_WORKFLOW"], name=arn.rsplit(":", 1)[1], input=encoded)
        if result.get("executionArn") != arn:
            raise RuntimeError("AWS did not confirm the intended execution")
    except ClientError as error:
        if error.response["Error"]["Code"] != "ExecutionAlreadyExists":
            log_aws("StepFunctions.StartExecution", error)
            raise RuntimeError("Installation start is unconfirmed; reconcile this same request") from None
        existing = describe(arn)
        if not existing or existing.get("input") != encoded:
            raise RuntimeError("Existing execution does not match the saved request")
    # An uncertain transport error is deliberately not converted to success or a
    # different execution name. A later request retries this exact execution.
    return arn


def latest_bootstrap(c, for_resume=False):
    arn = c["execution"]
    for _ in range(128):
        current = describe(arn)
        if current is None or current["status"] == "RUNNING":
            return arn, current
        child = execution_arn("resume-" + hashlib.sha256(arn.encode()).hexdigest())
        next_execution = describe(child)
        if next_execution is None:
            return (child, None) if for_resume else (arn, current)
        arn = child
    raise RuntimeError("Installation resume history exceeds its safety bound; contact support")
