"""Static AST inspector describing Fused Python units under tools/, tasks/, cron/, and lifecycle/."""

from __future__ import annotations

import ast
from pathlib import Path
from typing import Any

# Map standard Fused unit directories to their canonical unit kind.
UNIT_DIRECTORIES: dict[str, str] = {
    "tools": "tool",
    "tasks": "task",
    "cron": "cron",
    "lifecycle": "hook",
}

_DECORATOR_KINDS: set[str] = {"tool", "task", "cron", "hook"}


def describe_directory(root: Path) -> dict[str, Any]:
    """Inspect tools/, tasks/, cron/, and lifecycle/ under root and return a protocol v1 describe envelope."""
    units: list[dict[str, Any]] = []
    for folder, default_kind in UNIT_DIRECTORIES.items():
        subdir = root / folder
        # Skip absent unit directories so sparse agent bundles describe cleanly.
        if not subdir.is_dir():
            continue
        for file_path in sorted(subdir.glob("*.py")):
            # Ignore private or dunder helper modules.
            if file_path.name.startswith("_"):
                continue
            units.extend(_describe_file(file_path, root, default_kind))
    units.sort(key=lambda item: (item["kind"], item["name"]))
    return {"v": 1, "describe": {"units": units}}


def _describe_file(file_path: Path, root: Path, default_kind: str) -> list[dict[str, Any]]:
    """Parse one Python source file via AST and extract unit descriptors."""
    source = file_path.read_text(encoding="utf-8")
    tree = ast.parse(source, filename=str(file_path))
    rel_file = file_path.relative_to(root).as_posix()
    decorated = _extract_decorated_units(tree, file_path.stem, rel_file, default_kind)
    # Prefer explicitly decorated units when present in the file.
    if decorated:
        return decorated
    # Functions in a file that registers a feature are steps or helpers, not hooks of their own.
    if default_kind == "hook" and _registers_feature(tree):
        return []
    return _extract_fallback_units(tree, file_path.stem, rel_file, default_kind)


def _registers_feature(tree: ast.Module) -> bool:
    """Report whether the module calls a `register_*` function at its top level."""
    return any(
        isinstance(node, ast.Expr)
        and isinstance(node.value, ast.Call)
        and _expr_name(node.value.func).rsplit(".", 1)[-1].startswith("register_")
        for node in tree.body
    )


def _extract_module_constants(tree: ast.Module) -> dict[str, Any]:
    """Collect statically evaluable top-level literal assignments for decorator keyword lookup."""
    constants: dict[str, Any] = {}
    for stmt in tree.body:
        # Handle plain assignments like ORDER_SCHEMA = {...}.
        if isinstance(stmt, ast.Assign) and len(stmt.targets) == 1 and isinstance(stmt.targets[0], ast.Name):
            try:
                constants[stmt.targets[0].id] = ast.literal_eval(stmt.value)
            except Exception:
                # Ignore dynamic expressions that cannot be safely evaluated statically.
                continue
        # Handle type-annotated assignments like ORDER_SCHEMA: dict[str, Any] = {...}.
        elif isinstance(stmt, ast.AnnAssign) and isinstance(stmt.target, ast.Name) and stmt.value is not None:
            try:
                constants[stmt.target.id] = ast.literal_eval(stmt.value)
            except Exception:
                # Ignore dynamic annotated expressions during static inspection.
                continue
    return constants


def _extract_decorated_units(
    tree: ast.Module,
    stem: str,
    rel_file: str,
    default_kind: str,
) -> list[dict[str, Any]]:
    """Collect functions decorated with @tool, @task, @cron, or @hook."""
    constants = _extract_module_constants(tree)
    found: list[dict[str, Any]] = []
    for node in tree.body:
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        decorators = _decorator_names(node)
        kind = _decorator_kind(decorators)
        if kind is None:
            continue
        found.append(_build_descriptor(node, stem, rel_file, kind or default_kind, decorators, constants))
    return found


def _extract_fallback_units(
    tree: ast.Module,
    stem: str,
    rel_file: str,
    default_kind: str,
) -> list[dict[str, Any]]:
    """Collect top-level public functions when a unit file uses no SDK decorators."""
    constants = _extract_module_constants(tree)
    found: list[dict[str, Any]] = []
    for node in tree.body:
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        if node.name.startswith("_"):
            continue
        found.append(_build_descriptor(node, stem, rel_file, default_kind, _decorator_names(node), constants))
    return found


