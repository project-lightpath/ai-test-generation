"""Java/JUnit output policy for generation stage contract v1."""

from __future__ import annotations

from typing import Literal

from ..protocol import (
    ProtocolError,
    _array,
    _object,
    _path,
    _strings,
    _text,
)

TEST_PATH = r"src/test/java/(?:[A-Za-z_][A-Za-z0-9_]*/)*[A-Za-z_][A-Za-z0-9_]*Test\.java"
TEST_ID = r"[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)+#[A-Za-z_][A-Za-z0-9_]*"
TARGET_SYMBOL = r"[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+#[A-Za-z_$][A-Za-z0-9_$]*"
TEST_LEVELS = ("unit", "integration", "functional", "end_to_end")
MAX_TEST_FILES = 10
EXPECTED_OUTCOMES = ("pass", "fail", "any")
REVIEW_LIMITATION = (
    "Human review required; suggested_test_ids are non-authoritative. "
    "No execution or approval is attested."
)

JAVA_JUNIT_INSTRUCTIONS = (
    "Java/JUnit policy: generate at most 10 new src/test/java/*Test.java files. "
    "Suggested test IDs are non-authoritative and require explicit human review. "
    "Use package.TestClass#methodName identifiers without parentheses, matching the "
    "generated file's package, class, and test method. For explicit Plan quality "
    "mappings, provide both nonempty lists: test_ids (package.TestClass#methodName) "
    "and target_symbols (package.TargetClass#methodName), without duplicates; ground "
    "target symbols in supplied source. Each list may contain up to 128 entries of "
    "up to 512 characters. A test ID may appear in only one scenario. Include both "
    "base and candidate in expected_outcomes for a differential profile, or only base for single_revision; "
    "expectations apply to listed test IDs "
    "and no others. Use concrete pass or fail expectations for quality evidence; any "
    "makes no concrete claim. Omit both mapping lists rather than using null if the "
    "mapping cannot be specified, and preserve the gap. These are proposed mappings, "
    "not approval or observed outcomes. The execution profile is unit-only: implement "
    "only unit scenarios and account for every planned scenario with its planned "
    "test_path or an unimplemented_scenarios entry naming it and giving a bounded reason."
)


