#!/usr/bin/env python3
"""Build, deploy, and verify the standalone ATG demo on loopback Podman."""

import argparse
from collections import deque
from dataclasses import dataclass
from datetime import datetime, timezone
import getpass
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.error import URLError
from urllib.parse import urlsplit

if __package__:
    from .validate_local_execution import Client
else:
    from validate_local_execution import Client

ROOT = Path(__file__).resolve().parents[1]
HARNESS = ROOT / "deploy/development-harness"
JAVA = ROOT / "workers/java17-maven"
RUN_ID = re.compile(r"testgen-run-[a-f0-9]{32}")
CREDENTIAL_FILES = ("model-key", "control-token")
EVIDENCE_SCAN_BYTES = 1024 * 1024 * 1024
EVIDENCE_SCAN_ENTRIES = 10000
EVIDENCE_SCAN_CHUNK = 256 * 1024
RUN_STATUSES = ("queued", "running", "cancel_requested", "completed", "failed", "cancelled",
                "outcome_unknown", "waiting_review", "rejected", "blocked")
RUN_STAGES = ("source", "verify_commit", "baseline_package", "generate_tests", "artifact_input", "focused_test",
              "final_verify", "open_pr", "publish_patch", "done")
OPERATION_KINDS = ("source", "artifact_input", "generation:analyze", "generation:plan", "generation:code",
                   "generation:materialize", "execution:package", "execution:focused_tests", "execution:verify", "cancel")


@dataclass(frozen=True)
class Scenario:
    profile: str
    objective: str
    context: str | None = None
    required_review_mode: str | None = None
    differential_test_limit: int | None = None


SCENARIOS = {
    "creditcheck": Scenario("profile-quality-credit-check-online.json", "creditcheck-objective.json"),
    "creditcheck-bounded": Scenario("profile-quality-credit-check-online.json", "creditcheck-bounded-objective.json",
                                    differential_test_limit=3),
    "application-test-gap": Scenario("profile-unit-online.json", "application-test-gap-objective.json",
                                      required_review_mode="manual"),
    "tssc-unit-coverage": Scenario("profile-unit-online.json", "tssc-unit-coverage-objective.json",
                                   required_review_mode="manual"),
    "tssc-unit-additive": Scenario("profile-unit-online.json", "tssc-unit-additive-objective.json",
                                   required_review_mode="manual"),
    "woodstox-inventory": Scenario("profile-unit-online.json", "woodstox-inventory-objective.json",
                                  "woodstox-inventory-context.json", required_review_mode="manual"),
}


