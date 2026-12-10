"""Local-only Chat Completions fixture for the online Spring Boot PR E2E lane."""

import argparse
import json
import ssl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


MODEL = "atg-pr-generation-fixture"
REPOSITORY = "https://github.com/lzspangler/spring-boot-example-application"
COMMIT = "83b6f931c08071133678284548ff19b13f6f8db0"
PACKAGE = "com.redhat.lightwell.model.dto"
SOURCE_PATH = "src/main/java/" + PACKAGE.replace(".", "/") + "/BalanceResponse.java"
TEST_CLASS = "BalanceResponseGeneratedTest"
TEST_METHOD = "returnsConstructorBalance"
TEST_PATH = "src/test/java/" + PACKAGE.replace(".", "/") + f"/{TEST_CLASS}.java"
TEST_ID = f"{PACKAGE}.{TEST_CLASS}#{TEST_METHOD}"
FINDING_ID = "constructor-balance"
EXPECTED_BEHAVIOR = "BalanceResponse.getBalance returns the BigDecimal supplied at construction."
MAX_REQUEST_BYTES = 8 * 1024 * 1024


def completion(payload):
    if payload["model"] != MODEL or payload.get("stream", False) is not False:
        raise ValueError("expected the non-streaming fixture model")
    (user_content,) = [message["content"] for message in payload["messages"] if message["role"] == "user"]
    (tool,) = payload["tools"]
    name = tool["function"]["name"]
    if tool["type"] != "function" or not isinstance(name, str) or not name or len(name) > 64:
        raise ValueError("expected one output function")

    # The worker sends prompt_bytes(task) as one JSON user message, not model instructions.
    prompt = json.loads(user_content)
    source = prompt["source"]
    if ((source["repository_url"], source["commit"]) != (REPOSITORY, COMMIT)
            or source.get("comparison_mode") != "single_revision" or source.get("finding_binding") is not True):
        raise ValueError("unexpected fixture source identity")
    phase = prompt["phase"]
    files = {file["path"]: file for file in source["files"]}
    if "pom.xml" not in files or TEST_PATH in files:
        raise ValueError("unexpected fixture discovery context")
    file = files[SOURCE_PATH]
    lines = file["content"].removesuffix("\n").split("\n")
    if phase == "analyze":
        if not all(line.startswith(f"{i}|") for i, line in enumerate(lines, 1)):
            raise ValueError("expected numbered Analyze context")
        lines = [line.split("|", 1)[1] for line in lines]
    lines = [line.strip() for line in lines]
    assignment = lines.index("this.balance = balance;") + 1
    getter = lines.index("public BigDecimal getBalance() {") + 1
    if lines[getter:getter + 2] != ["return balance;", "}"]:
        raise ValueError("unexpected fixture getter body")

    output = {"limitations": ["Deterministic fixture; no execution or approval is attested."]}
    if phase == "analyze":
        output.update(outcome="actionable", summary=EXPECTED_BEHAVIOR, facts=[{
            "claim": "The constructor stores the balance and getBalance returns it.",
            "citations": [
                {"file_id": file["file_id"], "start_line": assignment, "end_line": assignment},
                {"file_id": file["file_id"], "start_line": getter, "end_line": getter + 1},
            ],
        }], gaps=[], finding={"id": FINDING_ID, "behavior": EXPECTED_BEHAVIOR, "behavior_fact_refs": [1],
                              "expected_behavior": EXPECTED_BEHAVIOR, "expected_behavior_basis": "attributable",
                              "expected_fact_refs": [1]})
    elif phase == "plan":
        analysis = prompt["prior"]["analysis"]
        finding = analysis["finding"]
        if (analysis["outcome"] != "actionable" or finding["id"] != FINDING_ID
                or finding["expected_behavior"] != EXPECTED_BEHAVIOR):
            raise ValueError("unexpected prior fixture finding")
        output.update(finding_id=finding["id"], summary="Plan one plain JUnit balance round-trip test.", scenarios=[{
            "name": "returns the constructor balance",
            "source_paths": [SOURCE_PATH],
            "test_path": TEST_PATH,
            "test_level": "unit",
            "behavior": "BalanceResponse.getBalance returns the supplied BigDecimal.",
            "oracle": finding["expected_behavior"],
            "test_ids": [TEST_ID],
            "target_symbols": [f"{PACKAGE}.BalanceResponse#getBalance"],
            "expected_outcomes": {"base": "pass"},
        }])
    elif phase == "code":
        output.update(summary="Add one plain JUnit balance round-trip test.", suggested_test_ids=[TEST_ID], files=[{
            "path": TEST_PATH,
            "content": f"""package {PACKAGE};

import java.math.BigDecimal;
import java.time.LocalDateTime;
import org.junit.jupiter.api.Test;
import static org.junit.jupiter.api.Assertions.assertEquals;

class {TEST_CLASS} {{
    @Test
    void {TEST_METHOD}() {{
        BigDecimal balance = new BigDecimal("12.34");
        BalanceResponse response = new BalanceResponse(7L, "example", balance,
                LocalDateTime.of(2026, 1, 1, 0, 0));
        assertEquals(balance, response.getBalance());
    }}
}}
""",
        }])
    else:
        raise ValueError("unsupported fixture phase")

    return {
        "id": f"chatcmpl-fixture-{phase}", "object": "chat.completion", "created": 1, "model": MODEL,
        "choices": [{
            "index": 0,
            "message": {"role": "assistant", "content": None, "tool_calls": [{
                "id": f"call-fixture-{phase}", "type": "function", "function": {
                    "name": name,
                    "arguments": json.dumps({"status": "completed", "output": output, "diagnostic": ""}),
                },
            }]},
            "finish_reason": "tool_calls",
        }],
        "usage": {"prompt_tokens": 100, "completion_tokens": 40, "total_tokens": 140},
    }


