"""Strict stdlib protocol checks, including bindings JSON Schema cannot express."""

from __future__ import annotations

import hashlib
import json
import math
import re
from typing import TypedDict
from urllib.parse import unquote, urlsplit

from .output_adapter import OutputAdapter

MAX_TASK_BYTES = 2 * 1024 * 1024
MAX_OUTPUT_BYTES = 1024 * 1024
MAX_DIAGNOSTIC_BYTES = 2048
MAX_DIAGNOSTIC_DETAILS_BYTES = 32 * 1024
MAX_ANALYSIS_FACTS = 4
MAX_ANALYSIS_CITATIONS = 2
MAX_ANALYSIS_ITEMS = 4
MAX_ANALYSIS_TEXT_BYTES = 1024
MAX_ANALYSIS_SUMMARY_BYTES = 2048
LIMITS = {
    "timeout_seconds": (1, 600),
    "max_output_bytes": (4096, MAX_OUTPUT_BYTES),
    "max_context_bytes": (1, 1024 * 1024),
    "max_requests": (1, 8),
    "max_output_tokens": (1, 32768),
}
ID = r"[A-Za-z0-9][A-Za-z0-9._:/-]*"
DIGEST = r"sha256:[A-Fa-f0-9]{64}"
COMMIT = r"(?:[A-Fa-f0-9]{40}|[A-Fa-f0-9]{64})"
PATH = r"[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*"
USAGE_KEYS = {"input_tokens", "output_tokens", "requests"}
PROVIDER_ERROR_CODES = {"flex_unavailable", "rate_limit_exceeded", "insufficient_quota", "server_error", "service_unavailable", "gateway_timeout"}
PROVIDER_TIERS = {"auto", "default", "flex", "priority", "scale"}
PROVIDER_ID_HEADERS = ("x-request-id", "x-correlation-id", "traceparent", "x-amzn-requestid", "cf-ray")
TASK_KEYS = {
    "schema_version", "job_id", "run_id", "attempt", "phase", "objective",
    "profile_digest", "policy_digest", "harness", "model", "source", "prior", "limits",
}
OPTIONAL_TASK_KEYS = {"context_input"}
RESULT_KEYS = {
    "schema_version", "job_id", "run_id", "attempt", "phase", "request_digest",
    "source_commit", "profile_digest", "policy_digest", "harness", "model", "status",
    "output", "usage", "versions", "diagnostic", "retryable", "diagnostic_details",
}
class Citation(TypedDict):
    path: str
    start_line: int
    end_line: int


class Fact(TypedDict):
    claim: str
    citations: list[Citation]


class AnalysisOutput(TypedDict):
    outcome: str
    summary: str
    facts: list[Fact]
    gaps: list[str]
    limitations: list[str]


class CitationDiagnostic(TypedDict):
    path: str
    reason: str


class DiagnosticDetails(TypedDict, total=False):
    invalid_citations: list[CitationDiagnostic]
    available_source_paths: list[str]


class ProtocolError(ValueError):
    """Only fixed category codes, never untrusted values, cross this boundary."""

    def __init__(self, code: str, *, details: DiagnosticDetails | None = None):
        super().__init__(code)
        self.details = details or {}


def _safe_diagnostic_path(value: object) -> str:
    if (type(value) is str and len(value) <= 240 and "\\" not in value
            and "\x00" not in value and not any(part in (".", "..") for part in value.split("/"))
            and re.fullmatch(PATH, value)):
        return value
    return "<invalid-path>"


def digest(raw: bytes) -> str:
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def encode(document: object) -> bytes:
    return json.dumps(document, ensure_ascii=False, allow_nan=False, separators=(",", ":")).encode("utf-8")


def _pairs(pairs: list[tuple[str, object]]) -> dict:
    result = {}
    for key, value in pairs:
        if key in result:
            raise ProtocolError("duplicate_key")
        result[key] = value
    return result


def _nonfinite(_: str) -> None:
    raise ProtocolError("nonfinite_number")


