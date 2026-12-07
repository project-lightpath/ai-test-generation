#!/usr/bin/env python3
"""Build, deploy, and verify the standalone ATG demo on loopback Podman."""

import argparse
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


@dataclass(frozen=True)
class Scenario:
    profile: str
    objective: str
    context: str | None = None
    required_review_mode: str | None = None


SCENARIOS = {
    "creditcheck": Scenario("profile-quality-credit-check-online.json", "creditcheck-objective.json"),
    "woodstox-inventory": Scenario("profile-unit-online.json", "woodstox-inventory-objective.json",
                                  "woodstox-inventory-context.json", required_review_mode="manual"),
}


def options(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--scenario", choices=SCENARIOS, default="creditcheck")
    p.add_argument("--dry-run", action="store_true", help="print configuration without credentials, builds, or deployment")
    p.add_argument("--allow-model-calls", action="store_true", help="authorize sending the pinned public app context to the selected model")
    p.add_argument("--skip-build", action="store_true", help="reuse existing binary and local images")
    p.add_argument("--test-only", action="store_true", help="submit the selected scenario to an existing configured loopback service")
    p.add_argument("--port", type=int, default=18081, help="local controller port; PostgreSQL uses an allocated port")
    p.add_argument("--timeout-seconds", type=int, default=1800, help="verifier timeout, including time spent in manual review")
    p.add_argument("--model-endpoint")
    p.add_argument("--model-id")
    p.add_argument("--maven-image")
    p.add_argument("--generation-image")
    p.add_argument("--credential-file", type=Path, help="existing private provider key file outside this checkout")
    a = p.parse_args(argv)
    required_review_mode = SCENARIOS[a.scenario].required_review_mode
    a.review = os.getenv("ATG_GENERATION_REVIEW_GATE_MODE", required_review_mode or "automatic")
    if a.test_only and (a.skip_build or any(value is not None for value in (
            a.credential_file, a.model_endpoint, a.model_id, a.maven_image, a.generation_image))):
        p.error("--test-only does not take build, image, model, or provider credential options")
    if not a.test_only:
        a.model_endpoint = a.model_endpoint if a.model_endpoint is not None else os.getenv("ATG_MODEL_ENDPOINT", "https://api.enmaas.devshift.net/v1")
        a.model_id = a.model_id if a.model_id is not None else os.getenv("ATG_MODEL_ID", "rits/deepseek-ai/DeepSeek-V4.1-Flash-1017")
        a.maven_image = a.maven_image if a.maven_image is not None else "localhost/atg-java17-maven-v3:local"
        a.generation_image = a.generation_image if a.generation_image is not None else "localhost/atg-generation-pydantic-v8:local"
        endpoint = urlsplit(a.model_endpoint)
        if (endpoint.scheme != "https" or not endpoint.hostname or endpoint.username is not None
                or endpoint.query or endpoint.fragment):
            p.error("model endpoint must be HTTPS without credentials, a query, or a fragment")
        if a.review not in {"automatic", "manual"}:
            p.error("ATG_GENERATION_REVIEW_GATE_MODE must be automatic or manual")
        if required_review_mode and a.review != required_review_mode:
            p.error(f"{a.scenario} requires {required_review_mode} artifact review")
    if not (1 <= a.port <= 65535 and 1 <= a.timeout_seconds <= 3600):
        p.error("port must be 1..65535 and timeout 1..3600 seconds")
    if not a.dry_run and not a.allow_model_calls:
        p.error("live execution requires --allow-model-calls")
    if not a.dry_run and not a.test_only and a.review == "manual" and not all(os.getenv("ATG_DEVELOPMENT_REVIEWER_" + field)
            for field in ("ID", "ROLE", "AUTHORIZATION_REF")):
        p.error("manual review requires ATG_DEVELOPMENT_REVIEWER_ID, _ROLE, and _AUTHORIZATION_REF")
    return a


def stop(process):
    if process is not None and process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def save_results(work, scenario, started_ms):
    for filename in ("model-key", "control-token"):
        (work / filename).unlink(missing_ok=True)
    parent = ROOT / "results" / scenario
    suffix = 0
    while True:
        target = parent / (str(started_ms) if not suffix else f"{started_ms}-{suffix}")
        subprocess.run(["git", "check-ignore", "-q", "--", str(target)], cwd=ROOT, check=True)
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


def verify_run(a, work, profile, objective, context, env, client, state):
    command = [sys.executable, "-u", str(ROOT / "scripts/validate_local_execution.py"), "--live-model", "--url", client.url,
               "--profile", str(work / profile), "--canonical-objective", str(work / objective),
               "--output", str(work / "summary.json"), "--timeout-seconds", str(a.timeout_seconds)]
    if context:
        command.extend(("--context-input", str(work / context)))
    required_review_mode = SCENARIOS[a.scenario].required_review_mode
    if required_review_mode:
        command.extend(("--require-review-mode", required_review_mode))
    verifier = subprocess.Popen(command, cwd=ROOT, env=dict(env, ATG_DEVELOPMENT_BEARER_TOKEN=client.token),
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    try:
        with verifier.stdout as lines, (work / "verifier.log").open("w") as log:
            for line in lines:
                log.write(line)
                log.flush()
                try:
                    event = json.loads(line)
                except ValueError:
                    if line.startswith("local execution validation failed:"):
                        print(line, end="", file=sys.stderr, flush=True)
                    continue
                if not isinstance(event, dict):
                    continue
                candidate = event.get("run_id")
                if isinstance(candidate, str) and RUN_ID.fullmatch(candidate) and state.get("run_id") != candidate:
                    state["run_id"] = candidate
                    print(f"Run: {candidate}", flush=True)
                if isinstance(event.get("revision"), int):
                    state.update(status=event["status"], stage=event["stage"], revision=event["revision"])
                    stage = event.get("review_stage") or {
                        "final_verify": "rerun baseline and accepted tests",
                        "publish_patch": "finalize local patch and evidence",
                    }.get(event["stage"], event["stage"])
                    print(f"  {event['status']} | {stage} | run revision {event['revision']}", flush=True)
                    if event["status"] == "waiting_review" and (a.test_only or a.review == "manual"):
                        print("  Inspect the checkpoint artifact and submit a review from another terminal.", flush=True)
        return verifier.wait()
    finally:
        stop(verifier)


def verified_result(work, run_id):
    summary = json.loads((work / "summary.json").read_text())
    if summary["status"] != "completed" or not run_id or summary["run_id"] != run_id:
        raise ValueError("verifier summary does not identify the completed run")
    admission = summary["admission"]
    readiness = admission.get("readiness", {}).get("status", "not recorded")
    rows = [f"Admission: {admission['result']['status']}; platform readiness: {readiness}"]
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
    return rows


def explain_operation_failure(kind, state, diagnostic, retryable):
    code = diagnostic.split(";", 1)[0]
    if kind.startswith("generation:"):
        phase = kind.split(":", 1)[1].capitalize()
        if code == "harness_failed:schema_validation":
            return f"{phase} failed: the generation harness rejected structured output that did not match the expected schema."
        if code == "harness_failed:ModelServerError:http_502":
            return f"{phase} failed: the model endpoint returned HTTP 502. This does not establish that a new run will succeed."
        if code == "invalid_test_path":
            message = f"{phase}: the generated test path did not pass validation."
            if retryable is True:
                message += " The result was eligible for bounded repair; eligibility does not show that a retry ran or succeeded."
            return message
    if state == "unknown" and re.fullmatch(
            r"invalid (?:generation wrapper|worker protocol) status(?: after re-observation \((?:empty|unrecognized) response\))?", code):
        return "The controller could not determine the worker outcome from the status reply. This is not a known failure or authorization to redispatch."
    return None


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
    profile, objective, context = scenario.profile, scenario.objective, scenario.context
    review = "configured on existing service" if a.test_only else a.review
    print(f"Scenario: {a.scenario}; review: {review}; profile: {profile}; controller: 127.0.0.1:{a.port}", flush=True)
    if not a.test_only:
        print(f"Model: {a.model_id} at {a.model_endpoint}; {'reuse' if a.skip_build else 'build'} local images", flush=True)
    if a.dry_run:
        return 0

    started_ms = time.time_ns() // 1_000_000
    started_monotonic_ns = time.monotonic_ns()
    started_utc = datetime.fromtimestamp(started_ms / 1000, timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
    os.umask(0o077)
    os.environ["no_proxy"] = ",".join(filter(None, (os.getenv("no_proxy", os.getenv("NO_PROXY", "")), "127.0.0.1")))
    base = f"http://127.0.0.1:{a.port}"
    client = None
    if a.test_only:
        try:
            client = Client(base, os.getenv("ATG_DEVELOPMENT_BEARER_TOKEN", ""))
        except ValueError as exc:
            print(f"Demo failed: {exc}", file=sys.stderr)
            return 1
    else:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", a.port))
    work = Path(tempfile.mkdtemp(prefix="atg-deploy-test-", dir="/tmp"))
    db = "atg-demo-" + secrets.token_hex(6)
    env = os.environ.copy()
    env = {key: value for key, value in env.items() if not key.startswith("ATG_")
           and key not in {"ENMAAS_API_KEY", "OPENAI_API_KEY", "RHAI_API_KEY"}}

    def podman(*args, **kwargs):
        return subprocess.run(["podman", *args], cwd=ROOT, env=env, check=True, timeout=kwargs.pop("timeout", 60), **kwargs)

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
            model_key = os.environ.get("ENMAAS_API_KEY") or getpass.getpass("Approved model API key: ")
        if not model_key or any(c.isspace() for c in model_key):
            raise ValueError("provider key must be nonempty and contain no whitespace")
        (work / "model-key").write_text(model_key)
        del model_key
        token = secrets.token_hex(24)
        (work / "control-token").write_text(token + "\n")
        policy = json.loads((ROOT / "workers/generation/policy-pydantic.example.json").read_text())
        policy["model"].update(endpoint=a.model_endpoint, name=a.model_id)
        policy["limits"].update(timeout_seconds=600, max_requests=1, max_output_tokens=32768)
        (work / "policy.json").write_text(json.dumps(policy, indent=2) + "\n")
        for filename, args in (("atg-revision.txt", ["git", "rev-parse", "HEAD"]),
                               ("atg-worktree.diff", ["git", "diff", "--binary", "HEAD"])):
            with (work / filename).open("wb") as output:
                subprocess.run(args, cwd=ROOT, env=env, stdout=output, check=True)
        if not a.skip_build:
            subprocess.run(["make", "-C", "services/control", "build"], cwd=ROOT, env=env, check=True, timeout=600)
            podman("build", "--pull=missing", "-t", a.maven_image, "-f", str(JAVA / "Containerfile"), str(JAVA), timeout=900)
            podman("build", "--pull=missing", "--build-arg",
                   "PYTHON_BASE=docker.io/library/python@sha256:935c3c5b12357a7e10caa9c1e6ca5692344d97cf229832ef584be2cec9fc03df",
                   "--build-arg", "HARNESS=pydantic_ai", "-t", a.generation_image,
                   "-f", "workers/generation/Containerfile", ".", timeout=900)
        with (work / "images.txt").open("w") as output:
            podman("image", "inspect", "--format", "{{.Id}}", a.maven_image, a.generation_image, stdout=output)
        binary = ROOT / "services/control/bin/atg-control"
        (work / "controller.sha256").write_text(hashlib.sha256(binary.read_bytes()).hexdigest() + "\n")
        podman("run", "--rm", "--network", "none", "--env", "ATG_GENERATION_ADAPTER=java-junit-v1",
               "--entrypoint", "python", a.generation_image, "-m", "atg_generation_worker", "probe")
        container = podman("run", "--detach", "--cidfile", str(cidfile), "--name", db,
                           "-p", "127.0.0.1::5432", "-e", "POSTGRES_USER=atg",
                           "-e", "POSTGRES_DB=atg", "-e", "POSTGRES_PASSWORD=atg-disposable-only",
                           "docker.io/library/postgres:17.6", capture_output=True, text=True).stdout.strip()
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
        client = Client(base, token)
        control_env = dict(env, ATG_MODE="local-development", ATG_LISTEN_ADDR=f"127.0.0.1:{a.port}",
                           ATG_DATABASE_URL=f"postgresql://atg:atg-disposable-only@127.0.0.1:{db_port}/atg?sslmode=disable",
                           ATG_ARTIFACT_ROOT=str(work / "artifacts"), ATG_LOCAL_PROFILE=str(work / profile),
                           ATG_LOCAL_ENGINE="podman", ATG_LOCAL_IMAGE=a.maven_image, ATG_DEVELOPMENT_BEARER_TOKEN=token,
                           ATG_LOCAL_INPUT_MODE="model_generation", ATG_ALLOW_MODEL_CALLS="true",
                           ATG_GENERATION_POLICY=str(work / "policy.json"), ATG_GENERATION_IMAGE=a.generation_image,
                           ATG_GENERATION_CREDENTIAL_FILE=str(work / "model-key"), ATG_GENERATION_MAX_ATTEMPTS="1",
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

    try:
        for path in [JAVA / profile, HARNESS / objective] + ([HARNESS / context] if context else []):
            shutil.copyfile(path, work / path.name)
        if not a.test_only:
            start_owned_stack()
        status = verify_run(a, work, profile, objective, context, env, client, state)
        if status == 0:
            result_rows = verified_result(work, state.get("run_id"))
    except (OSError, ValueError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError) as exc:
        status = status or 1
        print(f"Demo failed: {exc}", file=sys.stderr)
    except KeyboardInterrupt:
        status = 130
    finally:
        if container is None and cidfile.is_file():
            candidate = cidfile.read_text().strip()
            if re.fullmatch(r"[0-9a-f]{64}", candidate):
                container = candidate
        run_id = state.get("run_id")
        if run_id and client:
            for suffix, filename in (("", "run.json"), ("/operations", "operations.json")):
                try:
                    data = client.call(f"/test-generation-runs/{run_id}{suffix}")
                    (work / filename).write_bytes(data)
                    if suffix and result_rows is None:
                        for op in json.loads(data).get("operations", []):
                            result = op.get("result")
                            if not isinstance(result, dict):
                                result = {}
                            outcome = result.get("status")
                            if op.get("state") != "completed" or outcome in ("failed", "blocked", "inconclusive") or result.get("Succeeded") is False:
                                failed_operations.append((op["kind"], op["state"], outcome,
                                                          op.get("diagnostic") or result.get("diagnostic") or result.get("Diagnostic"),
                                                          result.get("retryable")))
                except (OSError, ValueError) as exc:
                    print(f"Could not retain {filename}: {exc}", file=sys.stderr)
                    status = status or 1
        stop(controller)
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
            except (OSError, subprocess.SubprocessError) as exc:
                print(f"Run worker cleanup failed: {exc}", file=sys.stderr)
                status = status or 1
        if container and not database_ready:
            try:
                retain_postgres_startup_log(podman, work, container)
                print("PostgreSQL did not become ready; see postgres-startup.log in Results.", file=sys.stderr)
            except (OSError, subprocess.SubprocessError):
                print("Could not retain disposable PostgreSQL startup logs.", file=sys.stderr)
            try:
                podman("rm", "-f", container, stdout=subprocess.DEVNULL)
            except (OSError, subprocess.SubprocessError) as exc:
                print(f"Database cleanup failed for {db}: {exc}", file=sys.stderr)
        elif container:
            try:
                with (work / "database.sql").open("wb") as output:
                    podman("exec", container, "pg_dump", "-U", "atg", "-d", "atg", stdout=output)
            except (OSError, subprocess.SubprocessError) as exc:
                print(f"Database export failed: {exc}; left {db} running for recovery", file=sys.stderr)
                status = status or 1
            else:
                try:
                    podman("stop", container, stdout=subprocess.DEVNULL)
                    podman("rm", container, stdout=subprocess.DEVNULL)
                except (OSError, subprocess.SubprocessError) as exc:
                    print(f"Database cleanup failed: {exc}", file=sys.stderr)
                    status = status or 1
        result_dir = work
        try:
            result_dir = save_results(work, a.scenario, started_ms)
        except (OSError, subprocess.SubprocessError) as exc:
            print(f"Evidence move failed: {exc}; inspect {work}", file=sys.stderr)
            status = status or 1
        if result_rows is not None:
            print("PASS: demo verification succeeded" + ("; retention or cleanup failed" if status else ""))
        else:
            print("FAIL: demo verification interrupted" if status == 130 else "FAIL: demo verification did not pass")
            if "revision" in state:
                print(f"Last observed state: {state['status']} / {state['stage']} at run revision {state['revision']}")
            for kind, operation_state, outcome, diagnostic, retryable in failed_operations[-8:]:
                diagnostic = diagnostic or "no diagnostic recorded"
                explanation = explain_operation_failure(kind, operation_state, diagnostic, retryable)
                if explanation:
                    print(explanation)
                printable = "".join(c if c.isprintable() else " " for c in diagnostic[:240])
                detail = f" (reported {outcome or 'failed'})" if operation_state == "completed" else ""
                print(f"Operation: {kind} / {operation_state}{detail}: {printable}")
        print(f"Scenario: {a.scenario}; run: {run_id or 'not obtained'}; review: {review}")
        print(f"Started: {started_utc}")
        if result_rows is not None:
            print("\n".join(result_rows))
        print(f"Results: {result_dir}")
        elapsed_seconds = (time.monotonic_ns() - started_monotonic_ns) / 1_000_000_000
        print(f"Total elapsed: {elapsed_seconds:.1f} s")
    return status


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    sys.exit(main())
