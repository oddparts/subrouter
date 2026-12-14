#!/usr/bin/env python3
"""Run installed client telemetry against an isolated Subrouter and fake provider."""

import argparse
import base64
from collections import Counter
from contextlib import ExitStack
from gzip import decompress
import hmac
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import re
import signal
import socket
import subprocess
import tempfile
import threading
import time
from urllib.parse import urlencode
from uuid import uuid4

MODEL = "claude-sonnet-4-6"
ALIAS = "claude-sr.openai.gpt-5.4"
MAX_BODY = 2 << 20
CASES = (
    "parallel-left", "parallel-right", "resumed", "retry", "cancel",
    "pi-root", "root", "left", "right", "nested", "resume-child", "baseline",
)
SESSION_HEADERS = ("x-claude-code-session-id", "x-claude-session-id", "x-subrouter-session")
ID_HEADERS = ("x-client-request-id", "traceparent", *SESSION_HEADERS)
RESPONSE_IDS = ("request-id", "x-request-id", "x-subrouter-request-id")
OTEL_FIELDS = (
    "session.id", "prompt.id", "agent_id", "parent_agent_id", "request_id", "client_request_id",
)


def read_body(handler):
    size = int(handler.headers.get("content-length", "0"))
    if not 0 <= size <= MAX_BODY:
        raise ValueError("fixture request too large")
    return handler.rfile.read(size)


def session_body(body):
    metadata = body.get("metadata") or {}
    value = metadata.get("user_id")
    if isinstance(value, str) and value.startswith("{"):
        value = json.loads(value)
    if isinstance(value, dict):
        return value.get("session_id")
    if isinstance(value, str) and "_session_" in value:
        return value.rsplit("_session_", 1)[1]
    return None


def evidence(headers, names):
    return {name: headers[name] for name in names if headers.get(name)}


def available_tools(body):
    tools = {tool["name"]: tool for tool in body.get("tools", []) if tool.get("name")}
    for message in body.get("messages", []):
        if message.get("role") != "system" or not isinstance(message.get("content"), list):
            continue
        for block in message["content"]:
            if block.get("type") == "tool_addition":
                definition = block["tool"]["definition"]
                tools[definition["name"]] = definition
            elif block.get("type") == "tool_removal":
                tools.pop(block["tool"]["name"], None)
    return tools


def otel_records(payload):
    for resource in payload.get("resourceLogs", []):
        for scope in resource.get("scopeLogs", []):
            for record in scope.get("logRecords", []):
                attrs = {a["key"]: a["value"].get("stringValue") for a in record.get("attributes", [])}
                name = attrs.get("event.name") or record.get("body", {}).get("stringValue")
                if name in {"api_request", "api_error", "claude_code.api_request", "claude_code.api_error"}:
                    yield {
                        "kind": name.removeprefix("claude_code."),
                        **evidence(attrs, OTEL_FIELDS),
                        **evidence(record, ("traceId", "spanId")),
                    }


def otel_spans(payload):
    for resource in payload.get("resourceSpans", []):
        for scope in resource.get("scopeSpans", []):
            for span in scope.get("spans", []):
                yield evidence(span, ("traceId", "spanId", "parentSpanId"))


class FixtureServer(ThreadingHTTPServer):
    def __init__(self, role, router_port=None):
        super().__init__(("127.0.0.1", 0), Handler)
        self.role = role
        self.router_port = router_port
        self.rows = []
        self.spans = []
        self.errors = []
        self.lock = threading.Lock()
        self.cancel_started = threading.Event()

    @property
    def origin(self):
        return f"http://127.0.0.1:{self.server_port}"

    def handle_error(self, _request, _address):
        self.errors.append(self.role)

    def __enter__(self):
        threading.Thread(target=self.serve_forever, daemon=True).start()
        return self

    def __exit__(self, *_):
        self.shutdown()
        self.server_close()


