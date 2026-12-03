#!/usr/bin/env python3
"""Switch a Traefik service between two already-started Subrouter containers."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import stat
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request


def backend_url(value):
    url = urllib.parse.urlsplit(value)
    if (url.scheme not in ("http", "https") or url.hostname not in ("127.0.0.1", "::1")
            or not url.port or url.username or url.password or url.query or url.fragment
            or url.path not in ("", "/")):
        raise ValueError("backend URLs must name a loopback address and explicit port")
    return value.rstrip("/")


def selected(document):
    servers = document["http"]["services"]["subrouter"]["loadBalancer"]["servers"]
    if len(servers) != 1 or set(servers[0]) != {"url"}:
        raise ValueError("service subrouter must have exactly one backend URL")
    return servers[0]


def replace(path, document):
    fd, temporary = tempfile.mkstemp(dir=path.parent, prefix=".subrouter-", suffix=".tmp")
    try:
        with os.fdopen(fd, "w") as output:
            os.fchmod(output.fileno(), stat.S_IMODE(path.stat().st_mode))
            json.dump(document, output)
            output.write("\n")
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, path)
        directory = os.open(path.parent, os.O_RDONLY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(temporary).unlink(missing_ok=True)


def get(url, path, timeout, token=None):
    # A local backend probe must not be sent through an ambient HTTP proxy.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    request = urllib.request.Request(url.rstrip("/") + path)
    if token:
        request.add_unredirected_header("Authorization", "Bearer " + token)
    try:
        with opener.open(request, timeout=min(2, timeout)) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        error.close()
        raise


def identity(url, timeout):
    health = get(url, "/_subrouter/health", timeout)
    return health["build"]["commit"], health.get("generation_started_at")


def wait(check, timeout, interval=0.1):
    deadline, last = time.monotonic() + timeout, "unexpected response"
    while time.monotonic() < deadline:
        try:
            result = check(max(0.01, deadline - time.monotonic()))
            if result:
                return result
        except (OSError, ValueError, KeyError) as error:
            last = str(error)
        time.sleep(min(interval, max(0, deadline - time.monotonic())))
    raise RuntimeError(f"verification timed out: {last}")


def switch(route, gateway, candidate, previous, expected, timeout=15):
    candidate, previous = backend_url(candidate), backend_url(previous)
    if candidate == previous or not re.fullmatch(r"[0-9a-f]{40}", expected):
        raise ValueError("provide distinct backend URLs and a full source commit")
    route = Path(route)
    with route.with_suffix(".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        document = json.loads(route.read_text())
        server = selected(document)
        current = server["url"]
        if current not in (previous, candidate):
            raise ValueError("route selects a third backend; refusing to overwrite it")
        changed = current != candidate
        published = False

        def ready_candidate(remaining):
            if get(candidate, "/_subrouter/ready", remaining).get("ok"):
                found = identity(candidate, remaining)
                if found[0] == expected[:12]:
                    return found

        def serving_candidate(remaining):
            found = ready_candidate(remaining)
            return found and identity(gateway, remaining) == found

        try:
            found = wait(ready_candidate, timeout)
            if changed:
                if not found[1]:
                    try:
                        old_revision, _ = identity(previous, timeout)
                    except OSError:
                        old_revision = None
                    if old_revision == found[0]:
                        raise ValueError("same-revision switch requires a candidate that reports its generation")
                server["url"] = candidate
                published = True
                replace(route, document)
            wait(serving_candidate, timeout)
        except Exception as error:
            if published:
                # The candidate may already have accepted connections. Only
                # restore routing here; neither process is stopped.
                try:
                    wait(lambda remaining: get(previous, "/_subrouter/ready", remaining).get("ok"), timeout)
                    old = identity(previous, timeout)
                    latest = json.loads(route.read_text())
                    if selected(latest)["url"] not in (candidate, previous):
                        raise ValueError("route changed during verification")
                    selected(latest)["url"] = previous
                    replace(route, latest)
                    wait(lambda remaining: identity(gateway, remaining) == old, timeout)
                except Exception as rollback:
                    raise RuntimeError(f"{error}; could not confirm rollback: {rollback}; keep both containers") from error
                raise RuntimeError(f"{error}; previous backend restored; keep both containers") from error
            raise
        return {"active": candidate, "previous": previous, "revision": expected,
                "changed": changed}


def drain_status_main(argv):
    parser = argparse.ArgumentParser(description="Wait for a retired Subrouter worker to finish accepted requests.")
    parser.add_argument("--backend", required=True, help="retired loopback backend URL")
    parser.add_argument("--admin-token-file", required=True, type=Path)
    parser.add_argument("--timeout", type=float, default=60)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("timeout must be positive")
    try:
        backend = backend_url(args.backend)
        token = args.admin_token_file.read_text().strip()
        if not token:
            raise ValueError("empty token file")

        def drained(remaining):
            status = get(backend, "/_subrouter/drain-status", remaining, token)
            if not isinstance(status, dict):
                return False
            active = status.get("active_proxy_requests")
            return type(active) is int and active == 0 and status.get("retired", True) is True

        wait(drained, args.timeout, interval=2)
    except (OSError, RuntimeError, ValueError):
        parser.exit(1, "retired worker drain could not be confirmed\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--route", required=True, help="existing JSON-formatted Traefik service file")
    parser.add_argument("--gateway", required=True, help="client-facing Subrouter base URL")
    parser.add_argument("--candidate", required=True, help="private candidate URL")
    parser.add_argument("--previous", required=True, help="private previous URL, also used when retrying")
    parser.add_argument("--revision", required=True, help="candidate's full source commit")
    parser.add_argument("--timeout", type=float, default=15, help="verification timeout in seconds")
    args = parser.parse_args()
    if args.timeout <= 0:
        parser.error("timeout must be positive")
    try:
        result = switch(args.route, args.gateway, args.candidate, args.previous, args.revision, args.timeout)
    except (OSError, RuntimeError, ValueError, KeyError) as error:
        parser.exit(1, f"switch failed: {error}\n")
    print(json.dumps(result))


if __name__ == "__main__":
    if sys.argv[1:2] == ["drain-status"]:
        drain_status_main(sys.argv[2:])
    else:
        main()
