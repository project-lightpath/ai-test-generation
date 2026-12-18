import contextlib
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from scripts import deploy_test_atg_ocp as ocp


TARGET = ["--context", "dev", "--namespace", "smoke", "--service", "atg"]


class OpenShiftOneShotTest(unittest.TestCase):
    def test_dry_run_needs_no_cluster_or_token(self):
        with patch.object(ocp, "run") as run, patch.dict(ocp.os.environ, {}, clear=True), contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(ocp.main([*TARGET, "--allow-model-calls", "--dry-run"]), 0)
            run.assert_not_called()

    def test_live_mode_rejects_fixture_and_accepts_lab_values(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as result:
            ocp.arguments([*TARGET, "--allow-model-calls", "--fixture-bundle", "/tmp/fixture"])
        self.assertEqual(result.exception.code, 2)
        args = ocp.arguments([*TARGET, "--allow-model-calls", "--values", "/tmp/lab-values.yaml"])
        self.assertEqual(args.values, Path("/tmp/lab-values.yaml"))

    def test_live_mode_does_not_submit_when_api_is_missing_or_unauthorized(self):
        args = ocp.arguments([*TARGET, "--allow-model-calls"])
        for response in ((404, b"404 page not found"), (403, b'{"error":"forbidden"}'), (503, b"{}")):
            with self.subTest(response=response), patch.object(ocp, "request", return_value=response), patch.object(ocp.subprocess, "call") as call:
                with self.assertRaisesRegex(RuntimeError, "no model run submitted"):
                    ocp.verify_live(args, 12456, "test-token")
                call.assert_not_called()

    def test_live_mode_reuses_verifier_without_starting_local_stack(self):
        args = ocp.arguments([*TARGET, "--allow-model-calls", "--scenario", "creditcheck", "--timeout-seconds", "300"])
        with patch.object(ocp, "request", return_value=(404, b'{"error":"run_not_found"}')) as request, patch.object(ocp.subprocess, "call", return_value=6) as call:
            self.assertEqual(ocp.verify_live(args, 12456, "test-token"), 6)
            request.assert_called_once_with(12456, "/test-generation-runs/ocp-oneshot-capability-probe",
                                            headers={"Authorization": "Bearer test-token"})
            call.assert_called_once_with([sys.executable, "scripts/deploy_test_atg.py", "--test-only", "--allow-model-calls",
                                          "--scenario", "creditcheck", "--port", "12456", "--timeout-seconds", "300"], cwd=ocp.ROOT)

    def test_fixture_requires_final_result_references_for_both_subjects(self):
        task = {"status": "completed", "attempt_count": 1, "execution_result": {"digest": "sha256:" + "a" * 64}}
        pair = {"pair_id": "demo-pair", "run_id": "demo-run", "base_task": task, "candidate_task": task}
        with tempfile.TemporaryDirectory() as directory, patch.object(ocp, "run", return_value="test-token"):
            bundle = Path(directory)
            (bundle / "request.json").write_text('{"run_id":"demo-run"}')
            args = ocp.arguments([*TARGET, "--fixture-bundle", directory, "--caller-service-account", "caller"])
            submitted = json.dumps(pair).encode()
            with patch.object(ocp, "request", side_effect=[(201, submitted), (200, submitted)]), contextlib.redirect_stdout(io.StringIO()):
                ocp.verify_fixture(args, ("oc",), 12456, bundle)
            self.assertEqual((bundle / "pair.json").read_bytes(), submitted)
            pair["candidate_task"] = {**task, "execution_result": None}
            with patch.object(ocp, "request", side_effect=[(201, submitted), (200, json.dumps(pair).encode())]):
                with self.assertRaisesRegex(RuntimeError, "final result reference per subject"):
                    ocp.verify_fixture(args, ("oc",), 12456, bundle)
