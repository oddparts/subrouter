"""Drive the pinned Claude Code client against the loopback Subrouter fixture."""

import fcntl
import json
import os
from pathlib import Path
import pty
import queue
import re
import select
import signal
import struct
import subprocess
import sys
import termios
import threading
import time


def picker(command, env, root, label):
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 50, 180, 0, 0))
    pending = bytearray()
    label = re.sub(r"\s", "", label.lower())

    def wait_for(expected):
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            if not select.select([master], [], [], max(0, deadline - time.monotonic()))[0]:
                break
            pending.extend(os.read(master, 65536))
            text = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", pending.decode(errors="replace"))
            visible = re.sub(r"\s", "", text.lower())
            if all(marker in visible for marker in expected):
                pending.clear()
                return visible
            if len(pending) > 1 << 20:
                raise AssertionError("picker exceeded the terminal output limit")
        raise AssertionError(f"picker did not render {expected}")

    try:
        with subprocess.Popen(command, cwd=root, env=env, stdin=slave, stdout=slave,
                              stderr=slave, start_new_session=True) as client:
            os.close(slave)
            slave = None
            try:
                wait_for(("❯",))
                deadline = time.monotonic() + 12
                while not (root / "catalog-ready").exists():
                    if time.monotonic() >= deadline or client.poll() is not None:
                        raise AssertionError("Claude Code did not finish fetching the gateway catalog")
                    time.sleep(0.05)
                for reopened in (False, True):
                    os.write(master, b"/model")
                    wait_for(("/model",))
                    os.write(master, b"\r")
                    screen = wait_for(("selectmodel", label))
                    if not reopened:
                        os.write(master, b"\x1b")
                        wait_for(("❯",))
                entry = re.search(r"(\d)\." + re.escape(label), screen)
                if not entry:
                    raise AssertionError("discovered model was not a selectable picker entry")
                os.write(master, entry[1].encode())
                wait_for(("setmodelto", label))
            finally:
                if client.poll() is None:
                    os.killpg(client.pid, signal.SIGKILL)
    finally:
        if slave is not None:
            os.close(slave)
        os.close(master)


def compaction(command, env, root):
    args = [*command, "--print", "--verbose", "--no-session-persistence", "--input-format", "stream-json",
            "--output-format", "stream-json", "--system-prompt", "Fixture instructions"]
    lines = queue.Queue()
    with subprocess.Popen(args, cwd=root, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, text=True) as client:
        def read():
            for line in client.stdout:
                lines.put(line)
            lines.put(None)

        thread = threading.Thread(target=read)
        thread.start()
        try:
            def turn(prompt, expected):
                request = {"type": "user", "message": {"role": "user", "content": prompt},
                           "session_id": "", "parent_tool_use_id": None}
                client.stdin.write(json.dumps(request) + "\n")
                client.stdin.flush()
                auto_compacted = False
                deadline = time.monotonic() + 20
                while time.monotonic() < deadline:
                    try:
                        line = lines.get(timeout=max(0, deadline - time.monotonic()))
                    except queue.Empty:
                        break
                    if line is None:
                        break
                    event = json.loads(line)
                    if event.get("type") == "system" and event.get("subtype") == "compact_boundary":
                        auto_compacted = event.get("compact_metadata", {}).get("trigger") == "auto"
                    if event.get("type") == "result":
                        if event.get("subtype") == "success" and event.get("result") == expected:
                            return auto_compacted
                        raise AssertionError(f"Claude Code did not return {expected}: {event.get('subtype')}")
                raise AssertionError(f"Claude Code ended before returning {expected}")

            turn("fixture-original remembers the word MAPLE", "fixture-ready MAPLE")
            if not turn("fixture-continue", "fixture-resumed"):
                raise AssertionError("Claude Code did not report an automatic compaction boundary")
            client.stdin.close()
            if client.wait(timeout=5):
                raise AssertionError("Claude Code exited unsuccessfully")
        finally:
            if client.poll() is None:
                client.kill()
            thread.join(timeout=5)


def main():
    binary, base_url, credential, version, model, label, directory = sys.argv[1:]
    root = Path(directory)
    (root / ".claude.json").write_text(json.dumps({"hasCompletedOnboarding": True, "theme": "dark",
        "projects": {str(root): {"hasTrustDialogAccepted": True}}}))
    env = {"HOME": str(root), "TMPDIR": str(root),
           "PATH": os.environ["PATH"], "SHELL": "/bin/sh", "TERM": "xterm-256color", "LANG": "C.UTF-8",
           "ANTHROPIC_AUTH_TOKEN": credential, "ANTHROPIC_BASE_URL": base_url,
           "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1",
           "DISABLE_AUTOUPDATER": "1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
           "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
           "NO_PROXY": "127.0.0.1"}
    result = subprocess.run([binary, "--version"], cwd=root, env=env, check=True,
                            capture_output=True, text=True, timeout=10)
    if result.stdout.strip() != f"{version} (Claude Code)":
        raise AssertionError("Claude Code version does not match the pinned fixture")
    command = [binary, "--tools", "", "--strict-mcp-config", "--setting-sources", ""]
    picker(command, env, root, label)
    compaction([*command, "--model", model], env, root)


if __name__ == "__main__":
    main()
