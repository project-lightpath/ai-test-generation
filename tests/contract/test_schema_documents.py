import json
import pathlib
import copy
import hashlib
import unittest

from jsonschema import Draft202012Validator, RefResolver, ValidationError

from scripts.validate_contracts import load_schema_documents, validator_for


CONTRACTS = pathlib.Path(__file__).parents[2] / "contracts" / "v1"
SCHEMAS = load_schema_documents(CONTRACTS)


def validate_contract_document(document, schema_name):
    validator_for(schema_name, SCHEMAS).validate(document)


def validate_contract_fragment(document, schema_name, location):
    schema = SCHEMAS[schema_name]
    ref = schema["$id"] + "#/" + "/".join(location)
    validator_for(schema_name, SCHEMAS).evolve(schema={"$ref": ref}).validate(document)

EXPECTED = {
    "request",
    "analysis",
    "evidence",
    "objective",
    "plan",
    "checkpoint",
    "feedback",
    "generation",
    "execution",
    "execution-profile",
    "execution-task-spec",
    "execution-task",
    "execution-attempt",
    "execution-result",
    "execution-pair-request",
    "execution-cancel-request",
    "execution-task-view",
    "execution-pair-view",
    "execution-error",
    "provider-observation",
    "quality",
    "quality-evaluation-request",
    "provenance",
    "preflight",
    "platform-readiness",
    "run-admission",
    "run-terminal",
    "compatibility",
    "signed-differential",
    "run-state",
    "run-event",
}
STAGE_PROTOCOLS = {"generation-stage-task", "generation-stage-result"}


