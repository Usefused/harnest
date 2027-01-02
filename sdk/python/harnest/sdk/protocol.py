"""Fused compiled-unit protocol v1 NDJSON loop, schema validation, deadlines, and reverse calls."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Iterable, Mapping
from contextlib import redirect_stdout
import inspect
import json
import math
import sys
import threading
import traceback
from typing import Any, BinaryIO

from . import HostError, Suspension, UnitContext, UnitDefinition

PROTOCOL_VERSION = 1
MAX_RESPONSE_BYTES = 4 * 1024 * 1024
KIND_UNSUPPORTED_OP = "unsupported_op"
KIND_UNSUPPORTED_VERSION = "unsupported_version"
KIND_APP_DESCRIPTION = "app_description_failed"


def validate_input(schema: Mapping[str, Any] | None, value: Any, path: str = "input") -> list[str]:
    """Validate an invoke payload against the unit's JSON Schema."""
    # Skip validation when no schema mapping was declared.
    if not isinstance(schema, Mapping):
        return []
    combinators = _combinator_options(schema)
    # Handle anyOf / oneOf union schemas (such as Optional[T]) before checking scalar type.
    if combinators is not None:
        return _validate_combinators(combinators, value, path)
    problems = _validate_value_constraints(schema, value, path)
    # Stop early on scalar type mismatch so object/array checks do not crash on wrong types.
    if problems:
        return problems
    problems.extend(_validate_bounds(schema, value, path))
    problems.extend(_validate_container(schema, value, path))
    return problems


def _combinator_options(schema: Mapping[str, Any]) -> list[Any] | None:
    """Extract anyOf or oneOf branches when declared as a list."""
    for key in ("anyOf", "oneOf"):
        branches = schema.get(key)
        # Accept list-valued combinators only.
        if isinstance(branches, list):
            return branches
    return None


def _validate_combinators(branches: list[Any], value: Any, path: str) -> list[str]:
    """Succeed when at least one anyOf/oneOf branch accepts value."""
    for branch in branches:
        # Return immediately once any branch passes with zero errors.
        if isinstance(branch, Mapping) and not validate_input(branch, value, path):
            return []
    return [f"{path} does not match any allowed type"]


def _json_equal(left: Any, right: Any) -> bool:
    """Compare JSON values while keeping booleans strictly distinct from ints and floats."""
    # Prevent Python's bool-as-int equality (True == 1, False == 0) in const/enum checks.
    if isinstance(left, bool) != isinstance(right, bool):
        return False
    if isinstance(left, list) and isinstance(right, list):
        return len(left) == len(right) and all(_json_equal(a, b) for a, b in zip(left, right))
    if isinstance(left, dict) and isinstance(right, dict):
        return left.keys() == right.keys() and all(_json_equal(left[k], right[k]) for k in left)
    return left == right


def _validate_value_constraints(schema: Mapping[str, Any], value: Any, path: str) -> list[str]:
    """Check const, enum, and primary JSON type constraints."""
    problems: list[str] = []
    # Check exact JSON constant equality when const is specified.
    if "const" in schema and not _json_equal(schema["const"], value):
        problems.append(f"{path} must be {json.dumps(schema['const'])}")
    enum_values = schema.get("enum")
    # Check strict JSON membership when enum list is specified.
    if isinstance(enum_values, list) and not any(_json_equal(item, value) for item in enum_values):
        problems.append(f"{path} must be one of {json.dumps(enum_values)}")
    expected_type = schema.get("type")
    # Enforce JSON type when present and non-empty.
    if isinstance(expected_type, str) and not _matches_type(expected_type, value):
        problems.append(f"{path} must be {expected_type}")
    return problems


