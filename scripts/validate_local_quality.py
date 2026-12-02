#!/usr/bin/env python3
"""Smoke-test the quality gate for a persisted, benign differential execution pair."""

from __future__ import annotations

import argparse
import http.client
import ipaddress
import json
import os
import re
import sys
from urllib import error, parse, request
import uuid


ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
MAX_RESPONSE_BYTES = 1024 * 1024
REQUIRED_CHECKS = {
    "evidence-completeness", "pair-binding", "plan-coverage",
    "generated-test-quality", "execution-manifest", "differential-oracle",
}


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ValueError(message)


def valid_id(value: object) -> bool:
    return isinstance(value, str) and ID.fullmatch(value) is not None


def valid_revision(value: object) -> bool:
    return type(value) is int and 0 < value < 2**63


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class Client:
    def __init__(self, url: str, token: str):
        target = parse.urlsplit(url)
        require(target.scheme == "http" and target.username is None and target.password is None
                and not target.query and not target.fragment and target.path in ("", "/")
                and ipaddress.ip_address(target.hostname or "").is_loopback,
                "expected an HTTP service URL with a literal loopback IP")
        require(re.fullmatch(r"[\x21-\x7e]+", token) is not None,
                "set ATG_DEVELOPMENT_BEARER_TOKEN to the service's development token")
        self.url = url.rstrip("/")
        self.token = token
        self.opener = request.build_opener(request.ProxyHandler({}), NoRedirect())

    def json(self, step: str, path: str, statuses: tuple[int, ...],
             body: bytes | None = None, key: str | None = None) -> dict:
        headers = {"Authorization": "Bearer " + self.token, "Accept": "application/json"}
        if body is not None:
            headers["Content-Type"] = "application/json"
        if key is not None:
            headers["Idempotency-Key"] = key
        req = request.Request(self.url + path, data=body, headers=headers)
        try:
            with self.opener.open(req, timeout=15) as response:
                require(response.status in statuses, f"unexpected HTTP {response.status}; expected {statuses}")
                data = response.read(MAX_RESPONSE_BYTES + 1)
                require(len(data) <= MAX_RESPONSE_BYTES, "HTTP response exceeds 1 MiB")
                result = json.loads(data)
                require(isinstance(result, dict), "expected a JSON object")
                return result
        except error.HTTPError as exc:
            with exc:
                try:
                    payload = json.loads(exc.read(4096))
                    code = (payload.get("code") or payload.get("error")) if isinstance(payload, dict) else None
                except (ValueError, OSError, http.client.HTTPException, RecursionError):
                    code = None
            detail = f" ({code})" if isinstance(code, str) and re.fullmatch(r"[a-z_]{1,64}", code) else ""
            raise ValueError(f"{step}: HTTP {exc.code}{detail}") from None
        except (ValueError, OSError, http.client.HTTPException, RecursionError) as exc:
            raise ValueError(f"{step}: {exc}") from None


