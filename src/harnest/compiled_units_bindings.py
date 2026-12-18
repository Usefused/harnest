"""Expose compiled units as ordinary Harnest tools, tasks, and cron jobs.

Each unit becomes a real Python callable with a typed signature built from its
JSON Schema, decorated with the same ``@tool`` and ``@task`` machinery authored
Python uses. Framework adapters, approvals, lifecycle policy, and task storage
therefore treat compiled units exactly like Python ones.
"""

from __future__ import annotations

import inspect
import keyword
import uuid
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from typing import Annotated, Any, Literal

from pydantic import Field

from ._agent_tool import tool
from .agent.approval import (
    ApprovalDenied,
    ApprovalExpired,
    request_human_approval,
    require_human_approval,
)
from .compiled_units_host import HostServices
from .compiled_units_process import CompiledUnitError, UnitRunner, make_request
from .cron import CompiledCron
from .task import CompiledTask, registration_for, task


_JSON_TYPES: dict[str, Any] = {
    "string": str,
    "integer": int,
    "number": float,
    "boolean": bool,
    "object": dict[str, Any],
    "array": list[Any],
}


@dataclass(frozen=True, slots=True)
class UnitDescriptor:
    """One validated unit as reported by its binary."""

    name: str
    kind: str
    description: str
    input_schema: Mapping[str, Any]
    resumable: bool
    options: Mapping[str, Any]
    source: str
    language: str


class EffectApplier:
    """Apply effects from successful calls through Harnest's task queue."""

    def __init__(self) -> None:
        self._tasks: dict[str, Any] = {}

    def bind_tasks(self, tasks: Mapping[str, Any]) -> None:
        """Record every task a unit may defer, Python or compiled, by short name."""

        self._tasks.update(tasks)

    async def apply(self, effects: Any, call_id: str) -> None:
        """Queue each requested task with a per-call idempotency key."""

        if not isinstance(effects, list):
            raise CompiledUnitError("compiled unit effects must be a list")
        for index, effect in enumerate(effects):
            deferred = effect.get("defer_task") if isinstance(effect, dict) else None
            if not isinstance(deferred, dict):
                raise CompiledUnitError(f"unsupported compiled unit effect: {effect!r}")
            await self._defer(deferred, f"{call_id}:{index}")

    async def _defer(self, deferred: Mapping[str, Any], key: str) -> None:
        """Resolve the named task and queue it once per key."""

        name = deferred.get("task")
        target = self._tasks.get(name) if isinstance(name, str) else None
        if target is None:
            raise CompiledUnitError(f"compiled unit asked to defer unknown task {name!r}")
        arguments = deferred.get("input") or {}
        if not isinstance(arguments, dict):
            raise CompiledUnitError("defer_task input must be an object")
        await target.defer(**arguments, idempotency_key=key)


