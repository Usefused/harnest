"""Convert retired evaluation imports and lifecycle hooks into online evaluation functions."""

from __future__ import annotations

import ast
from typing import NoReturn

from .upgrade import UpgradeError
from .upgrade_framework_names import RETIRED_EVALUATION_MODULES as _MODULES
from .upgrade_framework_source import _Edit, _ExportCollector, _Source, _assigned_names

_HOOKS = "harnest.lifecycle.evals"
_CALLBACK = ast.FunctionDef | ast.AsyncFunctionDef
_STRUCTURAL = {
    "agent_name", "invocation_id", "transport", "status", "failed", "tool_error",
}
_ONLINE_OPTIONS = {
    "store", "revision", "metrics", "project", "metadata_keys", "max_calls_per_day",
    "concurrency", "queue_size", "timeout_seconds", "conversation_secret",
}
_CAPTURE_OPTIONS = {"store", "sample_rate", "conversation_secret"}


def migrate_evaluations(source: str, path: str, policy_names: dict[str, bool]) -> str:
    """Rewrite proven bindings only, using the project migrator's lexical scope rules."""
    if "harnest" not in source or "eval" not in source:
        return source
    tree = ast.parse(source)
    indexed = _Source(source, path)
    _EvaluationUpgrade(indexed, tree, policy_names).visit(tree)
    updated = indexed.render()
    try:
        ast.parse(updated)
    except SyntaxError as exc:
        raise UpgradeError(f"{path}:{exc.lineno}: review the evaluation rewrite manually") from None
    return updated


