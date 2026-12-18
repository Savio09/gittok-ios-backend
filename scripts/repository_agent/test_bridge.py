import base64
import json
import tempfile
import unittest
import zlib
from pathlib import Path
from unittest.mock import patch

from bridge import check_report, decode, publish, run_command
from reader import MODEL, wire

JOB = {"id": 420, "slug": "example/project", "commit": "a" * 40}
FILES = {
    "lib/api.py": "# Header\ndef clean(text):\n    return text.strip()\n",
    "pyproject.toml": 'requires-python = ">=3.9"',
}
NOTE = {
    "kind": "behavior",
    "summary": "The clean function removes whitespace from both ends of the input.",
    "path": "lib/api.py",
    "line": 2,
    "quote": "def clean(text):\nreturn text.strip()",
}
RESULT = dict(JOB, model=MODEL, files=list(FILES), notes=[NOTE])


class BridgeTests(unittest.TestCase):
    def test_azure_shell_has_no_untrusted_interpolation(self):
        with patch("bridge.subprocess.check_output", return_value=wire(RESULT)) as call:
            self.assertEqual(run_command(JOB), RESULT)
            args = call.call_args.args[0]
            script = args[args.index("--scripts") + 1]
            self.assertNotIn(JOB["slug"], script)
            self.assertIn("runuser -u gittok-reader", script)
            self.assertNotIn("start", args)
            self.assertEqual(json.loads(base64.b64decode(script.split()[-1])), JOB)
            with self.assertRaises(ValueError):
                run_command(dict(JOB, slug="foo/$(echo)"))
            self.assertEqual(call.call_count, 1)

    def test_transport_ignores_diagnostics_but_has_one_bounded_payload(self):
        self.assertEqual(decode("[stdout]\n" + wire(RESULT) + "\n[stderr]\n"), RESULT)
        for message in (
            "",
            wire(RESULT) + "\n" + wire(RESULT),
            "GITTOK1 " + base64.b64encode(zlib.compress(b" " * 80000)).decode(),
        ):
            with self.assertRaises(ValueError):
                decode(message)

    def test_reopens_each_blob_before_publishing(self):
        with tempfile.TemporaryDirectory() as temp:
            target = Path(temp)
            with patch("bridge.download", side_effect=lambda job, name: FILES[name]):
                publish(target, JOB, RESULT)
            paths = list((target / "reports").glob("*.json"))
            self.assertEqual(len(paths), 1)
            self.assertEqual(json.loads(paths[0].read_text())["documents"], FILES)

    def test_reject_identity_mismatch_invented_quote_duplicate_or_dangerous_notes(self):
        for changed in (
            dict(RESULT, id=1),
            dict(RESULT, commit="b" * 40),
            dict(RESULT, model="another"),
            dict(RESULT, files=["../api.py"]),
            dict(RESULT, notes=[NOTE, NOTE]),
            *(
                dict(RESULT, notes=[dict(NOTE, **values)])
                for values in (
                    {"line": 1},
                    {"quote": "fake"},
                    {"summary": "Try sudo rm -rf today."},
                    {"kind": "setup"},
                )
            ),
        ):
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                check_report(JOB, changed, lambda job, name: FILES[name])
