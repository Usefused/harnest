"""Typed authoring surface for the optional Threadify Harnest Extension."""

from collections.abc import Callable, Mapping, Sequence
from contextlib import AbstractAsyncContextManager, AbstractContextManager
from dataclasses import dataclass
from typing import Any, Literal, TypeVar

from opentelemetry.sdk.trace import ReadableSpan
from opentelemetry.trace import Span
from threadify import (
    ArchivedStep as ArchivedStep,
    ArchivedThread as ArchivedThread,
    Connection as Connection,
    DataRetriever as DataRetriever,
    DuplicateStepError as DuplicateStepError,
    Notification as Notification,
    RefQuery as RefQuery,
    StepResult as StepResult,
    Threadify as Threadify,
    ThreadifyFactory as ThreadifyFactory,
    ThreadifySpanExporter as ThreadifySpanExporter,
    ThreadInstance as ThreadInstance,
    ThreadStep as ThreadStep,
    is_duplicate_error as is_duplicate_error,
)

from harnest.extensions import Extension, ExtensionContext
from harnest.http import HTTPCallRequest, HTTPLifecycleContext, HTTPResponseHead
from harnest.lifecycle import LifecycleContext
from harnest.lifecycle_transition import Next
from harnest.runtime_contract import AgentInfo, InvocationRequest, SessionRecord
from harnest.telemetry import TelemetryExporter

Handler = Callable[[ThreadifyDelivery], Any]
HandlerT = TypeVar("HandlerT", bound=Handler)
StepStatus = Literal["success", "failed", "error"]

@dataclass(frozen=True)
class BusinessFilter:
    spans: tuple[str, ...] = ...
    attributes: tuple[str, ...] = ...
    max_string_length: int = ...

    def sanitize(
        self, span: ReadableSpan, *, service_name: str
    ) -> ReadableSpan | None: ...

class ThreadifyTelemetry:
    def __init__(
        self,
        *,
        service_name: str,
        filter: BusinessFilter | None = None,
        business_tools: tuple[str, ...] = (),
        otlp_endpoint: str | None = None,
        otlp_headers: Mapping[str, str] | None = None,
        timeout: float = 10.0,
        max_sessions: int = 10000,
    ) -> None: ...
    @property
    def native(self) -> Connection: ...
    def telemetry_exporter(self) -> TelemetryExporter: ...
    def start(self, connection: Connection) -> None: ...
    async def stop(self) -> None: ...
    async def session(
        self, *, user_id: str, session_id: str
    ) -> ThreadInstance | None: ...
    def annotate(self, span: Span, user_id: str, session_id: str) -> None: ...
    async def session_created(
        self, info: AgentInfo, session: SessionRecord
    ) -> None: ...
    async def before_invocation(
        self, lifecycle_context: LifecycleContext, request: InvocationRequest
    ) -> Next[Any]: ...
    def request_scope(
        self, http_context: HTTPLifecycleContext, request: HTTPCallRequest
    ) -> AbstractAsyncContextManager[None]: ...
    def after_http(
        self, http_context: HTTPLifecycleContext, response: HTTPResponseHead
    ) -> Next[Any]: ...
    async def current_thread(self) -> ThreadInstance | None: ...
    def step(
        self, name: str, *, attributes: Mapping[str, Any] | None = None
    ) -> AbstractContextManager[Span]: ...
    def tool_completed(self, active: Any, result: Any) -> Next[Any]: ...
    def tool_failed(self, active: Any, error: BaseException) -> None: ...
    async def export_spans(self, spans: Sequence[ReadableSpan]) -> None: ...

@dataclass(frozen=True, slots=True)
class ThreadifySettings:
    engine_url: str
    api_key: str
    service_name: str
    subscription_api_key: str | None = ...
    max_in_flight: int = ...
    connect_timeout: float = ...
    debug: bool = ...

    @classmethod
    def from_environment(cls, default_service_name: str) -> ThreadifySettings: ...

class ThreadifyDelivery:
    def __init__(
        self, owner: ThreadifyExtension, notification: Notification
    ) -> None: ...
    @property
    def notification(self) -> Notification: ...
    @property
    def connection(self) -> Connection: ...
    async def join(self, *, role: str = "") -> ThreadInstance: ...
    async def record_step(
        self,
        step_name: str,
        *,
        status: StepStatus = "success",
        context: Mapping[str, Any] | None = None,
        message: str | None = None,
        role: str = "",
        idempotency_key: str | None = None,
    ) -> StepResult: ...
    async def complete(self, reason: str | Mapping[str, Any] = "") -> Any: ...

class ThreadifyContext(ExtensionContext):
    def __init__(self, extension_name: str, owner: ThreadifyExtension) -> None: ...
    @property
    def connection(self) -> Connection: ...
    async def thread(
        self, thread_key: str, options: Mapping[str, Any] | None = None
    ) -> ThreadInstance: ...
    async def join_thread(
        self, thread_id: str, *, role: str = ""
    ) -> ThreadInstance: ...
    async def record_step(
        self,
        thread_id: str,
        step_name: str,
        *,
        status: StepStatus = "success",
        context: Mapping[str, Any] | None = None,
        message: str | None = None,
        role: str = "",
        idempotency_key: str | None = None,
    ) -> StepResult: ...
    async def complete_thread(
        self, thread_id: str, *, reason: str | Mapping[str, Any] = ""
    ) -> Any: ...

class ThreadifyExtension(Extension[ThreadifyContext]):
    telemetry: ThreadifyTelemetry | None

    def __init__(self) -> None: ...
    def on(self, event: str, step_name: str = "") -> Callable[[HandlerT], HandlerT]: ...
    async def start(self, start_context: Any) -> None: ...
    async def stop(self) -> None: ...
    def create_context(self, base: ExtensionContext) -> ThreadifyContext: ...
    @property
    def connection(self) -> Connection: ...
    async def thread(
        self, thread_key: str, options: Mapping[str, Any] | None = None
    ) -> ThreadInstance: ...
    async def join_thread(
        self, thread_id: str, *, role: str = ""
    ) -> ThreadInstance: ...
    async def record_step(
        self, thread_id: str, step_name: str, **kwargs: Any
    ) -> StepResult: ...
    async def complete_thread(
        self, thread_id: str, *, reason: str | Mapping[str, Any] = ""
    ) -> Any: ...

extension: ThreadifyExtension
threadify: ThreadifyExtension
