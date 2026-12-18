"""Lazy, framework-aware model connectors for Harnest agents."""

from __future__ import annotations

from abc import ABC, abstractmethod
from collections.abc import Awaitable, Callable, Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field, replace
import inspect
import os
from typing import Any, TypeAlias
from urllib.parse import urlsplit

from .model_lifecycle import (
    LifecycleValue,
    LiteLLMContext,
    LiteLLMLifecycle,
    _apply_request_transformers,
    _prompt_cache_transformers,
)
from .model_hooks import ModelLifecycleError
from .lifecycle import ModelCallRequest, ModelCallResponse, ModelLifecycleContext, ModelMessage

# A model string, a ModelConnector, or a framework-specific model object. Native
# objects are validated by the framework adapter that lowers the agent.
ModelInput: TypeAlias = Any
_UNSET: Any = object()
_MODEL_OVERRIDE: ContextVar[Any] = ContextVar("harnest_model_override", default=_UNSET)
_DEFERRED_PLACEHOLDER_MODEL = "openai/deferred"
_DEFERRED_PLACEHOLDER_API_KEY = "unused"
_MAX_DEFERRED_DEPTH = 16
_CALL_OWNED_REQUEST_KEYS = frozenset(
    {"messages", "tools", "tool_choice", "response_format", "stream", "client", "llm_client"}
)
_MERGED_HEADER_KEYS = frozenset({"extra_headers", "headers"})


def _is_compiling() -> bool:
    """Read the compile-time context from the leaf state module without importing bundle."""

    from ._compile_state import is_compiling

    return is_compiling()


def _active_model_override() -> Any:
    """Return the active test model override or the internal unset sentinel."""

    return _MODEL_OVERRIDE.get()


@contextmanager
def _override_model_scope(model: Any) -> Iterator[None]:
    """Temporarily replace lowered models in the current task or thread scope."""

    token = _MODEL_OVERRIDE.set(model)
    try:
        yield
    finally:
        _MODEL_OVERRIDE.reset(token)


def _missing_openai_environment(
    model: str | None,
    default_model: str | None,
    completion_args: Mapping[str, Any],
) -> bool:
    """Report whether OPENAI_MODEL or OPENAI_BASE_URL is unset or blank."""

    configured_model = (
        model if model is not None else os.getenv("OPENAI_MODEL", default_model or "")
    )
    # Treat absent or blank model IDs as missing while letting non-str mistakes fail validation.
    if isinstance(configured_model, str) and not configured_model.strip():
        return True
    endpoint = completion_args.get("api_base", os.getenv("OPENAI_BASE_URL", ""))
    # Treat absent or blank endpoints as missing while letting malformed URLs fail validation.
    return isinstance(endpoint, str) and not endpoint.strip()


def _validate_litellm_static_options(
    thinking: bool | None,
    lifecycle: LiteLLMLifecycle | None,
    prompt_cache: bool,
    completion_args: Mapping[str, Any],
) -> None:
    """Validate static LiteLLM options even when compile-time env deferral skips env reads."""

    _validate_lifecycle(lifecycle, completion_args)
    # Enforce strict boolean prompt_cache during offline compile as well as runtime.
    if not isinstance(prompt_cache, bool):
        raise TypeError("model prompt_cache must be a boolean")
    _with_thinking_mode(completion_args, thinking)


def _openai_model_name_from_environment(
    default_model: str | None = None, *, model: str | None = None,
) -> str:
    """Resolve Harnest's canonical OpenAI-compatible model environment."""

    configured = model if model is not None else os.getenv("OPENAI_MODEL", default_model or "")
    if not isinstance(configured, str):
        raise TypeError("OpenAI-compatible model ID must be text")
    configured = configured.strip()
    if not configured:
        raise ValueError("OPENAI_MODEL is required; choose a model served by your endpoint")
    # A slash can belong to the server's model ID, not a LiteLLM provider.
    return _litellm_model_name(
        configured if configured.startswith("openai/") else f"openai/{configured}"
    )


