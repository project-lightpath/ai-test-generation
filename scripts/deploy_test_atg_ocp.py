#!/usr/bin/env python3
"""Run ATG verification against an explicitly selected OpenShift service."""

import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time


ROOT = Path(__file__).resolve().parents[1]
DNS_LABEL = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")


def arguments(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True, help="exact active OpenShift kubeconfig context")
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--service", required=True, help="ATG Service name")
    parser.add_argument("--service-port", type=int, default=8080)
    parser.add_argument("--timeout-seconds", type=int, default=1800)
    parser.add_argument("--deployment-timeout-seconds", type=int, default=600,
                        help="maximum Helm wait for a disposable ATG deployment")
    parser.add_argument("--dry-run", action="store_true")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--allow-model-calls", action="store_true", help="run the live verifier; use only with an approved provider and budget")
    mode.add_argument("--fixture-bundle", type=Path, help="verified Spring bundle already seeded in the selected deployment")
    parser.add_argument("--scenario", help="live verifier scenario (default: creditcheck)")
    parser.add_argument("--caller-service-account", help="fixture caller with execution-pair access")
    parser.add_argument("--audience", help="fixture caller token audience (default: atg-api)")
    parser.add_argument("--values", type=Path, help="install the ATG lab chart under --service using existing external dependencies")
    args = parser.parse_args(argv)
    for name in (args.namespace, args.service, args.caller_service_account or "valid"):
        if not DNS_LABEL.fullmatch(name):
            parser.error("namespace, service and service account must be DNS labels")
    if not 1 <= args.service_port <= 65535 or args.timeout_seconds <= 0 or not 60 <= args.deployment_timeout_seconds <= 1800:
        parser.error("invalid service port or timeout")
    if args.allow_model_calls and (args.caller_service_account or args.audience):
        parser.error("live generation uses the configured caller identity and ATG_DEVELOPMENT_BEARER_TOKEN")
    if args.fixture_bundle and (not args.caller_service_account or args.scenario):
        parser.error("fixture mode requires --caller-service-account and does not accept --scenario")
    return args


def run(*command, timeout=25):
    return subprocess.run(command, cwd=ROOT, stdout=subprocess.PIPE, text=True, check=True, timeout=timeout).stdout.strip()


def request(port, path, *, method="GET", headers=None, body=None):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    try:
        connection.request(method, path, body=body, headers=headers or {})
        response = connection.getresponse()
        data = response.read(4 * 1024 * 1024 + 1)
        if len(data) > 4 * 1024 * 1024:
            raise RuntimeError("ATG response exceeds the evidence limit")
        return response.status, data
    finally:
        connection.close()


def wait_for_forward(process, path):
    deadline = time.monotonic() + 25
    while time.monotonic() < deadline and process.poll() is None:
        match = re.search(r"Forwarding from 127\.0\.0\.1:(\d+) ->", path.read_text())
        if match:
            return int(match[1])
        time.sleep(0.2)
    raise RuntimeError("OpenShift port-forward did not become ready")


def verify_fixture(args, oc, port, evidence):
    raw = (args.fixture_bundle / "request.json").read_bytes()
    expected = json.loads(raw)
    token = run(*oc, "create", "token", args.caller_service_account, "--audience=" + (args.audience or "atg-api"),
                "--duration=3600s")
    if not token:
        raise RuntimeError("fixture caller token was not issued")
    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json",
               "Idempotency-Key": "ocp-smoke-" + hashlib.sha256(raw).hexdigest()}
    status, data = request(port, "/execution-pairs", method="POST", headers=headers, body=raw)
    (evidence / "submit.json").write_bytes(data)
    if status not in (200, 201, 202):
        raise RuntimeError(f"execution pair submission failed (HTTP {status}); see submit.json")
    pair = json.loads(data)
    pair_id = pair["pair_id"]
    if not DNS_LABEL.fullmatch(pair_id) or pair.get("run_id") != expected["run_id"]:
        raise RuntimeError("unexpected pair identity in submission response")
    deadline = time.monotonic() + args.timeout_seconds
    while True:
        status, data = request(port, "/execution-pairs/" + pair_id, headers=headers)
        (evidence / "pair.json").write_bytes(data)
        if status != 200:
            raise RuntimeError(f"execution pair lookup failed (HTTP {status})")
        pair = json.loads(data)
        if pair.get("pair_id") != pair_id or pair.get("run_id") != expected["run_id"]:
            raise RuntimeError("unexpected pair identity in status response")
        tasks = [pair[role + "_task"] for role in ("base", "candidate")]
        if all(task["status"] == "completed" for task in tasks):
            if not all(task.get("attempt_count") == 1 and re.fullmatch(r"sha256:[a-f0-9]{64}",
                       (task.get("execution_result") or {}).get("digest", "")) for task in tasks):
                raise RuntimeError("expected one attempt and a final result reference per subject")
            break
        if any(task["status"] in {"failed", "blocked", "not_reached", "cancelled", "superseded"} for task in tasks):
            raise RuntimeError("execution did not pass; see pair.json")
        if time.monotonic() >= deadline:
            raise RuntimeError("fixture timed out; polling did not cancel the run")
        time.sleep(2)
    print(f"PASS: {pair_id} completed with one attempt per subject and final result references.")


