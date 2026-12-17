"""Resolve evaluation components and select online policies for compilation and serving."""

from __future__ import annotations

from argparse import ArgumentParser, Namespace
from collections.abc import Iterator, Mapping, Sequence
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field, replace
from importlib import import_module
import os
from pathlib import Path
from threading import RLock
from typing import TYPE_CHECKING, Any, TypeVar

from pydantic import Field, model_validator
from typing_extensions import Self

from ._eval_runner_config import (
    ExporterSpec, FactorySpec, JudgeName, JudgeSpec, Name, RunnerSpec, Source, _Spec, read_evaluation,
)

if TYPE_CHECKING:
    from starlette.types import ASGIApp, Receive, Scope, Send

    from ._eval_online_runtime import OnlineRuntime
    from ._eval_policy import Policy
    from .judges import BoundJudge


class Selection(_Spec):
    """Restrict a single invocation to package names declared by the project."""

    judges: dict[JudgeName, Name] = Field(default_factory=dict)
    runners: list[Name] = Field(default_factory=list)
    exporters: list[Name] = Field(default_factory=list)
    no_export: bool = False

    @model_validator(mode="after")
    def validate_flags(self) -> Self:
        """Reject conflicting flags before resolving the project."""
        if self.no_export and self.exporters:
            raise ValueError("--eval-exporter conflicts with --no-eval-export")
        for names in (self.runners, self.exporters):
            if len(set(names)) != len(names):
                raise ValueError("duplicate evaluation selection")
        return self


_Component = TypeVar("_Component", RunnerSpec, ExporterSpec)


def _select(items: list[_Component], names: list[str], kind: str) -> list[_Component]:
    """Filter in declaration order so CLI ordering cannot change execution order."""
    unknown = set(names).difference(item.name for item in items)
    if unknown:
        raise ValueError(f"unknown or unavailable evaluation {kind}: {min(unknown)}")
    return [item for item in items if not names or item.name in names]


@dataclass
class Components:
    """Retain selected declarations and privately cache only requested judge factories."""

    project: Path
    judges: dict[str, FactorySpec]
    runners: list[RunnerSpec]
    exporters: tuple[ExporterSpec, ...]
    compiled_source: Path | None = None
    instances: dict[str, BoundJudge[Any]] = field(default_factory=dict, repr=False)
    lock: RLock = field(default_factory=RLock, repr=False)


_active: ContextVar[Components | None] = ContextVar("evaluation_components", default=None)
_override: ContextVar[Selection | None] = ContextVar("evaluation_override", default=None)


def _selection() -> Selection:
    """The native CLI passes only prevalidated names to its child process."""
    return _override.get() or Selection.model_validate_json(os.environ.get("HARNEST_EVAL_SELECTION", "{}"))


def _judge_factories(judges: dict[str, JudgeSpec], chosen: Selection) -> dict[str, FactorySpec]:
    """CLI options choose a trusted alias, never a Python module or an arbitrary callable."""
    if chosen.judges.keys() - judges.keys():
        raise ValueError("unknown evaluation judge")
    factories = {}
    for name, judge in judges.items():
        key = chosen.judges.get(name, judge.default)
        if key not in judge.implementations:
            raise ValueError(f"unknown implementation for judge {name}: {key}")
        factories[name] = judge.implementations[key]
    return factories


def components_for(project: Path, source: Source | None = None) -> Components:
    """Resolve names before importing factories, reusing the enclosing application scope."""
    project = project.resolve()
    current = _active.get()
    if current is not None and project in (current.project, current.compiled_source):
        return current
    config = read_evaluation(project)
    chosen = _selection()
    if source == "online" and chosen.runners:
        raise ValueError("--eval-runner requires test --evals")
    available = [item for item in config.exporters if source is None or source in item.sources]
    return Components(
        project, _judge_factories(config.judges, chosen), _select(config.runners, chosen.runners, "runner"),
        () if chosen.no_export else tuple(_select(available, chosen.exporters, "exporter")),
    )


@contextmanager
def evaluation_scope(
    project: Path, source: Source | None = None, *, compiled_source: Path | None = None,
) -> Iterator[Components]:
    """Bind one project's configuration before graph, lifecycle or metric discovery."""
    components = components_for(project, source)
    if compiled_source is not None:
        # CLI tests import the same declarations from both the project and its compiled copy.
        components = replace(components, compiled_source=compiled_source.resolve())
    token = _active.set(components)
    try:
        yield components
    finally:
        _active.reset(token)


