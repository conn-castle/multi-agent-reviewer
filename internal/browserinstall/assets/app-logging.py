# Prepended to the inline installer Lambdas and the CodeBuild downloader.
import json
import logging
import os
import re
import sys

_installation_level = {"DEBUG": logging.DEBUG, "INFO": logging.INFO,
                       "WARN": logging.WARNING, "ERROR": logging.ERROR}.get(
                           os.environ.get("MAR_LOG_LEVEL", "INFO"))
if _installation_level is None:
    raise ValueError("MAR_LOG_LEVEL must be DEBUG, INFO, WARN or ERROR")

# Lambda's application log level also sets Python's root logger, which would
# admit AWS SDK debug records. Keep dependencies at Python's default WARNING;
# MAR's own logger below is detached from the root and filters by LogLevel.
logging.getLogger().setLevel(logging.WARNING)


def _app_logger(stream):
    logger = logging.Logger("mar", _installation_level)
    logger.addHandler(logging.StreamHandler(stream))
    return logger


app_log = _app_logger(sys.stdout)

_WORK_IDS = {
    "installation_id": r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}",
    "release_id": r"[0-9a-f]{64}",
    "lambda_request_id": r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}",
    "cloudformation_request_id": r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}",
    "http_request_id": r"[A-Za-z0-9_-]{1,128}={0,2}",
    "codebuild_build_id": r"[A-Za-z0-9_-]{1,80}:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}",
    "execution_arn": r"arn:aws(?:-[a-z0-9-]+)?:states:[a-z0-9-]+:[0-9]{12}:execution:[A-Za-z0-9_-]{1,80}:[A-Za-z0-9_-]{1,80}",
}

# The identifier-shaped patterns of internal/credential. These fields admit
# identifier characters, so screen them as the Go fields are screened.
_CREDENTIAL = re.compile(r"AKIA[0-9A-Z]{16}|(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{20,}"
                         r"|sk-[A-Za-z0-9_-]{20,}|xai-[A-Za-z0-9]{20,}|AIza[0-9A-Za-z_-]{20,}")


def work_log(component, operation, context=None, *, event="work_phase", mode=None,
             execution=None, http_request=None, resource_request=None, outcome=None):
    fields = {
        "installation_id": os.environ.get("MAR_INSTALLATION_ID"),
        "release_id": os.environ.get("MAR_RELEASE_ID"),
        "lambda_request_id": getattr(context, "aws_request_id", None),
        "cloudformation_request_id": resource_request,
        "http_request_id": http_request,
        "codebuild_build_id": os.environ.get("CODEBUILD_BUILD_ID"),
        "execution_arn": execution or os.environ.get("MAR_INSTALL_EXECUTION"),
    }
    # The same shape as the existing installer records: the name under
    # "event" and, for an informational record, no level field.
    record = {"event": event, "component": component, "operation": operation}
    for field, value in fields.items():
        if isinstance(value, str) and re.fullmatch(_WORK_IDS[field], value) and not _CREDENTIAL.search(value):
            record[field] = value
    if mode is not None:
        record["mode"] = mode
    if outcome is not None:
        record["outcome"] = outcome
    app_log.info(json.dumps(record))