class FixtureHTTPError(RuntimeError):
    def __init__(self, status):
        super().__init__(f"fixture management returned HTTP {status}")
        self.status = status


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send(self, status, payload, headers=()):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        for key, value in headers:
            self.send_header(key, value)
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self.dispatch()

    def do_HEAD(self):
        self.send(200, {})

    def do_POST(self):
        self.dispatch()

    def dispatch(self):
        try:
            raw = read_body(self)
            if self.server.role == "ingress":
                self.forward(raw)
            elif self.server.role == "otel":
                if self.path in {"/v1/logs", "/v1/traces"}:
                    data = decompress(raw) if self.headers.get("content-encoding") == "gzip" else raw
                    if self.path == "/v1/logs":
                        self.server.rows.extend(otel_records(json.loads(data)))
                    else:
                        self.server.spans.extend(otel_spans(json.loads(data)))
                self.send(200, {})
            else:
                self.provider(raw)
        except (BrokenPipeError, ConnectionResetError):
            pass
        except (ValueError, TimeoutError, OSError, KeyError):
            self.server.errors.append(self.server.role)

    def forward(self, raw):
        path = self.path.split("?", 1)[0]
        row = None
        if path.endswith("/messages") and self.command == "POST":
            row = evidence(self.headers, ID_HEADERS)
            if self.headers.get("content-encoding", "identity") in {"identity", "gzip"}:
                body = json.loads(decompress(raw) if self.headers.get("content-encoding") == "gzip" else raw)
                row["body_session"] = session_body(body)
                row["fixture_case"] = case_of(body)
                row["subagent_wire_available"] = any("subagent" in name.lower() for name in available_tools(body))
            self.server.rows.append(row)
        conn = HTTPConnection("127.0.0.1", self.server.router_port, timeout=30)
        try:
            headers = {k: v for k, v in self.headers.items() if k.lower() not in {"host", "connection"}}
            conn.request(self.command, self.path, raw, headers)
            reply = conn.getresponse()
            if row is not None:
                row.update({"status": reply.status, **evidence(reply.headers, RESPONSE_IDS)})
            self.send_response(reply.status)
            for k, v in reply.getheaders():
                if k.lower() not in {"transfer-encoding", "connection", "server", "date"}:
                    self.send_header(k, v)
            self.end_headers()
            while chunk := reply.read1(16384):
                self.wfile.write(chunk)
                self.wfile.flush()
            if row is not None:
                row["delivered_to_eof"] = True
        except (BrokenPipeError, ConnectionResetError):
            if row is not None:
                row["client_disconnected"] = True
            raise
        finally:
            conn.close()

    def provider(self, raw):
        path = self.path.split("?", 1)[0]
        if path.endswith("/v1/models"):
            model = "gpt-5.4" if path.startswith("/openai/") else MODEL
            self.send(200, {"data": [{
                "id": model, "type": "model", "display_name": "Fixture model",
                "created_at": "2026-01-01T00:00:00Z", "context_window": 200000,
            }], "has_more": False})
            return
        if path.endswith("/count_tokens"):
            self.send(200, {"input_tokens": 10})
            return
        if not path.endswith(("/messages", "/responses")):
            self.send(404, {})
            return
        body = json.loads(decompress(raw) if self.headers.get("content-encoding") == "gzip" else raw)
        case = case_of(body)
        with self.server.lock:
            attempt = sum(r["case"] == case for r in self.server.rows) + 1
            row = {
                "case": case, "attempt": attempt, "request-id": f"req_fixture_{uuid4().hex}",
                "message_id": f"msg_{uuid4().hex}", "begin": time.monotonic(),
                **evidence(self.headers, ID_HEADERS),
            }
            self.server.rows.append(row)
        try:
            self.provider_reply(body, path, row)
        finally:
            row["end"] = time.monotonic()

    def provider_reply(self, body, path, row):
        case, attempt, request_id = row["case"], row["attempt"], row["request-id"]
        if case == "retry" and attempt == 1:
            row["status"] = 500
            self.send(500, {"type": "error", "error": {"type": "api_error", "message": "Fixture retry"}},
                      (("request-id", request_id), ("retry-after", "0.1")))
            return
        row["status"] = 200
        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.send_header("request-id", request_id)
        self.end_headers()
        if path.endswith("/responses"):
            response = {"id": row["message_id"], "object": "response", "model": body["model"],
                        "output": [], "status": "in_progress"}
            self.event("response.created", {"response": response})
            item = {"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed",
                    "content": [{"type": "output_text", "text": "Fixture OK", "annotations": []}]}
            self.event("response.output_text.delta", {"delta": "Fixture OK", "output_index": 0, "content_index": 0})
            self.event("response.output_item.done", {"output_index": 0, "item": item})
            self.event("response.completed", {"response": dict(
                response, status="completed", output=[item], usage={"input_tokens": 10, "output_tokens": 4, "total_tokens": 14},
            )})
        else:
            self.anthropic_stream(body, row, case)

    def event(self, kind, fields):
        self.wfile.write(f"event: {kind}\ndata: {json.dumps(dict(type=kind, **fields))}\n\n".encode())
        self.wfile.flush()

    def anthropic_stream(self, body, row, case):
        self.event("message_start", {"message": {
            "id": row["message_id"], "type": "message", "role": "assistant",
            "model": body["model"], "content": [], "stop_reason": None, "stop_sequence": None,
            "usage": {"input_tokens": 10, "output_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0},
        }})
        tools = self.fixture_tools(body, row, case)
        for index, (name, args) in enumerate(tools):
            tool_id = "toolu_" + uuid4().hex
            self.event("content_block_start", {"index": index, "content_block": {
                "type": "tool_use", "id": tool_id, "name": name, "input": {},
            }})
            self.event("content_block_delta", {"index": index, "delta": {
                "type": "input_json_delta", "partial_json": json.dumps(args),
            }})
            self.event("content_block_stop", {"index": index})
        if not tools:
            self.event("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}})
            self.event("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": "Fixture OK"}})
        if case in {"left", "right", "parallel-left", "parallel-right"}:
            time.sleep(1)
        if case == "cancel":
            self.server.cancel_started.set()
            try:
                for _ in range(40):
                    self.event("ping", {})
                    time.sleep(0.1)
            except (BrokenPipeError, ConnectionResetError):
                row["disconnected"] = True
            return
        if not tools:
            self.event("content_block_stop", {"index": 0})
        self.event("message_delta", {"delta": {
            "stop_reason": "tool_use" if tools else "end_turn", "stop_sequence": None,
        }, "usage": {"output_tokens": 4}})
        self.event("message_stop", {})

    def fixture_tools(self, body, row, case):
        if case == "pi-root":
            available = available_tools(body)
            wire_tool = next((name for name in available if name.lower().endswith("subagent")), None)
            wire_loader = next((name for name in available if name.lower().endswith("subagents_enable")), None)
            if row["attempt"] == 1 and not wire_tool and wire_loader:
                row["emitted_loader"] = True
                return [(wire_loader, {})]
            last = self.server.rows[-2] if len(self.server.rows) > 1 else {}
            if wire_tool and (row["attempt"] == 1 or last.get("emitted_loader")):
                row["agent_available"] = True
                return [(wire_tool, {
                    "workflow": "parallel", "async": False,
                    "args": {"tasks": [
                        {"agent": "scout", "task": f"fixture-{child}.", "model": "subrouter/" + MODEL}
                        for child in ("left", "right")
                    ]},
                })]
        agent = next((tool for tool in body.get("tools", []) if tool.get("name") in {"Agent", "Task"}), None)
        if not agent:
            return []
        row["agent_available"] = True
        schema = agent.get("input_schema", {}).get("properties", {})
        row["resume_available"] = "resume" in schema
        if case in {"root", "left"} and row["attempt"] == 1:
            children = ["left", "right"] if case == "root" else ["nested"]
            return [(agent["name"], {
                "description": "Fixture child", "prompt": f"fixture-{child}.",
                "subagent_type": "general-purpose",
            }) for child in children]
        if case == "root" and row["attempt"] == 2:
            result = json.dumps(body["messages"][-1]["content"])
            if agent_id := re.search(r"agentId: ([a-zA-Z0-9_-]+)", result):
                if row["resume_available"]:
                    return [(agent["name"], {
                        "description": "Fixture resume", "prompt": "fixture-resume-child.",
                        "subagent_type": "general-purpose", "resume": agent_id[1],
                    })]
                if any(tool.get("name") == "SendMessage" for tool in body.get("tools", [])):
                    return [("SendMessage", {"to": agent_id[1], "message": "fixture-resume-child."})]
        return []


