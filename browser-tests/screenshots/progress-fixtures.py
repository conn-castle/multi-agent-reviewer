"""Render the packaged AWS progress Lambda with the existing in-memory AWS test double."""

import copy
import json
import os
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "internal/browserinstall/assets"))
from start_test import Controls

output = Path(sys.argv[1])
fixture = Controls()
fixture.setUp()
try:
    control = fixture.create()
    progress = fixture.modules["progress"]
    original = copy.deepcopy(fixture.aws.parameters)
    domain = "example.lambda-url.us-east-1.on.aws"

    def save(name, authorized=True):
        event = {
            "requestContext": {"http": {"method": "GET"}, "domainName": domain},
            "rawPath": "/",
            "headers": {"host": domain},
            "cookies": ([progress.COOKIE + "=" + os.environ["MAR_SETUP_TOKEN"]] if authorized else []),
        }
        response = progress.handler(event, None)
        if not response["body"].startswith("<!doctype html>"):
            raise RuntimeError(f"{name} did not render an HTML page")
        (output / f"{name}.html").write_text(response["body"])
        (output / f"{name}.status").write_text(str(response["statusCode"]))
        (output / f"{name}.headers.json").write_text(json.dumps(response["headers"]))

    save("authorization-required", authorized=False)
    progress.write("attempt", {"expires": 0}, True)
    save("authorization-expired", authorized=False)
    fixture.aws.parameters = copy.deepcopy(original)

    progress.progress("installing", "Preparing the AWS dashboard.", control["release"])
    save("running")
    state = progress.read("progress")
    state["retry_at"] = "12:10 UTC"
    progress.write("progress", state, True)
    save("running-scheduled-retry")
    fixture.aws.executions[control["execution"]]["status"] = "FAILED"
    progress.progress("paused", "Installation paused; AWS work retained.", control["release"])
    save("paused")
    state = progress.read("progress")
    state["reason"] = "download_expired"
    progress.write("progress", state, True)
    save("download-expired")
    key, renewal = progress.renewal_record(control, True)
    renewal["registered"] = True
    progress.write(key, renewal, True)
    save("renewal-pending")
    renewal["denied"] = True
    progress.write(key, renewal, True)
    save("renewal-declined")
    fixture.aws.parameters = copy.deepcopy(original)

    progress.progress("complete", "Dashboard endpoints are verified.", control["release"])
    progress.write("bootstrap-outcome", {
        "installation": control["installation"], "release": control["release"],
        "management_url": "https://dashboard.lambda-url.us-east-1.on.aws",
    })
    save("dashboard-ready")
    fixture.aws.parameters.pop(progress.PREFIX + "progress", None)
    save("progress-unavailable")
finally:
    fixture.doCleanups()