class ContractSchemaTests(unittest.TestCase):
    def test_version_one_contains_all_ticket_contracts(self):
        actual = {path.stem.removesuffix(".schema") for path in CONTRACTS.glob("*.schema.json")}
        self.assertEqual(actual, EXPECTED | STAGE_PROTOCOLS | {"common"})

    def test_generation_stage_protocol_has_its_explicit_wire_version(self):
        for name in STAGE_PROTOCOLS:
            with self.subTest(name=name):
                schema = json.loads((CONTRACTS / f"{name}.schema.json").read_text())
                self.assertEqual(schema["properties"]["schema_version"], {"const": "1"})
                self.assertIn("schema_version", schema["required"])
                self.assertFalse(schema["additionalProperties"])
                Draft202012Validator.check_schema(schema)

    def test_generation_stage_fixture_binds_exact_task_serialization(self):
        raw = (CONTRACTS.parent / "examples/generation-stage-task.json").read_bytes()
        result = self._load("examples", "generation-stage-result.json")
        self.assertEqual(result["request_digest"], "sha256:" + hashlib.sha256(raw).hexdigest())

    def test_generation_stage_task_schema_rejects_unbounded_or_credential_fields(self):
        original = self._load("examples", "generation-stage-task.json")
        validator = self._validator("generation-stage-task")
        for name, value in (("schema_version", "2"), ("attempt", 0), ("api_key", "synthetic-only"),
                            ("profile_digest", "wrong")):
            with self.subTest(name=name), self.assertRaises(ValidationError):
                validator.validate({**original, name: value})
        for source in ({**original["source"], "files": []},
                       {**original["source"], "files": original["source"]["files"] * 65},
                       {**original["source"], "repository_url": "https://user:secret@git.example.invalid/repo"}):
            with self.subTest(source_keys=list(source)), self.assertRaises(ValidationError):
                validator.validate({**original, "source": source})
        for name in original["limits"]:
            with self.subTest(limit=name), self.assertRaises(ValidationError):
                validator.validate({**original, "limits": {**original["limits"], name: 0}})

    def test_generation_stage_model_settings_are_optional_and_harness_bound(self):
        for schema in sorted(STAGE_PROTOCOLS):
            original = self._load("examples", f"{schema}.json")
            validator = self._validator(schema)
            validator.validate({**original, "harness": "aider"})
            for settings in ({"service_tier": "flex"}, {"reasoning_effort": "none"},
                             {"service_tier": "flex", "reasoning_effort": "none"}):
                with self.subTest(schema=schema, settings=settings):
                    document = {**original, "model": {**original["model"], **settings}}
                    validator.validate(document)
                    with self.assertRaises(ValidationError):
                        validator.validate({**document, "harness": "aider"})
            for field, value in (("service_tier", "default"), ("service_tier", None),
                                 ("reasoning_effort", "low"), ("reasoning_effort", "")):
                with self.subTest(schema=schema, field=field, value=value), self.assertRaises(ValidationError):
                    validator.validate({**original, "model": {**original["model"], field: value}})

    def test_generation_stage_result_validates_bounded_provider_requests(self):
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        base = {"started_at": "2026-12-08T12:34:56.789+00:00", "elapsed_ms": 0, "request_bytes": 2147483647}
        transport = [{**base, "outcome": outcome} for outcome in ("no_response", "transport_timeout", "connect_error")]
        success = {**base, "outcome": "http_response", "http_status": 200, "returned_service_tier": "flex"}
        throttled = {**base, "outcome": "http_response", "http_status": 429, "request_id": "req_fixture:1",
                     "request_id_header": "x-request-id", "provider_error_code": "flex_unavailable",
                     "retry_after_seconds": 86400}
        for observations in ([], [success, throttled, *transport], [success] * 8):
            with self.subTest(count=len(observations)):
                validator.validate({**original, "provider_requests": observations})
        validator.validate({**original, "status": "inconclusive", "output": {}, "provider_requests": [throttled]})
        for observations in (None, success, [success] * 9):
            with self.subTest(observations=observations), self.assertRaises(ValidationError):
                validator.validate({**original, "provider_requests": observations})

    def test_generation_stage_result_rejects_invalid_provider_request_metadata(self):
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        base = {"started_at": "2026-12-08T12:34:56.789+00:00", "elapsed_ms": 0, "request_bytes": 10}
        http = {**base, "outcome": "http_response", "http_status": 429, "request_id": "req_fixture"}
        transport = {**base, "outcome": "transport_timeout"}
        for field, value in (
            ("started_at", "2026-12-08T12:34:56.789+01:00"), ("started_at", base["started_at"] + "\n"),
            ("elapsed_ms", -1), ("elapsed_ms", 2147483648), ("request_bytes", 2147483648),
            ("outcome", "unknown"), ("http_status", 99), ("http_status", 600), ("request_id", "req_fixture\n"),
            ("request_id", "x" * 129), ("request_id_header", "authorization"),
            ("provider_error_code", "raw_provider_error"), ("retry_after_seconds", 86401),
            ("returned_service_tier", "unknown"), ("response_body", "not retained"),
        ):
            with self.subTest(field=field, value=value), self.assertRaises(ValidationError):
                validator.validate({**original, "provider_requests": [{**http, field: value}]})
        for missing in (*base, "outcome", "http_status"):
            with self.subTest(missing=missing), self.assertRaises(ValidationError):
                validator.validate({**original, "provider_requests": [{k: v for k, v in http.items() if k != missing}]})
        for observation in (
            {**base, "outcome": "http_response", "http_status": 429, "request_id_header": "x-request-id"},
            {**http, "http_status": 200, "provider_error_code": "flex_unavailable"},
            {**transport, "http_status": 429},
            {**transport, "request_id": "req_fixture"},
            {**transport, "retry_after_seconds": 0},
        ):
            with self.subTest(observation=observation), self.assertRaises(ValidationError):
                validator.validate({**original, "provider_requests": [observation]})

    def test_generation_stage_result_schema_enforces_phase_shapes_and_nonpass_outcomes(self):
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        for status in ("blocked", "inconclusive", "failed"):
            document = {**original, "status": status, "output": {}}
            validator.validate(document)
            validate_contract_document(document, "generation-stage-result")
            with self.subTest(status=status), self.assertRaises(ValidationError):
                validator.validate({**document, "output": original["output"]})
        for phase, output in (
            ("analyze", {**original["output"], "approved": True}),
            ("plan", {"summary": "Empty", "scenarios": [], "limitations": []}),
            ("code", {"summary": "Empty", "files": [], "suggested_test_ids": [], "limitations": []}),
            ("code", {"summary": "Wrong path", "files": [{"path": "pom.xml", "content": "data"}],
                      "suggested_test_ids": [], "limitations": []}),
        ):
            with self.subTest(phase=phase, output=output), self.assertRaises(ValidationError):
                validator.validate({**original, "phase": phase, "output": output})

    def test_generation_stage_result_schema_validates_explicit_plan_quality_mapping(self):
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        scenario = {"name": "initial balance", "source_paths": ["src/main/java/example/Account.java"],
                    "test_path": "src/test/java/example/AccountTest.java", "behavior": "Initial balance",
                    "oracle": "Assert zero"}
        ids = ["example.AccountTest#zero", "example.AccountTest#empty"]
        symbols = ["example.Account#balance"]
        mapped = {"test_ids": ids, "target_symbols": symbols,
                  "expected_outcomes": {"base": "fail", "candidate": "pass"}}

        def document(fields):
            return {**original, "phase": "plan", "output": {"summary": "Test initial balance",
                    "limitations": [], "scenarios": [{**scenario, **fields}]}}

        for fields in ({}, {"expected_outcomes": {"base": "any"}}, mapped):
            validator.validate(document(fields))
        for fields in ({"test_ids": ids}, {"target_symbols": symbols},
                       {**mapped, "expected_outcomes": {"candidate": "pass"}},
                       {**mapped, "test_ids": []}, {**mapped, "target_symbols": None},
                       {**mapped, "test_ids": ids * 2}, {**mapped, "target_symbols": symbols * 2},
                       {**mapped, "test_ids": ["AccountTest#zero"]},
                       {**mapped, "target_symbols": ["example.Account#balance\n"]},
                       {**mapped, "target_symbols": ["Account#balance"]},
                       {**mapped, "target_symbols": ["example.Account#balance()"]},
                       {**mapped, "test_ids": [f"example.AccountTest#test{i}" for i in range(129)]},
                       {**mapped, "target_symbols": ["example.Account#" + "a" * 513]}):
            with self.subTest(fields=fields), self.assertRaises(ValidationError):
                validator.validate(document(fields))

    def test_generation_plan_levels_paths_and_test_identity_boundaries(self):
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        for level in (None, "unit", "integration", "functional", "end_to_end"):
            for path in ("src/test/java/example/AccountTest.java", "src/test/java/example/AccountIT.java",
                         "tests/api/check.yaml", "../outside", "tests/../outside", "/tmp/OutsideTest.java"):
                scenario = {"name": "balance", "source_paths": ["pom.xml"], "test_path": path,
                            "behavior": "balance", "oracle": "assert zero",
                            "test_ids": ["example.Account2Test#test1"], "target_symbols": ["example.Account#balance"],
                            "expected_outcomes": {"base": "fail", "candidate": "pass"}}
                if level is not None:
                    scenario["test_level"] = level
                document = {**original, "phase": "plan", "output": {"summary": "plan", "limitations": [], "scenarios": [scenario]}}
                valid = path == "src/test/java/example/AccountTest.java" or level in (
                    "integration", "functional", "end_to_end") and path in ("src/test/java/example/AccountIT.java", "tests/api/check.yaml")
                with self.subTest(level=level, path=path):
                    self.assertEqual(validator.is_valid(document), valid)
        code = {"summary": "code", "limitations": [],
                "files": [{"path": "src/test/java/example/AccountTest.java", "content": "class AccountTest {}\n"}]}
        for identity, valid in (("example.Account2Test#test1", True), ("AccountTest#test1", False),
                                ("example.AccountTest#1test", False), ("example.Account$Test#test1", False),
                                ("example..AccountTest#test1", False), ("example.AccountTest#test1\n", False)):
            with self.subTest(identity=identity):
                self.assertEqual(validator.is_valid({**original, "phase": "code", "output": {
                    **code, "suggested_test_ids": [identity]}}), valid)

    def test_stage_code_file_bound_matches_canonical_generation(self):
        stage = json.loads((CONTRACTS / "generation-stage-result.schema.json").read_text())
        generation = json.loads((CONTRACTS / "generation.schema.json").read_text())
        self.assertEqual(stage["$defs"]["code"]["properties"]["files"]["maxItems"],
                         generation["properties"]["changed_files"]["maxItems"])
        original = self._load("examples", "generation-stage-result.json")
        validator = self._validator("generation-stage-result")
        for count in (0, 1, 10, 11, 32, 33):
            output = {"summary": "code", "limitations": [], "suggested_test_ids": [],
                      "files": [{"path": f"src/test/java/example/Generated{i}Test.java", "content": "class GeneratedTest {}\n"}
                                for i in range(count)]}
            with self.subTest(count=count):
                self.assertEqual(validator.is_valid({**original, "phase": "code", "output": output}), 1 <= count <= 10)

    def test_every_contract_has_discriminator_and_version(self):
        for name in EXPECTED:
            with self.subTest(name=name):
                schema = json.loads((CONTRACTS / f"{name}.schema.json").read_text())
                self.assertEqual(schema["$schema"], "https://json-schema.org/draft/2020-12/schema")
                self.assertEqual(schema["properties"]["version"]["$ref"], "common.schema.json#/$defs/contract_version")
                self.assertIn("contract", schema["required"])
                self.assertIn("version", schema["required"])

    def test_common_outcome_is_explicit_about_non_pass_results(self):
        common = json.loads((CONTRACTS / "common.schema.json").read_text())
        outcome = common["$defs"]["outcome"]["enum"]
        self.assertIn("blocked", outcome)
        self.assertIn("inconclusive", outcome)
        self.assertIn("stated_gap", outcome)
        self.assertIn("not_reached", outcome)

    def test_representative_examples_validate_against_real_schemas(self):
        examples = {
            "request.json": "request",
            "analysis.json": "analysis",
            "evidence.json": "evidence",
            "evidence-quality-plan.json": "evidence",
            "evidence-quality-tests.json": "evidence",
            "evidence-quality-base.json": "evidence",
            "evidence-quality-candidate.json": "evidence",
            "evidence-quality-pair.json": "evidence",
            "objective.json": "objective",
            "plan.json": "plan",
            "feedback.json": "feedback",
            "generation.json": "generation",
            "generation-stage-task.json": "generation-stage-task",
            "generation-stage-result.json": "generation-stage-result",
            "run-state.json": "run-state",
            "run-event-checkpoint.json": "run-event",
            "checkpoint.json": "checkpoint",
            "execution.json": "execution",
            "execution-base.json": "execution",
            "execution-profile-test.json": "execution-profile",
            "execution-task-spec.json": "execution-task-spec",
            "execution-task.json": "execution-task",
            "execution-attempt.json": "execution-attempt",
            "execution-result.json": "execution-result",
            "execution-pair-request.json": "execution-pair-request",
            "execution-cancel-request.json": "execution-cancel-request",
            "execution-task-view.json": "execution-task-view",
            "execution-pair-view.json": "execution-pair-view",
            "execution-error.json": "execution-error",
            "provider-observation.json": "provider-observation",
            "quality.json": "quality",
            "quality-inconclusive-no-plan.json": "quality",
            "quality-evaluation-request.json": "quality-evaluation-request",
            "provenance.json": "provenance",
            "preflight.json": "preflight",
            "platform-readiness.json": "platform-readiness",
            "run-admission.json": "run-admission",
            "run-terminal-blocked.json": "run-terminal",
            "signed-differential.json": "signed-differential",
        }
        for filename, schema_name in examples.items():
            with self.subTest(filename=filename):
                self._validator(schema_name).validate(self._load("examples", filename))
                validate_contract_document(self._load("examples", filename), schema_name)
        self._validator("compatibility").validate(self._load("compatibility", "v1-run-state.json"))

    def test_invalid_event_fixture_is_rejected_by_event_schema(self):
        with self.assertRaises(ValidationError):
            self._validator("run-event").validate(self._load("invalid", "run-event-missing-decision.json"))

    def test_execution_attempt_retry_requires_controller_authorization(self):
        with self.assertRaises(ValidationError):
            self._validator("execution-attempt").validate(
                self._load("invalid", "execution-attempt-retry-without-authorization.json")
            )

    def test_provider_cancelled_observation_requires_confirmed_termination(self):
        with self.assertRaises(ValidationError):
            self._validator("provider-observation").validate(
                self._load("invalid", "provider-observation-cancel-unconfirmed.json")
            )
        observation = self._load("examples", "provider-observation.json")
        observation["status"] = "cancelled"
        observation.pop("termination_confirmed", None)
        with self.assertRaises(ValidationError):
            validate_contract_document(observation, "provider-observation")
        observation["termination_confirmed"] = True
        validate_contract_document(observation, "provider-observation")

    def test_runtime_validator_resolves_and_enforces_sibling_schema_references(self):
        pair = self._load("examples", "execution-pair-view.json")
        validate_contract_document(pair, "execution-pair-view")
        validate_contract_fragment(pair["base_task"], "execution-pair-view", ("properties", "base_task"))
        pair["base_task"]["attempt_count"] = -1
        with self.assertRaises(ValidationError):
            validate_contract_document(pair, "execution-pair-view")
        with self.assertRaises(ValidationError):
            validate_contract_fragment(pair["base_task"], "execution-pair-view", ("properties", "base_task"))

    def test_execution_profile_requires_pinned_image_and_bounded_commands(self):
        validator = self._validator("execution-profile")
        profile = self._load("examples", "execution-profile-test.json")
        profile["worker_image"].pop("digest")
        with self.assertRaises(ValidationError):
            validator.validate(profile)

        profile = self._load("examples", "execution-profile-test.json")
        profile["commands"][0]["working_directory"] = "../outside"
        with self.assertRaises(ValidationError):
            validator.validate(profile)

    def test_task_spec_retry_policy_cannot_retry_assertion_failures(self):
        task_spec = self._load("examples", "execution-task-spec.json")
        task_spec["retry_policy"]["retryable_failures"].append("test_assertion_failed")
        with self.assertRaises(ValidationError):
            self._validator("execution-task-spec").validate(task_spec)

    def test_task_spec_requires_materialized_tests_artifact(self):
        task_spec = self._load("examples", "execution-task-spec.json")
        task_spec["generation"]["tests"]["media_type"] = "application/java-archive"
        with self.assertRaises(ValidationError):
            self._validator("execution-task-spec").validate(task_spec)

    def test_execution_task_completion_is_not_a_test_pass_status(self):
        task = self._load("examples", "execution-task.json")
        task["status"] = "passed"
        with self.assertRaises(ValidationError):
            self._validator("execution-task").validate(task)

        task = self._load("examples", "execution-task.json")
        task["status"] = "completed"
        task.pop("execution_result", None)
        with self.assertRaises(ValidationError):
            self._validator("execution-task").validate(task)

    def test_execution_result_completion_requires_confirmed_cleanup(self):
        result = self._load("examples", "execution-result.json")
        result["cleanup"]["termination_confirmed"] = False
        with self.assertRaises(ValidationError):
            self._validator("execution-result").validate(result)

    def test_execution_result_does_not_claim_test_pass(self):
        result = self._load("examples", "execution-result.json")
        result["status"] = "passed"
        with self.assertRaises(ValidationError):
            self._validator("execution-result").validate(result)

    def test_execution_result_provisional_state_waits_for_cleanup(self):
        result = self._load("examples", "execution-result.json")
        result["status"] = "provisional"
        result.pop("finalized_at")
        result["cleanup"] = {"status": "pending", "termination_confirmed": False}
        self._validator("execution-result").validate(result)
        result["cleanup"]["status"] = "succeeded"
        with self.assertRaises(ValidationError):
            self._validator("execution-result").validate(result)

    def test_generation_schema_rejects_path_traversal(self):
        validator = self._validator("generation")
        traversal = self._load("invalid", "generation-path-traversal.json")
        safe = copy.deepcopy(traversal)
        safe_path = "tests/GeneratedTest.java"
        safe["changed_files"] = [safe_path]
        safe["attempts"][0]["changed_files"] = [safe_path]
        validator.validate(safe)

        path_errors = [
            error for error in validator.iter_errors(traversal)
            if list(error.absolute_path) == ["changed_files", 0]
            and error.validator == "pattern"
        ]
        self.assertTrue(path_errors, "traversal fixture must fail the generated-path pattern")

    def test_generation_schema_enforces_event_safe_generation_id_length(self):
        validator = self._validator("generation")
        generation = self._load("examples", "generation.json")
        generation["generation_id"] = "g" * 233
        errors = [
            error for error in validator.iter_errors(generation)
            if list(error.absolute_path) == ["generation_id"]
        ]
        self.assertTrue(errors, "generation IDs must leave room for terminal event suffixes")

    def test_analysis_gate_events_require_reasons(self):
        event = self._load("examples", "run-event-checkpoint.json")
        for event_type in ("analysis_blocked", "analysis_inconclusive"):
            with self.subTest(event_type=event_type):
                document = {
                    "contract": "atg.run_event",
                    "version": "1.0",
                    "event_id": f"event-{event_type}",
                    "run_id": event["run_id"],
                    "event_type": event_type,
                    "expected_revision": 2,
                    "occurred_at": event["occurred_at"],
                }
                with self.assertRaises(ValidationError):
                    self._validator("run-event").validate(document)
                document["reason"] = "analysis evidence gap"
                self._validator("run-event").validate(document)

                document["reason"] = ""
                with self.assertRaises(ValidationError):
                    self._validator("run-event").validate(document)

    def test_unsupported_positive_differential_is_rejected(self):
        with self.assertRaises(ValidationError):
            self._validator("signed-differential").validate(
                self._load("invalid", "signed-differential-no-supporting-comparison.json")
            )

    def test_signed_differential_requires_signature(self):
        differential = self._load("examples", "signed-differential.json")
        del differential["signature"]
        with self.assertRaises(ValidationError):
            self._validator("signed-differential").validate(differential)

    def test_preflight_cannot_admit_with_failed_required_check(self):
        with self.assertRaises(ValidationError):
            self._validator("preflight").validate(
                self._load("invalid", "preflight-ready-required-check-failed.json")
            )

    def test_blocked_terminal_requires_a_failed_required_check(self):
        terminal = self._load("examples", "run-terminal-blocked.json")
        for checks in (None, [], [{"name": "optional", "required_check": False, "status": "fail"}]):
            with self.subTest(checks=checks):
                document = copy.deepcopy(terminal)
                if checks is None:
                    document.pop("checks")
                else:
                    document["checks"] = checks
                with self.assertRaises(ValidationError):
                    self._validator("run-terminal").validate(document)

    def test_blocked_admission_and_readiness_require_a_failed_required_check(self):
        admission = self._load("examples", "run-admission.json")
        admission["checks"] = [{"name": "passing", "required_check": True, "status": "pass"}]
        with self.assertRaises(ValidationError):
            self._validator("run-admission").validate(admission)

        readiness = self._load("examples", "platform-readiness.json")
        readiness["status"] = "blocked"
        for check in readiness["checks"]:
            check["status"] = "pass"
        with self.assertRaises(ValidationError):
            self._validator("platform-readiness").validate(readiness)

    def test_not_evaluable_rejected_preflight_cannot_bypass_blocked_state(self):
        with self.assertRaises(ValidationError):
            self._validator("preflight").validate(
                self._load("invalid", "preflight-not-evaluable-rejected-required-check-failed.json")
            )

    def test_each_preflight_discriminator_is_checked_independently(self):
        base = self._load("examples", "preflight.json")
        for status in ("fail", "not_run"):
            with self.subTest(discriminator="readiness", status=status):
                document = copy.deepcopy(base)
                document["checks"][0]["status"] = status
                document["readiness"] = "ready"
                document["admission"] = "blocked"
                with self.assertRaises(ValidationError):
                    self._validator("preflight").validate(document)
            with self.subTest(discriminator="admission", status=status):
                document = copy.deepcopy(base)
                document["checks"][0]["status"] = status
                document["readiness"] = "blocked"
                document["admission"] = "admitted"
                with self.assertRaises(ValidationError):
                    self._validator("preflight").validate(document)

    def test_checkpoint_state_and_decision_must_agree(self):
        checkpoint = self._load("examples", "checkpoint.json")
        checkpoint["decision"]["value"] = "rejected"
        with self.assertRaises(ValidationError):
            self._validator("checkpoint").validate(checkpoint)

    def test_analysis_review_checkpoint_requires_reviewed_artifact(self):
        checkpoint = self._load("examples", "checkpoint.json")
        checkpoint["kind"] = "analysis_review"
        checkpoint.pop("reviewed_artifact")
        with self.assertRaises(ValidationError):
            self._validator("checkpoint").validate(checkpoint)

    def test_positive_quality_outcome_requires_a_passing_check(self):
        quality = self._load("examples", "quality.json")
        quality["checks"][0]["status"] = "inconclusive"
        with self.assertRaises(ValidationError):
            self._validator("quality").validate(quality)

    def test_plan_coverage_accepts_java_test_identifiers_with_dollar_and_underscore(self):
        plan = self._load("examples", "plan.json")
        coverage = plan["coverage_matrix"][0]
        validator = self._validator("plan")
        for test_id in ("pkg.Cash$Test#test", "_Test#test", "$Test#test", "/Test#test", "Test#an invalid name"):
            with self.subTest(test_id=test_id):
                coverage["test_ids"] = [test_id]
                coverage["expected_outcomes"][0]["test_id"] = test_id
                if test_id.startswith("/") or " " in test_id:
                    self.assertEqual(
                        {tuple(error.absolute_path) for error in validator.iter_errors(plan)},
                        {("coverage_matrix", 0, "test_ids", 0), ("coverage_matrix", 0, "expected_outcomes", 0, "test_id")},
                    )
                else:
                    validator.validate(plan)

    def test_non_success_quality_may_have_sparse_input_references(self):
        validator = self._validator("quality")
        inconclusive = self._load("examples", "quality-inconclusive-no-plan.json")
        inconclusive["input_refs"] = []
        validator.validate(inconclusive)
        validate_contract_document(inconclusive, "quality")

        positive = self._load("examples", "quality.json")
        positive["input_refs"] = []
        with self.assertRaises(ValidationError):
            validator.validate(positive)

    def test_quality_gate_result_requires_the_complete_mode_specific_check_set(self):
        quality = self._load("examples", "quality.json")
        quality["checks"] = [check for check in quality["checks"] if check["name"] != "execution-manifest"]
        with self.assertRaises(ValidationError):
            self._validator("quality").validate(quality)

        quality = self._load("examples", "quality.json")
        quality["checks"] = [check for check in quality["checks"] if check["name"] != "differential-oracle"]
        with self.assertRaises(ValidationError):
            self._validator("quality").validate(quality)

        quality = self._load("examples", "quality.json")
        quality["outcome"] = "reproduced"
        with self.assertRaises(ValidationError):
            self._validator("quality").validate(quality)

    def test_invalid_timestamp_is_rejected_when_format_checking_is_enabled(self):
        request = self._load("examples", "request.json")
        request["submitted_at"] = "2026-99-99T99:99:99Z"
        with self.assertRaises(ValidationError):
            self._validator("request").validate(request)

    def test_analyze_mode_may_discover_objectives_but_full_mode_requires_them(self):
        request = self._load("examples", "request.json")
        request["mode"] = "analyze"
        request.pop("objective_ids")
        self._validator("request").validate(request)

        request["objective_ids"] = []
        self._validator("request").validate(request)

        request["mode"] = "full"
        with self.assertRaises(ValidationError):
            self._validator("request").validate(request)

    def test_all_non_common_schemas_are_self_consistent(self):
        for name in EXPECTED:
            with self.subTest(name=name):
                schema = json.loads((CONTRACTS / f"{name}.schema.json").read_text())
                Draft202012Validator.check_schema(schema)

    def test_every_schema_reference_resolves(self):
        schemas = [(path, json.loads(path.read_text())) for path in sorted(CONTRACTS.glob("*.schema.json"))]
        store = {schema["$id"]: schema for _, schema in schemas}
        for path, schema in schemas:
            with self.subTest(schema=path.name):
                resolver = RefResolver.from_schema(schema, store=store)
                for reference in _references(schema):
                    resolver.resolve(reference)

    @staticmethod
    def _load(directory, filename):
        path = pathlib.Path(__file__).parents[2] / "contracts" / directory / filename
        return json.loads(path.read_text())

    @staticmethod
    def _validator(name):
        return validator_for(name, SCHEMAS)


def _references(value):
    if isinstance(value, dict):
        if isinstance(value.get("$ref"), str):
            yield value["$ref"]
        for child in value.values():
            yield from _references(child)
    elif isinstance(value, list):
        for child in value:
            yield from _references(child)


if __name__ == "__main__":
    unittest.main()
