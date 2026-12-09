#!/usr/bin/env python3
"""Black-box check of local artifact-input or live model generation and execution."""

from __future__ import annotations

import argparse
from contextlib import contextmanager
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import signal
import sys
import time
from urllib import error, parse, request
import uuid
import xml.etree.ElementTree as ET


MAX_ARTIFACT_BYTES = 40 * 1024 * 1024
MAX_CONTEXT_BYTES = 64 * 1024
MAX_OBJECTIVE_BYTES = 32 * 1024
MAX_RUN_REQUEST_BYTES = 80 * 1024
DIGEST = re.compile(r"sha256:[0-9a-f]{64}\Z")
REVIEW_PHASES = {"analysis": "analyze", "plan": "plan", "code": "code"}


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ValueError(message)


@contextmanager
def verification_deadline(deadline):
    message = "validation deadline reached during final evidence verification; run remains inspectable"
    remaining = deadline - time.monotonic()
    require(remaining > 0, message)

    def expired(_signal, _frame):
        raise ValueError(message)

    # The standalone verifier runs on the main thread on the local POSIX host.
    previous = signal.signal(signal.SIGALRM, expired)
    try:
        signal.setitimer(signal.ITIMER_REAL, remaining)
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, previous)


class Client:
    def __init__(self, url: str, token: str):
        target = parse.urlsplit(url)
        require(target.scheme == "http" and not target.username and not target.query
                and not target.fragment and target.path in ("", "/"), "expected a local HTTP service URL")
        require(ipaddress.ip_address(target.hostname or "").is_loopback, "service must use a literal loopback IP")
        require(len(token) >= 24 and not any(c in token for c in "\r\n\x00"), "a development bearer token is required")
        self.url = url.rstrip("/")
        self.token = token
        self.cache: dict[str, bytes] = {}
        self.total_bytes = 0

    def call(self, path: str, body: bytes | None = None, key: str | None = None) -> bytes:
        headers = {"Authorization": "Bearer " + self.token}
        if body is not None:
            headers["Content-Type"] = "application/json"
        if key:
            headers["Idempotency-Key"] = key
        req = request.Request(self.url + path, data=body, headers=headers)
        with request.urlopen(req, timeout=15) as response:
            data = response.read(MAX_ARTIFACT_BYTES + 1)
            require(len(data) <= MAX_ARTIFACT_BYTES, "HTTP response exceeds limit")
            return data

    def json(self, path: str, body: bytes | None = None, key: str | None = None) -> dict:
        result = json.loads(self.call(path, body, key))
        require(isinstance(result, dict), "expected a JSON object")
        return result

    def artifact(self, digest: str) -> bytes:
        require(isinstance(digest, str) and DIGEST.fullmatch(digest) is not None, "invalid artifact reference")
        if digest not in self.cache:
            data = self.call("/artifacts/" + digest)
            require("sha256:" + hashlib.sha256(data).hexdigest() == digest, "downloaded artifact digest mismatch")
            self.total_bytes += len(data)
            require(self.total_bytes <= 160 * 1024 * 1024 and len(self.cache) < 256, "artifact inventory exceeds limit")
            self.cache[digest] = data
        return self.cache[digest]


def parse_report_cases(data: bytes):
    require(len(data) <= 10_000_000 and b"<!DOCTYPE" not in data.upper()
            and b"<!ENTITY" not in data.upper(), "unsafe or oversized XML")
    try:
        report = ET.fromstring(data)
    except ET.ParseError as exc:
        raise ValueError("malformed JUnit XML") from exc
    require(report.tag in ("testsuite", "testsuites"), "unexpected JUnit root element")
    for case in report.iter("testcase"):
        classname, name = case.get("classname"), case.get("name")
        require(classname and name, "missing XML test identity")
        yield classname + "#" + name, case


def verify_reports(client: Client, evidence: dict, expected: set[str], expected_failures: set[str] | None = None) -> None:
    require(bool(expected), "expected inventory must not be empty")
    expected_failures = expected_failures or set()
    require(expected_failures <= expected, "failed tests are outside the approved inventory")
    require(evidence.get("succeeded") is (not expected_failures) and evidence.get("partial") is False
            and (evidence.get("exit_code") == 0 if not expected_failures else evidence.get("exit_code", 0) != 0),
            "worker result differs from the approved per-subject outcome")
    summary = evidence["summary"]
    require(summary.get("evidence_complete") is True and summary.get("media_type") == "application/xml", "incomplete report summary")
    actual_failures = summary.get("failed_test_ids")
    require("failed_test_ids" in summary, "summary is missing failure inventory")
    if actual_failures is None:
        actual_failures = []
    require(isinstance(actual_failures, list) and len(actual_failures) == len(set(actual_failures))
            and set(actual_failures) == expected_failures, "summary failures differ from the approved oracle")
    for field in ("skipped_test_ids", "missing_test_ids", "unexpected_test_ids"):
        require(field in summary and summary[field] in (None, []), "nonpassing or missing report outcome: " + field)
    for field in ("reported_test_ids", "executed_test_ids"):
        values = summary.get(field)
        require(isinstance(values, list) and len(values) == len(expected)
                and set(values) == expected, "wrong or empty test inventory: " + field)
    observed: set[str] = set()
    reports = 0
    for name, digest in evidence["artifacts"].items():
        data = client.artifact(digest)
        if not (name.startswith("reports/TEST-") and name.endswith(".xml")):
            continue
        reports += 1
        for identity, case in parse_report_cases(data):
            require(identity not in observed, "duplicate XML test identity")
            failures = sum(c.tag == "failure" for c in case)
            require(not any(c.tag in ("error", "skipped", "rerunFailure", "rerunError", "flakyFailure", "flakyError") for c in case)
                    and failures == int(identity in expected_failures), "raw XML outcomes differ from the approved oracle")
            observed.add(identity)
    require(reports > 0 and observed == expected, "raw XML does not substantiate the expected inventory")


