import unittest
from unittest.mock import Mock, patch

from observe import TODO_TASK, board, choose, observe_todo


def tile(x, y):
    return {
        "nodeName": "DIV",
        "attributes": ["class", f"tile tile-2 tile-position-{x}-{y}"],
        "children": [{"nodeName": "#text", "nodeValue": "2"}],
    }


class BoardObserverTest(unittest.TestCase):
    def test_live_layout_uses_column_then_row(self):
        pipe = Mock()
        pipe.call.return_value = {"root": {"children": [tile(2, 1), tile(1, 4)]}}
        before = board(pipe)
        self.assertEqual(before, [[0, 2, 0, 0], [0] * 4, [0] * 4, [2, 0, 0, 0]])
        self.assertEqual(choose(before), ("ArrowRight", 39))
        pipe.call.assert_called_once_with("DOM.getDocument", {"depth": -1})

    def test_overlapping_tiles_are_unsettled(self):
        pipe = Mock()
        pipe.call.return_value = {"root": {"children": [tile(1, 2), tile(1, 2)]}}
        with self.assertRaisesRegex(ValueError, "overlapping"):
            board(pipe)


class TodoObserverTest(unittest.TestCase):
    def observe(self, *, new_document, restored_text=TODO_TASK):
        original = "A" * 32
        empty = {"state": "empty"}
        complete = {"state": "complete", "text": TODO_TASK}
        observations = [
            (empty, original), (empty, original), ({"state": "added", "text": TODO_TASK}, original),
            (complete, original), *[({"state": "complete", "text": restored_text}, new_document)] * 42,
        ]
        pipe = Mock()
        pipe.call.return_value = {"frameTree": {"frame": {"loaderId": new_document}}}
        with patch("observe.todo_state", side_effect=observations), patch("observe.click_selector"), patch("observe.time.sleep"):
            report = observe_todo(pipe, Mock())
        pipe.call.assert_any_call("Page.reload", {"ignoreCache": True})
        return report

    def test_completion_survives_a_new_document(self):
        report = self.observe(new_document="B" * 32)
        self.assertEqual(report["todo_states"][-1], {"state": "complete", "text": TODO_TASK})
        self.assertNotEqual(report["initial_loader"], report["reloaded_loader"])

    def test_stale_document_or_different_restored_task_fails(self):
        with self.assertRaises(ValueError):
            self.observe(new_document="A" * 32)
        with self.assertRaises(ValueError):
            self.observe(new_document="B" * 32, restored_text="Something else")