_TYPE_CHECKERS: dict[str, Callable[[Any], bool]] = {
    "string": lambda v: isinstance(v, str),
    # Exclude bool because bool subclasses int in Python.
    "integer": lambda v: isinstance(v, int) and not isinstance(v, bool),
    "number": lambda v: isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(float(v)),
    "boolean": lambda v: isinstance(v, bool),
    "array": lambda v: isinstance(v, list),
    "object": lambda v: isinstance(v, dict),
    "null": lambda v: v is None,
}


def _matches_type(expected: str, value: Any) -> bool:
    """Return True when value matches the JSON Schema type name."""
    checker = _TYPE_CHECKERS.get(expected)
    return True if checker is None else checker(value)


def _validate_bounds(schema: Mapping[str, Any], value: Any, path: str) -> list[str]:
    """Check numeric range and string/array length bounds."""
    problems: list[str] = []
    # Enforce numeric min/max bounds for integers and floats (excluding bool).
    if isinstance(value, (int, float)) and not isinstance(value, bool):
        minimum = schema.get("minimum")
        maximum = schema.get("maximum")
        if isinstance(minimum, (int, float)) and value < minimum:
            problems.append(f"{path} must be >= {minimum}")
        if isinstance(maximum, (int, float)) and value > maximum:
            problems.append(f"{path} must be <= {maximum}")
    # Enforce string/array length bounds.
    if isinstance(value, str):
        _check_length(value, schema.get("minLength"), schema.get("maxLength"), "characters", path, problems)
    elif isinstance(value, list):
        _check_length(value, schema.get("minItems"), schema.get("maxItems"), "items", path, problems)
    return problems


def _check_length(
    value: str | list[Any],
    low: Any,
    high: Any,
    unit_name: str,
    path: str,
    problems: list[str],
) -> None:
    """Append length-constraint violations when min or max limits fail."""
    if isinstance(low, int) and len(value) < low:
        problems.append(f"{path} must have at least {low} {unit_name}")
    if isinstance(high, int) and len(value) > high:
        problems.append(f"{path} must have at most {high} {unit_name}")


def _validate_container(schema: Mapping[str, Any], value: Any, path: str) -> list[str]:
    """Recurse into object properties and array items."""
    if schema.get("type") == "object" and isinstance(value, dict):
        return _validate_object_members(schema, value, path)
    if schema.get("type") == "array" and isinstance(value, list):
        return _validate_array_items(schema, value, path)
    return []


def _validate_object_members(schema: Mapping[str, Any], value: dict[str, Any], path: str) -> list[str]:
    """Check required keys, declared property schemas, and additionalProperties."""
    problems: list[str] = [
        f"{path}.{req_name} is required"
        for req_name in schema.get("required", ())
        if req_name not in value
    ]
    props = schema.get("properties") if isinstance(schema.get("properties"), Mapping) else {}
    for prop_name, prop_schema in props.items():
        if prop_name in value and isinstance(prop_schema, Mapping):
            problems.extend(validate_input(prop_schema, value[prop_name], f"{path}.{prop_name}"))
    # Validate keys absent from declared properties against additionalProperties.
    _validate_additional_properties(props, schema.get("additionalProperties"), value, path, problems)
    return problems


def _validate_additional_properties(
    props: Mapping[str, Any],
    extra: Any,
    value: dict[str, Any],
    path: str,
    problems: list[str],
) -> None:
    """Reject or validate object keys not declared in schema properties."""
    if extra is False:
        for key in value:
            if key not in props:
                problems.append(f"{path}.{key} is not allowed")
        return
    if isinstance(extra, Mapping):
        for key, item in value.items():
            if key not in props:
                problems.extend(validate_input(extra, item, f"{path}.{key}"))


def _validate_array_items(schema: Mapping[str, Any], value: list[Any], path: str) -> list[str]:
    """Validate array elements against the items schema when declared."""
    item_schema = schema.get("items")
    if not isinstance(item_schema, Mapping):
        return []
    problems: list[str] = []
    for index, item in enumerate(value):
        problems.extend(validate_input(item_schema, item, f"{path}[{index}]"))
    return problems