def _json_tree(value: object, depth: int = 0) -> None:
    if depth > 32:
        raise ProtocolError("json_depth")
    if isinstance(value, str):
        try:
            value.encode("utf-8")
        except UnicodeError:
            raise ProtocolError("invalid_utf8") from None
    elif isinstance(value, float) and not math.isfinite(value):
        raise ProtocolError("nonfinite_number")
    elif isinstance(value, dict):
        for key, child in value.items():
            _json_tree(key, depth + 1)
            _json_tree(child, depth + 1)
    elif isinstance(value, list):
        for child in value:
            _json_tree(child, depth + 1)


def decode(raw: bytes, maximum: int) -> dict:
    if not isinstance(raw, bytes) or not raw or len(raw) > maximum:
        raise ProtocolError("json_size")
    try:
        value = json.loads(raw.decode("utf-8"), object_pairs_hook=_pairs, parse_constant=_nonfinite)
        _json_tree(value)
    except (ValueError, UnicodeError, RecursionError) as error:
        if isinstance(error, ProtocolError):
            raise
        raise ProtocolError("invalid_json") from None
    if type(value) is not dict:
        raise ProtocolError("object_required")
    return value


def _object(value: object, required: set[str], optional: set[str] = frozenset()) -> dict:
    if type(value) is not dict or not required <= value.keys() or value.keys() - required - optional:
        raise ProtocolError("object_keys")
    return value


def _text(value: object, maximum: int = 16384, pattern: str | None = None, empty: bool = False) -> str:
    if (type(value) is not str or len(value.encode("utf-8")) > maximum
            or (not empty and not value.strip()) or "\x00" in value):
        raise ProtocolError("invalid_string")
    if pattern is not None and re.fullmatch(pattern, value) is None:
        raise ProtocolError("string_pattern")
    return value


def _integer(value: object, minimum: int, maximum: int) -> int:
    if type(value) is not int or not minimum <= value <= maximum:
        raise ProtocolError("integer_bounds")
    return value


def _array(value: object, minimum: int = 0, maximum: int = 128) -> list:
    if type(value) is not list or not minimum <= len(value) <= maximum:
        raise ProtocolError("array_bounds")
    return value


def _strings(value: object, *, pattern: str | None = None, maximum: int = 16384, unique: bool = False,
             items_maximum: int = 128) -> list[str]:
    result = [_text(item, maximum, pattern) for item in _array(value, maximum=items_maximum)]
    if unique and len(set(result)) != len(result):
        raise ProtocolError("duplicate_value")
    return result


def _path(value: object) -> str:
    value = _text(value, 240, PATH)
    if any(part in (".", "..") for part in value.split("/")):
        raise ProtocolError("unsafe_path")
    return value


def _url(value: object, repository: bool = False) -> None:
    value = _text(value, 2048)
    try:
        parsed = urlsplit(value)
        port = parsed.port
        schemes = ("http", "https")
        if repository and parsed.hostname not in ("host.containers.internal", "localhost", "127.0.0.1"):
            schemes = ("https",)
        if (parsed.scheme not in schemes
                or not parsed.hostname or parsed.username is not None or parsed.password is not None
                or parsed.query or parsed.fragment or any(c.isspace() or ord(c) < 32 for c in value)
                or "@" in unquote(parsed.netloc) or "\\" in value or (port is not None and port == 0)):
            raise ValueError
    except ValueError:
        raise ProtocolError("unsafe_url") from None


