# /// script
# requires-python = ">=3.11"
# ///
"""Check Claude Code model discovery with normal settings and a private runtime."""
import argparse
import fcntl
import hashlib
import http.server
import json
import os
from pathlib import Path
import platform
import pty
import re
import select
import signal
import struct
import subprocess
import tempfile
import termios
import threading
import time

LABEL = "Local Canary Kimi K3"
STATIC_CONFIG = {"settings.json", "settings.local.json", "CLAUDE.md", "keybindings.json",
                 "agents", "commands", "hooks", "plugins", "rules", "skills"}
CATALOG_PATH = "/claude-code/v1/models"


def projection(config, destination):
    if destination.is_relative_to(config):
        raise ValueError("output must be outside the normal configuration directory")
    destination.mkdir(mode=0o700)
    for entry in config.iterdir():
        if entry.name in STATIC_CONFIG:
            (destination / entry.name).symlink_to(entry)
    global_state = config.parent / ".claude.json"
    if global_state.is_file() and not (destination / ".claude.json").exists():
        (destination / ".claude.json").symlink_to(global_state)


def policy(output, port):
    # JSON string escaping is compatible with Seatbelt string literals.
    return f'''(version 1)
(allow default)
(deny network*)
(allow network-outbound (remote ip "localhost:{port}"))
(deny file-write*)
(allow file-write* (subpath {json.dumps(str(output))}))
(allow file-write* (subpath "/dev"))
'''


class Gateway(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, delay=0):
        super().__init__(("127.0.0.1", 0), Handler)
        self.delay = delay
        self.requests = []


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, body):
        encoded = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        try:
            self.wfile.write(encoded)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def record(self):
        is_catalog = self.path.split("?", 1)[0] == CATALOG_PATH
        self.server.requests.append({"method": self.command,
                                     "path": CATALOG_PATH if is_catalog else "unexpected"})
        return is_catalog

    def do_GET(self):
        if not self.record():
            self.reply(404, {})
            return
        time.sleep(self.server.delay)
        self.reply(200, {"data": [{"id": "claude-sr.kimi.k3", "type": "model",
                                  "display_name": LABEL, "created_at": "2026-01-01T00:00:00Z"}],
                         "has_more": False})

    def do_POST(self):
        self.record()
        self.reply(503, {"error": {"type": "api_error", "message": "discovery-only canary"}})


def visible_text(output):
    text = output.decode(errors="replace")
    text = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", text)
    return re.sub(r"\s+", "", text).lower()


