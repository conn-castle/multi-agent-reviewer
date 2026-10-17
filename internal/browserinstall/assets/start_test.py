# Exercise the actual Lambda handlers at their AWS/HTTP boundaries offline.
import importlib.util
import json
import os
import sys
import types
import unittest
from unittest.mock import Mock, patch


class ClientError(Exception):
    def __init__(self, code):
        self.response = {"Error": {"Code": code}}


sys.modules["boto3"] = types.SimpleNamespace(client=Mock())
sys.modules["botocore.exceptions"] = types.SimpleNamespace(ClientError=ClientError)
spec = importlib.util.spec_from_file_location("starter", os.path.join(os.path.dirname(__file__), "start.py"))
starter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(starter)


class WorkflowCallbacks(unittest.TestCase):
    def setUp(self):
        self.event = {"ResponseURL": "https://callback.invalid/", "StackId": "stack", "RequestId": "request-id", "LogicalResourceId": "Installation", "RequestType": "Create"}
        self.aws = Mock()
        starter.boto3.client.return_value = self.aws
        self.http = patch.object(starter.urllib.request, "urlopen").start()
        self.addCleanup(patch.stopall)
        self.http.return_value.__enter__.return_value.status = 200

    def ready(self):
        self.aws.get_parameter.return_value = {"Parameter": {"Value": json.dumps({"RequestId": "request-id", "SetupURL": "https://customer.invalid/setup?token=limited"})}}

    def response(self):
        return json.loads(self.http.call_args.args[0].data)

    def test_verified_result_and_lost_callback_always_repeat_success(self):
        self.ready()
        self.http.side_effect = OSError("response lost after acceptance")
        with self.assertRaises(OSError):
            starter.failure_handler(self.event, None)
        first = self.response()
        self.http.side_effect = None
        self.assertEqual(starter.failure_handler(self.event, None), {"Status": "SUCCESS"})
        self.assertEqual(self.response(), first)
        self.assertFalse(first["NoEcho"])
        self.assertEqual(first["Data"]["SetupURL"], "https://customer.invalid/setup?token=limited")

    def test_missing_result_fails_even_when_worker_never_started(self):
        self.aws.get_parameter.side_effect = ClientError("ParameterNotFound")
        self.assertEqual(starter.failure_handler(self.event, None), {"Status": "FAILED"})
        self.assertEqual(self.response()["Status"], "FAILED")

    def test_read_outage_does_not_invent_a_failed_installation(self):
        self.aws.get_parameter.side_effect = ClientError("AccessDeniedException")
        with self.assertRaises(RuntimeError):
            starter.failure_handler(self.event, None)
        self.http.assert_not_called()

    def test_uncertain_start_never_sends_a_contradictory_failure(self):
        self.aws.start_execution.side_effect = OSError("response lost")
        with patch.dict(os.environ, {"MAR_INSTALL_WORKFLOW": "arn:aws:states:us-east-1:123456789012:stateMachine:MarBrowserInstaller"}):
            with self.assertRaises(RuntimeError):
                starter.handler(self.event, None)
            self.http.assert_not_called()
            self.aws.start_execution.side_effect = ClientError("ExecutionAlreadyExists")
            starter.handler(self.event, None)
        self.http.assert_not_called()
        submitted = json.loads(self.aws.start_execution.call_args.kwargs["input"])
        self.assertNotIn("MAR_CFN_RESPONSE_URL", [env["Name"] for env in submitted["env"]])


if __name__ == "__main__":
    unittest.main()