class Deadline:
    """Enforce per-call deadline_ms while pausing clock accounting during host reverse calls."""

    def __init__(
        self,
        loop: asyncio.AbstractEventLoop,
        deadline_ms: int | float | None,
        on_timeout: Callable[[], None],
    ) -> None:
        self._loop = loop
        self._on_timeout = on_timeout
        self._remaining: float | None = (float(deadline_ms) / 1000.0) if (deadline_ms and deadline_ms > 0) else None
        self._timer: asyncio.TimerHandle | None = None
        self._started: float = 0.0
        self._pause_depth: int = 0
        self.timed_out: bool = False
        self._stopped: bool = False
        self._arm()

    def _arm(self) -> None:
        """Schedule timeout callback for the remaining budget if active and unpaused."""
        # Do nothing if unbounded, stopped, paused, or already expired.
        if self._remaining is None or self._stopped or self._pause_depth > 0 or self.timed_out:
            return
        self._started = self._loop.time()
        delay = max(0.0, self._remaining)
        self._timer = self._loop.call_later(delay, self._fire)

    def _fire(self) -> None:
        """Mark deadline expired and notify the active execution task."""
        # Ignore timer callback if stopped or paused concurrently.
        if self._stopped or self._pause_depth > 0:
            return
        self.timed_out = True
        self._timer = None
        self._on_timeout()

    def pause(self) -> None:
        """Pause deadline countdown while waiting on a host reverse call."""
        self._pause_depth += 1
        # Cancel timer and deduct elapsed active duration only on the outermost pause.
        if self._pause_depth == 1 and self._timer is not None and self._remaining is not None:
            self._timer.cancel()
            self._timer = None
            self._remaining = max(0.0, self._remaining - (self._loop.time() - self._started))

    def resume(self) -> None:
        """Resume deadline countdown once all outstanding reverse calls finish."""
        # Guard against mismatched resume calls.
        if self._pause_depth <= 0:
            return
        self._pause_depth -= 1
        # Re-arm timer only when pause depth returns to zero.
        if self._pause_depth == 0:
            self._arm()

    def stop(self) -> None:
        """Cancel any active timer handle when call execution finishes."""
        self._stopped = True
        # Cancel pending timer to prevent leaked callbacks.
        if self._timer is not None:
            self._timer.cancel()
            self._timer = None


class HostClient:
    """Send reverse call frames to the host and resolve replies by (request_id, seq)."""

    def __init__(self, write_frame: Callable[[dict[str, Any]], None]) -> None:
        self._write_frame = write_frame
        self._seq = 0
        self._pending: dict[tuple[str, int], tuple[str, asyncio.Future[Any]]] = {}

    async def invoke_host(self, request_id: str, op: str, args: dict[str, Any]) -> Any:
        """Emit one reverse call frame and suspend until its matching reply arrives."""
        loop = asyncio.get_running_loop()
        self._seq += 1
        seq = self._seq
        future: asyncio.Future[Any] = loop.create_future()
        key = (request_id, seq)
        self._pending[key] = (op, future)
        try:
            self._write_frame({
                "v": PROTOCOL_VERSION,
                "id": request_id,
                "call": {"seq": seq, "op": op, "args": args},
            })
            return await future
        finally:
            self._pending.pop(key, None)

    def deliver(self, message: Mapping[str, Any]) -> None:
        """Resolve an outstanding reverse-call future from an incoming reply frame."""
        reply = message.get("reply")
        # Ignore malformed non-object reply frames.
        if not isinstance(reply, Mapping):
            return
        req_id = str(message.get("id", ""))
        seq = reply.get("seq")
        # Ignore replies without an integer sequence number.
        if not isinstance(seq, int):
            return
        entry = self._pending.pop((req_id, seq), None)
        # Ignore unmatched or already cancelled reply frames.
        if entry is None:
            return
        op, future = entry
        if future.done():
            return
        err = reply.get("error")
        if isinstance(err, Mapping):
            future.set_exception(HostError(str(err.get("message", "host call failed")), str(err.get("kind", "error")), op))
            return
        future.set_result(reply.get("ok"))

    def cancel_all(self, reason: str) -> None:
        """Fail all in-flight host calls when stdin closes before replies arrive."""
        for (_, _), (op, future) in list(self._pending.items()):
            if not future.done():
                future.set_exception(HostError(reason, kind="cancelled", op=op))
        self._pending.clear()


