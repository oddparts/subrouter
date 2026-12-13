#!/usr/bin/env python3
"""Exercise native Linux clients through a local Subrouter in an offline container."""

import argparse
import base64
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit


IMAGE = "docker.io/library/golang:1.26.11"
CLIENTS = ("claude", "codex", "opencode")
CLAUDE_MODEL = "claude-sonnet-4-6"
OPENAI_MODEL = "gpt-5.4"
INFERENCE_PATHS = {
    "claude": "/v1/messages",
    "codex": "/v1/responses",
    "opencode": "/v1/chat/completions",
}
PROMPT = "Read this native canary prompt."
ANSWER = "native canary reply"
TOOL_PROMPT = "Use a tool to read canary.txt."
TOOL_OUTPUT = "subrouter canary file contents"
TOOL_ANSWER = "native canary tool completed"
RESUME_PROMPT = "Read this resumed canary prompt."
RESUME_ANSWER = "native canary resumed"
QUOTA_PROMPT = "Read this quota canary prompt."
QUOTA_ANSWER = "native canary recovered from a rate limit"
CALL_ID = "call_canary"
CHATGPT_ACCOUNT_ID = "native-canary-workspace"
CANARY_PORT = 31415


def json_file(path, value):
    with path.open("x") as handle:
        json.dump(value, handle)


def request(method, path, key="", value=None):
    headers = {"Content-Type": "application/json"}
    if key:
        headers["Authorization"] = f"Bearer {key}"
    with contextlib.closing(http.client.HTTPConnection("127.0.0.1", CANARY_PORT, timeout=5)) as client:
        client.request(method, path, None if value is None else json.dumps(value), headers)
        response = client.getresponse()
        return response.status, response.read()


def claude_events(answer, call, reply_id):
    yield "message_start", {"message": {
        "id": reply_id, "type": "message", "role": "assistant", "model": CLAUDE_MODEL,
        "content": [], "stop_reason": None, "stop_sequence": None,
        "usage": {"input_tokens": 5, "output_tokens": 0},
    }}
    if call:
        name, args = call
        yield "content_block_start", {"index": 0, "content_block": {
            "type": "tool_use", "id": CALL_ID, "name": name, "input": {},
        }}
        yield "content_block_delta", {"index": 0, "delta": {
            "type": "input_json_delta", "partial_json": json.dumps(args),
        }}
    else:
        yield "content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}
        yield "content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": answer}}
    yield "content_block_stop", {"index": 0}
    yield "message_delta", {
        "delta": {"stop_reason": "tool_use" if call else "end_turn", "stop_sequence": None},
        "usage": {"output_tokens": 4},
    }
    yield "message_stop", {}


def codex_events(answer, call, reply_id):
    response = {"id": reply_id, "object": "response", "model": OPENAI_MODEL, "output": []}
    yield "response.created", {"response": dict(response, status="in_progress")}
    item = {
        "type": "message", "role": "assistant", "id": "msg_" + reply_id, "status": "completed",
        "content": [{"type": "output_text", "text": answer, "annotations": []}],
    }
    if call:
        name, args = call
        item = {
            "type": "function_call", "id": "fc_" + reply_id, "status": "completed",
            "call_id": CALL_ID, "name": name, "arguments": json.dumps(args),
        }
    yield "response.output_item.done", {"output_index": 0, "item": item}
    usage = {"input_tokens": 5, "output_tokens": 4, "total_tokens": 9}
    yield "response.completed", {"response": dict(response, status="completed", output=[item], usage=usage)}


def chat_events(answer, call, reply_id):
    base = {"id": reply_id, "object": "chat.completion.chunk", "model": OPENAI_MODEL, "created": 1}
    delta = {"role": "assistant", "content": answer}
    if call:
        name, args = call
        delta = {"role": "assistant", "tool_calls": [{
            "index": 0, "id": CALL_ID, "type": "function",
            "function": {"name": name, "arguments": json.dumps(args)},
        }]}
    yield None, dict(base, choices=[{"index": 0, "delta": delta}])
    yield None, dict(base, choices=[{"index": 0, "delta": {}, "finish_reason": "tool_calls" if call else "stop"}])
    yield None, "[DONE]"


