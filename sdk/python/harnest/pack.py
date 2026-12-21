"""Stdlib-only authoring and loading support for Python `pack.py` governance packs."""

from __future__ import annotations

import hashlib
import importlib.metadata
import importlib.util
import inspect
import logging
import operator
import os
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Sequence

from .governance import PolicyDeniedError

_LOGGER = logging.getLogger("harnest.pack")
_REQ_RE = re.compile(r"^\s*([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]*\])?\s*(.*?)\s*(?:;.*)?$")
_CLAUSE_RE = re.compile(r"^(==|!=|>=|<=|>|<)\s*(.+)$")
_WHEEL_RE = re.compile(r"^([A-Za-z0-9][A-Za-z0-9._-]*)-([A-Za-z0-9._+!]+)-.*\.whl$", re.IGNORECASE)
_VERSION_OPS: dict[str, Callable[[tuple[int, ...], tuple[int, ...]], bool]] = {
    "==": operator.eq,
    "!=": operator.ne,
    ">=": operator.ge,
    "<=": operator.le,
    ">": operator.gt,
    "<": operator.lt,
}


@dataclass(frozen=True)
class PackContext:
    """Runtime metadata passed to `pack.py` plugin, callback, and middleware factories."""

    pack_name: str
    pack_dir: Path
    framework: str
    agent_name: str
    core: Any
    wheels_dir: Path | None = None


class GovernancePack:
    """Container for company ADK/LangGraph in-process governance and Python package requirements."""

    def __init__(
        self,
        *,
        packages: Sequence[str] | None = None,
        enforcement: str = "",
        adk_plugins: Sequence[Any] | None = None,
        langgraph_callbacks: Sequence[Any] | None = None,
        langgraph_middleware: Sequence[Any] | None = None,
    ) -> None:
        self.packages: list[str] = [str(p).strip() for p in (packages or []) if str(p).strip()]
        self.enforcement: str = str(enforcement or "").strip().lower()
        self._adk_plugins: list[Any] = list(adk_plugins or [])
        self._lg_callbacks: list[Any] = list(langgraph_callbacks or [])
        self._lg_middlewares: list[Any] = list(langgraph_middleware or [])

    def require_package(self, *specs: str) -> GovernancePack:
        """Append PEP 508 requirements or pack-relative wheel/directory paths."""
        for spec in specs:
            cleaned = str(spec).strip()
            if cleaned and cleaned not in self.packages:
                self.packages.append(cleaned)
        return self

    def add_adk_plugin(self, item: Any) -> Any:
        """Register an ADK BasePlugin instance, list, or factory callable."""
        self._adk_plugins.append(item)
        return item

    def adk_plugin(self, item: Any) -> Any:
        """Decorator registering an ADK BasePlugin factory."""
        return self.add_adk_plugin(item)

    def add_langgraph_callback(self, item: Any) -> Any:
        """Register a LangChain callback handler, list, or factory callable."""
        self._lg_callbacks.append(item)
        return item

    def langgraph_callbacks(self, item: Any) -> Any:
        """Decorator registering a LangChain callback factory."""
        return self.add_langgraph_callback(item)

    def add_langgraph_middleware(self, fn: Callable[..., Any]) -> Callable[..., Any]:
        """Register a LangGraph middleware hook accepting `(graph)` or `(ctx, graph)`."""
        self._lg_middlewares.append(fn)
        return fn

    def langgraph_middleware(self, fn: Callable[..., Any]) -> Callable[..., Any]:
        """Decorator registering a LangGraph middleware hook."""
        return self.add_langgraph_middleware(fn)

    def resolve_adk_plugins(self, ctx: PackContext) -> list[Any]:
        """Instantiate and flatten registered ADK plugins for ctx."""
        return _resolve_items(self._adk_plugins, ctx)

    def resolve_langgraph_callbacks(self, ctx: PackContext) -> list[Any]:
        """Instantiate and flatten registered LangGraph callbacks for ctx."""
        return _resolve_items(self._lg_callbacks, ctx)

    def apply_langgraph_middleware(self, ctx: PackContext, graph: Any) -> Any:
        """Run registered LangGraph middlewares sequentially, allowing in-place mutation or replacement."""
        current = graph
        for mw in self._lg_middlewares:
            out = mw(current) if _positional_arity(mw) == 1 else mw(ctx, current)
            # Keep current graph when middleware mutates in place and returns None.
            if out is not None:
                current = out
        return current


