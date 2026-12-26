"""Exercises the optional Python governance boundary in every project language."""
from types import SimpleNamespace

from harnest import run_governed, tool


class ReadItem:
    """Stand in for a LangGraph tool without installing third-party packages."""

    name = "read_item"

    async def ainvoke(self, args, config=None):
        """Check that the framework runner received the original session and prompt."""
        assert args == {"text": "check"}
        assert config["configurable"]["thread_id"] in ("s", "bundle")
        return "governed-ok"


class Graph:
    """Run a real policy round trip using the duck-typed LangGraph adapter."""

    name = "review_graph"

    def __init__(self):
        """Place the tool where the adapter locates a ToolNode."""
        node = SimpleNamespace(tools_by_name={"read_item": ReadItem()})
        self.nodes = {"tools": SimpleNamespace(bound=node)}

    async def ainvoke(self, data, config=None):
        """Require instrumentation and a successful post-tool policy response."""
        tool = self.nodes["tools"].bound.tools_by_name["read_item"]
        assert tool._harnest_governed
        text = await tool.ainvoke({"text": data["messages"][0][1]}, config=config)
        assert text == "governed-ok"
        with open("PARITY_TRACE", "a", encoding="utf-8") as trace:
            print("framework.invoke", file=trace)
        return text


@tool
async def governed(ctx, prompt: str) -> str:
    """Check framework governance."""
    return await run_governed(ctx, Graph, prompt, binary="PARITY_BINARY")
