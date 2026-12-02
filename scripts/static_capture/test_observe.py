import unittest
from unittest.mock import Mock

from observe import board, choose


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
