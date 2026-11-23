# This fixed build step downloads a checksum-pinned worker. It uses a private
# customer cache after bootstrap; only the initial download contacts MAR.
import boto3
import hashlib
import json
import os
import sys
import urllib.request
import urllib.error
from botocore.exceptions import ClientError


class UnsupportedInstallerError(RuntimeError):
    pass


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def get_worker():
    cache = None
    cache_present = False
    try:
        result = boto3.client("ssm").get_parameter(Name="/multi-agent-reviewer/setup/cache", WithDecryption=True)
        cache_present = True
        try:
            cache = json.loads(result["Parameter"]["Value"])
        except (ValueError, TypeError, KeyError):
            raise UnsupportedInstallerError("Malformed saved installer cache; preserve AWS state and request an operator-reviewed restart/migration to interface5") from None
    except ClientError as error:
        if error.response["Error"]["Code"] != "ParameterNotFound":
            raise
    # Only this narrow SSM record may replace temporary download access.
    # All release hashes and administrator values remain pinned project values.
    if os.environ.get("MAR_BROWSER_PHASE", "bootstrap") == "bootstrap":
        try:
            override = json.loads(boto3.client("ssm").get_parameter(Name="/multi-agent-reviewer/setup/download-authorization", WithDecryption=True)["Parameter"]["Value"])
        except ClientError as error:
            if error.response["Error"]["Code"] != "ParameterNotFound":
                raise RuntimeError("Fresh download authorization could not be read") from None
        else:
            import time
            import re
            if override.get("installation_id") != os.environ["MAR_INSTALLATION_ID"] or override.get("release_id") != os.environ["MAR_RELEASE_ID"] or not re.fullmatch(r"[A-Za-z0-9_-]{43}", override.get("token", "")):
                raise RuntimeError("Fresh download authorization differs from AWS approval")
            if override.get("expires_at", 0) > time.time():
                os.environ["MAR_DOWNLOAD_TOKEN"] = override["token"]
    work_log("installer_downloader", "download_verified_worker")
    expected = os.environ["MAR_WORKER_SHA256"]
    if cache_present:
        if not isinstance(cache, dict) or cache.get("InstallerInterface") != 5 or cache.get("Bucket") != os.environ["MAR_INSTALL_CACHE_BUCKET"] or cache.get("Release") != os.environ["MAR_RELEASE_ID"] or cache.get("WorkerSHA") != expected or not isinstance(cache.get("WorkerKey"), str) or not cache["WorkerKey"].strip():
            raise UnsupportedInstallerError("Unsupported or mismatched cached worker; preserve AWS state and request an operator-reviewed restart/migration to interface5")
        response = boto3.client("s3").get_object(Bucket=cache["Bucket"], Key=cache["WorkerKey"],
                                                ExpectedBucketOwner=os.environ["MAR_EXPECTED_ACCOUNT"])["Body"]
    else:
        request = urllib.request.Request("https://multiagentreviewer.com/api/installation-downloads/worker",
            headers={"Authorization": "Bearer " + os.environ["MAR_DOWNLOAD_TOKEN"]})
        opener = urllib.request.build_opener(NoRedirect())
        with opener.open(request, timeout=30) as result:
            grant = json.loads(result.read(16384))
        if grant["sha256"] != expected:
            raise RuntimeError("worker checksum differs from AWS approval")
        # Download without forwarding the bearer to the storage origin.
        from urllib.parse import urlsplit
        url = urlsplit(grant["url"])
        if url.scheme != "https" or not url.hostname.endswith(".amazonaws.com") or url.username:
            raise RuntimeError("invalid worker download origin")
        response = opener.open(grant["url"], timeout=120)
    digest = hashlib.sha256()
    count = 0
    with response, open("worker", "xb") as output:
        while True:
            chunk = response.read(1024 * 1024)
            if not chunk:
                break
            count += len(chunk)
            if count > 128 * 1024 * 1024:
                raise RuntimeError("worker exceeds download limit")
            digest.update(chunk)
            output.write(chunk)
    if digest.hexdigest() != expected:
        raise RuntimeError("worker checksum verification failed")
    os.chmod("worker", 0o500)


work_log("installer_downloader", "task_start")
try:
    get_worker()
except Exception as error:
    failure = {"event": "browser_worker_download_failed", "error_type": type(error).__name__}
    if isinstance(error, UnsupportedInstallerError):
        failure["message"] = "Unsupported or mismatched saved installer cache. Preserve all AWS state and request an operator-reviewed restart/migration to interface5; do not repin the release."
    if isinstance(error, urllib.error.HTTPError):
        failure["service_http_status"] = error.code
        # Recovery preconditions: docs/browser-installation.md#aws-execution-and-recovery.
        if error.code == 401:
            failure["message"] = "Download authorization is invalid or expired. Open ContinueSetup and Renew download access, then resume the existing installation. Access lasts 8 hours; AWS work is retained."
        error.close()
    app_log.error(json.dumps(failure))
    sys.exit(1)
os.execv("./worker", ["./worker"])
