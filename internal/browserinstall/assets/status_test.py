import io
import json
from datetime import datetime, timedelta, timezone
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
        self.mod.PUBLIC_FAILURE_REASONS = set(json.loads((base.parent.parent/"branding/assets/installation-failures.json").read_text()))
        exec(compile((base/"app-logging.py").read_text()+"\n"+(base/"control.py").read_text()+"\n"+(base/"status.py").read_text(), "status", "exec"), self.mod.__dict__)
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
        self.real_vendor = self.mod.vendor
        self.vendor = patch.object(self.mod, "vendor", return_value=(200, {"accepted": True}, {})).start()
        self.addCleanup(patch.stopall)

    def state(self, phase, version):
        self.fixture.starter.progress(phase,"Private message never sent",self.c["release"])
        self.versions[self.mod.PREFIX+"progress"] = version

    def assert_delivery_failures(self, output, status, count=1):
        self.assertEqual(start_test.diagnostics(output.getvalue()), [{
            "event": "installation_status_reporter_failed",
            "level": "WARNING" if status == 429 or status >= 500 else "ERROR",
            "error_type": "RuntimeError",
            "action": "Inspect the status reporter and retained progress; the next scheduled run retries delivery. Installation work is independent.",
            "service_http_status": status,
            "delivery_action": "Automatic retry is scheduled. If authorization remains rejected, renew download access through ContinueSetup; installation work is retained.",
        }] * count)

    def test_narrow_delivery_survives_lost_response_and_expired_download_access(self):
        self.state("connect_github", 9)
        self.mod.write("download-authorization", {"installation_id": self.c["installation"], "release_id": self.c["release"], "token": "e"*43,"expires_at": 1}, True)
        self.vendor.side_effect = [(503, {"error":"private upstream detail"}, {}),(200,{"accepted":True},{}),(200,{"accepted":True},{})]
        output = io.StringIO()
        with self.assertRaises(RuntimeError) as exc, patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.handler({}, None)
        self.assertEqual(str(exc.exception), "Installation status could not be delivered; inspect the reporter logs. Existing installation work is retained.")
        self.assertTrue(exc.exception.__suppress_context__)
        self.assertIsNone(exc.exception.__cause__)
        self.assertEqual(str(exc.exception.__context__), "Limited status delivery failed; automatic retry is scheduled")
        self.assert_delivery_failures(output, 503)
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
        self.assertEqual(self.mod.read("status-delivery"), {"release": self.c["release"], "sequence": 9})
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

    def test_malformed_acceptance_retries_on_the_same_schedule(self):
        self.state("installing", 7)
        self.vendor.return_value = (200, {"accepted": "private upstream detail"}, {})
        output = io.StringIO()
        clock = [0]
        def sleep(delay):
            clock[0] += delay
        context = types.SimpleNamespace(get_remaining_time_in_millis=lambda: 70000 - clock[0] * 1000)
        with patch.object(self.mod.time, "monotonic", side_effect=lambda: clock[0]), patch.object(self.mod.time, "sleep", side_effect=sleep):
            with self.assertRaises(RuntimeError) as exc, patch.object(self.mod.app_log.handlers[0], "stream", output):
                self.mod.handler({"source": "aws.events"}, context)
        self.assertEqual(str(exc.exception), "Status delivery is unconfirmed; the next scheduled invocation retries it")
        self.assert_delivery_failures(output, 200, count=6)
        self.assertEqual(clock[0], 50)
        self.assertEqual(self.vendor.call_args_list, [self.vendor.call_args_list[0]] * 6)
        self.assertIsNone(self.mod.read("status-delivery"))
        self.assertEqual(self.disabled, [])

    def test_broken_http_response_is_a_temporary_delivery_failure(self):
        # A malformed status line is the same transport failure vendor already
        # reports as a temporary 503 for a connection error; it fails this
        # delivery for the next scheduled run exactly as before.
        self.state("installing", 7)
        self.vendor.side_effect = self.mod.http.client.BadStatusLine("PRIVATE_STATUS_LINE")
        output = io.StringIO()
        with self.assertRaises(RuntimeError) as exc, patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.handler({}, None)
        self.assertEqual(str(exc.exception), "Installation status could not be delivered; inspect the reporter logs. Existing installation work is retained.")
        self.assert_delivery_failures(output, 503)
        self.assertNotIn("PRIVATE_STATUS_LINE", output.getvalue())
        self.assertIsNone(self.mod.read("status-delivery"))

    def test_invalid_response_body_is_an_error_without_an_unsent_status(self):
        # Through the real vendor decoder: a 200 whose body is not a JSON
        # object breaks the contract and will not recover on retry.
        self.state("installing", 7)
        self.vendor.side_effect = self.real_vendor
        class Response:
            code = 200
            headers = {}
            def __enter__(self): return self
            def __exit__(self, *args): return False
            def read(self, limit): return b"PRIVATE not json"
        opener = types.SimpleNamespace(open=lambda request, timeout: Response())
        output = io.StringIO()
        with patch.object(self.mod.urllib.request, "build_opener", return_value=opener), \
                self.assertRaises(RuntimeError), patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.handler({}, None)
        self.assertEqual(start_test.diagnostics(output.getvalue()), [{
            "event": "installation_status_reporter_failed",
            "level": "ERROR",
            "error_type": "RuntimeError",
            "action": "Inspect the status reporter and retained progress; the next scheduled run retries delivery. Installation work is independent.",
            "reason": "response_invalid",
        }])
        self.assertIsNone(self.mod.read("status-delivery"))

    def test_native_preparation_reports_only_approved_messages(self):
        for message in ("Preparing review tools", "Download interrupted. Retrying automatically."):
            self.mod.progress("installing",message,self.c["release"])
            self.mod.handler({},None)
            self.assertEqual(self.vendor.call_args.args[1]["message"],message)
        self.mod.progress("installing","PRIVATE URL and credential material",self.c["release"])
        self.mod.handler({},None)
        self.assertNotIn("message",self.vendor.call_args.args[1])

    def test_failure_reports_safe_recovery_reason_without_private_logs(self):
        self.mod.progress("failed", "PRIVATE stack error and URL", self.c["release"], reason="review_infrastructure_failed")
        self.mod.handler({}, None)
        body = self.vendor.call_args.args[1]
        self.assertEqual(body["stage"], "needs_attention")
        self.assertEqual(body["reason"], "review_infrastructure_failed")
        self.assertNotIn("PRIVATE", json.dumps(body))
        # Preflight's do-not-resume pauses keep their specific recovery.
        for reason in ["application_exists", "connection_proof_conflict"]:
            self.mod.progress("paused", "PRIVATE stack name and support detail", self.c["release"], reason=reason)
            self.mod.handler({}, None)
            body = self.vendor.call_args.args[1]
            self.assertEqual((body["stage"], body["reason"]), ("needs_attention", reason))
            self.assertNotIn("PRIVATE", json.dumps(body))
        # An automatic administrator-check retry carries its reason while
        # installing; only a stop reports one.
        self.mod.progress("waiting_github", "PRIVATE retry detail", self.c["release"], reason="github_unavailable")
        self.mod.handler({}, None)
        body = self.vendor.call_args.args[1]
        self.assertEqual(body["stage"], "installing")
        self.assertNotIn("reason", body)
        self.mod.progress("failed", "PRIVATE detail", self.c["release"], reason="PRIVATE error")
        self.mod.handler({}, None)
        self.assertNotIn("reason", self.vendor.call_args.args[1])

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
            output = io.StringIO()
            with self.assertRaises(RuntimeError), patch.object(self.mod.app_log.handlers[0], "stream", output):
                self.mod.handler({}, None)
            self.assertEqual(start_test.diagnostics(output.getvalue()), [{
                "event": "installation_status_reporter_failed",
                "level": "ERROR",
                "error_type": "RuntimeError",
                "action": "Inspect the status reporter and retained progress; the next scheduled run retries delivery. Installation work is independent.",
            }])
        self.vendor.assert_not_called()
        self.assertEqual(self.disabled,[])
        del self.aws.parameters[self.mod.PREFIX+"control"]
        self.assertEqual(self.mod.handler({},None),{"status":"waiting_for_setup"})

    def test_direct_delivery_start_names_the_installation_execution(self):
        self.fixture.starter.progress("installing", "Private message never sent", self.c["release"], execution=self.c["execution"])
        self.versions[self.mod.PREFIX+"progress"] = 3
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.handler({}, None)
        starts = [record for record in map(json.loads, output.getvalue().splitlines()) if record.get("operation") == "invocation_start"]
        self.assertEqual([(record["mode"], record.get("execution_arn")) for record in starts], [("direct", self.c["execution"])])

    def test_work_log_matches_installer_record_shape_and_keeps_padded_request_ids(self):
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.work_log("installer_status", "invocation_start", http_request="YWJjZA==")
        record = json.loads(output.getvalue())
        self.assertEqual((record.get("event"), "msg" in record, "level" in record, record.get("http_request_id")),
                         ("work_phase", False, False, "YWJjZA=="))

    def test_work_log_drops_credential_shaped_identities(self):
        machine = "arn:aws:states:us-east-1:123456789012:execution:Install:"
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.mod.work_log("installer_status", "invocation_start", execution=machine + "ghp_" + "a" * 36, http_request="AKIA" + "A" * 16)
            self.mod.work_log("installer_status", "invocation_start", execution=machine + "setup", http_request="request-1")
        records = [json.loads(line) for line in output.getvalue().splitlines()]
        self.assertEqual([(r.get("execution_arn"), r.get("http_request_id")) for r in records], [(None, None), (machine + "setup", "request-1")])

    def test_idle_schedule_without_setup_or_changed_progress_emits_no_logs(self):
        self.state("paused", 2)
        self.mod.write("status-delivery", {"release": self.c["release"], "sequence": 2}, True)
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output), patch.object(self.mod.time, "sleep"):
            self.assertEqual(self.mod.handler({"source": "aws.events"}, None)["status"], "delivered")
            self.assertEqual(self.vendor.call_count, 1)
            del self.aws.parameters[self.mod.PREFIX + "control"]
            self.assertEqual(self.mod.handler({"source": "aws.events"}, None)["status"], "waiting_for_setup")
        self.assertEqual(output.getvalue(), "")

    def test_scheduled_samples_deliver_changes_within_ten_seconds_and_stop_on_completion(self):
        self.state("installing", 2)
        clock = [0]
        def sleep(delay):
            clock[0] += delay
            if clock[0] >= 20:
                self.state("complete", 3)
        context = types.SimpleNamespace(get_remaining_time_in_millis=lambda: 70000 - clock[0] * 1000)
        with patch.object(self.mod.time, "monotonic", side_effect=lambda: clock[0]), patch.object(self.mod.time, "sleep", side_effect=sleep):
            self.mod.handler({"source": "aws.events"}, context)
        self.assertEqual([call.args[1]["stage"] for call in self.vendor.call_args_list], ["installing", "installing", "aws_complete"])
        self.assertEqual(clock[0], 20)
        self.assertEqual(len(self.disabled), 1)

    def test_superseded_sample_is_logged_with_its_execution_even_when_a_later_sample_delivers(self):
        self.fixture.starter.progress("installing", "Private message never sent", self.c["release"], execution=self.c["execution"])
        self.versions[self.mod.PREFIX+"progress"] = 2
        clock = [0]
        def sleep(delay):
            clock[0] += delay
            if clock[0] >= 10:
                self.versions[self.mod.PREFIX+"progress"] = 3
        self.vendor.side_effect = [(200, {"accepted": False}, {})] + [(200, {"accepted": True}, {})] * 5
        context = types.SimpleNamespace(get_remaining_time_in_millis=lambda: 70000 - clock[0] * 1000)
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output), \
                patch.object(self.mod.time, "monotonic", side_effect=lambda: clock[0]), patch.object(self.mod.time, "sleep", side_effect=sleep):
            self.assertEqual(self.mod.handler({"source": "aws.events"}, context)["status"], "delivered")
        receipts = [record for record in map(json.loads, output.getvalue().splitlines()) if record.get("event") == "installation_status_receipt"]
        self.assertEqual([(r["outcome"], r.get("execution_arn")) for r in receipts], [("superseded", self.c["execution"])])
        # Unchanged heartbeat samples after the delivery add no records.
        self.assertEqual(sum(1 for line in output.getvalue().splitlines() if json.loads(line).get("event") == "work_phase"), 1)

    def test_waiting_phases_report_once_a_minute_and_active_work_every_ten_seconds(self):
        # Waiting on the user (or on recovery) still sends one heartbeat per
        # scheduled run, so MAR's three-minute freshness rule stays true.
        clock = [0]
        def sleep(delay):
            clock[0] += delay
        context = types.SimpleNamespace(get_remaining_time_in_millis=lambda: 70000 - clock[0] * 1000)
        def run(phase, version, updated=None):
            self.vendor.reset_mock()
            clock[0] = 0
            self.state(phase, version)
            if updated:
                self.mod.write("progress", {"phase": phase, "message": "Private message never sent", "release": self.c["release"], "updated": updated}, True)
            self.mod.handler({"source": "aws.events"}, context)
            return self.vendor.call_count
        def nanoseconds(moment):
            # Installer progress written by Go carries nine fractional digits.
            return moment.strftime("%Y-%m-%dT%H:%M:%S.") + f"{moment.microsecond:06d}379Z"
        now = datetime.now(timezone.utc)
        with patch.object(self.mod.time, "monotonic", side_effect=lambda: clock[0]), patch.object(self.mod.time, "sleep", side_effect=sleep):
            # GitHub setup is ready but its private setup link isn't yet: the
            # wizard is still waiting on AWS.
            self.assertEqual(run("connect_github", 5), 6)
            self.assertEqual(run("connect_github", 5, nanoseconds(now)), 6)
            # A link that never arrived (expired authorization, mismatched
            # outcome) no longer keeps the run sampling an hour later.
            self.assertEqual(run("connect_github", 5, nanoseconds(now - timedelta(hours=1))), 1)
            self.mod.write("bootstrap-outcome", {"installation": self.c["installation"], "release": self.c["release"], "handoff": "v1." + "A" * 80}, True)
            self.assertEqual(run("connect_github", 5), 1)
            self.assertEqual(run("failed", 6), 1)
            self.assertEqual(run("connecting_github", 7), 6)
            self.assertEqual(run("verifying_github_repositories", 8), 6)
            self.assertEqual(self.vendor.call_args.args[1]["stage"], "github_connecting")
            for phase in ["awaiting_github_app", "awaiting_github_repositories"]:
                self.assertEqual(run(phase, 8), 1)
                self.assertEqual(self.vendor.call_args.args[1]["stage"], "github_connecting")
            # Automatic account linking is active AWS work, not a user wait.
            self.assertEqual(run("linking_account", 9), 6)
            # A superseded report of a waiting phase keeps sampling for the
            # newest state instead of ending the run on stale data.
            self.vendor.side_effect = [(200, {"accepted": False}, {})] + [(200, {"accepted": True}, {})] * 5
            self.assertEqual(run("failed", 6), 2)
        self.assertEqual(self.disabled, [])

    def test_superseded_completion_neither_rewinds_receipt_nor_stops_schedule(self):
        # An overlapping run stored a newer sequence; this run's older
        # completion snapshot is reported back as not accepted.
        self.mod.write("status-delivery", {"release": self.c["release"], "sequence": 11}, True)
        self.state("complete", 10)
        self.mod.handler({}, None)
        self.vendor.assert_not_called()
        self.state("complete", 12)
        self.vendor.return_value = (200, {"accepted": False}, {})
        output = io.StringIO()
        with patch.object(self.mod.app_log.handlers[0], "stream", output):
            self.assertEqual(self.mod.handler({}, None), {"status": "superseded", "fast": True})
        self.assertEqual([record["outcome"] for record in start_test.diagnostics(output.getvalue())], ["superseded"])
        self.assertEqual(self.vendor.call_args.args[1]["sequence"], 12)
        self.assertEqual(self.mod.read("status-delivery")["sequence"], 11)
        self.assertEqual(self.disabled, [])
        # Canonical progress moves on while an accepted completion is in flight.
        def newer(*_args):
            self.versions[self.mod.PREFIX + "progress"] = 13
            return (200, {"accepted": True}, {})
        self.vendor.side_effect = newer
        self.mod.handler({}, None)
        self.assertEqual(self.disabled, [])
        # The newest completion is delivered and acknowledged; only then stop.
        self.vendor.side_effect = None
        self.vendor.return_value = (200, {"accepted": True}, {})
        self.mod.handler({}, None)
        self.assertEqual(self.vendor.call_args.args[1]["sequence"], 13)
        self.assertEqual(self.mod.read("status-delivery")["sequence"], 13)
        self.assertEqual(self.disabled, ["MultiAgentReviewerInstallationStatus"])

    def test_stale_non_complete_progress_auto_disables_status_schedule_after_48h(self):
        stale = (datetime.now(timezone.utc) - timedelta(hours=48, minutes=1)).strftime("%Y-%m-%dT%H:%M:%S.000000Z")
        fresh = (datetime.now(timezone.utc) - timedelta(hours=47, minutes=59)).strftime("%Y-%m-%dT%H:%M:%S.000000Z")
        for phase in ("starting", "failed", "paused", "connect_github"):
            with self.subTest(phase=phase):
                self.disabled.clear()
                self.vendor.reset_mock()
                self.mod.write("progress", {"phase": phase, "message": "Stalled", "release": self.c["release"], "execution": self.c["execution"], "updated": fresh}, True)
                self.versions[self.mod.PREFIX + "progress"] = 5
                self.mod.handler({}, None)
                self.assertEqual(self.vendor.call_count, 1)
                self.assertEqual(self.disabled, [])

                self.vendor.reset_mock()
                self.mod.write("progress", {"phase": phase, "message": "Stalled", "release": self.c["release"], "execution": self.c["execution"], "updated": stale}, True)
                output = io.StringIO()
                with patch.object(self.mod.app_log.handlers[0], "stream", output), \
                        patch.object(self.mod.time, "sleep") as sleep:
                    result = self.mod.handler({"source": "aws.events"}, None)
                self.assertEqual(result, {"status": "inactive", "fast": False})
                self.vendor.assert_not_called()
                sleep.assert_not_called()
                self.assertEqual(self.disabled, ["MultiAgentReviewerInstallationStatus"])
                records = [json.loads(line) for line in output.getvalue().splitlines()]
                self.assertTrue(any(r.get("event") == "installation_status_receipt" and r.get("outcome") == "inactive" for r in records))

        # Stale complete phase must still deliver completion and follow normal ack flow.
        self.disabled.clear()
        self.vendor.reset_mock()
        self.mod.write("progress", {"phase": "complete", "message": "Done", "release": self.c["release"], "execution": self.c["execution"], "updated": stale}, True)
        self.versions[self.mod.PREFIX + "progress"] = 9
        self.assertEqual(self.mod.handler({}, None), {"status": "complete", "fast": False})
        self.assertEqual(self.vendor.call_count, 1)
        self.assertEqual(self.disabled, ["MultiAgentReviewerInstallationStatus"])

    def test_missing_progress_auto_disables_status_schedule_only_after_48h_with_numeric_created(self):
        del self.aws.parameters[self.mod.PREFIX + "progress"]
        now = 1700000000
        for created, should_disable in [
            (now - 47 * 3600, False),
            (now - 48 * 3600 - 1, True),
            (float(now - 48 * 3600 - 1), True),
            (None, False),
            (True, False),
            ("old", False),
        ]:
            with self.subTest(created=created):
                self.disabled.clear()
                ctrl = dict(self.c)
                if created is None:
                    ctrl.pop("created", None)
                else:
                    ctrl["created"] = created
                self.mod.write("control", ctrl, True)
                with patch.object(self.mod.time, "time", return_value=now):
                    if should_disable:
                        output = io.StringIO()
                        with patch.object(self.mod.app_log.handlers[0], "stream", output):
                            result = self.mod.handler({"source": "aws.events"}, None)
                        self.assertEqual(result, {"status": "inactive", "fast": False})
                        self.assertEqual(self.disabled, ["MultiAgentReviewerInstallationStatus"])
                        records = [json.loads(line) for line in output.getvalue().splitlines()]
                        self.assertTrue(any(r.get("event") == "installation_status_receipt" and r.get("outcome") == "inactive" for r in records))
                    else:
                        output = io.StringIO()
                        with self.assertRaises(RuntimeError), patch.object(self.mod.app_log.handlers[0], "stream", output):
                            self.mod.handler({}, None)
                        self.assertEqual(self.disabled, [])

if __name__ == "__main__":unittest.main()
