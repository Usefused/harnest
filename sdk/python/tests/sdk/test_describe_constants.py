"""Regression tests for Python static unit description (module constants and UnitContext stripping)."""

from __future__ import annotations

import tempfile
import unittest
from pathlib import Path

from harnest.sdk.describe import describe_directory


class TestDescribeConstantsAndContext(unittest.TestCase):
    """Verify static AST describe resolves module-level schema constants and omits UnitContext from input schemas."""

    def test_describe_resolves_module_constants_and_strips_unit_context(self) -> None:
        """Module-level dict constants passed to @tool(output_schema=...) must appear in the descriptor."""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tools_dir = root / "tools"
            tools_dir.mkdir(parents=True)
            (tools_dir / "check_order.py").write_text(
                'from harnest.sdk import UnitContext, tool\n\n'
                'ORDER_OUTPUT_SCHEMA = {\n'
                '    "type": "object",\n'
                '    "required": ["order_id", "status"],\n'
                '    "properties": {\n'
                '        "order_id": {"type": "string"},\n'
                '        "status": {"type": "string", "enum": ["pending", "shipped"]},\n'
                '    },\n'
                '}\n\n'
                '@tool(output_schema=ORDER_OUTPUT_SCHEMA)\n'
                'def check_order(ctx: UnitContext, order_id: str) -> dict:\n'
                '    """Look up an order by ID."""\n'
                '    return {"order_id": order_id, "status": "shipped"}\n',
                encoding="utf-8",
            )
            described = describe_directory(root)
            units = described["describe"]["units"]
            self.assertEqual(len(units), 1)
            unit = units[0]
            # UnitContext must not appear in inferred input schema properties.
            self.assertNotIn("ctx", unit["input_schema"]["properties"])
            self.assertEqual(list(unit["input_schema"]["properties"].keys()), ["order_id"])
            # Module-level constant reference must be resolved into output_schema.
            self.assertEqual(unit["output_schema"]["required"], ["order_id", "status"])


if __name__ == "__main__":
    unittest.main()