def selected_exporters(source: Source) -> tuple[ExporterSpec, ...]:
    """Capture explicit destinations before dispatch leaves the application context."""
    current = _active.get()
    if current is None:
        return ()
    return tuple(item for item in current.exporters if source in item.sources)


def configured_judge(name: str) -> BoundJudge[Any]:
    """Share one declaration even when two workers request a judge lazily."""
    current = _active.get()
    if current is None or name not in current.judges:
        raise ValueError(f"no configured judge in this application: {name}")
    with current.lock:
        if name not in current.instances:
            current.instances[name] = _build_judge(name, current.judges[name])
        return current.instances[name]


def _build_judge(name: str, spec: FactorySpec) -> BoundJudge[Any]:
    """Hide private package errors and verify the factory's identity."""
    from .judges import BoundJudge

    module, symbol = spec.entrypoint.split(":")
    try:
        judge = getattr(import_module(module), symbol)(dict(spec.options))
    except Exception:
        raise ValueError(f"failed to build configured judge: {name}") from None
    if not isinstance(judge, BoundJudge) or judge.name != name:
        raise ValueError(f"factory must return a judge named {name}")
    return judge


def add_selection_flags(parser: ArgumentParser, *, test: bool) -> None:
    """Expose the native CLI's named selections to direct Python consumers too."""
    parser.add_argument("--eval-judge", action="append", default=[], metavar="NAME=IMPLEMENTATION")
    if test:
        parser.add_argument("--eval-runner", action="append", default=[], metavar="NAME")
    parser.add_argument("--eval-exporter", action="append", default=[], metavar="NAME")
    parser.add_argument("--no-eval-export", action="store_true")


def _judge_choices(pairs: list[str]) -> dict[str, str]:
    """Reject duplicate slots before a mapping can discard an override."""
    choices: dict[str, str] = {}
    for pair in pairs:
        name, sep, implementation = pair.partition("=")
        if not sep or name in choices:
            raise ValueError("expected a unique --eval-judge NAME=IMPLEMENTATION")
        choices[name] = implementation
    return choices


@contextmanager
def command_selection(args: Namespace) -> Iterator[None]:
    """Use a scoped override for direct Python flags, leaving the environment untouched."""
    flags = Selection(
        judges=_judge_choices(getattr(args, "eval_judge", [])),
        runners=getattr(args, "eval_runner", []),
        exporters=getattr(args, "eval_exporter", []),
        no_export=getattr(args, "no_eval_export", False),
    )
    selection = flags if flags != Selection() else _selection()
    if not getattr(args, "evals", True) and selection != Selection():
        raise ValueError("evaluation selection requires test --evals")
    token = _override.set(selection)
    try:
        yield
    finally:
        _override.reset(token)


def online_policies(listeners: Sequence[Any]) -> list[Policy]:
    """Select registered policies at compile and serve time, independently of host overrides."""
    callbacks = [item.callback for item in listeners if item.phase == "eval_online"]
    if not callbacks:
        return []
    from ._eval_policy import registration

    return [callback for callback in callbacks if registration(callback).sample_rate > 0]


def production_driver(
    driver: Any, listeners: Sequence[Any], stores: Mapping[str, Any]
) -> tuple[Any, OnlineRuntime | None]:
    """Load the online serving modules only for a live, opted-in application."""
    if os.getenv("HARNEST_EVAL_ONLINE", "").strip().lower() in {
        "0", "off", "false", "no", "disabled",
    }:
        return driver, None
    policies = online_policies(listeners)
    if not policies:
        return driver, None
    from ._eval_exports import offline_active

    if offline_active():
        return driver, None
    # Authored Python can select a different policy when the deployment environment changes.
    try:
        from ._eval_capture_runtime import EvalCaptureRuntimeDriver
        from ._eval_online_runtime import OnlineRuntime
    except ModuleNotFoundError as exc:
        if exc.name != "harnest._eval_capture_runtime":
            raise
        raise RuntimeError(
            "Online evaluation was omitted from this executable. Recompile with an active "
            "evaluation policy or set HARNEST_EVAL_ONLINE=off."
        ) from exc

    online = OnlineRuntime(driver.info.id, policies, stores)
    return EvalCaptureRuntimeDriver(driver, online), online


class EvaluationMiddleware:
    """Restore the owning application for late imports during requests and lifespan."""

    def __init__(self, app: ASGIApp, components: Components) -> None:
        self.app, self.components = app, components

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        """Keep simultaneous requests isolated without retaining their principals."""
        token = _active.set(self.components)
        try:
            await self.app(scope, receive, send)
        finally:
            _active.reset(token)
