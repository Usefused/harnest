"""Load Fused Python units from module:symbol targets, unit modules, or tools/*.py directories."""

from __future__ import annotations

from collections.abc import Callable, Iterable, Mapping
import importlib
import importlib.util
import inspect
from pathlib import Path
import sys
from types import ModuleType
import typing
from typing import Any, Union, get_args, get_origin

from . import UnitContext, UnitDefinition, tool
from .app import Agent, Graph, build_app_description, get_app_registry, select_root_from_modules

_MISSING = object()


def load_units(targets: Iterable[str], *, alias: str | None = None) -> dict[str, UnitDefinition]:
    """Resolve one or more target specs into a mapping of unit name to UnitDefinition."""
    units, _ = load_app_and_units(targets, alias=alias)
    return units


def load_app_and_units(
    targets: Iterable[str], *, alias: str | None = None
) -> tuple[dict[str, UnitDefinition], Callable[[], Any] | None]:
    """Load target units and return an optional describe.app provider when app objects or roots exist."""
    registry: dict[str, UnitDefinition] = {}
    modules: list[ModuleType] = []
    explicit_symbol: str | None = None
    target_list = [t.strip() for t in targets if t and t.strip()]
    for target in target_list:
        loaded, target_mods, app_sym = _load_single_target(target)
        registry.update(loaded)
        modules.extend(target_mods)
        if app_sym is not None:
            explicit_symbol = app_sym
    # Merge inline Agent/Graph tools and @lifecycle hook units registered during module import.
    registry.update(get_app_registry().units)
    # Apply explicit single-unit alias when provided by a supervisor (e.g. IR tool name).
    if alias and len(registry) == 1:
        _, unit_def = next(iter(registry.items()))
        unit_def.name = alias
        registry = {alias: unit_def}
    has_root_attr = any(any(k in vars(m) for k in ("root_agent", "app", "agent", "graph")) for m in modules)
    if not (explicit_symbol or has_root_attr or get_app_registry().has_declarations()):
        return registry, None

    def _app_provider() -> dict[str, Any] | None:
        """Build the describe.app payload lazily so protocol v1 reports app_description_failed on errors."""
        return build_app_description(select_root_from_modules(modules, explicit_symbol))

    return registry, _app_provider


def _load_single_target(target: str) -> tuple[dict[str, UnitDefinition], list[ModuleType], str | None]:
    """Load units from a directory[:symbol], file.py[:symbol], or module[:symbol] spec."""
    path_candidate = Path(target)
    # Load all unit files from a directory path such as `tools/` or `lifecycle/`.
    if path_candidate.is_dir():
        return _load_directory(path_candidate)
    module_part, symbol = _split_target_spec(target)
    if Path(module_part).is_dir():
        units, mods, _ = _load_directory(Path(module_part))
        if symbol is None:
            return units, mods, None
        if symbol in get_app_registry().units:
            return {symbol: get_app_registry().units[symbol]}, mods, None
        if symbol in units:
            return {symbol: units[symbol]}, mods, None
        raise AttributeError(f"directory {module_part!r} has no unit {symbol!r}")
    module = _import_target_module(module_part)
    # Extract a specific exported symbol when `target` uses `module:symbol` syntax.
    if symbol is not None:
        if hasattr(module, symbol) and isinstance(getattr(module, symbol), (Agent, Graph)):
            return _discover_module_units(module), [module], symbol
        return _extract_symbol(module, symbol), [module], None
    return _discover_module_units(module), [module], None


def _split_target_spec(target: str) -> tuple[str, str | None]:
    """Split `module:symbol` or `path/to/file.py:symbol`, preserving Windows drive letters."""
    if ":" not in target:
        return target, None
    head, tail = target.rsplit(":", 1)
    # Do not treat a Windows drive prefix (`C:\...`) as a module:symbol separator.
    if len(head) == 1 and head.isalpha() and ("\\" in tail or "/" in tail):
        return target, None
    return head, tail or None


def _import_target_module(module_or_path: str) -> ModuleType:
    """Import either a filesystem `.py` file or a dotted Python module path."""
    path = Path(module_or_path)
    if path.suffix == ".py" or path.exists():
        return _load_file_module(path.resolve())
    return importlib.import_module(module_or_path)


