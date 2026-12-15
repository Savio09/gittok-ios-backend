import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from index_python import stage_sources
from prepare import eligible, Unsupported
from publish import publish_local
from worker import run_job


class LocalIndexTests(unittest.TestCase):
    def test_local_path_cannot_reserve_or_inherit_credentials(self):
        with tempfile.TemporaryDirectory() as tmp, patch("worker.subprocess.run") as run, \
                patch("worker.subprocess.check_output") as probe, patch("worker.publish_local") as publish:
            work = Path(tmp)
            run.return_value.returncode = 0
            self.assertEqual(run_job(SimpleNamespace(local_static=True, traces=work), work), "ready")
            self.assertEqual(run.call_count, 2)
            commands = [call.args[0] for call in run.call_args_list]
            self.assertIn("--bare-only", commands[0])
            self.assertIn("-I", commands[1])
            for call in run.call_args_list:
                self.assertEqual(set(call.kwargs["env"]),
                                 {"PATH", "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "PYTHONNOUSERSITE"})
            probe.assert_not_called()
            publish.assert_called_once_with(work, work)

    def test_public_token_is_removed_before_analyzing_sources(self):
        with tempfile.TemporaryDirectory() as tmp, patch("worker.subprocess.run") as run, patch("worker.publish_local"):
            work = Path(tmp)
            run.return_value.returncode = 0
            args = SimpleNamespace(local_static=True, traces=work, public_token="dummy")
            self.assertEqual(run_job(args, work), "ready")
            prep, index = run.call_args_list
            self.assertIn("GITHUB_PUBLIC_TOKEN", prep.kwargs["env"])
            self.assertNotIn("GITHUB_PUBLIC_TOKEN", index.kwargs["env"])
            self.assertNotIn("dummy", str(prep.args))

    def test_local_documentation_templates_do_not_hide_a_python_project(self):
        source = dict(type="blob", mode="100644", size=1, path="pkg/api.py")
        template = dict(source, path="docs/_templates/sidebar.html")
        tree = {"truncated": False, "tree": [source, template]}
        eligible(tree, bare_only=True)
        with self.assertRaises(Unsupported):
            eligible(tree)
        for entry in (dict(template, mode="120000"), dict(template, size=9 << 20),
                      dict(template, path="index.html"), dict(template, path="docs-app/index.html")):
            with self.assertRaises(Unsupported):
                eligible(dict(tree, tree=[source, entry]), bare_only=True)

    def test_only_write_bounded_regular_python_sources_to_scratch(self):
        with tempfile.TemporaryDirectory() as tmp, patch("index_python.subprocess.check_output") as cat:
            root = Path(tmp)
            sources = {name: {"blob": "abc", "coverage": "pending"}
                       for name in ("pkg/mod.py", "../outside.py", "/tmp/abs.py", ".git/a.py", "a\\b.py")}
            sources.update({"readme.md": {"coverage": "non-Python"}, "link.py": {"coverage": "non-regular"}})
            cat.return_value = b"abc blob 7\nx = 10\n\n"
            stage_sources(root, sources, root)
            self.assertEqual((root / "pkg/mod.py").read_bytes(), b"x = 10\n")
            self.assertEqual(cat.call_args.kwargs["input"], b"abc\n")

    def test_revision_mismatch_cannot_publish(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, data in (("job", dict(id=1, slug="o/r", commit="b"*40)),
                               ("repo", dict(id=1, full_name="o/r", private=False)),
                               ("index", dict(commit="c"*40))):
                (root / (name + ".json")).write_text(json.dumps(data))
            with self.assertRaisesRegex(ValueError, "differs"):
                publish_local(root, root / "traces")
            self.assertFalse((root / "traces").exists())