def validate(client: Client, pair_id: str, run_revision: int) -> dict:
    require(valid_id(pair_id), "invalid canonical pair ID")
    require(valid_revision(run_revision), "expected run revision must be a positive signed 64-bit integer")
    pair_path = "/execution-pairs/" + parse.quote(pair_id, safe="")
    pair = client.json("get pair", pair_path, (200,))
    require(pair.get("contract") == "atg.execution_pair_view" and pair.get("version") == "1.0"
            and pair.get("pair_id") == pair_id and valid_id(pair.get("run_id"))
            and valid_id(pair.get("generation_id")), "GET did not return the requested canonical pair")
    body = {"contract": "atg.quality_evaluation_request", "version": "1.0", "expected_run_revision": run_revision}
    tasks = []
    for role in ("base", "candidate"):
        task = pair.get(f"{role}_task")
        require(isinstance(task, dict) and task.get("subject_role") == role
                and task.get("run_id") == pair["run_id"] and task.get("pair_id") == pair_id
                and valid_id(task.get("task_id")) and valid_revision(task.get("revision")),
                f"GET pair returned an invalid {role} task reference or revision")
        tasks.append(task)
        body[f"expected_{role}_task_revision"] = task["revision"]
    require(tasks[0]["task_id"] != tasks[1]["task_id"], "base and candidate task IDs must be distinct")

    payload = json.dumps(body).encode("utf-8")
    quality_path = pair_path + "/quality"
    key = "local-quality-" + uuid.uuid4().hex
    decision = client.json("evaluate quality", quality_path, (200, 201), payload, key)
    require(decision.get("contract") == "atg.quality" and decision.get("version") == "1.0"
            and valid_id(decision.get("quality_id")), "POST did not return a canonical quality decision")
    for field, expected in {
        "pair_id": pair_id, "run_id": pair["run_id"], "generation_id": pair["generation_id"],
        "evaluated_revision": run_revision, "base_task_revision": tasks[0]["revision"],
        "candidate_task_revision": tasks[1]["revision"],
    }.items():
        actual = decision.get(field)
        require(type(actual) is type(expected) and actual == expected, f"quality decision has the wrong {field}")
    require(valid_revision(decision.get("decision_revision")), "quality decision is missing its decision revision")
    outcome = decision.get("outcome")
    if outcome not in ("fixed_behavior", "validated", "failed", "blocked", "inconclusive", "stated_gap"):
        outcome = "invalid or missing"
    require(outcome == "fixed_behavior", f"expected fixed_behavior; got {outcome} ({decision['quality_id']})")
    require(decision.get("comparison_mode") == "differential", "quality decision is not differential")
    digest = decision.get("input_digest")
    require(isinstance(digest, str) and DIGEST.fullmatch(digest) is not None, "missing or invalid quality input digest")

    refs = []
    for task in tasks:
        result = task.get("execution_result")
        require(isinstance(result, dict) and valid_id(result.get("artifact_id")),
                "GET pair is missing a canonical execution result reference")
        refs.append(result["artifact_id"])
    actual_refs = decision.get("execution_refs")
    require(refs[0] != refs[1] and actual_refs in (refs, refs[::-1]),
            "quality decision does not reference the pair's two execution results")

    checks = decision.get("checks")
    require(isinstance(checks, list) and len(checks) == len(REQUIRED_CHECKS), "expected all six differential checks")
    seen = set()
    for check in checks:
        name = check.get("name") if isinstance(check, dict) else None
        require(isinstance(name, str) and name in REQUIRED_CHECKS and name not in seen,
                "unexpected, malformed, or duplicate quality check")
        require(check.get("status") == "pass", f"quality check did not pass: {name}")
        seen.add(name)

    read_path = quality_path + "/" + parse.quote(decision["quality_id"], safe="")
    fresh_key = "local-quality-" + uuid.uuid4().hex
    persisted = json.dumps(decision, sort_keys=True)
    for step, path, data, replay_key in (
        ("get quality", read_path, None, None),
        ("same-key replay", quality_path, payload, key),
        ("fresh-key replay", quality_path, payload, fresh_key),
    ):
        returned = client.json(step, path, (200,), data, replay_key)
        require(json.dumps(returned, sort_keys=True) == persisted, f"{step} returned a different quality decision")
    return {field: decision[field] for field in ("pair_id", "quality_id", "evaluated_revision", "decision_revision", "outcome")}


def project_and_validate(client: Client, run_id: str) -> dict:
    require(valid_id(run_id), "invalid development run ID")
    path = "/test-generation-runs/" + parse.quote(run_id, safe="") + "/quality-pair"
    projected = client.json("project completed quality pair", path, (200,), b"")
    return validate(client, projected.get("pair_id"), projected.get("run_revision"))


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default="http://127.0.0.1:18080")
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--pair-id")
    target.add_argument("--run-id", help="project a completed differential development run without dispatching workers")
    parser.add_argument("--expected-run-revision", type=int)
    args = parser.parse_args()
    if (args.pair_id is None) == (args.expected_run_revision is not None):
        parser.error("--expected-run-revision is required with --pair-id and is not used with --run-id")
    try:
        client = Client(args.url, os.environ.get("ATG_DEVELOPMENT_BEARER_TOKEN", ""))
        summary = (project_and_validate(client, args.run_id) if args.run_id is not None
                   else validate(client, args.pair_id, args.expected_run_revision))
    except ValueError as exc:
        print(f"quality smoke failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(summary, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