async def invoke_cron_callback(callbacks: dict[str, Any], ctx: UnitContext, data: dict[str, Any]) -> bool | dict[str, Any]:
    """Dispatch an opaque handle only within the original worker and session."""
    key = data.get("callback_id")
    entry = callbacks.get(key)
    # Unknown handles after restart must never fall through to an ordinary unit.
    if not entry or not ctx.invocation_id.startswith("cron_task_"):
        return False
    session, user, fn = entry
    # A handle alone grants no access to a different session.
    if (ctx.session_id, ctx.principal) != (session, user):
        return False
    # Reclaim captures without invoking the callback when a job stops.
    if data.get("release"):
        callbacks.pop(key, None)
        return True
    output = await _call_maybe_async(fn, ctx, data.get("arguments", {}))
    # Scheduled runs acknowledge liveness without returning callback data.
    return {"output": output} if data.get("return_output") else True


class Dispatcher:
    """Route decoded protocol v1 requests to registered Python units."""

    def __init__(
        self,
        units: Mapping[str, UnitDefinition],
        *,
        app_description: Callable[[], Any] | None = None,
    ) -> None:
        self._units = dict(units)
        self._cron_callbacks: dict[str, tuple[str, str | None, Callable[..., Any]]] = {}
        self._order = sorted(self._units.keys())
        self._app_description = app_description

    async def handle_line(self, raw: str, host: HostClient | None) -> dict[str, Any]:
        """Parse and dispatch one request line, always returning one protocol response."""
        try:
            req = json.loads(raw)
        except json.JSONDecodeError as exc:
            return failed_response("", f"malformed request: {exc}", retryable=False)
        # Reject non-object JSON payloads cleanly.
        if not isinstance(req, dict):
            return failed_response("", "malformed request: expected JSON object", retryable=False)
        req_id = str(req.get("id", ""))
        # Enforce protocol version 1 with a stable kind so hosts can negotiate.
        if req.get("v") != PROTOCOL_VERSION:
            return failed_response(
                req_id,
                f"unsupported protocol version {req.get('v')}; this library speaks version {PROTOCOL_VERSION}",
                retryable=False,
                kind=KIND_UNSUPPORTED_VERSION,
            )
        op = req.get("op")
        if op == "describe":
            return self._describe(req_id)
        if op == "describe.app":
            return await self._describe_app(req_id)
        if op in {"invoke", "resume"}:
            return await self._execute(req, req_id, str(op), host)
        # Report unknown ops with a stable kind so hosts can fall back cleanly.
        return failed_response(req_id, f"unknown operation {op!r}", retryable=False, kind=KIND_UNSUPPORTED_OP)

    async def _describe_app(self, req_id: str) -> dict[str, Any]:
        """Return unit descriptors alongside the optional app description (null for unit-only workers)."""
        base = self._describe(req_id)
        # Unit declaration errors fail describe.app just like plain describe.
        if "failed" in base:
            return base
        app_value, error = await self._load_app_description()
        # Fail loudly when a registered provider errors or returns non-JSON data.
        if error is not None:
            return failed_response(req_id, f"app description failed: {error}", retryable=False, kind=KIND_APP_DESCRIPTION)
        base["describe"]["app"] = app_value
        return base

    async def _load_app_description(self) -> tuple[Any, str | None]:
        """Invoke the optional app_description provider and ensure its output is JSON-serialisable."""
        # Unit-only workers have no provider and report app as JSON null.
        if self._app_description is None:
            return None, None
        try:
            value = self._app_description()
            if inspect.isawaitable(value):
                value = await value
            json.dumps(value)
        except Exception as exc:
            return None, str(exc) or type(exc).__name__
        return value, None

    def _describe(self, req_id: str) -> dict[str, Any]:
        """Return sorted unit descriptors or fail if any declaration has problems."""
        descriptors: list[dict[str, Any]] = []
        problems: list[str] = []
        for name in self._order:
            unit = self._units[name]
            problems.extend(f"{name}: {issue}" for issue in unit.problems)
            descriptors.append(_unit_descriptor(name, unit))
        # Surface declaration errors at describe time so invalid units fail before running.
        if problems:
            return failed_response(req_id, f"invalid unit declarations: {'; '.join(problems)}", retryable=False)
        return {"v": PROTOCOL_VERSION, "id": req_id, "describe": {"units": descriptors}}

    async def _cron_callback(self, ctx: UnitContext, data: dict[str, Any]) -> bool | dict[str, Any]:
        """Resolve private scheduled callbacks in this worker's own registry."""
        return await invoke_cron_callback(self._cron_callbacks, ctx, data)

    async def _execute(
        self,
        req: dict[str, Any],
        req_id: str,
        op: str,
        host: HostClient | None,
    ) -> dict[str, Any]:
        """Run invoke or resume for a named unit with validation, deadline, and error capture."""
        unit_name = req.get("unit")
        unit = self._units.get(unit_name) if isinstance(unit_name, str) else None
        # Private dispatch avoids adding callbacks to the public unit catalogue.
        if unit_name == "__harnest_cron_callback__" and op == "invoke":
            unit = UnitDefinition(name=unit_name, kind="task", description="Cron callback", run=self._cron_callback)
        # Fail clearly when the requested unit is not registered.
        if unit is None or unit.run is None:
            return failed_response(req_id, f"no unit named {unit_name!r} in this program", retryable=False)
        if op == "invoke":
            input_data = {} if req.get("input") is None else req.get("input")
            problems = validate_input(unit.input_schema, input_data)
            if problems:
                return failed_response(req_id, f"invalid input: {'; '.join(problems)}", retryable=False)
        return await self._run_unit(req, req_id, op, unit, host)

    async def _run_unit(
        self,
        req: dict[str, Any],
        req_id: str,
        op: str,
        unit: UnitDefinition,
        host: HostClient | None,
    ) -> dict[str, Any]:
        """Execute the unit handler under a pausable deadline and map its outcome."""
        loop = asyncio.get_running_loop()
        ctx_raw = req.get("ctx") if isinstance(req.get("ctx"), Mapping) else {}
        current_task = asyncio.current_task()
        deadline: Deadline | None = None

        def _on_timeout() -> None:
            # Mark context cancelled and interrupt the active task when deadline fires.
            ctx.cancelled = True
            if current_task is not None and not current_task.done():
                current_task.cancel()

        raw_depth = ctx_raw.get("depth", 0)
        # Preserve integer depth safely when host supplies numeric metadata.
        depth = int(raw_depth) if isinstance(raw_depth, int) and not isinstance(raw_depth, bool) else 0
        raw_is_root = ctx_raw.get("is_root")
        is_root = raw_is_root if isinstance(raw_is_root, bool) else None
        raw_metadata = ctx_raw.get("metadata")
        metadata = dict(raw_metadata) if isinstance(raw_metadata, Mapping) else {}
        ctx = UnitContext(
            unit=unit.name,
            request_id=req_id,
            invocation_id=str(ctx_raw.get("invocation_id", "")),
            call_id=str(ctx_raw.get("call_id", "")),
            session_id=str(ctx_raw.get("session_id", "")),
            framework=str(ctx_raw.get("framework", "")),
            agent_name=str(ctx_raw.get("agent_name", "")),
            parent_agent_name=str(ctx_raw.get("parent_agent_name", "")),
            depth=depth,
            is_root=is_root,
            idempotency_key=str(ctx_raw.get("idempotency_key", "")),
            metadata=metadata,
            principal=ctx_raw.get("principal"),
            deadline_ms=ctx_raw.get("deadline_ms"),
            host=host,
            on_pause=lambda: deadline.pause() if deadline is not None else None,
            on_resume=lambda: deadline.resume() if deadline is not None else None,
            loop=loop,
        )
        ctx.cron._callbacks = self._cron_callbacks
        deadline = Deadline(loop, ctx_raw.get("deadline_ms"), _on_timeout)
        try:
            result = await _invoke_handler(unit, op, ctx, req)
            return _map_outcome(req_id, ctx, result)
        except asyncio.CancelledError:
            # Report expired deadline as failed; propagate unrelated cancellations.
            if deadline.timed_out:
                return failed_response(req_id, f"unit {unit.name!r} exceeded deadline", retryable=False)
            raise
        except Exception as exc:
            is_retryable = bool(getattr(exc, "retryable", False))
            # Log non-retryable crashes and tracebacks to stderr without polluting stdout.
            if not is_retryable:
                ctx.log("error", traceback.format_exc())
            message = str(exc) or type(exc).__name__
            return failed_response(req_id, message, retryable=is_retryable)
        finally:
            deadline.stop()