def _build_descriptor(
    node: ast.FunctionDef | ast.AsyncFunctionDef,
    stem: str,
    rel_file: str,
    kind: str,
    decorators: list[str],
    constants: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Assemble one unit descriptor dictionary from an AST function node."""
    meta = _extract_decorator_kwargs(node, constants or {})
    default_name = stem if node.name in {"run", "main", "handler"} else node.name
    unit_name = str(meta.get("name") or default_name)
    doc = (ast.get_docstring(node) or "").strip()
    description = str(meta.get("description") or doc or f"Execute {unit_name}.")
    schema = meta.get("input") if isinstance(meta.get("input"), dict) else _infer_input_schema(node)
    return {
        "name": unit_name,
        "kind": kind,
        "description": description,
        "input_schema": schema,
        **({"output_schema": meta["output_schema"]} if "output_schema" in meta else {}),
        "resumable": bool(meta.get("on_resume")),
        "decorators": decorators,
        "file": rel_file,
        "options": _extract_options(kind, meta),
    }


def _decorator_names(node: ast.FunctionDef | ast.AsyncFunctionDef) -> list[str]:
    """Extract dotted decorator names attached to a function definition."""
    names: list[str] = []
    for dec in node.decorator_list:
        target = dec.func if isinstance(dec, ast.Call) else dec
        name = _expr_name(target)
        if name:
            names.append(name)
    return names


def _decorator_kind(decorators: list[str]) -> str | None:
    """Return the first Fused unit kind matched among decorator names."""
    for name in decorators:
        leaf = name.rsplit(".", 1)[-1]
        if leaf in _DECORATOR_KINDS:
            return leaf
    return None


def _expr_name(node: ast.expr) -> str:
    """Render an ast.Name or ast.Attribute expression as a dotted string."""
    if isinstance(node, ast.Name):
        return node.id
    if isinstance(node, ast.Attribute):
        prefix = _expr_name(node.value)
        return f"{prefix}.{node.attr}" if prefix else node.attr
    return ""


def _extract_decorator_kwargs(
    node: ast.FunctionDef | ast.AsyncFunctionDef,
    constants: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Safely evaluate literal or module-constant keyword arguments on a unit decorator call."""
    for dec in node.decorator_list:
        if not isinstance(dec, ast.Call):
            continue
        if _expr_name(dec.func).rsplit(".", 1)[-1] not in _DECORATOR_KINDS:
            continue
        return _eval_call_keywords(dec, constants or {})
    return {}


def _eval_call_keywords(call: ast.Call, constants: dict[str, Any] | None = None) -> dict[str, Any]:
    """Extract constant, literal, or module-constant keyword values from an AST call node."""
    lookup = constants or {}
    meta: dict[str, Any] = {}
    for kw in call.keywords:
        if kw.arg is None:
            continue
        if kw.arg == "on_resume":
            meta["on_resume"] = True
            continue
        # Resolve references to top-level literal constants such as output_schema=ORDER_SCHEMA.
        if isinstance(kw.value, ast.Name) and kw.value.id in lookup:
            meta[kw.arg] = lookup[kw.value.id]
            continue
        try:
            meta[kw.arg] = ast.literal_eval(kw.value)
        except Exception:
            # Skip dynamic non-literal decorator expressions safely during static describe.
            continue
    return meta


def _extract_options(kind: str, meta: dict[str, Any]) -> dict[str, Any]:
    """Build descriptor options from statically extracted decorator keywords."""
    options: dict[str, Any] = {}
    allowed_keys = (
        "durable",
        "timeout_seconds",
        "queue",
        "max_retries",
        "schedule",
        "dynamic",
        "agent_managed",
        "approval",
        "on_deny",
        "client_tool",
        "permission",
        "private_input",
        "private_input_response",
        "approval_timeout_seconds",
        "client_tool_timeout_seconds",
    )
    for key in allowed_keys:
        if key in meta and meta[key] is not None:
            options[key] = meta[key]
    # Hooks only advertise durable and timeout_seconds per PROTOCOL.md.
    if kind == "hook":
        return {k: v for k, v in options.items() if k in {"durable", "timeout_seconds"}}
    # Any private-input marker or canned response makes the tool client-collected in static describe too.
    has_private_resp = isinstance(options.get("private_input_response"), str) and bool(
        options["private_input_response"].strip()
    )
    if kind == "tool" and (options.get("private_input") is True or has_private_resp):
        options["private_input"] = True
        options["client_tool"] = True
    return options


def _infer_input_schema(node: ast.FunctionDef | ast.AsyncFunctionDef) -> dict[str, Any]:
    """Infer a minimal JSON Schema object from function parameter names, annotations, and defaults."""
    params = list(node.args.posonlyargs) + list(node.args.args)
    # Strip leading UnitContext parameters by name or type annotation to match runtime loader.py.
    if params and (
        params[0].arg in {"ctx", "context"}
        or _expr_name(params[0].annotation) in {"UnitContext", "harnest.sdk.UnitContext"}
    ):
        params = params[1:]
    defaults_offset = len(params) - len(node.args.defaults)
    properties: dict[str, Any] = {}
    required: list[str] = []
    for idx, arg in enumerate(params):
        properties[arg.arg] = _annotation_node_schema(arg.annotation)
        if idx < defaults_offset:
            required.append(arg.arg)
    schema: dict[str, Any] = {"type": "object", "properties": properties}
    if required:
        schema["required"] = required
    return schema


def _annotation_node_schema(node: ast.expr | None) -> dict[str, Any]:
    """Map simple AST type annotation nodes to JSON Schema type fragments."""
    if node is None:
        return {}
    type_name = _expr_name(node)
    mapping = {
        "str": "string",
        "int": "integer",
        "float": "number",
        "bool": "boolean",
        "list": "array",
        "tuple": "array",
        "dict": "object",
    }
    json_type = mapping.get(type_name)
    return {"type": json_type} if json_type is not None else {}
