"""Exercise Python order lookup and Go refund approval through the loaded agent."""

import asyncio

import pytest

from harnest.agent.approval import ApprovalExecution, ApprovalRequired, approval_execution


def test_large_refund_requests_approval(agent, tools):
    """Pass the Python tool's result to Go and stop at the approval boundary."""
    assert agent.name == "polyglot_units"
    assert set(tools) == {"lookup_order", "refund_order", "void_order"}
    order = tools["lookup_order"]("B2")
    assert order["total_pence"] == 25_000

    with approval_execution(ApprovalExecution("user", "session", "call")):
        with pytest.raises(ApprovalRequired) as pending:
            asyncio.run(tools["refund_order"](
                order_id=order["order_id"], amount_pence=order["total_pence"]
            ))
    assert pending.value.challenge.message == "Refund £250.00 on order B2?"
