#!/usr/bin/env python3
"""Probe a provider or replay one retained generation task without deploying ATG."""

import argparse
import getpass
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import selectors
import subprocess
import sys
import time

if __package__:
    from . import deploy_test_atg as demo
else:
    import deploy_test_atg as demo

# Use the checked-out worker protocol without installing a model SDK on the host.
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "services/generation-worker/src"))
try:
    from atg_generation_worker.adapter_registry import resolve_adapter
    from atg_generation_worker.protocol import MAX_TASK_BYTES, validate_result, validate_task
finally:
    sys.path.pop(0)

ADAPTER = "java-junit-v1"


def read_bounded(path):
    with path.open("rb") as stream:
        data = stream.read(MAX_TASK_BYTES + 1)
    if len(data) > MAX_TASK_BYTES:
        raise ValueError("input exceeds replay size limit")
    return data


def retain_input(bundle, phase, operation_key):
    def artifact(ref):
        if not isinstance(ref, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", ref):
            raise ValueError("invalid retained artifact reference")
        digest = ref[7:]
        data = read_bounded(bundle / "artifacts/sha256" / digest[:2] / digest[2:])
        if hashlib.sha256(data).hexdigest() != digest:
            raise ValueError("retained artifact digest mismatch")
        return json.loads(data)

    run_id = json.loads(read_bounded(bundle / "run.json"))["run"]["run_id"]
    operations = json.loads(read_bounded(bundle / "operations.json"))["operations"]
    matches = [op for op in operations if op["kind"] == "generation:" + phase
               and isinstance(op.get("result"), dict) and op["result"].get("artifact_ref")
               and (operation_key is None or op["key"] == operation_key)]
    if len(matches) != 1:
        raise ValueError("expected one retained operation; use --operation-key to disambiguate")
    ref = artifact(matches[0]["result"]["artifact_ref"])["task_ref"]
    task = artifact(ref)
    if task["phase"] != phase or task["run_id"] != run_id or task["harness"] != "pydantic_ai":
        raise ValueError("retained task does not match the requested run, phase, or harness")
    return task, {"original_run_id": run_id, "original_task_ref": ref, "operation_key": matches[0]["key"]}


def synthetic_input():
    source = "package example;\nfinal class Balance { int value() { return 7; } }\n"
    digest = lambda text: "sha256:" + hashlib.sha256(text.encode()).hexdigest()
    return {"schema_version": "1", "attempt": 1, "phase": "analyze", "harness": "pydantic_ai",
            "objective": "State the integer returned by Balance.value and cite the supplied source line.",
            "profile_digest": digest("synthetic probe"),
            "source": {"repository_url": "https://example.invalid/probe.git", "commit": "0" * 40,
                       "tree_id": "synthetic", "artifact_ref": digest(source), "files": [
                           {"path": "src/main/java/example/Balance.java", "digest": digest(source), "content": source}]},
            "prior": {}, "limits": {"timeout_seconds": 60, "max_requests": 1, "max_output_tokens": 2048,
                                      "max_context_bytes": 8192, "max_output_bytes": 16384}}


def collect_worker_output(command, payload, env, limit, timeout):
    deadline = time.monotonic() + timeout
    output = bytearray()
    pending = memoryview(payload)
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, bufsize=0, env=env) as process, selectors.DefaultSelector() as selector:
        try:
            # Drain stdout while sending stdin: a child can write before it reads.
            for pipe, event in ((process.stdin, selectors.EVENT_WRITE), (process.stdout, selectors.EVENT_READ)):
                os.set_blocking(pipe.fileno(), False)
                selector.register(pipe, event)
            while selector.get_map():
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise subprocess.TimeoutExpired(command, timeout)
                for key, event in selector.select(remaining):
                    try:
                        if event == selectors.EVENT_WRITE:
                            try:
                                pending = pending[os.write(key.fd, pending[:65536]):]
                            except BrokenPipeError:
                                pending = pending[:0]
                            if pending:
                                continue
                        else:
                            chunk = os.read(key.fd, min(65536, limit - len(output) + 1))
                            if chunk:
                                if len(chunk) > limit - len(output):
                                    raise ValueError("worker stdout exceeds output limit")
                                output.extend(chunk)
                                continue
                    except BlockingIOError:
                        continue
                    selector.unregister(key.fileobj)
                    key.fileobj.close()
            if process.wait(timeout=max(0, deadline - time.monotonic())):
                raise ValueError("worker returned no usable result")
        except BaseException:
            process.kill()
            raise
    return bytes(output)


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--model-config", required=True, type=Path, help="explicit nonsecret config; ignores model environment overrides")
    p.add_argument("--allow-model-calls", action="store_true", required=True)
    p.add_argument("--image", default="localhost/atg-generation-pydantic-v8:local", help="already-built generation image")
    p.add_argument("--results", type=Path, required=True, help="new output directory outside the original run bundle")
    p.add_argument("--bundle", type=Path, help="retained run; omit for a synthetic compatibility probe")
    p.add_argument("--phase", choices=("analyze", "plan", "code"))
    p.add_argument("--operation-key")
    p.add_argument("--single-request", action="store_true", help="cap the probe at one provider request, including replay")
    args = p.parse_args(argv)
    if bool(args.bundle) != bool(args.phase) or (args.operation_key and not args.bundle):
        p.error("--bundle and --phase must be supplied together")
    destination = args.results.resolve()
    if args.bundle and destination.is_relative_to(args.bundle.resolve()):
        p.error("results cannot be written into the original bundle")
    try:
        # Reuse the wrapper's model validation; explicitly pin the values from the selected file.
        config = json.loads(read_bounded(args.model_config))
        model_args = demo.options(["--dry-run", "--model-config", str(args.model_config),
                                   "--model-endpoint", config["endpoint"], "--model-id", config["name"]])
        model = {"provider": "openai_compatible", "endpoint": model_args.model_endpoint,
                 "name": model_args.model_id, **model_args.model_settings}
        task, metadata = (retain_input(args.bundle, args.phase, args.operation_key) if args.bundle
                          else (synthetic_input(), {"synthetic": True}))
        if args.single_request:
            metadata["original_max_requests"] = task["limits"]["max_requests"]
            task = {**task, "limits": {**task["limits"], "max_requests": 1}}
        identifier = "phase-probe-" + secrets.token_hex(12)
        policy = {"model": model, "limits": task["limits"], "harness": task["harness"]}
        task.update(job_id=identifier, run_id=identifier, model=model,
                    policy_digest="sha256:" + hashlib.sha256(json.dumps(policy, sort_keys=True).encode()).hexdigest())
        raw = json.dumps(task, separators=(",", ":"), ensure_ascii=False).encode()
        task, request_digest = validate_task(raw)
        adapter = resolve_adapter(ADAPTER)
        credential = (os.getenv(model_args.credential_env) if model_args.credential_env else None) or getpass.getpass("Approved model API key: ")
        if not credential or len(credential) > 4096 or any(ord(c) < 33 or ord(c) == 127 for c in credential):
            raise ValueError("invalid provider credential")
        destination.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        destination.mkdir(mode=0o700)
        env = {name: value for name, value in os.environ.items() if name in (
            "PATH", "HOME", "XDG_RUNTIME_DIR", "CONTAINER_HOST", "CONTAINER_CONNECTION", "SSH_AUTH_SOCK")}
        # Only stdin carries the task and key. There are no host mounts or generated test execution.
        name = identifier
        try:
            result_raw = collect_worker_output([
                "podman", "run", "--rm", "--name", name, "--pull=never", "--interactive", "--log-driver=none",
                "--network=bridge", "--http-proxy=false", "--read-only", "--image-volume=ignore",
                "--user=65532:65532", "--cap-drop=ALL", "--security-opt=no-new-privileges",
                "--pids-limit=128", "--memory=1g", "--memory-swap=1g", "--cpus=1", "--unsetenv-all",
                "--env=PATH=/usr/local/bin:/usr/bin:/bin", f"--env=ATG_GENERATION_ADAPTER={ADAPTER}",
                "--tmpfs=/work:rw,nosuid,nodev,noexec,size=64m,mode=1777", "--entrypoint=/bin/sh", args.image,
                "-ec", 'umask 077; IFS= read -r key; printf "%s" "$key" > /work/key; unset key; '
                'exec python -m atg_generation_worker run --allow-model-calls --credential-file /work/key'],
                credential.encode() + b"\n" + raw, env, task["limits"]["max_output_bytes"],
                task["limits"]["timeout_seconds"] + 30)
            result = validate_result(result_raw, task, request_digest, adapter)
            if (credential.encode() in result_raw or any(
                    json.dumps(credential, ensure_ascii=ascii_only)[1:-1] in json.dumps(result, ensure_ascii=ascii_only)
                    for ascii_only in (True, False))):
                raise ValueError("worker returned no usable or credential-free result")
            (destination / "result.json").write_bytes(result_raw)
            metadata.update(phase=task["phase"], model=model, limits=task["limits"],
                            request_digest=result["request_digest"], status=result["status"],
                            provider_requests=result.get("provider_requests"), execution="not_run")
            (destination / "summary.json").write_text(json.dumps(metadata, indent=2) + "\n")
            print(f"{task['phase']}: {result['status']}; execution not run. Results: {destination}")
            return 0 if result["status"] == "completed" else 1
        finally:
            subprocess.run(["podman", "rm", "-f", "--ignore", name], env=env,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=15, check=True)
    except (OSError, ValueError, KeyError, TypeError, AttributeError, RecursionError, subprocess.SubprocessError):
        p.exit(1, "Generation probe failed: check supplied config, evidence, and local worker image.\n")


if __name__ == "__main__":
    raise SystemExit(main())
