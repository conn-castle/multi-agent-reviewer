# Offline tests of the actual packaged handlers, not copies of their logic.
import base64
import re
import copy
import hashlib
import hmac
import io
import json
import os
from pathlib import Path
import sys
import types
import unittest
from unittest.mock import Mock, patch


def diagnostics(raw):
    return [record for record in map(json.loads, raw.splitlines()) if record.get("event") != "work_phase"]


class ClientError(Exception):
    def __init__(self, code, message=""):
        self.response = {"Error": {"Code": code, "Message": message}}


class AWS:
    def __init__(self):
        self.parameters = {}
        self.executions = {}
        self.starts = []
        self.lost = False
        self.application = False

    def describe_regions(self, **_):
        return {"Regions": [{"RegionName": "us-east-1"}]}

    def get_parameter(self, Name, **_):
        if Name not in self.parameters:
            raise ClientError("ParameterNotFound")
        return {"Parameter": {"Value": self.parameters[Name], "Type": "SecureString"}}

    def put_parameter(self, Name, Value, Overwrite, **_):
        if Name in self.parameters and not Overwrite:
            raise ClientError("ParameterAlreadyExists")
        self.parameters[Name] = Value
        return {"Version": 1}

    def start_execution(self, stateMachineArn, name, input):
        arn = stateMachineArn.replace(":stateMachine:", ":execution:") + ":" + name
        if arn in self.executions:
            raise ClientError("ExecutionAlreadyExists")
        self.starts.append(arn)
        self.executions[arn] = {"executionArn": arn, "stateMachineArn": stateMachineArn, "status": "RUNNING", "input": input}
        if self.lost:
            raise OSError("synthetic lost start response")
        return {"executionArn": arn}

    def describe_execution(self, executionArn):
        if executionArn not in self.executions:
            raise ClientError("ExecutionDoesNotExist")
        return self.executions[executionArn]

    def describe_stacks(self, **_):
        if self.application:
            return {"Stacks": [{"StackName": "MultiAgentReviewer"}]}
        raise ClientError("ValidationError", "Stack does not exist")


