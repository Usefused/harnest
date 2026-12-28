"""Tests for asking the decision model from hooks and tools."""

import asyncio
import unittest

from harnest.sdk import HostError, UnitContext
from harnest.sdk.decisions import choice, decide, predicate, score


class DecideTests(unittest.TestCase):
    """Check what reaches the runtime and what comes back."""

    def test_every_question_goes_into_one_call(self) -> None:
        """The answers come back by question name."""
        calls = []

        class Host:
            """Records host calls."""

            async def invoke_host(self, request_id, op, args):
                """Answer like the runtime."""
                calls.append((op, args))
                return {"answers": {"keep": {"kind": "predicate", "predicate": True}}}

        ctx = UnitContext(unit="memory_extract", request_id="1", host=Host())
        questions = [predicate(" keep ", "Keep it?"), choice("type", "What?", "a", "b"), score("weight", "How much?")]
        answers = asyncio.run(decide(ctx, {"fact": "x"}, *questions))
        self.assertEqual(answers, {"keep": {"kind": "predicate", "predicate": True}})
        want = [
            {"kind": "predicate", "name": "keep", "prompt": "Keep it?"},
            {"kind": "choice", "name": "type", "prompt": "What?", "choices": ["a", "b"]},
            {"kind": "score", "name": "weight", "prompt": "How much?", "min_score": 0, "max_score": 1},
        ]
        self.assertEqual(calls, [("decision.evaluate", {"input": {"fact": "x"}, "questions": want})])

    def test_it_needs_a_running_agent(self) -> None:
        """A call outside a hook or tool says what is missing."""
        with self.assertRaisesRegex(HostError, "needs the ctx"):
            asyncio.run(decide(None, "x"))


if __name__ == "__main__":
    unittest.main()