def run_picker(command, env, directory, delay=False, timeout=20):
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 50, 180, 0, 0))
    process = None
    output = bytearray()
    early = None
    events = [(1, b"/model"), (2, b"\r"), (8, b"\x1b"), (9, b"/model"), (10, b"\r")] if delay else [(8, b"/model"), (9, b"\r")]
    start = time.monotonic()
    try:
        process = subprocess.Popen(command, cwd=directory, env=env, stdin=slave,
                                   stdout=slave, stderr=slave, start_new_session=True)
        os.close(slave)
        slave = None
        while time.monotonic() - start < timeout and process.poll() is None:
            elapsed = time.monotonic() - start
            while events and elapsed >= events[0][0]:
                _, data = events.pop(0)
                if data == b"\x1b":
                    early = {"picker_open": "selectmodel" in visible_text(output),
                             "custom_visible": LABEL.replace(" ", "").lower() in visible_text(output)}
                os.write(master, data)
            if select.select([master], [], [], 0.1)[0]:
                try:
                    output.extend(os.read(master, 65536))
                except OSError:
                    break
                if len(output) > 1 << 20:
                    raise ValueError("terminal output exceeded the private in-memory limit")
    finally:
        if slave is not None:
            os.close(slave)
        if process is not None:
            # Also terminate children if the CLI parent exited before the bound.
            try:
                os.killpg(process.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait(timeout=2)
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        os.close(master)
    text = visible_text(output)
    return {"picker_open": "selectmodel" in text,
            "custom_visible": LABEL.replace(" ", "").lower() in text,
            "permission_error": "eperm" in text or "eacces" in text,
            "early_picker": early, "elapsed_seconds": round(time.monotonic() - start, 2)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--expected-version", required=True)
    parser.add_argument("--sha256", help="expected vendor manifest checksum")
    parser.add_argument("--normal-config-dir", type=Path, default=Path.home() / ".claude")
    parser.add_argument("--output-dir", type=Path, required=True)
    args = parser.parse_args()
    if platform.system() != "Darwin" or not Path("/usr/bin/sandbox-exec").is_file():
        parser.error("this canary requires macOS Seatbelt; no unsandboxed fallback is available")
    binary, config, parent = (p.expanduser().resolve() for p in (args.binary, args.normal_config_dir, args.output_dir))
    if not binary.is_file() or not config.is_dir() or parent.is_relative_to(config):
        parser.error("provide a binary, an existing normal config directory, and output outside that directory")
    with binary.open("rb") as source:
        digest = hashlib.file_digest(source, "sha256").hexdigest()
    if args.sha256 and digest != args.sha256.lower():
        parser.error("binary checksum does not match the supplied vendor checksum")
    parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    run = Path(tempfile.mkdtemp(prefix="claude-canary-", dir=parent))
    projection(config, run / "config")
    report = {"expected_version": args.expected_version, "binary_sha256": digest,
              "scope": "normal static settings; isolated runtime/cache; no inference or compaction proof", "runs": []}
    gateway = Gateway()
    thread = threading.Thread(target=gateway.serve_forever, daemon=True)
    thread.start()
    try:
        for mode in ("cold", "warm", "delayed"):
            if mode == "delayed":
                gateway.shutdown()
                gateway.server_close()
                gateway = Gateway(2.25)  # A new origin forces a genuine cache miss.
                threading.Thread(target=gateway.serve_forever, daemon=True).start()
            gateway.requests.clear()
            sandbox = run / "local-only.sb"
            sandbox.write_text(policy(run, gateway.server_port))
            command = ["/usr/bin/sandbox-exec", "-f", str(sandbox), str(binary)]
            env = {key: value for key, value in os.environ.items() if key.startswith("LC_") or key in {
                "PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TERM", "TERM_PROGRAM", "COLORTERM",
            }}
            env.update(CLAUDE_CONFIG_DIR=str(run / "config"), ANTHROPIC_AUTH_TOKEN="local-canary-only",
                       ANTHROPIC_BASE_URL=f"http://127.0.0.1:{gateway.server_port}/claude-code",
                       CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY="1", DISABLE_AUTOUPDATER="1",
                       TMPDIR=str(run))
            if mode == "cold":
                version = subprocess.run(command + ["--version"], env=env, cwd=run,
                                         capture_output=True, text=True, timeout=10)
                if version.returncode or version.stdout.strip() != f"{args.expected_version} (Claude Code)":
                    raise ValueError("binary did not report the exact expected Claude Code version")
            result = run_picker(command, env, run, delay=mode == "delayed")
            result.update(mode=mode, requests=list(gateway.requests))
            result["passed"] = (result["picker_open"] and result["custom_visible"] and not result["permission_error"]
                                and any(r["method"] == "GET" for r in gateway.requests)
                                and all(r["method"] == "GET" and r["path"] == CATALOG_PATH for r in gateway.requests))
            if mode == "delayed":
                result["passed"] = result["passed"] and bool(result["early_picker"] and result["early_picker"]["picker_open"])
            report["runs"].append(result)
            print(json.dumps(result), flush=True)
        report["passed"] = all(r["passed"] for r in report["runs"])
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        report.update(passed=False, failure_type=type(error).__name__)
        print(f"Canary failed: {error}", flush=True)
    finally:
        gateway.shutdown()
        gateway.server_close()
        path = run / "report.json"
        path.write_text(json.dumps(report, indent=2) + "\n")
        path.chmod(0o600)
        print(f"Report: {path}", flush=True)
    return 0 if report.get("passed") else 1


if __name__ == "__main__":
    raise SystemExit(main())
