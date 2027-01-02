"""Typed runtime provider registrars attached to lifecycle.* in harnest.sdk."""

from __future__ import annotations

import base64
from collections.abc import Callable, Mapping
import inspect
from typing import Any

from . import Credential, UnitContext

_Route = tuple[str, Callable[[dict[str, Any]], Any], Callable[[Any, dict[str, Any]], Any] | None, bool]


def _encode_base64_wire(value: Any) -> str:
    """Normalize raw bytes or base64 strings into the base64 string expected by the Go bridge."""
    # Accept raw bytes payloads so callers do not manually base64-encode binary blobs.
    if isinstance(value, (bytes, bytearray, memoryview)):
        return base64.b64encode(bytes(value)).decode("ascii")
    # Pass through already-encoded base64 strings unchanged.
    if isinstance(value, str):
        return value
    raise TypeError("expected a base64 str or bytes")


def _void(method: str, *, zero_input: bool = False) -> _Route:
    """Build a route for an error/side-effect-only operation returning None."""
    return (method, lambda _d: None, lambda _o, _d: None, zero_input)


def _wrap(method: str, key: str, *, default_out: Any = None, empty_fallback: Any = None) -> _Route:
    """Build a route that wraps a hook's return value under a single wire envelope key."""
    fb = {} if empty_fallback is None else empty_fallback
    return (method, lambda _d: dict(fb) if isinstance(fb, dict) else fb, lambda o, _d: {key: default_out if o is None else o}, False)


def _found(method: str) -> _Route:
    """Build a route for a found-flag lookup defaulting to {'found': False}."""
    return (method, lambda _d: {"found": False}, lambda o, _d: {"found": False} if o is None else o, False)


def _pass(method: str) -> _Route:
    """Build a pass-through transform route where None preserves the original payload."""
    return (method, lambda d: d, lambda o, d: d if o is None else o, False)


def _direct(method: str, fallback: Any = None, *, zero_input: bool = False) -> _Route:
    """Build a route forwarding the hook's return value directly without envelope wrapping."""
    return (method, lambda _d: dict(fallback) if isinstance(fallback, dict) else fallback, None, zero_input)