async def _invoke_handler(
    unit: UnitDefinition,
    op: str,
    ctx: UnitContext,
    req: dict[str, Any],
) -> Any:
    """Call either run or on_resume, supporting both sync and async functions."""
    if op == "resume":
        # Reject resume calls on units that did not declare an on_resume handler.
        if unit.on_resume is None:
            raise RuntimeError(f"unit {unit.name!r} cannot be resumed: it has no on_resume handler")
        decision_raw = req.get("decision") if isinstance(req.get("decision"), Mapping) else {}
        from . import ResumeDecision

        decision = ResumeDecision(
            approved=bool(decision_raw.get("approved")),
            reason=str(decision_raw.get("reason", "")),
            state=req.get("state"),
        )
        return await _call_maybe_async(unit.on_resume, ctx, decision)
    input_data = {} if req.get("input") is None else req.get("input")
    assert unit.run is not None
    return await _call_maybe_async(unit.run, ctx, input_data)


async def _call_maybe_async(fn: Callable[..., Any], ctx: UnitContext, payload: Any) -> Any:
    """Await async handlers directly and offload sync handlers to a worker thread."""
    if inspect.iscoroutinefunction(fn):
        return await fn(ctx, payload)
    result = await asyncio.to_thread(fn, ctx, payload)
    # Handle sync wrappers that return a coroutine or awaitable object.
    if inspect.isawaitable(result):
        return await result
    return result


