import importlib.util
from copy import deepcopy
import importlib.metadata
import io
import json
import logging
import os
import unittest
from unittest.mock import patch

from test_worker import output_for, run_task, task_for

from atg_generation_worker.harnesses import HarnessFailure, PydanticAIHarness
from atg_generation_worker.adapters.java_junit_v1 import JAVA_JUNIT_V1
from atg_generation_worker.protocol import encode


HAS_PINNED_SDK = (
    importlib.util.find_spec("pydantic_ai") is not None
    and importlib.util.find_spec("openai") is not None
    and importlib.util.find_spec("httpx2") is not None
)

if os.environ.get("ATG_TEST_REQUIRE_PINNED_SDK") == "1" and not HAS_PINNED_SDK:
    raise RuntimeError("The generation image must contain the pinned Pydantic SDK and its transports")


@unittest.skipUnless(HAS_PINNED_SDK, "Pydantic AI optional dependencies are not installed")
class PydanticSDKTests(unittest.TestCase):
    def setUp(self):
        self.assertEqual(importlib.metadata.version("pydantic-ai-slim"), "2.68.0")

    def test_pinned_sdk_completes_analyze_plan_and_code_through_mock_transport(self):
        import httpx2
        import openai

        real_client = openai.AsyncOpenAI
        outputs = {
            "code": output_for("code"),
            "analyze": {
                "outcome": "actionable",
                "finding": {"id": "initial-balance", "behavior": "Read balance on a new account.",
                            "behavior_fact_refs": [1], "expected_behavior": "Assert zero",
                            "expected_behavior_basis": "attributable", "expected_fact_refs": [1]},
                "summary": "The supplied balance method returns zero.",
                "limitations": [],
                "facts": [{"claim": "balance returns zero", "citations": [{
                    "path": "src/main/java/example/Account.java", "start_line": 2, "end_line": 2
                }]}],
                "gaps": [],
            },
            "plan": {
                "summary": "Test the zero-balance behavior.",
                "limitations": [],
                "scenarios": [{
                    "name": "zero balance",
                    "source_paths": ["src/main/java/example/Account.java"],
                    "test_path": "src/test/java/example/AccountTest.java",
                    "behavior": "Initial account balance is zero.",
                    "oracle": "Assert the returned balance is zero.",
                    "test_ids": ["example.AccountTest#zero"],
                    "target_symbols": ["example.Account#balance"],
                    "expected_outcomes": {"base": "fail", "candidate": "pass"},
                }, {
                    "name": "legacy balance scenario",
                    "source_paths": ["src/main/java/example/Account.java"],
                    "test_path": "src/test/java/example/LegacyAccountTest.java",
                    "behavior": "Initial account balance is zero.",
                    "oracle": "Assert the returned balance is zero.",
                }],
            },
        }

        for phase, mode in (("code", "differential"), ("plan", "differential"),
                            ("analyze", "single_revision"), ("analyze", "differential"), ("analyze", None)):
            with self.subTest(phase=phase, mode=mode):
                output = deepcopy(outputs[phase])
                if phase == "analyze" and mode != "single_revision":
                    del output["finding"]
                    if mode is None:
                        del output["outcome"]
                requests = []
                citation_override = "F1"

                def respond(request):
                    payload = json.loads(request.content)
                    requests.append((request.url.path, payload))
                    tool_name = payload["tools"][0]["function"]["name"]
                    model_output = deepcopy(output)
                    if phase == "analyze" and mode is not None:
                        citation = model_output["facts"][0]["citations"][0]
                        del citation["path"]
                        citation["file_id"] = citation_override
                    response_output = {"status": "completed", "output": model_output, "diagnostic": ""}
                    return httpx2.Response(200, json={
                        "id": "chatcmpl-offline", "object": "chat.completion", "created": 1,
                        "model": payload["model"], "choices": [{
                            "index": 0,
                            "message": {"role": "assistant", "content": None, "tool_calls": [{
                                "id": "call-offline", "type": "function", "function": {
                                    "name": tool_name, "arguments": json.dumps(response_output)
                                }
                            }]},
                            "finish_reason": "tool_calls",
                        }],
                        "usage": {"prompt_tokens": 100, "completion_tokens": 40, "total_tokens": 140},
                    })

                class OfflineOpenAI(real_client):
                    def __init__(self, *args, **kwargs):
                        kwargs["http_client"] = httpx2.AsyncClient(transport=httpx2.MockTransport(respond))
                        super().__init__(*args, **kwargs)

                task = task_for(phase)
                if mode is not None:
                    task["source"]["comparison_mode"] = mode
                if phase == "analyze":
                    if mode == "single_revision":
                        task["source"]["finding_binding"] = True
                    task["model"].update(service_tier="flex", reasoning_effort="none")
                with patch("openai.AsyncOpenAI", OfflineOpenAI):
                    result = PydanticAIHarness().run(
                        task, "synthetic-only", adapter=JAVA_JUNIT_V1, allow_model_calls=True
                    )

                self.assertEqual(result.status, "completed")
                self.assertEqual(json.loads(result.output), output)
                self.assertEqual(result.usage, {"input_tokens": 100, "output_tokens": 40, "requests": 1})
                self.assertEqual(len(requests), 1)
                path, payload = requests[0]
                self.assertEqual(path, "/v1/chat/completions")
                self.assertEqual(payload["model"], "fixture")
                self.assertEqual(payload["max_completion_tokens"], 4096)
                if phase == "analyze":
                    self.assertEqual(payload["service_tier"], "flex")
                    self.assertEqual(payload["reasoning_effort"], "none")
                    self.assertIn("without assuming a target", json.dumps(payload["messages"]))
                    self.assertEqual("Each source line starts" in json.dumps(payload["messages"]), mode is not None)
                    schema = json.dumps(payload["tools"][0]["function"]["parameters"])
                    self.assertIn('"maxItems": 8', schema)
                    self.assertIn('"maxItems": 4', schema)
                    self.assertIn('"maxLength": 384', schema)
                    self.assertIn('"maxLength": 1024', schema)
                elif phase == "code":
                    schema = json.dumps(payload["tools"][0]["function"]["parameters"])
                    self.assertIn('"maxItems": 2', schema)
                    self.assertIn('"maxItems": 8', schema)
                    self.assertIn('"maxItems": 16', schema)
                    self.assertIn('"maxLength": 4096', schema)
                    self.assertIn('"maxLength": 240', schema)
                    self.assertIn('"maxLength": 1024', schema)
                else:
                    self.assertNotIn("service_tier", payload)
                    self.assertNotIn("reasoning_effort", payload)
                self.assertEqual(len(payload["tools"]), 1)
                self.assertIn("Only the provided output-submission tool", json.dumps(payload["messages"]))
                if phase == "analyze" and mode == "single_revision":
                    requests.clear()
                    citation_override = "F999"
                    with patch("openai.AsyncOpenAI", OfflineOpenAI), self.assertRaisesRegex(HarnessFailure, "^schema_validation$"):
                        PydanticAIHarness().run(task, "synthetic-only", adapter=JAVA_JUNIT_V1, allow_model_calls=True)
                    self.assertEqual(len(requests), 1)

                    citation_override = "F1"
                    output.update(finding=None, limitations=["Expected behavior is not established."])
                    for outcome in ("needs_evidence", "actionable"):
                        with self.subTest(null_finding_outcome=outcome):
                            output["outcome"] = outcome
                            with patch("openai.AsyncOpenAI", OfflineOpenAI):
                                result = run_task(encode(task), credential="synthetic-only", allow_model_calls=True)
                            if outcome == "actionable":
                                self.assertEqual(result["status"], "inconclusive")
                                self.assertEqual(result["diagnostic"], "missing_analysis_finding")
                            else:
                                self.assertEqual(result["status"], "completed")
                                self.assertEqual(result["output"]["outcome"], outcome)
                                self.assertNotIn("finding", result["output"])

    def test_gateway_retry_respects_request_budget_and_status(self):
        import httpx2
        import openai

        real_client = openai.AsyncOpenAI
        for gateway, budget, second, expected_calls in (
            (502, 2, 200, 2), (504, 2, 200, 2), (504, 2, 504, 2),
            (504, 1, 200, 1), (503, 2, 200, 1), (429, 2, 200, 1),
        ):
            with self.subTest(gateway=gateway, budget=budget, second=second):
                seen = []

                def respond(request):
                    payload = json.loads(request.content)
                    seen.append(payload)
                    status = gateway if len(seen) == 1 else second
                    if status != 200:
                        return httpx2.Response(status, headers={"traceparent": f"trace-fixture-{len(seen)}", "Retry-After": "2"},
                                               json={"error": {"message": "synthetic gateway error", "code": "flex_unavailable" if status == 429 else "private-error-code"}})
                    answer = {"status": "completed", "output": output_for("analyze")}
                    return httpx2.Response(200, json={
                        "id": "fixture", "object": "chat.completion", "created": 1, "model": payload["model"], "service_tier": "flex",
                        "choices": [{"index": 0, "finish_reason": "tool_calls", "message": {
                            "role": "assistant", "content": None, "tool_calls": [{"id": "call-fixture", "type": "function",
                            "function": {"name": payload["tools"][0]["function"]["name"], "arguments": json.dumps(answer)}}],
                        }}], "usage": {"prompt_tokens": 100, "completion_tokens": 40, "total_tokens": 140},
                    })

                def offline_client(*args, **kwargs):
                    kwargs["http_client"]._transport_for_url = lambda _: httpx2.MockTransport(respond)
                    return real_client(*args, **kwargs)

                task = task_for()
                task["limits"]["max_requests"] = budget

                with patch("openai.AsyncOpenAI", offline_client):
                    result = run_task(encode(task), allow_model_calls=True, credential="synthetic-only")
                if second == 200 and expected_calls == 2:
                    self.assertEqual(result["status"], "completed")
                    self.assertEqual(result["usage"]["requests"], 2)
                    self.assertEqual(seen[0], seen[1])
                else:
                    self.assertEqual(result["status"], "failed")
                    self.assertIn(f":http_{gateway};", result["diagnostic"])
                self.assertEqual(len(seen), expected_calls)
                records = result["provider_requests"]
                self.assertEqual([record["http_status"] for record in records], [gateway, second][:expected_calls])
                self.assertEqual(records[0]["request_id"], "trace-fixture-1")
                self.assertEqual(records[0]["request_id_header"], "traceparent")
                self.assertEqual(records[0]["retry_after_seconds"], 2)
                self.assertEqual(records[0].get("provider_error_code"), "flex_unavailable" if gateway == 429 else None)
                if result["status"] == "completed":
                    self.assertEqual(records[-1]["returned_service_tier"], "flex")
                self.assertGreater(records[0]["request_bytes"], 0)
                self.assertGreaterEqual(records[0]["elapsed_ms"], 0)
                self.assertNotIn("synthetic gateway error", encode(result).decode())
                self.assertNotIn("private-error-code", encode(result).decode())

    def test_provider_observation_records_timeout_without_replaying_or_leaking(self):
        import httpx2
        import openai

        real_client = openai.AsyncOpenAI
        calls = []

        def respond(request):
            calls.append(request)
            raise httpx2.ReadTimeout("synthetic-private-error", request=request)

        def offline_client(*args, **kwargs):
            kwargs["http_client"]._transport_for_url = lambda _: httpx2.MockTransport(respond)
            return real_client(*args, **kwargs)

        task = task_for()
        task["limits"]["max_requests"] = 2
        with patch("openai.AsyncOpenAI", offline_client):
            result = run_task(encode(task), allow_model_calls=True, credential="synthetic-only")
        self.assertEqual(len(calls), 1)
        (observation,) = result["provider_requests"]
        self.assertEqual(observation["outcome"], "transport_timeout")
        self.assertNotIn("http_status", observation)
        self.assertNotIn("synthetic-private-error", encode(result).decode())

    def test_code_failure_categories_through_one_mock_sdk_request_never_disclose_raw_data(self):
        import httpx2
        import openai

        real_client = openai.AsyncOpenAI
        secret = "synthetic-key"
        sensitive = "raw-provider-text hidden-CoT " + secret
        valid = {"status": "completed", "output": output_for("code"), "diagnostic": ""}
        cases = (
            ("schema_validation", json.dumps({**valid, "status": sensitive}), "tool_calls", None, None),
            ("invalid_json", '{"' + sensitive, "tool_calls", None, None),
            ("no_output", None, "stop", None, None),
            ("no_output", None, "stop", sensitive, None),
            ("incomplete_tool_call", '{"' + sensitive, "length", None, None),
            ("output_token_limit", None, "length", sensitive, None),
            ("content_filter", None, "content_filter", sensitive, None),
            ("unknown_tool", json.dumps(valid), "tool_calls", None, sensitive),
        )
        for category, arguments, finish, thinking, name in cases:
            with self.subTest(category=category, thinking=thinking is not None):
                requests = []

                def respond(request):
                    payload = json.loads(request.content)
                    requests.append(payload)
                    message = {"role": "assistant", "content": None}
                    if arguments is not None:
                        message["tool_calls"] = [{"id": "offline", "type": "function", "function": {
                            "name": name or payload["tools"][0]["function"]["name"], "arguments": arguments,
                        }}]
                    if thinking is not None:
                        message["reasoning_content"] = thinking
                    print(sensitive)
                    logging.error("%s", sensitive)
                    return httpx2.Response(200, headers={"x-request-id": secret}, json={
                        "id": "offline", "object": "chat.completion", "created": 1, "model": "fixture",
                        "choices": [{"index": 0, "message": message, "finish_reason": finish}],
                        "usage": {"prompt_tokens": 100, "completion_tokens": 40, "total_tokens": 140},
                    })

                class OfflineOpenAI(real_client):
                    def __init__(self, *args, **kwargs):
                        kwargs["http_client"]._transport_for_url = lambda _: httpx2.MockTransport(respond)
                        super().__init__(*args, **kwargs)

                stdout, stderr = io.StringIO(), io.StringIO()
                with patch("openai.AsyncOpenAI", OfflineOpenAI), patch("sys.stdout", stdout), patch("sys.stderr", stderr):
                    result = run_task(encode(task_for("code")), allow_model_calls=True, credential=secret)
                self.assertEqual((result["status"], result["retryable"], result["output"], result["diagnostic_details"]),
                                 ("failed", False, {}, {}))
                self.assertEqual(result["diagnostic"], f"harness_failed:{category}; live_integration_not_verified")
                self.assertEqual(len(requests), 1)
                self.assertEqual(result["provider_requests"][0]["http_status"], 200)
                self.assertNotIn("request_id", result["provider_requests"][0])
                self.assertEqual(requests[0]["max_completion_tokens"], 4096)
                self.assertEqual((stdout.getvalue(), stderr.getvalue()), ("", ""))
                for forbidden in (secret, "raw-provider-text", "hidden-CoT", "input_value", "msg", "ctx", "loc"):
                    self.assertNotIn(forbidden, encode(result).decode())

    def test_typed_errors_and_bounded_cyclic_chains_do_not_use_exception_text(self):
        import httpx2
        from openai import APIResponseValidationError
        from pydantic import BaseModel, ValidationError
        from pydantic_ai import Agent
        from pydantic_ai.exceptions import UnexpectedModelBehavior

        sensitive = "synthetic-key raw-provider-text hidden-CoT"

        class Output(BaseModel):
            count: int

        try:
            Output.model_validate({sensitive: sensitive})
        except ValidationError as error:
            validation = error
        provider = APIResponseValidationError(
            response=httpx2.Response(200, request=httpx2.Request("POST", "https://model.example.invalid")),
            body={sensitive: sensitive},
        )
        provider.__cause__ = validation
        cyclic = UnexpectedModelBehavior(sensitive, body=sensitive)
        cyclic.__cause__ = cyclic
        wrapped = UnexpectedModelBehavior(sensitive)
        wrapped.__context__ = RuntimeError(sensitive)
        wrapped.__cause__ = validation
        deep = UnexpectedModelBehavior(sensitive)
        tail = deep
        for _ in range(20):
            tail.__cause__ = RuntimeError(sensitive)
            tail = tail.__cause__
        tail.__cause__ = validation
        for error, category in ((provider, "invalid_provider_response"), (cyclic, "unexpected_model_behavior"),
                                (wrapped, "schema_validation"), (deep, "unexpected_model_behavior")):
            with self.subTest(category=category), patch.object(Agent, "run", side_effect=error) as invoke:
                result = run_task(encode(task_for("code")), allow_model_calls=True, credential="synthetic-key")
            invoke.assert_called_once()
            self.assertEqual((result["status"], result["retryable"], result["diagnostic_details"]), ("failed", False, {}))
            self.assertEqual(result["diagnostic"], f"harness_failed:{category}; live_integration_not_verified")
            for forbidden in ("synthetic-key", "raw-provider-text", "hidden-CoT"):
                self.assertNotIn(forbidden, encode(result).decode())

    def test_unattributed_errors_and_timeout_keep_existing_fallback_semantics(self):
        from pydantic_ai import Agent

        class UnattributedError(ValueError):
            def __str__(self):
                raise AssertionError("exception text must not be inspected")

        for error in (UnattributedError(), KeyError("raw-provider-text"), TypeError("hidden-CoT")):
            with self.subTest(error=type(error).__name__), patch.object(Agent, "run", side_effect=error) as invoke:
                result = run_task(encode(task_for("code")), allow_model_calls=True, credential="synthetic-key")
            invoke.assert_called_once()
            self.assertEqual((result["status"], result["retryable"]), ("failed", False))
            self.assertEqual(result["diagnostic"],
                             f"harness_failed:{type(error).__name__}; live_integration_not_verified")
        with patch.object(Agent, "run", side_effect=TimeoutError("raw-provider-text")) as invoke:
            result = run_task(encode(task_for("code")), allow_model_calls=True, credential="synthetic-key")
        invoke.assert_called_once()
        self.assertEqual((result["status"], result["retryable"], result["diagnostic"]),
                         ("inconclusive", False, "stage_timeout"))
