"""Unit tests for zero-dependency Python Agent, Graph, Model, and lifecycle describe.app lowering."""

from __future__ import annotations

import unittest

from harnest.sdk import END, START, Agent, Graph, Model, build_app_description, lifecycle, reset_app_registry, tool


class PythonAppAuthoringTests(unittest.TestCase):
    """Verify Python Agent, Graph, Model, and @lifecycle lower cleanly to AppDescription."""

    def setUp(self) -> None:
        """Reset global app declarations before each test case."""
        reset_app_registry()

    def tearDown(self) -> None:
        """Leave global app declarations clean after each test case."""
        reset_app_registry()

    def test_unit_only_worker_returns_none_app_description(self) -> None:
        """Ensure pure unit modules continue returning app: null for describe.app."""
        self.assertIsNone(build_app_description())

    def test_agent_subagent_model_and_lifecycle_lowering(self) -> None:
        """Verify Agent, inline tools, subagents, Model, and @lifecycle hooks lower to canonical IR."""

        @lifecycle.before_model(order=2)
        def guard_model(ctx, req):
            """Enforce prompt policy."""
            return {}

        @tool
        def lookup_ticket(ticket_id: str) -> dict[str, str]:
            """Look up a support ticket."""
            return {"ticket_id": ticket_id}

        billing = Agent("billing_sub", instructions="Handle billing.")
        fast = Model("fast", model="gpt-4o-mini", temperature=0.1)
        root = Agent(
            "support_root",
            instructions="Help users.",
            model=fast,
            tools=[lookup_ticket, "external_folder_tool"],
            subagents=[billing],
            max_steps=6,
        )
        desc = build_app_description(root)
        assert desc is not None
        self.assertEqual(desc["apiVersion"], "harnest.dev/ir/v1")
        self.assertEqual(desc["entrypoint"], {"kind": "agent", "id": "support_root"})
        self.assertEqual(desc["models"]["fast"]["model"], "gpt-4o-mini")
        self.assertEqual(desc["agents"]["support_root"]["tools"], ["lookup_ticket", "external_folder_tool"])
        self.assertEqual(desc["agents"]["support_root"]["subagents"], ["billing_sub"])
        self.assertEqual(desc["runtime"]["hooks"]["before_model"], [{"unit": "guard_model", "order": 2}])
        self.assertEqual(desc["capabilities"]["phases"], ["before_model"])

    def test_graph_and_unit_nodes_lowering(self) -> None:
        """Verify Graph nodes, routes, and join barriers lower to canonical IR."""

        def classify(text: str) -> dict[str, str]:
            """Classify user intent."""
            return {"route": "billing"}

        wf = (
            Graph("triage_flow", description="Triage requests", max_concurrency=4)
            .add_unit("classify", classify)
            .add_join("done_join")
            .add_edge(START, "classify")
            .add_edge("classify", "done_join", route="billing")
            .add_edge("done_join", END)
        )
        desc = build_app_description(wf)
        assert desc is not None
        self.assertEqual(desc["entrypoint"], {"kind": "graph", "id": "triage_flow"})
        self.assertEqual(desc["graphs"]["triage_flow"]["nodes"]["classify"], {"kind": "unit", "ref": "classify"})
        self.assertEqual(desc["graphs"]["triage_flow"]["nodes"]["done_join"], {"kind": "join"})
        self.assertEqual(len(desc["graphs"]["triage_flow"]["edges"]), 3)


if __name__ == "__main__":
    unittest.main()