def verify_patch(client: Client, digest: str, files: list[dict]) -> None:
    expected = ""
    for file in sorted(files, key=lambda f: f["path"]):
        lines = file["content"].removesuffix("\n").split("\n")
        path = file["path"]
        expected += (f"diff --git a/{path} b/{path}\nnew file mode 100644\n--- /dev/null\n"
                     f"+++ b/{path}\n@@ -0,0 +1,{len(lines)} @@\n"
                     + "".join("+" + line + "\n" for line in lines))
    require(client.artifact(digest) == expected.encode(), "retained patch differs from the supplied test files")


def attempt_reviews(client: Client, run: dict, number: int, digest: str, expected_ids: list[str]) -> list[dict]:
    reviews = [review for review in run["reviews"] if review["attempt"] == number]
    require([review["stage"] for review in reviews] == list(REVIEW_PHASES),
            f"missing retained Analyze, Plan, and Code approvals for attempt {number}")
    for review in reviews:
        require(review["action"] == "approve" and review["reviewer_id"] and review["reviewer_role"]
                and review["authorization_ref"], "missing attributable approval")
        client.artifact(review["artifact_ref"])
    _, plan, code = reviews
    require(plan["plan_revision"] > 0 and code["plan_revision"] == plan["plan_revision"]
            and code["plan_checkpoint_id"] == plan["checkpoint_id"], "Code approval did not bind the reviewed Plan")
    require(code["approved_test_artifact_digest"] == digest
            and code["expected_test_ids"] == expected_ids, "Code approval did not bind executed tests")
    return reviews


