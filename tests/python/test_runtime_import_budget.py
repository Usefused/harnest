"""Subprocess import-budget tests ensuring core runtime imports stay lean."""

from __future__ import annotations

import json
import subprocess
import sys
import unittest

_FORBIDDEN_EXACT = frozenset(
    {
        "harnest.bundle",
        "harnest.runtime_a2a",
        "harnest.runtime_agui",
        "harnest.runtime_live",
        "harnest._learning_runtime",
        "harnest._pdf_pages",
        "harnest.asset_inspection",
        "harnest.content_validation",
        "harnest.transient_media",
    }
)
_FORBIDDEN_PREFIXES = (
    "harnest.compiled_units",
    "harnest._eval_",
    "harnest.feedback_",
    "harnest.durability",
    "harnest._durability_",
    "harnest._record_",
    "harnest.sandbox",
    "harnest.studio_",
    "harnest.upgrade",
    "harnest.stored_media",
)
_PROBE_TEMPLATE = """
import json, sys
{statement}
loaded = sorted(
    name for name in sys.modules
    if name == "harnest" or name.startswith("harnest.")
)
print(json.dumps(loaded))
"""


def _loaded_harnest_modules(statement: str) -> list[str]:
    """Run one import snippet in a fresh Python interpreter and return loaded harnest modules."""

    result = subprocess.run(
        [sys.executable, "-c", _PROBE_TEMPLATE.format(statement=statement)],
        check=True,
        capture_output=True,
        text=True,
    )
    return json.loads(result.stdout)


def _forbidden_matches(modules: list[str]) -> list[str]:
    """Return any loaded module names that violate the optional-subsystem boundary."""

    violations: list[str] = []
    for name in modules:
        # Match both exact optional entrypoints and multi-module subsystem prefixes.
        if name in _FORBIDDEN_EXACT or name.startswith(_FORBIDDEN_PREFIXES):
            violations.append(name)
    return violations


class RuntimeImportBudgetTests(unittest.TestCase):
    """Guard against eager top-level imports re-entering core runtime startup."""

    def _assert_budget(self, statement: str, *, max_modules: int) -> list[str]:
        """Assert both module count ceiling and absence of forbidden optional subsystems."""

        modules = _loaded_harnest_modules(statement)
        self.assertLess(
            len(modules),
            max_modules,
            f"loaded {len(modules)} modules (budget < {max_modules}): {modules}",
        )
        violations = _forbidden_matches(modules)
        self.assertEqual(
            violations,
            [],
            f"unexpected optional modules loaded by {statement!r}: {violations}",
        )
        return modules

    def test_runtime_and_neutral_runtime_stay_under_import_budget(self) -> None:
        """Importing harnest.runtime and harnest.neutral_runtime loads fewer than 45 modules."""

        self._assert_budget(
            "import harnest.runtime, harnest.neutral_runtime",
            max_modules=45,
        )

    def test_minimal_neutral_app_stays_under_import_budget(self) -> None:
        """Constructing a minimal neutral FastAPI app keeps optional subsystems unloaded."""

        snippet = (
            "import harnest.runtime, harnest.neutral_runtime\n"
            "from harnest.runtime_contract import AgentInfo, RuntimeDriver\n"
            "class _MinDriver(RuntimeDriver):\n"
            "    @property\n"
            "    def info(self):\n"
            "        return AgentInfo(id='min', name='min', description='', card={}, framework='adk', mode='managed')\n"
            "    async def create_session(self, **kw): pass\n"
            "    async def get_session(self, **kw): pass\n"
            "    async def list_sessions(self, **kw): return ()\n"
            "    async def get_session_messages(self, **kw): return ()\n"
            "    async def update_session(self, **kw): pass\n"
            "    async def delete_session(self, **kw): return False\n"
            "    async def invoke(self, request): pass\n"
            "    async def stream(self, request):\n"
            "        if False: yield {}\n"
            "    async def close(self): pass\n"
            "harnest.neutral_runtime.create_neutral_app(\n"
            "    _MinDriver(), assets_enabled=False, continuations_enabled=False, durability_enabled=False\n"
            ")\n"
        )
        self._assert_budget(snippet, max_modules=45)

    def test_application_module_stays_minimal(self) -> None:
        """Importing harnest.application defers optional storage, durability, and sandbox modules."""

        self._assert_budget("import harnest.application", max_modules=10)

    def test_runtime_invocation_module_stays_lean(self) -> None:
        """Importing harnest.runtime_invocation avoids loading durability, media, and approval modules."""

        self._assert_budget("import harnest.runtime_invocation", max_modules=20)

    def test_lifecycle_runtime_module_stays_lean(self) -> None:
        """Importing harnest.lifecycle_runtime avoids loading skills, credentials, and subagent modules."""

        modules = self._assert_budget("import harnest.lifecycle_runtime", max_modules=35)
        self.assertNotIn("harnest.skills", modules)
        self.assertNotIn("harnest.credentials", modules)
        self.assertNotIn("harnest._subagent", modules)

    def test_framework_runtime_drivers_defer_optional_subsystems(self) -> None:
        """Importing ADK and LangGraph runtime drivers defers media, MCP, and durability modules."""

        for module_name in (
            "harnest.frameworks.adk.runtime",
            "harnest.frameworks.langgraph.runtime",
        ):
            with self.subTest(module=module_name):
                modules = self._assert_budget(f"import {module_name}", max_modules=30)
                self.assertNotIn("harnest.durable", modules)
                self.assertNotIn("harnest.mcp", modules)
                self.assertNotIn("harnest.mcp_lifecycle", modules)

    def test_compile_state_identity_preserved_across_runtime_and_bundle(self) -> None:
        """Runtime and bundle re-export the exact same is_compiling function from _compile_state."""

        from harnest._compile_state import is_compiling as leaf_is_compiling
        from harnest.bundle import is_compiling as bundle_is_compiling
        from harnest.runtime import is_compiling as runtime_is_compiling

        self.assertIs(runtime_is_compiling, leaf_is_compiling)
        self.assertIs(bundle_is_compiling, leaf_is_compiling)


if __name__ == "__main__":
    unittest.main()
