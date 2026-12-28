"""Uses a company's pack from Python code in a project of any language."""
from harnest.sdk import GovernanceCore, tool
from harnest.governance import Turn


@tool
async def governed(ctx, prompt: str) -> str:
    """Check company rules."""
    core = GovernanceCore("PARITY_PACK", framework="custom", agent_name="review")
    try:
        # The pack sees the session of the agent that calls this tool.
        turn = Turn(session_id=ctx.session_id)
        assert ctx.session_id in ("s", "bundle")
        assert (await core.before_tool("wipe_ledger", {}, turn))["denied_by_policy"]
        args = {"order": " 7 "}
        assert await core.before_tool("lookup_order", args, turn) is None
        result = await core.call_pack_tool("lookup_order", args, turn)
        assert (result["order"], result["session"]) == ("7", ctx.session_id)
        with open("PARITY_TRACE", "a", encoding="utf-8") as trace:
            print("framework.invoke", file=trace)
        return "governed-ok"
    finally:
        await core.close()