class Handler(BaseHTTPRequestHandler):
    timeout = 10

    def log_message(self, *_):
        # Never log request lines, headers, or prompt contents.
        pass

    def respond(self, status, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/healthz":
            self.respond(200, {"status": "ok"})
        else:
            self.respond(404, {"error": {"message": "unknown fixture path"}})

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.respond(404, {"error": {"message": "unknown fixture path"}})
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= MAX_REQUEST_BYTES or self.headers.get("Transfer-Encoding"):
                raise ValueError("invalid fixture request length")
        except ValueError:
            self.respond(400, {"error": {"message": "expected a bounded Content-Length body"}})
            return
        try:
            raw = self.rfile.read(length)
            if len(raw) != length:
                raise ValueError("incomplete fixture request")
            reply = completion(json.loads(raw))
        except (ValueError, TypeError, KeyError, AttributeError, RecursionError, TimeoutError):
            self.respond(400, {"error": {"message": "request does not match the generation fixture"}})
            return
        self.respond(200, reply)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bind", default="127.0.0.1", help="listener address; use a private runner interface for OCI")
    parser.add_argument("--port", type=int, default=18082)
    parser.add_argument("--cert", help="TLS server certificate PEM; required by the Go controller policy")
    parser.add_argument("--key", help="TLS server private key PEM")
    args = parser.parse_args()
    if bool(args.cert) != bool(args.key):
        parser.error("--cert and --key must be provided together")
    if not args.cert and args.bind != "127.0.0.1":
        parser.error("non-loopback binding requires --cert and --key")
    with ThreadingHTTPServer((args.bind, args.port), Handler) as server:
        scheme = "http"
        if args.cert:
            tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            tls.load_cert_chain(args.cert, args.key)
            server.socket = tls.wrap_socket(server.socket, server_side=True, do_handshake_on_connect=False)
            scheme = "https"
        print(f"Fixture ready: {scheme}://{args.bind}:{server.server_port}/v1 (model {MODEL})", flush=True)
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass


if __name__ == "__main__":
    main()
