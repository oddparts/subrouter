# /// script
# requires-python = ">=3.11"
# ///
"""Offline harness checks; the real native client acceptance remains optional."""
import importlib.util
import os
from pathlib import Path
import sys
import tempfile
import time
import unittest

spec = importlib.util.spec_from_file_location("canary", Path(__file__).with_name("claude-code-canary.py"))
canary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(canary)


class CanaryTests(unittest.TestCase):
    def test_projection_preserves_settings_without_reusing_cache(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            normal = root / "normal"
            normal.mkdir()
            ((normal / "settings.json").resolve()).write_text('{"model":"opus"}')
            (normal / "cache").mkdir()
            (normal / ".credentials.json").touch()
            destination = root / "output"
            canary.projection(normal, destination)
            self.assertTrue((destination / "settings.json").is_symlink())
            self.assertEqual((destination / "settings.json").resolve(), (normal / "settings.json").resolve())
            self.assertFalse((destination / "cache").exists())
            self.assertFalse((destination / ".credentials.json").exists())
            with self.assertRaises(ValueError):
                canary.projection(normal, normal / "unsafe")

    def test_kernel_policy_limits_network_and_settings_writes(self):
        result = canary.policy(Path('/fixture/output with "quotes"'), 41234)
        self.assertIn('(deny network*)', result)
        self.assertIn('localhost:41234', result)
        self.assertNotIn('localhost:*', result)
        self.assertIn('(deny file-write*)', result)
        self.assertNotIn('/Users/', result)
        self.assertIn('\\"quotes\\"', result)

    def test_fake_cli_is_bounded_and_output_is_not_persisted(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fake = root / "fake.py"
            fake.write_text('import time\nprint("Select model Local Canary Kimi K3",flush=True)\ntime.sleep(30)\n')
            before = time.monotonic()
            result = canary.run_picker([sys.executable, str(fake)], os.environ.copy(), root, timeout=.25)
            self.assertLess(time.monotonic() - before, 3)
            self.assertTrue(result['picker_open'])
            self.assertTrue(result['custom_visible'])
            self.assertEqual(list(root.iterdir()), [fake])


if __name__ == '__main__':
    unittest.main()