class Upstream(ThreadingHTTPServer):
    def __init__(self, root, subscriptions):
        super().__init__(("127.0.0.1", 0), Handler)
        self.claude_key = ("sk-ant-oat01-" if subscriptions else "sk-ant-api03-") + secrets.token_hex(16)
        self.openai_key = "fixture-" + secrets.token_hex(16)
        self.codex_token = fake_codex_token() if subscriptions else self.openai_key
        self.paths = dict(INFERENCE_PATHS)
        if subscriptions:
            self.paths["codex"] = "/backend-api/codex/responses"
        self.subscriptions = subscriptions
        self.root = root
        self.requests = []
        self.quota_attempts = {}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_GET(self):
        if urlsplit(self.path).path not in ("/v1/models", "/backend-api/codex/models"):
            self.send_error(404)
            return
        body = json.dumps({"data": [{"id": OPENAI_MODEL, "object": "model"}]}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        path = urlsplit(self.path).path
        handlers = {
            "/v1/messages": (self.server.claude_key, CLAUDE_MODEL, claude_events),
            self.server.paths["codex"]: (self.server.codex_token, OPENAI_MODEL, codex_events),
            "/v1/chat/completions": (self.server.openai_key, OPENAI_MODEL, chat_events),
        }
        if path not in handlers:
            self.send_error(404)
            return
        key, model, events = handlers[path]
        if self.server.subscriptions and path == "/v1/messages":
            upstream_auth = (
                self.headers.get("Authorization") == f"Bearer {key}"
                and "oauth-2025-04-20" in self.headers.get("Anthropic-Beta", "")
            )
        elif self.server.subscriptions and path == self.server.paths["codex"]:
            upstream_auth = (
                self.headers.get("Authorization") == f"Bearer {key}"
                and self.headers.get("ChatGPT-Account-ID") == CHATGPT_ACCOUNT_ID
            )
        elif path == "/v1/messages":
            upstream_auth = self.headers.get("X-Api-Key") == key
        else:
            upstream_auth = self.headers.get("Authorization") == f"Bearer {key}"
        if not upstream_auth:
            self.send_error(401)
            return
        if any("srt_" in value for value in self.headers.values()):
            self.send_error(400)
            return
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        body = json.loads(raw)
        streamed = body.get("stream") is True
        case = next((marker for marker in (QUOTA_PROMPT, RESUME_PROMPT, TOOL_PROMPT, PROMPT)
                     if marker.encode() in raw), "")
        delivered_tool = TOOL_OUTPUT.encode() in raw and CALL_ID.encode() in raw
        self.server.requests.append((path, streamed, body.get("model") == model, case, delivered_tool))
        if not streamed:
            self.send_error(400)
            return
        if case == QUOTA_PROMPT:
            attempt = self.server.quota_attempts.get(path, 0) + 1
            self.server.quota_attempts[path] = attempt
            # OpenCode's SDK handles the first 429 before the CLI emits a retry event.
            if path == self.server.paths["codex"] or attempt <= (2 if path == "/v1/chat/completions" else 1):
                self.send_quota_error(path)
                return
        call = None
        answer = ANSWER
        if case == TOOL_PROMPT:
            if delivered_tool:
                answer = TOOL_ANSWER
            elif CALL_ID.encode() in raw:
                self.send_error(400, "tool did not return the fixture file")
                return
            else:
                call = self.tool_call(path, body.get("tools", []))
                if call is None:
                    self.send_error(400, "expected a file-reading tool")
                    return
                answer = None
        if case == RESUME_PROMPT and delivered_tool:
            answer = RESUME_ANSWER
        if case == QUOTA_PROMPT:
            answer = QUOTA_ANSWER
        reply_id = f"canary_{len(self.server.requests)}"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for event, data in events(answer, call, reply_id):
            if event:
                self.wfile.write(f"event: {event}\n".encode())
                data = dict(data, type=event)
            payload = data if isinstance(data, str) else json.dumps(data)
            self.wfile.write(f"data: {payload}\n\n".encode())
            self.wfile.flush()

    def tool_call(self, path, tools):
        functions = {}
        for tool in tools:
            function = tool.get("function", tool)
            functions[function.get("name")] = function
        if path == "/v1/messages":
            name, args = "Read", {"file_path": str(self.server.root / "claude/work/canary.txt")}
        elif path == self.server.paths["codex"]:
            if "exec_command" in functions:
                name, args = "exec_command", {"cmd": "cat canary.txt"}
            else:
                name, args = "shell_command", {"command": "cat canary.txt"}
        else:
            name = "read"
            properties = functions.get(name, {}).get("parameters", {}).get("properties", {})
            field = "path" if "path" in properties else "filePath"
            args = {field: str(self.server.root / "opencode/work/canary.txt")}
        if name in functions:
            return name, args
        return None

    def send_quota_error(self, path):
        error = {"type": "rate_limit_error", "message": "Native canary rate limit"}
        payload = {"type": "error", "error": error}
        if path != "/v1/messages":
            payload = {"error": dict(error, code="rate_limit_exceeded")}
        self.send_response(429)
        self.send_header("Content-Type", "application/json")
        self.send_header("Retry-After", "1")
        self.end_headers()
        self.wfile.write(json.dumps(payload).encode())


def fake_codex_token():
    def encode(value):
        return base64.urlsafe_b64encode(json.dumps(value).encode()).decode().rstrip("=")

    claims = {
        "email": "native-canary@example.invalid", "exp": int(time.time()) + 3600,
        "https://api.openai.com/auth": {"chatgpt_account_id": CHATGPT_ACCOUNT_ID, "chatgpt_plan_type": "plus"},
    }
    return f'{encode({"alg": "none"})}.{encode(claims)}.fixture'


def seed_tenants(state, upstream):
    credentials = {}
    tenants = []
    date = "2026-01-01T00:00:00Z"
    names = ("native-canary", "native-opencode") if upstream.subscriptions else ("native-canary",)
    for name in names:
        keys = []
        credentials[name] = {}
        for capability in ("use", "manage_accounts"):
            key = f"srt_{secrets.token_hex(16)}"
            credentials[name][capability] = key
            keys.append({
                "createdAt": date, "hash": hashlib.sha256(key.encode()).hexdigest(), "prefix": key[:12],
                "restricted": True, "capabilities": [capability],
            })
        tenants.append({"id": name, "name": name, "createdAt": date, "keys": keys})
    state.mkdir()
    json_file(state / "tenants.json", {"tenants": tenants})
    if upstream.subscriptions:
        seed_codex_account(state, upstream.codex_token)
    return credentials


def seed_codex_account(state, token):
    directory = state / "tenants" / "native-canary" / "codex" / "accounts"
    directory.mkdir(parents=True)
    now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    # Seed the store so an offline fixture doesn't have to attest against OpenAI.
    json_file(directory / "native-canary@example.invalid.json", {
        "email": "native-canary@example.invalid", "label": "native-canary", "provider": "codex",
        "addedAt": now, "oauthCredentialOrigin": "isolated-server-login",
        "auth": {"auth_mode": "chatgpt", "last_refresh": now, "tokens": {
            "access_token": token, "id_token": token, "refresh_token": "fixture-" + secrets.token_hex(16),
            "account_id": CHATGPT_ACCOUNT_ID,
        }},
    })


def start_server(binary, env, upstream):
    upstream_url = f"http://127.0.0.1:{upstream.server_port}"
    return subprocess.Popen(
        [binary, "serve", "--addr", f"127.0.0.1:{CANARY_PORT}", "--multi-tenant",
         "--api-upstream", upstream_url, "--claude-upstream", upstream_url,
         "--codex-upstream", upstream_url + "/backend-api/codex",
         "--fetch-usage=false", "--sr-switch-interval=0", "--reset-credit-interval=0",
         "--shutdown-timeout=2s"],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )


def wait_for_server(server):
    for _ in range(100):
        if server.poll() is not None:
            raise RuntimeError(f"Subrouter exited with status {server.returncode}")
        try:
            status, _ = request("GET", "/_subrouter/health")
        except ConnectionError:
            time.sleep(0.05)
            continue
        if status == 200:
            return
    raise RuntimeError("Subrouter health check timed out")


def add_accounts(credentials, upstream):
    anthropic = {"provider": "anthropic-apikey", "apiKey": upstream.claude_key}
    if upstream.subscriptions:
        anthropic = {"provider": "claude", "claudeAiOauth": {
            "accessToken": upstream.claude_key, "expiresAt": int(time.time() * 1000) + 31536000000,
            "scopes": ["user:inference"],
        }}
    openai = {"provider": "openai-apikey", "apiKey": upstream.openai_key}
    openai_tenant = "native-opencode" if upstream.subscriptions else "native-canary"
    for tenant, value in (("native-canary", anthropic), (openai_tenant, openai)):
        provider = value["provider"]
        value["label"] = "native-canary"
        keys = credentials[tenant]
        status, _ = request("POST", "/_subrouter/accounts", keys["manage_accounts"], value)
        if status != 200:
            raise RuntimeError(f"{provider} fixture upload returned HTTP {status}")
        status, _ = request("POST", "/_subrouter/accounts", keys["use"], value)
        if status != 403:
            raise RuntimeError(f"inference key account upload returned HTTP {status}, expected 403")


def client_environment(home):
    home.mkdir()
    (home / "tmp").mkdir()
    return {
        "PATH": "/usr/bin:/bin", "HOME": str(home), "LANG": "C.UTF-8", "TERM": "dumb",
        "TMPDIR": str(home / "tmp"), "XDG_CACHE_HOME": str(home / "cache"),
        "XDG_CONFIG_HOME": str(home / "config"), "XDG_DATA_HOME": str(home / "data"),
        "XDG_STATE_HOME": str(home / "state"),
    }


def client_command(name, home, env, key):
    base_url = f"http://127.0.0.1:{CANARY_PORT}"
    if name == "claude":
        env.update({
            "ANTHROPIC_BASE_URL": base_url + "/claude-code",
            "ANTHROPIC_AUTH_TOKEN": key,
            "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude",
            "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
        })
        return ["-p", "--model", CLAUDE_MODEL, "--verbose", "--output-format", "stream-json"]
    if name == "codex":
        env["CANARY_INFERENCE_KEY"] = key
        env["CODEX_HOME"] = str(home)
        (home / "config.toml").write_text(
            f'model = "{OPENAI_MODEL}"\nmodel_provider = "subrouter"\napproval_policy = "never"\n\n'
            '[model_providers.subrouter]\nname = "Subrouter"\n'
            f'base_url = "{base_url}/v1"\nwire_api = "responses"\n'
            'env_key = "CANARY_INFERENCE_KEY"\nsupports_websockets = false\n'
            'request_max_retries = 0\nstream_max_retries = 0\n'
        )
        return ["exec", "--json", "--skip-git-repo-check", "--sandbox", "danger-full-access"]
    config = home / "opencode.json"
    env.update({
        "OPENCODE_CONFIG": str(config), "CANARY_INFERENCE_KEY": key,
        "OPENCODE_DISABLE_AUTOUPDATE": "1", "OPENCODE_DISABLE_MODELS_FETCH": "1",
    })
    json_file(config, {"provider": {"subrouter": {
        "npm": "@ai-sdk/openai-compatible", "name": "Subrouter",
        "options": {"baseURL": base_url + "/v1", "apiKey": "{env:CANARY_INFERENCE_KEY}"},
        "models": {OPENAI_MODEL: {"name": OPENAI_MODEL}},
    }}, "model": "subrouter/" + OPENAI_MODEL})
    return ["run", "--format", "json"]


def run_turn(name, args, env, work, key, upstream, prompt, answer, tool=False):
    binary = f"/canary/clients/{name}"
    start = len(upstream.requests)
    try:
        result = subprocess.run(
            [binary, *args, prompt], env=env, cwd=work, stdin=subprocess.DEVNULL,
            capture_output=True, text=True, timeout=35,
        )
    except subprocess.TimeoutExpired as error:
        requests = upstream.requests[start:]
        diagnostic = (error.stdout or b"") + (error.stderr or b"")
        diagnostic = sanitized(diagnostic.decode(errors="replace"), key, upstream)
        raise RuntimeError(f"{name} timed out, requests {requests}\n{diagnostic}") from None
    requests = upstream.requests[start:]
    output = result.stdout + result.stderr
    if prompt == QUOTA_PROMPT and name == "codex":
        passed = result.returncode != 0 and any(
            event.get("type") == "turn.failed" and "429" in event.get("error", {}).get("message", "")
            for event in client_events(result.stdout)
        )
    else:
        passed = not result.returncode and answer in result.stdout
        if prompt == QUOTA_PROMPT:
            passed = passed and any(
                event.get("subtype") == "api_retry" and event.get("error_status") == 429
                or event.get("type") == "retry" and event.get("error", {}).get("status") == 429
                for event in client_events(result.stdout)
            )
    if not passed or (upstream.paths[name], True, True, prompt, tool) not in requests:
        diagnostic = sanitized(output, key, upstream)
        raise RuntimeError(f"{name} exit {result.returncode}, requests {requests}\n{diagnostic}")
    return result


def sanitized(output, key, upstream):
    for secret in (key, upstream.claude_key, upstream.openai_key, upstream.codex_token):
        output = output.replace(secret, "[redacted]")
    return output[-4500:]


def client_events(output):
    for line in output.splitlines():
        if line.startswith("{"):
            yield json.loads(line)


def session_id(name, output):
    field = dict(claude="session_id", codex="thread_id", opencode="sessionID")[name]
    for event in client_events(output):
        if event.get(field):
            return event[field]
    raise RuntimeError(f"{name} did not report a session ID")


def verify_client(name, root, key, upstream):
    home = root / name
    env = client_environment(home)
    work = home / "work"
    work.mkdir()
    (work / "canary.txt").write_text(TOOL_OUTPUT)
    binary = f"/canary/clients/{name}"
    version = subprocess.run(
        [binary, "--version"], env=env, cwd=work, capture_output=True, text=True, timeout=10, check=True,
    ).stdout.strip()
    command = client_command(name, home, env, key)
    run_turn(name, command, env, work, key, upstream, PROMPT, ANSWER)
    print(f"{version} streamed via {upstream.paths[name]}", flush=True)
    result = run_turn(name, command, env, work, key, upstream, TOOL_PROMPT, TOOL_ANSWER, tool=True)
    print(f"{name} executed a tool and returned its result", flush=True)
    original = session_id(name, result.stdout)
    resume = [*command, {"claude": "--resume", "codex": "resume", "opencode": "--session"}[name], original]
    result = run_turn(name, resume, env, work, key, upstream, RESUME_PROMPT, RESUME_ANSWER, tool=True)
    if session_id(name, result.stdout) != original:
        raise RuntimeError(f"{name} resumed with a different session ID")
    print(f"{name} resumed its tool session", flush=True)
    return command, env, work


def canary(subscriptions):
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="run-", dir="/canary/work") as scratch:
        root = Path(scratch)
        state = root / "state"
        env = client_environment(root / "server")
        env["SUBROUTER_STATE_DIR"] = str(state)
        with Upstream(root, subscriptions) as upstream:
            credentials = seed_tenants(state, upstream)
            threading.Thread(target=upstream.serve_forever, daemon=True).start()
            server = start_server("/canary/subrouter", env, upstream)
            try:
                wait_for_server(server)
                add_accounts(credentials, upstream)
                print("Inference key denied account uploads", flush=True)
                failures = []
                commands = {}
                for name in CLIENTS:
                    tenant = "native-opencode" if subscriptions and name == "opencode" else "native-canary"
                    key = credentials[tenant]["use"]
                    try:
                        command, client_env, work = verify_client(name, root, key, upstream)
                        commands[name] = (command, client_env, work, key)
                    except (RuntimeError, subprocess.SubprocessError) as error:
                        failures.append(str(error))
                for name, (command, client_env, work, key) in commands.items():
                    try:
                        run_turn(name, command, client_env, work, key, upstream, QUOTA_PROMPT, QUOTA_ANSWER)
                        outcome = "reported" if name == "codex" else "reported and retried"
                        print(f"{name} {outcome} the upstream HTTP 429", flush=True)
                    except (RuntimeError, subprocess.SubprocessError) as error:
                        failures.append(str(error))
                if failures:
                    raise RuntimeError("\n".join(failures))
            finally:
                server.terminate()
                try:
                    server.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    server.kill()
                    server.wait()
                upstream.shutdown()


