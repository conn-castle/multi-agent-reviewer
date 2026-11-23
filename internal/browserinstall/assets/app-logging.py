# Prepended to the inline installer Lambdas and the CodeBuild downloader.
import logging
import os
import sys

_installation_level = {"DEBUG": logging.DEBUG, "INFO": logging.INFO,
                       "WARN": logging.WARNING, "ERROR": logging.ERROR}.get(
                           os.environ.get("MAR_LOG_LEVEL", "INFO"))
if _installation_level is None:
    raise ValueError("MAR_LOG_LEVEL must be DEBUG, INFO, WARN or ERROR")


def _app_logger(stream):
    logger = logging.Logger("mar", _installation_level)
    logger.addHandler(logging.StreamHandler(stream))
    return logger


app_log = _app_logger(sys.stdout)