def validate_task(raw: bytes, expected_digest: str | None = None) -> tuple[dict, str]:
    request_digest = digest(raw)
    if expected_digest is not None and expected_digest != request_digest:
        raise ProtocolError("request_digest_mismatch")
    task = _object(decode(raw, MAX_TASK_BYTES), TASK_KEYS, OPTIONAL_TASK_KEYS)
    if task["schema_version"] != "1" or task["phase"] not in ("analyze", "plan", "code"):
        raise ProtocolError("task_version_or_phase")
    if task["harness"] not in ("pydantic_ai", "aider"):
        raise ProtocolError("unknown_harness")
    for key in ("job_id", "run_id"):
        _text(task[key], 256, ID)
    for key in ("profile_digest", "policy_digest"):
        _text(task[key], 71, DIGEST)
    _integer(task["attempt"], 1, 100)
    _text(task["objective"])
    if "context_input" in task and len(encode(task["context_input"])) > 65536:
        raise ProtocolError("context_input_size")
    model = _object(task["model"], {"provider", "endpoint", "name"}, {"service_tier", "reasoning_effort"})
    if model["provider"] != "openai_compatible":
        raise ProtocolError("unknown_provider")
    _url(model["endpoint"])
    _text(model["name"], 256, ID)
    for setting, supported in (("service_tier", "flex"), ("reasoning_effort", "none")):
        if setting in model and (task["harness"] != "pydantic_ai" or model[setting] != supported):
            raise ProtocolError("unsupported_model_settings")
    limits = _object(task["limits"], set(LIMITS))
    for name, bounds in LIMITS.items():
        _integer(limits[name], *bounds)
    source = _object(task["source"], {"repository_url", "commit", "tree_id", "artifact_ref", "files"},
                     {"comparison_mode", "finding_binding"})
    if "comparison_mode" in source and source["comparison_mode"] not in ("single_revision", "differential"):
        raise ProtocolError("invalid_comparison_mode")
    if "finding_binding" in source and (source["finding_binding"] is not True or source.get("comparison_mode") != "single_revision"):
        raise ProtocolError("invalid_finding_binding")
    _url(source["repository_url"], repository=True)
    _text(source["commit"], 64, COMMIT)
    for key in ("tree_id", "artifact_ref"):
        _text(source[key], 256, ID)
    paths = set()
    for item in _array(source["files"], minimum=1, maximum=128):
        item = _object(item, {"path", "digest", "content"})
        path = _path(item["path"])
        if path in paths:
            raise ProtocolError("duplicate_source_path")
        paths.add(path)
        _text(item["content"], MAX_OUTPUT_BYTES, empty=True)
        _text(item["digest"], 71, DIGEST)
        if item["digest"].lower() != digest(item["content"].encode("utf-8")):
            raise ProtocolError("source_digest_mismatch")
    prior = _object(task["prior"], set(), {
        "analysis_ref", "analysis", "plan_ref", "plan", "previous_candidate_ref", "repair_feedback",
    })
    for key, value in prior.items():
        if key.endswith("_ref"):
            _text(value, 256, ID)
        elif key in ("analysis", "plan"):
            if type(value) is not dict or len(value) > 128 or key + "_ref" not in prior:
                raise ProtocolError("prior_reference_required")
        else:
            _text(value, empty=True)
    if source.get("finding_binding") and task["phase"] in ("plan", "code"):
        analysis = prior.get("analysis", {})
        finding = analysis.get("finding")
        if (analysis.get("outcome") != "actionable" or not isinstance(finding, dict)
                or finding.get("expected_behavior_basis") != "attributable"):
            raise ProtocolError("actionable_prior_finding_required")
        _text(finding.get("id"), 64, pattern=r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}")
        _text(finding.get("expected_behavior"))
    if len(prompt_bytes(task)) > limits["max_context_bytes"]:
        raise ProtocolError("context_budget_exceeded")
    return task, request_digest


def analysis_files(task: dict) -> dict[str, dict]:
    return {f"F{i}": item for i, item in enumerate(task["source"]["files"], 1)}


def prompt_bytes(task: dict) -> bytes:
    """One explicit data envelope; prior reference names never become CLI arguments."""
    source = task["source"]
    if task["phase"] == "analyze" and "comparison_mode" in source:
        files = []
        for file_id, item in analysis_files(task).items():
            # Match the citation validator's LF-based line boundaries exactly.
            lines = item["content"].split("\n")
            if lines[-1] == "":
                lines.pop()
            numbered = "\n".join(f"{i}|{line}" for i, line in enumerate(lines, 1))
            files.append({**item, "file_id": file_id, "content": numbered})
        source = {**source, "files": files}
    prompt = {"phase": task["phase"], "objective": task["objective"],
              "source": source, "prior": task["prior"]}
    if "context_input" in task:
        prompt["context_input"] = task["context_input"]
    return encode(prompt)