def case_of(body):
    messages = body.get("messages") or body.get("input") or []
    for message in reversed(messages):
        if not isinstance(message, dict) or message.get("role") != "user":
            continue
        content = message["content"]
        if isinstance(content, list) and any(part.get("type") == "tool_result" for part in content):
            continue
        for test in CASES:
            if f"fixture-{test}." in json.dumps(content):
                return test
    return "auxiliary"


def clean_env(home):
    return {
        "HOME": str(home), "TMPDIR": str(home), "PATH": "/usr/bin:/bin",
        "LANG": "C.UTF-8", "TERM": "dumb", "SHELL": "/bin/sh",
        "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
        "NO_PROXY": "127.0.0.1", "GIT_CONFIG_NOSYSTEM": "1",
    }


def api(port, path, token, body=None):
    conn = HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        headers = {"authorization": f"Bearer {token}", "content-type": "application/json"}
        conn.request("POST" if body is not None else "GET", path, json.dumps(body) if body is not None else None, headers)
        result = conn.getresponse()
        if result.status != 200:
            raise FixtureHTTPError(result.status)
        return json.loads(result.read(MAX_BODY))
    finally:
        conn.close()


def stop(process, sig=signal.SIGTERM):
    if process.poll() is None:
        process.send_signal(sig)
    try:
        process.wait(timeout=4)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=4)


