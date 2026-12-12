# /// script
# requires-python = ">=3.9"
# dependencies = []
# ///
"""Exercise the npm and Python launchers against local release fixtures."""

import functools
import hashlib
import http.server
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
import subrouter_cli


class ReleaseHandler(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith("/denied?"):
            self.send_error(403, f"Access denied for {self.path}")
            return
        super().do_GET()

    def log_message(self, *_):
        pass


@unittest.skipIf(sys.platform == "win32", "release fixtures use POSIX shell scripts")
class LauncherCacheTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.releases = self.root / "releases"
        self.releases.mkdir()

        handler = functools.partial(ReleaseHandler, directory=self.releases)
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.base_url = f"http://127.0.0.1:{server.server_port}"

    def run_launcher(self, launcher, source, **env_overrides):
        command = {
            "npm": ["node", str(ROOT / "npm/bin/sr.js")],
            "python": [sys.executable, "-c", "from subrouter_cli import sr; sr()"],
        }[launcher]
        env = os.environ.copy()
        env.pop("SUBROUTER_BIN", None)
        env["SUBROUTER_INSTALL_DIR"] = str(self.root / launcher)
        env["SUBROUTER_DOWNLOAD_BASE"] = f"{self.base_url}/{source}"
        env["CURL_HOME"] = str(self.root)
        env["NO_PROXY"] = env["no_proxy"] = "127.0.0.1"
        env.update(env_overrides)
        return subprocess.run(command, cwd=ROOT, env=env, capture_output=True, text=True, timeout=10)

    def release(self, source, asset):
        directory = self.releases / source
        directory.mkdir()
        payload = f"#!/bin/sh\nprintf '%s\\n' '{source}'\n".encode()
        (directory / asset).write_bytes(payload)
        checksum = hashlib.sha256(payload).hexdigest()
        (directory / "SHA256SUMS").write_text(f"{checksum}  {asset}\n")
        return directory

    def launchers(self):
        versions = {
            "npm": json.loads((ROOT / "package.json").read_text())["version"],
            "python": subrouter_cli.VERSION,
        }
        platform = subrouter_cli._go_platform()
        arch = subrouter_cli._go_arch()
        for launcher, version in versions.items():
            yield launcher, version, f"subrouter_{version}_{platform}_{arch}"

    def test_source_ignores_version_only_cache(self):
        for launcher, version, asset in self.launchers():
            with self.subTest(launcher=launcher):
                legacy = self.root / launcher / version / asset
                legacy.parent.mkdir(parents=True)
                legacy.write_text("#!/bin/sh\necho legacy\n")
                legacy.chmod(0o755)
                source = f"{launcher}-new"
                self.release(source, asset)
                result = self.run_launcher(launcher, source)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), source)

    def test_source_switch_uses_its_own_cache(self):
        for launcher, _, asset in self.launchers():
            with self.subTest(launcher=launcher):
                first = f"{launcher}-first"
                second = f"{launcher}-second"
                self.release(first, asset)
                second_release = self.release(second, asset)
                for source in (first, second):
                    result = self.run_launcher(launcher, source)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.strip(), source)

                second_release.rename(second_release.with_name(f"{second}-offline"))
                cached = self.run_launcher(launcher, second + "/")
                self.assertEqual(cached.returncode, 0, cached.stderr)
                self.assertEqual(cached.stdout.strip(), second)

                missing = self.run_launcher(launcher, "missing")
                self.assertNotEqual(missing.returncode, 0)
                self.assertEqual(missing.stdout, "")
                self.assertIn("404", missing.stderr)


    def test_download_error_hides_private_url(self):
        secret = "synthetic-release-secret"
        for launcher, _, asset in self.launchers():
            with self.subTest(launcher=launcher):
                result = self.run_launcher(launcher, f"denied?key={secret}")
                self.assertNotEqual(result.returncode, 0)
                self.assertTrue("403" in result.stderr, "HTTP status missing from the download error")
                self.assertTrue(asset in result.stderr, "asset name missing from the download error")
                self.assertFalse(secret in result.stderr, "download error exposed the URL credential")
                self.assertFalse(secret in result.stdout, "download printed the URL credential")

    def test_curl_transport_error_ignores_partial_payload(self):
        curl = self.root / "curl"
        curl.write_text("#!/bin/sh\nprintf '%s' 'fixture-payload-404'\nexec sleep 1\n")
        curl.chmod(0o755)

        preload = self.root / "limit-curl-buffer.js"
        preload.write_text(
            'const childProcess = require("node:child_process");\n'
            'const spawnSync = childProcess.spawnSync;\n'
            'childProcess.spawnSync = (command, args, options) =>\n'
            '  spawnSync(command, args, {...options, maxBuffer: 1});\n'
        )

        result = self.run_launcher(
            "npm",
            "unused",
            PATH=os.pathsep.join((str(self.root), os.environ.get("PATH", os.defpath))),
            NODE_OPTIONS=f'--require "{preload}"',
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue("curl error ENOBUFS" in result.stderr, "expected a curl transport error")
        self.assertFalse("fixture-payload" in result.stderr, "download error printed child output")
        self.assertFalse("fixture-payload" in result.stdout, "launcher printed child output")


if __name__ == "__main__":
    unittest.main()