def verify_repair_history(client: Client, run: dict, manifest: dict, profile: dict) -> tuple[set[str], set[str]]:
    run_id, profile_digest = run["run_id"], run["request"]["profile_digest"]
    prefix = "sha256:" + hashlib.sha256(run_id.encode()).hexdigest()
    number, attempts = manifest["accepted_attempt"], run["generation_attempts"]
    require(len(attempts) == number and attempts[-1]["number"] == number
            and attempts[-1]["status"] == "accepted", "invalid repair attempt history")
    accepted = attempts[-1]
    for field in ("test_artifact_digest", "patch_digest", "changed_test_paths"):
        require(accepted.get(field) == manifest[field], "accepted repair attempt does not match published artifacts")

    ops = {op["key"]: op for op in manifest["operations"]}
    require(len(ops) == len(manifest["operations"]), "duplicate repair operation key")

    def operation(key, *kinds):
        op = ops.get(key)
        require(op is not None and op["kind"] in kinds and op["run_id"] == run_id
                and op["state"] == "completed", "missing or mismatched repair operation: " + key)
        return op["result"]

    accepted_focus = operation(f"{prefix}:focused_tests:{number}", "execution:focused_tests", "maven:focused_tests")
    require(accepted_focus["Succeeded"] is True and accepted_focus["EvidenceRef"] == accepted["focused_test_evidence_ref"],
            "accepted focused execution does not match retained attempt")
    historical_keys, model_refs = set(), set()
    seen_refs = {accepted_focus["EvidenceRef"], *(r["artifact_ref"] for r in run["reviews"] if r["attempt"] == number)}
    worker_refs = set(manifest["worker_evidence"])
    for index, attempt in enumerate(attempts[:-1], 1):
        focus_ref = attempt["focused_test_evidence_ref"]
        require(attempt["number"] == index and attempt["status"] == "failed" and focus_ref not in seen_refs,
                "missing or reused retained failed attempt")
        seen_refs.add(focus_ref)
        test_digest, patch_digest = attempt["test_artifact_digest"], attempt["patch_digest"]
        test = json.loads(client.artifact(test_digest))
        paths = sorted(file["path"] for file in test["files"])
        ids = test["expected_test_ids"]
        require(paths and len(set(paths)) == len(paths) and paths == attempt["changed_test_paths"]
                and ids and len(set(ids)) == len(ids), "invalid historical test artifact inventory")
        verify_patch(client, patch_digest, test["files"])
        reviews = attempt_reviews(client, run, index, test_digest, ids)
        generation = f"{prefix}:generate:{index}:"
        for review in reviews:
            phase = REVIEW_PHASES[review["stage"]]
            key = generation + phase
            result = operation(key, "generation:" + phase)
            if result["status"] == "inconclusive" and result.get("retryable") is True:
                refs = [(key, result["artifact_ref"], "inconclusive")]
                key += ":protocol-retry:1"
                result = operation(key, "generation:" + phase)
            else:
                refs = []
            require(result["status"] == "completed" and result["artifact_ref"] == review["artifact_ref"],
                    "historical model operation does not match its review")
            for key, ref, status in [*refs, (key, result["artifact_ref"], "completed")]:
                require(ref in worker_refs and ref not in seen_refs, "missing or reused historical model evidence")
                receipt = json.loads(client.artifact(ref))
                require(receipt["run_id"] == run_id and receipt["phase"] == phase and receipt["status"] == status,
                        "historical model evidence does not match its operation")
                model_refs.add(ref)
                seen_refs.add(ref)
                historical_keys.add(key)

        key = generation + "materialize"
        result = operation(key, "generation:materialize")
        require(result["TestArtifactDigest"] == test_digest and result["PatchDigest"] == patch_digest
                and result["ChangedTestPaths"] == paths, "historical materialization does not match retained attempt")
        historical_keys.add(key)
        key = f"{prefix}:focused_tests:{index}"
        result = operation(key, "execution:focused_tests", "maven:focused_tests")
        worker_succeeded = result["Succeeded"]
        require(type(worker_succeeded) is bool and result["EvidenceRef"] == focus_ref,
                "historical focused failure does not match retained attempt")
        historical_keys.add(key)
        evidence = json.loads(client.artifact(focus_ref))
        pins = {"phase": "focused_tests", "profile_digest": profile_digest,
                "test_artifact_digest": test_digest, "patch_digest": patch_digest}
        pair = profile.get("execution_pair")
        if pair:
            require(all(evidence.get(k) == v for k, v in pins.items()) and evidence.get("run_id") == run_id
                    and evidence.get("succeeded") is worker_succeeded,
                    "historical focused pair provenance or outcome mismatch")
            subjects = evidence["subjects"]
            require(sorted(s["subject"] for s in subjects) == ["base", "candidate"], "invalid historical focus subjects")
            by_role = {s["subject"]: s for s in subjects}
            require(by_role["candidate"]["succeeded"] is worker_succeeded and evidence.get("differential_observed") is (
                worker_succeeded and not by_role["base"]["succeeded"]), "historical focused pair outcome mismatch")
            # The controller can reject a worker-successful pair when it misses the approved oracle.
            oracle = approved_test_oracle(client, {**manifest, "accepted_attempt": index}, reviews, ids) if worker_succeeded else {}
            oracle_mismatch = False
            for subject in subjects:
                role, ref = subject["subject"], subject["evidence_ref"]
                require(subject["commit"] == pair[role + "_commit"] and ref in worker_refs and ref not in seen_refs,
                        "historical focused subject pin mismatch")
                seen_refs.add(ref)
                receipt = json.loads(client.artifact(ref))
                verify_historical_receipt(client, receipt, {**pins, "subject": role, "source_commit": subject["commit"]},
                                          subject["succeeded"], ids)
                if worker_succeeded:
                    expected_failures = {test_id for test_id, outcomes in oracle.items() if outcomes[role] == "fail"}
                    try:
                        verify_reports(client, receipt, set(ids), expected_failures)
                    except ValueError:
                        oracle_mismatch = True
                    oracle_mismatch |= (receipt["exit_code"] == 0) == bool(expected_failures)
            require(not worker_succeeded or oracle_mismatch, "historical successful pair matches the approved oracle")
        else:
            require(not worker_succeeded and focus_ref in worker_refs and "subjects" not in evidence,
                    "missing historical focused worker evidence")
            verify_historical_receipt(client, evidence, {**pins, "source_commit": profile["commit"]}, False, ids)

    for key, op in ops.items():
        if key in historical_keys:
            continue
        kind = op["kind"]
        if kind.startswith("generation:"):
            phase = kind.split(":", 1)[1]
            expected = f"{prefix}:generate:{number}:{phase}"
            require(op["run_id"] == run_id and (key == expected or (
                phase in REVIEW_PHASES.values() and key == expected + ":protocol-retry:1")),
                    "unexpected generation operation in repaired run")
    return historical_keys, model_refs


