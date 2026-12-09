import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from prepare import eligible, Unsupported
from worker import Selections


class SourceSelections(unittest.TestCase):
    def test_poll_duplicates_and_restart_cannot_book_another_job(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            args = SimpleNamespace(jobs=directory, probe="probe", ledger=directory, ceiling=4500000)
            handler = SimpleNamespace(server=SimpleNamespace(args=args))
            job = {"id": 1, "slug": "sample/library", "commit": "a" * 40}
            def select(op):
                return Selections.select(handler, op, job)
            with patch("worker.subprocess.Popen") as spawn, patch("worker.subprocess.check_output") as budget:
                budget.return_value = b'{"unresolved_attempts":0,"reserved_usd_micros":4500000}'
                self.assertEqual(select("start"), "unavailable")
                budget.return_value = b'{"unresolved_attempts":0,"reserved_usd_micros":4000000}'
                self.assertEqual(select("check"), "unavailable")
                self.assertEqual(select("start"), "preparing")
                # The mock child never takes the inherited lock. Model a worker exit before publication.
                self.assertEqual(select("start"), "failed")
                work = directory / ("1-" + job["commit"])
                (work / "result.json").write_text(json.dumps({"state": "ready"}))
                self.assertEqual(select("start"), "ready")
                self.assertEqual(select("check"), "ready")
                spawn.assert_called_once()

    def test_tree_must_fit_and_have_no_web_entry(self):
        source = {"type":"blob", "mode":"100644", "size":1, "path":"pkg/main.py"}
        eligible({"truncated":False, "tree":[source]})
        for entry in [dict(source, path="index.HTML"), dict(source, mode="120000"), dict(source, size=9 << 20)]:
            with self.assertRaises(Unsupported):
                eligible({"truncated":False, "tree":[source, entry]})