_MODEL_LIFECYCLE_ROUTES: dict[str, _Route] = {
    "model.before": _pass("before"),
    "model.after": _pass("after"),
    "model.error": _void("on_error", zero_input=True),
    "model.close": _void("close", zero_input=True),
}
_SESSION_ROUTES: dict[str, _Route] = {
    "store.session.get": _wrap("get", "session"),
    "store.session.put": _void("put"),
    "store.session.list": _wrap("list", "sessions", default_out=[]),
    "store.session.delete": _void("delete"),
    "store.session.get_journal": _found("get_journal"),
    "store.session.put_journal": _void("put_journal"),
}
_ASSET_ROUTES: dict[str, _Route] = {
    "store.asset.get": _wrap("get", "asset"),
    "store.asset.put": _wrap("put", "asset"),
    "store.asset.delete": _void("delete"),
}
_MEMORY_ROUTES: dict[str, _Route] = {
    "store.memory.get": _found("get"),
    "store.memory.put": _void("put"),
    "store.memory.search": _wrap("search", "items", default_out={}),
    "store.memory.delete": _void("delete"),
}
_DURABILITY_ROUTES: dict[str, _Route] = {
    "store.durability.save_run_status": _void("save_run_status"),
    "store.durability.get_run_status": _wrap("get_run_status", "record"),
    "store.durability.list_run_statuses": _wrap("list_run_statuses", "records", default_out=[]),
    "store.durability.save_wait": _void("save_wait"),
    "store.durability.get_wait": _wrap("get_wait", "record"),
    "store.durability.list_waits": _wrap("list_waits", "records", default_out=[]),
    "store.durability.delete_wait": _void("delete_wait"),
    "store.durability.acquire_lease": ("acquire_lease", lambda _d: {"acquired": False}, lambda o, _d: {"acquired": bool(o)}, False),
    "store.durability.release_lease": _void("release_lease"),
    "store.durability.save_a2a_task": _void("save_a2a_task"),
    "store.durability.get_a2a_task": _wrap("get_a2a_task", "record"),
    "store.durability.list_a2a_tasks": _wrap("list_a2a_tasks", "records", default_out=[]),
}
_CODEC_ROUTES: dict[str, _Route] = {
    "store.durability.encode": ("encode", lambda _d: {}, lambda o, _d: {"data": _encode_base64_wire(o)}, False),
    "store.durability.decode": _wrap("decode", "value"),
}
_MCP_OAUTH_ROUTES: dict[str, _Route] = {
    "store.mcp_oauth.get_token": _wrap("get_token", "token"),
    "store.mcp_oauth.put_token": _void("put_token"),
    "store.mcp_oauth.delete_token": _void("delete_token"),
    "store.mcp_oauth.list_user_servers": _wrap("list_user_servers", "servers", default_out=[]),
    "store.mcp_oauth.put_flow": ("put_flow", lambda _d: {"unsupported": True}, lambda _o, _d: {}, False),
    "store.mcp_oauth.pop_flow": _wrap("pop_flow", "flow", empty_fallback={"unsupported": True}),
    "store.mcp_oauth.abort_flow": ("abort_flow", lambda _d: {"unsupported": True}, lambda _o, _d: {}, False),
    "store.mcp_oauth.delete_user_flows": ("delete_user_flows", lambda _d: {"unsupported": True}, lambda _o, _d: {}, False),
}
_SKILL_ROUTES: dict[str, _Route] = {
    "skill.list": _direct("list", {"items": []}),
    "skill.load": _direct("load", {}),
    "skill.resource": _direct("resource", {}),
}
_TELEMETRY_ROUTES: dict[str, _Route] = {
    "telemetry.export": _void("export"),
    "telemetry.shutdown": _void("shutdown", zero_input=True),
}
_RESOURCE_ROUTES: dict[str, _Route] = {
    "resource.start": _void("start", zero_input=True),
    "resource.close": _void("close", zero_input=True),
    "resource.get": _direct("get", None, zero_input=True),
}
_INTERACTION_ROUTES: dict[str, _Route] = {
    "approval.request": _direct("approve", {"approved": False}),
    "client_tool.request": _direct("client_tool", {"is_err": True, "error": "client tool handler not configured"}),
}


async def _call_hook(fn: Callable[..., Any], ctx: UnitContext, data: dict[str, Any], *, zero_input: bool = False) -> Any:
    """Invoke a sync or async user hook while honoring 0-arg, 1-arg, and (ctx, data) signatures."""
    params = list(inspect.signature(fn).parameters.values())
    has_varargs = any(p.kind is inspect.Parameter.VAR_POSITIONAL for p in params)
    pos = [p for p in params if p.kind in (inspect.Parameter.POSITIONAL_ONLY, inspect.Parameter.POSITIONAL_OR_KEYWORD)]
    # Forward the canonical signature directly when the callable accepts *args.
    if has_varargs:
        result = fn(ctx) if zero_input else fn(ctx, data)
    elif len(pos) == 0:
        result = fn()
    elif len(pos) == 1:
        # Zero-input hooks receive ctx alone; payload hooks inspect whether the lone parameter is ctx or data.
        result = fn(ctx) if (zero_input or pos[0].name in {"ctx", "context"} or pos[0].annotation is UnitContext) else fn(data)
    else:
        result = fn(ctx, data)
    # Await coroutines and custom awaitables without wrapping plain synchronous return values.
    return await result if inspect.isawaitable(result) else result


