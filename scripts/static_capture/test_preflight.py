import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from zipfile import ZipFile

from preflight import verify_bundle


class BundlePreflightTests(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name).resolve()
        self.page = b'<script src="app.js"></script>'
        files = {"index.html": self.page, "app.js": b"throw new Error('never execute');"}
        self.review = {
            "recipe": "static-web-v1", "runtime": "offline-browser", "repo_id": 42,
            "commit": "a" * 40, "entry": "index.html",
            "assets": {name: hashlib.sha256(data).hexdigest() for name, data in files.items()},
        }
        with ZipFile(self.root / "source.zip", "w") as archive:
            for name, data in files.items():
                archive.writestr(name, data)
        self.size = sum(map(len, files.values()))

    def verify(self):
        (self.root / "review.json").write_text(json.dumps(self.review))
        return verify_bundle(self.root, self.root / "site")

    def test_verifies_only_reviewed_http_bytes(self):
        result = self.verify()
        self.assertEqual(result, {"repo_id": 42, "commit": "a" * 40,
                                  "verified_http_files": 2, "verified_http_bytes": self.size})

    def test_rejects_changed_asset(self):
        self.review["assets"]["app.js"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.verify()

    def test_rejects_missing_entry(self):
        self.review["entry"] = "missing.html"
        with self.assertRaisesRegex(ValueError, "missing reviewed entry"):
            self.verify()