def verify_historical_receipt(client: Client, receipt: dict, pins: dict, succeeded: bool, ids: list[str]) -> None:
    require(all(receipt.get(k) == v for k, v in pins.items()) and isinstance(succeeded, bool)
            and receipt.get("succeeded") is succeeded and receipt.get("partial") is False
            and receipt.get("expected_test_ids") == ids and receipt.get("worker_id") and receipt.get("image_id"),
            "historical focused worker provenance or outcome mismatch")
    artifacts = {name: client.artifact(ref) for name, ref in receipt["artifacts"].items()}
    exit_code = receipt["exit_code"]
    require(type(exit_code) is int and artifacts.get("exit", b"").strip() == str(exit_code).encode()
            and artifacts.get("source-identity", b"").startswith(pins["source_commit"].encode() + b"\n")
            and artifacts.get("command.log"), "historical focused receipt lacks bound command or source evidence")
    if succeeded:
        verify_reports(client, receipt, set(ids))
        return
    summary = receipt["summary"]
    require(exit_code != 0 or summary.get("evidence_complete") is False
            or summary.get("failed_test_ids") or summary.get("skipped_test_ids"), "historical focused worker has no failed outcome")
    reports = [raw for name, raw in artifacts.items() if name.startswith("reports/TEST-") and name.endswith(".xml")]
    if not reports:
        # A compile failure has an exit record but no executed tests or JUnit reports.
        require(exit_code != 0 and summary.get("evidence_complete") is False
                and summary.get("missing_test_ids") == sorted(ids)
                and all(field in summary and summary[field] in (None, []) for field in
                        ("reported_test_ids", "executed_test_ids", "failed_test_ids", "skipped_test_ids", "unexpected_test_ids")),
                 "historical focused failure without XML lacks evidence of a failed command before tests ran")
        return
    expected, observed = set(ids), set()
    for raw in reports:
        for identity, _ in parse_report_cases(raw):
            require(identity not in observed, "duplicate XML test identity in historical receipt")
            require(identity in expected, "unexpected XML test identity in historical receipt")
            observed.add(identity)
    require(bool(observed), "historical JUnit reports contain no test cases")


