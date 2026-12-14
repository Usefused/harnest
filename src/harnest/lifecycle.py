"""Decorator-driven application lifecycle hooks.

Filesystem placement makes an extension module discoverable; these decorators
are the explicit opt-in that makes one of its functions executable by Harnest.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path
import re
from typing import TYPE_CHECKING, Any, Callable, Mapping, MutableMapping, Sequence, TypeVar, overload

from .frameworks.registry import framework_names
from .lifecycle_transition import Finish, Next, TransitionContext
from .lifecycle_coverage import CoverageLevel, LifecycleCoverage, lifecycle_coverage


if TYPE_CHECKING:
    from ._eval_online_types import Metric, Projector


_Hook = TypeVar("_Hook", bound=Callable[..., Any])


_PHASES = frozenset(
    {
        "authenticate",
        "before_invoke",
        "after_invoke",
        "on_event",
        "on_error",
        "before_model",
        "after_model",
        "on_model_error",
        "before_tool",
        "after_tool",
        "on_tool_error",
        "http_scope",
        "session_created",
        "before_http",
        "after_http",
        "on_http_error",
        "http_agent_principal",
        "before_mcp",
        "after_mcp",
        "on_mcp_error",
    }
)
_FACTORY_PHASES = frozenset(
    {
        "framework_extension",
        "session_store",
        "asset_store",
        "credential_provider",
        "http_routes",
        "feedback_configure",
        "feedback_before",
        "feedback_after",
        "feedback_on_error",
        "output_policy",
        "telemetry_exporter",
        "resource",
        "custom_store",
        "memory_store",
        "durability_store",
        "durability_codec",
        "skill_source",
    }
)
# Improvement hooks take one argument and are bound to one reserved lifecycle
# file each, so deleting that file is guaranteed to switch the feature off.
_IMPROVEMENT_PHASES = frozenset({"eval_capture", "eval_redact", "eval_online"})
_REGISTRATION_ATTRIBUTE = "__harnest_lifecycle_registration__"
_STORAGE_NAME = re.compile(r"^[A-Za-z][A-Za-z0-9._~-]{0,63}$")
_STORAGE_PHASES = frozenset(
    {
        "session_store", "asset_store", "custom_store",
        "memory_store", "durability_store", "durability_codec",
    }
)
_DECORATOR_PATHS = {
    "session_store": "storage.sessions",
    "asset_store": "storage.assets",
    "memory_store": "storage.memory",
    "durability_store": "storage.durability",
    "durability_codec": "storage.durability_codec",
    "before_invoke": "agent.before",
    "after_invoke": "agent.after",
    "on_event": "agent.on_event",
    "on_error": "agent.on_error",
    "before_model": "model.before",
    "after_model": "model.after",
    "on_model_error": "model.on_error",
    "before_tool": "tool.before",
    "after_tool": "tool.after",
    "on_tool_error": "tool.on_error",
    "http_scope": "http.scope",
    "session_created": "session.created",
    "before_http": "http.before",
    "after_http": "http.after",
    "on_http_error": "http.on_error",
    "http_agent_principal": "http.agent_principal",
    "before_mcp": "mcp.before",
    "after_mcp": "mcp.after",
    "on_mcp_error": "mcp.on_error",
    "feedback_configure": "feedback.configure",
    "feedback_before": "feedback.before",
    "feedback_after": "feedback.after",
    "feedback_on_error": "feedback.on_error",
    "eval_online": "evals.online",
    "eval_capture": "evals.capture",
    "eval_redact": "evals.redact",
}


class _DropEvent:
    def __repr__(self) -> str:
        return "DROP_EVENT"


DROP_EVENT = _DropEvent()
"""Return from an ``on_event`` listener to omit the current event."""


@dataclass(frozen=True, slots=True)
class LifecycleRegistration:
    """Metadata attached by one lifecycle decorator."""

    phase: str
    order: int
    framework: str | None = None
    name: str | None = None
    frameworks: tuple[str, ...] | None = None


@dataclass(frozen=True, slots=True)
class LifecycleListener:
    """One discovered callback with a deterministic source identity."""

    phase: str
    callback: Callable[..., Any]
    order: int
    relative_path: str
    line: int
    function_name: str
    framework: str | None = None
    context_name: str | None = None
    registration_name: str | None = None
    frameworks: tuple[str, ...] | None = None

    @property
    def identity(self) -> str:
        """Return the stable identity used to order and deduplicate listeners."""

        return f"{self.relative_path}:{self.line}:{self.function_name}"


@dataclass(frozen=True, slots=True)
class FrameworkExtensionContext:
    """Read-only compilation context optionally passed into @lifecycle.framework_extension factories."""

    framework: str
    mode: str = "managed"
    agent_name: str = ""
    project_root: Path | None = None


@dataclass(slots=True)
class LifecycleContext(TransitionContext):
    """Portable invocation context shared by listeners for one execution."""

    framework: str
    agent_name: str
    invocation_id: str
    user_id: str
    session_id: str
    metadata: Mapping[str, Any] = field(default_factory=dict)
    attributes: MutableMapping[str, Any] = field(default_factory=dict)

    def __post_init__(self) -> None:
        if self.framework not in framework_names():
            raise ValueError(f"unsupported lifecycle framework {self.framework!r}")
        for name in ("agent_name", "invocation_id", "user_id", "session_id"):
            value = getattr(self, name)
            if not isinstance(value, str) or not value.strip():
                raise ValueError(f"{name} must be a non-empty string")
        if not isinstance(self.metadata, Mapping):
            raise TypeError("metadata must be a mapping")
        if not isinstance(self.attributes, MutableMapping):
            raise TypeError("attributes must be a mutable mapping")


@dataclass(frozen=True, slots=True)
class ModelMessage:
    """One provider-independent text message in a model call."""

    role: str
    text: str


@dataclass(frozen=True, slots=True)
class ModelCallRequest:
    """Portable model input that a listener may replace or short-circuit."""

    model: str | None
    messages: tuple[ModelMessage, ...]


@dataclass(frozen=True, slots=True)
class ModelCallResponse:
    """Portable visible model output."""

    text: str


@dataclass(frozen=True, slots=True)
class ModelLifecycleContext(TransitionContext):
    """Stable provider-neutral facts associated with one model call."""

    framework: str
    agent_name: str | None = None
    invocation_id: str | None = None
    user_id: str | None = None
    session_id: str | None = None

    def __post_init__(self) -> None:
        if self.framework not in framework_names():
            raise ValueError(f"unsupported model lifecycle framework {self.framework!r}")


class _PhaseDecorator:
    """Preserve authored hook signatures while attaching lifecycle metadata."""

    def __init__(self, phase: str) -> None:
        """Bind a decorator to one validated lifecycle phase."""
        self._phase = phase

    @overload
    def __call__(self, function: _Hook, *, order: int = 0) -> _Hook: ...

    @overload
    def __call__(self, function: None = None, *, order: int = 0) -> Callable[[_Hook], _Hook]: ...

    def __call__(
        self, function: _Hook | None = None, *, order: int = 0
    ) -> _Hook | Callable[[_Hook], _Hook]:
        """Register the hook without erasing its arguments or return type."""
        decorator = _registration_decorator(self._phase, order=order)
        return decorator if function is None else decorator(function)


class _StorageDecorators:
    """Namespace storage roles while retaining distributed file discovery."""

    sessions = _PhaseDecorator("session_store")
    memory = _PhaseDecorator("memory_store")
    durability = _PhaseDecorator("durability_store")
    durability_codec = _PhaseDecorator("durability_codec")

    def assets(self, name: str, *, order: int = 0) -> Callable[[_Hook], _Hook]:
        """Declare one named asset authority assembled into the registry."""

        _validate_storage_name(name, kind="asset store")
        return _registration_decorator("asset_store", order=order, name=name)

    def custom(self, name: str, *, order: int = 0) -> Callable[[_Hook], _Hook]:
        """Declare lifecycle-owned application storage under an explicit name."""

        _validate_storage_name(name, kind="custom storage")
        return _registration_decorator("custom_store", order=order, name=name)


class _ToolDecorators:
    """Group portable tool interception under its first-class domain path."""

    before = _PhaseDecorator("before_tool")
    after = _PhaseDecorator("after_tool")
    on_error = _PhaseDecorator("on_tool_error")


class _ModelDecorators:
    """Group provider-neutral model hooks under one authoring namespace."""

    before = _PhaseDecorator("before_model")
    after = _PhaseDecorator("after_model")
    on_error = _PhaseDecorator("on_model_error")


class _AgentDecorators:
    """Name invocation hooks by their agent lifecycle responsibility."""

    before = _PhaseDecorator("before_invoke")
    after = _PhaseDecorator("after_invoke")
    on_event = _PhaseDecorator("on_event")
    on_error = _PhaseDecorator("on_error")


class _SessionDecorators:
    """Observe committed sessions without participating in persistence."""

    created = _PhaseDecorator("session_created")


class _FeedbackDecorators:
    """Configure response feedback independently of offline evaluation."""

    configure = _PhaseDecorator("feedback_configure")
    before = _PhaseDecorator("feedback_before")
    after = _PhaseDecorator("feedback_after")
    on_error = _PhaseDecorator("feedback_on_error")


class _HTTPDecorators:
    """Group server middleware hooks under the HTTP lifecycle boundary."""

    scope = _PhaseDecorator("http_scope")
    before = _PhaseDecorator("before_http")
    after = _PhaseDecorator("after_http")
    on_error = _PhaseDecorator("on_http_error")
    # Grants permissions to built-in invocation routes (/responses, live,
    # AG-UI, A2A), which cannot pass an Agent Runtime Principal themselves.
    agent_principal = _PhaseDecorator("http_agent_principal")


class _MCPDecorators:
    """Group managed remote-tool hooks separately from transport ownership."""

    before = _PhaseDecorator("before_mcp")
    after = _PhaseDecorator("after_mcp")
    on_error = _PhaseDecorator("on_mcp_error")


class _SkillDecorators:
    """Register named runtime catalogs independently of filesystem skills."""

    def source(self, name: str, *, order: int = 0) -> Callable[[_Hook], _Hook]:
        """Declare one named provider queried only during managed execution."""

        _validate_storage_name(name, kind="skill source", identifier="source")
        return _registration_decorator("skill_source", order=order, name=name)


_EVAL_CAPTURE_OPTIONS_ATTRIBUTE = "__harnest_eval_capture_options__"


@dataclass(frozen=True, slots=True)
class EvalCaptureOptions:
    """Authored capture settings; ``None`` defers to the environment, then defaults."""

    store: str
    sample_rate: float | None = None
    conversation_secret: bytes | None = field(default=None, repr=False)


def _validate_conversation_secret(secret: bytes | None) -> None:
    """Apply the same minimum key length to capture and assignment grouping."""
    if secret is not None and (not isinstance(secret, bytes) or len(secret) < 32):
        raise ValueError("conversation_secret requires at least 32 bytes")


class _EvalDecorators:
    """Production eval improvement hooks, valid only in ``lifecycle/evals_improvement.py``."""

    def capture(
        self, *, store: str, sample_rate: float | None = None, conversation_secret: bytes | None = None
    ) -> Callable[[_Hook], _Hook]:
        """Select finished invocations for structure-only or team-redacted capture.

        ``store`` names a ``@lifecycle.storage.custom`` provider implementing
        ``harnest.eval_capture.CaptureStore``. ``sample_rate`` additionally
        captures that fraction of invocations the rule rejects.
        Content is omitted unless ``@lifecycle.evals.redact`` is registered.
        That hook takes and returns one ``CaptureRecord``; any other return
        value drops the capture. Harnest does not detect personal data.
        """

        _validate_storage_name(store, kind="eval capture store")
        _validate_conversation_secret(conversation_secret)
        options = EvalCaptureOptions(store, _validated_sample_rate(sample_rate), conversation_secret)
        decorator = _registration_decorator("eval_capture", order=0, name=store)

        def decorate(function: _Hook) -> _Hook:
            """Attach options separately so registrations keep their public shape."""

            registered = decorator(function)
            setattr(registered, _EVAL_CAPTURE_OPTIONS_ATTRIBUTE, options)
            return registered

        return decorate

    def online(
        self, *, store: str, revision: str = "default", metrics: Sequence[Metric] = (),
        project: Projector | None = None, metadata_keys: Sequence[str] = (),
        max_calls_per_day: int = 0, concurrency: int = 2,
        queue_size: int = 128, timeout_seconds: float = 10,
        conversation_secret: bytes | None = None,
    ) -> Callable[[_Hook], _Hook]:
        """Select terminal responses for scoring or deferred customer evaluation.

        Set conversation_secret to group deferred turns by a keyed reference.
        Use the same key as capture to correlate assignments and retained turns.
        """
        from ._eval_online_types import OnlineOptions

        _validate_storage_name(store, kind="online evaluation store")
        _validate_conversation_secret(conversation_secret)
        if isinstance(metadata_keys, str):
            raise TypeError("metadata_keys requires a sequence of keys")
        options = OnlineOptions(
            revision, tuple(metrics), project, tuple(metadata_keys), max_calls_per_day,
            concurrency, queue_size, timeout_seconds, conversation_secret,
        )
        decorator = _registration_decorator("eval_online", order=0, name=store)

        def decorate(function: _Hook) -> _Hook:
            """Keep selection callable and retain immutable policy beside registration."""
            registered = decorator(function)
            setattr(registered, "__harnest_online_options__", options)
            return registered

        return decorate

    redact = _PhaseDecorator("eval_redact")


def eval_capture_options(function: Any) -> EvalCaptureOptions | None:
    """Return capture options attached by ``@lifecycle.evals.capture``."""

    value = getattr(function, _EVAL_CAPTURE_OPTIONS_ATTRIBUTE, None)
    return value if isinstance(value, EvalCaptureOptions) else None


def _validated_sample_rate(value: float | None) -> float | None:
    """Accept an omitted rate or a probability in the closed unit interval."""

    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise TypeError("eval capture sample_rate must be a number")
    if not 0 <= value <= 1:
        raise ValueError("eval capture sample_rate must be between 0 and 1")
    return float(value)


# Public lifecycle authoring is the module namespace itself. Keeping the
# decorator families here prevents ``harnest.lifecycle.lifecycle`` from becoming
# a second, import-style-dependent public surface.
coverage = lifecycle_coverage
storage = _StorageDecorators()
tool = _ToolDecorators()
model = _ModelDecorators()
agent = _AgentDecorators()
http = _HTTPDecorators()
session = _SessionDecorators()
mcp = _MCPDecorators()
skills = _SkillDecorators()
evals = _EvalDecorators()
feedback = _FeedbackDecorators()

credential_provider = _PhaseDecorator("credential_provider")
http_routes = _PhaseDecorator("http_routes")
output_policy = _PhaseDecorator("output_policy")
telemetry_exporter = _PhaseDecorator("telemetry_exporter")
resource = _PhaseDecorator("resource")
authenticate = _PhaseDecorator("authenticate")


FrameworkFilter = str | Sequence[str] | set[str] | frozenset[str] | None


@overload
def framework_extension(
    function: _Hook, *, order: int = 0, framework: FrameworkFilter = None
) -> _Hook: ...


@overload
def framework_extension(
    function: None = None, *, order: int = 0, framework: FrameworkFilter = None
) -> Callable[[_Hook], _Hook]: ...


def framework_extension(
    function: _Hook | None = None,
    *,
    order: int = 0,
    framework: FrameworkFilter = None,
) -> _Hook | Callable[[_Hook], _Hook]:
    """Register a factory for one framework-specific extension.

    The factory accepts either zero arguments or one
    :class:`FrameworkExtensionContext` argument and returns the selected
    framework's extension type (for example an ADK ``BasePlugin`` or a
    LangChain ``AgentMiddleware``). Pass ``framework`` as a framework name
    (``"adk"``) or collection of names (``["adk", "langgraph"]``) to scope when
    the factory runs.
    """

    selected_single, selected_tuple = _validate_framework_filter(framework)
    decorator = _registration_decorator(
        "framework_extension",
        order=order,
        framework=selected_single,
        frameworks=selected_tuple,
    )
    return decorator if function is None else decorator(function)


def _validate_single_framework_name(value: Any, known: tuple[str, ...]) -> str:
    """Validate one framework name entry against the registered framework list."""

    # Reject non-string entries before checking membership in known frameworks.
    if not isinstance(value, str):
        raise TypeError(
            "framework_extension framework must be a framework name, a collection of framework names, or None"
        )
    # Fail fast on typos at decoration time rather than silently skipping the factory later.
    if value not in known:
        choices = ", ".join(known)
        raise ValueError(
            f"unsupported framework_extension framework {value!r}; expected one of: {choices}"
        )
    return value


def _validate_framework_filter(
    framework: FrameworkFilter,
) -> tuple[str | None, tuple[str, ...] | None]:
    """Normalize an optional framework name or collection into (single_name, tuple_of_names)."""

    # Omitting framework preserves default behavior (apply to every agent framework).
    if framework is None:
        return None, None
    known = framework_names()
    # Accept a single framework string directly.
    if isinstance(framework, str):
        validated = _validate_single_framework_name(framework, known)
        return validated, (validated,)
    # Reject raw byte buffers and non-collection values explicitly.
    if isinstance(framework, (bytes, bytearray)) or not isinstance(
        framework, (Sequence, set, frozenset)
    ):
        raise TypeError(
            "framework_extension framework must be a framework name, a collection of framework names, or None"
        )
    validated_items = tuple(
        dict.fromkeys(
            _validate_single_framework_name(item, known) for item in framework
        )
    )
    # An empty list would silently disable the factory; reject it explicitly.
    if not validated_items:
        raise ValueError("framework_extension framework collection cannot be empty")
    single = validated_items[0] if len(validated_items) == 1 else None
    return single, validated_items


def _registration_decorator(
    phase: str,
    *,
    order: int,
    framework: str | None = None,
    name: str | None = None,
    frameworks: tuple[str, ...] | None = None,
) -> Callable[[_Hook], _Hook]:
    """Attach validated discovery metadata and preserve the original callable."""
    if phase not in _PHASES | _FACTORY_PHASES | _IMPROVEMENT_PHASES:
        raise ValueError(f"unsupported lifecycle phase {phase!r}")
    if not isinstance(order, int) or isinstance(order, bool):
        raise TypeError("lifecycle order must be an integer")

    def decorate(function: _Hook) -> _Hook:
        """Retain callable identity so signature discovery agrees with execution."""
        if not callable(function):
            raise TypeError("lifecycle decorators require a callable")
        if getattr(function, "__harnest_tool__", False):
            raise TypeError("tools cannot also be lifecycle extensions")
        existing = registrations_for(function)
        if existing and not _can_stack_storage(existing, phase):
            raise TypeError("a function may have only one lifecycle decorator")
        registration = LifecycleRegistration(phase, order, framework, name, frameworks)
        if registration in existing:
            raise TypeError("a storage role may be declared only once per factory")
        setattr(
            function,
            _REGISTRATION_ATTRIBUTE,
            existing + (registration,),
        )
        return function

    return decorate


def registration_for(function: Any) -> LifecycleRegistration | None:
    """Return decorator metadata without treating imported aliases as hooks."""

    registrations = registrations_for(function)
    return registrations[0] if registrations else None


def registrations_for(function: Any) -> tuple[LifecycleRegistration, ...]:
    """Return every role attached to a possibly shared storage factory."""

    value = getattr(function, _REGISTRATION_ATTRIBUTE, ())
    if isinstance(value, LifecycleRegistration):
        return (value,)
    if isinstance(value, tuple) and all(
        isinstance(item, LifecycleRegistration) for item in value
    ):
        return value
    return ()


def _can_stack_storage(
    existing: tuple[LifecycleRegistration, ...], phase: str
) -> bool:
    """Allow one factory to fulfil storage roles without enabling ambiguous hooks."""

    return phase in _STORAGE_PHASES and all(
        item.phase in _STORAGE_PHASES for item in existing
    )


def _validate_storage_name(
    name: str, *, kind: str, identifier: str = "storage"
) -> None:
    """Keep authored names portable across references and serialized artifacts."""

    if not isinstance(name, str) or not _STORAGE_NAME.fullmatch(name):
        raise ValueError(f"{kind} name must be a valid {identifier} identifier")


def _decorator_path_for_phase(phase: str) -> str:
    """Return the sole public decorator path for an internal lifecycle phase."""

    return _DECORATOR_PATHS.get(phase, phase)


__all__ = [
    "CoverageLevel", "LifecycleCoverage", "lifecycle_coverage", "TransitionContext",
    "DROP_EVENT",
    "EvalCaptureOptions",
    "Finish",
    "FrameworkExtensionContext",
    "LifecycleContext",
    "LifecycleListener",
    "LifecycleRegistration",
    "ModelCallRequest",
    "ModelCallResponse",
    "ModelLifecycleContext",
    "ModelMessage",
    "Next",
    "agent",
    "authenticate",
    "coverage",
    "credential_provider",
    "eval_capture_options",
    "evals",
    "feedback",
    "http",
    "session",
    "http_routes",
    "mcp",
    "framework_extension",
    "model",
    "output_policy",
    "registrations_for",
    "resource",
    "skills",
    "storage",
    "telemetry_exporter",
    "tool",
]