def _openai_environment_arguments(arguments: Mapping[str, Any]) -> dict[str, Any]:
    """Capture explicit endpoint and credentials without a provider fallback."""

    resolved = dict(arguments)
    endpoint = resolved.get("api_base", os.getenv("OPENAI_BASE_URL", ""))
    if not isinstance(endpoint, str) or not endpoint.strip():
        raise ValueError("OPENAI_BASE_URL is required; set your OpenAI-compatible API URL")
    endpoint = endpoint.strip()
    parsed = urlsplit(endpoint)
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        raise ValueError("OPENAI_BASE_URL must be an absolute HTTP(S) URL")
    resolved["api_base"] = endpoint
    # Capture settings now so agent, judge and simulator retain the same
    # authority even if the process environment changes after compilation.
    # Compatible servers without authentication still need an SDK key value.
    resolved["api_key"] = resolved.get("api_key", os.getenv("OPENAI_API_KEY")) or "not-required"
    return resolved


class ModelConnector(ABC):
    """A lazily constructed model that each framework adapter can build.

    Connectors keep optional model-provider imports out of config discovery and
    agent validation. Plain model strings and already-built framework-specific
    model objects do not need a connector.
    """

    @abstractmethod
    def build(self) -> Any:
        """Build the model for the framework selected by Harnest."""


def _with_thinking_mode(
    completion_args: Mapping[str, Any], thinking: bool | None
) -> dict[str, Any]:
    """Translate Harnest's binary mode to LiteLLM's portable reasoning option."""

    arguments = dict(completion_args)
    if thinking is None:
        return arguments
    if not isinstance(thinking, bool):
        raise TypeError("model thinking must be a boolean or None")
    if "reasoning_effort" in arguments:
        raise ValueError("thinking and reasoning_effort cannot be used together")
    # Exact support depends on the endpoint; callers can pass reasoning_effort
    # directly when their provider requires a particular level.
    arguments["reasoning_effort"] = "medium" if thinking else "none"
    return arguments


def _litellm_model_name(model: str) -> str:
    if not isinstance(model, str) or not model.strip():
        raise ValueError("LiteLLM provider-qualified model name is required")
    qualified = model.strip()
    provider, separator, provider_model = qualified.partition("/")
    if not separator or not provider.strip() or not provider_model.strip():
        raise ValueError("LiteLLM model must be provider-qualified as 'provider/model'")
    if any(character.isspace() for character in qualified):
        raise ValueError("LiteLLM provider-qualified model cannot contain whitespace")
    return qualified


def _manages_litellm_transport(completion_args: Mapping[str, Any]) -> bool:
    """Report whether Harnest may wrap the adapter's LiteLLM client.

    An explicitly authored ``client`` or ``llm_client`` already owns the
    transport, so the default prompt-cache wrapper must leave it untouched.
    """

    return not any(key in completion_args for key in ("client", "llm_client"))


def _validate_lifecycle(
    lifecycle: LiteLLMLifecycle | None, completion_args: Mapping[str, Any]
) -> None:
    if lifecycle is not None and not isinstance(lifecycle, LiteLLMLifecycle):
        raise TypeError("LiteLLM lifecycle must be a LiteLLMLifecycle")
    if lifecycle is not None and "client" in completion_args:
        raise ValueError("LiteLLM client and lifecycle cannot be configured together")