def verify_result(client: Client, run: dict, supplied: dict | None, profile: dict) -> dict:
    require(run["status"] == "completed" and run["stage"] == "done", "run did not complete")
    live = supplied is None
    mode = "model_generation" if live else "artifact_input"
    require(run["pr_url"] == "" and bool(run["generation_attempts"]) == live, "unexpected generation or PR publication")
    require(run["request"]["input_mode"] == mode
            and run["request"]["completion_mode"] == "patch_only", "wrong execution/publication mode")
    require(run["resolved_commit"] == profile["commit"], "wrong application revision")
    manifest = json.loads(client.artifact(run["result_artifact_ref"]))
    require(manifest["run_id"] == run["run_id"] and manifest["cleanup_confirmed"] is True,
            "result lacks attributable confirmed cleanup")
    require(manifest["request"] == run["request"] and manifest["patch_digest"] == run["patch_digest"], "result input/candidate binding mismatch")
    client.artifact(manifest["provisional_ref"])
    retained = json.loads(client.artifact(manifest["test_artifact_digest"]))
    historical_keys, historical_model_refs = set(), set()
    accepted_attempt = 0
    if live:
        accepted_attempt = manifest["accepted_attempt"]
        require(manifest["reviews"] == run["reviews"] and accepted_attempt > 0, "reviews do not bind the accepted attempt")
        reviews = attempt_reviews(client, run, accepted_attempt, manifest["test_artifact_digest"], retained["expected_test_ids"])
        if accepted_attempt > 1:
            historical_keys, historical_model_refs = verify_repair_history(client, run, manifest, profile)
        supplied = retained
    require(retained == supplied, "retained test artifact differs from admitted input")
    paths = sorted(f["path"] for f in supplied["files"])
    require(bool(paths) and run["changed_test_paths"] == paths and run["tests_added"] == len(paths), "accepted paths do not match supplied files")
    verify_patch(client, manifest["patch_digest"], supplied["files"])
    baseline = {class_name + "#" + method for class_name, methods in profile["baseline_tests"].items() for method in methods}
    candidate = set(supplied["expected_test_ids"])
    require(baseline and candidate and baseline.isdisjoint(candidate), "invalid independent fixture inventory")
    counts, outcomes, worker_ids, images = {}, {}, {}, set()
    model_refs = {}
    protocol_retries = {}
    materialized = False
    pair = profile.get("execution_pair")
    oracle = approved_test_oracle(client, manifest, reviews, supplied["expected_test_ids"]) if live and pair else {}
    for op in manifest["operations"]:
        require(op["state"] == "completed", "unresolved operation in completed result")
        if op.get("key") in historical_keys:
            continue
        if op["kind"].startswith("generation:"):
            require(live, "unexpected generation operation")
            phase = op["kind"].split(":", 1)[1]
            result = op["result"]
            if phase == "materialize":
                require(not materialized and result["TestArtifactDigest"] == manifest["test_artifact_digest"]
                        and result["PatchDigest"] == manifest["patch_digest"], "materialized result does not match published artifacts")
                materialized = True
            else:
                if result["status"] == "inconclusive" and result.get("retryable") is True:
                    require(phase not in protocol_retries and phase in REVIEW_PHASES.values(),
                            "unexpected extra model protocol failure")
                    protocol_retries[phase] = (op["key"], result["artifact_ref"])
                    continue
                require(phase not in model_refs and result["status"] == "completed", "duplicate or unsuccessful model operation")
                model_refs[phase] = result["artifact_ref"]
        if not op["kind"].startswith(("execution:", "maven:")):
            continue
        result = op["result"]
        require(result["Succeeded"] is True, "Maven result was not successful")
        evidence = json.loads(client.artifact(result["EvidenceRef"]))
        phase = op["kind"].split(":", 1)[1]
        expected = {"package": baseline, "focused_tests": candidate, "verify": baseline | candidate}[phase]
        require(phase not in counts, "duplicate phase evidence")
        outcomes[phase] = {}
        if pair and phase != "package":
            require("subjects" in evidence and evidence["phase"] == phase and evidence["run_id"] == run["run_id"]
                    and evidence["profile_digest"] == run["request"]["profile_digest"], "pair worker provenance mismatch")
            subjects, phase_workers = {}, {}
            for subject in evidence["subjects"]:
                role = subject["subject"]
                require(role in ("base", "candidate") and role not in subjects
                        and subject["commit"] == pair[role + "_commit"], "pair subject pin mismatch")
                receipt = json.loads(client.artifact(subject["evidence_ref"]))
                require(receipt["subject"] == role and receipt["source_commit"] == subject["commit"]
                        and receipt["profile_digest"] == run["request"]["profile_digest"], "subject worker provenance mismatch")
                expected_failures = ({test_id for test_id, pair_outcome in oracle.items() if pair_outcome[role] == "fail"}
                                     if phase in ("focused_tests", "verify") else set())
                verify_reports(client, receipt, expected, expected_failures)
                outcomes[phase][role] = {"passed": len(expected - expected_failures),
                                         "assertion_failures": len(expected_failures)}
                subjects[role], phase_workers[role] = receipt, receipt["worker_id"]
                images.add(receipt["image_id"])
            require(set(subjects) == {"base", "candidate"}, "pair evidence must contain both subjects")
            counts[phase], worker_ids[phase] = {role: len(expected) for role in subjects}, phase_workers
        else:
            # The baseline package operation runs on the source checkout only.
            expected_commit = pair["base_commit"] if pair else profile["commit"]
            require("subjects" not in evidence and evidence["phase"] == phase and evidence["source_commit"] == expected_commit
                    and evidence["profile_digest"] == run["request"]["profile_digest"], "worker provenance mismatch")
            verify_reports(client, evidence, expected)
            outcomes[phase]["base" if pair else "target"] = {"passed": len(expected), "assertion_failures": 0}
            counts[phase], worker_ids[phase] = len(expected), evidence["worker_id"]
            images.add(evidence["image_id"])
    require(set(counts) == {"package", "focused_tests", "verify"} and len(images) == 1, "missing phases or mixed worker images")
    if live:
        require(materialized and set(model_refs) == {"analyze", "plan", "code"}, "missing generation operations")
        require(all(review["artifact_ref"] == model_refs[REVIEW_PHASES[review["stage"]]] for review in reviews),
                "reviewed artifacts do not match generation results")
        require(set(model_refs.values()).issubset(manifest["worker_evidence"]), "model stage evidence is missing from result")
        for phase, (prior_key, ref) in protocol_retries.items():
            require(ref in manifest["worker_evidence"] and any(
                op.get("key") == prior_key + ":protocol-retry:1" and op["kind"] == "generation:" + phase
                and op["result"]["artifact_ref"] == model_refs[phase] for op in manifest["operations"]),
                "model protocol retry does not bind the retained failure and accepted result")
            failure = json.loads(client.artifact(ref))
            require(failure["phase"] == phase and failure["status"] == "inconclusive",
                    "model protocol failure evidence does not match its operation")
    source_seen = False
    retry_refs = {ref for _, ref in protocol_retries.values()}
    for ref in manifest["worker_evidence"]:
        if ref in retry_refs or ref in historical_model_refs:
            continue
        evidence = json.loads(client.artifact(ref))
        if ref in model_refs.values():
            require(model_refs.get(evidence["phase"]) == ref and evidence["status"] == "completed",
                    "model evidence does not match its recorded operation")
            continue
        allowed_commits = ({profile["execution_pair"]["base_commit"], profile["execution_pair"]["candidate_commit"]}
                           if profile.get("execution_pair") else {profile["commit"]})
        require(evidence["source_commit"] in allowed_commits, "worker source mismatch")
        for child in evidence["artifacts"].values():
            client.artifact(child)
        source_seen |= evidence["phase"] == "source" and evidence["source_commit"] == profile["commit"] and evidence["succeeded"] is True
    require(source_seen, "missing independently retained source acquisition evidence")
    client.artifact(run["request"]["profile_digest"])
    return {"run_id": run["run_id"], "status": "completed", "mode": mode + "_patch_only",
             "source_commit": run["resolved_commit"], "profile_digest": run["request"]["profile_digest"],
             "source_commits": ({role: pair[role + "_commit"] for role in ("base", "candidate")}
                                if pair else {"target": run["resolved_commit"]}),
             "patch_digest": manifest["patch_digest"],
             "accepted_attempt": accepted_attempt,
             "accepted_test_paths": paths, "accepted_test_ids": supplied["expected_test_ids"],
             "approved_pair_expectations": oracle,
             "approvals": [{"stage": REVIEW_PHASES[review["stage"]],
                            "decision_mode": review.get("decision_mode") or "not recorded",
                            "reviewer_id": review["reviewer_id"]} for review in reviews] if live else [],
             "recovered_protocol_retries": sorted(protocol_retries),
             "image_id": next(iter(images)), "test_counts": counts, "test_outcomes": outcomes, "worker_ids": worker_ids,
            "result_artifact_ref": run["result_artifact_ref"], "verified_artifacts": len(client.cache),
            "verified_artifact_bytes": client.total_bytes}


