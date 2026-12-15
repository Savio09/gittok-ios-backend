import tempfile
import unittest
from datetime import timedelta
from pathlib import Path

from azure import now, write_once
from watch import absent, find_target, labels, lifetime, owned


class WatchTests(unittest.TestCase):
    def test_lifecycle_is_fixed_by_purpose(self):
        for purpose in ("independent-expiry", "source-index-short"):
            self.assertEqual(lifetime(purpose), 120)
        for purpose in ("static-web-capture", "source-index"):
            self.assertEqual(lifetime(purpose), 600)
        with self.assertRaises(KeyError):
            lifetime("unknown")

    def test_fails_closed_on_foreign_and_duplicate_targets(self):
        attempt = "a" * 32
        row = {
            "id": "11111111-2222-3333-4444-555555555555",
            "labels": labels(attempt),
            "createdAt": now().isoformat(),
        }
        self.assertFalse(owned(row, "b" * 32))

        class Client:
            def data(self, *_):
                return 200, {"value": [row, row]}

        c = Client()
        c.attempt = attempt
        with self.assertRaisesRegex(ValueError, "duplicate"):
            find_target(c, now() - timedelta(seconds=1))
        self.assertFalse(absent(403, {"error": {"code": "SandboxNotFound"}}))
        self.assertFalse(absent(404, {"error": {"code": "GroupNotFound"}}))

    def test_immutable_create_receipt(self):
        with tempfile.TemporaryDirectory() as d:
            f = Path(d) / "create.json"
            write_once(f, {"attempt": "first"})
            with self.assertRaises(FileExistsError):
                write_once(f, {"attempt": "second"})
            self.assertIn("first", f.read_text())
