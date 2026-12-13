"""Compiled units call back into Harnest for tools, sandboxes, and stores."""

from __future__ import annotations

import asyncio
import base64
import shutil
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

from pydantic import BaseModel

from harnest.compiled_units_exchange import HostCallFailed
from harnest.compiled_units_host import HostServices
from harnest.compiled_units_process import UnitRunner, unit_environment
from harnest.sandbox_types import SandboxFile, SandboxResult, SandboxStatus


ROOT = Path(__file__).resolve().parents[2]
NODE_PROGRAM = ROOT / "sdk" / "node" / "conformance" / "main.js"


class Receipt(BaseModel):
    order_id: str
    total: int


class _Sandbox:
    def __init__(self) -> None:
        self.calls: list[tuple[str, tuple[SandboxFile, ...]]] = []

    async def aexecute(self, code: str, *, input_files: tuple[SandboxFile, ...] = ()) -> SandboxResult:
        self.calls.append((code, input_files))
        return SandboxResult(
            stdout="42\n",
            output_files=(SandboxFile(name="out.bin", content=b"\x00\x01", mime_type="application/octet-stream"),),
            status=SandboxStatus.SUCCEEDED,
            exit_code=0,
        )


class _Notes:
    def __init__(self) -> None:
        self.saved: list[str] = []

    async def add(self, note: str) -> list[str]:
        self.saved.append(note)
        return self.saved

    def _secret(self) -> str:
        return "hidden"


class _Context:
    def __init__(self) -> None:
        self.sandboxes = {"python": _Sandbox()}
        self.notes = _Notes()

    def storage(self, name: str) -> Any:
        if name != "notes":
            raise LookupError(f"no custom storage named {name!r}")
        return self.notes


def call(services: HostServices, op: str, **args: Any) -> Any:
    return asyncio.run(services.handle({"seq": 1, "op": op, "args": args}))


class HostServiceTests(unittest.TestCase):
    """Each operation does what the agent's Python code could do."""

    def test_tools_are_called_by_name_with_their_results_serialised(self) -> None:
        async def receipt(order_id: str) -> Receipt:
            return Receipt(order_id=order_id, total=3)

        services = HostServices()
        services.bind_tools({"receipt": receipt, "double": lambda value: value * 2})
        self.assertEqual(call(services, "tool.call", name="receipt", input={"order_id": "A1"}), {"order_id": "A1", "total": 3})
        self.assertEqual(call(services, "tool.call", name="double", input={"value": 4}), 8)
        with self.assertRaises(HostCallFailed) as missing:
            call(services, "tool.call", name="nope", input={})
        self.assertEqual(missing.exception.kind, "not_found")

    def test_sandboxes_run_code_with_files_in_and_out(self) -> None:
        context = _Context()
        files = [{"name": "in.txt", "content_base64": base64.b64encode(b"hi").decode()}]
        with patch("harnest.context", context):
            result = call(HostServices(), "sandbox.run", name="python", code="print(42)", files=files)
            with self.assertRaises(HostCallFailed) as missing:
                call(HostServices(), "sandbox.run", name="chrome", code="1")
        self.assertEqual((result["status"], result["exit_code"], result["stdout"]), ("succeeded", 0, "42\n"))
        self.assertEqual(result["files"][0]["content_base64"], base64.b64encode(b"\x00\x01").decode())
        [(code, sent)] = context.sandboxes["python"].calls
        self.assertEqual((code, sent[0].name), ("print(42)", "in.txt"))
        self.assertEqual(missing.exception.kind, "not_found")

    def test_store_methods_are_called_with_keyword_arguments(self) -> None:
        context = _Context()
        with patch("harnest.context", context):
            self.assertEqual(call(HostServices(), "storage.call", name="notes", method="add", args={"note": "a"}), ["a"])
            for method, name in (("_secret", "notes"), ("missing", "notes"), ("add", "other")):
                with self.assertRaises(HostCallFailed):
                    call(HostServices(), "storage.call", name=name, method=method, args={})

    def test_unknown_operations_are_reported(self) -> None:
        with self.assertRaises(HostCallFailed) as unknown:
            call(HostServices(), "files.delete")
        self.assertEqual(unknown.exception.kind, "not_found")