def approved_test_oracle(client: Client, manifest: dict, reviews: list[dict], expected_ids: list[str]) -> dict[str, dict[str, str]]:
    approved_refs = {review["artifact_ref"] for review in reviews if review["stage"] == "plan"
                     and review["action"] == "approve" and review["attempt"] == manifest.get("accepted_attempt")}
    plan_ops = [op for op in manifest["operations"] if op["kind"] == "generation:plan"
                and op["state"] == "completed" and op["result"]["status"] == "completed"
                and op["result"]["artifact_ref"] in approved_refs]
    require(len(plan_ops) == 1 and plan_ops[0]["state"] == "completed", "missing accepted Plan operation")
    evidence_ref = plan_ops[0]["result"]["artifact_ref"]
    accepted_attempt = manifest.get("accepted_attempt")
    approvals = [review for review in reviews if review["stage"] == "plan" and review["action"] == "approve"
                 and review["attempt"] == accepted_attempt and review["artifact_ref"] == evidence_ref]
    require(len(approvals) == 1, "Plan oracle is not bound to an attributable approval")
    evidence = json.loads(client.artifact(evidence_ref))
    stage = json.loads(client.artifact(evidence["result_ref"]))
    scenarios = stage["output"].get("scenarios", [])
    oracle = {}
    for scenario in scenarios:
        ids = scenario.get("test_ids", [])
        expected = scenario.get("expected_outcomes", {})
        require(ids and set(expected) == {"base", "candidate"}, "Plan lacks explicit per-test pair outcomes")
        for test_id in ids:
            require(test_id not in oracle and expected["base"] in ("pass", "fail")
                    and expected["candidate"] in ("pass", "fail"), "ambiguous Plan oracle")
            oracle[test_id] = {"base": expected["base"], "candidate": expected["candidate"]}
    require(set(oracle) == set(expected_ids), "approved Plan oracle does not cover the exact generated tests")
    return oracle


def verify_cancellation(client: Client, run: dict, profile: dict) -> dict:
    require(run["status"] == "cancelled" and bool(run.get("cancel_requested_at")),
            "run lacks an explicit cancellation request")
    require(run["generation_attempts"] == [] and run["pr_url"] == "", "unexpected generation/publication")
    manifest = json.loads(client.artifact(run["evidence_ref"]))
    require(manifest["run_id"] == run["run_id"] and manifest["termination_confirmed"] is True,
            "cancellation manifest does not match the run")
    partial = []
    for ref in manifest["evidence_refs"]:
        evidence = json.loads(client.artifact(ref))
        require(evidence["source_commit"] == profile["commit"], "cancelled worker source mismatch")
        for child in evidence["artifacts"].values():
            client.artifact(child)
        if evidence["partial"]:
            require(evidence["phase"] == "cancelled" and evidence["succeeded"] is False
                    and evidence["worker_id"] in manifest["worker_ids"], "invalid partial cancellation evidence")
            partial.append(ref)
    require(bool(partial), "no active worker cancellation was demonstrated")
    return {"run_id": run["run_id"], "status": "cancelled", "termination_confirmed": True,
            "evidence_ref": run["evidence_ref"], "worker_ids": manifest["worker_ids"],
            "partial_evidence_refs": partial, "verified_artifacts": len(client.cache)}