def main():
    if sys.argv[1:2] == ["--inside-container"]:
        canary("--subscriptions" in sys.argv[2:])
        return 0
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default=IMAGE)
    parser.add_argument("--subscriptions", action="store_true", help="exercise synthetic Claude and Codex OAuth")
    for binary in ("subrouter", *CLIENTS):
        parser.add_argument(f"--{binary}", type=Path, required=True, help="path to the actual Linux executable")
    args = parser.parse_args()
    script = Path(__file__).resolve()
    work = script.parent.parent / "bin" / "native-config" / "runs"
    work.mkdir(parents=True, exist_ok=True)
    command = [
        "podman", "run", "--rm", "--pull=never", "--network", "none", "--userns", "keep-id", "--read-only",
        "--volume", f"{script}:/canary/run.py:ro",
        "--volume", f"{work}:/canary/work:rw",
        "--volume", f"{args.subrouter.resolve(strict=True)}:/canary/subrouter:ro",
    ]
    for name in CLIENTS:
        executable = getattr(args, name).resolve(strict=True)
        command.extend(["--volume", f"{executable}:/canary/clients/{name}:ro"])
    command.extend([args.image, "python3", "/canary/run.py", "--inside-container"])
    if args.subscriptions:
        command.append("--subscriptions")
    return subprocess.run(command).returncode


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, RuntimeError) as error:
        sys.exit(str(error))
