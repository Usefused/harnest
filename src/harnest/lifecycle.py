"""Decorator-driven application lifecycle hooks.

Filesystem placement makes an extension module discoverable; these decorators
are the explicit opt-in that makes a listener executable by Harnest.
"""

from __future__ import annotations

from dataclasses import dataclass, field, replace
from pathlib import Path
import re
from types import MappingProxyType
from typing import Any, Callable, Mapping, MutableMapping, Sequence, TypeVar, overload

from .frameworks.registry import framework_names
from .lifecycle_transition import Finish, Next, TransitionContext
from .lifecycle_coverage import CoverageLevel, LifecycleCoverage, lifecycle_coverage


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
        "before_create_session",
        "before_list_sessions",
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
_ONLINE_EVAL_ATTRIBUTE = "__harnest_online_eval__"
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
    "before_create_session": "session.before_create",
    "before_list_sessions": "session.before_list",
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

    model: Any
    messages: tuple[ModelMessage, ...]
    tools: tuple[str, ...] | None = None
    system_directives: tuple[str, ...] = ()

    def __post_init__(self) -> None:
        """Reject blank text model names while allowing connectors, native models, or None."""
        # Reject empty or whitespace-only string overrides early before adapter dispatch.
        if isinstance(self.model, str) and not self.model.strip():
            raise ValueError("model must be a non-empty string when specified as text")

    def with_model(self, model: Any) -> ModelCallRequest:
        """Return a new request targeting a replacement model name, connector, or native object."""
        return replace(self, model=model)

    def hide_tools(self, *names: str) -> ModelCallRequest:
        """Return a new request with the named tools removed from the visible tool list."""
        validated = tuple(
            _validate_non_empty_text(name, label="tool name") for name in names
        )
        # Preserve unspecified tool inventories when a request was constructed without tool names.
        if self.tools is None:
            return self
        hidden = frozenset(validated)
        return replace(
            self,
            tools=tuple(tool for tool in self.tools if tool not in hidden),
        )

    def allow_tools(self, *names: str) -> ModelCallRequest:
        """Return a new request keeping only the named tools in their original visible order."""
        validated = tuple(
            _validate_non_empty_text(name, label="tool name") for name in names
        )
        # When no tool list was populated yet, preserve unique requested tool names in order.
        if self.tools is None:
            return replace(self, tools=tuple(dict.fromkeys(validated)))
        allowed = frozenset(validated)
        return replace(
            self,
            tools=tuple(tool for tool in self.tools if tool in allowed),
        )

    def append_directive(self, directive: str) -> ModelCallRequest:
        """Return a new request with one non-empty per-call system directive appended."""
        validated = _validate_non_empty_text(directive, label="system directive")
        return replace(
            self,
            system_directives=(*self.system_directives, validated),
        )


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
    metadata: Mapping[str, Any] = field(default_factory=lambda: MappingProxyType({}))
    state: Mapping[str, Any] = field(default_factory=lambda: MappingProxyType({}))
    server_state: Mapping[str, Any] = field(default_factory=lambda: MappingProxyType({}))

    def __post_init__(self) -> None:
        """Validate framework identity and freeze mapping views against listener mutation."""
        # Reject unknown framework identifiers before callbacks can inspect context.
        if self.framework not in framework_names():
            raise ValueError(f"unsupported model lifecycle framework {self.framework!r}")
        object.__setattr__(
            self, "metadata", _freeze_mapping(self.metadata, name="metadata")
        )
        object.__setattr__(self, "state", _freeze_mapping(self.state, name="state"))
        object.__setattr__(
            self,
            "server_state",
            _freeze_mapping(self.server_state, name="server_state"),
        )

    @property
    def claims(self) -> Mapping[str, Any]:
        """Return verified authentication claims without ever exposing credentials."""
        from .runtime_auth import _active_authenticated_principal

        principal = _active_authenticated_principal()
        # Unauthenticated calls see an empty immutable claims mapping.
        if principal is None:
            return MappingProxyType({})
        # Fail closed if the ambient authenticated principal does not match this invocation.
        if self.user_id is not None and principal.user_id != self.user_id:
            from .model_hooks import ModelLifecycleError

            raise ModelLifecycleError(
                "authenticated principal does not match invocation identity"
            )
        return principal.claims