Pack = GovernancePack


@dataclass
class LoadedPythonPack:
    """Resolved pack directory combining inert `pack.yaml` metadata and optional loaded `pack.py`."""

    name: str
    pack_dir: Path
    enforcement: str = "strict"
    packages: list[str] = field(default_factory=list)
    pack_obj: GovernancePack | None = None
    wheels_dir: Path | None = None


def _positional_arity(fn: Callable[..., Any]) -> int:
    """Return fixed positional parameter count, or -1 when varargs or signature inspection fails."""
    try:
        params = list(inspect.signature(fn).parameters.values())
    except (TypeError, ValueError):
        return -1
    if any(p.kind == inspect.Parameter.VAR_POSITIONAL for p in params):
        return -1
    return sum(1 for p in params if p.kind in (inspect.Parameter.POSITIONAL_ONLY, inspect.Parameter.POSITIONAL_OR_KEYWORD))


def _resolve_items(entries: Sequence[Any], ctx: PackContext) -> list[Any]:
    """Expand instances, sequences, and 0-arg or 1-arg factory callables into a flat list."""
    out: list[Any] = []
    for entry in entries:
        value = (entry() if _positional_arity(entry) == 0 else entry(ctx)) if callable(entry) else entry
        # Skip None so conditional factories can opt out cleanly.
        if value is not None:
            out.extend(v for v in value if v is not None) if isinstance(value, (list, tuple)) else out.append(value)
    return out


def _version_tuple(raw: str) -> tuple[int, ...]:
    """Parse leading numeric release segments from a PEP 440 version string."""
    nums = [int(m.group(1)) for part in raw.strip().split("+", 1)[0].split("-", 1)[0].split(".") if (m := re.match(r"^(\d+)", part))]
    return tuple(nums) if nums else (0,)


def _cmp_tuples(left: str, right: str) -> tuple[tuple[int, ...], tuple[int, ...]]:
    """Zero-pad two parsed version tuples to equal length for safe comparison."""
    a, b = _version_tuple(left), _version_tuple(right)
    w = max(len(a), len(b))
    return a + (0,) * (w - len(a)), b + (0,) * (w - len(b))


def _read_minimal_pack_yaml(pack_dir: Path) -> tuple[str, str, list[str]]:
    """Extract name, governance.enforcement, and top-level packages from pack.yaml using stdlib only."""
    yaml_path = pack_dir / "pack.yaml"
    if not yaml_path.is_file():
        return pack_dir.name, "", []
    name, enforcement, packages, section = pack_dir.name, "", [], ""
    for line in yaml_path.read_text(encoding="utf-8", errors="replace").splitlines():
        s = line.strip()
        if not s or s.startswith("#"):
            continue
        if len(line) == len(line.lstrip(" ")):
            section = "packages" if s == "packages:" else ("governance" if s == "governance:" else "")
            if s.startswith("name:"):
                name = s.split(":", 1)[1].strip().strip("\"'")
        elif section == "packages" and s.startswith("- "):
            packages.append(s[2:].strip().strip("\"'"))
        elif section == "governance" and s.startswith("enforcement:"):
            enforcement = s.split(":", 1)[1].strip().strip("\"'").lower()
    return name, enforcement, packages


def _load_pack_module(pack_py: Path) -> GovernancePack | None:
    """Load pack.py under a deterministic hashed module name and return its exported GovernancePack."""
    mod_name = f"_harnest_pack_{hashlib.sha256(str(pack_py.resolve()).encode()).hexdigest()[:12]}"
    mod = sys.modules.get(mod_name)
    # Reuse already-loaded modules so decorators and singletons stay idempotent.
    if mod is None:
        spec = importlib.util.spec_from_file_location(mod_name, str(pack_py))
        if spec is None or spec.loader is None:
            return None
        mod = importlib.util.module_from_spec(spec)
        sys.modules[mod_name] = mod
        try:
            spec.loader.exec_module(mod)
        except Exception:
            sys.modules.pop(mod_name, None)
            raise
    for attr in ("pack", "PACK"):
        if isinstance(getattr(mod, attr, None), GovernancePack):
            return getattr(mod, attr)
    return next((v for v in vars(mod).values() if isinstance(v, GovernancePack)), None)


