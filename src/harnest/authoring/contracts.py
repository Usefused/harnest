"""Typed declarations for trusted, explicitly installed project customisation packs."""
from __future__ import annotations

from dataclasses import dataclass, field
from enum import Enum
from pathlib import Path
import re
from typing import Any, Callable, Mapping

from pydantic import BaseModel, ValidationError

from .._learning_config import LearningConfig
from ..compiled_units_config import unit_defaults


class ProjectError(ValueError):
    """A project cannot be safely planned, validated, or changed."""


class WritePolicy(str, Enum):
    """Choose whether to fill a missing value or update pack-owned content."""
    IF_MISSING = "if_missing"
    MANAGED = "managed"


class ChangeKind(str, Enum):
    """Filesystem effects exposed in a reviewable project plan."""
    CREATE = "create"
    UPDATE = "update"
    DELETE = "delete"


@dataclass(frozen=True)
class _Operation:
    """One declarative mutation, interpreted only by the project planner."""
    kind: str
    path: str
    policy: WritePolicy = WritePolicy.IF_MISSING
    content: Any = None
    key: tuple[str, ...] = ()
    destination: tuple[str, ...] = ()


@dataclass(frozen=True, init=False)
class ChangePlan:
    """An ordered collection of file and YAML operations returned by a pack hook."""
    operations: tuple[_Operation, ...]

    def __init__(self, *operations: _Operation | ChangePlan) -> None:
        """Capture operations (flattening nested ChangePlans) without performing any filesystem writes."""
        flattened: list[_Operation] = []
        for item in operations:
            # Accept single operations directly or expand nested ChangePlans such as context.files.from_folder(...).
            if isinstance(item, _Operation):
                flattened.append(item)
            elif isinstance(item, ChangePlan):
                flattened.extend(item.operations)
            else:
                raise ProjectError("ChangePlan accepts context.files/context.yaml operations only")
        object.__setattr__(self, "operations", tuple(flattened))


@dataclass(frozen=True)
class _File:
    """Immutable source bytes and permission bits used for stale-plan validation."""
    content: bytes
    mode: int = 0o644


@dataclass(frozen=True)
class ProjectChange:
    """A path-level change summary which never exposes configuration contents."""
    kind: ChangeKind
    path: str
    owners: tuple[str, ...]


@dataclass(frozen=True)
class ProjectPlan:
    """A combined immutable snapshot plan; apply refuses blockers or changed inputs."""
    root: Path
    changes: tuple[ProjectChange, ...]
    blockers: tuple[str, ...]
    _before: Mapping[str, _File] = field(repr=False)
    _after: Mapping[str, _File] = field(repr=False)
    _root_existed: bool = field(repr=False)
    notes: tuple[str, ...] = ()
    warnings: tuple[str, ...] = ()
    reviews: tuple[str, ...] = ()

    def public(self) -> dict[str, Any]:
        """Return a machine-readable preview without file contents or option values."""
        return {"apiVersion": "harnest.dev/v1alpha1", "kind": "ProjectPlan",
                "directory": str(self.root), "blockers": list(self.blockers),
                "notes": list(self.notes), "warnings": list(self.warnings),
                "manualReview": list(self.reviews),
                "changes": [{"kind": c.kind.value, "path": c.path, "owners": list(c.owners)}
                            for c in self.changes]}

    def render(self) -> str:
        """Render the same combined plan used by interactive and automated clients."""
        lines = [f"Project plan: {self.root}"]
        if self.warnings:
            lines.extend(("Warnings:", *(f"  ! {warning}" for warning in self.warnings), ""))
        lines.extend(f"  {c.kind.value}: {c.path} ({', '.join(c.owners)})" for c in self.changes)
        lines.extend(f"  BLOCKED: {item}" for item in self.blockers)
        from ..upgrade import render_manual_review

        lines.extend(render_manual_review(self.reviews))
        if not self.changes and not self.blockers:
            lines.append("  No changes required.")
        if self.notes:
            lines.extend(("", "Notes:", *(f"  - {note}" for note in self.notes)))
        return "\n".join(lines) + "\n"


Hook = Callable[["ProjectContext"], ChangePlan]
CommandHandler = Callable[[list[str]], "int | None"]

_NAME = re.compile(r"[a-z][a-z0-9-]{0,62}")
# A branded pack command forwards everything else to Harnest, so a custom
# command may never hide a Harnest command of the same name.
RESERVED_COMMANDS = frozenset({
    "add", "agent-plugins", "channels", "compile", "completion", "doctor", "env",
    "extensions", "help", "init", "mcp", "mode", "pack", "provision", "run",
    "runtime", "serve", "skills", "studio", "template", "test", "upgrade", "version",
})