@dataclass(frozen=True, slots=True)
class UnitInvoker:
    """Call units over the protocol and turn outcomes into Python results."""

    runner: UnitRunner
    effects: EffectApplier
    default_timeout: float
    host: HostServices | None = None

    async def invoke(
        self,
        descriptor: UnitDescriptor,
        arguments: dict[str, Any],
        *,
        approvals: bool,
        timeout: float | None = None,
    ) -> Any:
        """Run one call, pausing for a human when the unit asks for approval."""

        effective_timeout = self._resolve_timeout(descriptor, timeout)
        call = _call_context(descriptor, effective_timeout)
        response = await self._send(
            "invoke", descriptor, call, timeout=effective_timeout, input=arguments
        )
        # Only model-callable tools may pause for human approval; tasks, crons, and hooks fail fast.
        if "suspend" in response:
            if not approvals:
                raise CompiledUnitError(
                    f"{descriptor.kind} {descriptor.name!r} cannot request approval; only tools can"
                )
            return await self._approve(descriptor, call, response["suspend"], arguments)
        return await self._finish(descriptor, call, response)

    async def _approve(
        self,
        descriptor: UnitDescriptor,
        call: dict[str, Any],
        suspension: Mapping[str, Any],
        arguments: dict[str, Any],
    ) -> Any:
        """Ask a human, then deliver the decision to the unit's resume handler."""

        if not descriptor.resumable:
            raise CompiledUnitError(
                f"tool {descriptor.name!r} requested approval but has no OnResume handler"
            )
        message = str(suspension.get("message") or f"Approve {descriptor.name}?")
        # Approval messages are format templates; unit text must stay literal.
        message = message.replace("{", "{{").replace("}", "}}")
        state = suspension.get("state")
        try:
            # The same arguments re-suspend deterministically when Harnest replays
            # the call with a one-time grant, so both approval models apply.
            async with request_human_approval(
                action=f"compiled.{descriptor.name}", message=message, arguments=arguments
            ):
                return await self._resume(descriptor, call, state, approved=True)
        except (ApprovalDenied, ApprovalExpired):
            return await self._resume(descriptor, call, state, approved=False)

    async def _resume(
        self, descriptor: UnitDescriptor, call: dict[str, Any], state: Any, *, approved: bool
    ) -> Any:
        """Send the decision and require a final answer."""

        response = await self._send(
            "resume", descriptor, call, state=state, decision={"approved": approved}
        )
        if "suspend" in response:
            raise CompiledUnitError(f"tool {descriptor.name!r} asked for approval twice")
        return await self._finish(descriptor, call, response)

    async def _finish(
        self, descriptor: UnitDescriptor, call: dict[str, Any], response: Mapping[str, Any]
    ) -> Any:
        """Apply effects only after success and surface failures as errors."""

        if "failed" in response:
            failure = response["failed"] if isinstance(response["failed"], dict) else {}
            raise CompiledUnitError(
                f"{descriptor.kind} {descriptor.name!r} failed: {failure.get('message', 'unknown error')}"
            )
        if "done" not in response:
            raise CompiledUnitError(f"{descriptor.name!r} returned no result")
        await self.effects.apply(response.get("effects") or [], call["call_id"])
        return response["done"]

    async def _send(
        self,
        op: str,
        descriptor: UnitDescriptor,
        call: dict[str, Any],
        *,
        timeout: float | None = None,
        **fields: Any,
    ) -> dict[str, Any]:
        """Journal the unit reply before applying effects or parking for approval."""
        from ._journal import current
        from ._record_checkpoints import digest

        effective_timeout = self._resolve_timeout(descriptor, timeout)
        active = current()
        # Non-durable units or calls outside an active durability run talk to the runner directly.
        if active is None or not descriptor.options.get("durable"):
            return await self._exchange(op, descriptor, call, fields, effective_timeout)
        name = f"{descriptor.kind}.{descriptor.name}.{op}"
        key = active.position("unit", name)
        # Deferred effects use call_id as their idempotency key across process loss.
        if op == "invoke":
            # Resume belongs to the same logical call as its original suspension.
            call["call_id"] = digest(key)[:32]

        async def exchange() -> dict[str, Any]:
            """Only commit a completed protocol boundary, leaving failures retryable."""
            response = await self._exchange(op, descriptor, call, fields, effective_timeout)
            if "failed" in response or not ("done" in response or "suspend" in response):
                await self._finish(descriptor, call, response)
            return response

        return await active.call("unit", key, name, exchange)

    async def _exchange(
        self,
        op: str,
        descriptor: UnitDescriptor,
        call: dict[str, Any],
        fields: dict[str, Any],
        timeout: float | None = None,
    ) -> dict[str, Any]:
        """Use the configured timeout for a live request to the language process."""
        request = make_request(op, descriptor.name, ctx=call, **fields)
        host = self.host.handle if self.host is not None else None
        return await self.runner.call(request, self._resolve_timeout(descriptor, timeout), host)

    def with_exec_runner(self) -> UnitInvoker:
        """Return an exec-mode invoker sharing command, env, and callbacks for sync one-shot calls."""

        # Reuse the current invoker directly when it already runs in stateless exec mode.
        if self.runner.mode == "exec":
            return self
        environment = dict(self.runner._environment)
        environment["HARNEST_UNIT_MODE"] = "exec"
        exec_runner = UnitRunner(
            self.runner.command,
            mode="exec",
            max_concurrency=1,
            environment=environment,
            root=self.runner._root,
        )
        return UnitInvoker(
            runner=exec_runner,
            effects=self.effects,
            default_timeout=self.default_timeout,
            host=self.host,
        )

    def _resolve_timeout(self, descriptor: UnitDescriptor, override: float | None) -> float:
        """Prefer an explicit per-call timeout over descriptor and runner defaults."""

        # An explicit caller timeout wins when provided and strictly positive.
        if override is not None:
            if override <= 0:
                raise CompiledUnitError("unit call timeout must be positive")
            return float(override)
        return self._timeout(descriptor)

    def _timeout(self, descriptor: UnitDescriptor) -> float:
        """Return the descriptor's timeout_seconds option or the runner default."""

        configured = descriptor.options.get("timeout_seconds")
        return (
            float(configured)
            if isinstance(configured, int) and configured > 0
            else self.default_timeout
        )


def _call_context(descriptor: UnitDescriptor, timeout: float) -> dict[str, Any]:
    """Describe the caller: run, call, principal, and deadline."""

    from . import context

    try:
        active = context.current()
        invocation_id, principal = active.invocation_id, active.user_id
    except Exception:
        # Direct calls outside a managed invocation still run, without identity.
        invocation_id, principal = "", None
    return {
        "invocation_id": invocation_id,
        "call_id": uuid.uuid4().hex,
        "principal": principal,
        "deadline_ms": int(timeout * 1000),
    }


def unit_signature(descriptor: UnitDescriptor) -> inspect.Signature:
    """Build a keyword-only signature frameworks can read like a Python tool's."""

    schema = descriptor.input_schema
    properties = schema.get("properties") or {}
    required = set(schema.get("required") or ())
    parameters = []
    for name, field in sorted(properties.items(), key=lambda item: item[0] not in required):
        if not name.isidentifier() or keyword.iskeyword(name):
            raise CompiledUnitError(
                f"{descriptor.source}: input field {name!r} must be a valid Python name; "
                'rename it with a json tag such as `json:"order_id"`'
            )
        optional = name not in required
        parameters.append(
            inspect.Parameter(
                name,
                inspect.Parameter.KEYWORD_ONLY,
                annotation=_annotation(field, optional=optional),
                **({"default": None} if optional else {}),
            )
        )
    return inspect.Signature(parameters, return_annotation=Any)