def _unit_descriptor(name: str, unit: UnitDefinition) -> dict[str, Any]:
    """Serialize one UnitDefinition into a protocol describe entry."""
    return {
        "name": name,
        "kind": unit.kind,
        "description": unit.description,
        "input_schema": unit.input_schema,
        **({"output_schema": unit.output_schema} if unit.output_schema is not None else {}),
        "resumable": unit.on_resume is not None,
        "options": _unit_options(unit),
    }


def _unit_options(unit: UnitDefinition) -> dict[str, Any]:
    """Build the kind-specific options dictionary for describe."""
    values: dict[str, Any] = {}
    if unit.durable:
        values["durable"] = True
    if unit.timeout_seconds is not None:
        values["timeout_seconds"] = unit.timeout_seconds
    # Hooks have no approval, queue, or schedule options.
    if unit.kind == "hook":
        return values
    if unit.kind == "tool":
        # Emit extended tool options only when explicitly configured to keep descriptors minimal.
        if unit.client_tool:
            values["client_tool"] = True
        if unit.permission:
            values["permission"] = unit.permission
        # An explicit replacement keeps private inputs out of tool responses.
        if unit.private_input_response:
            values["private_input_response"] = unit.private_input_response
        if unit.private_input:
            values["private_input"] = True
        if unit.approval_timeout_seconds is not None and unit.approval_timeout_seconds > 0:
            values["approval_timeout_seconds"] = unit.approval_timeout_seconds
        if unit.client_tool_timeout_seconds is not None and unit.client_tool_timeout_seconds > 0:
            values["client_tool_timeout_seconds"] = unit.client_tool_timeout_seconds
        if unit.approval is not None:
            values["approval"] = unit.approval
            if unit.on_deny == "end_run":
                values["on_deny"] = "end_run"
        return values
    values["queue"] = unit.queue
    values["max_retries"] = unit.max_retries
    # Include scheduling capabilities only on explicitly dynamic declarations.
    if unit.kind == "cron" and unit.dynamic:
        values["dynamic"] = True
        values["agent_managed"] = unit.agent_managed
    # Keep fixed schedules unchanged.
    if unit.kind == "cron" and unit.schedule is not None:
        values["schedule"] = unit.schedule
    return values