@dataclass(frozen=True, slots=True)
class SessionPolicyContext(TransitionContext):
    """Portable policy context passed to session creation and listing hooks."""

    framework: str
    agent_name: str
    user_id: str

    def __post_init__(self) -> None:
        """Validate framework and non-empty identity fields before hooks run."""
        # Reject unknown framework identifiers before callbacks inspect policy context.
        if self.framework not in framework_names():
            raise ValueError(f"unsupported lifecycle framework {self.framework!r}")
        # Require non-empty agent and user identities for tenant-scoped session policies.
        for name in ("agent_name", "user_id"):
            value = getattr(self, name)
            if not isinstance(value, str) or not value.strip():
                raise ValueError(f"{name} must be a non-empty string")

    @property
    def claims(self) -> Mapping[str, Any]:
        """Return verified authentication claims without ever exposing credentials."""
        from .runtime_auth import _active_authenticated_principal

        principal = _active_authenticated_principal()
        # Unauthenticated calls observe an empty read-only claims mapping.
        if principal is None:
            return MappingProxyType({})
        # Fail closed if the ambient authenticated principal does not match this user.
        if principal.user_id != self.user_id:
            raise RuntimeError(
                "authenticated principal does not match session policy identity"
            )
        return principal.claims


@dataclass(frozen=True, slots=True)
class SessionCreateRequest:
    """Policy-transformable parameters for creating one tenant-scoped session."""

    session_id: str
    user_id: str
    state: Mapping[str, Any] = field(default_factory=lambda: MappingProxyType({}))
    server_state: Mapping[str, Any] = field(
        default_factory=lambda: MappingProxyType({})
    )
    ttl_seconds: float | None = None
    hidden: bool = False

    def __post_init__(self) -> None:
        """Validate identity, visibility, TTL, and freeze mapping fields."""
        # Require non-empty session and user identifiers across all policy transforms.
        for name in ("session_id", "user_id"):
            value = getattr(self, name)
            if not isinstance(value, str) or not value.strip():
                raise ValueError(f"{name} must be a non-empty string")
        # Reject non-boolean visibility flags before persistence.
        if not isinstance(self.hidden, bool):
            raise TypeError("hidden must be a boolean")
        # Validate optional idle TTL as a positive finite duration.
        if self.ttl_seconds is not None:
            from .session import _validate_ttl_seconds

            object.__setattr__(
                self,
                "ttl_seconds",
                _validate_ttl_seconds(self.ttl_seconds, name="ttl_seconds"),
            )
        object.__setattr__(self, "state", _freeze_mapping(self.state, name="state"))
        object.__setattr__(
            self,
            "server_state",
            _freeze_mapping(self.server_state, name="server_state"),
        )


@dataclass(frozen=True, slots=True)
class SessionListQuery:
    """Policy-transformable parameters for listing one user's sessions."""

    user_id: str
    after: str | None = None
    limit: int | None = None
    include_hidden: bool = False

    def __post_init__(self) -> None:
        """Validate tenant identity, keyset bounds, and visibility flag."""
        # Require a non-empty user_id so listing stays strictly tenant-scoped.
        if not isinstance(self.user_id, str) or not self.user_id.strip():
            raise ValueError("user_id must be a non-empty string")
        # Reject non-boolean visibility flags before querying the datastore.
        if not isinstance(self.include_hidden, bool):
            raise TypeError("include_hidden must be a boolean")
        from .session import _require_list_options

        _require_list_options(self.after, self.limit)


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
    """Govern session creation, listing policy, and post-commit observation."""

    before_create = _PhaseDecorator("before_create_session")
    before_list = _PhaseDecorator("before_list_sessions")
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


def _freeze_mapping(value: Any, *, name: str) -> Mapping[str, Any]:
    """Validate and copy a mapping into a read-only proxy so hooks cannot mutate shared state."""
    # Reject non-mapping payloads explicitly so listeners always receive a mapping interface.
    if not isinstance(value, Mapping):
        raise TypeError(f"{name} must be a mapping")
    return MappingProxyType(dict(value))


def _validate_non_empty_text(value: Any, *, label: str) -> str:
    """Validate that one builder helper argument is a non-empty, non-whitespace string."""
    # Reject non-string inputs with TypeError before checking string content.
    if not isinstance(value, str):
        raise TypeError(f"{label} must be a non-empty string")
    # Reject blank strings that would introduce empty tool names or no-op directives.
    if not value.strip():
        raise ValueError(f"{label} must be a non-empty string")
    return value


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
    if phase not in _PHASES | _FACTORY_PHASES:
        raise ValueError(f"unsupported lifecycle phase {phase!r}")
    if not isinstance(order, int) or isinstance(order, bool):
        raise TypeError("lifecycle order must be an integer")

    def decorate(function: _Hook) -> _Hook:
        """Retain callable identity so signature discovery agrees with execution."""
        if not callable(function):
            raise TypeError("lifecycle decorators require a callable")
        if getattr(function, "__harnest_tool__", False):
            raise TypeError("tools cannot also be lifecycle extensions")
        if getattr(function, _ONLINE_EVAL_ATTRIBUTE, None) is not None:
            raise TypeError("online evaluation decorators cannot be stacked")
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
    "SessionCreateRequest",
    "SessionListQuery",
    "SessionPolicyContext",
    "agent",
    "authenticate",
    "coverage",
    "credential_provider",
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