@dataclass(frozen=True, slots=True, init=False)
class LiteLLMModel(ModelConnector):
    """A provider-neutral model routed through a framework LiteLLM adapter.

    ``model`` must use LiteLLM's explicit ``provider/model`` form. All keyword
    arguments reach the underlying LiteLLM completion call, including provider
    settings such as ``api_base``, ``api_key``, and generation options.
    ``thinking`` selects a portable on/off mode; omit it to use the provider
    default or pass ``reasoning_effort`` directly for provider-specific levels.
    ``prompt_cache`` enables provider prompt-cache breakpoints where the
    provider requires them; it defaults to ``True`` and never changes OpenAI or
    Gemini requests.
    """

    model: str
    completion_args: Mapping[str, Any] = field(repr=False)
    lifecycle: LiteLLMLifecycle | None = field(default=None, repr=False)
    prompt_cache: bool = field(default=True, repr=False)

    def __init__(
        self,
        model: str,
        *,
        thinking: bool | None = None,
        lifecycle: LiteLLMLifecycle | None = None,
        prompt_cache: bool = True,
        **completion_args: Any,
    ) -> None:
        qualified = _litellm_model_name(model)
        _validate_lifecycle(lifecycle, completion_args)
        if not isinstance(prompt_cache, bool):
            raise TypeError("model prompt_cache must be a boolean")
        object.__setattr__(self, "model", qualified)
        object.__setattr__(self, "lifecycle", lifecycle)
        object.__setattr__(self, "prompt_cache", prompt_cache)
        object.__setattr__(
            self,
            "completion_args",
            _with_thinking_mode(completion_args, thinking),
        )

    @classmethod
    def from_openai_environment(
        cls,
        *,
        model: str | None = None,
        default_model: str | None = None,
        thinking: bool | None = None,
        lifecycle: LiteLLMLifecycle | None = None,
        prompt_cache: bool = True,
        defer_on_compile: bool = False,
        **completion_args: Any,
    ) -> "LiteLLMModel":
        """Use an explicitly configured OpenAI-compatible API, not a default vendor.

        Explicit model overrides OPENAI_MODEL while default_model is a fallback.
        OPENAI_BASE_URL is required and OPENAI_API_KEY is optional.
        This reads the process environment without loading dotenv. Explicit
        completion arguments override environment values. Model IDs may contain
        slashes; the optional ``openai/`` prefix selects the wire protocol only.
        Set ``defer_on_compile=True`` to emit a fail-closed placeholder during
        offline compilation when ``OPENAI_MODEL`` or ``OPENAI_BASE_URL`` is unset.
        """

        # Require an explicit boolean so arbitrary truthy values cannot relax env checks.
        if not isinstance(defer_on_compile, bool):
            raise TypeError("defer_on_compile must be a boolean")
        # Defer missing OpenAI-compatible env vars only when explicitly opted in during compile.
        if (
            defer_on_compile
            and _is_compiling()
            and _missing_openai_environment(model, default_model, completion_args)
        ):
            _validate_litellm_static_options(thinking, lifecycle, prompt_cache, completion_args)
            return cls(
                _DEFERRED_PLACEHOLDER_MODEL,
                api_key=_DEFERRED_PLACEHOLDER_API_KEY,
                lifecycle=_FailClosedCompileLifecycle(),
                prompt_cache=False,
            )
        return cls(
            _openai_model_name_from_environment(default_model, model=model),
            thinking=thinking,
            lifecycle=lifecycle,
            prompt_cache=prompt_cache,
            **_openai_environment_arguments(completion_args),
        )

    def build(self) -> Any:
        """Build for Harnest's selected framework without contacting the provider."""

        from .frameworks.context import current_framework

        return current_framework().build_litellm_model(self)


class _FailClosedCompileLifecycle(LiteLLMLifecycle):
    """Reject inference on compile-time placeholder models before any transport is created."""

    def create_transport(self, context: LiteLLMContext) -> LifecycleValue:
        """Fail synchronously so compile-only placeholders never touch providers or ambient env."""

        raise RuntimeError(
            "compile-time placeholder model cannot execute inference; configure a runtime model"
        )


@dataclass(frozen=True, slots=True)
class _ResolvedLazyModel:
    """Normalized LiteLLM target resolved once by a lazy DeferredModel factory."""

    model: str
    completion_args: Mapping[str, Any]
    lifecycle: LiteLLMLifecycle | None
    explicit_client: Any | None
    transformers: tuple[Callable[[dict[str, Any]], Any], ...]