def _map_outcome(req_id: str, ctx: UnitContext, result: Any) -> dict[str, Any]:
    """Convert handler return value into done, suspend, or failed response."""
    if isinstance(result, Suspension):
        frame: dict[str, Any] = {
            "v": PROTOCOL_VERSION,
            "id": req_id,
            "suspend": {"reason": "approval", "message": result.message, "state": result.state},
        }
        return _validate_response_frame(req_id, frame, "suspension state")
    frame = {"v": PROTOCOL_VERSION, "id": req_id, "done": result, "effects": ctx.effects}
    return _validate_response_frame(req_id, frame, "result")


def _validate_response_frame(req_id: str, frame: dict[str, Any], label: str) -> dict[str, Any]:
    """Verify a response frame is JSON-serialisable and within the 4 MiB wire cap."""
    try:
        encoded = json.dumps(frame)
    except (TypeError, ValueError) as exc:
        return failed_response(req_id, f"{label} is not JSON-serialisable: {exc}", retryable=False)
    # Reject responses exceeding the 4 MiB protocol frame limit.
    if len(encoded.encode("utf-8")) > MAX_RESPONSE_BYTES:
        return failed_response(req_id, "response exceeds 4 MiB limit", retryable=False)
    return frame


def failed_response(
    req_id: str,
    message: str,
    *,
    retryable: bool,
    kind: str | None = None,
) -> dict[str, Any]:
    """Build a protocol v1 failed response object with an optional stable kind."""
    body: dict[str, Any] = {"message": message, "retryable": retryable}
    # Omit kind when not applicable so existing failed payloads stay unchanged.
    if kind:
        body["kind"] = kind
    return {"v": PROTOCOL_VERSION, "id": req_id, "failed": body}


def normalize_units(units: Any) -> dict[str, UnitDefinition]:
    """Normalize a mapping, iterable of pairs, or iterable of UnitDefinitions into a name map."""
    if isinstance(units, Mapping):
        return {str(name): definition for name, definition in units.items()}
    result: dict[str, UnitDefinition] = {}
    if isinstance(units, Iterable):
        for item in units:
            # Support `(name, UnitDefinition)` tuples matching JS/Go conformance declarations.
            if isinstance(item, tuple) and len(item) == 2:
                name, definition = item
                result[str(name)] = definition
            elif isinstance(item, UnitDefinition):
                result[item.name] = item
    return result


