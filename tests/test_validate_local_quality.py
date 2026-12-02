import io
import json
import unittest
from unittest.mock import Mock
from urllib.error import HTTPError

from scripts.validate_local_quality import Client, project_and_validate, validate


class LocalQualitySmokeTests(unittest.TestCase):
    def setUp(self):
        self.pair_id = "pair/example"
        self.pair = {
            "contract": "atg.execution_pair_view", "version": "1.0",
            "pair_id": self.pair_id, "run_id": "run", "generation_id": "generation",
        }
        for role, revision in (("base", 3), ("candidate", 5)):
            self.pair[f"{role}_task"] = {
                "task_id": role, "subject_role": role, "run_id": "run", "pair_id": self.pair_id,
                "revision": revision, "execution_result": {"artifact_id": f"{role}-result"},
            }
        self.decision = {
            "contract": "atg.quality", "version": "1.0", "quality_id": "quality-example",
            "pair_id": self.pair_id, "run_id": "run", "generation_id": "generation",
            "decision_revision": 2, "evaluated_revision": 8, "base_task_revision": 3,
            "candidate_task_revision": 5, "outcome": "fixed_behavior", "comparison_mode": "differential",
            "input_digest": "sha256:" + "a" * 64, "execution_refs": ["base-result", "candidate-result"],
            "checks": [{"name": name, "status": "pass"} for name in (
                "evidence-completeness", "pair-binding", "plan-coverage",
                "generated-test-quality", "execution-manifest", "differential-oracle",
            )],
        }
        self.client = Mock(spec=Client)

    def test_reads_pair_and_replays_identical_request(self):
        self.client.json.side_effect = [self.pair] + [self.decision] * 4
        self.assertEqual(validate(self.client, self.pair_id, 8), {
            "pair_id": self.pair_id, "quality_id": "quality-example", "decision_revision": 2,
            "evaluated_revision": 8, "outcome": "fixed_behavior",
        })
        pair, first, read, same, fresh = [call.args for call in self.client.json.call_args_list]
        pair_path = "/execution-pairs/pair%2Fexample"
        quality_path = pair_path + "/quality"
        self.assertEqual(pair, ("get pair", pair_path, (200,)))
        self.assertEqual(first[:3], ("evaluate quality", quality_path, (200, 201)))
        self.assertEqual(json.loads(first[3]), {
            "contract": "atg.quality_evaluation_request", "version": "1.0",
            "expected_run_revision": 8, "expected_base_task_revision": 3, "expected_candidate_task_revision": 5,
        })
        self.assertEqual(read, ("get quality", quality_path + "/quality-example", (200,), None, None))
        self.assertEqual(same, ("same-key replay", quality_path, (200,), first[3], first[4]))
        self.assertEqual(fresh[:4], ("fresh-key replay", quality_path, (200,), first[3]))
        self.assertNotEqual(fresh[4], first[4])

    def test_rejects_nonpassing_outcome_or_check(self):
        for changes, message in (
            ({"outcome": "inconclusive"}, "expected fixed_behavior; got inconclusive"),
            ({"checks": self.decision["checks"][:-1]}, "expected all six"),
            ({"checks": self.decision["checks"][:-1] + [{"name": "differential-oracle", "status": "fail"}]},
             "quality check did not pass: differential-oracle"),
        ):
            with self.subTest(message=message):
                self.client.json.side_effect = [self.pair, self.decision | changes]
                with self.assertRaisesRegex(ValueError, message):
                    validate(self.client, self.pair_id, 8)

    def test_rejects_fresh_key_with_new_decision_revision(self):
        self.client.json.side_effect = [self.pair] + [self.decision] * 3 + [self.decision | {"decision_revision": 3}]
        with self.assertRaisesRegex(ValueError, "fresh-key replay returned a different quality decision"):
            validate(self.client, self.pair_id, 8)

    def test_projects_completed_run_before_quality_evaluation(self):
        self.client.json.side_effect = [{"pair_id": self.pair_id, "run_revision": 8}, self.pair] + [self.decision] * 4
        outcome = project_and_validate(self.client, "run")
        self.assertEqual((outcome["outcome"], outcome["decision_revision"]), ("fixed_behavior", 2))
        first = self.client.json.call_args_list[0].args
        self.assertEqual(first, ("project completed quality pair", "/test-generation-runs/run/quality-pair", (200,), b""))
        self.assertEqual(self.client.json.call_count, 6)

    def test_reports_http_status_and_api_error_code(self):
        client = Client("http://127.0.0.1:18080", "local-test-token")
        client.opener = Mock()
        client.opener.open.side_effect = HTTPError(
            client.url, 409, "Conflict", None, io.BytesIO(b'{"code":"stale_revision"}'),
        )
        with self.assertRaisesRegex(ValueError, r"evaluate quality: HTTP 409 \(stale_revision\)"):
            client.json("evaluate quality", "/execution-pairs/pair/quality", (200, 201), b"{}", "key")