def options(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--scenario", choices=SCENARIOS, default="creditcheck")
    p.add_argument("--dry-run", action="store_true", help="print configuration without credentials, builds, or deployment")
    p.add_argument("--verbose", action="store_true", help="explain setup, recorded approvals, and verified execution")
    p.add_argument("--allow-model-calls", action="store_true", help="authorize sending the pinned public app context to the selected model")
    p.add_argument("--skip-build", action="store_true", help="reuse existing binary and local images")
    p.add_argument("--test-only", action="store_true", help="submit the selected scenario to an existing configured loopback service")
    p.add_argument("--port", type=int, default=18081, help="local controller port; PostgreSQL uses an allocated port")
    p.add_argument("--timeout-seconds", type=int, default=1800, help="verifier timeout, including time spent in manual review")
    p.add_argument("--retry-gateway-errors", action="store_true", help="allow one extra model request per phase on HTTP 502 or 504")
    p.add_argument("--model-endpoint")
    p.add_argument("--model-id")
    p.add_argument("--model-config", type=Path, help="nonsecret JSON model settings (default: .atg-model.local.json if present)")
    p.add_argument("--maven-image")
    p.add_argument("--generation-image")
    p.add_argument("--credential-file", type=Path, help="existing private provider key file outside this checkout")
    a = p.parse_args(argv)
    a.max_attempts = os.getenv("ATG_GENERATION_MAX_ATTEMPTS", "1")
    if not a.test_only and a.max_attempts not in {"1", "2", "3", "4", "5", "6"}:
        p.error("ATG_GENERATION_MAX_ATTEMPTS must be between 1 and 6")
    required_review_mode = SCENARIOS[a.scenario].required_review_mode
    a.review = os.getenv("ATG_GENERATION_REVIEW_GATE_MODE", required_review_mode or "automatic")
    if a.test_only and (a.skip_build or a.retry_gateway_errors or any(value is not None for value in (
            a.credential_file, a.model_config, a.model_endpoint, a.model_id, a.maven_image, a.generation_image))):
        p.error("--test-only does not take build, image, model, or provider credential options")
    if not a.test_only:
        config_path = a.model_config or ROOT / ".atg-model.local.json"
        model = {}
        if a.model_config or config_path.is_file():
            try:
                model = json.loads(config_path.read_text())
            except (OSError, ValueError):
                p.error("could not read model config JSON")
            if (not isinstance(model, dict) or not {"endpoint", "name"} <= model.keys()
                    or model.keys() - {"endpoint", "name", "service_tier", "reasoning_effort"}
                    or any(not isinstance(value, str) or not value for value in model.values())):
                p.error("model config requires endpoint and name, with optional service_tier and reasoning_effort; no credentials")
            if model.get("service_tier", "flex") != "flex" or model.get("reasoning_effort", "none") != "none":
                p.error("supported explicit model settings are service_tier=flex and reasoning_effort=none")
        a.model_endpoint = a.model_endpoint if a.model_endpoint is not None else os.getenv("ATG_MODEL_ENDPOINT", model.get("endpoint"))
        a.model_id = a.model_id if a.model_id is not None else os.getenv("ATG_MODEL_ID", model.get("name"))
        a.maven_image = a.maven_image if a.maven_image is not None else "localhost/atg-java17-maven-v3:local"
        a.generation_image = a.generation_image if a.generation_image is not None else "localhost/atg-generation-pydantic-v8:local"
        endpoint = urlsplit(a.model_endpoint or "")
        if a.model_endpoint and (endpoint.scheme != "https" or not endpoint.hostname or endpoint.username is not None
                or endpoint.query or endpoint.fragment):
            p.error("model endpoint must be HTTPS without credentials, a query, or a fragment")
        origin = endpoint.netloc.lower()
        a.credential_env = {"api.openai.com": "OPENAI_API_KEY", "api.enmaas.devshift.net": "ENMAAS_API_KEY"}.get(origin)
        a.model_settings = {key: model[key] for key in ("service_tier", "reasoning_effort") if key in model} if (
            a.model_endpoint, a.model_id) == (model.get("endpoint"), model.get("name")) else {}
        if not a.dry_run and a.allow_model_calls and not (a.model_endpoint and a.model_id):
            p.error("configure a model endpoint and ID before starting a fresh stack")
        if a.review not in {"automatic", "manual"}:
            p.error("ATG_GENERATION_REVIEW_GATE_MODE must be automatic or manual")
        if required_review_mode and a.review != required_review_mode:
            p.error(f"{a.scenario} requires {required_review_mode} artifact review")
    if not (1 <= a.port <= 65535 and 1 <= a.timeout_seconds <= 3600):
        p.error("port must be 1..65535 and timeout 1..3600 seconds")
    if not a.dry_run and not a.allow_model_calls:
        p.error("live execution requires --allow-model-calls")
    if not a.dry_run and not a.test_only and a.review == "manual":
        if not all((os.getenv("ATG_DEVELOPMENT_REVIEWER_ID"),
                    os.getenv("ATG_DEVELOPMENT_REVIEWER_ROLE"),
                    os.getenv("ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF"))):
            p.error("manual review requires ATG_DEVELOPMENT_REVIEWER_ID, ATG_DEVELOPMENT_REVIEWER_ROLE, "
                    "and ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF")
        if os.getenv("ATG_DEVELOPMENT_REVIEWER_ROLE") not in {"developer", "reviewer"}:
            p.error("ATG_DEVELOPMENT_REVIEWER_ROLE must be developer or reviewer")
    return a


def stop(process):
    if process is not None and process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def remove_credentials(work):
    error = None
    for filename in CREDENTIAL_FILES:
        try:
            (work / filename).unlink(missing_ok=True)
        except OSError as exc:
            error = exc
    if error is not None:
        raise error


def check_evidence(work, credentials):
    needles = {form.encode() for value in credentials if value for form in (value, json.dumps(value)[1:-1])}
    overlap = max(map(len, needles), default=1) - 1
    pending = [work]
    remaining_bytes, remaining_entries = EVIDENCE_SCAN_BYTES, EVIDENCE_SCAN_ENTRIES
    while pending:
        with os.scandir(pending.pop()) as entries:
            for entry in entries:
                remaining_entries -= 1
                if remaining_entries < 0 or any(needle in os.fsencode(entry.name) for needle in needles):
                    raise ValueError("unverified evidence")
                if entry.is_dir(follow_symlinks=False):
                    pending.append(entry.path)
                    continue
                if not entry.is_file(follow_symlinks=False):
                    raise ValueError("unverified evidence")
                if entry.stat(follow_symlinks=False).st_size > remaining_bytes:
                    raise ValueError("unverified evidence")
                with open(entry.path, "rb") as evidence:
                    previous = b""
                    while chunk := evidence.read(min(EVIDENCE_SCAN_CHUNK, remaining_bytes + 1)):
                        remaining_bytes -= len(chunk)
                        data = previous + chunk
                        if remaining_bytes < 0 or any(needle in data for needle in needles):
                            raise ValueError("unverified evidence")
                        previous = data[-overlap:] if overlap else b""


def save_results(work, scenario, started_ms):
    parent = ROOT / "results" / scenario
    suffix = 0
    while True:
        target = parent / (str(started_ms) if not suffix else f"{started_ms}-{suffix}")
        subprocess.run(["git", "check-ignore", "-q", "--", str(target)], cwd=ROOT, check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        parent.mkdir(parents=True, exist_ok=True)
        try:
            target.mkdir()  # Reserve the path without overwriting another run.
            break
        except FileExistsError:
            suffix += 1
    for entry in work.iterdir():
        shutil.move(str(entry), target / entry.name)
    work.rmdir()
    return target


def walkthrough_progress(event, client, seen, credentials):
    def show(message):
        if not any(value and value in message for value in credentials):
            print("  " + message, flush=True)

    admission, readiness = event.get("admission_status"), event.get("readiness_status")
    if admission in ("admitted", "blocked") and "admission" not in seen:
        seen.add("admission")
        platform = readiness if readiness in ("ready", "degraded", "blocked") else "not recorded"
        show(f"Admission: {admission}; platform readiness: {platform}")
    approvals = event.get("approvals")
    if not isinstance(approvals, list):
        return
    labels = {"analysis": "Analyze", "plan": "Plan", "code": "Code"}
    for review in approvals:
        if not isinstance(review, dict) or type(review.get("run_revision")) is not int:
            continue
        stage = review.get("stage")
        if stage not in ("analysis", "plan", "code") or review["run_revision"] in seen:
            continue
        seen.add(review["run_revision"])
        mode = review.get("decision_mode")
        if mode not in ("manual", "automatic"):
            mode = "mode not recorded"
        show(f"{labels[stage]} approved ({mode}) at run revision {review['run_revision']}")
        if stage == "plan":
            try:
                evidence = json.loads(client.artifact(review["artifact_ref"]))
                if evidence.get("phase") != "plan" or evidence.get("status") != "completed":
                    continue
                plan = json.loads(client.artifact(evidence["result_ref"]))
                pairs = set()
                for scenario in plan["output"]["scenarios"]:
                    expected = scenario.get("expected_outcomes", {})
                    if set(expected) == {"base", "candidate"} and all(value in ("pass", "fail") for value in expected.values()):
                        pairs.add((expected["base"], expected["candidate"]))
                if pairs:
                    show("Approved Plan expects: " + "; ".join(f"base {base}, candidate {candidate}" for base, candidate in sorted(pairs)))
            except (OSError, ValueError, KeyError, TypeError, AttributeError, RecursionError):
                show("Plan preview unavailable; final verification still checks the retained evidence.")


def verify_run(a, work, profile, objective, context, env, client, state, credentials=()):
    command = [sys.executable, "-u", str(ROOT / "scripts/validate_local_execution.py"), "--live-model", "--url", client.url,
               "--profile", str(work / profile), "--canonical-objective", str(work / objective),
               "--output", str(work / "summary.json"), "--timeout-seconds", str(a.timeout_seconds)]
    if context:
        command.extend(("--context-input", str(work / context)))
    if a.verbose:
        command.append("--walkthrough-events")
    required_review_mode = SCENARIOS[a.scenario].required_review_mode
    if required_review_mode:
        command.extend(("--require-review-mode", required_review_mode))
    verifier = subprocess.Popen(command, cwd=ROOT, env=dict(env, ATG_DEVELOPMENT_BEARER_TOKEN=client.token),
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    seen = set()
    try:
        with verifier.stdout as lines, (work / "verifier.log").open("w") as log:
            for line in lines:
                log.write(line)
                log.flush()
                try:
                    event = json.loads(line)
                except (ValueError, RecursionError):
                    if line.startswith("local execution validation failed:"):
                        print("Local execution validation failed; see verifier.log in retained evidence.",
                              file=sys.stderr, flush=True)
                    continue
                if not isinstance(event, dict):
                    continue
                candidate = event.get("run_id")
                if isinstance(candidate, str) and RUN_ID.fullmatch(candidate) and state.get("run_id") != candidate:
                    state["run_id"] = candidate
                    if not any(value and value in candidate for value in credentials):
                        print(f"Run: {candidate}", flush=True)
                status, stage, revision = event.get("status"), event.get("stage"), event.get("revision")
                if type(revision) is int and status in RUN_STATUSES and stage in RUN_STAGES:
                    if a.verbose:
                        walkthrough_progress(event, client, seen, credentials)
                        if stage not in seen:
                            seen.add(stage)
                            explanation = {
                                "baseline_package": "Baseline: check the existing suite before adding generated tests.",
                                "focused_test": "Focused execution: run only the accepted generated tests.",
                                "final_verify": "Final verification: run the accepted tests alongside the existing suite.",
                                "publish_patch": "Patch-only finalization: retain the patch and evidence locally, without an MR.",
                            }.get(stage)
                            if explanation:
                                print("  " + explanation, flush=True)
                    state.update(status=status, stage=stage, revision=revision)
                    review_stage = event.get("review_stage")
                    label = review_stage if review_stage in ("analysis", "plan", "code") else {
                        "final_verify": "rerun baseline and accepted tests",
                        "publish_patch": "finalize local patch and evidence",
                    }.get(stage, stage)
                    print(f"  {status} | {label} | run revision {revision}", flush=True)
                    if status == "waiting_review" and (a.test_only or a.review == "manual"):
                        print("  Inspect the checkpoint artifact and submit a review from another terminal.", flush=True)
        return verifier.wait()
    finally:
        stop(verifier)


def verify_differential_inventory(summary, limit):
    ids = summary["accepted_test_ids"]
    oracle = summary["approved_pair_expectations"]
    if not 1 <= len(ids) <= limit or set(ids) != oracle.keys():
        raise ValueError(f"scenario requires 1 to {limit} accepted tests with verified pair outcomes")
    if not any(outcome == {"base": "fail", "candidate": "pass"} for outcome in oracle.values()):
        raise ValueError("scenario requires at least one verified base assertion failure with a candidate pass")
    if any(outcome.get("candidate") != "pass" for outcome in oracle.values()):
        raise ValueError("all accepted tests must pass on the candidate")


def verified_result(work, run_id, verbose=False, differential_test_limit=None):
    summary = json.loads((work / "summary.json").read_text())
    if differential_test_limit is not None:
        verify_differential_inventory(summary, differential_test_limit)
    if summary["status"] != "completed" or not run_id or summary["run_id"] != run_id:
        raise ValueError("verifier summary does not identify the completed run")
    admission = summary["admission"]
    readiness = admission.get("readiness", {}).get("status", "not recorded")
    rows = [f"Admission: {admission['result']['status']}; platform readiness: {readiness}"]
    if summary.get("accepted_attempt"):
        rows.append(f"Accepted generation attempt: {summary['accepted_attempt']}")
    approvals = ", ".join(f"{review['stage'].capitalize()} ({review['decision_mode']}, {review['reviewer_id']})"
                          for review in summary["approvals"])
    retries = ", ".join(phase.capitalize() for phase in summary["recovered_protocol_retries"])
    rows.append(f"Approvals: {approvals or 'none'}; recovered protocol retries: {retries or 'none'}")
    for phase, label in (("package", "Baseline"), ("focused_tests", "Focused tests"), ("verify", "Final verification")):
        subjects = summary["test_outcomes"][phase]
        details = []
        for role in ("base", "candidate", "target"):
            if role not in subjects:
                continue
            passed, failed = subjects[role]["passed"], subjects[role]["assertion_failures"]
            result = f"{passed} passed"
            if failed:
                result += f", {failed} failed by assertion as expected"
            details.append(f"{role}: {result}")
        rows.append(f"{label}: {'; '.join(details)}")
    rows.append(f"Artifacts: {summary['verified_artifacts']} verified; result {summary['result_artifact_ref']}")
    commits = "; ".join(f"{role}: {commit}" for role, commit in summary["source_commits"].items())
    rows.append(f"Pinned commits: {commits}")
    rows.append(f"Patch: {summary['patch_digest']}; signed attestation: not produced")
    if verbose:
        rows.append("Accepted test paths: " + ", ".join(summary["accepted_test_paths"]))
        oracle = summary["approved_pair_expectations"]
        for test_id in summary["accepted_test_ids"]:
            expected = oracle.get(test_id)
            comparison = (f" (verified Plan match: base {expected['base']}, candidate {expected['candidate']})"
                          if expected else "")
            rows.append(f"Accepted test: {test_id}{comparison}")
        rows.append("Evidence: follow the patch digest for source and execution EvidenceRef values in operations.json for reports.")
        rows = ["".join(c if c.isprintable() else " " for c in row)[:500] for row in rows]
    return rows


def explain_operation_failure(kind, state, diagnostic, retryable):
    code = diagnostic.split(";", 1)[0]
    if kind.startswith("generation:"):
        phase = kind.split(":", 1)[1].capitalize()
        if code == "harness_failed:schema_validation":
            return f"{phase} failed: the generation harness rejected structured output that did not match the expected schema."
        if code in ("harness_failed:ModelServerError:http_502", "harness_failed:ModelServerError:http_504"):
            return f"{phase} failed: the model endpoint returned HTTP {code[-3:]}. This does not establish that a new run will succeed."
        if code == "invalid_test_path":
            message = f"{phase}: the generated test path did not pass validation."
            if retryable is True:
                message += " The result was eligible for bounded repair; eligibility does not show that a retry ran or succeeded."
            return message
    if state == "unknown" and re.fullmatch(
            r"invalid (?:generation wrapper|worker protocol) status(?: after re-observation \((?:empty|unrecognized) response\))?", code):
        return "The controller could not determine the worker outcome from the status reply. This is not a known failure or authorization to redispatch."
    return None


def retain_outcome_summary(work, verified):
    def read_artifact(ref):
        if not isinstance(ref, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", ref):
            raise ValueError("invalid evidence reference")
        digest = ref[7:]
        with (work / "artifacts/sha256" / digest[:2] / digest[2:]).open("rb") as stream:
            raw = stream.read(1024 * 1024 + 1)
        if len(raw) > 1024 * 1024 or hashlib.sha256(raw).hexdigest() != digest:
            raise ValueError("unverified generation evidence")
        return json.loads(raw)

    operations = json.loads((work / "operations.json").read_bytes())["operations"]
    generation, execution = [], []
    for op in operations:
        kind = op["kind"]
        result = op.get("result")
        result = result if isinstance(result, dict) else {}
        if kind in ("generation:analyze", "generation:plan", "generation:code"):
            entry = {"phase": kind.split(":")[1], "operation_state": op["state"],
                     "generation_status": result.get("status"), "provider_requests": None}
            if result.get("artifact_ref"):
                stage = read_artifact(result["artifact_ref"])
                if stage.get("result_ref"):
                    entry["provider_requests"] = read_artifact(stage["result_ref"]).get("provider_requests")
            generation.append(entry)
        elif kind in ("execution:package", "execution:focused_tests", "execution:verify"):
            execution.append({"phase": kind.split(":")[1], "operation_state": op["state"],
                              "reported_succeeded": result.get("Succeeded"), "evidence_ref": result.get("EvidenceRef")})
    summary = {"run_id": json.loads((work / "run.json").read_bytes())["run"]["run_id"],
               "generation": generation, "execution": execution,
               "demo_evidence_verified": verified}
    (work / "outcomes.json").write_text(json.dumps(summary, indent=2) + "\n")


def operation_failures(data):
    document = json.loads(data)
    operations = document.get("operations", []) if isinstance(document, dict) else None
    if not isinstance(operations, list):
        raise ValueError("invalid operations response")
    failures = deque(maxlen=8)
    for op in operations:
        if not isinstance(op, dict):
            continue
        kind, state = op.get("kind"), op.get("state")
        if kind not in OPERATION_KINDS or state not in ("prepared", "dispatched", "completed", "failed", "unknown"):
            continue
        result = op.get("result")
        if not isinstance(result, dict):
            result = {}
        outcome = result.get("status")
        if outcome not in ("failed", "blocked", "inconclusive"):
            outcome = None
        if state != "completed" or outcome or result.get("Succeeded") is False:
            diagnostic = next((value for value in (op.get("diagnostic"), result.get("diagnostic"), result.get("Diagnostic"))
                               if isinstance(value, str) and value), "")
            failures.append((kind, state, outcome, diagnostic, result.get("retryable")))
    return failures


def retain_worker_diagnostics(podman, work, workers):
    # Do not archive full inspect output, container logs, or /work contents.
    snapshot = []
    for worker in workers[:32]:
        if not re.fullmatch(r"[0-9a-f]{12,64}", worker):
            continue
        item = {"container_id": worker}
        snapshot.append(item)
        try:
            fields = podman("container", "inspect", "--format",
                            '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{index .Config.Labels "io.lightpath.atg.phase"}}',
                            worker, capture_output=True, text=True, timeout=5).stdout.split()
            if (len(fields) not in (3, 4) or not re.fullmatch(r"[a-z_]+", fields[0])
                    or not re.fullmatch(r"-?\d{1,5}", fields[1]) or fields[2] not in {"true", "false"}):
                item["observation"] = "invalid_inspect_response"
                continue
            item.update(status=fields[0], exit_code=int(fields[1]), oom_killed=fields[2] == "true")
            generation = {"analyze", "plan", "code"}
            execution = {"source", "package", "focused_tests", "verify"}
            if len(fields) == 4 and fields[3] in generation | execution:
                item["phase"] = fields[3]
                if item["status"] == "running":
                    is_generation = fields[3] in generation
                    command = ("/bin/sh", "/opt/atg/entrypoint.sh") if is_generation else ("/bin/bash", "/opt/atg/worker.sh")
                    status = podman("exec", worker, *command, "status",
                                    capture_output=True, text=True, timeout=5).stdout.strip()
                    allowed = {"task", "credential", "pending", "complete"} if is_generation else {"pending", "input"}
                    if not is_generation and re.fullmatch(r"[0-9]{1,3}", status) and int(status) <= 255:
                        item["reported_exit_code"] = int(status)
                    else:
                        item["wrapper_status"] = status if status in allowed else ("empty" if not status else "unrecognized")
        except (OSError, subprocess.SubprocessError):
            item["observation"] = "unavailable"
    (work / "worker-diagnostics.json").write_text(json.dumps(snapshot, indent=2) + "\n")


def retain_postgres_startup_log(podman, work, container):
    limit = 16 * 1024
    logs = podman("logs", "--tail", "40", container, stdout=subprocess.PIPE,
                  stderr=subprocess.STDOUT, timeout=5).stdout
    if len(logs) > limit:
        marker = b"[truncated to last 16 KiB]\n"
        logs = marker + logs[-(limit - len(marker)):]
    (work / "postgres-startup.log").write_bytes(logs)


def main(argv=None):
    a = options(argv)
    scenario = SCENARIOS[a.scenario]
    review = "configured on existing service" if a.test_only else a.review
    print(f"Scenario: {a.scenario}; review: {review}; profile: {scenario.profile}; controller: 127.0.0.1:{a.port}", flush=True)
    if not a.test_only:
        model = f"{a.model_id} at {a.model_endpoint}" if a.model_endpoint and a.model_id else "not configured"
        settings = ", ".join(f"{key}={value}" for key, value in a.model_settings.items())
        print(f"Model: {model}{f' ({settings})' if settings else ''}; {'reuse' if a.skip_build else 'build'} local images", flush=True)
    if a.dry_run:
        return 0

    work = None
    cleaning = interrupted = False
    handlers = {}

    def handle_interrupt(signum, frame):
        nonlocal interrupted
        # Interrupt foreground work once; later signals must not interrupt cleanup.
        first = not interrupted
        interrupted = True
        if first and not cleaning:
            raise KeyboardInterrupt

    def begin_cleanup():
        nonlocal cleaning
        cleaning = True
        return interrupted

    try:
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            handlers[sig] = signal.signal(sig, handle_interrupt)
        status = 1
        work = Path(tempfile.mkdtemp(prefix="atg-deploy-test-", dir="/tmp"))
        status = run_demo(a, work, begin_cleanup)
    except KeyboardInterrupt:
        status = 130
    finally:
        begin_cleanup()
        try:
            if work is not None:
                remove_credentials(work)
        except OSError:
            print("Could not remove temporary credential files; restrict access to the private work directory.",
                  file=sys.stderr)
            status = 1
        finally:
            for sig, handler in handlers.items():
                signal.signal(sig, handler)
    return 130 if interrupted else status


def run_demo(a, work, begin_cleanup):
    scenario = SCENARIOS[a.scenario]
    profile, objective, context = scenario.profile, scenario.objective, scenario.context
    review = "configured on existing service" if a.test_only else a.review
    started_ms = time.time_ns() // 1_000_000
    started_monotonic_ns = time.monotonic_ns()
    started_utc = datetime.fromtimestamp(started_ms / 1000, timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
    os.umask(0o077)
    os.environ["no_proxy"] = ",".join(filter(None, (os.getenv("no_proxy", os.getenv("NO_PROXY", "")), "127.0.0.1")))
    base = f"http://127.0.0.1:{a.port}"
    client = None
    credentials = set()
    db = "atg-demo-" + secrets.token_hex(6)
    env = os.environ.copy()
    env = {key: value for key, value in env.items() if not key.startswith("ATG_")
           and key not in {"ENMAAS_API_KEY", "OPENAI_API_KEY", "RHAI_API_KEY", "POSTGRES_PASSWORD"}}

    def podman(*args, **kwargs):
        if not kwargs.get("capture_output"):
            kwargs.setdefault("stdout", subprocess.DEVNULL)
            kwargs.setdefault("stderr", subprocess.DEVNULL)
        return subprocess.run(["podman", *args], cwd=ROOT, env=kwargs.pop("env", env), check=True,
                              timeout=kwargs.pop("timeout", 60), **kwargs)

    controller = container = None
    database_ready = False
    state = {}
    cidfile = work / "postgres.cid"
    status = 1
    result_rows = None
    failed_operations = []

    def start_owned_stack():
        nonlocal container, controller, client, database_ready
        if a.credential_file:
            keyfile = a.credential_file.resolve(strict=True)
            if (a.credential_file.is_symlink() or keyfile.is_relative_to(ROOT) or not keyfile.is_file()
                    or keyfile.stat().st_mode & 0o077 or keyfile.stat().st_size > 16384):
                raise ValueError("provider key must be a bounded private regular file outside the checkout")
            model_key = keyfile.read_text().strip()
        else:
            model_key = (os.environ.get(a.credential_env) if a.credential_env else None) or getpass.getpass("Approved model API key: ")
        if not model_key or any(c.isspace() for c in model_key):
            raise ValueError("provider key must be nonempty and contain no whitespace")
        credentials.add(model_key)
        (work / "model-key").write_text(model_key)
        token = secrets.token_hex(24)
        credentials.add(token)
        (work / "control-token").write_text(token + "\n")
        policy = json.loads((ROOT / "workers/generation/policy-pydantic.example.json").read_text())
        policy["model"].update(endpoint=a.model_endpoint, name=a.model_id, **a.model_settings)
        policy["limits"].update(timeout_seconds=600, max_requests=2 if a.retry_gateway_errors else 1, max_output_tokens=32768)
        (work / "policy.json").write_text(json.dumps(policy, indent=2) + "\n")
        for filename, args in (("atg-revision.txt", ["git", "rev-parse", "HEAD"]),
                               ("atg-worktree.diff", ["git", "diff", "--binary", "HEAD"])):
            with (work / filename).open("wb") as output:
                subprocess.run(args, cwd=ROOT, env=env, stdout=output, stderr=subprocess.DEVNULL, check=True)
        if not a.skip_build:
            with (work / "build.log").open("wb") as output:
                subprocess.run(["make", "-C", "services/control", "build"], cwd=ROOT, env=env,
                               stdout=output, stderr=subprocess.STDOUT, check=True, timeout=600)
                podman("build", "--pull=missing", "-t", a.maven_image, "-f", str(JAVA / "Containerfile"), str(JAVA),
                       stdout=output, stderr=subprocess.STDOUT, timeout=900)
                podman("build", "--pull=missing", "--build-arg",
                       "PYTHON_BASE=docker.io/library/python@sha256:935c3c5b12357a7e10caa9c1e6ca5692344d97cf229832ef584be2cec9fc03df",
                       "--build-arg", "HARNESS=pydantic_ai", "-t", a.generation_image,
                       "-f", "workers/generation/Containerfile", ".", stdout=output, stderr=subprocess.STDOUT, timeout=900)
        with (work / "images.txt").open("w") as output:
            podman("image", "inspect", "--format", "{{.Id}}", a.maven_image, a.generation_image, stdout=output)
        binary = ROOT / "services/control/bin/atg-control"
        (work / "controller.sha256").write_text(hashlib.sha256(binary.read_bytes()).hexdigest() + "\n")
        podman("run", "--rm", "--network", "none", "--env", "ATG_GENERATION_ADAPTER=java-junit-v1",
               "--entrypoint", "python", a.generation_image, "-m", "atg_generation_worker", "probe")
        db_password = secrets.token_hex(24)
        credentials.add(db_password)
        container = podman("run", "--detach", "--cidfile", str(cidfile), "--name", db,
                           "-p", "127.0.0.1::5432", "-e", "POSTGRES_USER=atg",
                           "-e", "POSTGRES_DB=atg", "-e", "POSTGRES_PASSWORD",
                           "docker.io/library/postgres:17.6@sha256:00bc86618629af00d2937fdc5a5d63db3ff8450acf52f0636ec813c7f4902929",
                           capture_output=True, text=True, env=dict(env, POSTGRES_PASSWORD=db_password)).stdout.strip()
        db_port = int(podman("port", container, "5432/tcp", capture_output=True, text=True).stdout.strip().rsplit(":", 1)[1])
        for _ in range(30):
            try:
                podman("exec", container, "pg_isready", "-h", "127.0.0.1", "-U", "atg", stdout=subprocess.DEVNULL, timeout=5)
                break
            except subprocess.CalledProcessError:
                time.sleep(1)
        else:
            raise RuntimeError("disposable PostgreSQL did not become ready")
        database_ready = True
        if a.verbose:
            print("Setup: disposable PostgreSQL is ready.", flush=True)
        client = Client(base, token)
        control_env = dict(env, ATG_MODE="local-development", ATG_LISTEN_ADDR=f"127.0.0.1:{a.port}",
                           ATG_DATABASE_URL=f"postgresql://atg:{db_password}@127.0.0.1:{db_port}/atg?sslmode=disable",
                           ATG_ARTIFACT_ROOT=str(work / "artifacts"), ATG_LOCAL_PROFILE=str(work / profile),
                           ATG_LOCAL_ENGINE="podman", ATG_LOCAL_IMAGE=a.maven_image, ATG_DEVELOPMENT_BEARER_TOKEN=token,
                           ATG_LOCAL_INPUT_MODE="model_generation", ATG_ALLOW_MODEL_CALLS="true",
                           ATG_GENERATION_POLICY=str(work / "policy.json"), ATG_GENERATION_IMAGE=a.generation_image,
                           ATG_GENERATION_CREDENTIAL_FILE=str(work / "model-key"), ATG_GENERATION_MAX_ATTEMPTS=a.max_attempts,
                           ATG_GENERATION_REVIEW_GATE_MODE=a.review, ATG_DEVELOPMENT_REVIEWER_ID=os.getenv(
                               "ATG_DEVELOPMENT_REVIEWER_ID", "local-validation-service"),
                           ATG_DEVELOPMENT_REVIEWER_ROLE=os.getenv("ATG_DEVELOPMENT_REVIEWER_ROLE", "reviewer"),
                           ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF=os.getenv(
                               "ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF", "local-development-validation"),
                           ATG_LOCAL_ADMISSION_REQUESTER_ID="local-demo-service", ATG_LOCAL_ADMISSION_TENANT_ID="local-demo",
                           ATG_LOCAL_ADMISSION_AUTHORIZATION_REF="local-development-validation")
        with (work / "controller.log").open("w") as log:
            controller = subprocess.Popen([binary], cwd=ROOT, env=control_env,
                                          stdout=log, stderr=subprocess.STDOUT)
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline and controller.poll() is None:
            try:
                if client.json("/health/ready")["status"] == "ready" and controller.poll() is None:
                    break
            except URLError:
                pass
            time.sleep(1)
        else:
            raise RuntimeError("controller did not become ready; see controller.log")
        if a.review == "manual":
            print(f"Use the manual review API at {base}; token file: {work / 'control-token'}", flush=True)
        if a.verbose:
            print(f"Setup: controller is ready; images: {a.maven_image}, {a.generation_image}.", flush=True)

    try:
        if a.test_only:
            token = os.getenv("ATG_DEVELOPMENT_BEARER_TOKEN", "")
            credentials.add(token)
            client = Client(base, token)
        else:
            with socket.socket() as sock:
                sock.bind(("127.0.0.1", a.port))
        for path in [JAVA / profile, HARNESS / objective] + ([HARNESS / context] if context else []):
            shutil.copyfile(path, work / path.name)
        if not a.test_only:
            start_owned_stack()
        if a.verbose:
            statement = json.loads((work / objective).read_text())["statement"]
            statement = " ".join(statement.split())
            if not any(value and value in statement for value in credentials):
                print(f"Objective: {statement[:500]}{'...' if len(statement) > 500 else ''}", flush=True)
            configured = json.loads((work / profile).read_text())
            pair = configured.get("execution_pair") or {}
            pins = "; ".join(f"{role}: {commit}" for role, commit in (
                ("base", pair.get("base_commit")), ("candidate", pair.get("candidate_commit")),
                ("target", configured.get("commit") if not pair else None),
            ) if isinstance(commit, str) and re.fullmatch(r"[0-9a-f]{40}", commit) and not any(value and value in commit for value in credentials))
            if pins:
                print(f"Configured source: {pins}", flush=True)
            elapsed = (time.monotonic_ns() - started_monotonic_ns) / 1_000_000_000
            print(f"Setup elapsed: {elapsed:.1f} s; submitting the reviewed objective.", flush=True)
        status = verify_run(a, work, profile, objective, context, env, client, state, credentials)
        if status == 0:
            result_rows = verified_result(work, state.get("run_id"), a.verbose, scenario.differential_test_limit)
    except (OSError, ValueError, KeyError, TypeError, AttributeError, RuntimeError, subprocess.SubprocessError) as exc:
        status = status or 1
        print(f"Demo failed ({type(exc).__name__}); see retained logs if available.", file=sys.stderr)
    except KeyboardInterrupt:
        status = 130
    finally:
        begin_cleanup()
        # Unlink before fallible evidence capture and resource teardown. The main
        # finalizer also attempts this if cleanup itself is not reached.
        scrubbed = False
        try:
            remove_credentials(work)
            scrubbed = True
        except OSError:
            status = status or 1
        if container is None:
            try:
                with cidfile.open() as stream:
                    candidate = stream.read(66).strip()
                if re.fullmatch(r"[0-9a-f]{64}", candidate):
                    container = candidate
            except FileNotFoundError:
                pass
            except (OSError, ValueError):
                print("Could not read the disposable PostgreSQL container ID.", file=sys.stderr)
                status = status or 1
        run_id = state.get("run_id")
        if run_id and client:
            for suffix, filename in (("", "run.json"), ("/operations", "operations.json")):
                try:
                    data = client.call(f"/test-generation-runs/{run_id}{suffix}")
                    (work / filename).write_bytes(data)
                    if suffix and result_rows is None:
                        failed_operations = operation_failures(data)
                except (OSError, ValueError, TypeError, RecursionError):
                    print(f"Could not collect or interpret {filename}.", file=sys.stderr)
                    status = status or 1
        controller_stopped = False
        if not a.test_only and run_id and (work / "operations.json").is_file() and (work / "run.json").is_file():
            try:
                retain_outcome_summary(work, result_rows is not None)
            except (OSError, ValueError, KeyError, TypeError, AttributeError, RecursionError):
                print("Could not summarize provider and execution outcomes; see retained operation records.", file=sys.stderr)
                status = status or 1
        try:
            stop(controller)
            controller_stopped = True
        except (OSError, subprocess.SubprocessError):
            print("Controller cleanup failed.", file=sys.stderr)
            status = status or 1
        if run_id and not a.test_only:
            try:
                label = hashlib.sha256(run_id.encode()).hexdigest()
                workers = podman("ps", "-aq", "--filter", "label=io.lightpath.atg.run=" + label,
                                 capture_output=True, text=True).stdout.split()
                if workers:
                    if result_rows is None:
                        try:
                            retain_worker_diagnostics(podman, work, workers)
                        except OSError:
                            print("Could not save worker diagnostics", file=sys.stderr)
                    podman("rm", "-f", *workers, stdout=subprocess.DEVNULL)
            except (OSError, ValueError, subprocess.SubprocessError):
                print("Run worker cleanup failed.", file=sys.stderr)
                status = status or 1
        if container and not database_ready:
            try:
                retain_postgres_startup_log(podman, work, container)
                print("PostgreSQL did not become ready; see postgres-startup.log in Results.", file=sys.stderr)
            except (OSError, subprocess.SubprocessError):
                print("Could not retain disposable PostgreSQL startup logs.", file=sys.stderr)
            try:
                podman("rm", "-f", container, stdout=subprocess.DEVNULL)
            except (OSError, subprocess.SubprocessError):
                print(f"Database cleanup failed for {db}.", file=sys.stderr)
                status = status or 1
        elif container:
            try:
                with (work / "database.sql").open("wb") as output:
                    podman("exec", container, "pg_dump", "-U", "atg", "-d", "atg", stdout=output)
            except (OSError, subprocess.SubprocessError):
                print(f"Database export failed; left {db} running for recovery.", file=sys.stderr)
                status = status or 1
            else:
                try:
                    podman("stop", container, stdout=subprocess.DEVNULL)
                    podman("rm", container, stdout=subprocess.DEVNULL)
                except (OSError, subprocess.SubprocessError):
                    print(f"Database cleanup failed for {db}.", file=sys.stderr)
                    status = status or 1
        result_dir = None
        try:
            if not scrubbed or not controller_stopped:
                raise ValueError("evidence cannot be scanned safely")
            check_evidence(work, credentials)
        except (OSError, ValueError):
            print("Evidence withheld: credential removal, controller shutdown, or evidence scan did not pass.", file=sys.stderr)
            print(f"Unverified evidence remains private at {work}; do not share it without inspection.", file=sys.stderr)
            status = status or 1
        else:
            try:
                result_dir = save_results(work, a.scenario, started_ms)
            except (OSError, subprocess.SubprocessError):
                print(f"Evidence move failed; inspect {work}.", file=sys.stderr)
                status = status or 1
        if begin_cleanup():
            status = 130
            result_rows = None
        if result_rows is not None:
            print("PASS: demo verification succeeded" + ("; retention or cleanup failed" if status else ""))
        else:
            print("FAIL: demo verification interrupted" if status == 130 else "FAIL: demo verification did not pass")
            if "revision" in state:
                print(f"Last observed state: {state['status']} / {state['stage']} at run revision {state['revision']}")
            for kind, operation_state, outcome, diagnostic, retryable in failed_operations:
                explanation = explain_operation_failure(kind, operation_state, diagnostic, retryable)
                if explanation:
                    print(explanation)
                detail = f" (reported {outcome or 'failed'})" if operation_state == "completed" else ""
                print(f"Operation: {kind} / {operation_state}{detail}")
            if failed_operations and result_dir is not None:
                print("Recorded diagnostics: operations.json in the results directory.")
        display_run_id = run_id or "not obtained"
        if run_id and any(value and value in run_id for value in credentials):
            display_run_id = "withheld"
        print(f"Scenario: {a.scenario}; run: {display_run_id}; review: {review}")
        print(f"Started: {started_utc}")
        if result_rows is not None and result_dir is not None and not any(
                value and value in row for value in credentials for row in result_rows):
            print("\n".join(result_rows))
        print(f"Results: {result_dir or 'not published'}")
        elapsed_seconds = (time.monotonic_ns() - started_monotonic_ns) / 1_000_000_000
        print(f"Total elapsed: {elapsed_seconds:.1f} s")
    return status


if __name__ == "__main__":
    sys.exit(main())