def _flatten_completion_args(completion_args: Mapping[str, Any]) -> dict[str, Any]:
    """Flatten optional nested model_kwargs while preserving top-level option precedence."""

    arguments = dict(completion_args)
    nested = arguments.pop("model_kwargs", None)
    # Return top-level arguments directly when no nested model_kwargs mapping was supplied.
    if nested is None:
        return arguments
    # Reject non-mapping model_kwargs before merging into LiteLLM request kwargs.
    if not isinstance(nested, Mapping):
        raise TypeError("model_kwargs must be a mapping")
    return {**dict(nested), **arguments}


def _resolved_from_litellm(connector: LiteLLMModel) -> _ResolvedLazyModel:
    """Capture model ID, completion options, client, lifecycle, and transformers."""

    flattened = _flatten_completion_args(connector.completion_args)
    # Promote an explicit client into create_transport so lifecycle transport guards allow it.
    explicit_client = flattened.pop("client", None)
    transformers = (
        _prompt_cache_transformers(connector.model, connector.prompt_cache)
        if _manages_litellm_transport(connector.completion_args)
        else ()
    )
    return _ResolvedLazyModel(
        model=connector.model,
        completion_args=flattened,
        lifecycle=connector.lifecycle,
        explicit_client=explicit_client,
        transformers=transformers,
    )


def _unwrap_lazy_target(factory: Callable[[], Any]) -> _ResolvedLazyModel:
    """Invoke a lazy model factory and normalize its LiteLLM target configuration."""

    current: Any = factory()
    depth = 0
    # Unwrap nested DeferredModel wrappers while bounding recursion against cycles.
    while isinstance(current, DeferredModel):
        depth += 1
        if depth > _MAX_DEFERRED_DEPTH:
            raise RuntimeError("DeferredModel factory recursion exceeded maximum depth")
        current = current.factory()
    # Preserve full model settings, custom lifecycle, and prompt cache for LiteLLMModel results.
    if isinstance(current, LiteLLMModel):
        return _resolved_from_litellm(current)
    # Accept plain provider-qualified LiteLLM model names when no extra kwargs are needed.
    if isinstance(current, str):
        model_name = _litellm_model_name(current)
        return _ResolvedLazyModel(
            model=model_name,
            completion_args={},
            lifecycle=None,
            explicit_client=None,
            transformers=_prompt_cache_transformers(model_name, True),
        )
    raise TypeError(
        "DeferredModel(..., lazy=True) factory must return a LiteLLMModel or model name "
        f"string; got {type(current).__name__}"
    )


def _merge_lazy_option(request: dict[str, Any], key: str, value: Any) -> None:
    """Merge one resolved LiteLLM option without clobbering call-owned request fields."""

    # Keep per-call conversation payload, streaming mode, and managed transport intact.
    if key in _CALL_OWNED_REQUEST_KEYS:
        return
    # Merge header mappings so model defaults combine with per-call HTTP headers.
    if key in _MERGED_HEADER_KEYS and isinstance(value, Mapping):
        existing = request.get(key)
        request[key] = (
            {**dict(value), **dict(existing)}
            if isinstance(existing, Mapping)
            else dict(value)
        )
        return
    # Fill absent options and None adapter defaults without overwriting explicit per-call values.
    if key not in request or request[key] is None:
        request[key] = value


def _apply_lazy_completion_args(
    request: dict[str, Any],
    resolved: _ResolvedLazyModel,
    placeholder: str,
) -> dict[str, Any]:
    """Replace placeholder fields with resolved model settings and apply transformers."""

    updated = dict(request)
    # Replace the synthetic placeholder model ID while respecting explicit per-call overrides.
    if "model" not in updated or updated.get("model") == placeholder:
        updated["model"] = resolved.model
    # Strip the synthetic placeholder API key so resolved credentials take effect cleanly.
    if updated.get("api_key") == _DEFERRED_PLACEHOLDER_API_KEY:
        updated.pop("api_key", None)
    for key, value in resolved.completion_args.items():
        _merge_lazy_option(updated, key, value)
    return _apply_request_transformers(updated, resolved.transformers)