def _annotation(field: Any, *, optional: bool = False) -> Any:
    """Map a JSON Schema property to a Python type that keeps its metadata.

    Framework schema builders read pydantic ``Field`` metadata, so descriptions,
    bounds, and enums declared on the Go struct reach the model unchanged.
    """

    if not isinstance(field, dict):
        return Any
    base = _base_type(field)
    if optional:
        base = base | None
    constraints = {
        name: field[key]
        for key, name in (("description", "description"), ("minimum", "ge"), ("maximum", "le"))
        if key in field
    }
    return Annotated[base, Field(**constraints)] if constraints else base


def _base_type(field: Mapping[str, Any]) -> Any:
    """Choose the plain Python type for one schema property."""

    enum = field.get("enum")
    if isinstance(enum, list) and enum and all(isinstance(item, str) for item in enum):
        return Literal[tuple(enum)]
    kind = field.get("type")
    if kind == "array":
        item = _JSON_TYPES.get((field.get("items") or {}).get("type"), Any)
        return list[item] if item in (str, int, float, bool) else list[Any]
    return _JSON_TYPES.get(kind, Any)


def _callable(
    descriptor: UnitDescriptor,
    invoker: UnitInvoker,
    *,
    approvals: bool,
) -> Callable[..., Any]:
    """Create the async function a decorator will register for this unit."""

    signature = unit_signature(descriptor)

    async def call_unit(**arguments: Any) -> Any:
        # Optional fields the model omitted stay absent rather than null.
        provided = {key: value for key, value in arguments.items() if value is not None}
        return await invoker.invoke(descriptor, provided, approvals=approvals)

    call_unit.__name__ = call_unit.__qualname__ = descriptor.name
    call_unit.__doc__ = descriptor.description
    call_unit.__module__ = f"harnest.compiled.{descriptor.kind}s"
    call_unit.__signature__ = signature  # type: ignore[attr-defined]
    call_unit.__annotations__ = {
        **{parameter.name: parameter.annotation for parameter in signature.parameters.values()},
        "return": Any,
    }
    return call_unit


def tool_callable(descriptor: UnitDescriptor, invoker: UnitInvoker) -> Callable[..., Any]:
    """Register a compiled tool through @tool, adding approval when declared."""

    from . import durable

    register = durable.tool if descriptor.options.get("durable") else tool
    governed = register(description=descriptor.description)(_callable(descriptor, invoker, approvals=True))
    approval = descriptor.options.get("approval")
    if isinstance(approval, str) and approval.strip():
        on_deny = descriptor.options.get("on_deny", "tell_model")
        return require_human_approval(message=approval, on_deny=on_deny)(governed)
    return governed


def task_record(
    descriptor: UnitDescriptor, invoker: UnitInvoker, application_name: str
) -> CompiledTask:
    """Register a compiled task under the same stable name a Python task gets."""

    authored = _queued(descriptor, invoker)
    definition = registration_for(authored)
    assert definition is not None
    return CompiledTask(
        name=f"harnest.{application_name}.tasks.{descriptor.name}",
        source=descriptor.source,
        definition=definition,
        authored=authored,
    )


def cron_records(
    descriptor: UnitDescriptor, invoker: UnitInvoker, application_name: str
) -> tuple[CompiledTask, CompiledCron]:
    """Give a compiled cron job its own task and fixed schedule, like @cron."""

    authored = _queued(descriptor, invoker)
    definition = registration_for(authored)
    assert definition is not None
    target = CompiledTask(
        name=f"harnest.{application_name}.tasks.cron.{descriptor.name}",
        source=descriptor.source,
        definition=definition,
        authored=authored,
    )
    schedule = descriptor.options.get("schedule")
    if not isinstance(schedule, str):
        raise CompiledUnitError(f"{descriptor.source}: cron jobs need a schedule")
    cron = CompiledCron(
        name=f"harnest.{application_name}.cron.{descriptor.name}",
        source=descriptor.source,
        schedule=schedule,
        timezone="UTC",
        task=target,
        arguments={},
    )
    return target, cron


def _queued(descriptor: UnitDescriptor, invoker: UnitInvoker) -> Any:
    """Wrap a unit with @task using the queue policy it declared."""

    from . import durable

    register = durable.task if descriptor.options.get("durable") else task
    queue = descriptor.options.get("queue", "default")
    retries = descriptor.options.get("max_retries", 3)
    try:
        return register(queue=queue, max_retries=retries)(
            _callable(descriptor, invoker, approvals=False)
        )
    except (TypeError, ValueError) as exc:
        raise CompiledUnitError(f"{descriptor.source}: {exc}") from exc


__all__ = [
    "EffectApplier",
    "UnitDescriptor",
    "UnitInvoker",
    "cron_records",
    "task_record",
    "tool_callable",
    "unit_signature",
]
