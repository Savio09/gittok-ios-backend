"""The guest can propose source locations, never instructions or shell tools."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

from setup_agent import verified_documents, inventory
from azure_index import pinned_wheels


class SetupAgentTests(unittest.TestCase):
    def setUp(self):
        self.blobs = {}
        rows = []
        for i, (path, text, mode) in enumerate((
            ("README.rst", "Install\n=======\npip install demo", "100644"),
            ("README-hacking.md", "[Tests](docs/testing.md)\n[not local](https://example.org)\nmake bootstrap", "100644"),
            ("docs/testing.md", "## Testing\npytest\n[Loop](README-hacking.md)", "100644"),
            ("docs/building.md", "make test", "120000"),
            ("docs/installation.md", "a"*150000, "100644"),
            ("src/README.md", "pip install wrong", "100644"),
            ("setup.py", "raise RuntimeError('untrusted')", "100644"),
        ), start=1):
            oid = f"{i:040x}"
            self.blobs[oid] = text.encode()
            rows.append(f"{mode} blob {oid} {len(text)}\t{path}".encode())
        self.allowed = inventory(rows)

    def test_manifest_supports_both_wheel_tags(self):
        self.assertEqual(set(dict(pinned_wheels())), {"pocketflow-0.0.3-py3-none-any.whl",
            "jedi-0.19.2-py2.py3-none-any.whl", "parso-0.8.4-py2.py3-none-any.whl"})

    def test_proposals_cannot_inject_files_or_text(self):
        self.assertEqual(set(self.allowed), {"README.rst", "README-hacking.md", "docs/testing.md"})
        for bad in [[".env"], ["setup.py"], ["../README.rst"], ["README.rst"]*2,
                    ["docs/building.md"], ["docs/installation.md"], {"README.rst": "payload"}]:
            with self.assertRaises(ValueError):
                verified_documents(self.allowed, bad, self.blobs.__getitem__)

    @unittest.skipUnless(importlib.util.find_spec("pocketflow"), "run with pinned source index wheels")
    def test_flow_follows_only_bounded_local_guides_and_reopens_blobs(self):
        from setup_agent import investigate
        selected = investigate(self.allowed, self.blobs.__getitem__)
        self.assertEqual(set(selected), set(self.allowed))
        self.assertEqual(len(selected), 3)
        docs = verified_documents(self.allowed, selected, self.blobs.__getitem__)
        self.assertEqual(docs["docs/testing.md"], "## Testing\npytest\n[Loop](README-hacking.md)")

    def test_without_call_path_still_publishes_setup_for_correct_revision(self):
        from publish import _publish_graph
        from review import NoReadingPath
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            def git(*args):
                return subprocess.check_output(["git", "-C", tmp, *args]).decode().strip()
            git("init", "--quiet", "--template=")
            git("remote","add","origin","https://github.com/o/project.git")
            (root / "README.md").write_text("# Install\npip install demo")
            git("add", "README.md")
            git("-c","user.name=test","-c","user.email=test@example.invalid","-c","commit.gpgSign=false",
                "-c","core.hooksPath=/dev/null","commit","--quiet","-m","sample")
            commit = git("rev-parse","HEAD")
            index = dict(commit=commit, files={"README.md":{"blob":git("rev-parse","HEAD:README.md")}},
                         setup_documents=["README.md"], blocks={}, edges=[])
            metadata = dict(private=False,id=9,full_name="o/project")
            with self.assertRaises(NoReadingPath):
                _publish_graph(index, root, metadata, root/"output", "local_static")
            file = root/"output"/"setup"/f"9-{commit}.json"
            self.assertEqual(json.loads(file.read_bytes())["documents"], {"README.md":"# Install\npip install demo"})
            self.assertFalse((root/"output"/file.name).exists())