class _EvaluationUpgrade(_ExportCollector):
    """Share alias and shadowing analysis with the non-executing framework indexer."""

    def __init__(self, source: _Source, tree: ast.Module, policy_names: dict[str, bool]) -> None:
        """Reserve fresh names without taking over references in existing functions."""
        super().__init__(source, "", tree)
        self.tree = tree
        self.used.update(_assigned_names(tree))
        self.policy_names = policy_names
        self.api = self._fresh("evals")
        self.generated: set[str] = set()

    def _fresh(self, name: str) -> str:
        """Avoid replacing imports, callbacks or unrelated project symbols."""
        while name in self.used:
            name += "_"
        self.used.add(name)
        return name

    def _block(self, node: ast.AST, reason: str) -> NoReturn:
        """Give a repair location without reflecting evidence or decorator values."""
        raise UpgradeError(
            f"{self.source.path}:{getattr(node, 'lineno', 1)}: {reason}. "
            "Convert this evaluation to @harnest.evals.online manually"
        )

    def visit_Import(self, node: ast.Import) -> None:
        """Keep the local binding when importing an entire retired module."""
        super().visit_Import(node)
        for alias in node.names:
            if alias.name in _MODULES:
                suffix = f" as {alias.asname}" if alias.asname else ""
                self.source.replace(alias, "harnest.evals" + suffix)

    def visit_ImportFrom(self, node: ast.ImportFrom) -> None:
        """Update module prefixes without reformatting symbol lists or comments."""
        super().visit_ImportFrom(node)
        if node.level:
            return
        if node.module in _MODULES:
            self._rename_module(node)
        elif node.module == "harnest":
            for alias in node.names:
                if "harnest." + alias.name in _MODULES:
                    self.source.replace(alias, "evals as " + (alias.asname or alias.name))
        elif node.module == "harnest.lifecycle":
            self._hook_import(node)

    def _rename_module(self, node: ast.ImportFrom) -> None:
        """Retain aliases, comments and continuations around the module token."""
        start, end = self.source.span(node)
        name = (node.module or "").rpartition(".")[2]
        text = self.source.text[start:end]
        position = start + text.index(name)
        self.source.edits.append(_Edit(position, position + len(name), "evals"))

    def _hook_import(self, node: ast.ImportFrom) -> None:
        """Retain sibling lifecycle imports while retiring its evals facade."""
        if any(alias.name in {"EvalCaptureOptions", "eval_capture_options"} for alias in node.names):
            self._block(node, "Retired lifecycle capture introspection has no direct replacement")
        if any(alias.name == "evals" for alias in node.names):
            imports = [("harnest" if alias.name == "evals" else "harnest.lifecycle",
                        self.source.segment(alias)) for alias in node.names]
            self._split_import(node, imports)

    def visit_Name(self, node: ast.Name) -> None:
        """A captured decorator family cannot safely be rewritten as an explicit hook."""
        if self.qualified(node) == _HOOKS:
            self._block(node, "Dynamic lifecycle evaluation declaration")

    def visit_Call(self, node: ast.Call) -> None:
        """Resolve literal module imports without changing descriptions or ordinary strings."""
        function = self.qualified(node.func)
        if function in {"harnest.evals.online", "harnest.evals.on_tool_call"}:
            self._authored_registration(node)
        if node.args and isinstance(node.args[0], ast.Constant):
            argument = node.args[0]
            if function == "importlib.import_module" and argument.value in _MODULES:
                self.source.replace(argument, '"harnest.evals"')
        if isinstance(node.func, ast.Name) and node.func.id == "getattr" and "getattr" not in self.bindings:
            self._dynamic_lookup(node)
        self.generic_visit(node)

    def _dynamic_lookup(self, node: ast.Call) -> None:
        """Rewrite literal package attributes but never guess a dynamic callback."""
        if len(node.args) < 2 or not isinstance(node.args[1], ast.Constant):
            return
        owner = self.qualified(node.args[0])
        key = node.args[1]
        if owner == "harnest.lifecycle" and key.value == "evals":
            self._block(node, "Dynamic lifecycle evaluation declaration")
        if owner == "harnest" and f"harnest.{key.value}" in _MODULES:
            self.source.replace(key, '"evals"')

    def _authored_registration(self, node: ast.Call) -> None:
        """Identify explicit names. Function names cannot contain the generated hyphen."""
        for item in node.keywords:
            if item.arg == "name" and isinstance(item.value, ast.Constant) and isinstance(item.value.value, str):
                self._reserve(item, item.value.value, generated=False)

    def _reserve(self, node: ast.AST, name: str, *, generated: bool) -> None:
        """Block collisions introduced across modules without linting existing policies."""
        if name in self.policy_names and (generated or self.policy_names[name]):
            self._block(node, "Generated evaluation name collides with another registration")
        self.policy_names[name] = generated

    def visit_Attribute(self, node: ast.Attribute) -> None:
        """Rewrite module references only when their receiver is the Harnest package."""
        qualified = self.qualified(node)
        if qualified in _MODULES:
            self.source.attribute(node, "evals")
            return
        if qualified in {_HOOKS, "harnest.lifecycle.eval_capture_options", "harnest.lifecycle.EvalCaptureOptions"}:
            self._block(node, "Dynamic or retired evaluation reference")
        if qualified.rpartition(".")[0] == _HOOKS:
            self._hook(node)
            return
        self.generic_visit(node)

    def _hook(self, node: ast.Attribute) -> None:
        """Recognize a single decorator on a module-level sync or async function."""
        if node.attr == "redact":
            # Redactors formerly received raw payloads that the worker cannot assume exist.
            self._block(node, "Review the redactor and its evidence source before retaining content")
        if node.attr not in {"online", "capture"} or len(self.parents) != 4:
            self._block(node, "Expected a top-level lifecycle evaluation decorator")
        function, call = self.parents[1:3]
        if not isinstance(function, _CALLBACK) or not isinstance(call, ast.Call):
            self._block(node, "Evaluation decorators must annotate a function directly")
        if function.decorator_list != [call] or node.attr in self.generated:
            self._block(node, "Stacked or duplicate evaluation declarations")
        self._validate_callback(function)
        rate = self._options(call, node.attr)
        if node.attr == "capture":
            self._check_capture(function)
        self._registration(node, function, rate)
        self.generated.add(node.attr)

    def _validate_callback(self, function: _CALLBACK) -> None:
        """Require the exact old callback contract and an unambiguous global helper."""
        args = function.args
        if len(args.posonlyargs + args.args) != 1 or args.vararg or args.kwarg or args.kwonlyargs:
            self._block(function, "Expected a single positional evaluation argument")
        if any(isinstance(node, (ast.Yield, ast.YieldFrom)) for node in ast.walk(function)):
            self._block(function, "A generator cannot serve as an online evaluation")
        if self._rebound(function, function.name):
            self._block(function, "Evaluation callback name is rebound")

    def _rebound(self, definition: ast.stmt, name: str) -> bool:
        """Exclude helpers and module aliases reassigned elsewhere at module scope."""
        others = ast.Module(body=[item for item in self.tree.body if item is not definition], type_ignores=[])
        return name in _assigned_names(others)

    def _options(self, call: ast.Call, phase: str) -> str:
        """Retain authored online options but move capture sampling after the rule."""
        allowed = _ONLINE_OPTIONS if phase == "online" else _CAPTURE_OPTIONS
        names = {item.arg for item in call.keywords}
        if call.args or "store" not in names or not names <= allowed or len(names) != len(call.keywords):
            self._block(call, "Expected explicit evaluation keywords including store")
        name = f'name="migrated-{phase}"'
        rate = next((item for item in call.keywords if item.arg == "sample_rate"), None)
        if rate is None:
            position, _ = self.source.span(call.keywords[0])
            self.source.edits.append(_Edit(position, position, name + ", "))
            return "None"
        # Replace the old fallback in place to preserve comma and comment positions.
        self.source.replace(rate, name)
        return self._fallback_rate(rate)

    def _fallback_rate(self, rate: ast.keyword) -> str:
        """Preserve capture-only fallback semantics without adding a queue filter."""
        if not isinstance(rate.value, ast.Constant) or type(rate.value.value) not in {int, float, type(None)}:
            self._block(rate, "Dynamic fallback sampling needs review")
        if isinstance(rate.value.value, (int, float)) and not 0 <= rate.value.value <= 1:
            self._block(rate, "Invalid capture sampling probability")
        return self.source.segment(rate.value)

    def _check_capture(self, function: _CALLBACK) -> None:
        """Block migrated rules that need raw payloads, ownership or unavailable metadata."""
        argument = (function.args.posonlyargs + function.args.args)[0]
        for statement in function.body:
            for parent in ast.walk(statement):
                if isinstance(parent, ast.Attribute) and parent.attr in _STRUCTURAL:
                    continue
                for node in ast.iter_child_nodes(parent):
                    if isinstance(node, ast.Name) and node.id == argument.arg:
                        self._block(node, "Capture rule needs evidence outside the structural event")

    def _registration(self, node: ast.Attribute, function: _CALLBACK, rate: str) -> None:
        """Keep online selectors in place. Only boolean capture rules need a wrapper."""
        if not self.generated:
            self._import_api(node)
        self.source.replace(node, f"{self.api}.online")
        self._reserve(node, f"migrated-{node.attr}", generated=True)
        if node.attr == "capture":
            start = self.source.offsets[function.lineno - 1]
            self.source.edits.append(_Edit(start, start, self._capture_wrapper(function, rate)))

    def _import_api(self, node: ast.Attribute) -> None:
        """Reuse a direct evals import only when the name stays bound."""
        for item in self.tree.body:
            if item.lineno >= node.lineno:
                break
            if not isinstance(item, ast.ImportFrom) or self._import_module(item) not in {"harnest", "harnest.lifecycle"}:
                continue
            for alias in item.names:
                name = alias.asname or alias.name
                if alias.name == "evals" and not self._rebound(item, name):
                    self.api = name
                    return
        start = self.source.offsets[node.lineno - 1]
        suffix = f" as {self.api}" if self.api != "evals" else ""
        self.source.edits.append(_Edit(start, start, f"from harnest import evals{suffix}\n\n"))

    def _capture_wrapper(self, function: _CALLBACK, rate: str) -> str:
        """Run the authored predicate before sampling and retain only structural data."""
        asynchronous = isinstance(function, ast.AsyncFunctionDef)
        prefix = "async " if asynchronous else ""
        name = self._fresh(f"capture_{function.name}")
        event, reason = "event", "reason"
        while event in {self.api, function.name}:
            event += "_"
        while reason in {self.api, function.name}:
            reason += "_"
        invoke = ("await " if asynchronous else "") + f"{function.name}({event})"
        return (
            f"{prefix}def {name}({event}):\n"
            # The old driver never scheduled cancelled or denied requests for capture.
            f'    if not {event}.capture_enabled or {event}.status not in {{"completed", "failed"}}:\n'
            "        return None\n"
            f"    if {invoke} is True:\n"
            f'        {reason} = "rule"\n'
            f"    elif {event}.capture_sample({rate}):\n"
            f'        {reason} = "sample"\n'
            "    else:\n"
            "        return None\n"
            f"    return {self.api}.capture(\n"
            f"        tool_calls={event}.tool_calls, conversation_id={event}.conversation_id, reason={reason},\n"
            "    )\n\n\n"
        )