def validate_output(output: dict, task: dict, adapter: OutputAdapter) -> None:
    phase = task["phase"]
    if phase in ("plan", "code"):
        adapter.validate_output(output, task)
        return
    binding = task["source"].get("finding_binding", False)
    _object(output, {"summary", "limitations", "facts", "gaps"}, {"outcome", "finding"} if binding else {"outcome"})
    _text(output["summary"], MAX_ANALYSIS_SUMMARY_BYTES)
    _strings(output["limitations"], maximum=MAX_ANALYSIS_TEXT_BYTES, items_maximum=MAX_ANALYSIS_ITEMS)
    source = {item["path"]: item["content"] for item in task["source"]["files"]}
    if phase == "analyze":
        _strings(output["gaps"], maximum=MAX_ANALYSIS_TEXT_BYTES, items_maximum=MAX_ANALYSIS_ITEMS)
        facts = _array(output["facts"], maximum=MAX_ANALYSIS_FACTS)
        outcome = output.get("outcome")
        if "outcome" in output or "comparison_mode" in task["source"]:
            if outcome not in ("actionable", "none_found", "incomplete", "needs_evidence"):
                raise ProtocolError("invalid_analysis_outcome")
            if outcome == "actionable" and not facts:
                raise ProtocolError("actionable_analysis_requires_facts")
            if outcome != "actionable" and not output["limitations"]:
                raise ProtocolError("nonactionable_analysis_requires_limitations")
        if "finding" in output:
            finding = _object(output["finding"], {"id", "behavior", "behavior_fact_refs", "expected_behavior",
                                                   "expected_behavior_basis", "expected_fact_refs"})
            _text(finding["id"], 64, pattern=r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}")
            _text(finding["behavior"], MAX_ANALYSIS_TEXT_BYTES)
            for key in ("behavior_fact_refs", "expected_fact_refs"):
                refs = [_integer(i, 1, len(facts)) for i in _array(finding[key], maximum=MAX_ANALYSIS_FACTS)]
                if len(set(refs)) != len(refs) or key == "behavior_fact_refs" and not refs:
                    raise ProtocolError("invalid_finding_fact_refs")
            if outcome == "actionable" and finding["expected_behavior_basis"] == "attributable" and finding["expected_fact_refs"]:
                _text(finding["expected_behavior"], MAX_ANALYSIS_TEXT_BYTES)
            elif not (outcome == "needs_evidence" and finding["expected_behavior_basis"] == "unresolved"
                      and finding["expected_behavior"] == "" and not finding["expected_fact_refs"]):
                raise ProtocolError("invalid_finding_basis")
        elif binding and outcome == "actionable":
            raise ProtocolError("missing_analysis_finding")
        invalid_citations: list[CitationDiagnostic] = []
        for fact in facts:
            _object(fact, {"claim", "citations"})
            _text(fact["claim"], MAX_ANALYSIS_TEXT_BYTES)
            for citation in _array(fact["citations"], minimum=1, maximum=MAX_ANALYSIS_CITATIONS):
                _object(citation, {"path", "start_line", "end_line"})
                try:
                    path = _path(citation["path"])
                except ProtocolError:
                    invalid_citations.append({"path": _safe_diagnostic_path(citation["path"]), "reason": "invalid_path"})
                    continue
                try:
                    start = _integer(citation["start_line"], 1, MAX_OUTPUT_BYTES)
                    end = _integer(citation["end_line"], 1, MAX_OUTPUT_BYTES)
                except ProtocolError:
                    invalid_citations.append({"path": path, "reason": "invalid_line_range"})
                    continue
                if path not in source:
                    invalid_citations.append({"path": path, "reason": "not_in_context"})
                    continue
                content = source[path]
                lines = content.count("\n") + int(bool(content) and not content.endswith("\n"))
                if not start <= end <= lines:
                    invalid_citations.append({"path": path, "reason": "line_range_out_of_bounds"})
        if invalid_citations:
            details: DiagnosticDetails = {
                "invalid_citations": invalid_citations[:32],
                "available_source_paths": sorted(source)[:128],
            }
            if len(encode(details)) > MAX_DIAGNOSTIC_DETAILS_BYTES:
                details["available_source_paths"] = sorted(source)[:32]
            raise ProtocolError("invalid_citation", details=details)


