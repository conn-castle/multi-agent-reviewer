# Private CloudFormation starter and outcome reporter. Only the durable
# workflow sends the verified bootstrap outcome; the build never holds a
# CloudFormation response URL or independently reverses a prior response.
import boto3
import json
import os
import urllib.request
from botocore.exceptions import ClientError


def respond(event, status, reason="", data=None):
    body = json.dumps({"Status": status, "Reason": reason,
        "PhysicalResourceId": "mar-browser-installation", "StackId": event["StackId"],
        "RequestId": event["RequestId"], "LogicalResourceId": event["LogicalResourceId"],
        "NoEcho": False, "Data": data or {}}).encode()
    request = urllib.request.Request(event["ResponseURL"], data=body, method="PUT",
                                     headers={"Content-Type": ""})
    with urllib.request.urlopen(request, timeout=20) as response:
        if response.status != 200:
            raise RuntimeError("CloudFormation response was not accepted")


def handler(event, _context):
    if event["RequestType"] == "Delete":
        # This control stack never deletes/adopts the separate application,
        # its resources, credentials, or retained release material.
        respond(event, "SUCCESS")
        return
    machine = os.environ["MAR_INSTALL_WORKFLOW"]
    name = "bootstrap-" + event["RequestId"]
    execution = machine.replace(":stateMachine:", ":execution:") + ":" + name
    variables = {"MAR_CFN_REQUEST_ID": event["RequestId"], "MAR_BROWSER_PHASE": "bootstrap",
        "MAR_INSTALL_EXECUTION": execution}
    try:
        boto3.client("stepfunctions").start_execution(stateMachineArn=machine, name=name,
            input=json.dumps({"env": [{"Name": key, "Value": value, "Type": "PLAINTEXT"}
                                     for key, value in variables.items()],
                "callback": {key: event[key] for key in ["ResponseURL", "StackId", "RequestId", "LogicalResourceId"]}}))
        print(json.dumps({"event": "browser_install_started", "request_id": event["RequestId"]}))
    except ClientError as error:
        if error.response["Error"]["Code"] == "ExecutionAlreadyExists":
            # A previous delivery started this exact named workflow. Its
            # reporter owns the response even after that workflow terminates.
            return
        print(json.dumps({"event": "browser_install_start_failed", "error_type": type(error).__name__}))
        raise RuntimeError("Installation start needs retry; inspect starter logs in AWS") from None
    except Exception as error:
        print(json.dumps({"event": "browser_install_start_failed", "error_type": type(error).__name__}))
        # Do not send FAILED after an uncertain accepted start. Lambda's
        # bounded asynchronous retries resubmit the same named execution.
        raise RuntimeError("Installation start needs retry; inspect starter logs in AWS") from None


def failure_handler(event, _context):
    # Called after success OR failure, including before the worker starts.
    # The worker's absolute deadline precedes the task timeout. Once reporting
    # starts, a verified outcome cannot appear late and reverse FAILED.
    request_id = event["RequestId"]
    if not request_id or "/" in request_id or "\\" in request_id:
        raise RuntimeError("Invalid bootstrap request identity")
    try:
        result = boto3.client("ssm").get_parameter(
            Name="/multi-agent-reviewer/setup/bootstrap-result/" + request_id,
            WithDecryption=True)
    except ClientError as error:
        if error.response["Error"]["Code"] != "ParameterNotFound":
            raise RuntimeError("Bootstrap outcome could not be read") from None
        respond(event, "FAILED", "AWS installation work failed. Inspect the workflow and build logs, correct the cause, then, if the setup stack is ROLLBACK_COMPLETE, delete only that rolled-back setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release) and open your saved installation in MAR to choose Retry installation. Keep a successful setup stack and the separate application and storage stacks. Completed configuration is retained.")
        return {"Status": "FAILED"}
    verified = json.loads(result["Parameter"]["Value"])
    if verified.get("RequestId") != request_id or not verified.get("SetupURL", "").startswith("https://"):
        raise RuntimeError("Invalid verified bootstrap outcome")
    respond(event, "SUCCESS", data={"SetupURL": verified["SetupURL"]})
    return {"Status": "SUCCESS"}