def validate_pack_name(name: str) -> str:
    """Pack names become lock keys, command names and wheel names."""
    if not isinstance(name, str) or not _NAME.fullmatch(name) or name == "harnest":
        raise ProjectError("pack name must be a non-reserved kebab-case identifier")
    return name


@dataclass(frozen=True)
class PackCommand:
    """One company command exposed by the pack's branded executable."""
    name: str
    handler: CommandHandler
    help: str = ""


class ProjectPack:
    """Project hooks of one Harnest pack; identity comes from the pack's pack.yaml."""

    def __init__(self, schema_version: int, *, options: type[BaseModel] | None = None,
                 templates: str | Path | None = None, config_file: str | None = None,
                 config_model: type[BaseModel] | None = None,
                 units: Mapping[str, Mapping[str, Any]] | None = None,
                 learning: LearningConfig | Mapping[str, Any] | None = None) -> None:
        """Declare the schema, optional typed inputs, templates, unit programs and learning defaults."""
        if type(schema_version) is not int or schema_version < 1:
            raise ProjectError("schema_version must be a positive integer")
        if (config_file is None) != (config_model is None):
            raise ProjectError("config_file and config_model must be supplied together")
        self.name: str | None = None
        self.schema_version = schema_version
        self.options, self.templates = options, Path(templates) if templates is not None else None
        self.config_file, self.config_model = config_file, config_model
        try:
            self._unit_defaults = unit_defaults({} if units is None else units)
        except ValueError as exc:
            raise ProjectError(f"invalid ProjectPack units.{exc}") from exc
        try:
            self.learning = LearningConfig.model_validate(learning) if learning is not None else None
        except ValidationError as exc:
            issue = exc.errors(include_input=False)[0]
            path = ".".join(map(str, issue["loc"]))
            raise ProjectError(f"invalid ProjectPack learning.{path}: {issue['msg']}") from None
        self._initializer: Hook | None = None
        self._migrations: dict[int, Hook] = {}
        self._commands: dict[str, PackCommand] = {}

    @property
    def commands(self) -> tuple[PackCommand, ...]:
        """Return company commands in registration order."""
        return tuple(self._commands.values())

    def bind(self, name: str, root: Path) -> "ProjectPack":
        """Attach pack.yaml identity and resolve relative templates against the pack root."""
        if self.name is not None and self.name != name:
            raise ProjectError(f"project pack is already bound to {self.name!r}")
        self.name = validate_pack_name(name)
        if self.templates is not None and not self.templates.is_absolute():
            self.templates = root / self.templates
        return self

    def initialize(self, function: Hook) -> Hook:
        """Register the single initializer used only when creating a new project."""
        if self._initializer is not None:
            raise ProjectError("initializer already registered")
        self._initializer = function
        return function

    def migration(self, *, from_version: int, to_version: int) -> Callable[[Hook], Hook]:
        """Register one consecutive migration; upgrades never rerun initialization."""
        if type(from_version) is not int or from_version < 1 or to_version != from_version + 1:
            raise ProjectError("migrations must advance one positive schema version")
        if to_version > self.schema_version or from_version in self._migrations:
            raise ProjectError("duplicate migration or destination exceeds pack schema")

        def register(function: Hook) -> Hook:
            """Bind the migration without executing authored code during registration."""
            if from_version in self._migrations:
                raise ProjectError("duplicate migration")
            self._migrations[from_version] = function
            return function
        return register

    def command(self, name: str, *, help: str = "") -> Callable[[CommandHandler], CommandHandler]:
        """Register a company command; the handler receives its arguments and returns an exit code."""
        if not isinstance(name, str) or not _NAME.fullmatch(name):
            raise ProjectError("command name must be a kebab-case identifier")
        if name in RESERVED_COMMANDS:
            raise ProjectError(f"command name {name!r} is reserved by Harnest")
        if name in self._commands:
            raise ProjectError(f"command {name!r} already registered")

        def register(function: CommandHandler) -> CommandHandler:
            """Keep the handler callable as ordinary Python."""
            if not callable(function):
                raise ProjectError("pack commands must be callable")
            self._commands[name] = PackCommand(name, function, help)
            return function
        return register


# Imported after declarations so operation builders can use the same exception type.
from .context import ProjectContext  # noqa: E402
