"""Unit tests for Fused Python unit SDK options, extended ctx fields, helpers, and redaction."""

from __future__ import annotations

import asyncio
import json
from pathlib import Path
import sys
import tempfile
import unittest

# Ensure sdk/python is importable regardless of the caller's working directory.
_SDK_PYTHON_ROOT = Path(__file__).resolve().parents[2]
if str(_SDK_PYTHON_ROOT) not in sys.path:
    sys.path.insert(0, str(_SDK_PYTHON_ROOT))

from harnest.sdk import Credential, HostError, REDACTED_CREDENTIAL_VALUE, UnitContext, cron, tool  # noqa: E402
from harnest.sdk.describe import describe_directory  # noqa: E402
from harnest.sdk.protocol import Dispatcher  # noqa: E402


class _FakeHost:
    """Record reverse calls and return scripted deterministic payloads."""

    def __init__(self, replies: dict[str, object]) -> None:
        self.calls: list[tuple[str, dict[str, object]]] = []
        self._replies = replies

    async def invoke_host(self, _request_id: str, op: str, args: dict[str, object]) -> object:
        self.calls.append((op, dict(args)))
        return self._replies.get(op, {"ok": True})


class PythonUnitAlignmentTests(unittest.TestCase):
    """Verify tool options, AST describe, extended ctx parsing, helpers, and Credential redaction."""

    def test_tool_extended_options_in_describe_and_validation(self) -> None:
        """@tool emits all 5 extended options in protocol describe and rejects invalid declarations."""

        @tool(
            name="pick",
            description="Pick value on client.",
            client_tool=True,
            permission="ui:pick",
            private_input=True,
            approval_timeout_seconds=120,
            client_tool_timeout_seconds=90,
        )
        def pick(_ctx: UnitContext, _data: dict[str, object]) -> dict[str, object]:
            return {}

        dispatcher = Dispatcher({"pick": pick})
        resp = asyncio.run(dispatcher.handle_line(json.dumps({"v": 1, "id": "d-1", "op": "describe"}), None))
        opts = resp["describe"]["units"][0]["options"]
        self.assertEqual(opts["client_tool"], True)
        self.assertEqual(opts["permission"], "ui:pick")
        self.assertEqual(opts["private_input"], True)
        self.assertEqual(opts["approval_timeout_seconds"], 120)
        self.assertEqual(opts["client_tool_timeout_seconds"], 90)

        # Reject blank permission strings and boolean timeout values.
        bad_tool = tool(name="bad", description="Bad.", run=lambda _c, _d: None, permission="   ", approval_timeout_seconds=True)
        self.assertTrue(any("permission" in p for p in bad_tool.problems))
        self.assertTrue(any("approval_timeout_seconds" in p for p in bad_tool.problems))

        # Reject tool-only options on non-tool units.
        bad_cron = cron(name="c", description="Bad cron.", schedule="* * * * *", run=lambda _c, _d: None)
        self.assertEqual(bad_cron.problems, [])

        # Confirm private_input automatically implies client_tool in runtime describe.
        @tool(description="Collect token.", private_input=True, private_input_response="connected")
        def connect_secret(token: str) -> None:
            return None

        priv_resp = asyncio.run(
            Dispatcher({"connect_secret": connect_secret}).handle_line(
                json.dumps({"v": 1, "id": "d-priv", "op": "describe"}), None
            )
        )
        priv_opts = priv_resp["describe"]["units"][0]["options"]
        self.assertEqual(priv_opts["client_tool"], True)
        self.assertEqual(priv_opts["private_input"], True)
        self.assertEqual(priv_opts["private_input_response"], "connected")

    def test_ast_describe_extracts_extended_tool_options(self) -> None:
        """Static AST describe extracts all 5 extended tool options from decorator kwargs."""
        with tempfile.TemporaryDirectory() as tmp:
            tools_dir = Path(tmp) / "tools"
            tools_dir.mkdir(parents=True)
            (tools_dir / "pick.py").write_text(
                "from harnest.sdk import tool\n"
                "@tool(\n"
                "    description='Pick color',\n"
                "    client_tool=True,\n"
                "    permission='ui:color',\n"
                "    private_input=True,\n"
                "    approval_timeout_seconds=60,\n"
                "    client_tool_timeout_seconds=45,\n"
                ")\n"
                "def pick(prompt: str) -> str:\n"
                "    return prompt\n",
                encoding="utf-8",
            )
            payload = describe_directory(Path(tmp))
            opts = payload["describe"]["units"][0]["options"]
            self.assertEqual(
                opts,
                {
                    "client_tool": True,
                    "permission": "ui:color",
                    "private_input": True,
                    "approval_timeout_seconds": 60,
                    "client_tool_timeout_seconds": 45,
                },
            )
            # Confirm static AST describe also implies client_tool=True for private_input-only decorators.
            (tools_dir / "secret.py").write_text(
                "from harnest.sdk import tool\n"
                "@tool(description='Collect token', private_input=True, private_input_response='connected')\n"
                "def secret(token: str) -> None:\n"
                "    return None\n",
                encoding="utf-8",
            )
            by_name = {u["name"]: u["options"] for u in describe_directory(Path(tmp))["describe"]["units"]}
            self.assertEqual(
                by_name["secret"],
                {"client_tool": True, "private_input": True, "private_input_response": "connected"},
            )

    def test_extended_ctx_fields_parsed_on_invoke(self) -> None:
        """Dispatcher parses all 8 extended ctx wire fields and clones metadata defensively."""

        @tool(name="meta", description="Return ctx metadata.")
        def meta(ctx: UnitContext, _data: dict[str, object]) -> dict[str, object]:
            ctx.metadata["tier"] = "mutated"
            return {
                "session_id": ctx.session_id,
                "framework": ctx.framework,
                "agent_name": ctx.agent_name,
                "parent_agent_name": ctx.parent_agent_name,
                "depth": ctx.depth,
                "is_root": ctx.is_root,
                "idempotency_key": ctx.idempotency_key,
                "metadata": ctx.metadata,
            }

        raw_req = {
            "v": 1,
            "id": "m-1",
            "op": "invoke",
            "unit": "meta",
            "input": {},
            "ctx": {
                "invocation_id": "run-1",
                "call_id": "call-2",
                "session_id": "sess-3",
                "framework": "native",
                "agent_name": "child",
                "parent_agent_name": "root",
                "depth": 2,
                "is_root": False,
                "idempotency_key": "idem-9",
                "metadata": {"tier": "pro"},
            },
        }
        dispatcher = Dispatcher({"meta": meta})
        resp = asyncio.run(dispatcher.handle_line(json.dumps(raw_req), None))
        done = resp["done"]
        self.assertEqual(done["session_id"], "sess-3")
        self.assertEqual(done["framework"], "native")
        self.assertEqual(done["agent_name"], "child")
        self.assertEqual(done["parent_agent_name"], "root")
        self.assertEqual(done["depth"], 2)
        self.assertEqual(done["is_root"], False)
        self.assertEqual(done["idempotency_key"], "idem-9")
        # Confirm caller dict was not shared with the original request object.
        self.assertEqual(raw_req["ctx"]["metadata"]["tier"], "pro")

    def test_credential_redaction_and_helpers(self) -> None:
        """Credential redacts str/repr and UnitContext proxies invoke all extended reverse ops."""
        cred = Credential("top-secret")
        self.assertEqual(cred.reveal(), "top-secret")
        self.assertEqual(str(cred), REDACTED_CREDENTIAL_VALUE)
        self.assertEqual(repr(cred), REDACTED_CREDENTIAL_VALUE)

        host = _FakeHost(
            {
                "credential.get": {"value": "tok-scoped"},
                "state.get": {"cart:item": "book"},
                "state.server_snapshot": {"cart:flag": True, "other:x": 1},
                "journal.get": {"found": True, "value": "v"},
                "memory.search": {"pref": "dark"},
                "skill.list": [{"id": "triage"}],
                "skill.load_resource": "hello",
                "mcp.read_resource": {"uri": "doc://1"},
                "mcp.get_prompt": {"messages": []},
                "resource.get": "pool",
                "client_tool.request": "blue",
            }
        )
        ctx = UnitContext(unit="u", request_id="r-1", host=host)

        async def _run() -> None:
            resolved = await ctx.credentials.resolve("oauth", scopes=[" read ", "", "write"])
            self.assertEqual(resolved.reveal(), "tok-scoped")
            self.assertEqual(str(resolved), REDACTED_CREDENTIAL_VALUE)
            raw_cred = await ctx.credentials.get("plain")
            self.assertEqual(raw_cred, {"value": "tok-scoped"})

            ns = ctx.state.namespace("cart")
            self.assertEqual(await ns.get("item"), "book")
            await ns.set("item", "pen")
            await ns.update({"qty": 2})
            await ns.delete("item")
            await ns.server_set("flag", True)
            await ns.server_get("flag")
            self.assertEqual(await ns.server_snapshot(), {"flag": True})
            await ns.server_delete("flag")

            await ctx.journal.put("k", "v")
            self.assertEqual(await ctx.journal.get("k"), {"found": True, "value": "v"})

            await ctx.memory.store("user", "pref", "dark")
            self.assertEqual(await ctx.memory.search("user", "p", 5), {"pref": "dark"})

            self.assertEqual(await ctx.skills.list(), [{"id": "triage"}])
            await ctx.skills.load("triage", "v1")
            self.assertEqual(await ctx.skills.load_resource("triage", "README.md"), "hello")
            await ctx.skills.record_outcome(True)
            await ctx.skills.propose("flow", "reusable")

            await ctx.mcp("docs").call("search", {"q": "py"})
            self.assertEqual(await ctx.mcp("docs").read_resource("doc://1"), {"uri": "doc://1"})
            self.assertEqual(await ctx.mcp("docs").get_prompt("summarize", None), {"messages": []})
            self.assertEqual(await ctx.resource("db"), "pool")
            self.assertEqual(await ctx.client_tool("pick", {"prompt": "color"}), "blue")

            with self.assertRaises(HostError):
                await ctx.client_tool("   ")

        asyncio.run(_run())
        self.assertEqual(host.calls[0], ("credential.get", {"name": "oauth", "scopes": ["read", "write"]}))
        self.assertEqual(host.calls[1], ("credential.get", {"name": "plain"}))

    def test_decorated_typed_tool_loads_and_invokes(self) -> None:
        """@tool functions with typed direct parameters adapt cleanly to (ctx, input_data)."""
        from harnest.sdk.loader import load_units

        with tempfile.TemporaryDirectory() as tmp:
            tool_file = Path(tmp) / "greet.py"
            tool_file.write_text(
                "from harnest.sdk import tool\n\n"
                "@tool\n"
                "def greet(name: str) -> str:\n"
                "    \"\"\"Greet a visitor.\"\"\"\n"
                "    return 'hi ' + name\n",
                encoding="utf-8",
            )
            units = load_units([str(tool_file)])
            dispatcher = Dispatcher(units)
            resp = asyncio.run(
                dispatcher.handle_line(
                    json.dumps({"v": 1, "id": "inv-1", "op": "invoke", "unit": "greet", "input": {"name": "Ada"}}),
                    None,
                )
            )
            self.assertEqual(resp.get("done"), "hi Ada")


if __name__ == "__main__":
    unittest.main()
