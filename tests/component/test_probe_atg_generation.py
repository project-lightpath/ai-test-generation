from contextlib import redirect_stderr, redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from scripts import probe_atg_generation as probe


class GenerationProbeTests(unittest.TestCase):
    def test_replay_recovers_digest_bound_task_and_rejects_ambiguous_or_corrupt_input(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)

            def retain(doc):
                raw = json.dumps(doc).encode()
                digest = hashlib.sha256(raw).hexdigest()
                path = root / "artifacts/sha256" / digest[:2] / digest[2:]
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(raw)
                return "sha256:" + digest, path

            task = {"run_id": "original", "phase": "plan", "harness": "pydantic_ai",
                    "prior": {"analysis": {"summary": "frozen"}}}
            task_ref, path = retain(task)
            stage_ref, _ = retain({"task_ref": task_ref})
            (root / "run.json").write_text('{"run":{"run_id":"original"}}')
            first = {"kind": "generation:plan", "key": "first", "result": {"artifact_ref": stage_ref}}
            (root / "operations.json").write_text(json.dumps({"operations": [first, {**first, "key": "second"}]}))
            with self.assertRaisesRegex(ValueError, "disambiguate"):
                probe.retain_input(root, "plan", None)
            saved, metadata = probe.retain_input(root, "plan", "second")
            self.assertEqual(saved, task)
            self.assertEqual(metadata, {"original_run_id": "original", "original_task_ref": task_ref, "operation_key": "second"})
            path.write_bytes(b"{}")
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                probe.retain_input(root, "plan", "second")

    def run_probe(self, destination, mutate=lambda result: None, *, phase=None, single_request=False):
        key = "fixture-test-key"
        config = destination.parent / "config.json"
        config.write_text('{"endpoint":"https://api.openai.com/v1","name":"fixture","service_tier":"flex"}')
        argv = ["--model-config", str(config), "--allow-model-calls", "--results", str(destination)]
        task = probe.synthetic_input()
        if phase:
            task["phase"] = phase
            argv += ["--bundle", str(destination.parent / "bundle"), "--phase", phase]
        if single_request:
            task["limits"]["max_requests"] = 2
            argv.append("--single-request")

        def collect(args, payload, env, limit, timeout):
            self.assertNotIn(key, str(args) + str(env))
            self.assertNotIn("--volume", args)
            self.assertIn("--pull=never", args)
            self.assertIn("--log-driver=none", args)
            header, raw = payload.split(b"\n", 1)
            self.assertEqual(header.decode(), key)
            sent = json.loads(raw)
            self.assertEqual(sent["model"]["service_tier"], "flex")
            self.assertEqual(sent["model"]["name"], "fixture")
            self.assertEqual(sent["limits"]["max_requests"], 1)
            self.assertEqual(limit, sent["limits"]["max_output_bytes"])
            self.assertEqual(timeout, sent["limits"]["timeout_seconds"] + 30)
            result = {field: sent[field] for field in (
                "schema_version", "job_id", "run_id", "attempt", "phase", "profile_digest", "policy_digest", "harness", "model",
            )}
            result.update(request_digest="sha256:" + hashlib.sha256(raw).hexdigest(),
                          source_commit=sent["source"]["commit"], status="failed", output={}, retryable=False,
                          diagnostic="harness_failed:provider", diagnostic_details={}, versions={"worker": "fixture"},
                          usage={"input_tokens": None, "output_tokens": None, "requests": 1},
                          provider_requests=[{"started_at": "2026-01-01T00:00:00.000+00:00", "elapsed_ms": 12,
                                              "request_bytes": 100, "outcome": "http_response", "http_status": 429,
                                              "provider_error_code": "flex_unavailable"}])
            return mutate(result) or (json.dumps(result).encode() + b"\n")

        with patch.dict(probe.os.environ, {"OPENAI_API_KEY": key, "ATG_MODEL_ID": "ignored"}), \
                patch.object(probe, "retain_input", return_value=(task, {})), \
                patch.object(probe, "collect_worker_output", side_effect=collect) as called, \
                patch.object(probe.subprocess, "run") as cleanup, \
                redirect_stdout(io.StringIO()) as stdout, redirect_stderr(io.StringIO()) as stderr:
            try:
                return probe.main(argv)
            finally:
                self.assertNotIn(key, stdout.getvalue() + stderr.getvalue())
                if single_request:
                    self.assertEqual(task["limits"]["max_requests"], 2)
                called.assert_called_once()
                cleanup.assert_called_once()
                command = called.call_args.args[0]
                self.assertEqual(cleanup.call_args.args[0], ["podman", "rm", "-f", "--ignore", command[command.index("--name") + 1]])

    def test_synthetic_probe_has_no_mounts_and_retains_failed_provider_outcome(self):
        with tempfile.TemporaryDirectory() as temp:
            destination = Path(temp) / "results"
            self.assertEqual(self.run_probe(destination), 1)
            summary = json.loads((destination / "summary.json").read_bytes())
            self.assertEqual((summary["status"], summary["execution"]), ("failed", "not_run"))
            self.assertEqual(summary["provider_requests"][0]["provider_error_code"], "flex_unavailable")
            self.assertNotIn("fixture-test-key", (destination / "result.json").read_text())

    def test_single_request_replay_caps_retained_budget_and_records_override(self):
        with tempfile.TemporaryDirectory() as temp:
            destination = Path(temp) / "results"
            self.assertEqual(self.run_probe(destination, phase="analyze", single_request=True), 1)
            summary = json.loads((destination / "summary.json").read_bytes())
            self.assertEqual(summary["original_max_requests"], 2)
            self.assertEqual(summary["limits"]["max_requests"], 1)

    def test_valid_completed_analysis_is_retained(self):
        def completed(result):
            result.update(status="completed", diagnostic="", provider_requests=[], output={
                "summary": "Balance returns 7", "limitations": [], "gaps": [], "facts": [{
                    "claim": "Balance.value returns 7", "citations": [{
                        "path": "src/main/java/example/Balance.java", "start_line": 2, "end_line": 2}]}]})

        with tempfile.TemporaryDirectory() as temp:
            destination = Path(temp) / "results"
            self.assertEqual(self.run_probe(destination, completed), 0)
            result = json.loads((destination / "result.json").read_bytes())
            self.assertEqual(result["output"]["summary"], "Balance returns 7")

    def test_unvalidated_results_are_not_retained(self):
        def missing_versions(result):
            del result["versions"]

        cases = {
            "missing-field": missing_versions,
            "wrong-job": lambda r: r.update(job_id="different-job"),
            "wrong-digest": lambda r: r.update(request_digest="sha256:" + "0" * 64),
            "unexpected-field": lambda r: r.update(extra="not allowed"),
            "unknown-status": lambda r: r.update(status="success"),
            "invalid-provider-observation": lambda r: r["provider_requests"][0].update(http_status=999),
            "over-budget": lambda r: r["usage"].update(requests=2),
            "invalid-output": lambda r: r.update(status="completed", output={"summary": "malformed"}),
            "duplicate-key": lambda r: b'{"status":"failed",' + json.dumps(r).encode()[1:],
            "credential-in-result": lambda r: r.update(diagnostic="fixture-test-key"),
        }
        for name, mutate in cases.items():
            with self.subTest(name=name), tempfile.TemporaryDirectory() as temp:
                destination = Path(temp) / "results"
                with self.assertRaises(SystemExit) as failure:
                    self.run_probe(destination, mutate)
                self.assertEqual(failure.exception.code, 1)
                self.assertEqual(list(destination.iterdir()), [])

    def test_plan_replay_enforces_java_adapter_policy(self):
        def plan(test_path):
            def completed(result):
                result.update(status="completed", diagnostic="", provider_requests=[], output={
                    "summary": "Test Balance", "limitations": [], "scenarios": [{
                        "name": "returns seven", "source_paths": ["src/main/java/example/Balance.java"],
                        "test_path": test_path, "behavior": "Return the balance", "oracle": "Balance is 7"}]})
            return completed

        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            self.assertEqual(self.run_probe(root / "valid", plan("src/test/java/example/BalanceTest.java"), phase="plan"), 0)
            with self.assertRaises(SystemExit) as failure:
                self.run_probe(root / "invalid", plan("src/main/java/example/BalanceTest.java"), phase="plan")
            self.assertEqual(failure.exception.code, 1)
            self.assertEqual(list((root / "invalid").iterdir()), [])

    def test_capture_drains_stdout_while_writing_stdin_at_exact_limit(self):
        command = [sys.executable, "-c", 'import sys; sys.stdout.buffer.write(b"x" * 131072); '
                   'data = sys.stdin.buffer.read(); sys.stdout.buffer.write(data[-1:])']
        payload = b"a" * 131072 + b"z"
        output = probe.collect_worker_output(command, payload, None, 131073, 5)
        self.assertEqual(output, b"x" * 131072 + b"z")

    def test_capture_rejects_overflow_before_child_exits(self):
        command = [sys.executable, "-c", 'import os;\nwhile True: os.write(1, b"x" * 65536)']
        with self.assertRaisesRegex(ValueError, "stdout exceeds output limit"):
            probe.collect_worker_output(command, b"task", None, 4096, 5)

    def test_capture_rejects_nonzero_exit_and_times_out(self):
        with self.assertRaisesRegex(ValueError, "no usable result"):
            probe.collect_worker_output([sys.executable, "-c", "raise SystemExit(2)"], b"task", None, 4096, 5)
        with self.assertRaises(subprocess.TimeoutExpired):
            probe.collect_worker_output([sys.executable, "-c", "import time; time.sleep(5)"], b"task", None, 4096, 0.2)
