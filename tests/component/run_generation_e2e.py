"""Exercise real ATG workers with a deterministic HTTPS model fixture, not a provider."""

import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch

from scripts import deploy_test_atg as demo
from tests.component.fake_generation_model import MODEL, TEST_ID


def vacant_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def cleanup(*command):
    try:
        result = subprocess.run(command, check=False, timeout=30)
        if result.returncode:
            print(f"Warning: fixture cleanup exited {result.returncode}: {' '.join(command)}", file=sys.stderr)
    except (OSError, subprocess.TimeoutExpired) as exc:
        print(f"Warning: fixture cleanup did not finish: {exc}", file=sys.stderr)


def main():
    base_image = "localhost/atg-generation-pydantic-v8:local"
    image = "localhost/atg-generation-ci:" + secrets.token_hex(6)
    container = subprocess.check_output(["podman", "run", "--detach", "--network=bridge", "--entrypoint", "sleep",
                                         base_image, "1800"], text=True, timeout=60).strip()
    try:
        return run_fixture(container, base_image, image)
    finally:
        cleanup("podman", "rm", "-f", container)


def run_fixture(container, base_image, image):
    raw = subprocess.check_output(["podman", "inspect", "--format", "{{json .NetworkSettings.Networks}}", container], timeout=15)
    (network,) = json.loads(raw).values()
    host, port = network["IPAddress"], 8443
    if not host:
        raise RuntimeError("fixture container has no bridge IP")
    with tempfile.TemporaryDirectory(prefix="atg-generation-ci-") as directory:
        root = Path(directory)
        cert, key = root / "fixture.crt", root / "fixture.key"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                        "-subj", f"/CN={host}", "-addext", f"subjectAltName=IP:{host}",
                        "-keyout", key, "-out", cert], check=True, capture_output=True, timeout=30)
        # Only the public cert enters the disposable worker derivative. TLS remains enabled.
        context = root / "image"
        context.mkdir()
        (context / "fixture.crt").write_bytes(cert.read_bytes())
        (context / "Containerfile").write_text(f"""FROM {base_image}
USER 0
COPY fixture.crt /usr/local/share/ca-certificates/atg-fixture.crt
RUN update-ca-certificates
USER 65532:65532
""")
        subprocess.run(["podman", "build", "--pull=never", "-t", image, context], check=True, timeout=120)
        fixture = None
        try:
            source = Path(__file__).with_name("fake_generation_model.py")
            for entry in (cert, key, source):
                subprocess.run(["podman", "cp", entry, f"{container}:/tmp/{entry.name}"], check=True, timeout=15)
            fixture = subprocess.Popen(["podman", "exec", "--user", "0", container, "python", "/tmp/" + source.name,
                                        "--bind", host, "--port", str(port), "--cert", "/tmp/fixture.crt", "--key", "/tmp/fixture.key"])
            probe = "import httpx2; httpx2.get(" + repr(f"https://{host}:{port}/healthz") + ", timeout=2).raise_for_status()"
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline and fixture.poll() is None:
                try:
                    subprocess.run(["podman", "run", "--rm", "--network=bridge", "--http-proxy=false",
                                    "--entrypoint", "python", image, "-c", probe],
                                   check=True, capture_output=True, timeout=10)
                    break
                except subprocess.CalledProcessError as exc:
                    if time.monotonic() >= deadline:
                        raise RuntimeError("could not reach the fixture from the worker bridge") from exc
                    time.sleep(0.25)
            else:
                raise RuntimeError("deterministic model fixture did not start")

            objective = root / "fixture-objective.json"
            objective.write_text(json.dumps({"contract": "atg.objective", "version": "1.0",
                                             "objective_id": "ci-generation-fixture", "kind": "behavior",
                                             "priority": "medium", "statement": "Verify BalanceResponse returns the balance supplied at construction.",
                                             "acceptance": ["One deterministic JUnit test passes."], "evidence_refs": []}))
            credential = root / "fixture-token"
            credential.touch(mode=0o600)
            credential.write_text("fixture-only-not-a-provider-credential")
            reports = []
            retain = demo.save_results

            def record_results(*args):
                report = retain(*args)
                reports.append(report)
                return report

            with patch.dict(demo.SCENARIOS, {"ci-generation": demo.Scenario("profile-unit-online.json", str(objective))}), \
                    patch.dict(os.environ, {"ATG_GENERATION_REVIEW_GATE_MODE": "automatic",
                                            "ATG_DEVELOPMENT_REVIEWER_ID": "ci-reviewer"}), \
                    patch.object(demo, "save_results", side_effect=record_results):
                status = demo.main(["--scenario", "ci-generation", "--allow-model-calls", "--skip-build",
                                    "--model-endpoint", f"https://{host}:{port}/v1", "--model-id", MODEL,
                                    "--credential-file", str(credential), "--generation-image", image,
                                    "--port", str(vacant_port()), "--timeout-seconds", "900"])
            if status:
                return status
            summary = json.loads((reports[0] / "summary.json").read_text())
            run = json.loads((reports[0] / "run.json").read_text())["run"]
            admission = summary["admission"]
            expected = [(phase, "automatic", "ci-reviewer") for phase in ("analyze", "plan", "code")]
            if (admission["readiness"]["status"] != "ready"
                    or admission["result"]["platform_readiness_id"] != admission["readiness"]["readiness_id"]
                    or [(r["stage"], r["decision_mode"], r["reviewer_id"]) for r in summary["approvals"]] != expected
                    or run["reviews"][-1]["expected_test_ids"] != [TEST_ID]
                    or summary["test_outcomes"]["focused_tests"] != {"target": {"passed": 1, "assertion_failures": 0}}):
                raise RuntimeError("missing verified readiness, automatic reviews, or focused execution")
            def retained(ref):
                digest = ref.removeprefix("sha256:")
                return json.loads((reports[0] / "artifacts/sha256" / digest[:2] / digest[2:]).read_bytes())

            for review in run["reviews"]:
                evidence = retained(review["artifact_ref"])
                requests = retained(evidence["result_ref"])["provider_requests"]
                if len(requests) != 1 or requests[0].get("http_status") != 200 or requests[0]["request_bytes"] <= 0:
                    raise RuntimeError(f"missing HTTP observation for {review['stage']}")
            return 0
        finally:
            try:
                demo.stop(fixture)
            except (OSError, subprocess.SubprocessError) as exc:
                print(f"Warning: could not stop the fixture exec process: {exc}", file=sys.stderr)
            cleanup("podman", "image", "rm", image)


if __name__ == "__main__":
    sys.exit(main())
