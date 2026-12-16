"""Migrate legacy storage factories without importing authored modules."""

from __future__ import annotations

import ast
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from .upgrade import UpgradeAction

_LEGACY = {
    "storage.checkpoints",
    "storage.tasks",
    "storage.cron",
    "checkpointer",
    "task_store",
    "cron_store",
}
_WORK = {"storage.tasks", "storage.cron", "task_store", "cron_store"}
_PROVIDERS = {
    "MemoryTaskStore": "MemoryStore",
    "PostgresTaskStore": "PostgresStore",
    "RedisTaskStore": "RedisStore",
}


@dataclass(frozen=True)
class _Factory:
    """Track decorator spans separately from callable bodies and comments."""

    path: Path
    node: ast.FunctionDef | ast.AsyncFunctionDef
    roles: tuple[tuple[ast.expr, str, str], ...]


def _factories(path: Path, source: str) -> list[_Factory]:
    """Resolve only decorators imported from the lifecycle namespace."""

    from .upgrade import _dotted_name, _namespace_prefixes

    module = ast.parse(source)
    prefixes = _namespace_prefixes(module, "lifecycle")
    names = {
        f"{prefix}.{role}": (prefix, role)
        for prefix in prefixes
        for role in _LEGACY | {"storage.durability"}
    }
    found = []
    for node in module.body:
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        roles = []
        for decorator in node.decorator_list:
            value = decorator.func if isinstance(decorator, ast.Call) else decorator
            name = _dotted_name(value)
            if name in names:
                roles.append((decorator, *names[name]))
        if roles:
            found.append(_Factory(path, node, tuple(roles)))
    return found


def _matches(item: _Factory, roles: set[str]) -> bool:
    """Identify which legacy responsibilities belong to this factory."""

    return any(role in roles for _, _, role in item.roles)


def _shared_reference(factories: list[_Factory]) -> bool:
    """Recognize separate role factories returning the same module-level binding."""

    references = set()
    for item in factories:
        body = item.node.body
        if ast.get_docstring(item.node) is not None:
            body = body[1:]
        if len(body) != 1 or not isinstance(body[0], ast.Return):
            return False
        if not isinstance(body[0].value, ast.Name):
            return False
        references.add((item.path, body[0].value.id))
    return len(references) == 1


def _choose(factories: list[_Factory]) -> _Factory | None:
    """Prefer an explicit store, then a worker provider over scaffolded memory."""

    declared = [item for item in factories if _matches(item, {"storage.durability"})]
    if declared:
        return declared[0]
    if len(factories) == 1 or _shared_reference(factories):
        return factories[0]
    workers = [item for item in factories if _matches(item, _WORK)]
    return _worker_provider(factories, workers)


def _worker_provider(factories: list[_Factory], workers: list[_Factory]) -> _Factory | None:
    """Only replace a generated development store with an unambiguous worker store."""

    if not workers or (len(workers) > 1 and not _shared_reference(workers)):
        return None
    if all(_memory_factory(item) for item in set(factories) - set(workers)):
        return workers[0]
    return None


def _memory_factory(factory: _Factory) -> bool:
    """Recognize the generated development store without guessing custom ownership."""

    returned = factory.node.body[-1]
    return (
        isinstance(returned, ast.Return)
        and isinstance(returned.value, ast.Call)
        and isinstance(returned.value.func, ast.Name)
        and returned.value.func.id == "MemoryStore"
    )


def _task_imports(source: str) -> list[ast.ImportFrom]:
    """Restrict provider substitutions to explicit Harnest imports."""

    return [
        node
        for node in ast.parse(source).body
        if isinstance(node, ast.ImportFrom) and node.module == "harnest.task"
    ]


def _provider_edits(source: str) -> list[tuple[int, int, str]]:
    """Preserve local aliases while moving standard worker providers to combined stores."""

    from .upgrade import _node_edit

    edits = []
    for node in _task_imports(source):
        moved = [item for item in node.names if item.name in _PROVIDERS]
        if not moved:
            continue
        kept = [ast.unparse(item) for item in node.names if item not in moved]
        lines = ["from harnest.task import " + ", ".join(kept)] if kept else []
        lines.extend(
            f"from harnest.store import {_PROVIDERS[item.name]} as {item.asname or item.name}"
            for item in moved
        )
        edits.append(_node_edit(source, node, "\n".join(lines)))
    return edits


def _retained_role(factory: _Factory) -> ast.expr:
    """Preserve explicit storage registration order regardless of the legacy decorator order."""
    return next(
        (node for node, _, role in factory.roles if role == "storage.durability"),
        factory.roles[0][0],
    )


def _rewrite(source: str, factories: list[_Factory], chosen: _Factory | None) -> str:
    """Collapse stacked roles while retaining unrelated decorators and factory bodies."""

    from .upgrade import _apply_text_edits, _line_offset, _node_edit

    edits = []
    for item in factories:
        retained = _retained_role(item) if item == chosen else None
        for node, prefix, _ in item.roles:
            if node is retained:
                target = node.func if isinstance(node, ast.Call) else node
                edits.append(_node_edit(source, target, f"{prefix}.storage.durability"))
            else:
                edits.append(
                    (
                        _line_offset(source, node.lineno),
                        _line_offset(source, node.end_lineno + 1),
                        "",
                    )
                )
    if chosen is not None and chosen in factories and _matches(chosen, _WORK):
        edits.extend(_provider_edits(source))
    return _apply_text_edits(source, edits)


def _discover(root: Path, actions: list[UpgradeAction]) -> list[_Factory]:
    """Inspect composed plans so namespace edits and layout moves are preserved."""

    from .upgrade import _authoring_python_files, _planned_python_source

    found = []
    for path in _authoring_python_files(root):
        if path.is_symlink():
            continue
        _, source = _planned_python_source(root, path, actions)
        try:
            found.extend(_factories(path, source))
        except SyntaxError:
            # The namespace planner already reports invalid authored modules.
            continue
    return found


def plan_durability(
    root: Path, actions: list[UpgradeAction], blockers: list[str], *, configured: bool
) -> tuple[str, ...]:
    """Plan one digest-bound rewrite per affected file and warn before cutover."""

    if configured:
        # Never substitute an unrelated legacy memory store for a configured database.
        from ._durability_config import YAML_MIGRATION

        blockers.append(YAML_MIGRATION)
        return ()
    found = _discover(root, actions)
    if not any(_matches(item, _LEGACY) for item in found):
        return ()
    chosen = _choose(found)
    if chosen is None:
        blockers.append(
            "Multiple storage providers found. Select one @lifecycle.storage.durability factory before upgrading."
        )
        return ()
    _plan_files(root, actions, found, chosen)
    return (
        "Finish all in-flight runs, waits and queued tasks before upgrading. Legacy execution records are not migrated. "
        "Use durable.Agent or durable.Graph for run recovery and durable.task or durable.cron for queued work.",
    )


def _plan_files(
    root: Path, actions: list[UpgradeAction], found: list[_Factory], chosen: _Factory | None
) -> None:
    """Compose storage edits with any earlier layout and namespace rewrites."""

    from .upgrade import _planned_python_source, _record_composed_rewrite

    for path in sorted({item.path for item in found}):
        pending, source = _planned_python_source(root, path, actions)
        updated = _rewrite(source, [item for item in found if item.path == path], chosen)
        if updated != source:
            _record_composed_rewrite(
                root,
                path,
                updated,
                pending,
                actions,
                "use one durability store for checkpoints, tasks and cron",
            )
