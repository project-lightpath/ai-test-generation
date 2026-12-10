import contextlib
import io
import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from scripts import deploy_test_atg as demo


class DeployTestATGTests(unittest.TestCase):
    def test_application_test_gap_is_a_manual_single_revision_scenario(self):
        with patch.dict(os.environ, {}, clear=True):
            args = demo.options(["--dry-run", "--scenario", "application-test-gap"])
        scenario = demo.SCENARIOS[args.scenario]
        objective = json.loads((demo.HARNESS / scenario.objective).read_text())

        self.assertEqual(scenario.profile, "profile-unit-online.json")
        self.assertEqual(scenario.objective, "application-test-gap-objective.json")
        self.assertEqual(scenario.required_review_mode, "manual")
        self.assertEqual(args.review, "manual")
        self.assertIsNone(scenario.differential_test_limit)
        self.assertEqual(objective["kind"], "coverage")
        self.assertNotIn("driver_type", objective)

    def test_outcome_summary_distinguishes_provider_failure_from_unreached_execution(self):
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)

            def retain(document):
                raw = json.dumps(document).encode()
                digest = demo.hashlib.sha256(raw).hexdigest()
                path = work / "artifacts/sha256" / digest[:2] / digest[2:]
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(raw)
                return "sha256:" + digest

            request = {"http_status": 429, "provider_error_code": "flex_unavailable"}
            ref = retain({"result_ref": retain({"provider_requests": [request]})})
            (work / "run.json").write_text(json.dumps({"run": {"run_id": "fixture"}}))
            (work / "operations.json").write_text(json.dumps({"operations": [
                {"kind": "execution:package", "state": "completed", "result": {"Succeeded": True}},
                {"kind": "generation:plan", "state": "completed", "result": {"status": "failed", "artifact_ref": ref}},
            ]}))
            demo.retain_outcome_summary(work, verified=False)
            outcome = json.loads((work / "outcomes.json").read_text())
        self.assertEqual(outcome["generation"], [{"phase": "plan", "operation_state": "completed",
                                                  "generation_status": "failed", "provider_requests": [request]}])
        self.assertEqual([phase["phase"] for phase in outcome["execution"]], ["package"])
        self.assertIs(outcome["demo_evidence_verified"], False)

    def test_bounded_scenario_requires_a_real_differential_within_its_inventory_limit(self):
        limit = demo.SCENARIOS["creditcheck-bounded"].differential_test_limit
        passing = {"base": "pass", "candidate": "pass"}
        differential = {"base": "fail", "candidate": "pass"}
        for outcomes, error in (([differential, passing], None),
                                ([passing, passing], "at least one"),
                                ([differential, passing, passing, passing], "1 to 3")):
            with self.subTest(outcomes=outcomes):
                oracle = {f"Test#check{index}": outcome for index, outcome in enumerate(outcomes)}
                summary = {"accepted_test_ids": list(oracle), "approved_pair_expectations": oracle}
                if error is None:
                    demo.verify_differential_inventory(summary, limit)
                else:
                    with self.assertRaisesRegex(ValueError, error):
                        demo.verify_differential_inventory(summary, limit)

    def test_local_model_settings_are_explicit_and_bound_to_model(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(demo, "ROOT", Path(tmp)), patch.dict(os.environ, {}, clear=True):
            self.assertIsNone(demo.options(["--dry-run"]).model_id)
            (Path(tmp) / ".atg-model.local.json").write_text(json.dumps({
                "endpoint": "https://api.openai.com/v1", "name": "fixture",
                "service_tier": "flex", "reasoning_effort": "none",
            }))
            local = demo.options(["--dry-run"])
            override = demo.options(["--dry-run", "--model-id", "alternate"])
        self.assertEqual((local.model_id, local.credential_env), ("fixture", "OPENAI_API_KEY"))
        self.assertEqual(local.model_settings, {"service_tier": "flex", "reasoning_effort": "none"})
        self.assertEqual(override.model_settings, {})

    def test_walkthrough_shows_retained_approvals_and_plan_once(self):
        event = {"admission_status": "admitted", "readiness_status": "ready", "approvals": [
            {"stage": "analysis", "decision_mode": "automatic", "run_revision": 6},
            {"stage": "plan", "decision_mode": "automatic", "run_revision": 8, "artifact_ref": "plan-ref"},
        ]}
        client = Mock()
        client.artifact.side_effect = [b'{"phase":"plan","status":"completed","result_ref":"plan-output"}',
                                       b'{"output":{"scenarios":[{"expected_outcomes":{"base":"fail","candidate":"pass"},"note":"do not print this"}]}}']
        seen = set()
        with contextlib.redirect_stdout(io.StringIO()) as output:
            demo.walkthrough_progress(event, client, seen, ())
            demo.walkthrough_progress(event, client, seen, ())
        text = output.getvalue()
        self.assertIn("Admission: admitted; platform readiness: ready", text)
        self.assertIn("Analyze approved (automatic) at run revision 6", text)
        self.assertEqual(text.count("Plan approved (automatic) at run revision 8"), 1)
        self.assertIn("Approved Plan expects: base fail, candidate pass", text)
        self.assertNotIn("do not print this", text)
        self.assertEqual(client.artifact.call_count, 2)

    def test_final_walkthrough_details_are_opt_in(self):
        test_id = "example.DemoTest#checksValue"
        summary = {"run_id": "run", "status": "completed", "admission": {"result": {"status": "admitted"}},
                   "approvals": [], "recovered_protocol_retries": [], "verified_artifacts": 1,
                   "test_outcomes": {phase: {} for phase in ("package", "focused_tests", "verify")},
                   "source_commits": {}, "patch_digest": "patch", "result_artifact_ref": "manifest",
                   "accepted_test_paths": ["src/test/java/example/DemoTest.java"], "accepted_test_ids": [test_id],
                   "approved_pair_expectations": {test_id: {"base": "fail", "candidate": "pass"}}}
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            (work / "summary.json").write_text(json.dumps(summary))
            self.assertNotIn(test_id, "\n".join(demo.verified_result(work, "run")))
            verbose = demo.verified_result(work, "run", verbose=True)
        self.assertIn("Accepted test paths: src/test/java/example/DemoTest.java", verbose)
        self.assertIn(f"Accepted test: {test_id} (verified Plan match: base fail, candidate pass)", verbose)

    def test_failure_explanations_are_limited_to_recorded_signals(self):
        cases = (
            ("generation:plan", "completed", "harness_failed:schema_validation; live_integration_not_verified",
             None, "Plan failed: the generation harness rejected structured output"),
            ("generation:analyze", "completed", "harness_failed:ModelServerError:http_502", None,
             "the model endpoint returned HTTP 502"),
            ("execution:verify", "unknown", "invalid worker protocol status after re-observation (empty response)",
             None, "could not determine the worker outcome"),
            ("generation:code", "completed", "invalid_test_path", True, "eligible for bounded repair"),
        )
        for kind, state, diagnostic, retryable, expected in cases:
            with self.subTest(diagnostic=diagnostic):
                self.assertIn(expected, demo.explain_operation_failure(kind, state, diagnostic, retryable))
        self.assertNotIn("eligible", demo.explain_operation_failure("generation:code", "completed", "invalid_test_path", False))
        self.assertIsNone(demo.explain_operation_failure("generation:plan", "completed", "unexpected schema_validation string", None))
        self.assertIsNone(demo.explain_operation_failure("generation:plan", "completed", "live_integration_not_verified", None))

    def test_results_collision_keeps_existing_evidence(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            work = root / "private"
            work.mkdir()
            (work / "summary.json").write_text("new evidence")
            existing = root / "results/creditcheck/1764547200123"
            existing.mkdir(parents=True)
            (existing / "summary.json").write_text("previous evidence")
            with patch.object(demo, "ROOT", root), patch.object(demo.subprocess, "run"):
                saved = demo.save_results(work, "creditcheck", 1764547200123)
            self.assertEqual(saved.name, "1764547200123-1")
            self.assertEqual((saved / "summary.json").read_text(), "new evidence")
            self.assertEqual((existing / "summary.json").read_text(), "previous evidence")

    def test_postgres_startup_log_keeps_only_bounded_tail(self):
        podman = Mock(return_value=Mock(stdout=b"old data\n" * 3000 + b"startup failure\n"))
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            demo.retain_postgres_startup_log(podman, work, "owned-db")
            saved = (work / "postgres-startup.log").read_bytes()
        self.assertTrue(saved.startswith(b"[truncated to last 16 KiB]\n"))
        self.assertTrue(saved.endswith(b"startup failure\n"))
        self.assertEqual(len(saved), 16 * 1024)
        podman.assert_called_once_with("logs", "--tail", "40", "owned-db", stdout=subprocess.PIPE,
                                      stderr=subprocess.STDOUT, timeout=5)

    def test_worker_snapshot_uses_maven_status_protocol(self):
        worker = "b" * 12
        podman = Mock(side_effect=[Mock(stdout="running 0 false verify\n"), Mock(stdout="1\n")])
        with tempfile.TemporaryDirectory() as temp:
            demo.retain_worker_diagnostics(podman, Path(temp), [worker])
            snapshot = json.loads((Path(temp) / "worker-diagnostics.json").read_text())
        self.assertEqual(snapshot, [{"container_id": worker, "status": "running", "exit_code": 0,
                                    "oom_killed": False, "phase": "verify", "reported_exit_code": 1}])
        self.assertEqual(podman.call_args.args, ("exec", worker, "/bin/bash", "/opt/atg/worker.sh", "status"))

    def test_dry_run_selects_review_mode_without_creating_resources(self):
        output = io.StringIO()
        with patch.dict(os.environ, {}, clear=True), patch.object(demo.tempfile, "mkdtemp") as temp:
            with contextlib.redirect_stdout(output):
                self.assertEqual(demo.main(["--dry-run", "--scenario", "woodstox-inventory"]), 0)
            temp.assert_not_called()
        self.assertIn("review: manual", output.getvalue())

    def test_live_requires_opt_in_and_woodstox_rejects_automatic_review(self):
        with patch.dict(os.environ, {"ATG_GENERATION_REVIEW_GATE_MODE": "automatic"}, clear=True):
            for args, message in (([], "requires --allow-model-calls"),
                                  (["--dry-run", "--scenario", "woodstox-inventory"], "requires manual artifact review"),
                                  (["--dry-run", "--scenario", "application-test-gap"], "requires manual artifact review")):
                with self.subTest(args=args):
                    stderr = io.StringIO()
                    with contextlib.redirect_stderr(stderr), self.assertRaises(SystemExit) as result:
                        demo.options(args)
                    self.assertEqual(result.exception.code, 2)
                    self.assertIn(message, stderr.getvalue())

    def test_live_manual_review_requires_consistent_reviewer_attribution(self):
        args = ["--scenario", "application-test-gap", "--allow-model-calls",
                "--model-endpoint", "https://model.example.invalid/v1", "--model-id", "fixture"]
        with patch.dict(os.environ, {"ATG_GENERATION_REVIEW_GATE_MODE": "manual"}, clear=True):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr), self.assertRaises(SystemExit) as result:
                demo.options(args)
            self.assertEqual(result.exception.code, 2)
            self.assertIn("manual review requires ATG_DEVELOPMENT_REVIEWER_ID", stderr.getvalue())

        reviewer = {
            "ATG_GENERATION_REVIEW_GATE_MODE": "manual",
            "ATG_DEVELOPMENT_REVIEWER_ID": "tstetson",
            "ATG_DEVELOPMENT_REVIEWER_ROLE": "developer",
            "ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF": "FLPATH-5183",
        }
        with patch.dict(os.environ, reviewer, clear=True):
            self.assertEqual(demo.options(args).review, "manual")

        reviewer["ATG_DEVELOPMENT_REVIEWER_ROLE"] = "engineer"
        with patch.dict(os.environ, reviewer, clear=True):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr), self.assertRaises(SystemExit) as result:
                demo.options(args)
            self.assertEqual(result.exception.code, 2)
            self.assertIn("ATG_DEVELOPMENT_REVIEWER_ROLE must be developer or reviewer", stderr.getvalue())

    def test_retains_failed_run_and_removes_credentials(self):
        self.check_failed_run_cleanup()

    def test_repeated_signals_do_not_interrupt_cleanup(self):
        self.check_failed_run_cleanup(interrupted=True)

    def test_outcome_summary_failure_changes_successful_verifier_exit_status(self):
        self.check_failed_run_cleanup(summary_failure=True)

    def check_failed_run_cleanup(self, interrupted=False, summary_failure=False):
        run_id = "testgen-run-" + "a" * 32
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            work = root / "private"
            work.mkdir()
            binary = root / "services/control/bin/atg-control"
            binary.parent.mkdir(parents=True)
            binary.write_bytes(b"test binary")
            for path in ("workers/generation/policy-pydantic.example.json",
                         "workers/java17-maven/profile-quality-credit-check-online.json",
                         "deploy/development-harness/creditcheck-objective.json"):
                dest = root / path
                dest.parent.mkdir(parents=True, exist_ok=True)
                dest.write_bytes((demo.ROOT / path).read_bytes())
            controller = Mock()
            controller.poll.return_value = None
            verifier = Mock()
            verifier.stdout = io.StringIO(json.dumps({"run_id": run_id}) + "\nverification failed\n")
            verifier.wait.return_value = 0 if summary_failure else 7
            if interrupted:
                verifier.wait.side_effect = lambda: signal.raise_signal(signal.SIGHUP)
                controller.wait.side_effect = lambda **kwargs: signal.raise_signal(signal.SIGTERM)
            verifier.poll.return_value = 7
            client = Mock()
            client.json.return_value = {"status": "ready"}
            client.call.side_effect = [b"{}", json.dumps({"operations": [
                None, [], {"state": "unknown"}, {"kind": ["invalid"], "state": {}},
                {"kind": "generation:code", "state": "unknown", "diagnostic": {"invalid": "type"}},
                {"kind": "generation:analyze", "state": "completed", "result": {"status": "failed",
                 "diagnostic": "harness_failed:ModelServerError:http_502; untrusted diagnostic tail"}},
                {"kind": "generation:plan", "state": "unknown", "diagnostic": "invalid generation wrapper status"},
                {"kind": "source", "state": "completed", "result": "commit"},
            ]}).encode()]
            worker_id = "a" * 12

            def command(args, **kwargs):
                if args[:2] == ["podman", "run"] and "--detach" in args:
                    return subprocess.CompletedProcess(args, 0, stdout="db-id\n")
                if args[:2] == ["podman", "port"]:
                    return subprocess.CompletedProcess(args, 0, stdout="127.0.0.1:49152\n")
                if args[:2] == ["podman", "ps"]:
                    return subprocess.CompletedProcess(args, 0, stdout=worker_id + "\n")
                if args[:3] == ["podman", "container", "inspect"]:
                    return subprocess.CompletedProcess(args, 0, stdout="running 0 false plan\n")
                if args[:3] == ["podman", "exec", worker_id]:
                    return subprocess.CompletedProcess(args, 0, stdout="arbitrary worker output\n")
                if args[:4] == ["podman", "exec", "db-id", "pg_dump"]:
                    self.assertFalse((work / "model-key").exists())
                    self.assertFalse((work / "control-token").exists())
                    if interrupted:
                        signal.raise_signal(signal.SIGINT)
                return subprocess.CompletedProcess(args, 0)

            original_handlers = [signal.getsignal(sig) for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)]
            with patch.multiple(demo, ROOT=root, JAVA=root / "workers/java17-maven", HARNESS=root / "deploy/development-harness"), \
                    patch.dict(os.environ, {"OPENAI_API_KEY": "fake-key", "ATG_LOCAL_QUALITY_PROFILE_APPROVAL": "not-for-demo"}, clear=True), \
                    patch.object(demo.os, "umask"), patch.object(demo.socket, "socket"), \
                    patch.object(demo.time, "time_ns", return_value=1764547200123 * 1_000_000), \
                    patch.object(demo.time, "monotonic_ns", side_effect=[1_000_000_000, 43_500_000_000]), \
                    patch.object(demo.tempfile, "mkdtemp", return_value=str(work)), \
                    patch.object(demo, "Client", return_value=client), \
                    patch.object(demo, "verified_result", return_value=["Verified fixture"]), \
                    patch.object(demo.subprocess, "Popen", side_effect=[controller, verifier]) as spawn, \
                    patch.object(demo.subprocess, "run", side_effect=command) as commands, \
                    contextlib.redirect_stdout(io.StringIO()) as output, contextlib.redirect_stderr(io.StringIO()) as errors:
                self.assertEqual(demo.main(["--skip-build", "--allow-model-calls", "--model-endpoint",
                                             "https://api.openai.com/v1", "--model-id", "fixture"]),
                                 1 if summary_failure else 130 if interrupted else 7)
            if summary_failure:
                self.assertIn("Could not summarize provider and execution outcomes", errors.getvalue())
                self.assertIn("PASS: demo verification succeeded; retention or cleanup failed", output.getvalue())
                self.assertFalse((root / "results/creditcheck/1764547200123/outcomes.json").exists())
                controller.terminate.assert_called_once()
                return
            self.assertEqual([signal.getsignal(sig) for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)], original_handlers)
            verdict = "demo verification interrupted" if interrupted else "demo verification did not pass"
            self.assertIn(f"FAIL: {verdict}", output.getvalue())
            self.assertNotIn("PASS:", output.getvalue())
            self.assertIn("Operation: generation:plan / unknown", output.getvalue())
            self.assertIn("Operation: generation:analyze / completed (reported failed)", output.getvalue())
            self.assertIn("Analyze failed: the model endpoint returned HTTP 502", output.getvalue())
            self.assertNotIn("untrusted diagnostic tail", output.getvalue() + errors.getvalue())
            self.assertNotIn("fake-key", output.getvalue() + errors.getvalue())
            self.assertNotIn("Operation: source", output.getvalue())
            saved = root / "results/creditcheck/1764547200123"
            self.assertIn("Started: 2025-12-01T00:00:00.123Z", output.getvalue())
            self.assertIn("Total elapsed: 42.5 s", output.getvalue())
            self.assertIn(run_id, output.getvalue())
            self.assertEqual((saved / "run.json").read_bytes(), b"{}")
            self.assertIn("verification failed", (saved / "verifier.log").read_text())
            self.assertFalse((saved / "model-key").exists())
            self.assertFalse((saved / "control-token").exists())
            self.assertNotIn("OPENAI_API_KEY", spawn.call_args_list[0].kwargs["env"])
            self.assertNotIn("ATG_LOCAL_QUALITY_PROFILE_APPROVAL", spawn.call_args_list[0].kwargs["env"])
            self.assertEqual(spawn.call_args_list[0].kwargs["env"]["ATG_GENERATION_REVIEW_GATE_MODE"], "automatic")
            snapshot = json.loads((saved / "worker-diagnostics.json").read_text())
            self.assertEqual(snapshot, [{"container_id": worker_id, "status": "running", "exit_code": 0,
                                        "oom_killed": False, "phase": "plan", "wrapper_status": "unrecognized"}])
            calls = [call.args[0] for call in commands.call_args_list]
            database = next(call for call in commands.call_args_list
                            if call.args[0][:2] == ["podman", "run"] and "--detach" in call.args[0])
            db_password = database.kwargs["env"]["POSTGRES_PASSWORD"]
            self.assertRegex(db_password, r"^[0-9a-f]{48}$")
            self.assertNotIn(db_password, " ".join(database.args[0]))
            self.assertIn(f"atg:{db_password}@127.0.0.1:49152", spawn.call_args_list[0].kwargs["env"]["ATG_DATABASE_URL"])
            self.assertNotIn("POSTGRES_PASSWORD", spawn.call_args_list[0].kwargs["env"])
            self.assertNotIn(db_password, output.getvalue() + errors.getvalue())
            inspect = next(i for i, args in enumerate(calls) if args[:3] == ["podman", "container", "inspect"])
            self.assertLess(inspect, calls.index(["podman", "rm", "-f", worker_id]))
            self.assertIn(["podman", "stop", "db-id"], [call.args[0] for call in commands.call_args_list])
            self.assertIn(["podman", "rm", "db-id"], calls)
            self.assertFalse(any(args[:2] == ["podman", "logs"] for args in calls))
            controller.terminate.assert_called_once()

    def test_malformed_cidfile_does_not_skip_scrubbing_or_retention(self):
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            key = "fake-private-model-key"

            def fail_after_credentials(*args, **kwargs):
                self.assertEqual((work / "model-key").read_text(), key)
                self.assertTrue((work / "control-token").is_file())
                (work / "postgres.cid").write_bytes(b"\xff")
                raise OSError(key)

            with patch.dict(os.environ, {"OPENAI_API_KEY": key}, clear=True), \
                    patch.object(demo.os, "umask"), patch.object(demo.socket, "socket"), \
                    patch.object(demo.tempfile, "mkdtemp", return_value=str(work)), \
                    patch.object(demo.subprocess, "run", side_effect=fail_after_credentials), \
                    patch.object(demo, "save_results", return_value="retained") as save, \
                    contextlib.redirect_stdout(io.StringIO()) as output, contextlib.redirect_stderr(io.StringIO()) as errors:
                self.assertEqual(demo.main(["--skip-build", "--allow-model-calls", "--model-endpoint",
                                            "https://api.openai.com/v1", "--model-id", "fixture"]), 1)
            save.assert_called_once()
            self.assertFalse((work / "model-key").exists())
            self.assertFalse((work / "control-token").exists())
            self.assertIn("Could not read the disposable PostgreSQL container ID.", errors.getvalue())
            self.assertNotIn(key, output.getvalue() + errors.getvalue())

    def test_evidence_scan_checks_nested_files_across_chunks_and_fails_closed_on_limits(self):
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            nested = work / "artifacts"
            nested.mkdir()
            data = nested / "report"
            data.write_bytes(b"1234private-key")
            with patch.object(demo, "EVIDENCE_SCAN_CHUNK", 6), self.assertRaises(ValueError):
                demo.check_evidence(work, {"private-key"})
            with patch.object(demo, "EVIDENCE_SCAN_BYTES", 8), self.assertRaises(ValueError):
                demo.check_evidence(work, {"different-key"})
            with patch.object(demo, "EVIDENCE_SCAN_ENTRIES", 1), self.assertRaises(ValueError):
                demo.check_evidence(work, {"different-key"})
            demo.check_evidence(work, {"different-key"})
            (nested / "alias").symlink_to(data)
            with self.assertRaises(ValueError):
                demo.check_evidence(work, {"different-key"})

    def test_test_only_withholds_echoed_bearer_from_terminal_and_evidence(self):
        token = "a" * 48
        run_id = "testgen-run-" + "b" * 32
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp) / "private"
            work.mkdir()
            lines = [json.dumps({"run_id": run_id, "revision": 1}),
                     json.dumps({"status": "running", "stage": token, "revision": 2}),
                     "local execution validation failed: " + token]
            verifier = Mock(stdout=io.StringIO("\n".join(lines) + "\n"))
            verifier.wait.return_value = verifier.poll.return_value = 7
            client = Mock(url="http://127.0.0.1:18081", token=token)
            client.call.side_effect = [b"{}", json.dumps([{"diagnostic": token}]).encode()]
            with patch.dict(os.environ, {"ATG_DEVELOPMENT_BEARER_TOKEN": token}, clear=True), \
                    patch.object(demo.os, "umask"), patch.object(demo.tempfile, "mkdtemp", return_value=str(work)), \
                    patch.object(demo, "Client", return_value=client), \
                    patch.object(demo.subprocess, "Popen", return_value=verifier), \
                    patch.object(demo, "save_results") as save, \
                    contextlib.redirect_stdout(io.StringIO()) as output, contextlib.redirect_stderr(io.StringIO()) as errors:
                self.assertEqual(demo.main(["--test-only", "--allow-model-calls"]), 7)
            self.assertNotIn(token, output.getvalue() + errors.getvalue())
            self.assertIn("Results: not published", output.getvalue())
            self.assertIn("Could not collect or interpret operations.json.", errors.getvalue())
            self.assertIn("Evidence withheld", errors.getvalue())
            self.assertTrue(work.is_dir())
            self.assertIn("Unverified evidence remains private", errors.getvalue())
            save.assert_not_called()

    def test_test_only_does_not_build_bind_ports_or_clean_up_existing_service(self):
        run_id = "testgen-run-" + "b" * 32
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            client = Mock()
            client.call.return_value = b"{}"

            def verify(options, directory, profile, objective, context, env, connected, state, credentials):
                self.assertIs(connected, client)
                self.assertTrue((directory / profile).is_file())
                self.assertTrue((directory / objective).is_file())
                state["run_id"] = run_id
                (directory / "summary.json").write_text(json.dumps({
                    "status": "completed", "run_id": run_id,
                    "admission": {"result": {"status": "admitted"}, "readiness": {"status": "ready"}},
                    "approvals": [{"stage": "plan", "decision_mode": "automatic", "reviewer_id": "operator"}],
                    "recovered_protocol_retries": ["plan"],
                    "source_commits": {"base": "a" * 40, "candidate": "b" * 40},
                    "patch_digest": "sha256:" + "c" * 64,
                    "test_outcomes": {
                        "package": {"base": {"passed": 7, "assertion_failures": 0}},
                        "focused_tests": {"base": {"passed": 0, "assertion_failures": 1},
                                          "candidate": {"passed": 1, "assertion_failures": 0}},
                        "verify": {"base": {"passed": 7, "assertion_failures": 1},
                                   "candidate": {"passed": 8, "assertion_failures": 0}},
                    }, "verified_artifacts": 40, "result_artifact_ref": "sha256:" + "a" * 64,
                }))
                return 0

            with patch.dict(os.environ, {"ATG_DEVELOPMENT_BEARER_TOKEN": "f" * 48}, clear=True), \
                    patch.object(demo.os, "umask"), patch.object(demo.socket, "socket") as bind, \
                    patch.object(demo.time, "time_ns", return_value=1764547200123 * 1_000_000), \
                    patch.object(demo.tempfile, "mkdtemp", return_value=str(work)), \
                    patch.object(demo, "Client", return_value=client), \
                    patch.object(demo, "verify_run", side_effect=verify), \
                    patch.object(demo, "save_results", return_value="retained") as save, \
                    patch.object(demo.subprocess, "run") as command, contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(demo.main(["--test-only", "--allow-model-calls"]), 0)
                bind.assert_not_called()
                command.assert_not_called()
                save.assert_called_once_with(work, "creditcheck", 1764547200123)
            self.assertTrue((work / "operations.json").is_file())
            self.assertIn("PASS: demo verification succeeded", output.getvalue())
            self.assertIn("Focused tests: base: 0 passed, 1 failed by assertion as expected; candidate: 1 passed", output.getvalue())
            self.assertIn("Approvals: Plan (automatic, operator); recovered protocol retries: Plan", output.getvalue())
            self.assertIn(f"Pinned commits: base: {'a' * 40}; candidate: {'b' * 40}", output.getvalue())
            self.assertIn(f"Patch: sha256:{'c' * 64}; signed attestation: not produced", output.getvalue())

    def test_manual_scenarios_require_manual_mode_on_submission(self):
        for name in ("woodstox-inventory", "application-test-gap"):
            with self.subTest(scenario=name):
                args = demo.options(["--test-only", "--scenario", name, "--allow-model-calls"])
                verifier = Mock(stdout=io.StringIO())
                verifier.wait.return_value = verifier.poll.return_value = 0
                with tempfile.TemporaryDirectory() as temp, patch.object(
                        demo.subprocess, "Popen", return_value=verifier) as spawn:
                    work = Path(temp)
                    scenario = demo.SCENARIOS[args.scenario]
                    demo.verify_run(args, work, scenario.profile, scenario.objective, scenario.context, {},
                                    Mock(url="http://127.0.0.1:18081", token="test-token"), {})
                command = spawn.call_args.args[0]
                self.assertEqual(command[command.index("--require-review-mode") + 1], "manual")
                self.assertEqual(Path(command[command.index("--canonical-objective") + 1]).name,
                                 scenario.objective)
                if scenario.context:
                    self.assertEqual(Path(command[command.index("--context-input") + 1]).name, scenario.context)

    def test_waiting_review_names_checkpoint_and_keeps_json_in_log(self):
        event = {"status": "waiting_review", "stage": "generate_tests", "revision": 7, "review_stage": "plan"}
        transcript = "".join(json.dumps(row) + "\n" for row in [event, *[
            {"status": "running", "stage": stage, "revision": revision}
            for stage, revision in (("final_verify", 12), ("publish_patch", 13))
        ]]) + '{\n  "status": "completed"\n}\n'
        verifier = Mock()
        verifier.stdout = io.StringIO(transcript)
        verifier.wait.return_value = verifier.poll.return_value = 0
        with tempfile.TemporaryDirectory() as temp:
            with patch.object(demo.subprocess, "Popen", return_value=verifier), contextlib.redirect_stdout(io.StringIO()) as out:
                demo.verify_run(Mock(test_only=False, review="manual", scenario="creditcheck", verbose=False), Path(temp), "profile", "objective", None,
                                {}, Mock(url="http://127.0.0.1:18081", token="test-token"), {})
            self.assertEqual((Path(temp) / "verifier.log").read_text(), transcript)
        self.assertIn("waiting_review | plan | run revision 7", out.getvalue())
        self.assertIn("submit a review from another terminal", out.getvalue())
        self.assertIn("rerun baseline and accepted tests | run revision 12", out.getvalue())
        self.assertIn("finalize local patch and evidence | run revision 13", out.getvalue())
        self.assertNotIn('"status"', out.getvalue())
