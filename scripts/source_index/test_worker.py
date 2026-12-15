import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from azure_index import lease
from prepare import eligible, github, Unsupported
from worker import Selections, admitted


class SourceSelections(unittest.TestCase):
    def test_authenticated_metadata_requires_empty_scopes_on_every_response(self):
        token = "ghp_" + "x" * 36
        with patch("prepare.urllib.request.build_opener") as factory:
            op = factory.return_value.open
            response = op.return_value.__enter__.return_value
            response.read.return_value = b'{"id":42}'
            for invalid in (None, ["repo"], ["", "admin:org"]):
                response.headers.get_all.return_value = invalid
                with self.assertRaisesRegex(ValueError, "scopes"):
                    github("org/repo", token)
            response.read.assert_not_called()
            response.headers.get_all.return_value = [""]
            self.assertEqual(github("org/repo", token), {"id": 42})
            self.assertEqual(op.call_count, 4)
            request = op.call_args.args[0]
            self.assertEqual(request.host, "api.github.com")
            self.assertNotIn("Authorization", request.headers)
            self.assertTrue(request.has_header("Authorization"))
            with self.assertRaises(ValueError):
                github("org/repo", "not-a-classic-token")
            self.assertEqual(op.call_count, 4)

    def test_short_lease_is_only_for_one_exact_selection(self):
        job = dict(id=7, slug="sample/library", commit="a" * 40)
        args = SimpleNamespace(short_selection=job, ceiling=4750000)
        budget = dict(reserved_usd_micros=4500000, unresolved_attempts=0)
        self.assertTrue(admitted(args, job, budget))
        for other in (dict(job, id=1), dict(job, slug="b/c"), dict(job, commit="f" * 40)):
            self.assertFalse(admitted(args, other, budget))
        self.assertFalse(admitted(args, job, dict(budget, unresolved_attempts=1)))
        self.assertFalse(admitted(args, job, dict(budget, reserved_usd_micros=4500001)))
        args.short_selection = None
        self.assertFalse(admitted(args, job, budget))

    def test_small_project_limits_before_reservation(self):
        source = dict(type="blob", mode="100644", size=1, path="pkg/api.py")
        eligible(dict(truncated=False, tree=[source]), short_index=True)
        for files in ([source] * 101, [dict(source, size=(1 << 20) + 1)]):
            tree = dict(truncated=False, tree=files)
            eligible(tree)
            with self.assertRaises(Unsupported):
                eligible(tree, short_index=True)
        with self.assertRaises(ValueError):
            lease(True, (256 << 10) + 1)

    def test_price_binds_to_a_different_expiry_and_cleanup_purpose(self):
        for short, expiry, mode, amount, purpose in (
                (True, 120, "reserve-short-index", 0.25, "source-index-short"),
                (False, 600, "reserve-index", 0.50, "source-index")):
            manifest, command, max_usd = lease(short, 256 << 10)
            self.assertEqual((command, max_usd), (mode, amount))
            self.assertEqual(manifest["labels"]["purpose"], purpose)
            self.assertEqual(manifest["lifecycle"]["autoDeletePolicy"], {
                "enabled": True, "trigger": "AfterCreation", "deleteIntervalInSeconds": expiry})
            self.assertEqual(manifest["egressPolicy"]["http"]["defaultAction"], "Deny")
            self.assertEqual(manifest["egressPolicy"]["transportRules"]["defaultAction"], "Deny")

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