def validate_result(raw: bytes, task: dict, request_digest: str, adapter: OutputAdapter) -> dict:
    result = _object(decode(raw, task["limits"]["max_output_bytes"]), RESULT_KEYS, {"provider_requests"})
    for key in ("schema_version", "job_id", "run_id", "attempt", "phase", "profile_digest", "policy_digest", "harness", "model"):
        if type(result[key]) is not type(task[key]) or result[key] != task[key]:
            raise ProtocolError("result_binding_mismatch")
    if result["request_digest"] != request_digest or result["source_commit"] != task["source"]["commit"]:
        raise ProtocolError("result_binding_mismatch")
    status = result["status"]
    if status not in ("completed", "blocked", "inconclusive", "failed"):
        raise ProtocolError("result_status")
    if type(result["retryable"]) is not bool or result["retryable"] and status != "inconclusive":
        raise ProtocolError("result_retryable_status")
    details = _object(result["diagnostic_details"], set(), {"invalid_citations", "available_source_paths"})
    for item in _array(details.get("invalid_citations", []), maximum=32):
        _object(item, {"path", "reason"})
        _text(item["path"], 240)
        if item["reason"] not in ("invalid_path", "not_in_context", "invalid_line_range", "line_range_out_of_bounds"):
            raise ProtocolError("diagnostic_detail_reason")
    for path in _strings(details.get("available_source_paths", []), maximum=240, unique=True):
        if _path(path) != path:
            raise ProtocolError("diagnostic_detail_path")
    if len(encode(details)) > MAX_DIAGNOSTIC_DETAILS_BYTES:
        raise ProtocolError("diagnostic_details_size")
    if status == "completed":
        validate_output(result["output"], task, adapter)
    elif result["output"] != {}:
        raise ProtocolError("noncompleted_output")
    usage = _object(result["usage"], USAGE_KEYS)
    for name, count in usage.items():
        if count is not None:
            _integer(count, 0, 2**63 - 1)
    if ((usage["requests"] is not None and usage["requests"] > task["limits"]["max_requests"])
            or (usage["output_tokens"] is not None and usage["output_tokens"] > task["limits"]["max_output_tokens"])):
        raise ProtocolError("usage_budget_exceeded")
    for observation in _array(result.get("provider_requests", []), maximum=task["limits"]["max_requests"]):
        http_fields = {"http_status", "request_id", "request_id_header", "provider_error_code", "retry_after_seconds", "returned_service_tier"}
        entry = _object(observation, {"started_at", "elapsed_ms", "request_bytes", "outcome"}, http_fields)
        if not isinstance(entry["started_at"], str) or not re.fullmatch(
                r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}\+00:00", entry["started_at"]):
            raise ProtocolError("provider_request_time")
        _integer(entry["elapsed_ms"], 0, 2**31 - 1)
        _integer(entry["request_bytes"], 0, 2**31 - 1)
        if entry["outcome"] == "http_response":
            _integer(entry.get("http_status"), 100, 599)
            if "request_id" in entry:
                _text(entry["request_id"], 128, re.compile(r"[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}"))
            if "request_id_header" in entry and ("request_id" not in entry or entry["request_id_header"] not in PROVIDER_ID_HEADERS):
                raise ProtocolError("provider_request_header")
            if "provider_error_code" in entry and (entry["http_status"] < 400 or entry["provider_error_code"] not in tuple(PROVIDER_ERROR_CODES)):
                raise ProtocolError("provider_error_code")
            if "retry_after_seconds" in entry:
                _integer(entry["retry_after_seconds"], 0, 86400)
            if "returned_service_tier" in entry and entry["returned_service_tier"] not in tuple(PROVIDER_TIERS):
                raise ProtocolError("provider_service_tier")
        elif entry["outcome"] not in ("no_response", "transport_timeout", "connect_error") or http_fields & entry.keys():
            raise ProtocolError("provider_request_outcome")
    versions = result["versions"]
    if type(versions) is not dict or not 1 <= len(versions) <= 16:
        raise ProtocolError("versions_bounds")
    for name, version in versions.items():
        _text(name, 64)
        _text(version, 128)
    _text(result["diagnostic"], MAX_DIAGNOSTIC_BYTES, empty=True)
    if len(result["diagnostic"].encode("utf-8")) > MAX_DIAGNOSTIC_BYTES:
        raise ProtocolError("diagnostic_budget_exceeded")
    return result
