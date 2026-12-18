import importlib.util
import json
import unittest
from unittest.mock import patch

from reader import audit, explore, manifest, packets, validate_job, wire

SHA = "a" * 40
JOB = {"id": 12, "slug": "example/project", "commit": SHA}


class ReaderTests(unittest.TestCase):
    def test_only_public_github_coordinates_are_accepted(self):
        validate_job(JOB)
        for key, value in (
            ("id", True),
            ("slug", "host/a;b"),
            ("slug", "a/.."),
            ("slug", "user/repo/foo"),
            ("commit", "main"),
            ("commit", SHA + " "),
        ):
            with self.assertRaises(ValueError):
                validate_job(dict(JOB, **{key: value}))

    def test_inventory_ignores_unsafe_paths_symlinks_codecs_and_build_outputs(self):
        paths = (
            "lib/foo.py",
            "README.md",
            "CONTRIBUTING.md",
            "test/test_utils.py",
            ".env",
            "node_modules/thing/api.js",
            "x/../file.py",
            "dist/main.js",
            "a\nb.md",
        )
        entries = [f"100644 blob {SHA} 10\t{x}".encode() for x in paths]
        entries += [
            f"120000 blob {SHA} 12\tlink.md".encode(),
            f"100644 blob {SHA} 9000000\tbig.py".encode(),
        ]
        self.assertEqual(set(manifest(entries)), set(paths[:4]))

    def test_developer_context_survives_many_implementation_files(self):
        files = {
            f"src/lib{i}.py": "def foo():\n    return 42\n" * 100 for i in range(8)
        }
        files.update(
            {
                "README-hacking.md": "changes we can accept. Generally, we are not keen on new features.\n| Prepare virtualenv | make bootstrap |",
                "pyproject.toml": 'requires-python = ">=3.9"',
            }
        )
        rows = packets(files)
        self.assertLessEqual(len(rows), 55)
        self.assertTrue(any("new features" in r["quote"] for r in rows))
        self.assertTrue(any("bootstrap" in r["quote"] for r in rows))
        self.assertTrue(any("3.9" in r["quote"] for r in rows))

    def test_comments_and_unshown_batch_returns_are_not_evidence(self):
        rows = packets(
            {
                "index.js": "// Execute the function and capture the result promise\nconst result = (async () => task())();\nif (active < limit && queue.size > 0) {\n    active++;\n    queue.shift().run();\n}"
            }
        )
        self.assertFalse(any(x["quote"].startswith("//") for x in rows))
        self.assertTrue(any("queue.shift" in x["quote"] for x in rows))
        invented = (
            "The function returns a promise that resolves when all tasks are done."
        )
        for n in range(len(rows)):
            self.assertIsNone(audit("behavior", invented, n + 1, rows))

    def test_version_does_not_include_the_next_manifest_field(self):
        rows = packets({"pyproject.toml": 'requires-python = ">=3.9"\nauthors = []'})
        self.assertEqual(rows[0]["quote"], 'requires-python = ">=3.9"')

    def test_version_must_be_in_cited_span(self):
        lines = packets(
            {
                "pyproject.toml": '[build-system]\nrequires = ["hatchling"]\n\nrequires-python = ">=3.9"'
            }
        )
        self.assertIsNone(
            audit("setup", "The project requires Python 3.9 or later.", 1, lines)
        )

    def test_report_uses_original_line_nos_and_ignores_generated_commands(self):
        lines = packets(
            {
                "README.md": "# Hi\n\n## Install\npip install demo\n",
                "src/demo.py": "def transform(source):\n    return source.lower()\n",
            }
        )
        self.assertTrue(
            any(
                row["line"] == 4 and row["quote"] == "pip install demo" for row in lines
            )
        )
        for value in (
            "sudo rm -rf /",
            "Visit https://example.org for the fix",
            "Run pip install danger",
            "a" * 370,
        ):
            self.assertIsNone(audit("setup", value, 1, lines))
        self.assertIsNone(
            audit(
                "setup", "Use a local environment for this Python wheel.", 4123, lines
            )
        )

    @unittest.skipUnless(
        importlib.util.find_spec("pocketflow"), "install the pinned worker environment"
    )
    def test_model_selects_a_source_then_gets_only_admitted_lines(self):
        files = {
            "README.md": "# Test\n\n## Install\npip install demo\n",
            "src/demo.py": "def transform(source):\n    return source.lower()\n",
            "junk.py": "raise RuntimeError('never import this')",
        }
        seen = []

        def decide(prompt, schema):
            seen.append(prompt)
            if len(seen) == 1:
                return {"files": ["src/demo.py", "../../secret.py", "README.md"]}
            if len(seen) == 3:
                self.assertNotIn("Install", prompt)
                self.assertNotIn("demo", prompt)
                return {
                    "sentence": "The transform function converts input to lowercase."
                }
            self.assertIn("source.lower", prompt)
            self.assertNotIn("never import", prompt)
            return {
                "behavior": {
                    "ref": "1",
                    "note": "The transform function converts input to lowercase.",
                },
                "setup": {"ref": "4", "note": "The package is installed with pip."},
                "contribute": {"ref": 9999, "note": "Change the release."},
            }

        with patch("reader.ask", side_effect=decide):
            result = explore(JOB, list(files), files.__getitem__)
        self.assertEqual(len(seen), 3)
        self.assertTrue(result["notes"])
        self.assertNotIn("junk.py", result["files"])
        self.assertNotIn("../../secret.py", result["files"])
        self.assertNotIn("contribute", [n["kind"] for n in result["notes"]])
        self.assertLess(len(wire(result)), 3750)
        self.assertNotIn("secret", json.dumps(result))