def verify_admission(run: dict, profile: dict, objective: dict) -> dict:
    admission = run.get("admission")
    require(isinstance(admission, dict), "run has no retained canonical admission")
    submitted, decision = admission["request"], admission["result"]
    require(decision["status"] == "admitted" and "terminal" not in admission,
            "canonical admission did not authorize this run: " + decision["status"])
    require(admission["objective"] == objective and submitted["objective_ids"] == [objective["objective_id"]]
            and run["request"]["generation"]["objective"] == objective["statement"],
            "canonical admission does not bind the reviewed objective")
    require(submitted["contract"] == "atg.request" and decision["contract"] == "atg.run_admission"
            and submitted["version"] == decision["version"] == "1.0"
            and decision["run_id"] == submitted["run_id"] == run["run_id"]
            and submitted["request_id"] == decision["request_id"]
            and decision["admission_id"]
            and DIGEST.fullmatch(decision["request_digest"]) is not None,
            "canonical admission does not bind this request and run")
    repo_url = profile["repository_url"]
    repo_id = repo_url if re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}", repo_url) else (
        "sha256:" + hashlib.sha256(repo_url.encode()).hexdigest())
    require(submitted["repository"] == {"kind": "git-repository", "id": repo_id, "version": profile["commit"]}
            and run["request"]["repository_url"] == repo_url
            and run["request"]["revision"] == profile["commit"]
            and submitted["environment"]["digest"] == run["request"]["profile_digest"]
            and submitted["environment"]["id"] == profile["id"]
            and submitted["environment"]["version"] == profile["version"],
            "canonical admission does not bind the expected repository and profile")
    source = submitted["source"]
    identities = decision["identities"]
    require(source["identity"]["kind"] == "operator-submission"
            and DIGEST.fullmatch(source["content_digest"]) is not None
            and source["content_digest"] == source["identity"]["digest"]
            and identities["source"] == source["identity"]
            and identities["repository"] == submitted["repository"]
            and identities["environment"] == submitted["environment"],
            "canonical admission does not bind source and target provenance")
    principal = run["request"]["admission"]["principal"]
    require(all(submitted[field] and principal[field] == submitted[field]
                for field in ("requested_by", "tenant_id", "authorization_ref"))
            and identities["tenant"]["id"] == submitted["tenant_id"]
            and identities["authorization"]["id"] == submitted["authorization_ref"]
            and submitted["requested_capabilities"] == decision["admitted_capabilities"] == ["local-test-generation"]
            and any(item["code"] == "no-vpe-policy" for item in decision["limitations"]),
            "canonical admission lacks local attribution, capability, or no-VPE limitation")
    required = [check for check in decision["checks"] if check["required_check"]]
    require(required and all(check["status"] == "pass" for check in required),
            "canonical admission has missing or unsuccessful required checks")
    return admission


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default="http://127.0.0.1:18080")
    parser.add_argument("--artifact", type=Path, default=Path("deploy/development-harness/local-spring-test-artifact.json"))
    parser.add_argument("--profile", type=Path, default=Path("workers/java17-maven/profile.json"))
    parser.add_argument("--run-id", help="observe an existing run instead of submitting another")
    parser.add_argument("--live-model", action="store_true", help="validate model generation through the control service")
    objective_group = parser.add_mutually_exclusive_group()
    objective_group.add_argument("--objective", default="Add one small deterministic Java unit test for ordinary account domain behavior, such as formatting or a normal value boundary. Follow existing test conventions. Do not test security vulnerabilities, XML parser behavior, or resource exhaustion. No production or dependency changes.")
    objective_group.add_argument("--canonical-objective", type=Path,
                                 help="reviewed atg.objective JSON for submitting or observing a live admission run")
    parser.add_argument("--context-input", type=Path, help="optional JSON context file for a new live-model run")
    parser.add_argument("--require-review-mode", choices=("manual", "automatic"),
                        help="refuse a new live submission unless the service uses this review mode")
    parser.add_argument("--walkthrough-events", action="store_true", help=argparse.SUPPRESS)
    parser.add_argument("--timeout-seconds", type=int, default=1800)
    parser.add_argument("--output", type=Path, help="write verified summary to a new file")
    parser.add_argument("--cancel-after-baseline-start", action="store_true",
                        help="exercise cancellation during Maven instead of completing the run")
    args = parser.parse_args()
    require(1 <= args.timeout_seconds <= 3600, "timeout must be between 1 and 3600 seconds")
    require(not args.context_input or (args.live_model and not args.run_id),
            "--context-input requires a new --live-model submission")
    require(not args.require_review_mode or (args.live_model and not args.run_id),
            "--require-review-mode requires a new --live-model submission")
    require(not args.canonical_objective or args.live_model, "--canonical-objective requires --live-model")
    canonical = None
    if args.canonical_objective:
        with args.canonical_objective.open("rb") as objective_file:
            raw = objective_file.read(MAX_OBJECTIVE_BYTES + 1)
        require(len(raw) <= MAX_OBJECTIVE_BYTES, "canonical objective exceeds 32 KiB")
        canonical = json.loads(raw.decode("utf-8"))
        require(isinstance(canonical, dict) and canonical.get("contract") == "atg.objective"
                and canonical.get("version") == "1.0", "expected an atg.objective v1.0 object")
    client = Client(args.url, os.environ.get("ATG_DEVELOPMENT_BEARER_TOKEN", ""))
    require(not (args.live_model and args.cancel_after_baseline_start), "live model mode checks successful completion, not cancellation")
    supplied_raw = b"null" if args.live_model else args.artifact.read_bytes()
    profile_raw = args.profile.read_bytes()
    require(len(supplied_raw) <= 1_048_576 and len(profile_raw) <= 131072, "fixture input exceeds limit")
    supplied, profile = json.loads(supplied_raw), json.loads(profile_raw)
    initial_admission = None
    if args.run_id:
        require(re.fullmatch(r"[A-Za-z0-9._:-]{1,256}", args.run_id) is not None, "invalid run ID")
        run_id = args.run_id
    else:
        if args.live_model:
            payload = ({"canonical_objective": canonical, "requested_capabilities": ["local-test-generation"]}
                       if canonical is not None else {"objective": args.objective})
            if args.require_review_mode:
                payload["required_review_mode"] = args.require_review_mode
            if args.context_input:
                with args.context_input.open("rb") as context_file:
                    context_bytes = context_file.read(MAX_CONTEXT_BYTES + 1)
                require(len(context_bytes) <= MAX_CONTEXT_BYTES, "context input exceeds 64 KiB")
                payload["context_input"] = json.loads(context_bytes.decode("utf-8"))
            body = json.dumps(payload, allow_nan=False, ensure_ascii=False, separators=(",", ":")).encode()
            require(len(body) <= MAX_RUN_REQUEST_BYTES, "live run request exceeds 80 KiB")
            ready = client.json("/health/ready")
            require(ready.get("status") == "ready",
                    "test generation service is not ready")
        else:
            uploaded = client.json("/test-artifacts", supplied_raw)
            body = json.dumps({"input_artifact_digest": uploaded["digest"]}).encode()
        try:
            created = client.json("/test-generation-runs", body, "local-validation:" + uuid.uuid4().hex)
        except error.HTTPError as exc:
            if args.require_review_mode and exc.code == 409:
                try:
                    rejection = json.loads(exc.read(4096))
                except (ValueError, OSError):
                    rejection = None
                if isinstance(rejection, dict) and rejection.get("error") == "required_review_mode_mismatch":
                    raise ValueError(f"configured service does not use required {args.require_review_mode} review mode; no run submitted") from None
            raise
        run_id = created["run"]["run_id"]
        if canonical is not None:
            print(json.dumps({"run_id": run_id, "action": "verify_admission"}), flush=True)
            initial_admission = verify_admission(created["run"], profile, canonical)
            require(created["run"]["request"]["generation"].get("context_input") == payload.get("context_input"),
                    "canonical admission did not retain the submitted context")
    print(json.dumps({"run_id": run_id, "action": "observe_live_model" if args.live_model else "observe_execution_only"}), flush=True)
    deadline, previous = time.monotonic() + args.timeout_seconds, None
    cancel_at, cancel_sent = None, False
    while time.monotonic() < deadline:
        try:
            response = client.json("/test-generation-runs/" + run_id)
        except error.HTTPError:
            raise
        except (error.URLError, TimeoutError, ConnectionError):
            time.sleep(1)
            continue
        run = response["run"]
        state = (run["status"], run["stage"], run["revision"])
        if state != previous:
            event = {"status": state[0], "stage": state[1], "revision": state[2]}
            checkpoint = run.get("checkpoint")
            if state[0] == "waiting_review" and checkpoint and checkpoint.get("stage") in REVIEW_PHASES:
                event["review_stage"] = checkpoint["stage"]
            if args.walkthrough_events and args.live_model:
                admission = run.get("admission") or {}
                event["admission_status"] = (admission.get("result") or {}).get("status")
                event["readiness_status"] = (admission.get("readiness") or {}).get("status")
                event["approvals"] = [
                    {key: review.get(key) for key in ("stage", "decision_mode", "artifact_ref", "run_revision")}
                    for review in run.get("reviews", []) if review.get("action") == "approve"
                ]
            print(json.dumps(event), flush=True)
            previous = state
        if args.cancel_after_baseline_start and not cancel_sent and state[:2] == ("running", "baseline_package"):
            if cancel_at is None:
                cancel_at = time.monotonic() + 3
            elif time.monotonic() >= cancel_at:
                client.json("/test-generation-runs/" + run_id + "/cancel",
                            json.dumps({"expected_revision": run["revision"]}).encode(),
                            "execution-cancel:" + uuid.uuid4().hex)
                cancel_sent = True
        expected_terminal = "cancelled" if args.cancel_after_baseline_start else "completed"
        if run["status"] == expected_terminal:
            with verification_deadline(deadline):
                if canonical is not None:
                    admission = verify_admission(run, profile, canonical)
                    require(initial_admission is None or admission == initial_admission,
                            "retained admission changed between submission and completion")
                summary = (verify_cancellation(client, run, profile) if args.cancel_after_baseline_start
                           else verify_result(client, run, supplied, profile))
                if canonical is not None:
                    summary["admission"] = admission
            if args.output:
                with args.output.open("x", encoding="utf-8") as output:
                    json.dump(summary, output, indent=2)
                    output.write("\n")
            print(json.dumps(summary, indent=2), flush=True)
            return 0
        if run["status"] in ("completed", "failed", "cancelled", "outcome_unknown", "blocked", "inconclusive", "rejected"):
            reason = run.get("last_error") or "no reason recorded by the controller"
            reason = "".join(c if c.isprintable() else " " for c in reason[:240])
            raise ValueError(f"run {run_id} ended with {run['status']} at {run['stage']} (revision {run['revision']}): {reason}")
        time.sleep(1)
    raise ValueError("validation deadline reached; run remains inspectable and was not automatically cancelled")


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (ValueError, KeyError, OSError, error.HTTPError, ET.ParseError) as exc:
        print("local execution validation failed: " + str(exc), file=sys.stderr)
        raise SystemExit(1)
