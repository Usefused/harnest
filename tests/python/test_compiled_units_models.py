"""Pydantic models in models/ become TypeScript and Go types for compiled units."""

from __future__ import annotations

import asyncio
import unittest
from pathlib import Path
from typing import Literal

from pydantic import BaseModel, Field

from harnest.compiled_units import load_compiled_units
from harnest.compiled_units_errors import CompiledUnitError
from harnest.compiled_units_models import (
    _collect,
    go_name,
    inline,
    render_go,
    render_typescript,
    ts_type,
)
from test_compiled_units import _GoTestCase, compile_agent, copy_example


class Address(BaseModel):
    """Where to send things."""

    city: str
    postcode: str | None = None


class Order(BaseModel):
    """One customer order."""

    order_id: str
    total_pence: int = Field(ge=0)
    status: Literal["open", "paid"]
    address: Address | None
    tags: list[str] = Field(default_factory=list)
    extra: dict[str, int] = Field(default_factory=dict)


def definitions() -> dict[str, dict]:
    collected: dict[str, dict] = {}
    _collect(collected, "Order", Order.model_json_schema(), Path("models/order.py"))
    return collected


class RenderTests(unittest.TestCase):
    """Schemas translate into the types each language expects."""

    def test_typescript_types_keep_optional_nullable_literal_and_nested_shapes(self) -> None:
        order = definitions()["Order"]
        self.assertEqual(
            ts_type(order),
            '{ order_id: string; total_pence: number; status: "open" | "paid"; address: Address | null; '
            "tags?: string[]; extra?: Record<string, number> }",
        )
        script, types = render_typescript(definitions())
        self.assertIn("export const Address: Field<Address>;", types)
        # Runtime fields carry the schema with nested models inlined for validation.
        self.assertIn('"city": {"title": "City", "type": "string"}', script)
        self.assertNotIn("$ref", script)

    def test_go_structs_use_pointers_for_optional_and_nullable_values(self) -> None:
        source = render_go(definitions())
        self.assertIn("type Order struct {", source)
        for line in (
            'OrderID string `json:"order_id"`',
            'Address *Address `json:"address"`',
            'Tags []string `json:"tags,omitempty"`',
            'Extra map[string]int `json:"extra,omitempty"`',
            'Postcode *string `json:"postcode,omitempty"`',
        ):
            # gofmt aligns columns, so compare with whitespace collapsed.
            self.assertIn(" ".join(line.split()), " ".join(source.split()))
        self.assertEqual((go_name("ticket_id"), go_name("apiURL"), go_name("2fa")), ("TicketID", "APIURL", "F2fa"))

    def test_recursive_and_clashing_models_are_rejected(self) -> None:
        with self.assertRaisesRegex(CompiledUnitError, "recursive"):
            inline({"$ref": "#/$defs/Node"}, {"Node": {"properties": {"next": {"$ref": "#/$defs/Node"}}}})
        collected = definitions()
        with self.assertRaisesRegex(CompiledUnitError, "two different models are named 'Address'"):
            _collect(collected, "Address", {"type": "string"}, Path("models/other.py"))


ORDER_MODEL = '''from typing import Literal

from pydantic import BaseModel, Field


class Order(BaseModel):
    """One customer order."""

    order_id: str
    total_pence: int = Field(ge=0)
    status: Literal["open", "paid"]
'''

CHECK_ORDER = '''// check_order: a Go tool whose input is a generated model.

package tools

import (
	"github.com/usefused/harnest/sdk/go/models"
	"github.com/usefused/harnest/sdk/go/unit"
)

var CheckOrder = unit.Tool(func(ctx *unit.Ctx, in models.Order) (any, error) {
	return map[string]any{"order": in.OrderID, "paid": in.Status == "paid"}, nil
}).Description("Check one order.")
'''


class GoModelTests(_GoTestCase):
    """A Go unit builds against types generated from models/."""

    def test_go_units_take_generated_models_as_input(self) -> None:
        root = copy_example(self.temporary)
        (root / "models").mkdir(exist_ok=True)
        (root / "models" / "order.py").write_text(ORDER_MODEL)
        (root / "tools" / "check_order.go").write_text(CHECK_ORDER)
        compile_agent(root)
        units = load_compiled_units(root)
        assert units is not None
        descriptor = next(item for item in units.descriptors if item.name == "check_order")
        self.assertEqual(set(descriptor.input_schema["properties"]), {"order_id", "total_pence", "status"})
        result = asyncio.run(units.invoker_for("check_order").invoke(
            descriptor, {"order_id": "A1", "total_pence": 5, "status": "paid"}, approvals=True
        ))
        self.assertEqual(result, {"order": "A1", "paid": True})
        generated = (root / ".harnest" / "sdk" / "go" / "models" / "models.go").read_text()
        self.assertIn("// Order mirrors the Python model Order.", generated)


if __name__ == "__main__":
    unittest.main()