def router(stack, binary, home, upstream, accounting):
    with socket.socket() as free:
        free.bind(("127.0.0.1", 0))
        port = free.getsockname()[1]
    admin = uuid4().hex
    master = uuid4().hex + uuid4().hex
    env = {
        **clean_env(home), "SUBROUTER_STATE_DIR": str(home), "SUBROUTER_ADMIN_TOKEN": admin,
    }
    if accounting:
        env["SUBROUTER_ACCOUNTING"] = "1"
        env["SUBROUTER_CORRELATION_KEY"] = master
    process = subprocess.Popen([
        binary, "serve", "--addr", f"127.0.0.1:{port}", "--multi-tenant",
        "--fetch-usage=false", "--sr-switch-interval=0", "--reset-credit-interval=0", "--shutdown-timeout=3s",
        "--claude-upstream", upstream, "--api-upstream", upstream + "/openai",
        "--sessions", str(home / "routing.json"),
    ], env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    stack.callback(stop, process)
    for _ in range(60):
        try:
            api(port, "/_subrouter/health", admin)
            break
        except OSError:
            time.sleep(0.05)
    else:
        raise RuntimeError("fixture router did not listen")
    tenant = api(port, "/_subrouter/tenants", admin, {"name": "Fixture"})
    for account in [
        {"provider": "anthropic-apikey", "label": "Fixture Claude API", "apiKey": "sk-ant-api03-" + uuid4().hex},
        {"provider": "openai-apikey", "label": "Fixture OpenAI API", "apiKey": "sk-fixture-" + uuid4().hex},
    ]:
        api(port, "/_subrouter/accounts", tenant["key"], account)
    tenant_id = tenant["tenant"]["id"]
    key = api(port, f"/_subrouter/tenants/{tenant_id}/keys", admin, {})["key"]
    return port, key, admin, "tenant/" + tenant_id, master.encode()


def json_lines(data):
    for line in data.splitlines():
        try:
            value = json.loads(line)
        except (ValueError, UnicodeDecodeError):
            continue
        if isinstance(value, dict):
            yield value


def run_client(command, env, home, cancel=None):
    with subprocess.Popen(command, env=env, cwd=home, stdin=subprocess.DEVNULL,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as process:
        try:
            if cancel and cancel.wait(15):
                process.send_signal(signal.SIGINT)
            try:
                stdout, stderr = process.communicate(timeout=30)
            except subprocess.TimeoutExpired:
                process.kill()
                stdout, stderr = process.communicate(timeout=4)
            events = list(json_lines(stdout))
            if any(b"pi-subagents" in line and b"Failed to load" in line for line in stderr.splitlines()):
                events.append({"type": "fixture_pi_subagents_load_error"})
            return process.returncode, events
        finally:
            stop(process)


def version(command, env, pattern):
    result = subprocess.run(command, env=env, stdin=subprocess.DEVNULL,
                            capture_output=True, timeout=8, check=False)
    match = re.match(pattern, result.stdout.decode(errors="replace"))
    if result.returncode == 0 and match:
        return match[1]
    raise RuntimeError("client version probe failed")


def run_claude(binary, home, ingress, token, otel, mount, model, trace, case, cancel=None):
    home.mkdir()
    (home / ".claude.json").write_text(json.dumps({"hasCompletedOnboarding": True}))
    env = {
        **clean_env(home), "ANTHROPIC_BASE_URL": ingress + mount, "ANTHROPIC_AUTH_TOKEN": token,
        "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1",
        "DISABLE_AUTOUPDATER": "1", "DISABLE_ERROR_REPORTING": "1", "DISABLE_NON_ESSENTIAL_MODEL_CALLS": "1",
        "CLAUDE_CODE_ENABLE_TELEMETRY": "1", "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA": "1", "OTEL_LOGS_EXPORTER": "otlp",
        "OTEL_TRACES_EXPORTER": "otlp", "OTEL_EXPORTER_OTLP_PROTOCOL": "http/json",
        "OTEL_EXPORTER_OTLP_ENDPOINT": otel, "OTEL_LOGS_EXPORT_INTERVAL": "100",
        "OTEL_BSP_SCHEDULE_DELAY": "100", "ENABLE_TOOL_SEARCH": "false",
    }
    if trace:
        env["CLAUDE_CODE_PROPAGATE_TRACEPARENT"] = "1"
    command = [
        binary, "-p", "--output-format", "stream-json", "--verbose", "--tools", "Agent,SendMessage" if case == "root" else "",
        "--strict-mcp-config", "--setting-sources", "", "--system-prompt", "Fixture", "--model", model,
        "fixture-" + case + ".",
    ]
    if case == "root":
        command[2:2] = ["--allowedTools", "Agent,SendMessage", "--permission-mode", "dontAsk"]
    return run_client(command, env, home, cancel)


def pi_client(binary, checkout, home, ingress, token):
    home.mkdir()
    agent = home / "agent"
    agent.mkdir()
    sessions = home / "sessions"
    sessions.mkdir()
    permission = agent / "extensions/pi-permission-system"
    permission.mkdir(parents=True)
    (permission / "config.json").write_text(json.dumps({
        "permission": {"*": "deny", "subagent": "allow", "subagents_enable": "allow"},
    }))
    subagents = agent / "extensions/subagent"
    subagents.mkdir()
    (subagents / "config.json").write_text(json.dumps({"toolActivation": "eager"}))
    (agent / "settings.json").write_text(json.dumps({
        "packages": [checkout], "radiusIntroShown": True, "quietStartup": "header",
        "retry": {"enabled": False, "maxRetries": 0},
    }))
    observer = home / "observe-tools.mjs"
    observer.write_text("""
import { appendFileSync } from "node:fs";
export default function (pi) {
  pi.on("before_agent_start", () => {
    const names = pi.getAllTools().map(({name}) => name);
    const summary = {type: "fixture_tools", tool: names.includes("subagent"),
      loader: names.includes("subagents_enable"), active: pi.getActiveTools().includes("subagent")};
    appendFileSync(process.env.HOME + "/observe-tools.jsonl", JSON.stringify(summary) + "\\n");
  });
}
""".strip())
    env = {
        **clean_env(home), "PI_CODING_AGENT_DIR": str(agent), "PI_HARNESS_STORE": str(home / "fixture.db"),
        "PI_SKIP_VERSION_CHECK": "1", "PI_OFFLINE": "1", "XDG_RUNTIME_DIR": str(home),
        "PI_HARNESS_SUBAGENT_DIR": str(home / "subagent-runs"), "PI_SUBAGENT_PI_BINARY": binary,
        "SUBROUTER_URL": ingress, "SUBROUTER_TOKEN": token,
    }
    command = [
        "/usr/bin/node", binary, "--no-skills", "--no-context-files", "--no-prompt-templates",
        "--extension", str(observer), "--extension", str(Path(checkout) / "vendor/pi-subagents/bundle/index.js"),
        "--mode", "json", "--session-dir", str(sessions), "--model", "subrouter/" + MODEL, "--thinking", "off",
    ]
    return command, env, sessions


def matched(left, key, right, other=None):
    candidates = {r.get(other or key) for r in right}
    return sum(bool(r.get(key) and r[key] in candidates) for r in left)


def unique_matches(left, key, right, other=None):
    source = Counter(row.get(key) for row in left)
    target = Counter(row.get(other or key) for row in right)
    return sum(bool(value) and count == target[value] == 1 for value, count in source.items())


def trace_join(header, records):
    if not re.fullmatch(r"00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}", header or ""):
        return False
    _, trace, span, _ = header.split("-")
    return trace != "0" * 32 and span != "0" * 16 and sum(
        record.get("traceId") == trace and record.get("spanId") == span for record in records
    ) == 1


def correlation_ref(master, pool, namespace, value):
    key = hmac.digest(master, ("subrouter/correlation/v1/" + pool).encode(), "sha256")
    fields = [part.encode() for part in (pool, namespace, value)]
    payload = b"".join(len(part).to_bytes(4, "big") + part for part in fields)
    return "v1_" + base64.urlsafe_b64encode(hmac.digest(key, payload, "sha256")).decode().rstrip("=")


def response_refs(messages, master, pool):
    return [dict(ref=correlation_ref(master, pool, "provider_response", message)) for message in set(messages) if message]


def feed_evidence(rows, events, upstream, master, pool, saved_response_ids):
    request_ids = {r["x-subrouter-request-id"] for r in rows if "x-subrouter-request-id" in r}
    events = [e for e in events if e.get("request_id") in request_ids]
    starts = [e for e in events if e["type"] == "request.started"]
    finishes = [e for e in events if e["type"] == "attempt.finished"]
    providers = [dict(ref=correlation_ref(master, pool, "provider_request", r["request-id"])) for r in upstream]
    provider_responses = response_refs((r["message_id"] for r in upstream if r.get("status") == 200), master, pool)
    session_matches = 0
    for entry in starts:
        source = entry.get("session_source")
        if not source:
            continue
        for row in rows:
            if row.get("x-subrouter-request-id") == entry["request_id"] and row.get(source):
                session_matches += correlation_ref(master, pool, "session", row[source]) == entry.get("session_ref")
    return {
        "request_ids_match_feed": unique_matches(rows, "x-subrouter-request-id", starts, "request_id"),
        "accounting_events": dict(Counter(e["type"] for e in events)),
        "accounting_attempt_status": [e.get("status") for e in finishes],
        "accounting_provider_refs_match": unique_matches(finishes, "provider_request_ref", providers, "ref"),
        "accounting_provider_response_refs_match": unique_matches(finishes, "provider_response_ref", provider_responses, "ref"),
        "accounting_saved_response_refs_match": unique_matches(
            finishes, "provider_response_ref", response_refs(saved_response_ids, master, pool), "ref",
        ),
        "accounting_session_refs_match": session_matches,
        "accounting_outcomes": dict(Counter((e.get("outcome") or "unknown") for e in events if e["type"] == "request.finished")),
        "accounting_session_sources": dict(Counter((e.get("session_source") or "none") for e in starts)),
        "accounting_traceparent_matches": sum(trace_join(r.get("traceparent"), [
            {"traceId": e.get("trace_id"), "spanId": e.get("parent_span_id")}
            for e in starts if e.get("request_id") == r.get("x-subrouter-request-id")
        ]) for r in rows),
    }


def read_accounting(port, admin, pool, rows, upstream, master, saved_response_ids=()):
    query = urlencode({"pool_id": pool, "limit": 500})
    deadline = time.monotonic() + 3
    failed = 0
    longest_failure_ms = 0
    while True:
        requested = time.monotonic()
        try:
            page = api(port, "/api/v2/usage/events?" + query, admin)
            result = {"accounting_http_status": 200, **feed_evidence(
                rows, page["data"], upstream, master, pool, saved_response_ids,
            )}
        except FixtureHTTPError as error:
            failed += 1
            longest_failure_ms = max(longest_failure_ms, round(1000 * (time.monotonic() - requested)))
            result = {"accounting_http_status": error.status, "accounting_events": {}}
        if result["accounting_events"].get("request.finished", 0) == len(rows) or time.monotonic() >= deadline:
            return {**result, "accounting_failed_reads": failed, "accounting_longest_failed_read_ms": longest_failure_ms}
        time.sleep(0.1)


def assistant_entries(home, name):
    rows = []
    for path in home.rglob("*.jsonl"):
        if path.is_file() and not path.is_symlink():
            rows.extend(e for e in json_lines(path.read_bytes()) if e.get("type") == name)
    return rows


def measure_pi(ingress, upstream, home, runs):
    events = [e for _, run in runs for e in run]
    observed_path = home / "observe-tools.jsonl"
    observed = list(json_lines(observed_path.read_bytes())) if observed_path.is_file() else []
    answers = [e.get("message", {}) for e in events if e.get("type") == "message_end"]
    saved = assistant_entries(home, "message")
    child_rows = [r for r in upstream.rows if r["case"] in {"left", "right"}]
    child_sessions = {
        r.get("x-subrouter-session") for r in ingress.rows
        if r.get("fixture_case") in {"left", "right"} and r.get("x-subrouter-session")
    }
    links = [e.get("data", {}) for e in assistant_entries(home, "custom") if e.get("customType") == "cost-session-link"]
    return {
        "exit": [code for code, _ in runs], "requests": len(ingress.rows), "attempts": len(upstream.rows),
        "http_status": [r.get("status") for r in ingress.rows],
        "assistant_success": sum(a.get("stopReason") == "stop" for a in answers),
        "session_matches": matched(ingress.rows, "x-subrouter-session", events, "id"),
        "response_id_matches": unique_matches(answers, "responseId", upstream.rows, "message_id"),
        "saved_response_id_matches": matched(upstream.rows, "message_id", [e.get("message", {}) for e in saved], "responseId"),
        "public_request_id_present": sum(bool(r.get("x-subrouter-request-id")) for r in ingress.rows),
        "public_request_id_matches": unique_matches(answers, "responseId", ingress.rows, "x-subrouter-request-id"),
        "child_attempts": len(child_rows),
        "child_sessions": len(child_sessions),
        "child_session_links": len(child_sessions.intersection(link.get("session") for link in links)),
        "agent_tool_available": any(r.get("agent_available") for r in upstream.rows),
        "loader_emitted": any(r.get("emitted_loader") for r in upstream.rows),
        "fixture_root_requests": sum(r["case"] == "pi-root" for r in upstream.rows),
        "subagents_load_error": any(e.get("type") == "fixture_pi_subagents_load_error" for e in events),
        "tool_observer_ran": bool(observed),
        "subagent_defined": any(e.get("tool") is True for e in observed),
        "subagent_active": any(e.get("active") is True for e in observed),
        "subagent_at_ingress": any(r.get("subagent_wire_available") is True for r in ingress.rows),
        "loader_defined": any(e.get("loader") is True for e in observed),
        "tool_results_ok": sum(e.get("type") == "tool_execution_end" and e.get("isError") is False for e in events),
        "tool_results_error": sum(e.get("type") == "tool_execution_end" and e.get("isError") is True for e in events),
        "overlap": len(child_rows) == 2 and all(r.get("end") for r in child_rows) and max(
            r["begin"] for r in child_rows) < min(r["end"] for r in child_rows),
        "errors": len(ingress.errors) + len(upstream.errors),
    }


def measure_claude(ingress, upstream, otel, home, result):
    code, events = result
    assistants = assistant_entries(home, "assistant")
    rows, logs = ingress.rows, otel.rows
    children = [r for r in upstream.rows if r["case"] in {"left", "right", "nested", "resume-child"}]
    left = next((r for r in children if r["case"] == "left"), {})
    right = next((r for r in children if r["case"] == "right"), {})
    overlap = bool(left.get("end") and right.get("end") and max(left["begin"], right["begin"]) < min(left["end"], right["end"]))
    child_logs = {r["request-id"]: [log for log in logs if log.get("request_id") == r["request-id"]] for r in children}
    left_agents = {log.get("agent_id") for r in children if r["case"] == "left" for log in child_logs[r["request-id"]]}
    return {
        "exit": code, "success": sum(e.get("subtype") == "success" for e in events),
        "requests": len(rows), "attempts": len(upstream.rows),
        "http_status": [r.get("status") for r in rows], "upstream_status": [r.get("status") for r in upstream.rows],
        "otel_api_requests": sum(r["kind"] == "api_request" for r in logs),
        "otel_api_errors": sum(r["kind"] == "api_error" for r in logs),
        "otel_fields": {field: sum(bool(r.get(field)) for r in logs) for field in (*OTEL_FIELDS, "traceId", "spanId")},
        "ingress_headers": {field: sum(bool(r.get(field)) for r in rows) for field in (*ID_HEADERS, "body_session", *RESPONSE_IDS)},
        "body_session_matches_otel": matched(rows, "body_session", logs, "session.id"),
        "header_session_matches_otel": {field: matched(rows, field, logs, "session.id") for field in SESSION_HEADERS},
        "client_request_matches_otel": unique_matches(rows, "x-client-request-id", logs, "client_request_id"),
        "provider_request_preserved": unique_matches(rows, "request-id", upstream.rows),
        "provider_request_matches_otel": unique_matches(rows, "request-id", logs, "request_id"),
        "provider_request_matches_transcript": matched(rows, "request-id", assistants, "requestId"),
        "router_request_matches_otel": unique_matches(rows, "x-subrouter-request-id", logs, "request_id"),
        "trace_parent_matches_otel_log": sum(trace_join(r.get("traceparent"), logs) for r in rows),
        "trace_parent_matches_otel_span": sum(trace_join(r.get("traceparent"), otel.spans) for r in rows),
        "trace_id_matches_otel_log": sum(any(
            r["traceparent"].split("-")[1] == log.get("traceId") for log in logs
        ) for r in rows if re.fullmatch(r"00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}", r.get("traceparent", ""))),
        "otel_spans": len(otel.spans),
        "upstream_disconnected": sum(bool(r.get("disconnected")) for r in upstream.rows),
        "client_disconnected": sum(bool(r.get("client_disconnected")) for r in rows),
        "child_cases": sorted({r["case"] for r in children}),
        "parallel_children_overlap": overlap,
        "agent_tool_available": any(r.get("agent_available") for r in upstream.rows),
        "resume_argument_available": any(r.get("resume_available") for r in upstream.rows),
        "child_request_has_agent": sum(len(found) == 1 and bool(found[0].get("agent_id")) for found in child_logs.values()),
        "child_request_has_parent": sum(len(found) == 1 and bool(found[0].get("parent_agent_id")) for found in child_logs.values()),
        "nested_parent_matches_left": sum(
            bool(log.get("parent_agent_id") and log["parent_agent_id"] in left_agents)
            for r in children if r["case"] == "nested" for log in child_logs[r["request-id"]]
        ),
        "resume_agent_matches_left": sum(
            bool(log.get("agent_id") and log["agent_id"] in left_agents)
            for r in children if r["case"] == "resume-child" for log in child_logs[r["request-id"]]
        ),
        "errors": len(ingress.errors) + len(upstream.errors) + len(otel.errors),
    }


def require_private_network():
    if {name for _, name in socket.if_nameindex()} != {"lo"}:
        raise RuntimeError("run the probe inside a private loopback namespace")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--subrouter", required=True)
    parser.add_argument("--claude", required=True)
    parser.add_argument("--pi-checkout", required=True)
    parser.add_argument("--scratch", required=True, type=Path)
    parser.add_argument("--accounting", action="store_true")
    parser.add_argument("--case", action="append", choices=(
        "native", "native-propagation", "compatibility-native", "compatibility-translated",
        "native-retry", "native-children", "native-cancel", "pi-resume", "pi-children",
    ), help="measure only the selected cases")
    opts = parser.parse_args()
    require_private_network()
    cli = str(Path(opts.pi_checkout) / "node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js")
    with tempfile.TemporaryDirectory(prefix="telemetry-", dir=opts.scratch) as scratch, ExitStack() as stack:
        root = Path(scratch)
        upstream = stack.enter_context(FixtureServer("upstream"))
        upstream.rows.clear()
        (root / "router").mkdir()
        port, token, admin, pool, master = router(stack, opts.subrouter, root / "router", upstream.origin, opts.accounting)
        print(json.dumps({
            "claude_version": version([opts.claude, "--version"], clean_env(root), r"([0-9.]+) \(Claude Code\)"),
            "pi_version": version(["/usr/bin/node", cli, "--version"], clean_env(root), r"([0-9.]+)"),
        }), flush=True)
        for label, mount, model, trace, case in [
            ("native", "", MODEL, False, "baseline"),
            ("native-propagation", "", MODEL, True, "baseline"),
            ("compatibility-native", "/claude-code", MODEL, True, "baseline"),
            ("compatibility-translated", "/claude-code", ALIAS, True, "baseline"),
            ("native-retry", "", MODEL, True, "retry"),
            ("native-children", "", MODEL, True, "root"),
            ("native-cancel", "", MODEL, True, "cancel"),
        ]:
            if opts.case and label not in opts.case:
                continue
            with FixtureServer("ingress", port) as ingress, FixtureServer("otel") as otel:
                upstream.rows.clear()
                home = root / label
                cancel = upstream.cancel_started if case == "cancel" else None
                result = run_claude(opts.claude, home, ingress.origin, token, otel.origin, mount, model, trace, case, cancel)
                if cancel:
                    for _ in range(50):
                        if upstream.rows and upstream.rows[-1].get("end"):
                            break
                        time.sleep(0.1)
                time.sleep(0.2)
                summary = measure_claude(ingress, upstream, otel, home, result)
                if opts.accounting:
                    summary.update(read_accounting(port, admin, pool, ingress.rows, upstream.rows, master))
                print(json.dumps({"case": label, **summary}), flush=True)
        for label in ("pi-resume", "pi-children"):
            if opts.case and label not in opts.case:
                continue
            with FixtureServer("ingress", port) as ingress:
                upstream.rows.clear()
                home = root / label
                command, env, sessions = pi_client(cli, opts.pi_checkout, home, ingress.origin, token)
                if label == "pi-resume":
                    runs = [run_client([*command, "fixture-baseline."], env, home)]
                    saved = list(sessions.glob("*.jsonl"))
                    if len(saved) == 1:
                        runs += [run_client([*command, "--session", str(saved[0]), "fixture-resumed."], env, home)]
                else:
                    runs = [run_client([
                        *command, "--exclude-tools", "subagents_enable",
                        "The operator authorizes fixture delegation. fixture-pi-root.",
                    ], env, home)]
                summary = measure_pi(ingress, upstream, home, runs)
                if label == "pi-resume":
                    session_ids = {r.get("x-subrouter-session") for r in ingress.rows}
                    summary["resume_same_ingress_session"] = len(ingress.rows) == 2 and len(session_ids) == 1 and None not in session_ids
                if opts.accounting:
                    saved_ids = [
                        entry.get("message", {}).get("responseId") for entry in assistant_entries(home, "message")
                    ]
                    summary.update(read_accounting(port, admin, pool, ingress.rows, upstream.rows, master, saved_ids))
                print(json.dumps({"case": label, **summary}), flush=True)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError) as error:
        diagnostic = str(error) if type(error) in {RuntimeError, FixtureHTTPError} else type(error).__name__
        raise SystemExit(f"fixture failed ({diagnostic})") from None
