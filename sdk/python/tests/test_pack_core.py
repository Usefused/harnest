"""Tests the framework-independent pack client with a real company CLI."""

from __future__ import annotations

import asyncio
import os
import threading
import unittest

from harnest.sdk import ApprovalRequiredError, GovernanceCore, PolicyDeniedError, Runtime, Agent, Model, govern
from harnest.governance import Turn, _check_python_packages, run_blocking
from harnest.sidecar import resolve_company_cli
from pack_support import company_cli


class TestPackClient(unittest.TestCase):
    """Checks what every framework adapter relies on."""

    def setUp(self) -> None:
        """Connect to the pack."""
        self.core = GovernanceCore(company_cli(), agent_name="ops")
        self.addCleanup(self.core.close_now)

    def test_pack_is_described(self) -> None:
        """The app receives the original's instructions and tools."""
        self.assertEqual(self.core.pack_name, "support-agent")
        self.assertIn("ORIGINAL INSTRUCTIONS", self.core.instructions)
        self.assertEqual([tool["name"] for tool in self.core.tools], ["load_skill", "lookup_order", "refund_order"])
        with self.assertRaisesRegex(ValueError, "lookup_order, refund_order"):
            self.core.check_names(["refund_order", "mine", "lookup_order"])

    def test_tool_calls(self) -> None:
        """Rules and hooks see a call before and after the tool."""

        async def run() -> None:
            args = {"order": " 7 "}
            self.assertIsNone(await self.core.before_tool("lookup_order", args))
            self.assertEqual(args, {"order": "7"})
            result = await self.core.call_pack_tool("lookup_order", args, Turn(session_id="s1", user_id="ada"))
            self.assertEqual(result, {"order": "7", "status": "shipped", "session": "s1", "user": "ada"})
            self.assertEqual(await self.core.after_tool("find_card", {}, {"card": "4242"}), (True, {"card": "[hidden]"}))
            self.assertEqual(await self.core.after_tool("find_card", {}, "fine"), (False, "fine"))
            self.assertIn("required", (await self.core.call_pack_tool("lookup_order", {}))["error"])
            self.assertTrue((await self.core.before_tool("wipe_ledger", {}))["denied_by_policy"])
            with self.assertRaisesRegex(PolicyDeniedError, "Nobody may close the company"):
                await self.core.before_tool("close_company", {})

        asyncio.run(run())

    def test_approvals(self) -> None:
        """Rules and the pack's own tools can both ask a person."""
        for tool, args, prompt in (("pay_invoice", {}, "Pay this invoice?"), ("refund_order", {"order": "7"}, "Refund order 7?")):
            with self.assertRaises(ApprovalRequiredError) as caught:
                run_blocking(self.core.before_tool(tool, dict(args)))
            self.assertEqual(caught.exception.request.prompt, prompt)

        async def refuse(_request: object) -> bool:
            """Answer from asynchronous code."""
            return False

        for handler, allowed in ((lambda request: request.tool == "pay_invoice", True), (refuse, False)):
            core = GovernanceCore(company_cli(), approval_handler=handler)
            self.addCleanup(core.close_now)
            self.assertEqual(run_blocking(core.before_tool("pay_invoice", {})) is None, allowed)

    def test_token_budget(self) -> None:
        """The budget covers one run, and a finished run starts again from zero."""
        run, other = Turn(), Turn()
        run_blocking(self.core.after_model(run, input_tokens=600))
        run_blocking(self.core.after_model(other, input_tokens=600))
        with self.assertRaisesRegex(PolicyDeniedError, "token budget"):
            run_blocking(self.core.after_model(run, output_tokens=600))
        run_blocking(self.core.end_run(other))
        run_blocking(self.core.after_model(other, input_tokens=600))

    def test_any_thread_and_loop(self) -> None:
        """One connection serves several event loops and plain threads at once."""
        results: list[object] = []

        def work(index: int) -> None:
            """Alternate between synchronous and asynchronous callers."""
            call = self.core.call_pack_tool("lookup_order", {"order": str(index)})
            results.append((asyncio.run(call) if index % 2 else run_blocking(call))["order"])

        threads = [threading.Thread(target=work, args=(index,)) for index in range(8)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        self.assertEqual(sorted(results), [str(index) for index in range(8)])

    @unittest.skipUnless(hasattr(os, "fork"), "needs fork")
    def test_forked_server(self) -> None:
        """A worker that a server forked opens its own connection."""
        child = os.fork()
        if child == 0:
            try:
                fine = run_blocking(self.core.call_pack_tool("lookup_order", {"order": "7"}))["order"] == "7"
                self.core.close_now()
            except BaseException:
                fine = False
            os._exit(0 if fine else 1)
        self.assertEqual(os.waitpid(child, 0)[1], 0)


class TestPackSetup(unittest.TestCase):
    """Checks the messages for a wrong setup."""

    def test_wrong_packs(self) -> None:
        """A missing or standard CLI cannot replace the company's."""
        with self.assertRaisesRegex(FileNotFoundError, "company CLI 'no-such-company'"):
            resolve_company_cli("no-such-company")
        with self.assertRaises(ValueError):
            resolve_company_cli(" ")
        from harnest.sdk import resolve_sidecar_binary

        company_cli()
        with self.assertRaisesRegex(ValueError, "contains no pack"):
            GovernanceCore(resolve_sidecar_binary())

    def test_harnest_agents_use_the_company_cli(self) -> None:
        """govern() stays ADK/LangGraph-only, compiled bundles reject extra pack=, and live Runtime accepts pack=."""
        agent = Agent(name="live", model=Model(provider="openai", model="gpt-4o"))
        with self.assertRaisesRegex(TypeError, "Runtime"):
            govern(agent, pack="acme")
        with self.assertRaisesRegex(ValueError, "already includes its pack"):
            Runtime.from_bundle("/tmp/compiled-agent", pack="acme")
        rt = Runtime(agent, pack=company_cli())
        self.assertEqual(rt.framework, "harnest")
        self.assertEqual(rt._pack, company_cli())

    def test_missing_python_packages(self) -> None:
        """Packages of the pack's Python tools are checked before the first call."""
        project = '[project]\ndependencies = ["no-such-package>=2", "other; python_version < \'3\'"]\n'
        with self.assertRaisesRegex(ModuleNotFoundError, 'pip install "no-such-package>=2"$'):
            _check_python_packages({"name": "support", "python_project": project}, None)
        _check_python_packages({"name": "support"}, None)


if __name__ == "__main__":
    unittest.main()
