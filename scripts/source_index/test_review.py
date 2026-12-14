import ast
import unittest

from index_python import definition_context, visit

from publish import automatic_review, evidence, test_excerpt
from review import graph


class ContributionEvidence(unittest.TestCase):
    def setUp(self):
        def node(path, name, start, end):
            return dict(path=path, name=name, start=start, end=end)

        self.nodes = {
            "demo": node("demos/example.py", "main", 1, 6),
            "entry": node("pkg/api.py", "send", 1, 10),
            "core": node("pkg/convert.py", "encode", 11, 20),
            "parse": node("pkg/convert.py", "parse", 22, 57),
            "test": node("tests/test_api.py", "test_encode_unicode", 5, 13),
        }
        self.edges = [
            {"from": "demo", "to": "entry", "line": 2},
            {"from": "entry", "to": "core", "line": 8},
            {"from": "core", "to": "parse", "line": 16},
            {"from": "test", "to": "core", "line": 9},
        ]

    def steps(self):
        index = {"blocks": self.nodes, "edges": self.edges, "commit": "a" * 40}
        return automatic_review(index, {"id": 1, "full_name": "o/r"})["steps"]

    def test_prefers_tested_product_path_and_shows_complete_short_function(self):
        steps = self.steps()
        self.assertEqual([s["symbol"] for s in steps], ["encode", "parse"])
        self.assertEqual(steps[0]["lines"], [11, 20])
        self.assertEqual(steps[0]["focus"], [16, 16])
        self.assertEqual(steps[0]["test"], "test")
        self.assertIn("unicode", steps[0]["contribution"])
        self.assertIn("send", steps[0]["explanation"])
        self.assertNotIn("test", steps[-1])
        self.assertLessEqual(steps[-1]["lines"][1] - steps[-1]["lines"][0], 16)
        self.edges.reverse()
        self.assertEqual(self.steps(), steps)

    def test_wrapper_with_the_same_name_does_not_read_as_recursion(self):
        self.nodes["entry"]["name"] = "encode"
        first = self.steps()[0]
        self.assertEqual(first["explanation"], "encode calls parse on line 16.")

    def test_terminal_focus_prefers_a_real_decision_with_the_authors_description(self):
        tree = ast.parse("def parse(data):\n    'Read a record.'\n    if not data:\n        return None")
        context = definition_context(tree.body[0])
        self.assertEqual(context, {"purpose": "Read a record.", "decision": 3,
                                   "region": [3, 4], "kind": "branch", "condition": "not data"})
        self.nodes["parse"].update(purpose=context["purpose"], decision=51)
        last = self.steps()[-1]
        self.assertIn("Read a record.", last["explanation"])
        self.assertEqual(last["focus"], [51, 51])
        self.assertLessEqual(last["lines"][0], 51)
        self.assertGreaterEqual(last["lines"][1], 51)

    def test_highlight_includes_the_decision_and_a_concrete_case_to_check(self):
        class UnresolvedScript:
            def goto(self, *args, **kwargs):
                return []

        source = ("def send(items):\n"
                  "    for item in items:\n"
                  "        if item:\n"
                  "            encode(\n"
                  "                item)\n"
                  "    def nested():\n"
                  "        encode('inner')\n")
        blocks, calls = {}, []
        visit(ast.parse(source), None, source.splitlines(), "api.py", None,
              UnresolvedScript(), blocks, calls)
        self.assertEqual(calls[0]["region"], [3, 5])
        self.assertNotIn("region", calls[1])
        self.assertEqual(blocks["api.py:1"]["region"], [2, 5])
        self.edges[2].update(region=[13, 17], kind="branch")
        self.nodes["parse"].update(decision=52, region=[52, 57], kind="loop")
        first, last = self.steps()
        self.assertEqual(first["focus"], [13, 17])
        self.assertIn("unicode", first["contribution"])
        self.assertIn("condition", first["contribution"])
        self.assertEqual(last["focus"], [52, 57])
        self.assertIn("loop", last["contribution"])
        self.assertEqual(last["lines"][1], 57)

    def test_long_chain_focuses_on_one_arm_and_quotes_the_actual_condition(self):
        tree = ast.parse("def parse(item):\n    '''Read a\n    record. More detail.'''\n"
                         "    if item == 1:\n        return 'ok'\n"
                         + "".join(f"    elif item == {i}:\n        return {i}\n" for i in range(2, 8)))
        context = definition_context(tree.body[0])
        self.assertEqual(context["purpose"], "Read a record.")
        self.assertEqual(context["region"], [4, 5])
        self.nodes["parse"].update(context, start=1)
        last = self.steps()[-1]
        self.assertEqual(last["focus"], [4, 5])
        self.assertIn("item == 1", last["contribution"])

    def test_only_bounded_regions_containing_the_resolved_call_can_be_used(self):
        for region in ([11, 13], [11, 20], [16, 21], [17, 15], [True, 16]):
            self.edges[2].update(region=region, kind="branch")
            self.assertEqual(self.steps()[0]["focus"], [16, 16])
            self.assertNotIn("condition", self.steps()[0]["contribution"])

    def test_excerpt_includes_resolved_call_and_preserves_assertion_lines(self):
        lines = [f"line {i}" for i in range(1, 30)]
        index = {"edges": [dict(self.edges[-1], line=26)]}
        ref = {"start": 1, "end": 29}
        test_excerpt(ref, "test", "core", index, lines)
        self.assertEqual(ref["code"], "\n".join(lines[23:]))
        self.assertEqual((ref["start"], ref["call_line"], ref["end"]), (24, 26, 29))
        with self.assertRaises(ValueError):
            test_excerpt(ref, "test", "core", index, lines[:21])
        lines[-1] = "x" * 4096
        ref = {"start": 25, "end": 29}
        test_excerpt(ref, "test", "core", index, lines)
        self.assertNotIn("code", ref)

    def test_only_publish_highlighted_calls_and_direct_tests(self):
        index = {"blocks": self.nodes, "edges": self.edges}
        _, _, tests = graph(index)
        step = self.steps()[0]

        def details(**changes):
            return evidence(dict(step, **changes), self.nodes["core"], "core", "parse", index, tests)

        self.assertEqual(details()["test"], dict(path="tests/test_api.py", symbol="test_encode_unicode",
                                                 start=5, end=13))
        for invalid in (dict(test="demo"), dict(focus=[10, 16]), dict(focus=[12, 15])):
            with self.assertRaises(ValueError):
                details(**invalid)

    def test_single_file_without_tests_never_invents_a_test_or_repeats_a_cycle(self):
        self.edges = [self.edges[2], {"from": "parse", "to": "core", "line": 53}]
        steps = self.steps()
        self.assertEqual({s["symbol"] for s in steps}, {"encode", "parse"})
        self.assertEqual(len(steps), 2)
        for step in steps:
            self.assertNotIn("test", step)
            self.assertTrue(step["contribution"])
            lo, hi = step["lines"]
            self.assertTrue(lo <= step["focus"][0] <= step["focus"][1] <= hi)
            self.assertLessEqual(hi - lo, 16)

    def test_demo_can_enter_library_but_test_and_tool_only_paths_are_not_evidence(self):
        self.edges = self.edges[:1]
        self.assertEqual([s["symbol"] for s in self.steps()], ["main", "send"])
        self.nodes["demo"]["path"] = "tools/setup.py"
        with self.assertRaises(ValueError):
            self.steps()
        self.edges = [{"from": "test", "to": "entry", "line": 6}]
        with self.assertRaises(ValueError):
            self.steps()