def _collect_hooks(
    kind: str, target: Any, kwargs: dict[str, Any], allowed: tuple[str, ...], required: tuple[str, ...] = ()
) -> dict[str, Callable[..., Any]]:
    """Extract and validate hook callables from an object, mapping, and/or keyword arguments."""
    hooks: dict[str, Callable[..., Any]] = {}
    if target is not None:
        if isinstance(target, Mapping):
            for key, value in target.items():
                # Reject unknown hook names eagerly so typos fail at import time.
                if key not in allowed:
                    raise TypeError(f"unknown {kind} hook {key!r}")
                if value is not None:
                    hooks[key] = value
        else:
            for name in allowed:
                attr = getattr(target, name, None)
                if attr is not None:
                    hooks[name] = attr
    for key, value in kwargs.items():
        if value is None:
            continue
        if key not in allowed:
            raise TypeError(f"unknown {kind} hook {key!r}")
        # Prevent ambiguous precedence when both a target object and keyword supply the same hook.
        if key in hooks:
            raise TypeError(f"duplicate {kind} hook {key!r}")
        hooks[key] = value
    for key, fn in hooks.items():
        if not callable(fn):
            raise TypeError(f"{kind}.{key} must be callable")
    for req_name in required:
        # Enforce paired invariants (such as encode/decode) so partial implementations cannot corrupt state.
        if req_name not in hooks:
            raise TypeError(f"{kind} requires {req_name!r}")
    return hooks


