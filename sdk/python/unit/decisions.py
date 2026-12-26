"""Asks the project's decision model from any hook or tool.

Build questions with predicate, choice and score, and pass them to decide. The model answers all of them
in one call, and your code decides what to do with the answers.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

from . import HostError, UnitContext

Question = Mapping[str, Any]


def predicate(name: str, prompt: str) -> Question:
    """Ask a yes/no question. The answer is in "predicate"."""
    return {"kind": "predicate", "name": name.strip(), "prompt": prompt}


def choice(name: str, prompt: str, *choices: str) -> Question:
    """Ask which one of the choices fits. The answer is in "choice"."""
    return {"kind": "choice", "name": name.strip(), "prompt": prompt, "choices": list(choices)}


def score(name: str, prompt: str, min_score: float = 0, max_score: float = 1) -> Question:
    """Ask for a number between min_score and max_score. The answer is in "score"."""
    return {"kind": "score", "name": name.strip(), "prompt": prompt, "min_score": min_score, "max_score": max_score}


async def decide(ctx: UnitContext, input: Any, *questions: Question) -> dict[str, dict[str, Any]]:
    """Ask the decision model questions about input, all in one call. Each answer has the name of its question.

    It needs the model that register_decision_model connects and nothing else. The model treats input as
    data, so put text from users there and not into a question.
    """
    # The runtime owns the model's connection, which exists only while an agent runs.
    if not isinstance(ctx, UnitContext):
        raise HostError("decide needs the ctx that your hook or tool received", kind="error", op="decision.evaluate")
    reply = await ctx._call_host("decision.evaluate", {"input": input, "questions": [dict(q) for q in questions]})
    return reply["answers"]