class _LazyFactoryLifecycle(LiteLLMLifecycle):
    """Defer DeferredModel factory execution until first inference and delegate its lifecycle."""

    def __init__(self, factory: Callable[[], Any], *, placeholder: str) -> None:
        """Record the deferred factory and placeholder without invoking the factory yet."""

        self._factory = factory
        self._placeholder = placeholder
        self._resolved: _ResolvedLazyModel | None = None
        self._inner_context: LiteLLMContext | None = None

    def create_transport(self, context: LiteLLMContext) -> LifecycleValue:
        """Resolve the factory on first call and delegate inner transport initialization."""

        resolved = self._resolved
        # Cache a valid factory result once; failures leave _resolved unset to fail closed.
        if resolved is None:
            resolved = _unwrap_lazy_target(self._factory)
            self._resolved = resolved
        inner_context = LiteLLMContext(model=resolved.model, framework=context.framework)
        self._inner_context = inner_context
        # Return any explicit client option directly when the resolved model has no lifecycle.
        if resolved.lifecycle is None:
            self._inner_context = replace(inner_context, transport=resolved.explicit_client)
            return resolved.explicit_client
        result = resolved.lifecycle.create_transport(inner_context)
        # Preserve async hooks as awaitables so sync/async contract checks stay accurate.
        if inspect.isawaitable(result):
            return self._await_transport(result, inner_context)
        self._inner_context = replace(inner_context, transport=result)
        return result

    async def _await_transport(
        self, pending: Awaitable[Any], inner_context: LiteLLMContext
    ) -> Any:
        """Await an async inner create_transport hook and store the resolved transport handle."""

        transport = await pending
        self._inner_context = replace(inner_context, transport=transport)
        return transport

    def before_request(
        self, request: dict[str, Any], context: LiteLLMContext
    ) -> LifecycleValue:
        """Apply resolved model options and delegate before_request to any inner lifecycle."""

        resolved = self._require_resolved()
        prepared = _apply_lazy_completion_args(request, resolved, self._placeholder)
        # Return the rewritten request directly when no inner lifecycle hook exists.
        if resolved.lifecycle is None:
            return prepared
        result = resolved.lifecycle.before_request(
            prepared, self._context_for(context, resolved)
        )
        # Keep async hooks awaitable while preserving None-means-keep-prepared semantics.
        if inspect.isawaitable(result):
            return self._await_before_request(result, prepared)
        return prepared if result is None else result

    async def _await_before_request(
        self, pending: Awaitable[Any], prepared: dict[str, Any]
    ) -> Any:
        """Await an async inner before_request hook without discarding in-place edits."""

        replacement = await pending
        return prepared if replacement is None else replacement

    def after_response(self, response: Any, context: LiteLLMContext) -> LifecycleValue:
        """Delegate post-response handling to the resolved inner lifecycle when present."""

        resolved = self._resolved
        # Return responses unchanged when no inner lifecycle was resolved.
        if resolved is None or resolved.lifecycle is None:
            return response
        return resolved.lifecycle.after_response(
            response, self._context_for(context, resolved)
        )

    def on_error(self, error: BaseException, context: LiteLLMContext) -> LifecycleValue:
        """Forward errors to the inner lifecycle only after factory resolution succeeded."""

        resolved = self._resolved
        # Never trigger factory evaluation while observing a factory or pre-init failure.
        if resolved is None or resolved.lifecycle is None:
            return None
        return resolved.lifecycle.on_error(error, self._context_for(context, resolved))

    def close(self, context: LiteLLMContext) -> LifecycleValue:
        """Close the inner lifecycle only if inference actually triggered factory resolution."""

        resolved = self._resolved
        # App startup and shutdown without inference must never invoke the deferred factory.
        if resolved is None or resolved.lifecycle is None:
            return None
        return resolved.lifecycle.close(self._context_for(context, resolved))

    def _require_resolved(self) -> _ResolvedLazyModel:
        """Return the resolved target or fail loudly if called before transport init."""

        if self._resolved is None:
            raise RuntimeError("lazy model factory was not initialized before request")
        return self._resolved

    def _context_for(
        self, context: LiteLLMContext, resolved: _ResolvedLazyModel
    ) -> LiteLLMContext:
        """Return the inner LiteLLMContext bound to the resolved model name and transport."""

        # Prefer the context captured during create_transport so model and transport match.
        if self._inner_context is not None:
            return self._inner_context
        return LiteLLMContext(
            model=resolved.model,
            framework=context.framework,
            transport=context.transport,
        )


