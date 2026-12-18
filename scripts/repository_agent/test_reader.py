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
            self.assertIn("source.lower", prompt)
            self.assertNotIn("never import", prompt)
            return {
                "behavior": {
                    "ref": 1,
                    "note": "The transform function converts input to lowercase.",
                },
                "setup": {"ref": 4, "note": "The package is installed with pip."},
                "contribute": {"ref": 9999, "note": "Change the release."},
            }

        with patch("reader.ask", side_effect=decide):
            result = explore(JOB, list(files), files.__getitem__)
        self.assertEqual(len(seen), 2)
        self.assertTrue(result["notes"])
        self.assertNotIn("junk.py", result["files"])
        self.assertNotIn("../../secret.py", result["files"])
        self.assertNotIn("contribute", [n["kind"] for n in result["notes"]])
        self.assertLess(len(wire(result)), 3750)
        self.assertNotIn("secret", json.dumps(result))