class JavaJUnitV1Adapter:
    name = "java-junit-v1"
    instructions = JAVA_JUNIT_INSTRUCTIONS
    review_limitation = REVIEW_LIMITATION

    def build_output_type(self, phase: str, *, config, create_model, finding_id: str = ""):
        if phase == "analyze":
            return None

        expectation = Literal["pass", "fail", "any"]
        outcomes = create_model("ExpectedOutcomes", __config__=config,
                                base=(expectation | None, None), candidate=(expectation | None, None))
        if phase == "plan":
            scenario = create_model(
                "JavaJUnitScenario", __config__=config, name=(str, ...), source_paths=(list[str], ...),
                test_path=(str, ...), behavior=(str, ...), oracle=(str, ...),
                test_level=(Literal["unit", "integration", "functional", "end_to_end"] | None, None),
                test_ids=(list[str] | None, None), target_symbols=(list[str] | None, None),
                expected_outcomes=(outcomes | None, None),
            )
            fields = {"scenarios": (list[scenario], ...)}
            if finding_id:
                # A validated prior finding supplies one permitted value; unbound Plans omit the field.
                fields["finding_id"] = (Literal[finding_id], ...)
        elif phase == "code":
            generated_file = create_model("JavaJUnitGeneratedFile", __config__=config,
                                          path=(str, ...), content=(str, ...))
            unimplemented = create_model("UnimplementedScenario", __config__=config,
                                         name=(str, ...), reason=(str, ...))
            fields = {
                "files": (list[generated_file], ...),
                "suggested_test_ids": (list[str], ...),
                "unimplemented_scenarios": (list[unimplemented], []),
            }
        else:
            raise ValueError("unsupported_generation_phase")
        return create_model("GenerationOutput", __config__=config, summary=(str, ...),
                            limitations=(list[str], ...), **fields)

    def validate_output(self, output: dict, task: dict) -> None:
        phase = task["phase"]
        required = {"summary", "limitations"} | (
            {"scenarios"} if phase == "plan" else {"files", "suggested_test_ids"}
        )
        if phase == "plan" and task["source"].get("finding_binding"):
            required.add("finding_id")
        _object(output, required, {"unimplemented_scenarios"} if phase == "code" else frozenset())
        _text(output["summary"])
        _strings(output["limitations"])
        source = {item["path"]: item["content"] for item in task["source"]["files"]}

        if phase == "plan":
            self._validate_plan(output, task, source)
        elif phase == "code":
            self._validate_code(output, task, source)
        else:
            raise ProtocolError("unsupported_generation_phase")

    @staticmethod
    def _validate_plan(output: dict, task: dict, source: dict[str, str]) -> None:
        finding = None
        if task["source"].get("finding_binding"):
            analysis = task["prior"].get("analysis", {})
            finding = analysis.get("finding")
            if (analysis.get("outcome") != "actionable" or not isinstance(finding, dict)
                    or finding.get("expected_behavior_basis") != "attributable"
                    or not finding.get("id") or output["finding_id"] != finding["id"]):
                raise ProtocolError("plan_finding_binding_mismatch")
        names = set()
        test_paths = set()
        assigned_test_ids = set()
        for scenario in _array(output["scenarios"], minimum=1):
            _object(scenario, {"name", "source_paths", "test_path", "behavior", "oracle"},
                    {"test_level", "test_ids", "target_symbols", "expected_outcomes"})
            for key in ("name", "behavior", "oracle"):
                _text(scenario[key])
            if finding is not None and scenario["oracle"] != finding.get("expected_behavior"):
                raise ProtocolError("plan_finding_oracle_mismatch")
            if scenario["name"] in names:
                raise ProtocolError("duplicate_scenario")
            names.add(scenario["name"])
            level = scenario.get("test_level", "unit")
            if level not in TEST_LEVELS:
                raise ProtocolError("invalid_test_level")
            if level == "unit":
                _test_path(scenario["test_path"])
            else:
                _path(scenario["test_path"])
            # Code accounts for scenarios by test path; two scenarios sharing
            # a path cannot both be implemented or declared as gaps.
            if scenario["test_path"] in test_paths:
                raise ProtocolError("duplicate_test_path")
            test_paths.add(scenario["test_path"])

            mapped = "test_ids" in scenario or "target_symbols" in scenario
            subjects = {"base", "candidate"}
            if task["source"].get("comparison_mode") == "single_revision":
                subjects = {"base"}
            if mapped or "expected_outcomes" in scenario:
                outcomes = _object(scenario.get("expected_outcomes"), subjects if mapped else set(), subjects)
                for expectation in outcomes.values():
                    if expectation not in EXPECTED_OUTCOMES:
                        raise ProtocolError("invalid_expected_outcome")
            if mapped:
                test_ids = _strings(scenario.get("test_ids"), pattern=TEST_ID, maximum=512, unique=True)
                targets = _strings(scenario.get("target_symbols"), pattern=TARGET_SYMBOL, maximum=512, unique=True)
                if not test_ids or not targets:
                    raise ProtocolError("empty_quality_mapping")
                if assigned_test_ids.intersection(test_ids):
                    raise ProtocolError("duplicate_plan_test_id")
                assigned_test_ids.update(test_ids)
            paths = _strings(scenario["source_paths"], maximum=240, unique=True)
            if not paths or any(path not in source for path in paths):
                raise ProtocolError("unknown_source_path")

    def _validate_code(self, output: dict, task: dict, source: dict[str, str]) -> None:
        try:
            _strings(output["suggested_test_ids"], pattern=TEST_ID, maximum=512, unique=True)
        except ProtocolError as error:
            if str(error) == "string_pattern":
                raise ProtocolError("invalid_suggested_test_id") from None
            raise

        scenarios = None
        if "plan" in task["prior"]:
            self.validate_output(task["prior"]["plan"], {**task, "phase": "plan"})
            scenarios = {scenario["test_path"]: scenario for scenario in task["prior"]["plan"]["scenarios"]}
        unimplemented = output.get("unimplemented_scenarios", [])
        if unimplemented and scenarios is None:
            raise ProtocolError("unimplemented_without_plan")
        accounted = set()
        for entry in _array(unimplemented, maximum=128):
            _object(entry, {"name", "reason"})
            _text(entry["name"])
            _text(entry["reason"])
            if entry["name"] not in ({scenario["name"] for scenario in scenarios.values()}
                                      if scenarios is not None else ()):
                raise ProtocolError("unknown_scenario")
            if entry["name"] in accounted:
                raise ProtocolError("duplicate_scenario")
            accounted.add(entry["name"])

        paths = set()
        for item in _array(output["files"], minimum=1, maximum=MAX_TEST_FILES):
            _object(item, {"path", "content"})
            path = _test_path(item["path"])
            content = _text(item["content"], 128 * 1024)
            if len(content.encode("utf-8")) > 128 * 1024 or not content.endswith("\n"):
                raise ProtocolError("test_content_bounds")
            if scenarios is not None:
                scenario = scenarios.get(path)
                if scenario is None:
                    raise ProtocolError("unplanned_test_path")
                if scenario.get("test_level", "unit") != "unit":
                    raise ProtocolError("non_unit_implementation")
            if path in paths or path in source:
                raise ProtocolError("test_path_collision")
            paths.add(path)
        if scenarios is not None:
            for scenario in scenarios.values():
                if scenario["test_path"] not in paths and scenario["name"] not in accounted:
                    raise ProtocolError("unaccounted_scenario")


JAVA_JUNIT_V1 = JavaJUnitV1Adapter()


def _test_path(value: object) -> str:
    try:
        return _text(value, 240, TEST_PATH)
    except ProtocolError as error:
        if str(error) == "string_pattern":
            raise ProtocolError("invalid_test_path") from None
        raise