def _load_file_module(path: Path) -> ModuleType:
    """Load a Python source file by path with a deterministic unique module name."""
    # Ensure sibling relative/local imports inside the file's directory resolve cleanly.
    parent = str(path.parent)
    if parent not in sys.path:
        sys.path.insert(0, parent)
    mod_name = f"_fused_unit_{abs(hash(str(path)))}"
    spec = importlib.util.spec_from_file_location(mod_name, str(path))
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot create module spec for {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[mod_name] = module
    spec.loader.exec_module(module)
    return module


def _load_directory(directory: Path) -> tuple[dict[str, UnitDefinition], list[ModuleType], str | None]:
    """Load units from every non-private `*.py` file under directory."""
    registry: dict[str, UnitDefinition] = {}
    modules: list[ModuleType] = []
    for file_path in sorted(directory.glob("*.py")):
        # Skip dunder or private helper files when scanning `tools/*.py` or `lifecycle/*.py`.
        if file_path.name.startswith("_"):
            continue
        module = _load_file_module(file_path.resolve())
        modules.append(module)
        registry.update(_discover_module_units(module, default_name=file_path.stem))
    return registry, modules, None


def _extract_symbol(module: ModuleType, symbol: str) -> dict[str, UnitDefinition]:
    """Extract and adapt one symbol from module or the active app unit registry."""
    if symbol in get_app_registry().units:
        return {symbol: get_app_registry().units[symbol]}
    if not hasattr(module, symbol):
        raise AttributeError(f"module {module.__name__!r} has no symbol {symbol!r}")
    obj = getattr(module, symbol)
    unit_def = _coerce_unit_object(obj, fallback_name=symbol)
    if unit_def is None:
        raise TypeError(f"symbol {symbol!r} in {module.__name__!r} is neither a UnitDefinition nor callable")
    return {unit_def.name: unit_def}


def _discover_module_units(module: ModuleType, *, default_name: str | None = None) -> dict[str, UnitDefinition]:
    """Discover declared UnitDefinitions, UNITS lists, or public callables in a module."""
    # Check explicit `UNITS` or `units` collections first (matching JS/Go SDK conventions).
    for attr_name in ("UNITS", "units"):
        explicit = getattr(module, attr_name, None)
        if explicit is not None:
            return _collect_explicit_units(explicit)
    registry = _collect_declared_units(module, default_name=default_name)
    if registry:
        return registry
    # Do not auto-expose private helper functions as tools inside code-first Agent/Graph/lifecycle modules.
    if get_app_registry().has_declarations():
        return {}
    return _collect_module_callables(module, default_name=default_name)


def _collect_explicit_units(explicit: Any) -> dict[str, UnitDefinition]:
    """Collect UnitDefinitions from an explicit module-level mapping or sequence."""
    registry: dict[str, UnitDefinition] = {}
    if isinstance(explicit, Mapping):
        for name, item in explicit.items():
            unit_def = _coerce_unit_object(item, fallback_name=str(name))
            if unit_def is not None:
                unit_def.name = str(name)
                registry[unit_def.name] = unit_def
        return registry
    for item in explicit:
        if isinstance(item, tuple) and len(item) == 2:
            name, obj = item
            unit_def = _coerce_unit_object(obj, fallback_name=str(name))
            if unit_def is not None:
                unit_def.name = str(name)
                registry[unit_def.name] = unit_def
        elif isinstance(item, UnitDefinition):
            registry[item.name] = item
    return registry


def _collect_declared_units(module: ModuleType, *, default_name: str | None = None) -> dict[str, UnitDefinition]:
    """Find module-level UnitDefinition objects declared via `@tool`/`@task`/`@cron`/`@hook`."""
    registry: dict[str, UnitDefinition] = {}
    for attr_name, value in vars(module).items():
        if not isinstance(value, UnitDefinition):
            continue
        unit_name = value.name or attr_name
        # Name `tools/<stem>.py` entrypoints (`def run`/`main`/`handler`) after the file stem unless explicitly named.
        if default_name and not value.explicit_name and unit_name in {"run", "main", "handler"}:
            unit_name = default_name
        value.name = unit_name
        registry[unit_name] = _unwrap_unit_handlers(value)
    return registry


def _collect_module_callables(module: ModuleType, *, default_name: str | None) -> dict[str, UnitDefinition]:
    """Wrap public functions defined directly in module when no UnitDefinitions exist."""
    registry: dict[str, UnitDefinition] = {}
    for attr_name, value in vars(module).items():
        if attr_name.startswith("_") or not callable(value):
            continue
        # Ignore imported functions so helper imports are not exposed as tools.
        if getattr(value, "__module__", None) != module.__name__:
            continue
        if isinstance(value, type):
            continue
        name = default_name if (default_name and attr_name in {"run", "main", "handler"}) else attr_name
        unit_def = _wrap_callable(value, name)
        registry[unit_def.name] = unit_def
    return registry


def _unwrap_approval(fn: Callable[..., Any]) -> Callable[..., Any]:
    """Strip Fused approval gate wrappers so Go-approved tools run inside pyunit."""
    # Only unwrap chains marked by Fused's approval decorator so user decorators stay intact.
    if getattr(fn, "__harnest_approval_wrapped__", False):
        return inspect.unwrap(fn, stop=lambda f: not getattr(f, "__harnest_approval_wrapped__", False))
    return fn


def _unwrap_unit_handlers(unit_def: UnitDefinition) -> UnitDefinition:
    """Unwrap approval gate decorators and adapt typed signatures on a UnitDefinition's handlers."""
    if unit_def.run is not None:
        target = _unwrap_approval(unit_def.run)
        # Adapt direct parameter signatures such as `@tool def greet(name: str)` to `(ctx, input_data)`.
        unit_def.run, inferred_schema = _adapt_run_handler(target, is_hook=(unit_def.kind == "hook"))
        # Fill inferred schema when the decorator did not supply an explicit input schema.
        if inferred_schema is not None and not (unit_def.input_schema or {}).get("properties"):
            unit_def.input_schema = inferred_schema
    if unit_def.on_resume is not None:
        unit_def.on_resume = _unwrap_approval(unit_def.on_resume)
    return unit_def


def _adapt_run_handler(
    target: Callable[..., Any], *, is_hook: bool = False
) -> tuple[Callable[..., Any], dict[str, Any] | None]:
    """Wrap handlers that do not accept raw `(ctx, input_data)` using `_bind_arguments`."""
    sig = inspect.signature(target)
    hints = _safe_type_hints(target)
    takes_ctx, raw_dict_mode, param_specs = _analyze_signature(sig, hints, is_hook=is_hook)
    # Preserve handlers that already match the protocol `(ctx, input_data)` signature directly.
    if takes_ctx and raw_dict_mode:
        return target, None
    schema = _schema_from_params(param_specs)
    # Preserve async execution when wrapping coroutine functions.
    if inspect.iscoroutinefunction(target):
        async def _async_runner(ctx: UnitContext, input_data: dict[str, Any]) -> Any:
            args, kwargs = _bind_arguments(ctx, input_data, takes_ctx, raw_dict_mode, param_specs, sig)
            return await target(*args, **kwargs)

        return _async_runner, schema

    def _sync_runner(ctx: UnitContext, input_data: dict[str, Any]) -> Any:
        args, kwargs = _bind_arguments(ctx, input_data, takes_ctx, raw_dict_mode, param_specs, sig)
        return target(*args, **kwargs)

    return _sync_runner, schema


def _coerce_unit_object(obj: Any, *, fallback_name: str) -> UnitDefinition | None:
    """Return a UnitDefinition directly or wrap a plain sync/async callable."""
    if isinstance(obj, UnitDefinition):
        if not obj.name:
            obj.name = fallback_name
        return _unwrap_unit_handlers(obj)
    if callable(obj) and not isinstance(obj, type):
        return _wrap_callable(obj, fallback_name)
    return None


def _wrap_callable(fn: Callable[..., Any], name: str) -> UnitDefinition:
    """Adapt a plain sync or async Python function into a tool UnitDefinition."""
    # Unwrap Go-enforced approval wrappers before inspecting signatures or calling the tool.
    target = _unwrap_approval(fn)
    sig = inspect.signature(target)
    hints = _safe_type_hints(target)
    takes_ctx, raw_dict_mode, param_specs = _analyze_signature(sig, hints)
    schema = _schema_from_params(param_specs)
    description = (inspect.getdoc(target) or "").strip() or f"Execute {name}."

    if inspect.iscoroutinefunction(target):
        async def _async_runner(ctx: UnitContext, input_data: dict[str, Any]) -> Any:
            args, kwargs = _bind_arguments(ctx, input_data, takes_ctx, raw_dict_mode, param_specs, sig)
            return await target(*args, **kwargs)

        return tool(name=name, description=description, input=schema, run=_async_runner)

    def _sync_runner(ctx: UnitContext, input_data: dict[str, Any]) -> Any:
        args, kwargs = _bind_arguments(ctx, input_data, takes_ctx, raw_dict_mode, param_specs, sig)
        return target(*args, **kwargs)

    return tool(name=name, description=description, input=schema, run=_sync_runner)


def _safe_type_hints(fn: Callable[..., Any]) -> dict[str, Any]:
    """Resolve annotations safely even when forward references cannot be evaluated."""
    try:
        return typing.get_type_hints(fn)
    except Exception:
        return dict(getattr(fn, "__annotations__", {}))


def _analyze_signature(
    sig: inspect.Signature,
    hints: dict[str, Any],
    *,
    is_hook: bool = False,
) -> tuple[bool, bool, list[tuple[str, Any, Any, inspect._ParameterKind]]]:
    """Determine whether fn expects UnitContext, raw input dict, or individual parameters."""
    params = list(sig.parameters.values())
    takes_ctx = False
    # A private callback can explicitly discard its context while accepting the complete payload.
    discarded = is_hook and len(params) == 2 and params[0].name in {"_", "_ctx", "_context"}
    if discarded or (params and _is_context_param(params[0], hints.get(params[0].name, inspect.Parameter.empty))):
        takes_ctx = True
        params = params[1:]
    # Lifecycle hook handlers with 1 payload parameter and `(ctx, param)` raw-dict handlers receive input_data directly.
    if len(params) == 1 and (
        is_hook or (takes_ctx and _is_raw_input_param(params[0], hints.get(params[0].name, inspect.Parameter.empty)))
    ):
        return takes_ctx, True, []
    specs: list[tuple[str, Any, Any, inspect._ParameterKind]] = []
    for param in params:
        if param.kind in {inspect.Parameter.VAR_POSITIONAL, inspect.Parameter.VAR_KEYWORD}:
            continue
        specs.append((param.name, hints.get(param.name, Any), param.default, param.kind))
    return takes_ctx, False, specs


def _is_context_param(param: inspect.Parameter, annotation: Any) -> bool:
    """Identify a leading UnitContext parameter by name or type annotation."""
    if param.name in {"ctx", "context"}:
        return True
    return annotation is UnitContext


def _is_raw_input_param(param: inspect.Parameter, annotation: Any) -> bool:
    """Check if the sole non-ctx parameter expects the entire input dictionary."""
    origin = get_origin(annotation) or annotation
    # Explicit dict/Mapping annotations always denote raw-dict mode.
    if origin in {dict, Mapping}:
        return True
    # Only infer raw-dict mode from parameter name when unannotated or typed as Any.
    if param.name in {"input", "input_data", "payload", "data", "req", "request", "event", "state"}:
        return annotation in {inspect.Parameter.empty, Any}
    return False


def _schema_from_params(param_specs: list[tuple[str, Any, Any, inspect._ParameterKind]]) -> dict[str, Any]:
    """Generate a JSON Schema object from Python parameter names, types, and defaults."""
    properties: dict[str, Any] = {}
    required: list[str] = []
    for param_name, annotation, default, _ in param_specs:
        properties[param_name] = _annotation_to_schema(annotation)
        if default is inspect.Parameter.empty:
            required.append(param_name)
    schema: dict[str, Any] = {"type": "object", "properties": properties}
    if required:
        schema["required"] = required
    return schema


def _annotation_to_schema(annotation: Any) -> dict[str, Any]:
    """Map common Python type annotations to JSON Schema fragments."""
    if annotation is inspect.Parameter.empty or annotation is Any:
        return {}
    origin = get_origin(annotation)
    # Represent Optional[T] / T | None as anyOf so None remains valid.
    if origin in {Union, getattr(__import__("types"), "UnionType", Union)}:
        branches = [_annotation_to_schema(arg) for arg in get_args(annotation)]
        return {"anyOf": branches} if branches else {}
    return _primitive_schema(origin or annotation)


def _primitive_schema(base: Any) -> dict[str, Any]:
    """Map concrete Python scalar and container types to JSON Schema type strings."""
    mapping: dict[Any, str] = {
        str: "string",
        int: "integer",
        float: "number",
        bool: "boolean",
        list: "array",
        tuple: "array",
        dict: "object",
        Mapping: "object",
        type(None): "null",
    }
    json_type = mapping.get(base)
    return {"type": json_type} if json_type is not None else {}


def _bind_arguments(
    ctx: UnitContext,
    input_data: dict[str, Any],
    takes_ctx: bool,
    raw_dict_mode: bool,
    param_specs: list[tuple[str, Any, Any, inspect._ParameterKind]],
    sig: inspect.Signature,
) -> tuple[list[Any], dict[str, Any]]:
    """Bind ctx and coerced input values to fn's positional and keyword arguments."""
    args: list[Any] = [ctx] if takes_ctx else []
    if raw_dict_mode:
        args.append(input_data)
        return args, {}
    _bind_positional_only(args, input_data, param_specs)
    kwargs: dict[str, Any] = {}
    spec_map = {name: (ann, default) for name, ann, default, _ in param_specs}
    for name, ann, default, kind in param_specs:
        # Skip positional-only params already appended to args.
        if kind == inspect.Parameter.POSITIONAL_ONLY:
            continue
        val = input_data.get(name, _MISSING)
        if val is _MISSING:
            if default is not inspect.Parameter.empty:
                continue
            raise ValueError(f"missing required parameter {name!r}")
        kwargs[name] = _coerce_value(val, ann)
    _merge_extra_kwargs(input_data, spec_map, sig, kwargs)
    return args, kwargs


def _bind_positional_only(
    args: list[Any],
    input_data: dict[str, Any],
    param_specs: list[tuple[str, Any, Any, inspect._ParameterKind]],
) -> None:
    """Append coerced positional-only arguments while preserving alignment across skipped defaults."""
    pos_only = [(name, ann, default) for name, ann, default, kind in param_specs if kind == inspect.Parameter.POSITIONAL_ONLY]
    last_provided = max((idx for idx, (name, _, _) in enumerate(pos_only) if name in input_data), default=-1)
    for idx, (name, ann, default) in enumerate(pos_only):
        if name in input_data:
            args.append(_coerce_value(input_data[name], ann))
        elif default is inspect.Parameter.empty:
            raise ValueError(f"missing required parameter {name!r}")
        elif idx < last_provided:
            # Fill omitted defaults before a later supplied positional-only argument.
            args.append(default)


def _merge_extra_kwargs(
    input_data: dict[str, Any],
    spec_map: dict[str, tuple[Any, Any]],
    sig: inspect.Signature,
    kwargs: dict[str, Any],
) -> None:
    """Forward extra input keys only when the target function declares `**kwargs`."""
    if not any(p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values()):
        return
    for key, val in input_data.items():
        if key not in spec_map:
            kwargs[key] = val


def _coerce_value(value: Any, annotation: Any) -> Any:
    """Coerce JSON values to compatible Python target types when unambiguous."""
    if value is None or annotation in {inspect.Parameter.empty, Any}:
        return value
    origin = get_origin(annotation) or annotation
    # Widen JSON integers to float for float-annotated parameters.
    if origin is float and isinstance(value, int) and not isinstance(value, bool):
        return float(value)
    # Convert JSON arrays or strings to tuple, set, or Path when annotated.
    converters: dict[Any, tuple[type[Any], Callable[[Any], Any]]] = {
        tuple: (list, tuple),
        set: (list, set),
        Path: (str, Path),
    }
    entry = converters.get(origin)
    if entry is not None and isinstance(value, entry[0]):
        return entry[1](value)
    return value
