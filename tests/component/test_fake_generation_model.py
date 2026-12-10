import json
import unittest
from http.client import HTTPConnection
from pathlib import Path
from threading import Thread

from tests.component import fake_generation_model as fixture


SOURCE = f"""package {fixture.PACKAGE};

import java.math.BigDecimal;
import java.time.LocalDateTime;

public class BalanceResponse {{
    private final BigDecimal balance;

    public BalanceResponse(Long accountId, String accountNumber, BigDecimal balance, LocalDateTime asOf) {{
        this.balance = balance;
    }}

    public BigDecimal getBalance() {{
        return balance;
    }}
}}
"""


class FakeGenerationModelTests(unittest.TestCase):
    def setUp(self):
        server = fixture.ThreadingHTTPServer(("127.0.0.1", 0), fixture.Handler)
        thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.conn = HTTPConnection("127.0.0.1", server.server_port, timeout=2)
        self.addCleanup(self.conn.close)

    def request(self, method, path, payload=None):
        self.conn.request(method, path, json.dumps(payload) if payload is not None else None)
        response = self.conn.getresponse()
        return response.status, json.loads(response.read())

    def test_worker_tool_responses_are_repeatable_and_share_source_and_test_identifiers(self):
        profile = json.loads((Path(__file__).resolve().parents[2] /
                              "workers/java17-maven/profile-unit-online.json").read_text())
        self.assertEqual(self.request("GET", "/healthz"), (200, {"status": "ok"}))
        prompt = {"source": {
            "repository_url": profile["repository_url"], "commit": profile["commit"],
            "comparison_mode": "single_revision", "finding_binding": True,
            "files": [{"path": fixture.SOURCE_PATH, "content": SOURCE}, {"path": "pom.xml", "content": ""}],
        }, "objective": "Check that BalanceResponse returns the supplied balance.", "prior": {}}

        outputs = {}
        for phase in ("analyze", "plan", "code"):
            with self.subTest(phase=phase):
                prompt["phase"] = phase
                file = prompt["source"]["files"][0]
                if phase == "analyze":
                    file.update(file_id="F7", content="\n".join(
                        f"{i}|{line}" for i, line in enumerate(SOURCE.splitlines(), 1)))
                else:
                    file.pop("file_id", None)
                    file["content"] = SOURCE
                payload = {"model": fixture.MODEL, "messages": [{"role": "user", "content": json.dumps(prompt)}],
                           "tools": [{"type": "function", "function": {"name": "output_submission"}}]}
                status, response = self.request("POST", "/v1/chat/completions", payload)
                self.assertEqual(status, 200)
                self.assertEqual(self.request("POST", "/v1/chat/completions", payload), (200, response))
                self.assertEqual(response["model"], fixture.MODEL)
                (choice,) = response["choices"]
                self.assertEqual(choice["finish_reason"], "tool_calls")
                (call,) = choice["message"]["tool_calls"]
                self.assertEqual(call["function"]["name"], "output_submission")
                result = json.loads(call["function"]["arguments"])
                self.assertEqual((result["status"], result["diagnostic"]), ("completed", ""))
                outputs[phase] = result["output"]
                if phase != "code":
                    prior_key = "analysis" if phase == "analyze" else phase
                    prior_output = result["output"]
                    if phase == "analyze":
                        # The worker resolves model-visible IDs before retaining Analyze.
                        prior_output = json.loads(json.dumps(prior_output))
                        for citation in prior_output["facts"][0]["citations"]:
                            self.assertEqual(citation.pop("file_id"), "F7")
                            citation["path"] = fixture.SOURCE_PATH
                    prompt["prior"].update({prior_key: prior_output, prior_key + "_ref": "fixture-ref"})

        (fact,) = outputs["analyze"]["facts"]
        cited = []
        for citation in fact["citations"]:
            self.assertEqual(citation["file_id"], "F7")
            self.assertNotIn("path", citation)
            cited.extend(line.strip() for line in SOURCE.splitlines()[citation["start_line"] - 1:citation["end_line"]])
        self.assertEqual(cited, ["this.balance = balance;", "public BigDecimal getBalance() {", "return balance;"])
        (scenario,) = outputs["plan"]["scenarios"]
        self.assertEqual(scenario["source_paths"], [fixture.SOURCE_PATH])
        self.assertEqual(scenario["target_symbols"], ["com.redhat.lightwell.model.dto.BalanceResponse#getBalance"])
        self.assertEqual(outputs["analyze"]["outcome"], "actionable")
        self.assertEqual(outputs["plan"]["finding_id"], outputs["analyze"]["finding"]["id"])
        self.assertEqual(scenario["oracle"], outputs["analyze"]["finding"]["expected_behavior"])
        self.assertEqual(scenario["expected_outcomes"], {"base": "pass"})
        (generated,) = outputs["code"]["files"]
        self.assertEqual(generated["path"], scenario["test_path"])
        self.assertEqual(outputs["code"]["suggested_test_ids"], scenario["test_ids"])
        self.assertIn("assertEquals(balance, response.getBalance());", generated["content"])

    def test_unexpected_path_and_requests_fail_without_echoing_input(self):
        self.assertEqual(self.request("POST", "/v1/unknown", {}),
                         (404, {"error": {"message": "unknown fixture path"}}))
        for payload in ([], {"model": "private-input"}, {"model": fixture.MODEL, "stream": True}):
            with self.subTest(payload=payload):
                self.assertEqual(self.request("POST", "/v1/chat/completions", payload),
                                 (400, {"error": {"message": "request does not match the generation fixture"}}))