class Controls(unittest.TestCase):
    def setUp(self):
        self.aws = AWS()
        self.env = {"MAR_EXPECTED_ACCOUNT": "123456789012", "MAR_INSTALL_WORKFLOW": "arn:aws:states:us-east-1:123456789012:stateMachine:MultiAgentReviewerInstaller", "MAR_INSTALLATION_ID": "c39b4041-1eb8-4811-9654-23ebd3e24a43", "MAR_RELEASE_ID": "a"*64, "MAR_INITIAL_ADMIN_ID": "77", "MAR_SETUP_TOKEN": "s"*43, "MAR_DOWNLOAD_TOKEN": "d"*43, "MAR_PROGRESS_URL": "https://example.lambda-url.us-east-1.on.aws/", "AWS_REGION": "us-east-1"}
        self.patchers = [patch.dict(os.environ,self.env), patch.dict(sys.modules, {"boto3": types.SimpleNamespace(client=lambda _, **kwargs:self.aws, Session=lambda:types.SimpleNamespace(get_credentials=lambda:types.SimpleNamespace(get_frozen_credentials=lambda:None))), "botocore.auth":types.SimpleNamespace(SigV4Auth=lambda *_args:types.SimpleNamespace(add_auth=lambda _request:None)), "botocore.awsrequest":types.SimpleNamespace(AWSRequest=lambda **kwargs:types.SimpleNamespace(headers=kwargs["headers"])), "botocore.config": types.SimpleNamespace(Config=lambda **kwargs:kwargs), "botocore.exceptions":types.SimpleNamespace(ClientError=ClientError)})]
        for item in self.patchers:
            item.start()
            self.addCleanup(item.stop)
        self.modules = {}
        base = Path(__file__).parent
        for name in ["start", "preflight", "progress"]:
            module = types.ModuleType(name)
            if name == "progress":
                branding = base.parent.parent / "branding" / "assets"
                shared = "\n".join(path.read_text() for path in (
                    branding / "journey.css", branding / "progress.css", branding / "wizard.css",
                    base.parent.parent / "githubonboarding" / "setup.css",
                ))
                module.JOURNEY_CSS = re.sub(r"@font-face\s*\{[^}]*\}", "", shared)
                module.JOURNEY_LOGO = "data:image/svg+xml;base64," + base64.b64encode((branding / "logo.svg").read_bytes()).decode()
            exec(compile((base/"app-logging.py").read_text()+"\n"+(base/"control.py").read_text()+"\n"+(base/(name+".py")).read_text(),name,"exec"),module.__dict__)
            self.modules[name] = module
        self.starter = self.modules["start"]
        self.http = patch.object(self.starter.urllib.request,"urlopen").start()
        self.addCleanup(patch.stopall)
        self.http.return_value.__enter__.return_value.status = 200
        self.event = {"RequestType":"Create","RequestId":"request-id","ResponseURL":"https://callback.invalid/","StackId":"stack","LogicalResourceId":"Installation", "ResourceProperties":{"WorkerSHA256":"b"*64,"ReleaseSHA256":"c"*64,"Release":"a"*64,"Administrator":"77","InstallationID":self.env["MAR_INSTALLATION_ID"],"SetupToken":"s"*43,"DownloadToken":"d"*43}}

    def create(self):
        self.starter.handler(self.event,None)
        return self.starter.control()

    def test_aws_failure_logs_service_request_id(self):
        error = ClientError("AccessDenied", "private service detail")
        error.response["ResponseMetadata"] = {"RequestId": "installer-service-1"}
        output = io.StringIO()
        with patch.object(self.aws, "get_parameter", side_effect=error), patch.object(self.starter.app_log.handlers[0], "stream", output):
            with self.assertRaisesRegex(RuntimeError, "Installer state could not be read"):
                self.starter.read("control")
        self.assertEqual(diagnostics(output.getvalue())[0], {
            "event": "installer_aws_failed", "operation": "SSM.GetParameter",
            "error_code": "AccessDenied", "service_request_id": "installer-service-1",
        })

    def test_configured_level_filters_preflight_handler_logs(self):
        c = self.create()
        self.starter.progress("complete", "Saved setup status", c["release"], execution=c["execution"])
        execution = self.starter.execution_arn("manual-renewal")
        event = {"operation": "failure", "state": {"phase": "bootstrap",
                 "execution": execution, "build_error": "BuildStartFailed"}}
        base = Path(__file__).parent
        source = "\n".join((base / name).read_text() for name in
                           ["app-logging.py", "control.py", "preflight.py"])
        for level in [None, "DEBUG", "INFO", "WARN", "ERROR", "", "info"]:
            with self.subTest(level=level), patch.dict(os.environ):
                if level is None:
                    os.environ.pop("MAR_LOG_LEVEL", None)
                else:
                    os.environ["MAR_LOG_LEVEL"] = level
                mod = types.ModuleType("preflight")
                output = io.StringIO()
                if level in ["", "info"]:
                    with self.assertRaisesRegex(ValueError, "MAR_LOG_LEVEL must be DEBUG, INFO, WARN or ERROR"):
                        exec(source, mod.__dict__)
                    self.assertNotIn("handler", mod.__dict__)
                    continue
                with patch("sys.stdout", output):
                    exec(source, mod.__dict__)
                    self.assertEqual(mod.handler(event, None), {"status": "paused"})
                phases = [record for record in map(json.loads, output.getvalue().splitlines()) if record.get("event") == "work_phase"]
                self.assertEqual([record["operation"] for record in phases],
                                 [] if level in ["WARN", "ERROR"] else ["invocation_start", "record_build_failure"])
                if level == "ERROR":
                    self.assertEqual(output.getvalue(), "")
                else:
                    self.assertEqual(diagnostics(output.getvalue())[0], {
                        "event": "installer_bootstrap_failure_preserved_later_progress",
                        "level": "WARNING",
                        "error_code": "BuildStartFailed",
                    })
                with patch.object(self.aws, "get_parameter", side_effect=ClientError("AccessDenied")):
                    with self.assertRaisesRegex(RuntimeError, "Installer state could not be read"):
                        mod.handler(event, None)
                self.assertEqual(json.loads(output.getvalue().splitlines()[-1])["event"], "installer_aws_failed")

    def test_old_saved_control_is_rejected_and_preserved_without_start_or_repin(self):
        self.create()
        key = self.starter.PREFIX + "control"
        old = json.loads(self.aws.parameters[key])
        old.pop("installer_interface")
        old["bundle_sha256"] = old.pop("release_sha256")
        self.aws.parameters[key] = json.dumps(old)
        before = copy.deepcopy(self.aws.parameters)
        self.starter.handler(self.event, None)
        response = json.loads(self.http.call_args[0][0].data)
        self.assertEqual(response["Status"], "FAILED")
        self.assertIn("Unsupported installer", response["Reason"])
        self.assertIn("restart/migration", response["Reason"])
        self.assertEqual(self.aws.parameters, before)

    def test_malformed_saved_controls_fail_public_handlers_without_writes_or_start(self):
        self.create()
        original = copy.deepcopy(self.aws.parameters)
        key = self.starter.PREFIX + "control"
        valid = json.loads(original[key])
        malformed = ["[]", "[1]", '""', '"retained"', "0", "1", "false", "true", "null", "{", "{}", '{"installer_interface":5}']
        for field in ["installation", "release", "admin", "execution", "setup_digest", "progress_url", "worker_sha256", "release_sha256"]:
            missing = dict(valid)
            missing.pop(field)
            malformed.append(json.dumps(missing))
            wrong_type = dict(valid)
            wrong_type[field] = None
            malformed.append(json.dumps(wrong_type))
        for raw in malformed:
            for operation in ["Create", "Update", "prepare"]:
                with self.subTest(raw=raw, operation=operation):
                    self.aws.parameters = copy.deepcopy(original)
                    self.aws.parameters[key] = raw
                    before = copy.deepcopy(self.aws.parameters)
                    starts = list(self.aws.starts)
                    with patch.object(self.aws, "put_parameter", side_effect=AssertionError("malformed controls must not write")), patch.object(self.aws, "start_execution", side_effect=AssertionError("malformed controls must not start")):
                        if operation == "prepare":
                            with self.assertRaisesRegex(RuntimeError, "preserve.*AWS state.*restart/migration"):
                                self.modules["preflight"].handler({"operation":"prepare", "input":{}, "execution":valid["execution"]}, None)
                        else:
                            event = {**self.event, "RequestType":operation, "OldResourceProperties":dict(self.event["ResourceProperties"])}
                            self.starter.handler(event, None)
                            response = json.loads(self.http.call_args.args[0].data)
                            self.assertEqual(response["Status"], "FAILED")
                            self.assertIn("preserve", response["Reason"].lower())
                            self.assertIn("restart/migration", response["Reason"])
                    self.assertEqual(before, self.aws.parameters)
                    self.assertEqual(starts, self.aws.starts)

    def test_account_wide_existing_installation_blocks_new_controls_and_permission_failure_is_explicit(self):
        self.aws.describe_regions = lambda **kwargs: {"Regions": [{"RegionName":"us-east-1"},{"RegionName":"us-east-2"}]}
        original_client=self.starter.boto3.client
        def client(service, **kwargs):
            if service == "cloudformation" and kwargs.get("region_name") == "us-east-2":
                return types.SimpleNamespace(describe_stacks=lambda **kwargs:{"Stacks":[{"StackId":"arn:aws:cloudformation:us-east-2:123456789012:stack/MultiAgentReviewer/existing"}]})
            return self.aws
        with patch.object(self.starter.boto3,"client",side_effect=client):
            self.starter.handler(self.event,None)
        response=json.loads(self.http.call_args.args[0].data)
        self.assertEqual(response["Status"],"FAILED")
        self.assertIn("one installation per AWS account",response["Reason"])
        self.assertIn("us-east-2",response["Reason"])
        self.assertEqual(self.aws.parameters,{})
        self.assertEqual(self.aws.starts,[])
        self.aws.describe_regions=Mock(side_effect=ClientError("AccessDenied"))
        self.starter.handler(self.event,None)
        response=json.loads(self.http.call_args.args[0].data)
        self.assertEqual(response["Status"],"FAILED")
        self.assertIn("could not be checked",response["Reason"])
        self.assertEqual(self.aws.parameters,{})

    def test_account_inventory_uses_thread_safe_sdk_clients(self):
        import threading
        self.aws.describe_regions=lambda **kwargs:{"Regions":[{"RegionName":"us-east-1"},{"RegionName":"us-east-2"}]}
        def client(service, **kwargs):
            self.assertIs(threading.current_thread(),threading.main_thread(),"Boto3 default session must not construct clients on worker threads")
            return self.aws
        with patch.object(self.starter.boto3,"client",side_effect=client):
            self.assertIsNone(self.starter.existing_account_installation(self.event["StackId"]))

    def test_same_stack_is_allowed_but_empty_or_denied_stack_reads_are_not_absence(self):
        self.aws.describe_stacks=lambda **kwargs:{"Stacks":[{"StackId":self.event["StackId"]}]}
        self.assertIsNone(self.starter.existing_account_installation(self.event["StackId"]))
        self.aws.parameters.clear()
        self.aws.describe_stacks=lambda **kwargs:{"Stacks":[]}
        self.starter.handler(self.event,None)
        self.assertEqual(json.loads(self.http.call_args.args[0].data)["Status"],"FAILED")
        self.assertEqual(self.aws.parameters,{})
        self.aws.describe_stacks=Mock(side_effect=ClientError("AccessDenied"))
        self.starter.handler(self.event,None)
        self.assertEqual(json.loads(self.http.call_args.args[0].data)["Status"],"FAILED")
        self.assertEqual(self.aws.parameters,{})

    def test_controls_before_start_and_lost_response_replays_success(self):
        self.aws.lost = True
        with patch.object(self.starter.time, "time", return_value=1700000000):
            with self.assertRaises(OSError): self.create()
        self.http.assert_not_called()
        for name in ["control","attempt","progress","workflow"]: self.assertIn(self.starter.PREFIX+name,self.aws.parameters)
        self.assertEqual(self.starter.read("control")["created"], 1700000000)
        first = copy.deepcopy(self.aws.parameters)
        self.aws.lost = False
        with patch.object(self.starter.time, "time", return_value=1700000025):
            self.create()
        self.assertEqual(self.aws.parameters,first)
        self.assertEqual(self.starter.read("control")["created"], 1700000000)
        self.assertEqual(len(self.aws.starts),1)
        response = json.loads(self.http.call_args.args[0].data)
        self.assertEqual(response["Status"],"SUCCESS")
        self.assertEqual(response["Data"]["SetupURL"],self.env["MAR_PROGRESS_URL"]+"#token="+"s"*43)
        self.assertNotIn("callback",json.loads(next(iter(self.aws.executions.values()))["input"]))

    def test_update_rejects_approval_change_and_noop_never_starts(self):
        self.create()
        update = {**self.event,"RequestType":"Update","OldResourceProperties":copy.deepcopy(self.event["ResourceProperties"])}
        self.starter.handler(update,None)
        self.assertEqual(len(self.aws.starts),1)
        before=copy.deepcopy(self.aws.parameters)
        self.starter.handler({**self.event,"RequestType":"Unsupported"},None)
        self.assertEqual(json.loads(self.http.call_args.args[0].data)["Status"],"FAILED")
        self.assertEqual(before,self.aws.parameters)
        update["ResourceProperties"] = {**update["ResourceProperties"],"Administrator":"88"}
        self.starter.handler(update,None)
        self.assertEqual(json.loads(self.http.call_args.args[0].data)["Status"],"FAILED")
        self.assertEqual(len(self.aws.starts),1)

    def test_account_link_secret_stays_private_and_is_registered_once_across_retries(self):
        c=self.create();mod=self.modules["preflight"]
        captured=[]
        def profile(_path, body, _token):
            captured.append(body)
            return 503, {"error":"github_unavailable"}, {"retry-after":"60"}
        with patch.object(mod,"vendor",side_effect=profile):
            state=mod.normalize({},c["execution"])
            mod.verify(state);mod.verify(state)
        secret=self.aws.parameters["/multi-agent-reviewer/license/setup-link/"+c["installation"]]
        self.assertEqual(captured[0]["connection_hash"],hashlib.sha256(secret.encode()).hexdigest())
        self.assertEqual(captured[0]["connection_hash"],captured[1]["connection_hash"])
        self.assertNotIn(secret,json.dumps(captured))
        self.assertNotIn(secret,json.dumps({k:v for k,v in self.aws.parameters.items() if k.startswith("/multi-agent-reviewer/setup/")}))

    def test_preflight_rate_wait_before_identity_and_bounded_pauses(self):
        c = self.create(); mod=self.modules["preflight"]
        state=mod.handler({"operation":"prepare","execution":c["execution"],"input":json.loads(mod.bootstrap_input(c["execution"]))},None)
        with patch.object(mod,"vendor",return_value=(429,{"error":"github_limit", "installation_id":c["installation"], "release_id":c["release"], "expires_at":int(mod.time.time())+3600},{"retry-after":"1800"})):
            result=mod.handler({"operation":"verify","state":state},None)
        self.assertEqual(result["verification"]["status"],"waiting")
        self.assertIsNone(mod.read("identity"))
        self.assertEqual(mod.read("progress")["phase"],"waiting_github")
        self.assertGreaterEqual(mod.datetime.fromisoformat(result["verification"]["retry_at"].replace("Z","+00:00")).timestamp(),mod.time.time()+1799)
        for code, headers in [("github_configuration",{}),("github_limit",{}),("github_limit",{"retry-after":"999999"})]:
            with patch.object(mod,"vendor",return_value=(503 if code=="github_configuration" else 429,{"error":code},headers)):
                self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")
        state["count"]=48
        with patch.object(mod,"vendor",return_value=(429,{"error":"github_limit"},{"retry-after":"1"})):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")

    def test_exact_profile_identity_reuse_and_failure_preserves_controls(self):
        c=self.create();mod=self.modules["preflight"]
        state={"count":0,"started":int(mod.time.time()),"phase":"bootstrap"}
        profile={"id":77,"login":"approved","type":"User","installation_id":c["installation"],"release_id":c["release"],"expires_at":int(mod.time.time())+3600}
        for change in [{"id":88},{"id":77.0},{"type":"Bot"},{"login":"x/y"},{"release_id":"b"*64}]:
            with patch.object(mod,"vendor",return_value=(200,{**profile,**change},{})):
                self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")
                self.assertIsNone(mod.read("identity"))
        with patch.object(mod,"vendor",return_value=(200,profile,{})):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"ready")
        before=mod.read("identity")
        self.assertEqual(before["account"],"123456789012")
        self.assertEqual(before["region"],"us-east-1")
        self.assertEqual(mod.read("download-authorization"),{"token":"d"*43,"installation_id":c["installation"],"release_id":c["release"],"expires_at":profile["expires_at"]})
        with patch.object(mod,"vendor",side_effect=AssertionError("saved identity must not requery")):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"ready")
        mod.handler({"operation":"failure","state":state},None)
        self.assertEqual(mod.read("identity"),before)
        self.assertEqual(mod.read("control"),c)
        self.assertEqual(mod.read("progress")["phase"],"paused")
        self.assertEqual(self.http.call_count,1)

    def test_hostile_input_cannot_replace_pinned_environment(self):
        c=self.create();mod=self.modules["preflight"]
        for name in ["MAR_WORKER_SHA256","MAR_RELEASE_ID","MAR_DOWNLOAD_TOKEN","MAR_INITIAL_ADMIN_ID"]:
            with self.assertRaises(RuntimeError): mod.normalize({"env":[{"Name":name,"Value":"hostile","Type":"PLAINTEXT"}]},c["execution"])
        with self.assertRaises(RuntimeError): mod.normalize({"env":[{"Name":"MAR_INSTALL_EXECUTION","Value":"wrong","Type":"PLAINTEXT"}]},c["execution"])

    def test_duplicate_resume_and_lost_start_reconcile_exact_chain(self):
        c=self.create();mod=self.modules["progress"]
        authority=mod.read("attempt")
        mod.resume(c);self.assertEqual(len(self.aws.starts),1)
        self.aws.executions[c["execution"]]["status"]="FAILED"
        self.aws.lost=True
        with self.assertRaises(OSError): mod.resume(c)
        self.aws.lost=False
        mod.resume(c);mod.resume(c)
        self.assertEqual(len(self.aws.starts),2)
        self.assertEqual(mod.read("attempt"),authority)
        self.assertTrue(self.aws.starts[-1].endswith("resume-"+hashlib.sha256(c["execution"].encode()).hexdigest()))

    def test_private_renewal_persisted_before_resume_and_repeat_claim_safe(self):
        c=self.create();mod=self.modules["progress"]
        def vendor(path,value,token=None):
            self.assertEqual(path,"renewal");self.assertIsNone(token)
            if "claim_digest" in value:
                self.assertEqual(set(value),{"request_id","installation_id","release_id","claim_digest","renewal_proof"})
                self.assertEqual(value["renewal_proof"],c["renewal_proof"])
                key,local=mod.renewal_record(c)
                self.assertEqual(value["claim_digest"],hashlib.sha256(local["secret"].encode()).hexdigest())
                return 201,{"request_id":local["id"],"approval_url":mod.VENDOR+"/account/download-renewal?id="+local["id"]},{}
            return 200,{"status":"ready","token":"n"*43,"installation_id":c["installation"],"release_id":c["release"],"expires_at":int(mod.time.time())+28800},{}
        self.aws.executions[c["execution"]]["status"]="FAILED"
        with patch.object(mod,"vendor",side_effect=vendor):
            self.assertNotIn("secret",mod.request_renewal(c))
            self.assertEqual(mod.check_renewal(c),"ready")
            self.assertEqual(mod.read("download-authorization")["token"],"n"*43)
            mod.check_renewal(c)
        self.assertEqual(len(self.aws.starts),2)
        self.assertEqual(mod.read("attempt")["digest"],mod.digest("s"*43))
        self.assertNotIn("token",json.loads(self.aws.executions[self.aws.starts[-1]]["input"]))
        # A delivered renewal never replaces the Create's renewal proof.
        self.assertEqual(mod.control(),c)
        # Controls without a proof fail loudly and register nothing.
        unproven={key:value for key,value in c.items() if key!="renewal_proof"}
        mod.write("control",unproven,True)
        with patch.object(mod,"vendor") as vendor, patch.object(mod,"renewal_record") as record:
            with self.assertRaisesRegex(RuntimeError,"cannot request download renewal"):
                mod.request_renewal(mod.control())
        vendor.assert_not_called();record.assert_not_called()

    def test_idle_progress_reads_and_checks_emit_no_logs(self):
        self.create()
        mod = self.modules["progress"]
        domain = "example.lambda-url.us-east-1.on.aws"
        csrf = hmac.new(b"s"*43, b"mar-install-progress-csrf", hashlib.sha256).hexdigest()
        for method, path in [("GET", "/"), ("POST", "/check")]:
            event = {"requestContext": {"http": {"method": method}, "domainName": domain},
                     "rawPath": path, "body": "{}", "cookies": [mod.COOKIE + "=" + "s"*43],
                     "headers": {"host": domain, "origin": "https://" + domain,
                                 "content-type": "application/json", "x-mar-csrf": csrf}}
            output = io.StringIO()
            with self.subTest(path=path), patch.object(mod.app_log.handlers[0], "stream", output):
                self.assertEqual(mod.handler(event, None)["statusCode"], 200)
                self.assertEqual(output.getvalue(), "")

    def test_progress_session_csrf_and_expiry(self):
        self.create();mod=self.modules["progress"];domain="example.lambda-url.us-east-1.on.aws"
        event={"requestContext":{"http":{"method":"GET"},"domainName":domain},"rawPath":"/","headers":{"host":domain}}
        anonymous=mod.handler(event,None)
        self.assertEqual(anonymous["statusCode"],200)
        self.assertIn("history.replaceState",anonymous["body"])
        self.assertNotIn("starting",anonymous["body"]);self.assertNotIn("123456789012",anonymous["body"])
        event["requestContext"]["http"]["method"]="POST";event["rawPath"]="/session"
        event["headers"].update({"origin":"https://"+domain,"content-type":"application/json","x-mar-setup":"1"});event["body"]=json.dumps({"token":"s"*43})
        session=mod.handler(event,None)
        self.assertEqual(session["statusCode"],200)
        for flag in ["HttpOnly","Secure","SameSite=Strict","Path=/"]:self.assertIn(flag,session["headers"]["Set-Cookie"])
        event["cookies"]=[mod.COOKIE+"="+"s"*43];event["body"]="{}";event["rawPath"]="/resume"
        self.assertEqual(mod.handler(event,None)["statusCode"],403)
        event["requestContext"]["http"]["method"]="GET";event["rawPath"]="/"
        page=mod.handler(event,None)
        self.assertEqual(page["statusCode"],200);self.assertIn("AWS setup is running.",page["body"]);self.assertIn("AWS account 123456789012",page["body"])
        self.assertIn("nonce-",page["headers"]["Content-Security-Policy"])
        # Authorized Renew on controls without a valid proof gets the fixed
        # support action, not retry advice, and registers nothing.
        control=mod.read("control")
        event["requestContext"]["http"]["method"]="POST";event["rawPath"]="/renew"
        event["headers"]["x-mar-csrf"]=hmac.new(b"s"*43,b"mar-install-progress-csrf",hashlib.sha256).hexdigest()
        def renew():
            log=io.StringIO()
            with patch.object(mod.app_log.handlers[0], "stream", log): result=mod.handler(event,None)
            return result,log.getvalue()
        for proof in [None,"short"]:
            mod.write("control",{**{key:value for key,value in control.items() if key!="renewal_proof"},**({"renewal_proof":proof} if proof else {})},True)
            with patch.object(mod,"vendor") as vendor:
                result,log=renew()
            vendor.assert_not_called()
            self.assertEqual((result["statusCode"],result["body"]),(409,"These AWS installation controls cannot request download renewal. Contact MAR support; AWS work is retained."))
            self.assertEqual(diagnostics(log)[0]["error_code"],"renewal_proof_missing")
            self.assertFalse([name for name in self.aws.parameters if "/renewal/" in name])
        # MAR rejecting the proof is just as final.
        mod.write("control",control,True)
        with patch.object(mod,"vendor",return_value=(401,{"error":"renewal_proof"},{})):
            result,log=renew()
        self.assertEqual(result["statusCode"],409)
        self.assertEqual(diagnostics(log)[0]["error_code"],"renewal_proof_missing")
        # Uncertain failures keep the generic retry answer and sanitized log.
        with patch.object(mod,"vendor",side_effect=RuntimeError("upstream detail "+control["renewal_proof"])):
            result,log=renew()
        self.assertEqual(result["statusCode"],503)
        self.assertIn("Retry the same action",result["body"])
        self.assertEqual(diagnostics(log),[{"event":"installer_progress_failed","error_type":"RuntimeError"}])
        event["requestContext"]["http"]["method"]="GET";event["rawPath"]="/"
        mod.write("attempt",{"digest":mod.digest("s"*43),"expires":0},True)
        self.assertEqual(mod.handler(event,None)["statusCode"],403)
        # AWS renewal works without identity/cache/downloads and does not change
        # the immutable approval or existing token.
        pre=self.modules["preflight"]
        state=pre.handler({"operation":"prepare","execution":self.aws.starts[0],"input":{"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}},None)
        self.assertGreater(mod.read("attempt")["expires"],mod.time.time()+86300)
        self.assertEqual(state["phase"],"bootstrap")

    def test_denied_private_renewal_offers_new_request_without_erasing_progress(self):
        c=self.create();mod=self.modules["progress"]
        key,saved=mod.renewal_record(c,True)
        self.assertEqual(mod.uuid.UUID(saved["id"]).version,4)
        saved["registered"]=True;mod.write(key,saved,True)
        before=mod.read("progress")
        with patch.object(mod,"vendor",return_value=(403,{"error":"renewal_denied"},{})):
            self.assertEqual(mod.check_renewal(c),"expired")
        self.assertTrue(mod.renewal_record(c)[1]["denied"])
        self.assertEqual(mod.read("progress"),before)
        next_key,next_request=mod.renewal_record(c,True)
        self.assertNotEqual(next_key,key)
        self.assertNotEqual(next_request["secret"],saved["secret"])
        self.assertEqual(mod.uuid.UUID(next_request["id"]).version,4)
        self.assertEqual(mod.renewal_record(c)[1]["id"],next_request["id"])

    def test_aws_setup_renewal_is_recorded_before_authority_and_blocks_public_resume(self):
        c=self.create();pre=self.modules["preflight"];mod=self.modules["progress"]
        self.aws.executions[c["execution"]]["status"]="FAILED"
        arn=mod.execution_arn("manual-renewal")
        value={"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}
        self.aws.start_execution(stateMachineArn=self.env["MAR_INSTALL_WORKFLOW"],name="manual-renewal",input=json.dumps(value))
        pre.handler({"operation":"prepare","execution":arn,"input":value},None)
        self.assertEqual(mod.read("setup-renewal-execution"),arn)
        self.assertEqual(mod.resume(c),arn)
        self.assertEqual(len(self.aws.starts),2)
        self.aws.executions[arn]["status"]="FAILED"
        mod.resume(c)
        self.assertEqual(len(self.aws.starts),3)

    def test_post_bootstrap_renewal_preserves_setup_authority_and_never_starts_work(self):
        c=self.create();mod=self.modules["progress"]
        mod.write("bootstrap-outcome",{"installation":c["installation"],"release":c["release"],"management_url":"https://dashboard.lambda-url.us-east-1.on.aws/"},True)
        mod.write("selection",{"id":42,"login":"example-org","type":"Organization"},True)
        mod.write("app",{"id":123},True)
        attempt=mod.read("attempt");before=len(self.aws.starts)
        key,saved=mod.renewal_record(c,True);saved["registered"]=True;mod.write(key,saved,True)
        with patch.object(mod,"vendor",return_value=(200,{"status":"ready","token":"n"*43,"installation_id":c["installation"],"release_id":c["release"],"expires_at":int(mod.time.time())+28800},{})):
            self.assertEqual(mod.check_renewal(c),"ready")
        self.assertTrue(mod.read(key)["delivered"])
        self.assertEqual(mod.read("download-authorization")["token"],"n"*43)
        with patch.object(mod,"vendor",side_effect=AssertionError("delivered claim must not repeat")):
            self.assertEqual(mod.check_renewal(c),"ready")
        mod.resume(c)
        self.assertEqual(len(self.aws.starts),before)
        self.assertEqual(mod.read("attempt"),attempt)
        self.assertEqual(mod.read("selection")["id"],42)
        self.assertEqual(mod.read("app")["id"],123)
        event={"requestContext":{"http":{"method":"GET"},"domainName":"example.lambda-url.us-east-1.on.aws"},"rawPath":"/","headers":{"host":"example.lambda-url.us-east-1.on.aws"},"cookies":[mod.COOKIE+"="+"s"*43]}
        page=mod.handler(event,None)
        self.assertIn('data-action="/renew"',page["body"])
        self.assertIn('Continue GitHub setup',page["body"])
        self.assertNotIn('data-action="/resume"',page["body"])

    def test_nonbootstrap_failure_remains_failure_and_keeps_authored_instruction(self):
        c=self.create();mod=self.modules["preflight"]
        instruction="AWS Lambda concurrency is insufficient. Ensure at least 10 available unreserved concurrency slots in this region, then resume."
        for phase in ["bootstrap","github","complete"]:
            mod.progress("failed",instruction,c["release"],execution=c["execution"])
            result=mod.handler({"operation":"failure","state":{"phase":phase,"execution":c["execution"]}},None)
            self.assertEqual(result["status"],"paused")
            self.assertEqual(mod.read("progress")["message"],instruction)
        mod.progress("failed",instruction,"wrong-release")
        mod.handler({"operation":"failure","state":{"phase":"github"}},None)
        self.assertEqual(mod.read("progress")["reason"],"build_failed")

    def test_verification_keeps_renewal_published_during_profile_check(self):
        c=self.create();mod=self.modules["preflight"]
        state={"count":0,"started":int(mod.time.time()),"phase":"bootstrap"}
        profile={"id":77,"login":"approved","type":"User","installation_id":c["installation"],"release_id":c["release"],"expires_at":int(mod.time.time())+600}
        renewal={"token":"n"*43,"installation_id":c["installation"],"release_id":c["release"],"expires_at":int(mod.time.time())+8*3600}
        def renewed_mid_request(*_):
            # ContinueSetup publishes an owner-approved grant while the older
            # token's profile check is still in flight.
            self.modules["progress"].write("download-authorization",renewal,True)
            return 200,profile,{}
        with patch.object(mod,"vendor",side_effect=renewed_mid_request) as lookup:
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"ready")
        self.assertEqual(lookup.call_args.args[2],"d"*43)
        self.assertEqual(mod.read("identity")["admin"]["id"],77)
        self.assertEqual(mod.read("download-authorization"),renewal)

    def test_rollback_recreate_replaces_only_never_started_controls(self):
        # Actual starter Create, failed start, rollback Delete, fresh Create.
        with patch.object(self.aws,"start_execution",side_effect=OSError("start unavailable")):
            with self.assertRaises(OSError): self.create()
        previous=self.starter.read("control")
        self.starter.write("download-authorization",{"token":"d"*43,"installation_id":previous["installation"],"release_id":previous["release"],"expires_at":1},True)
        self.starter.handler({**self.event,"RequestType":"Delete"},None)
        self.event["RequestId"]="second-request"
        self.event["ResourceProperties"].update(SetupToken="t"*43,DownloadToken="e"*43)
        os.environ.update(MAR_SETUP_TOKEN="t"*43,MAR_DOWNLOAD_TOKEN="e"*43,MAR_PROGRESS_URL="https://replacement.lambda-url.us-east-1.on.aws/")
        self.create()
        response=json.loads(self.http.call_args.args[0].data)
        self.assertEqual(response["Status"],"SUCCESS")
        current=self.starter.control()
        self.assertNotEqual(previous["execution"],current["execution"])
        # The recreated Create's own launch token is the renewal proof root.
        self.assertNotEqual(previous["renewal_proof"],current["renewal_proof"])
        self.assertEqual(self.starter.read("attempt")["digest"],self.starter.digest("t"*43))
        self.assertIn("replacement.lambda-url",response["Data"]["SetupURL"])
        self.assertEqual(self.starter.download_token(current),"e"*43)
        self.assertEqual(self.starter.read("download-authorization")["expires_at"],0)
        retained=copy.deepcopy(self.aws.parameters)
        self.create()
        self.assertEqual(retained,self.aws.parameters)
        self.assertEqual(len(self.aws.starts),1)
        pre=self.modules["preflight"]
        expires=int(pre.time.time())+1234
        profile={"id":77,"login":"approved","type":"User","installation_id":current["installation"],"release_id":current["release"],"expires_at":expires}
        with patch.object(pre,"vendor",return_value=(200,profile,{})) as lookup:
            self.assertEqual(pre.handler({"operation":"verify","state":pre.normalize({},current["execution"])},None)["verification"]["status"],"ready")
            self.assertEqual(lookup.call_args.args[2],"e"*43)
        # Verification never replaces saved access; the marker keeps its
        # unknown local deadline instead of a rewritten expiry.
        self.assertEqual(pre.read("download-authorization")["expires_at"],0)
        self.assertIs(pre.read("download-authorization")["initial"],True)

    def test_recreation_refuses_work_changed_pins_and_unconfirmed_absence(self):
        for evidence in ["running","failed_execution","uncertain","identity","cache","selection","build","application","ssm_error","cfn_error","pins","admin","release","installation"]:
            with self.subTest(evidence=evidence):
                self.aws.parameters={};self.aws.executions={};self.aws.application=False;self.aws.starts=[]
                self.event["RequestId"]="original";self.event["ResourceProperties"].update(WorkerSHA256="b"*64,ReleaseSHA256="c"*64,Administrator="77",Release="a"*64,InstallationID=self.env["MAR_INSTALLATION_ID"])
                c=self.create()
                if evidence not in ["running","failed_execution","uncertain"]: self.aws.executions={}
                if evidence=="failed_execution": self.aws.executions[c["execution"]]["status"]="FAILED"
                if evidence in ["identity","cache","selection","build"]: self.starter.write(evidence,{"retained":"customer data"},True)
                if evidence=="application": self.aws.application=True
                self.event["RequestId"]="replacement";self.event["ResourceProperties"]["SetupToken"]="t"*43
                if evidence=="pins": self.event["ResourceProperties"]["WorkerSHA256"]="f"*64
                if evidence=="admin": self.event["ResourceProperties"]["Administrator"]="88"
                if evidence=="release": self.event["ResourceProperties"]["Release"]="b"*64
                if evidence=="installation": self.event["ResourceProperties"]["InstallationID"]="8a9683eb-20a2-4004-8db1-6ce6e098f980"
                before=copy.deepcopy(self.aws.parameters)
                target={"uncertain":"describe_execution","ssm_error":"get_parameter","cfn_error":"describe_stacks"}.get(evidence)
                if target:
                    with patch.object(self.aws,target,side_effect=ClientError("AccessDeniedException")):
                        if evidence == "ssm_error":
                            self.starter.handler(self.event,None)
                            self.assertEqual(json.loads(self.http.call_args.args[0].data)["Status"],"FAILED")
                        else:
                            with self.assertRaises(RuntimeError): self.starter.handler(self.event,None)
                else:
                    self.starter.handler(self.event,None)
                    response=json.loads(self.http.call_args.args[0].data)
                    self.assertEqual(response["Status"],"FAILED")
                    self.assertIn("control.execution",response["Reason"])
                    self.assertIn("do not delete",response["Reason"])
                self.assertEqual(before,self.aws.parameters)
                self.event["ResourceProperties"]["SetupToken"]="s"*43

    def test_current_execution_failure_replaces_stale_same_second_pause(self):
        c=self.create();mod=self.modules["preflight"]
        mod.pause(c,"download_expired","Download authorization expired. Renew download access.")
        mod.write("identity",{"account":"123456789012","region":"us-east-1","release":c["release"],"admin":{"id":77,"login":"octo","type":"User"}})
        second=mod.execution_arn("resume-x")
        # Explicit execution provenance works even if wall-clock timestamps match.
        state=mod.handler({"operation":"prepare","input":{},"execution":second},None)
        state=mod.handler({"operation":"verify","state":state},None)
        self.assertEqual(state["verification"]["status"],"ready")
        state["build_error"]="CodeBuild.AccountLimitExceededException"
        result=mod.handler({"operation":"failure","state":state},None)
        self.assertEqual(result["status"],"paused")
        current=mod.read("progress")
        self.assertEqual(current["reason"],"build_capacity_exceeded")
        self.assertEqual(current["execution"],second)
        self.assertIn("CodeBuild concurrent-build quota",current["message"])
        self.assertIn("No build log may exist",current["message"])
        self.assertNotIn("Renew download",current["message"])
        mod.progress("failed","Current worker quota instruction",c["release"],execution=second)
        mod.handler({"operation":"failure","state":state},None)
        self.assertEqual(mod.read("progress")["message"],"Current worker quota instruction")

    def test_failed_bootstrap_renewal_preserves_later_setup_and_completed_status(self):
        c=self.create();mod=self.modules["preflight"]
        execution=mod.execution_arn("manual-renewal")
        for phase in ["connect_github", "connecting_github", "awaiting_github_app", "awaiting_github_repositories", "verifying_github_repositories", "confirm_installation", "complete"]:
            with self.subTest(phase=phase):
                mod.progress(phase,"Saved setup status",c["release"],execution=c["execution"])
                before=copy.deepcopy(self.aws.parameters)
                output = io.StringIO()
                with patch.object(mod.app_log.handlers[0], "stream", output):
                    result=mod.handler({"operation":"failure","state":{"phase":"bootstrap","execution":execution,"build_error":"private upstream detail"}},None)
                self.assertEqual(result["status"],"paused")
                self.assertEqual(self.aws.parameters,before)
                self.assertEqual(diagnostics(output.getvalue())[0]["error_code"],"BuildStartFailed")
        # A real later-phase failure still reports failure rather than success.
        mod.handler({"operation":"failure","state":{"phase":"github","execution":execution}},None)
        self.assertEqual(mod.read("progress")["reason"],"build_failed")
        mod.progress("complete","Wrong release status","wrong-release")
        mod.handler({"operation":"failure","state":{"phase":"bootstrap","execution":execution}},None)
        self.assertEqual(mod.read("progress")["reason"],"build_failed")

    def test_unsupported_renewal_name_does_not_change_authority_or_brick_progress(self):
        c=self.create();mod=self.modules["preflight"]
        before=copy.deepcopy(self.aws.parameters)
        for name in ["name.with.periods","name+plus","x"*81]:
            with self.assertRaises(RuntimeError):
                mod.handler({"operation":"prepare","execution":mod.execution_arn(name),"input":{"env":[{"Name":"MAR_CFN_REQUEST_ID","Value":"setup-link-renewal","Type":"PLAINTEXT"}]}},None)
        self.assertEqual(before,self.aws.parameters)
        page=self.modules["progress"].handler({"requestContext":{"http":{"method":"GET"},"domainName":"example.lambda-url.us-east-1.on.aws"},"rawPath":"/","headers":{"host":"example.lambda-url.us-east-1.on.aws"},"cookies":["__Host-mar-install-progress="+"s"*43]},None)
        self.assertEqual(page["statusCode"],200)

    def test_unknown_validity_transients_have_only_three_retries_and_401_pauses(self):
        c=self.create();mod=self.modules["preflight"]
        state=mod.normalize({},c["execution"])
        with patch.object(mod,"vendor",return_value=(503,{"error":"download_unavailable"},{})):
            for _ in range(3):
                state=mod.handler({"operation":"verify","state":state},None)
                self.assertEqual(state["verification"]["status"],"waiting")
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")
        state=mod.normalize({},c["execution"])
        with patch.object(mod,"vendor",return_value=(401,{"error":"download_expired"},{})):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")
            self.assertEqual(mod.read("progress")["reason"],"download_expired")
        with patch.object(mod,"vendor",return_value=(503,{"error":"github_unavailable"},{"retry-after":"999999"})):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")
        mod.write("attempt",{"digest":c["setup_digest"],"expires":int(mod.time.time())+30},True)
        with patch.object(mod,"vendor",return_value=(503,{"error":"github_unavailable"},{"retry-after":"60"})):
            self.assertEqual(mod.handler({"operation":"verify","state":state},None)["verification"]["status"],"paused")

    def test_vendor_html_5xx_and_transport_failures_retry_without_disclosing_body(self):
        c=self.create();mod=self.modules["preflight"]
        class Response:
            code=503
            headers={}
            def read(self,_): return b"<html>private proxy diagnostic</html>"
            def __enter__(self):return self
            def __exit__(self,*_):return False
        with patch.object(mod.urllib.request,"build_opener") as opener:
            opener.return_value.open.return_value=Response()
            state=mod.handler({"operation":"verify","state":mod.normalize({},c["execution"])},None)
            self.assertEqual(state["verification"]["status"],"waiting")
            self.assertNotIn("private proxy diagnostic",json.dumps(mod.read("progress")))
            opener.return_value.open.side_effect=OSError("private network failure")
            state=mod.handler({"operation":"verify","state":mod.normalize({},c["execution"])},None)
            self.assertEqual(state["verification"]["status"],"waiting")
            self.assertNotIn("private network failure",json.dumps(mod.read("progress")))

    def test_invalid_retained_state_is_not_absence(self):
        c=self.create();self.aws.executions={}
        self.event["RequestId"]="replacement"
        self.aws.parameters[self.starter.PREFIX+"identity"]="null"
        before=copy.deepcopy(self.aws.parameters)
        with self.assertRaises(RuntimeError):self.starter.handler(self.event,None)
        self.assertEqual(before,self.aws.parameters)


if __name__ == "__main__": unittest.main()
