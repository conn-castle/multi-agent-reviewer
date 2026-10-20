import json
import os
from pathlib import Path
import types
import unittest
from unittest.mock import patch
import start_test


class Status(unittest.TestCase):
    def setUp(self):
        self.fixture = start_test.Controls()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.c = self.fixture.create()
        self.aws = self.fixture.aws
        base = Path(__file__).parent
        self.mod = types.ModuleType("status")
        exec(compile((base/"control.py").read_text()+"\n"+(base/"status.py").read_text(), "status", "exec"), self.mod.__dict__)
        self.get = self.aws.get_parameter
        self.versions = {}
        def get(Name, **kwargs):
            result = self.get(Name, **kwargs)
            result["Parameter"]["Version"] = self.versions.get(Name, 1)
            return result
        self.aws.get_parameter = get
        self.disabled = []
        self.aws.disable_rule = lambda Name: self.disabled.append(Name)
        self.env = patch.dict(os.environ, {"MAR_STATUS_RULE": "MultiAgentReviewerInstallationStatus"})
        self.env.start()
        self.addCleanup(self.env.stop)
        self.vendor = patch.object(self.mod, "vendor", return_value=(200, {"accepted": True}, {})).start()
        self.addCleanup(patch.stopall)

    def state(self, phase, version):
        self.fixture.starter.progress(phase,"Private message never sent",self.c["release"])
        self.versions[self.mod.PREFIX+"progress"] = version

    def test_narrow_delivery_survives_lost_response_and_expired_download_access(self):
        self.state("connect_github", 9)
        self.mod.write("download-authorization", {"installation_id": self.c["installation"], "release_id": self.c["release"], "token": "e"*43,"expires_at": 1}, True)
        self.vendor.side_effect = [(503, {"error":"unavailable"}, {}),(200,{"accepted":True},{}),(200,{"accepted":True},{})]
        with self.assertRaises(RuntimeError): self.mod.handler({},None)
        self.assertIsNone(self.mod.read("status-delivery"))
        self.mod.handler({},None)
        first = self.vendor.call_args_list[0]
        self.assertEqual(first,self.vendor.call_args_list[1])
        path,body,key = first.args
        self.assertEqual(path,"status")
        self.assertEqual(set(body),{"installation_id","release_id","stage","sequence","observed_at"})
        self.assertEqual(body["stage"],"github_setup")
        self.assertEqual(body["sequence"],9)
        self.assertRegex(key,r"^[A-Za-z0-9_-]{43}$")
        self.assertNotEqual(key,"e"*43)
        self.mod.handler({},None)
        self.assertEqual(self.vendor.call_count,3)
        self.assertEqual(self.disabled,[])
        # The verified outcome arrives after the phase write: the same version
        # now carries only its opaque browser-key envelope, never the URL.
        handoff = "v1." + "A"*80
        self.vendor.side_effect = None
        self.mod.write("bootstrap-outcome", {"installation": self.c["installation"], "release": self.c["release"], "management_url": "https://private.lambda-url.us-east-1.on.aws/", "handoff": handoff}, True)
        self.mod.handler({},None)
        body = self.vendor.call_args.args[1]
        self.assertEqual((body["sequence"], body["handoff"]), (9, handoff))
        self.assertNotIn("lambda-url", json.dumps(body))
        self.mod.write("bootstrap-outcome", {"installation": self.c["installation"], "release": "b"*64, "handoff": handoff}, True)
        self.mod.handler({},None)
        self.assertNotIn("handoff", self.vendor.call_args.args[1])

    def test_latest_progress_after_outage_and_terminal_ack_stops_schedule(self):
        self.state("installing",2)
        self.vendor.return_value=(503,{}, {})
        with self.assertRaises(RuntimeError):self.mod.handler({},None)
        self.state("complete",12)
        self.vendor.return_value=(200,{"accepted":True},{})
        self.mod.handler({},None)
        self.assertEqual(self.vendor.call_args.args[1]["stage"],"aws_complete")
        self.assertEqual(self.disabled,["MultiAgentReviewerInstallationStatus"])
        self.mod.handler({},None)
        self.assertEqual(self.vendor.call_count,2)
        self.assertEqual(len(self.disabled),2)

    def test_no_completion_on_missing_bad_or_wrong_release_state(self):
        for phase in ["invented","complete"]:
            self.state(phase,4)
            if phase == "complete":
                self.fixture.starter.progress("complete","private","wrong-release")
            with self.assertRaises(RuntimeError):self.mod.handler({},None)
        self.vendor.assert_not_called()
        self.assertEqual(self.disabled,[])
        del self.aws.parameters[self.mod.PREFIX+"control"]
        self.assertEqual(self.mod.handler({},None),{"status":"waiting_for_setup"})

if __name__ == "__main__":unittest.main()
