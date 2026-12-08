"""Conservative checks in the opt-in local HTTP validation client."""

import copy
from contextlib import redirect_stdout
import importlib.util
import io
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch


ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location(
    "validate_local_execution", ROOT / "scripts" / "validate_local_execution.py"
)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)


class LocalExecutionValidationTests(unittest.TestCase):
    def setUp(self):
        self.identity = "example.SampleTest#checksBehavior"
        self.xml = (
            b'<testsuite tests="1"><testcase classname="example.SampleTest" '
            b'name="checksBehavior"/></testsuite>'
        )
        self.evidence = {
            "exit_code": 0,
            "succeeded": True,
            "partial": False,
            "summary": {
                "media_type": "application/xml",
                "evidence_complete": True,
                "reported_test_ids": [self.identity],
                "executed_test_ids": [self.identity],
                "failed_test_ids": [],
                "skipped_test_ids": [],
                "missing_test_ids": [],
                "unexpected_test_ids": [],
            },
            "artifacts": {"reports/TEST-example.SampleTest.xml": "report"},
        }

    def client(self, raw=None):
        content = self.xml if raw is None else raw

        class FixtureClient:
            def artifact(self, digest):
                if digest != "report":
                    raise AssertionError("unexpected artifact")
                return content

        return FixtureClient()

    def test_requires_raw_xml_substantiating_nonempty_inventory(self):
        MODULE.verify_reports(self.client(), self.evidence, {self.identity})
        missing = copy.deepcopy(self.evidence)
        missing["artifacts"] = {}
        with self.assertRaisesRegex(ValueError, "raw XML"):
            MODULE.verify_reports(self.client(), missing, {self.identity})
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            MODULE.verify_reports(self.client(), self.evidence, set())

    def test_missing_or_nonpassing_summary_is_not_success(self):
        variants = []
        for field, value in (("exit_code", 1), ("succeeded", False), ("partial", True)):
            altered = copy.deepcopy(self.evidence)
            altered[field] = value
            variants.append(altered)
        for field in ("executed_test_ids", "failed_test_ids", "skipped_test_ids", "missing_test_ids"):
            altered = copy.deepcopy(self.evidence)
            del altered["summary"][field]
            variants.append(altered)
        altered = copy.deepcopy(self.evidence)
        altered["summary"]["skipped_test_ids"] = [self.identity]
        variants.append(altered)
        for evidence in variants:
            with self.subTest(evidence=evidence), self.assertRaises(ValueError):
                MODULE.verify_reports(self.client(), evidence, {self.identity})

    def test_raw_skipped_failed_duplicate_or_unsafe_xml_is_rejected(self):
        variants = [
            self.xml.replace(b"/>", b"><skipped/></testcase>"),
            self.xml.replace(b"/>", b"><failure/></testcase>"),
            self.xml.replace(b"/>", b"><error/></testcase>"),
            self.xml.replace(b"</testsuite>", b'<testcase classname="example.SampleTest" name="checksBehavior"/></testsuite>'),
            b'<!DOCTYPE testsuite><testsuite/>',
        ]
        for raw in variants:
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                MODULE.verify_reports(self.client(raw), self.evidence, {self.identity})

    def test_explicit_null_failure_inventory_requires_passing_raw_xml(self):
        evidence = copy.deepcopy(self.evidence)
        evidence["summary"]["failed_test_ids"] = None
        MODULE.verify_reports(self.client(), evidence, {self.identity})
        failed_xml = self.xml.replace(b"/>", b"><failure/></testcase>")
        with self.assertRaises(ValueError):
            MODULE.verify_reports(self.client(failed_xml), evidence, {self.identity})
        failed_evidence = copy.deepcopy(evidence)
        failed_evidence.update(succeeded=False, exit_code=1)
        with self.assertRaisesRegex(ValueError, "approved oracle"):
            MODULE.verify_reports(self.client(failed_xml), failed_evidence, {self.identity}, {self.identity})
        del evidence["summary"]["failed_test_ids"]
        with self.assertRaisesRegex(ValueError, "missing failure inventory"):
            MODULE.verify_reports(self.client(), evidence, {self.identity})

    def test_client_rejects_nonlocal_or_credential_bearing_urls(self):
        for url in ("http://example.com", "http://127.0.0.1.evil.example", "http://user@127.0.0.1", "https://127.0.0.1", "http://127.0.0.1/other"):
            with self.subTest(url=url), self.assertRaises(ValueError):
                MODULE.Client(url, "x" * 32)

    def test_cancellation_uses_actual_termination_manifest_and_requires_partial_evidence(self):
        run = {"run_id": "run", "status": "cancelled", "cancel_requested_at": "2026-11-23T17:00:00Z",
               "generation_attempts": [], "pr_url": "", "evidence_ref": "manifest"}
        manifest = {"run_id": "run", "termination_confirmed": True,
                    "worker_ids": ["worker"], "evidence_refs": ["partial"]}
        evidence = {"source_commit": "a" * 40, "partial": True, "phase": "cancelled",
                    "succeeded": False, "worker_id": "worker", "artifacts": {"command.log": "log"}}

        class FixtureClient:
            def __init__(self, data):
                self.cache = data

            def artifact(self, ref):
                return self.cache[ref]

        data = {"manifest": json.dumps(manifest).encode(), "partial": json.dumps(evidence).encode(), "log": b"interrupted"}
        result = MODULE.verify_cancellation(FixtureClient(data), run, {"commit": "a" * 40})
        self.assertTrue(result["termination_confirmed"])
        self.assertEqual(["partial"], result["partial_evidence_refs"])
        manifest["termination_confirmed"] = False
        with self.assertRaisesRegex(ValueError, "manifest"):
            MODULE.verify_cancellation(FixtureClient(dict(data, manifest=json.dumps(manifest).encode())), run, {"commit": "a" * 40})
        evidence["partial"] = False
        with self.assertRaisesRegex(ValueError, "no active worker"):
            MODULE.verify_cancellation(FixtureClient(dict(data, partial=json.dumps(evidence).encode())), run, {"commit": "a" * 40})

    def test_result_checks_execution_evidence_and_live_review_bindings(self):
        baseline = "example.BaselineTest#baseline"
        source_commit = "a" * 40
        supplied = {"files": [{"path": "src/test/java/example/SampleTest.java", "content": "class SampleTest {}\n"}],
                    "expected_test_ids": [self.identity]}
        patch_bytes = ("diff --git a/src/test/java/example/SampleTest.java b/src/test/java/example/SampleTest.java\n"
                       "new file mode 100644\n--- /dev/null\n+++ b/src/test/java/example/SampleTest.java\n"
                       "@@ -0,0 +1,1 @@\n+class SampleTest {}\n").encode()
        run = {"run_id": "run", "status": "completed", "stage": "done", "pr_url": "", "generation_attempts": [],
               "request": {"input_mode": "artifact_input", "completion_mode": "patch_only", "profile_digest": "profile"},
               "resolved_commit": source_commit, "changed_test_paths": [supplied["files"][0]["path"]], "tests_added": 1,
               "result_artifact_ref": "manifest", "patch_digest": "patch"}
        manifest = {"run_id": "run", "cleanup_confirmed": True, "request": run["request"], "patch_digest": "patch",
                    "provisional_ref": "provisional", "test_artifact_digest": "tests", "worker_evidence": ["source"],
                    "operations": []}
        artifacts = {"patch": patch_bytes, "provisional": b"{}", "tests": json.dumps(supplied).encode(),
                     "profile": b"{}", "source": json.dumps({"phase": "source", "source_commit": source_commit,
                     "succeeded": True, "artifacts": {}}).encode()}
        counts = {"package": [baseline], "focused_tests": [self.identity], "verify": [baseline, self.identity]}
        for phase, ids in counts.items():
            report_ref = phase + "-xml"
            evidence = copy.deepcopy(self.evidence)
            evidence.update(phase=phase, source_commit=source_commit, run_id="run", profile_digest="profile",
                            worker_id=phase + "-worker", image_id="image")
            for key in ("reported_test_ids", "executed_test_ids"):
                evidence["summary"][key] = ids
            evidence["artifacts"] = {"reports/TEST-example.xml": report_ref}
            cases = []
            for identity in ids:
                classname, name = identity.split("#")
                cases.append(f'<testcase classname="{classname}" name="{name}"/>')
            artifacts[report_ref] = ("<testsuite>" + "".join(cases) + "</testsuite>").encode()
            artifacts[phase] = json.dumps(evidence).encode()

        class FixtureClient:
            cache = artifacts
            total_bytes = sum(len(raw) for raw in artifacts.values())

            def artifact(self, ref):
                return self.cache[ref]

        profile = {"commit": source_commit, "baseline_tests": {"example.BaselineTest": ["baseline"]}}
        for prefix in ("execution:", "maven:"):
            manifest["operations"] = [{"kind": prefix + phase, "state": "completed",
                                       "result": {"Succeeded": True, "EvidenceRef": phase}} for phase in counts]
            artifacts["manifest"] = json.dumps(manifest).encode()
            with self.subTest(prefix=prefix):
                result = MODULE.verify_result(FixtureClient(), run, supplied, profile)
                self.assertEqual(result["test_counts"], {"package": 1, "focused_tests": 1, "verify": 2})
                self.assertEqual(result["image_id"], "image")
            manifest["operations"].pop()
            artifacts["manifest"] = json.dumps(manifest).encode()
            with self.subTest(missing_phase=prefix), self.assertRaisesRegex(ValueError, "missing phases"):
                MODULE.verify_result(FixtureClient(), run, supplied, profile)

        reviews = []
        for stage, phase in (("analysis", "analyze"), ("plan", "plan"), ("code", "code")):
            ref = phase + "-result"
            artifacts[ref] = json.dumps({"phase": phase, "status": "completed"}).encode()
            manifest["worker_evidence"].append(ref)
            manifest["operations"].append({"kind": "generation:" + phase, "state": "completed",
                                           "result": {"status": "completed", "artifact_ref": ref}})
            reviews.append({"stage": stage, "artifact_ref": ref, "attempt": 1, "action": "approve",
                            "checkpoint_id": stage + "-checkpoint", "reviewer_id": "operator",
                            "reviewer_role": "reviewer", "authorization_ref": "demo-policy"})
        reviews[1]["plan_revision"] = 1
        reviews[2].update(plan_revision=1, plan_checkpoint_id="plan-checkpoint", approved_test_artifact_digest="tests",
                          expected_test_ids=supplied["expected_test_ids"])
        run.update(generation_attempts=[{"attempt": 1}], reviews=reviews)
        run["request"]["input_mode"] = "model_generation"
        manifest.update(reviews=reviews, accepted_attempt=1)
        manifest["operations"].extend([
            {"kind": "generation:materialize", "state": "completed",
             "result": {"TestArtifactDigest": "tests", "PatchDigest": "patch"}},
            {"kind": "execution:verify", "state": "completed", "result": {"Succeeded": True, "EvidenceRef": "verify"}},
        ])
        artifacts["manifest"] = json.dumps(manifest).encode()
        result = MODULE.verify_result(FixtureClient(), run, None, profile)
        self.assertEqual(result["mode"], "model_generation_patch_only")
        self.assertEqual(result["test_counts"], {"package": 1, "focused_tests": 1, "verify": 2})
        self.assertEqual(result["test_outcomes"]["focused_tests"], {"target": {"passed": 1, "assertion_failures": 0}})
        self.assertEqual(result["source_commits"], {"target": profile["commit"]})
        self.assertEqual(result["patch_digest"], manifest["patch_digest"])
        self.assertEqual([review["stage"] for review in result["approvals"]], ["analyze", "plan", "code"])
        self.assertEqual(result["recovered_protocol_retries"], [])
        code_op = next(op for op in manifest["operations"] if op["kind"] == "generation:code")
        code_op["key"] = "code-key:protocol-retry:1"
        manifest["operations"].append({"key": "code-key", "kind": "generation:code", "state": "completed",
                                       "result": {"status": "inconclusive", "retryable": True, "artifact_ref": "code-failure"}})
        artifacts["code-failure"] = b'{"phase":"code","status":"inconclusive"}'
        manifest["worker_evidence"].append("code-failure")
        artifacts["manifest"] = json.dumps(manifest).encode()
        recovered = MODULE.verify_result(FixtureClient(), run, None, profile)
        self.assertEqual(recovered["result_artifact_ref"], run["result_artifact_ref"])
        self.assertEqual(recovered["recovered_protocol_retries"], ["code"])
        code_op["key"] = "wrong-key:protocol-retry:1"
        artifacts["manifest"] = json.dumps(manifest).encode()
        with self.assertRaisesRegex(ValueError, "protocol retry does not bind"):
            MODULE.verify_result(FixtureClient(), run, None, profile)
        pair_profile = {**profile, "execution_pair": {"base_commit": source_commit, "candidate_commit": "b" * 40}}
        code_op["key"] = "code-key:protocol-retry:1"
        artifacts["manifest"] = json.dumps(manifest).encode()
        artifacts["plan-result"] = json.dumps({"phase": "plan", "status": "completed", "result_ref": "plan-output"}).encode()
        artifacts["plan-output"] = b'{"output":{"scenarios":[]}}'
        with self.assertRaisesRegex(ValueError, "approved Plan oracle does not cover"):
            MODULE.verify_result(FixtureClient(), run, None, pair_profile)
        artifacts["plan-output"] = json.dumps({"output": {"scenarios": [{"test_ids": [self.identity],
            "expected_outcomes": {"base": "fail", "candidate": "pass"}}]}}).encode()
        with self.assertRaisesRegex(ValueError, "pair worker provenance mismatch"):
            MODULE.verify_result(FixtureClient(), run, None, pair_profile)

        for invalid, message in (
            (reviews[1:], "missing retained Analyze"),
            ([{**reviews[0], "artifact_ref": "plan-result"}, *reviews[1:]], "reviewed artifacts do not match"),
            ([{**reviews[0], "attempt": 2}, *reviews[1:]], "approvals for attempt 1"),
            ([*reviews[:2], {**reviews[2], "plan_revision": 2}], "did not bind the reviewed Plan"),
        ):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                run["reviews"] = manifest["reviews"] = invalid
                artifacts["manifest"] = json.dumps(manifest).encode()
                MODULE.verify_result(FixtureClient(), run, None, profile)

        prefix = "sha256:" + MODULE.hashlib.sha256(b"run").hexdigest()
        accepted_reviews = [{**review, "attempt": 2} for review in reviews]
        paths = run["changed_test_paths"]
        first_tests = copy.deepcopy(supplied)
        first_tests["files"][0]["content"] = "class SampleTest { void firstAttempt() { BROKEN } }\n"
        first_ids = first_tests["expected_test_ids"] = ["example.SampleTest#firstAttempt"]
        artifacts["first-tests"] = json.dumps(first_tests).encode()
        artifacts["first-patch"] = patch_bytes.replace(b"class SampleTest {}\n", first_tests["files"][0]["content"].encode())
        first_reviews = [{**review, "artifact_ref": "first-" + review["artifact_ref"]} for review in reviews]
        first_reviews[-1].update(approved_test_artifact_digest="first-tests", expected_test_ids=first_ids)
        run.update(reviews=first_reviews + accepted_reviews, generation_attempts=[
            {"number": 1, "status": "failed", "test_artifact_digest": "first-tests", "patch_digest": "first-patch",
             "focused_test_evidence_ref": "first-focus", "changed_test_paths": paths},
            {"number": 2, "status": "accepted", "test_artifact_digest": "tests", "patch_digest": "patch",
             "focused_test_evidence_ref": "focused_tests", "changed_test_paths": paths},
        ])
        manifest.update(reviews=run["reviews"], accepted_attempt=2, changed_test_paths=paths)
        for op in manifest["operations"]:
            family, phase = op["kind"].split(":")
            suffix = ":protocol-retry:1" if op is code_op else ""
            op.update(run_id="run", key=(f"{prefix}:generate:2:{phase}{suffix}" if family == "generation"
                                         else f"{prefix}:{phase}:{0 if phase == 'package' else 2}"))
        for review in first_reviews:
            phase, ref = MODULE.REVIEW_PHASES[review["stage"]], review["artifact_ref"]
            artifacts[ref] = json.dumps({"phase": phase, "run_id": "run", "status": "completed"}).encode()
            manifest["worker_evidence"].append(ref)
            manifest["operations"].append({"kind": "generation:" + phase, "key": f"{prefix}:generate:1:{phase}",
                                           "run_id": "run", "state": "completed",
                                           "result": {"status": "completed", "artifact_ref": ref}})
        materialize = {"kind": "generation:materialize", "key": prefix + ":generate:1:materialize", "run_id": "run",
                       "state": "completed", "result": {"TestArtifactDigest": "first-tests", "PatchDigest": "first-patch",
                                                       "ChangedTestPaths": paths}}
        focus = {"kind": "execution:focused_tests", "key": prefix + ":focused_tests:1", "run_id": "run",
                 "state": "completed", "result": {"Succeeded": False, "EvidenceRef": "first-focus"}}
        manifest["operations"].extend([materialize, focus])

        commits = {role: pair_profile["execution_pair"][role + "_commit"] for role in ("base", "candidate")}
        for phase in ("focused_tests", "verify"):
            original = json.loads(artifacts[phase])
            subjects = []
            for role, commit in commits.items():
                receipt = copy.deepcopy(original)
                ref = phase + "-" + role
                receipt.update(subject=role, source_commit=commit)
                if role == "base":
                    receipt.update(succeeded=False, exit_code=1)
                    receipt["summary"]["failed_test_ids"] = [self.identity]
                    receipt["artifacts"] = {"reports/TEST-example.xml": ref + "-xml"}
                    artifacts[ref + "-xml"] = artifacts[phase + "-xml"].replace(
                        b'name="checksBehavior"/>', b'name="checksBehavior"><failure/></testcase>')
                artifacts[ref] = json.dumps(receipt).encode()
                subjects.append({"subject": role, "commit": commit, "succeeded": receipt["succeeded"], "evidence_ref": ref})
            artifacts[phase] = json.dumps({"phase": phase, "run_id": "run", "profile_digest": "profile",
                                           "subjects": subjects}).encode()

        pins = {"phase": "focused_tests", "profile_digest": "profile", "test_artifact_digest": "first-tests",
                "patch_digest": "first-patch"}
        historical_pair = {**pins, "run_id": "run", "succeeded": False, "differential_observed": False, "subjects": []}
        for role, commit in commits.items():
            ref = "first-" + role
            historical_pair["subjects"].append({"subject": role, "commit": commit, "succeeded": False, "evidence_ref": ref})
            manifest["worker_evidence"].append(ref)
            artifacts[ref + "-source"] = (commit + "\ntree\n").encode()
            artifacts[ref] = json.dumps({**pins, "subject": role, "source_commit": commit, "partial": False,
                "worker_id": ref + "-worker", "image_id": "image", "expected_test_ids": first_ids,
                "succeeded": False, "exit_code": 1, "artifacts": {"command.log": "compile-log", "exit": "exit",
                                                                   "source-identity": ref + "-source"},
                "summary": {"evidence_complete": False, "missing_test_ids": first_ids, "reported_test_ids": None,
                            "executed_test_ids": None, "failed_test_ids": None, "skipped_test_ids": None,
                            "unexpected_test_ids": None}}).encode()
        artifacts.update({"first-focus": json.dumps(historical_pair).encode(), "exit": b"1\n",
                          "compile-log": b"[ERROR] COMPILATION ERROR"})

        def verify_repaired():
            artifacts["manifest"] = json.dumps(manifest).encode()
            return MODULE.verify_result(FixtureClient(), run, None, pair_profile)

        result = verify_repaired()
        self.assertEqual(result["accepted_attempt"], 2)
        self.assertEqual(result["test_outcomes"]["focused_tests"],
                         {"base": {"passed": 0, "assertion_failures": 1}, "candidate": {"passed": 1, "assertion_failures": 0}})

        green_pair = copy.deepcopy(historical_pair)
        green_pair["succeeded"] = True
        green = {"first-focus": json.dumps(green_pair).encode(), "green-exit": b"0\n"}
        green["first-plan-result"] = json.dumps({"phase": "plan", "run_id": "run", "status": "completed",
                                                 "result_ref": "first-plan-output"}).encode()

        def set_first_oracle(base):
            green["first-plan-output"] = json.dumps({"output": {"scenarios": [{"test_ids": first_ids,
                "expected_outcomes": {"base": base, "candidate": "pass"}}]}}).encode()

        for subject in green_pair["subjects"]:
            subject["succeeded"] = True
            ref = subject["evidence_ref"]
            receipt = json.loads(artifacts[ref])
            receipt.update(succeeded=True, exit_code=0, summary={"evidence_complete": True,
                           "media_type": "application/xml", "reported_test_ids": first_ids,
                           "executed_test_ids": first_ids, "failed_test_ids": [], "skipped_test_ids": [],
                           "missing_test_ids": [], "unexpected_test_ids": []})
            receipt["artifacts"].update({"exit": "green-exit", "reports/TEST-first.xml": "green-xml"})
            green[ref] = json.dumps(receipt).encode()
        classname, method = first_ids[0].split("#")
        green["green-xml"] = f'<testsuite><testcase classname="{classname}" name="{method}"/></testsuite>'.encode()
        green["first-focus"] = json.dumps(green_pair).encode()
        set_first_oracle("fail")
        with patch.dict(focus["result"], {"Succeeded": True}), patch.dict(artifacts, green):
            self.assertEqual(verify_repaired()["accepted_attempt"], 2)
            set_first_oracle("pass")
            with patch.dict(artifacts, {"first-plan-output": green["first-plan-output"]}), self.assertRaisesRegex(
                    ValueError, "historical successful pair matches the approved oracle"):
                verify_repaired()

        for op in (materialize, focus, next(op for op in manifest["operations"] if op["key"] == prefix + ":generate:1:code")):
            with self.subTest(missing_operation=op["kind"]):
                manifest["operations"].remove(op)
                with self.assertRaisesRegex(ValueError, "missing or mismatched repair operation"):
                    verify_repaired()
                manifest["operations"].append(op)
        for op, field, value, message in (
            (materialize, "PatchDigest", "patch", "historical materialization"),
            (materialize, "TestArtifactDigest", "tests", "historical materialization"),
            (focus, "EvidenceRef", "focused_tests", "historical focused failure"),
            (focus, "Succeeded", True, "historical focused pair"),
        ):
            with self.subTest(operation=op["kind"], field=field), patch.dict(op["result"], {field: value}):
                with self.assertRaisesRegex(ValueError, message):
                    verify_repaired()
        for ref, field, value, message in (
            ("first-focus", "profile_digest", "wrong-profile", "historical focused pair"),
            ("first-focus", "phase", "verify", "historical focused pair"),
            ("first-focus", "run_id", "another-run", "historical focused pair"),
            ("first-focus", "test_artifact_digest", "tests", "historical focused pair"),
            ("first-focus", "subjects", historical_pair["subjects"][:1] * 2, "invalid historical focus subjects"),
            ("first-candidate", "phase", "verify", "historical focused worker"),
            ("first-candidate", "profile_digest", "wrong-profile", "historical focused worker"),
            ("first-candidate", "test_artifact_digest", "tests", "historical focused worker"),
            ("first-candidate", "patch_digest", "patch", "historical focused worker"),
            ("first-candidate", "source_commit", source_commit, "historical focused worker"),
            ("first-candidate", "expected_test_ids", [self.identity], "historical focused worker"),
            ("first-candidate", "partial", True, "historical focused worker"),
            ("first-candidate", "summary", {"evidence_complete": True}, "without XML"),
        ):
            raw = json.dumps({**json.loads(artifacts[ref]), field: value}).encode()
            with self.subTest(ref=ref, field=field), patch.dict(artifacts, {ref: raw}):
                with self.assertRaisesRegex(ValueError, message):
                    verify_repaired()
        for overrides, message in (({"first-patch": patch_bytes}, "retained patch differs"),
                                   ({"first-candidate-source": artifacts["first-base-source"]}, "bound command or source"),
                                   ({"first-focus": b"{}"}, "historical focused pair")):
            with self.subTest(overrides=overrides), patch.dict(artifacts, overrides):
                with self.assertRaisesRegex(ValueError, message):
                    verify_repaired()

    def test_live_submission_accepts_shared_readiness_and_leaves_mode_validation_to_admission(self):
        client = Mock()
        client.json.side_effect = [{"status": "ready", "checks": {"application": "ready"}},
                                  {"run": {"run_id": "run"}},
                                  {"run": {"status": "completed", "stage": "done", "revision": 12}}]
        with patch.object(MODULE, "Client", return_value=client), \
                patch.object(MODULE, "verify_result", return_value={"status": "completed"}) as verify, \
                patch("sys.argv", ["validate_local_execution.py", "--live-model", "--profile",
                                   str(ROOT / "workers/java17-maven/profile-unit-online.json"),
                                   "--objective", "Verify ordinary account display formatting.", "--require-review-mode", "manual"]), \
                redirect_stdout(io.StringIO()):
            self.assertEqual(MODULE.main(), 0)
        self.assertEqual(client.json.call_args_list[0].args, ("/health/ready",))
        self.assertEqual(client.json.call_args_list[1].args[0], "/test-generation-runs")
        self.assertEqual(json.loads(client.json.call_args_list[1].args[1]),
                         {"objective": "Verify ordinary account display formatting.", "required_review_mode": "manual"})
        self.assertIsNone(verify.call_args.args[2])

    def test_failed_historical_receipt_validates_report_inventory(self):
        commit = "a" * 40
        pins = {"source_commit": commit, "phase": "focused_tests"}
        receipt = {**pins, "succeeded": False, "partial": False, "expected_test_ids": ["DemoTest#check"],
                   "worker_id": "worker", "image_id": "image", "exit_code": 1, "summary": {},
                   "artifacts": {"exit": "exit", "source-identity": "source", "command.log": "log",
                                 "reports/TEST-DemoTest.xml": "report"}}
        artifacts = {"exit": b"1\n", "source": (commit + "\n").encode(), "log": b"test failure"}
        client = Mock(artifact=artifacts.__getitem__)
        case = b'<testcase classname="DemoTest" name="check"><error/></testcase>'
        for report, error in (
            (b"<testsuite>" + case + b"</testsuite>", None),
            (b"<testsuite>", "malformed JUnit XML"),
            (b"<testsuite/>", "no test cases"),
            (b"<testsuite>" + case * 2 + b"</testsuite>", "duplicate XML test identity"),
            (b"<testsuite>" + case.replace(b'"check"', b'"wrong"') + b"</testsuite>", "unexpected XML test identity"),
        ):
            with self.subTest(report=report):
                artifacts["report"] = report
                if error:
                    with self.assertRaisesRegex(ValueError, error):
                        MODULE.verify_historical_receipt(client, receipt, pins, False, receipt["expected_test_ids"])
                else:
                    MODULE.verify_historical_receipt(client, receipt, pins, False, receipt["expected_test_ids"])

    def test_verification_deadline_rejects_work_after_poll_budget_is_used(self):
        with patch.object(MODULE.time, "monotonic", return_value=10), self.assertRaisesRegex(
                ValueError, "final evidence verification"):
            with MODULE.verification_deadline(10):
                self.fail("verification started without time remaining")

    def test_verification_deadline_interrupts_evidence_work_and_restores_handler(self):
        sig = MODULE.signal.SIGALRM
        previous = MODULE.signal.getsignal(sig)
        with self.assertRaisesRegex(ValueError, "final evidence verification"):
            with MODULE.verification_deadline(MODULE.time.monotonic() + 5):
                MODULE.signal.raise_signal(sig)
        self.assertEqual(MODULE.signal.getsignal(sig), previous)
        self.assertEqual(MODULE.signal.getitimer(MODULE.signal.ITIMER_REAL), (0, 0))

    def test_terminal_failure_reports_run_state_and_controller_reason(self):
        client = Mock()
        client.json.return_value = {"run": {"status": "failed", "stage": "generate_tests", "revision": 5,
                                            "last_error": "generation phase failed; inspect retained evidence"}}
        with patch.object(MODULE, "Client", return_value=client), \
                patch("sys.argv", ["validate_local_execution.py", "--live-model", "--run-id", "run"]), \
                redirect_stdout(io.StringIO()), self.assertRaisesRegex(
                    ValueError, r"run run ended with failed at generate_tests \(revision 5\): generation phase failed"):
            MODULE.main()

    def test_live_submission_preserves_optional_context_without_adding_authority_fields(self):
        client = Mock()
        client.json.side_effect = [{"status": "ready"}, {"run": {"run_id": "run"}},
                                   {"run": {"status": "completed", "stage": "done", "revision": 12}}]
        context = {"scenario_label": "canned-demo-case", "note": "Operator-supplied context only"}
        with TemporaryDirectory() as directory:
            context_path = Path(directory) / "context.json"
            context_path.write_text(json.dumps(context), encoding="utf-8")
            with patch.object(MODULE, "Client", return_value=client), \
                    patch.object(MODULE, "verify_result", return_value={"status": "completed"}), \
                    patch("sys.argv", ["validate_local_execution.py", "--live-model", "--context-input",
                                       str(context_path), "--objective", "Verify display formatting."]), \
                    redirect_stdout(io.StringIO()):
                self.assertEqual(MODULE.main(), 0)
            self.assertEqual(json.loads(client.json.call_args_list[1].args[1]),
                             {"objective": "Verify display formatting.", "context_input": context})
            context_path.write_bytes(b" " * (MODULE.MAX_CONTEXT_BYTES + 1))
            client.reset_mock()
            with patch.object(MODULE, "Client", return_value=client), \
                    patch("sys.argv", ["validate_local_execution.py", "--live-model", "--context-input", str(context_path)]), \
                    self.assertRaisesRegex(ValueError, "context input exceeds"):
                MODULE.main()
            client.json.assert_not_called()

    def test_standalone_live_smoke_submits_and_verifies_retained_admission(self):
        profile_path = ROOT / "workers/java17-maven/profile-unit-online.json"
        profile = json.loads(profile_path.read_bytes())
        objective = {"contract": "atg.objective", "version": "1.0", "objective_id": "demo-display",
                     "statement": "Verify ordinary account display formatting.", "kind": "behavior",
                     "priority": "medium", "acceptance": ["The display matches the documented format."],
                     "evidence_refs": []}
        source = {"kind": "operator-submission", "id": "source", "digest": "sha256:" + "a" * 64}
        repository = {"kind": "git-repository", "id": profile["repository_url"], "version": profile["commit"]}
        environment = {"id": profile["id"], "version": profile["version"], "digest": "sha256:" + "b" * 64}
        principal = {"requested_by": "operator", "tenant_id": "demo", "authorization_ref": "test-policy"}
        capabilities = ["local-test-generation"]
        context = {"scenario_label": "local-display"}
        submitted = {"contract": "atg.request", "version": "1.0", "request_id": "request-run", "run_id": "run",
                     "source": {"identity": source, "content_digest": source["digest"]},
                     "repository": repository, "environment": environment, "objective_ids": ["demo-display"],
                     "requested_capabilities": capabilities, **principal}
        decision = {"contract": "atg.run_admission", "version": "1.0", "status": "admitted", "run_id": "run",
                    "request_id": "request-run", "admission_id": "admission-run", "request_digest": "sha256:" + "c" * 64,
                    "admitted_capabilities": capabilities, "limitations": [{"code": "no-vpe-policy"}],
                    "checks": [{"required_check": True, "status": "pass"}],
                    "identities": {"source": source, "repository": repository, "environment": environment,
                                   "tenant": {"id": "demo"}, "authorization": {"id": "test-policy"}}}
        admission = {"request": submitted, "result": decision, "objective": objective}
        run = {"run_id": "run", "request": {"repository_url": profile["repository_url"], "revision": profile["commit"],
               "profile_digest": environment["digest"], "generation": {"objective": objective["statement"],
               "context_input": context}, "admission": {"principal": principal}}, "admission": admission}
        completed = {**run, "status": "completed", "stage": "done", "revision": 12}

        with TemporaryDirectory() as directory:
            objective_path = Path(directory) / "objective.json"
            context_path = Path(directory) / "context.json"
            output_path = Path(directory) / "summary.json"
            objective_path.write_text(json.dumps(objective), encoding="utf-8")
            context_path.write_text(json.dumps(context), encoding="utf-8")
            args = ["validate_local_execution.py", "--live-model", "--canonical-objective", str(objective_path),
                    "--profile", str(profile_path)]
            submit_args = [*args, "--context-input", str(context_path)]
            client = Mock()
            client.json.side_effect = [{"status": "ready"}, {"run": run}, {"run": completed}]
            with patch.object(MODULE, "Client", return_value=client), \
                    patch.object(MODULE, "verify_result", return_value={"status": "completed"}) as verify, \
                    patch("sys.argv", [*submit_args, "--output", str(output_path)]), redirect_stdout(io.StringIO()):
                self.assertEqual(MODULE.main(), 0)
                verify.assert_called_once_with(client, completed, None, profile)
            path, body, key = client.json.call_args_list[1].args
            self.assertEqual(path, "/test-generation-runs")
            self.assertTrue(key.startswith("local-validation:"))
            self.assertEqual(json.loads(body), {"canonical_objective": objective, "requested_capabilities": capabilities,
                                                "context_input": context})
            self.assertEqual(json.loads(output_path.read_bytes())["admission"], admission)

            changed = {**admission, "result": {**decision, "admission_id": "different-admission"}}
            denied = {**admission, "result": {**decision, "status": "blocked"}, "terminal": {"status": "blocked"}}
            for responses, message in (
                ([{"status": "ready"}, {"run": {**run, "admission": None}}], "no retained canonical admission"),
                ([{"status": "ready"}, {"run": {**run, "admission": denied}}], "did not authorize this run: blocked"),
                ([{"status": "ready"}, {"run": run}, {"run": {**completed, "admission": changed}}], "admission changed"),
            ):
                with self.subTest(message=message):
                    client.json.side_effect = responses
                    with patch.object(MODULE, "Client", return_value=client), \
                            patch.object(MODULE, "verify_result") as verify, patch("sys.argv", submit_args), \
                            redirect_stdout(io.StringIO()), self.assertRaisesRegex(ValueError, message):
                        MODULE.main()
                    verify.assert_not_called()

            client.reset_mock()
            client.json.side_effect = [{"run": completed}]
            with patch.object(MODULE, "Client", return_value=client), \
                    patch.object(MODULE, "verify_result", return_value={"status": "completed"}), \
                    patch("sys.argv", [*args, "--run-id", "run"]), redirect_stdout(io.StringIO()):
                self.assertEqual(MODULE.main(), 0)
            client.json.assert_called_once_with("/test-generation-runs/run")


if __name__ == "__main__":
    unittest.main()