@dataclass(frozen=True, slots=True, init=False)
class DeferredModel(ModelConnector):
    """Model connector that defers factory execution across offline compilation.

    During ``harnest compile`` / ``compile_artifact``, ``build()`` returns a
    fail-closed placeholder without calling ``factory`` or reading runtime
    credentials. At runtime, ``build()`` invokes ``factory()`` eagerly when
    ``lazy=False`` or defers ``factory()`` until the first inference call when
    ``lazy=True``.
    """

    factory: Callable[[], Any] = field(repr=False)
    placeholder: str = _DEFERRED_PLACEHOLDER_MODEL
    lazy: bool = False

    def __init__(
        self,
        factory: Callable[[], Any],
        *,
        placeholder: str = _DEFERRED_PLACEHOLDER_MODEL,
        lazy: bool = False,
    ) -> None:
        """Validate the deferred factory, placeholder model name, and lazy flag."""

        # Reject non-callables immediately so authoring mistakes surface at definition time.
        if not callable(factory):
            raise TypeError("DeferredModel factory must be callable")
        # Require an explicit boolean so truthy values cannot silently alter startup behavior.
        if not isinstance(lazy, bool):
            raise TypeError("DeferredModel lazy must be a boolean")
        qualified = _litellm_model_name(placeholder)
        object.__setattr__(self, "factory", factory)
        object.__setattr__(self, "placeholder", qualified)
        object.__setattr__(self, "lazy", lazy)

    def build(self) -> Any:
        """Return a fail-closed compile placeholder or build the runtime model."""

        # Never invoke user factories or read runtime credentials during offline compile.
        if _is_compiling():
            return LiteLLMModel(
                model=self.placeholder,
                api_key=_DEFERRED_PLACEHOLDER_API_KEY,
                lifecycle=_FailClosedCompileLifecycle(),
                prompt_cache=False,
            ).build()
        # Keep app startup credential-free when lazy=True; resolve on first inference call.
        if self.lazy:
            return LiteLLMModel(
                model=self.placeholder,
                api_key=_DEFERRED_PLACEHOLDER_API_KEY,
                lifecycle=_LazyFactoryLifecycle(self.factory, placeholder=self.placeholder),
                prompt_cache=False,
            ).build()
        # Resolve eager runtime factories through resolve_model so connectors and native
        # framework models returned by factory() work consistently.
        return resolve_model(self.factory())


def _build_override_model(override: Any) -> Any:
    """Build an active model override without recursively re-entering the override hook."""

    # Plain strings and native framework models pass straight through untouched.
    if not isinstance(override, ModelConnector):
        return override
    # Temporarily clear _MODEL_OVERRIDE while building a connector override so nested
    # resolve_model calls (for example inside DeferredModel.build) do not recurse.
    token = _MODEL_OVERRIDE.set(_UNSET)
    try:
        return override.build()
    finally:
        _MODEL_OVERRIDE.reset(token)


def resolve_model(model: ModelInput) -> Any:
    """Build connectors in Harnest's current scope; pass framework objects through."""

    override = _MODEL_OVERRIDE.get()
    # Short-circuit with an active test override before calling authored connectors so
    # smoke tests can bypass runtime credentials or deferred factories cleanly.
    if override is not _UNSET:
        return _build_override_model(override)
    return model.build() if isinstance(model, ModelConnector) else model


__all__ = [
    "DeferredModel",
    "ModelLifecycleError", "ModelCallRequest", "ModelCallResponse", "ModelLifecycleContext", "ModelMessage",
    "LiteLLMContext",
    "LiteLLMLifecycle",
    "LiteLLMModel",
    "ModelConnector",
    "resolve_model",
]
