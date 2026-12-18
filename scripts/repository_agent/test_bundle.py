import hashlib
import subprocess
import unittest
from pathlib import Path

from bundle import build


class BundleTests(unittest.TestCase):
    def test_bootstrap_and_refresh_have_fixed_file_lists(self):
        for fresh in [True, False]:
            script = build(fresh)
            subprocess.run(["bash", "-n"], input=script, text=True, check=True)
            self.assertEqual("install-vm.sh" in script, fresh)
            self.assertEqual("requirements.txt" in script, fresh)
            self.assertIn(
                hashlib.sha256(
                    Path(__file__).with_name("reader.py").read_bytes()
                ).hexdigest(),
                script,
            )
            self.assertNotIn("bridge.py", script)
            self.assertNotIn("GITHUB_PUBLIC_TOKEN", script)
            self.assertNotIn("az vm start", script)
            self.assertLess(len(script), 16384)