def _start_stdin_reader(
    stdin_stream: BinaryIO,
    loop: asyncio.AbstractEventLoop,
    queue: asyncio.Queue[str | None],
) -> threading.Thread:
    """Spawn a daemon thread reading NDJSON lines (including EOF without trailing newline)."""

    def _enqueue(item: str | None) -> None:
        """Deliver items to the asyncio queue only while its event loop remains open."""
        if not loop.is_closed():
            try:
                loop.call_soon_threadsafe(queue.put_nowait, item)
            except RuntimeError:
                # Ignore late EOF delivery if the loop closed concurrently during teardown.
                pass

    def _read_loop() -> None:
        try:
            while True:
                raw_line = stdin_stream.readline()
                # Stop at EOF so the event loop drains in-flight work and exits.
                if not raw_line:
                    break
                text = raw_line.decode("utf-8", errors="replace").strip()
                if text:
                    _enqueue(text)
        finally:
            _enqueue(None)

    thread = threading.Thread(target=_read_loop, name="fused-unit-stdin", daemon=True)
    thread.start()
    return thread


def _make_frame_writer(stdout_stream: BinaryIO) -> Callable[[dict[str, Any]], None]:
    """Return a thread-safe NDJSON line writer that flushes every protocol frame."""
    write_lock = threading.Lock()

    def _write(frame: dict[str, Any]) -> None:
        encoded = (json.dumps(frame, separators=(",", ":")) + "\n").encode("utf-8")
        with write_lock:
            stdout_stream.write(encoded)
            stdout_stream.flush()

    return _write


async def serve_protocol_async(
    units: Any,
    *,
    stdin: BinaryIO | None = None,
    stdout: BinaryIO | None = None,
    app_description: Callable[[], Any] | None = None,
) -> None:
    """Run the NDJSON protocol loop until stdin closes and all in-flight calls finish."""
    registry = normalize_units(units)
    dispatcher = Dispatcher(registry, app_description=app_description)
    stdin_stream = sys.stdin.buffer if stdin is None else stdin
    stdout_stream = sys.stdout.buffer if stdout is None else stdout
    write_frame = _make_frame_writer(stdout_stream)
    host = HostClient(write_frame)
    loop = asyncio.get_running_loop()
    queue: asyncio.Queue[str | None] = asyncio.Queue()
    _start_stdin_reader(stdin_stream, loop, queue)
    pending: set[asyncio.Task[None]] = set()

    # Redirect sys.stdout to sys.stderr so accidental print() calls never corrupt NDJSON frames.
    with redirect_stdout(sys.stderr):
        await _process_queue(queue, dispatcher, host, write_frame, pending)
        # Wait for all dispatched requests to finish before closing.
        if pending:
            await asyncio.gather(*pending, return_exceptions=True)


async def _process_queue(
    queue: asyncio.Queue[str | None],
    dispatcher: Dispatcher,
    host: HostClient,
    write_frame: Callable[[dict[str, Any]], None],
    pending: set[asyncio.Task[None]],
) -> None:
    """Consume queued stdin lines, routing replies to HostClient and requests to concurrent tasks."""
    while True:
        line = await queue.get()
        # EOF sentinel indicates stdin closed; cancel unfulfilled host replies and drain.
        if line is None:
            host.cancel_all("stdin closed before host reply arrived")
            return
        parsed = _try_parse_object(line)
        # Route reply messages immediately to unblock waiting unit calls.
        if parsed is not None and "reply" in parsed:
            host.deliver(parsed)
            continue

        async def _run_and_write(raw_line: str = line) -> None:
            response = await dispatcher.handle_line(raw_line, host)
            write_frame(response)

        task = asyncio.create_task(_run_and_write())
        pending.add(task)
        task.add_done_callback(pending.discard)


def _try_parse_object(line: str) -> dict[str, Any] | None:
    """Best-effort JSON object decode used to distinguish host reply frames."""
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        return None
    return obj if isinstance(obj, dict) else None


def serve_protocol(
    units: Any,
    *,
    stdin: BinaryIO | None = None,
    stdout: BinaryIO | None = None,
    app_description: Callable[[], Any] | None = None,
) -> None:
    """Synchronously run the NDJSON protocol loop for exec and serve modes."""
    asyncio.run(serve_protocol_async(units, stdin=stdin, stdout=stdout, app_description=app_description))