class _Pause(BaseException):
    """Stands in for framework control flow such as an approval pause."""


@unittest.skipUnless(shutil.which("node"), "Node.js is required to run the conformance program")
class HostCallFlowTests(unittest.TestCase):
    """Errors reach the unit; pauses stop the whole call."""

    request = {"v": 1, "id": "c-1", "op": "invoke", "unit": "calls_host",
               "input": {"tool": "echo", "text": "hi"}, "ctx": {"call_id": "c-1"}}

    def runner(self, mode: str) -> UnitRunner:
        return UnitRunner(
            ("node", str(NODE_PROGRAM)), mode=mode, max_concurrency=2,
            environment=unit_environment(mode, {}), root=ROOT,
        )

    def test_host_errors_become_unit_errors(self) -> None:
        async def failing(_: Any) -> Any:
            raise RuntimeError("database is down")

        runner = self.runner("exec")
        response = asyncio.run(runner.call(dict(self.request), 10, failing))
        self.assertEqual(response["done"], {"error": "database is down", "kind": "error"})

    def test_a_pause_inside_a_call_back_aborts_the_call_in_both_modes(self) -> None:
        async def pausing(_: Any) -> Any:
            raise _Pause()

        for mode in ("exec", "serve"):
            runner = self.runner(mode)
            try:
                with self.subTest(mode=mode), self.assertRaises(_Pause):
                    asyncio.run(runner.call(dict(self.request), 10, pausing))
                if mode == "serve":
                    # The process keeps serving other calls after the abandoned one.
                    echo = {"v": 1, "id": "e-1", "op": "invoke", "unit": "echo", "input": {"text": "ok"}, "ctx": {}}
                    self.assertEqual(asyncio.run(runner.call(echo, 10))["done"], {"echo": "ok"})
            finally:
                runner.close()

    def test_waiting_on_harnest_does_not_use_up_the_unit_timeout(self) -> None:
        async def slow_human(_: Any) -> Any:
            await asyncio.sleep(1.5)
            return {"echo": "approved later"}

        request = dict(self.request, ctx={"call_id": "c-1", "deadline_ms": 1000})
        for mode in ("exec", "serve"):
            runner = self.runner(mode)
            try:
                with self.subTest(mode=mode):
                    response = asyncio.run(runner.call(dict(request), 1.0, slow_human))
                    self.assertEqual(response["done"], {"result": {"echo": "approved later"}})
            finally:
                runner.close()

    def test_a_call_waiting_on_harnest_lends_its_serve_slot(self) -> None:
        runner = UnitRunner(
            ("node", str(NODE_PROGRAM)), mode="serve", max_concurrency=1,
            environment=unit_environment("serve", {}), root=ROOT,
        )
        echo = {"v": 1, "id": "e-2", "op": "invoke", "unit": "echo", "input": {"text": "next"}, "ctx": {}}

        async def scenario() -> tuple[Any, Any]:
            release = asyncio.Event()

            async def waiting(_: Any) -> Any:
                await release.wait()
                return {"echo": "first"}

            first = asyncio.create_task(runner.call(dict(self.request), 10, waiting))
            await asyncio.sleep(0.3)
            # With one slot, this only answers because the first call lent it out.
            second = await asyncio.wait_for(runner.call(echo, 10), 5)
            release.set()
            return await first, second

        try:
            first, second = asyncio.run(scenario())
        finally:
            runner.close()
        self.assertEqual(second["done"], {"echo": "next"})
        self.assertEqual(first["done"], {"result": {"echo": "first"}})

    def test_calls_back_without_host_services_are_unavailable(self) -> None:
        response = asyncio.run(self.runner("exec").call(dict(self.request), 10))
        self.assertEqual(response["done"]["kind"], "unavailable")


if __name__ == "__main__":
    unittest.main()