def _find_wheels_dir(pack_dir: Path, explicit: str | os.PathLike[str] | None) -> Path | None:
    """Locate bundled wheels from explicit hint, stamped sibling directory, or pack-local folder."""
    for candidate in (Path(explicit) if explicit else None, pack_dir.parent / "wheels", pack_dir / "wheels"):
        if candidate is not None and candidate.is_dir():
            return candidate
    return None


def load_python_pack(
    pack_dir: str | os.PathLike[str],
    *,
    name: str = "",
    enforcement: str = "",
    packages: Sequence[str] = (),
    wheels_dir: str | os.PathLike[str] | None = None,
) -> LoadedPythonPack:
    """Load inert pack.yaml metadata and optional trusted `pack.py` from pack_dir."""
    root = Path(pack_dir).resolve()
    yaml_name, yaml_enf, yaml_pkgs = _read_minimal_pack_yaml(root)
    pack_py = root / "pack.py"
    pack_obj = _load_pack_module(pack_py) if pack_py.is_file() else None
    merged = list(dict.fromkeys(str(p).strip() for p in (*yaml_pkgs, *packages, *(pack_obj.packages if pack_obj else ())) if str(p).strip()))
    resolved_enf = str(enforcement or "").strip().lower() or (pack_obj.enforcement if pack_obj else "") or yaml_enf or "strict"
    return LoadedPythonPack(str(name or "").strip() or yaml_name or root.name, root, resolved_enf, merged, pack_obj, _find_wheels_dir(root, wheels_dir))


def _dist_name_for_dir(pkg_dir: Path) -> str:
    """Read [project].name via stdlib tomllib, falling back to directory basename."""
    pyproject = pkg_dir / "pyproject.toml"
    if pyproject.is_file():
        try:
            import tomllib  # type: ignore[import-not-found]

            proj_name = (tomllib.loads(pyproject.read_text(encoding="utf-8", errors="replace")).get("project") or {}).get("name")
            if isinstance(proj_name, str) and proj_name.strip():
                return proj_name.strip()
        except Exception:
            pass
    return pkg_dir.name


def _check_package(loaded: LoadedPythonPack, spec: str) -> tuple[str | None, str]:
    """Check one package requirement; returns (missing_reason, install_hint)."""
    if "/" in spec or "\\" in spec or spec.startswith(".") or spec.lower().endswith(".whl"):
        hint = str(loaded.wheels_dir / Path(spec).name) if (loaded.wheels_dir and (loaded.wheels_dir / Path(spec).name).is_file()) else str(loaded.pack_dir / spec)
        wm = _WHEEL_RE.match(Path(spec).name) if spec.lower().endswith(".whl") else None
        dist = wm.group(1) if wm else _dist_name_for_dir(loaded.pack_dir / spec)
        try:
            inst = importlib.metadata.version(dist)
        except importlib.metadata.PackageNotFoundError:
            return f"{dist} (from {spec})", hint
        if wm and _cmp_tuples(inst, wm.group(2))[0] < _cmp_tuples(inst, wm.group(2))[1]:
            return f"{dist}=={inst} (requires >={wm.group(2)})", hint
        return None, hint
    rm = _REQ_RE.match(spec)
    if not rm:
        return None, spec
    try:
        inst = importlib.metadata.version(rm.group(1))
    except importlib.metadata.PackageNotFoundError:
        return spec, spec
    for clause in rm.group(2).split(","):
        cm = _CLAUSE_RE.match(clause.strip())
        if cm and not _VERSION_OPS[cm.group(1)](*_cmp_tuples(inst, cm.group(2))):
            return f"{spec} (installed {inst})", spec
    return None, spec


def verify_pack_packages(loaded: LoadedPythonPack) -> list[str]:
    """Verify all required Python packages declared by a pack; raise PolicyDeniedError under strict mode."""
    failures = [(r, h) for spec in loaded.packages if (r := (_pair := _check_package(loaded, spec))[0]) is not None and (h := _pair[1])]
    if not failures:
        return []
    missing = [r for r, _ in failures]
    install = "pip install " + " ".join(f'"{h}"' if " " in h else h for _, h in failures)
    msg = f"Pack {loaded.name!r} requires missing or incompatible Python package(s): {', '.join(missing)}. Install with: {install}"
    # Fail closed under strict mode (default) and warn cleanly under warn mode.
    if loaded.enforcement == "warn":
        _LOGGER.warning("%s", msg)
        return missing
    raise PolicyDeniedError(msg)
