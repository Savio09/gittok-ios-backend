import json
import unittest

from workflow import DELETE, READ, TIMER_SECONDS, workflow


class WorkflowTests(unittest.TestCase):
    def test_one_shot_cleanup_is_bound_to_one_attempt(self):
        attempt = "a" * 32
        document = workflow("12345678-1111-1111-1111-111111111111", attempt)
        definition = document["properties"]["definition"]
        self.assertEqual(list(definition["triggers"]), ["manual"])
        self.assertEqual(
            document["properties"]["accessControl"]["triggers"][
                "allowedCallerIpAddresses"
            ],
            [],
        )
        actions = definition["actions"]
        self.assertLessEqual(actions["Discover"]["limit"]["count"], 24)
        branch = actions["Unique"]["actions"]
        self.assertIn("createdAt", branch["Deadline"]["inputs"]["until"]["timestamp"])
        self.assertIn(
            str(TIMER_SECONDS), branch["Deadline"]["inputs"]["until"]["timestamp"]
        )
        self.assertIn(attempt, branch["Check_owner"]["expression"])
        self.assertIn("OwnershipChanged", str(branch["Check_owner"]["else"]))
        deletion = branch["Check_owner"]["actions"]["Delete_exact"]["inputs"]
        self.assertEqual(deletion["uri"], branch["Read_target"]["inputs"]["uri"])
        self.assertEqual(deletion["authentication"]["type"], "ManagedServiceIdentity")
        self.assertEqual(json.dumps(document).count('"method": "DELETE"'), 1)
        self.assertEqual(
            {READ.rsplit("/", 1)[1], DELETE.rsplit("/", 1)[1]}, {"read", "delete"}
        )

    def test_rejects_unbound_inputs(self):
        with self.assertRaises(ValueError):
            workflow("12345678-1111-1111-1111-111111111111", "x", "other")


if __name__ == "__main__":
    unittest.main()
