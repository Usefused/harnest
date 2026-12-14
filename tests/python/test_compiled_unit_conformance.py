"""Run the shared compiled-unit protocol fixtures through Harnest's runner.

Every language library builds the same conformance program; these tests send
each case to it through ``UnitRunner`` in exec and serve mode.
"""

from __future__ import annotations

import asyncio
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import Any, ClassVar

from harnest.compiled_units_exchange import HostCallFailed
from harnest.compiled_units_process import UnitRunner, decode_response, unit_environment


ROOT = Path(__file__).resolve().parents[2]
CASES = json.loads((ROOT / "sdk" / "protocol" / "conformance" / "cases.json").read_text(encoding="utf-8"))["cases"]


def matches(got: Any, want: Any) -> bool:
    """Apply the matching rules from sdk/protocol/conformance/README.md."""

    if isinstance(want, dict):
        return _matches_object(got, want)
    if isinstance(want, list):
        return isinstance(got, list) and len(got) == len(want) and all(
            matches(item, expected) for item, expected in zip(got, want)
        )
    return got == want


def _matches_object(got: Any, want: dict[str, Any]) -> bool:
    """Match an expected object, honouring the $contains and $present helpers."""

    if "$contains" in want:
        return isinstance(got, str) and want["$contains"] in got
    if "$present" in want:
        return got is not None
    return isinstance(got, dict) and all(
        key in got and matches(got[key], value) for key, value in want.items()
    )


class _Conformance:
    """Shared cases; subclasses provide the command that starts the program."""

    command: ClassVar[list[str]]

    def assert_case(self, case: dict[str, Any], response: dict[str, Any]) -> None:
        test: Any = self
        test.assertTrue(matches(response, case["expect"]), f"{case['name']}: {response}")

    def scripted_host(self, case: dict[str, Any]) -> Any:
        """Answer a case's calls back into Harnest from its host steps, in order."""

        steps = list(case.get("host") or ())
        test: Any = self

        async def handle(call: dict[str, Any]) -> Any:
            test.assertTrue(steps, f"{case['name']}: unexpected call {call}")
            step = steps.pop(0)
            test.assertTrue(matches(call, step["call"]), f"{case['name']}: call {call}")
            if "error" in step["reply"]:
                error = step["reply"]["error"]
                raise HostCallFailed(error["message"], error.get("kind", "error"))
            return step["reply"].get("ok")

        return handle

    def run_cases(self, mode: str) -> list[dict[str, Any]]:
        runner = UnitRunner(
            self.command, mode=mode, max_concurrency=4, environment=unit_environment(mode, {}),
        )

        async def run_all() -> list[dict[str, Any]]:
            # In serve mode concurrent calls share one process, matched by id.
            return list(await asyncio.gather(*(
                runner.call(dict(case["request"]), 10, self.scripted_host(case)) for case in CASES
            )))

        try:
            return asyncio.run(run_all())
        finally:
            runner.close()

    def test_every_case_passes_in_exec_mode(self) -> None:
        for case, response in zip(CASES, self.run_cases("exec")):
            self.assert_case(case, response)

    def test_every_case_passes_through_the_serve_runner(self) -> None:
        for case, response in zip(CASES, self.run_cases("serve")):
            self.assert_case(case, response)

    def test_describe_answers_a_plain_request_on_stdin(self) -> None:
        completed = subprocess.run(
            self.command, input=json.dumps(CASES[0]["request"]).encode(),
            capture_output=True, env=unit_environment("exec", {}), check=True,
        )
        self.assert_case(CASES[0], decode_response(completed.stdout.strip(), None))

    def test_exec_runner_answers_through_the_python_runner(self) -> None:
        runner = UnitRunner(
            self.command, mode="exec", max_concurrency=1, environment=unit_environment("exec", {}),
        )
        request = {"v": 1, "id": "x-1", "op": "invoke", "unit": "echo", "input": {"text": "hello"}, "ctx": {}}
        response = asyncio.run(runner.call(request, timeout=10))
        test: Any = self
        test.assertEqual(response["done"], {"echo": "hello"})


@unittest.skipUnless(shutil.which("go"), "Go toolchain is required to build the conformance binary")
class GoConformanceTests(_Conformance, unittest.TestCase):
    """The Go library and Harnest's runner agree on every fixture."""

    @classmethod
    def setUpClass(cls) -> None:
        cls._directory = tempfile.TemporaryDirectory()
        binary = Path(cls._directory.name) / "conformance"
        subprocess.run(
            ["go", "build", "-o", str(binary), "./conformance"], cwd=ROOT / "sdk" / "go",
            check=True, env={**os.environ, "GOWORK": "off"}, capture_output=True,
        )
        cls.command = [str(binary)]

    @classmethod
    def tearDownClass(cls) -> None:
        cls._directory.cleanup()


@unittest.skipUnless(shutil.which("node"), "Node.js is required to run the JavaScript library")
class NodeConformanceTests(_Conformance, unittest.TestCase):
    """The JavaScript library and Harnest's runner agree on every fixture."""

    command = [str(shutil.which("node")), str(ROOT / "sdk" / "node" / "conformance" / "main.js")]


if __name__ == "__main__":
    unittest.main()
