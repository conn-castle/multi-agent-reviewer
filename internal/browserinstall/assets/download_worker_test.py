# Exercise the packaged worker downloader at its AWS/HTTP/process boundaries.
import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import sys
import tempfile
import types
import unittest
from unittest.mock import Mock, mock_open, patch


class ClientError(Exception):
    def __init__(self, code):
        self.response = {"Error": {"Code": code}}


SCRIPT = Path(__file__).with_name("download-worker.py")
WORKER = b"synthetic verified executable"
SHA = hashlib.sha256(WORKER).hexdigest()
URL = "https://synthetic.s3.amazonaws.com/worker?signature=synthetic"


class DownloadWorker(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        previous = os.getcwd()
        os.chdir(directory.name)
        self.addCleanup(os.chdir, previous)
        self.aws = Mock()
        self.aws.get_parameter.side_effect = ClientError("ParameterNotFound")
        self.opener = Mock()
        self.execute = Mock()
        self.logs = io.StringIO()
        self.grant = {"url": URL, "sha256": SHA, "bytes": len(WORKER)}
        self.environment = {"MAR_WORKER_SHA256": SHA, "MAR_RELEASE_ID": "a" * 64,
                            "MAR_DOWNLOAD_TOKEN": "s" * 43, "MAR_EXPECTED_ACCOUNT": "123456789012"}

    def run_worker(self, grant=None, body=None):
        self.opener.open.side_effect = [io.BytesIO(json.dumps(self.grant if grant is None else grant).encode()),
                                        io.BytesIO(WORKER) if body is None else body]
        with patch.dict(sys.modules, {"boto3": types.SimpleNamespace(client=lambda _: self.aws),
                                      "botocore.exceptions": types.SimpleNamespace(ClientError=ClientError)}), \
                patch.dict(os.environ, self.environment, clear=True), \
                patch("urllib.request.build_opener", return_value=self.opener), \
                patch("os.execv", self.execute), contextlib.redirect_stdout(self.logs):
            runpy.run_path(str(SCRIPT), run_name="__main__")

    def test_verified_grant_download_executes_only_verified_private_worker(self):
        self.run_worker()
        self.assertEqual(Path("worker").read_bytes(), WORKER)
        self.assertEqual(Path("worker").stat().st_mode & 0o777, 0o500)
        self.execute.assert_called_once_with("./worker", ["./worker"])
        grant_request = self.opener.open.call_args_list[0].args[0]
        self.assertEqual(grant_request.get_header("Authorization"), "Bearer " + "s" * 43)
        self.assertEqual(self.opener.open.call_args_list[1].args, (URL,))

    def test_bad_grants_and_corrupt_payload_never_execute(self):
        for grant, body in [({}, WORKER), ({"sha256": SHA}, WORKER),
                            ({**self.grant, "sha256": "b" * 64}, WORKER),
                            ({**self.grant, "url": "https://attacker.invalid/worker"}, WORKER),
                            (self.grant, b"corrupt executable")]:
            with self.subTest(grant=grant):
                self.execute.reset_mock()
                with self.assertRaises(SystemExit) as failure:
                    self.run_worker(grant, io.BytesIO(body))
                self.assertEqual(failure.exception.code, 1)
                self.execute.assert_not_called()
        self.assertNotIn(self.environment["MAR_DOWNLOAD_TOKEN"], self.logs.getvalue())

    def test_size_cap_prevents_execution_even_if_stream_keeps_producing_bytes(self):
        class Stream(io.BytesIO):
            reads = 0

            def read(self, _size):
                self.reads += 1
                if self.reads > 130:
                    raise AssertionError("download was not bounded by the size cap")
                return b"x" * (1024 * 1024)
        # Keep disk usage bounded while the actual streaming cap is exercised.
        with patch("builtins.open", mock_open()):
            with self.assertRaises(SystemExit) as failure:
                self.run_worker(body=Stream())
        self.assertEqual(failure.exception.code, 1)
        self.assertIn("RuntimeError", self.logs.getvalue())
        self.execute.assert_not_called()

    def test_customer_cache_verifies_worker_without_vendor_download(self):
        self.aws.get_parameter.side_effect = None
        self.aws.get_parameter.return_value = {"Parameter": {"Value": json.dumps({
            "Release": "a" * 64, "WorkerSHA": SHA, "Bucket": "customer-cache", "WorkerKey": "worker"})}}
        self.aws.get_object.return_value = {"Body": io.BytesIO(WORKER)}
        self.run_worker()
        self.opener.open.assert_not_called()
        self.aws.get_object.assert_called_once_with(Bucket="customer-cache", Key="worker", ExpectedBucketOwner="123456789012")
        self.execute.assert_called_once()


if __name__ == "__main__":
    unittest.main()
