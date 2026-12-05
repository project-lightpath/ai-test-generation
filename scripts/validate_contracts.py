"""Validate ATG schemas, fixtures, and optional complete-schema overrides."""

from __future__ import annotations

import argparse
import json
from pathlib import Path
from typing import Mapping

from jsonschema import Draft202012Validator, FormatChecker, ValidationError
from referencing import Registry, Resource

if __package__:
    from .contract_integrity import CONTRACT_FIELDS, validate_documents
else:
    from contract_integrity import CONTRACT_FIELDS, validate_documents


EXAMPLES = {
    "request": "request.json",
    "analysis": "analysis.json",
    "evidence": [
        "evidence.json",
        "evidence-quality-plan.json",
        "evidence-quality-tests.json",
        "evidence-quality-base.json",
        "evidence-quality-candidate.json",
        "evidence-quality-pair.json",
    ],
    "objective": "objective.json",
    "plan": "plan.json",
    "feedback": "feedback.json",
    "generation": "generation.json",
    "generation-stage-task": "generation-stage-task.json",
    "generation-stage-result": "generation-stage-result.json",
    "run-state": "run-state.json",
    "run-event": "run-event-checkpoint.json",
    "checkpoint": "checkpoint.json",
    "execution": ["execution.json", "execution-base.json"],
    "execution-profile": "execution-profile-test.json",
    "execution-task-spec": "execution-task-spec.json",
    "execution-task": "execution-task.json",
    "execution-attempt": "execution-attempt.json",
    "execution-pair-request": "execution-pair-request.json",
    "execution-cancel-request": "execution-cancel-request.json",
    "execution-task-view": "execution-task-view.json",
    "execution-pair-view": "execution-pair-view.json",
    "execution-error": "execution-error.json",
    "provider-observation": "provider-observation.json",
    "quality": ["quality.json", "quality-inconclusive-no-plan.json"],
    "quality-evaluation-request": "quality-evaluation-request.json",
    "provenance": "provenance.json",
    "preflight": "preflight.json",
    "platform-readiness": "platform-readiness.json",
    "run-admission": "run-admission.json",
    "run-terminal": "run-terminal-blocked.json",
    "signed-differential": "signed-differential.json",
}

# This valid alternate fixture intentionally has no run or execution fixtures.
INTEGRITY_EXCLUDED_EXAMPLES = {"quality-inconclusive-no-plan.json"}


def load_schema_documents(schema_root: Path, override_root: Path | None = None) -> dict[str, dict]:
    """Load base schemas, replacing complete files from an explicit profile."""

    schemas = {}
    for path in schema_root.glob("*.schema.json"):
        name = path.stem.removesuffix(".schema")
        selected = override_root / path.name if override_root and (override_root / path.name).exists() else path
        schemas[name] = json.loads(selected.read_text())
    return schemas


def validator_for(name: str, schemas: Mapping[str, dict]) -> Draft202012Validator:
    registry = Registry()
    for schema in schemas.values():
        registry = registry.with_resource(schema["$id"], Resource.from_contents(schema))
    return Draft202012Validator(
        schemas[name], registry=registry, format_checker=FormatChecker()
    )


def validate_contracts(
    schema_root: Path,
    examples_root: Path,
    compatibility_root: Path,
    invalid_root: Path,
    override_root: Path | None = None,
) -> dict[str, dict]:
    if override_root is not None and not override_root.is_dir():
        raise FileNotFoundError(f"override profile does not exist: {override_root}")
    schemas = load_schema_documents(schema_root, override_root)
    for name, schema in schemas.items():
        Draft202012Validator.check_schema(schema)
        validator_for(name, schemas)

    integrity_documents = []
    for name, filenames in EXAMPLES.items():
        for filename in ([filenames] if isinstance(filenames, str) else filenames):
            document = json.loads((examples_root / filename).read_text())
            validator_for(name, schemas).validate(document)
            if (
                filename not in INTEGRITY_EXCLUDED_EXAMPLES
                and document.get("contract") in CONTRACT_FIELDS
            ):
                integrity_documents.append(document)
    compatibility = json.loads((compatibility_root / "v1-run-state.json").read_text())
    validator_for("compatibility", schemas).validate(compatibility)
    if compatibility.get("contract") in CONTRACT_FIELDS:
        integrity_documents.append(compatibility)
    validate_documents(integrity_documents)

    invalid_fixtures = [
        ("run-event", "run-event-missing-decision.json"),
        ("signed-differential", "signed-differential-no-supporting-comparison.json"),
        ("preflight", "preflight-ready-required-check-failed.json"),
        ("preflight", "preflight-not-evaluable-rejected-required-check-failed.json"),
        ("generation", "generation-path-traversal.json"),
        ("execution-attempt", "execution-attempt-retry-without-authorization.json"),
        ("provider-observation", "provider-observation-cancel-unconfirmed.json"),
    ]
    for name, filename in invalid_fixtures:
        invalid_document = json.loads((invalid_root / filename).read_text())
        try:
            validator_for(name, schemas).validate(invalid_document)
        except ValidationError:
            pass
        else:
            raise AssertionError(f"invalid {name} fixture unexpectedly validated")
    return schemas


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--schema-root", type=Path, default=Path("contracts/v1"))
    parser.add_argument("--examples-root", type=Path, default=Path("contracts/examples"))
    parser.add_argument("--compatibility-root", type=Path, default=Path("contracts/compatibility"))
    parser.add_argument("--invalid-root", type=Path, default=Path("contracts/invalid"))
    parser.add_argument("--override-root", type=Path)
    args = parser.parse_args()
    validate_contracts(
        args.schema_root,
        args.examples_root,
        args.compatibility_root,
        args.invalid_root,
        args.override_root,
    )
    print("Contract schemas and fixtures validated")


if __name__ == "__main__":
    main()