class _ProviderMixin:
    """Mixin adding all 22 typed runtime provider registrars and output_policy to _LifecycleNamespace."""

    def _bind_provider(self, kind: str, name: str, run: Callable[..., Any]) -> None:
        """Implemented by _LifecycleNamespace to bind a private hook unit and IR binding entry."""
        raise NotImplementedError

    def _configure_output_policy(self, policy: Mapping[str, Any]) -> None:
        """Implemented by _LifecycleNamespace to record runtime.outputPolicy."""
        raise NotImplementedError

    def _bind_single_op(
        self, kind: str, expected_op: str, name: str, fn: Callable[..., Any] | None, adapt: Callable[[Any, dict[str, Any]], Any] | None = None
    ) -> Any:
        """Bind a single-operation provider directly or return a decorator when fn is omitted."""
        def _register(handler: Callable[..., Any]) -> Callable[..., Any]:
            if not callable(handler):
                raise TypeError(f"{kind} requires a callable handler")

            async def _dispatch(ctx: UnitContext, req: dict[str, Any]) -> Any:
                # Fail closed if an unexpected wire operation reaches this single-op provider.
                if req.get("operation") != expected_op:
                    raise ValueError(f"unexpected {kind} operation {req.get('operation')!r}")
                data = req.get("input") or {}
                out = await _call_hook(handler, ctx, data)
                return adapt(out, data) if adapt is not None else out

            self._bind_provider(kind, name, _dispatch)
            return handler

        return _register(fn) if fn is not None else _register

    def _bind_multi_op(
        self, kind: str, name: str, target: Any, kwargs: dict[str, Any], routes: dict[str, _Route], required: tuple[str, ...] = ()
    ) -> None:
        """Bind a multi-operation provider routing each wire operation to its typed hook callable."""
        hooks = _collect_hooks(kind, target, kwargs, tuple(r[0] for r in routes.values()), required)

        async def _dispatch(ctx: UnitContext, req: dict[str, Any]) -> Any:
            route = routes.get(req.get("operation") or "")
            # Fail closed on unrecognized wire operations.
            if route is None:
                raise ValueError(f"unexpected {kind} operation {req.get('operation')!r}")
            method_name, fallback, adapt, zero_input = route
            data = req.get("input") or {}
            handler = hooks.get(method_name)
            # Return the safe protocol default when an optional hook was omitted.
            if handler is None:
                return fallback(data)
            out = await _call_hook(handler, ctx, data, zero_input=zero_input)
            return adapt(out, data) if adapt is not None else out

        self._bind_provider(kind, name, _dispatch)

    def model_provider(self, name: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a custom streaming LLM provider (e.g. LiteLLM or an internal gateway) under name."""
        return self._bind_single_op("modelProvider", "model.stream", name, fn)

    def model_lifecycle(self, model_id: Any = "default", hooks: Any = None, **kwargs: Any) -> None:
        """Register before/after/on_error/close hooks for a model ID (defaults to 'default')."""
        # Allow passing a hooks object as the sole positional argument for the default model.
        if not isinstance(model_id, str):
            if hooks is not None:
                raise TypeError("model_lifecycle expects (model_id, hooks) or (hooks,)")
            hooks, model_id = model_id, "default"
        self._bind_multi_op("modelLifecycle", model_id, hooks, kwargs, _MODEL_LIFECYCLE_ROUTES)

    def session_store(self, store: Any = None, **kwargs: Any) -> None:
        """Register a custom conversation session and durable journal store."""
        self._bind_multi_op("sessionStore", "default", store, kwargs, _SESSION_ROUTES)

    def asset_store(self, store: Any = None, **kwargs: Any) -> None:
        """Register a custom binary/media asset store."""
        self._bind_multi_op("assetStore", "default", store, kwargs, _ASSET_ROUTES)

    def memory_store(self, store: Any = None, **kwargs: Any) -> None:
        """Register a custom scoped long-term key-value memory store."""
        self._bind_multi_op("memoryStore", "default", store, kwargs, _MEMORY_ROUTES)

    def durability_store(self, store: Any = None, **kwargs: Any) -> None:
        """Register a custom durability store for run statuses, waits, distributed leases, and A2A tasks."""
        self._bind_multi_op("durabilityStore", "default", store, kwargs, _DURABILITY_ROUTES)

    def durability_codec(self, codec: Any = None, **kwargs: Any) -> None:
        """Register a custom checkpoint serialization codec requiring both encode and decode."""
        self._bind_multi_op("durabilityCodec", "default", codec, kwargs, _CODEC_ROUTES, required=("encode", "decode"))

    def mcp_oauth_store(self, store: Any = None, **kwargs: Any) -> None:
        """Register a bring-your-own-DB store for per-user MCP OAuth 2.1 tokens and optional multi-replica PKCE flows."""
        self._bind_multi_op("mcpOAuthStore", "default", store, kwargs, _MCP_OAUTH_ROUTES)

    def custom_store(self, name: str, handler: Any = None) -> Any:
        """Register a named custom store (callable, method dict, or object) for ctx.storage(name)."""
        wrap = lambda o, _d: {"result": o}
        # Decorator or callable form handles dynamic method dispatch directly.
        if handler is None or (callable(handler) and not isinstance(handler, type)):
            return self._bind_single_op("customStore", "store.custom", name, handler, wrap)
        # Mapping or object form dispatches req["method"] onto the matching method callable.
        is_map = isinstance(handler, Mapping)
        if is_map and not all(callable(v) for v in handler.values()):
            raise TypeError(f"custom_store {name!r} methods must be callable")

        async def _dispatch_member(ctx: UnitContext, data: dict[str, Any]) -> Any:
            method_name = str(data.get("method") or "")
            # Refuse private/dunder attribute lookups across the wire boundary.
            if not method_name or (not is_map and method_name.startswith("_")):
                raise AttributeError(f"custom_store {name!r} forbids method {method_name!r}")
            method_fn = handler.get(method_name) if is_map else getattr(handler, method_name, None)
            if not callable(method_fn):
                raise AttributeError(f"custom_store {name!r} has no method {method_name!r}")
            return await _call_hook(method_fn, ctx, data.get("args") or {})

        self._bind_single_op("customStore", "store.custom", name, _dispatch_member, wrap)
        return handler

    def credentials(self, fn: Callable[..., Any] | None = None) -> Any:
        """Register the runtime credential resolver for ctx.credentials.get/resolve."""
        def _adapt(out: Any, _data: dict[str, Any]) -> dict[str, str]:
            secret = out.reveal() if isinstance(out, Credential) else out
            # Reject non-string values rather than coercing arbitrary objects into bearer tokens.
            if not isinstance(secret, str):
                raise TypeError("credentials handler must return a str or Credential")
            return {"credential": secret}

        return self._bind_single_op("credentialProvider", "credential.resolve", "default", fn, _adapt)

    def skill_source(self, name: str, source: Any = None, **kwargs: Any) -> None:
        """Register a named dynamic progressive-disclosure skill source."""
        self._bind_multi_op("skillSource", name, source, kwargs, _SKILL_ROUTES)

    def telemetry(self, exporter: Any = None, **kwargs: Any) -> Any:
        """Register a custom tracing span exporter (accepts a callable, object, or export/shutdown kwargs)."""
        # Allow bare decorator usage (@lifecycle.telemetry) or passing an export function directly.
        if callable(exporter) and not isinstance(exporter, type):
            if "export" in kwargs and kwargs["export"] is not None:
                raise TypeError("telemetry cannot accept both a positional callable and export=")
            self._bind_multi_op("spanExporter", "default", None, {**kwargs, "export": exporter}, _TELEMETRY_ROUTES)
            return exporter
        self._bind_multi_op("spanExporter", "default", exporter, kwargs, _TELEMETRY_ROUTES)
        return None

    def sandbox_provider(self, name: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a named custom isolated code execution sandbox provider."""
        return self._bind_single_op("sandboxProvider", "sandbox.run", name, fn)

    def http_route(self, pattern: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a custom HTTP route mounted on the runtime server mux."""
        def _adapt(out: Any, _data: dict[str, Any]) -> Any:
            # Base64-encode raw bytes bodies automatically to match the Go bridge wire schema.
            if isinstance(out, Mapping) and isinstance(out.get("body"), (bytes, bytearray, memoryview)):
                return {**out, "body": _encode_base64_wire(out["body"])}
            return out

        return self._bind_single_op("httpRoute", "http.request", pattern, fn, _adapt)

    def resource(self, name: str, resource: Any = None, **kwargs: Any) -> None:
        """Register a named managed resource (start, close, get) owned by the runtime."""
        self._bind_multi_op("resource", name, resource, kwargs, _RESOURCE_ROUTES)

    def token_counter(self, agent_id: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a custom token counter callback for agent_id."""
        return self._bind_single_op("tokenCounter", "token.count", agent_id, fn)

    def token_observer(self, agent_id: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a content-free token budget observer for agent_id."""
        return self._bind_single_op("tokenObserver", "token.observe", agent_id, fn, lambda _o, _d: None)

    def tool_selector(self, agent_id: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a per-turn tool selector callback for agent_id."""
        return self._bind_single_op("toolSelector", "token.select", agent_id, fn)

    def request_transform(self, agent_id: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register an outbound message/tool request transform callback for agent_id."""
        # Returning None leaves the original messages and tools untouched.
        return self._bind_single_op("requestTransform", "token.transform", agent_id, fn, lambda o, d: d if o is None else o)

    def token_scope(self, agent_id: str, fn: Callable[..., Any] | None = None) -> Any:
        """Register a per-run dynamic token policy scope resolver for agent_id."""
        return self._bind_single_op("tokenScope", "token.scope", agent_id, fn)

    def interaction(self, handler: Any = None, **kwargs: Any) -> None:
        """Register inline responders for live approvals and client-hosted tool calls."""
        self._bind_multi_op("interaction", "default", handler, kwargs, _INTERACTION_ROUTES)

    def online_evaluator(self, fn: Callable[..., Any] | None = None) -> Any:
        """Register an online evaluator that scores leased evaluation events in the background."""
        return self._bind_single_op("onlineEvaluator", "eval.score", "default", fn)

    def eval_exporter(self, fn: Callable[..., Any] | None = None) -> Any:
        """Register an evaluation exporter that receives redacted evaluation capture events."""
        return self._bind_single_op("evalExporter", "eval.export", "default", fn, lambda _o, _d: None)

    def output_policy(self, policy: Mapping[str, Any]) -> None:
        """Configure the runtime output visibility policy (thinking, tool activity, metadata)."""
        self._configure_output_policy(policy)
