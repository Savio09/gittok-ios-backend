import ast
import unittest
from types import SimpleNamespace
from pathlib import Path

from index_python import visit
from lesson_facts import annotate, describe, documented_example
from lessons import transfer
from publish import test_excerpt, validated_example
from review import automatic_review


class LessonFactsTests(unittest.TestCase):
    def index(self, source):
        class Definitions:
            def goto(self, line, column, follow_imports):
                name = source.splitlines()[line - 1][:column + 1].split()[-1].split("(")[-1]
                n = {"transform": 1, "normalize": 6}.get(name)
                return [SimpleNamespace(module_path=Path("/pkg/api.py"), type="function", line=n)] if n else []
        nodes, calls = {}, []
        parts = source.split("\n# tests\n")
        for path, part in zip(["api.py", "tests/test_api.py"], parts):
            tree = ast.parse(part)
            lines = part.splitlines()
            before = len(calls)
            script = Definitions()
            if path.startswith("tests"):
                script.goto = lambda *_, **kwargs: [
                    SimpleNamespace(module_path=Path("/pkg/api.py"), type="function", line=1)]
            visit(tree, None, lines, path, Path("/pkg"), script, nodes, calls)
            annotate(tree, lines, path, nodes, calls[before:])
        return dict(blocks=nodes, edges=[e for e in calls if e.get("to") in nodes], commit="a"*40)

    def setUp(self):
        self.source = """def transform(s):
    'Clean a label.'
    text = normalize(s)
    return text

def normalize(s):
    if not s:
        return None
    return s.lower()
# tests
def test_transform():
    assert transform("BIG") == "big"
"""

    def test_call_flows_to_named_binding_and_a_verified_prediction(self):
        index = self.index(self.source)
        plan = automatic_review(index, dict(id=42, full_name="a/b"))
        a, b = plan["steps"]
        self.assertEqual(plan["title"], "Clean a label")
        self.assertIn("normalize(s)", a["explanation"])
        self.assertIn("text", a["explanation"])
        self.assertEqual(a["call_name"], "normalize")
        self.assertEqual(b["caller_count"], 1)
        self.assertIn("returns None", b["explanation"])
        self.assertEqual(a["example"]["expected"], '"big"')
        self.assertEqual(a["example"]["alternative"], "'BIG'")
        ref = {"start": 1, "end": 2}
        lines = self.source.split("# tests\n")[1].splitlines()
        test_excerpt(ref, a["test"], "api.py:1", index, lines, a["test_line"])
        def check():
            return validated_example(a, ref, "api.py:1", index["blocks"]["api.py:1"], [], index)
        self.assertEqual(check(), a["example"])
        ref.update(code='def test_transform():\n    assert transform("BIG") == "other"')
        self.assertIsNone(check())
        with self.assertRaises(ValueError):
            test_excerpt(ref, a["test"], "api.py:1", index, lines, 1)

    def test_ambiguous_expectations_never_turn_into_predictions(self):
        for line in ("assert transform(x) != 0", "assert transform(x) == expected",
                     "assert not transform(x)", "assert 0 < transform(x) < 4"):
            index = self.index(self.source.replace('assert transform("BIG") == "big"', line))
            step = automatic_review(index, dict(id=42, full_name="a/b"))["steps"][0]
            self.assertNotIn("example", step)
            self.assertIn("test", step)

    def test_contribution_uses_real_collection_arguments_or_result_names(self):
        for assignment, hint in [
            ("head = transform(3, xs)", "transform(0, xs)"),
            ("head, rest = transform(xs)", "both head and rest"),
        ]:
            source = self.source.replace('assert transform("BIG") == "big"', assignment + "\n    assert head == [1]")
            step = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"][0]
            self.assertIn(hint, step["contribution"])
            self.assertEqual(step["example"]["expected"], "[1]")

    def test_unrelated_assertion_is_not_a_prediction(self):
        for stmt in ("result = transform(x)", "transform(x)", "assert transform(x) != 1"):
            source = self.source.replace('assert transform("BIG") == "big"', stmt + "\n    assert other == 3")
            step = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"][0]
            self.assertNotIn("example", step)

    def test_only_suggest_an_omitted_default(self):
        for args, expected in [("xs", True), ("xs, 2", False), ("xs, limit=3", False), ("*data", False)]:
            source = self.source.replace("transform(s)", "transform(s, limit=1)")
            source = source.replace('assert transform("BIG") == "big"',
                                    f"head, rest = transform({args})\n    assert head == [1]")
            step = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"][0]
            self.assertEqual("limit=0" in step["contribution"], expected)

    def test_called_class_highlights_constructor_and_not_a_long_docstring(self):
        source = """def transform(s):
    'Clean a label.'
    item = normalize(s)
    return item

class normalize:
    '''A label.

    Usage instructions.
    '''
    def __init__(self, s):
        self.text: str = s
"""
        first, step = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"]
        self.assertIn("item.text", first["contribution"])
        self.assertEqual(step["focus"], [12, 12])
        self.assertIn("stores s in self.text", step["explanation"])
        self.assertIn("different s values", step["contribution"])
        self.assertGreater(step["lines"][0], 9)

    def test_chained_observation_can_suggest_one_changed_argument(self):
        source = self.source.replace('assert transform("BIG") == "big"', 'assert transform(4).hour == 4')
        step = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"][0]
        self.assertIn("transform(5)", step["contribution"])
        self.assertEqual(step["example"]["expression"], "transform(4).hour")

    def test_forwarded_calls_distinguish_same_named_methods(self):
        tree = ast.parse("def parse(text):\n    return parser.parse(text)")
        stmt = tree.body[0].body[0]
        edge = describe(stmt.value, {stmt.value: stmt})
        title, flow = transfer({"name": "parse"}, edge)
        self.assertIn("text", title)
        self.assertIn("passes text to parser.parse", flow)

    def test_documented_examples_require_a_literal_call_and_matching_source_pair(self):
        lines = ["def clean(s):", '    """Clean text.', "    >>> clean('Hi')", "    'hi'", '    """']
        node = ast.parse("\n".join(lines)).body[0]
        example = documented_example(node, lines)
        self.assertEqual(example["kind"], "doc")
        self.assertEqual(example["expected"], "'hi'")
        def check():
            return validated_example({"example": example}, None, "", {"example": example, "start": 1, "end": 5}, lines, {})
        self.assertIn("clean('Hi')", check()["code"])
        lines[3] = "    other()"
        self.assertIsNone(check())
        self.assertIsNone(documented_example(node, lines))
        lines[2:4] = ["    >>> unrelated('Hi')", "    'hi'"]
        self.assertIsNone(documented_example(node, lines))

    def test_calls_inside_the_same_file_can_form_a_path_without_tests(self):
        index = self.index(self.source.split("# tests")[0])
        a, b = automatic_review(index, dict(id=42, full_name="a/b"))["steps"]
        self.assertEqual(a["path"], b["path"])
        self.assertNotEqual(a["symbol"], b["symbol"])
        self.assertNotIn("test", a)
        self.assertNotIn("example", b)

    def test_nearby_source_notes_are_backed_by_visible_comments(self):
        source = self.source.replace("    if not s:", "    # TODO: exercise the empty input\n    if not s:")
        steps = automatic_review(self.index(source), dict(id=42, full_name="a/b"))["steps"]
        self.assertIn("exercise the empty input", steps[1]["contribution"])
        self.assertLessEqual(steps[1]["lines"][0], 7)
        self.assertNotIn("exercise the empty input", steps[0]["contribution"])
        source = self.source.replace("    if not s:", "    value = '# TODO: imaginary request'\n    if not s:")
        self.assertNotIn("notes", self.index(source)["blocks"]["api.py:6"])