def verify_live(args, port, token):
    # The typed not-found response proves the route and caller without submitting a run.
    status, data = request(port, "/test-generation-runs/ocp-oneshot-capability-probe",
                           headers={"Authorization": "Bearer " + token})
    try:
        available = status == 404 and json.loads(data) == {"error": "run_not_found"}
    except ValueError:
        available = False
    if not available:
        raise RuntimeError(f"generation API is unavailable or unauthorized (HTTP {status}); no model run submitted")
    return subprocess.call([sys.executable, "scripts/deploy_test_atg.py", "--test-only", "--allow-model-calls",
                            "--scenario", args.scenario or "creditcheck", "--port", str(port),
                            "--timeout-seconds", str(args.timeout_seconds)], cwd=ROOT)


def main(argv=None):
    args = arguments(argv)
    mode = "live generation" if args.allow_model_calls else "catalog fixture"
    print(f"OpenShift {mode}: {args.context}, {args.namespace}/svc/{args.service}", flush=True)
    if args.dry_run:
        return 0
    token = os.getenv("ATG_DEVELOPMENT_BEARER_TOKEN", "")
    if args.allow_model_calls and not token:
        raise RuntimeError("set ATG_DEVELOPMENT_BEARER_TOKEN for the configured generation service")
    if args.fixture_bundle:
        # Validate required inputs before attempting any install.
        raw = json.loads((args.fixture_bundle / "request.json").read_bytes())
        if raw.get("contract") != "atg.execution_pair_request" or raw.get("run_id") != "demo-run":
            raise RuntimeError("expected a Spring smoke bundle generated by TestSpringSmokeCatalogOffline")
    if run("oc", "config", "current-context") != args.context:
        raise RuntimeError("active context does not match --context")
    cluster = ("oc", "--context", args.context)
    run(*cluster, "whoami")
    nodes = json.loads(run(*cluster, "get", "nodes", "-o", "json"))["items"]
    operators = json.loads(run(*cluster, "get", "clusteroperators", "-o", "json"))["items"]
    if not nodes or not operators or any(
        not any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"]) for n in nodes
    ) or any(
        not {("Available", "True"), ("Degraded", "False")} <= {(c["type"], c["status"]) for c in op["status"]["conditions"]}
        for op in operators
    ):
        raise RuntimeError("OpenShift health preflight failed")
    oc = (*cluster, "-n", args.namespace)
    if args.values:
        run("helm", "upgrade", "--install", args.service, "deploy/standalone-atg", "--kube-context", args.context,
            "--namespace", args.namespace, "--values", str(args.values.resolve()), "--set-string", "fullnameOverride=" + args.service,
            "--wait", "--atomic", "--timeout", f"{args.deployment_timeout_seconds}s",
            timeout=args.deployment_timeout_seconds + 60)
    with tempfile.TemporaryDirectory(prefix="atg-ocp-forward-") as private:
        log = Path(private) / "forward.log"
        with log.open("w") as stream, subprocess.Popen(
            (*oc, "port-forward", "--address", "127.0.0.1", "service/" + args.service, f":{args.service_port}"),
            stdout=stream, stderr=subprocess.STDOUT,
        ) as forward:
            try:
                port = wait_for_forward(forward, log)
                if request(port, "/health/ready")[0] != 200:
                    raise RuntimeError("ATG health check failed")
                if args.allow_model_calls:
                    return verify_live(args, port, token)
                parent = ROOT / "results"
                parent.mkdir(exist_ok=True)
                evidence = Path(tempfile.mkdtemp(prefix="standalone-ocp-", dir=parent))
                print(f"Results: {evidence}", flush=True)
                verify_fixture(args, oc, port, evidence)
            finally:
                if forward.poll() is None:
                    forward.terminate()
                    try:
                        forward.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        forward.kill()
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        print(f"OpenShift verification failed: {error}", file=sys.stderr)
        sys.exit(1)
    except KeyboardInterrupt:
        sys.exit(130)
