"""Runtime-owned OpenTelemetry configuration for compiled agents."""

from __future__ import annotations

from collections.abc import AsyncIterator

import atexit
import inspect
import json
import logging
import os
import sys
import threading
from contextlib import asynccontextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, Mapping, Sequence

try:
    from opentelemetry import trace
except ImportError:
    # OpenTelemetry is an optional extra; tracing and observability degrade cleanly when absent.
    trace = None  # type: ignore[assignment]

from harnest.frameworks.registry import require_framework


_LOCK = threading.Lock()
_STATE: "TelemetryState | None" = None
_STANDARD_RECORD_FIELDS = frozenset(logging.makeLogRecord({}).__dict__)
_TELEMETRY_INSTALL_HINT = (
    "install the optional 'telemetry' extra (harnest[telemetry]) or add opentelemetry-sdk"
)


class TelemetryExporterError(RuntimeError):
    """A runtime telemetry-exporter factory returned an invalid destination."""


@dataclass(frozen=True, slots=True)
class TelemetryExporter:
    """One named telemetry destination with optional trace and log exporters."""

    name: str
    traces: Any | None = None
    logs: Any | None = None

    def __post_init__(self) -> None:
        """Validate signal exporters without initializing external services."""

        if not isinstance(self.name, str) or not self.name.strip():
            raise ValueError("telemetry exporter name must be a non-empty string")
        object.__setattr__(self, "name", self.name.strip())
        if self.traces is None and self.logs is None:
            raise ValueError("telemetry exporter must provide traces or logs")
        _validate_signal_exporter(self.traces, signal="traces")
        _validate_signal_exporter(self.logs, signal="logs")


def _validate_signal_exporter(exporter: Any | None, *, signal: str) -> None:
    """Require the OpenTelemetry SDK contract for the selected signal."""

    if exporter is None:
        return
    try:
        if signal == "traces":
            from opentelemetry.sdk.trace.export import SpanExporter

            expected: type[Any] = SpanExporter
        else:
            from opentelemetry.sdk._logs.export import LogRecordExporter

            expected = LogRecordExporter
    except ImportError:
        raise TelemetryExporterError(
            f"telemetry {signal} exporter requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
        ) from None
    if not isinstance(exporter, expected):
        raise TypeError(
            f"telemetry {signal} exporter must implement {expected.__name__}; "
            f"got {type(exporter).__name__}"
        )


def _boolean(name: str, default: bool) -> bool:
    value = os.getenv(name)
    if value is None or not value.strip():
        return default
    normalized = value.strip().lower()
    if normalized not in {"true", "false"}:
        raise ValueError(f"{name} must be true or false")
    return normalized == "true"


def _otel_enabled() -> bool:
    if _boolean("OTEL_SDK_DISABLED", False):
        return False
    explicit = os.getenv("HARNEST_OTEL_ENABLED")
    if explicit is not None and explicit.strip():
        return _boolean("HARNEST_OTEL_ENABLED", False)
    return any(
        os.getenv(name, "").strip()
        for name in (
            "OTEL_EXPORTER_OTLP_ENDPOINT",
            "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
            "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
        )
    )


def _level() -> int:
    value = os.getenv("HARNEST_LOG_LEVEL", "INFO").strip().upper()
    level = logging.getLevelName(value)
    if not isinstance(level, int):
        raise ValueError(f"unsupported HARNEST_LOG_LEVEL: {value}")
    return level


class _JSONFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        """Serialize structured agent logs and correlate trace IDs when OpenTelemetry is installed."""

        context = (
            trace.get_current_span().get_span_context() if trace is not None else None
        )
        value: dict[str, Any] = {
            "timestamp": datetime.fromtimestamp(
                record.created, tz=timezone.utc
            ).isoformat(),
            "severity": record.levelname,
            "event": record.getMessage(),
            "logger": record.name,
        }
        if context is not None and context.is_valid:
            value["traceId"] = f"{context.trace_id:032x}"
            value["spanId"] = f"{context.span_id:016x}"
        attributes = {
            key: item
            for key, item in record.__dict__.items()
            if key not in _STANDARD_RECORD_FIELDS
            and key
            not in {
                "message",
                "asctime",
                "otelSpanID",
                "otelTraceID",
                "otelServiceName",
                "otelTraceSampled",
            }
        }
        if attributes:
            value["attributes"] = attributes
        if record.exc_info:
            value["exception"] = self.formatException(record.exc_info)
        return json.dumps(value, ensure_ascii=False, default=str)


@dataclass(slots=True)
class TelemetryState:
    """Own the providers and processors configured for one agent runtime."""

    service_name: str
    framework: str
    enabled: bool
    tracer_provider: Any | None = None
    logger_provider: Any | None = None
    owns_tracer_provider: bool = False
    owns_logger_provider: bool = False
    span_processors: tuple[Any, ...] = ()
    log_processors: tuple[Any, ...] = ()
    shutdown_called: bool = False

    def force_flush(self, timeout_millis: int = 5000) -> None:
        """Flush owned providers or only processors added to adopted providers."""

        targets = self._flush_targets()
        for target in targets:
            flush = getattr(target, "force_flush", None)
            if callable(flush):
                try:
                    flush(timeout_millis=timeout_millis)
                except TypeError:
                    flush(timeout_millis)

    def _flush_targets(self) -> tuple[Any, ...]:
        """Avoid flushing every exporter attached to a provider Harnest adopted."""

        values: list[Any] = []
        if self.owns_tracer_provider and self.tracer_provider is not None:
            values.append(self.tracer_provider)
        else:
            values.extend(self.span_processors)
        if self.owns_logger_provider and self.logger_provider is not None:
            values.append(self.logger_provider)
        else:
            values.extend(self.log_processors)
        return tuple(values)

    def shutdown(self) -> None:
        """Shut down providers or processors created and owned by Harnest."""

        if self.shutdown_called:
            return
        self.shutdown_called = True
        for target in self._shutdown_targets():
            shutdown = getattr(target, "shutdown", None)
            if callable(shutdown):
                shutdown()

    def _shutdown_targets(self) -> tuple[Any, ...]:
        """Close added processors when their adopted provider remains host-owned."""

        values: list[Any] = []
        if self.owns_logger_provider and self.logger_provider is not None:
            values.append(self.logger_provider)
        else:
            values.extend(reversed(self.log_processors))
        if self.owns_tracer_provider and self.tracer_provider is not None:
            values.append(self.tracer_provider)
        else:
            values.extend(reversed(self.span_processors))
        return tuple(values)


def resolve_telemetry_exporters(
    factories: Sequence[Any],
) -> tuple[TelemetryExporter, ...]:
    """Call discovered exporter factories only during runtime bootstrap."""

    resolved: list[TelemetryExporter] = []
    try:
        for factory in factories:
            resolved.append(_call_telemetry_factory(factory))
    except BaseException:
        _shutdown_exporters(resolved)
        raise
    names = [item.name for item in resolved]
    duplicates = sorted({name for name in names if names.count(name) > 1})
    if duplicates:
        _shutdown_exporters(resolved)
        raise TelemetryExporterError(
            "duplicate telemetry exporter names: " + ", ".join(duplicates)
        )
    return tuple(resolved)


def _shutdown_exporters(exporters: Sequence[TelemetryExporter]) -> None:
    """Release constructed destinations when runtime validation cannot continue."""

    seen: set[int] = set()
    for destination in reversed(exporters):
        for exporter in (destination.logs, destination.traces):
            if exporter is None or id(exporter) in seen:
                continue
            seen.add(id(exporter))
            shutdown = getattr(exporter, "shutdown", None)
            if callable(shutdown):
                shutdown()


def _is_missing_otel_package(error: ImportError) -> bool:
    """Distinguish a missing opentelemetry-* distribution from unrelated import errors."""

    missing = error.name or ""
    return missing == "opentelemetry" or missing.startswith("opentelemetry.")


def _call_telemetry_factory(factory: Any) -> TelemetryExporter:
    """Resolve one factory without retaining a potentially sensitive failure."""

    callback = getattr(factory, "callback", None)
    identity = getattr(factory, "identity", repr(factory))
    if not callable(callback):
        raise TelemetryExporterError(
            f"telemetry exporter factory {identity} is not callable"
        )
    failure: TelemetryExporterError | None = None
    try:
        value = callback()
    except ImportError as error:
        # Surface missing optional telemetry SDK packages with an actionable install hint.
        if _is_missing_otel_package(error):
            failure = TelemetryExporterError(
                f"telemetry exporter factory {identity} requires optional OpenTelemetry "
                f"dependencies ({error.name}); {_TELEMETRY_INSTALL_HINT}"
            )
        else:
            failure = TelemetryExporterError(
                f"telemetry exporter factory {identity} failed with "
                f"{type(error).__name__}"
            )
        value = None
    except Exception as error:
        failure = TelemetryExporterError(
            f"telemetry exporter factory {identity} failed with "
            f"{type(error).__name__}"
        )
        value = None
    if failure is not None:
        raise failure
    if inspect.isawaitable(value):
        closer = getattr(value, "close", None)
        if callable(closer):
            closer()
        raise TelemetryExporterError(
            f"telemetry exporter factory {identity} must be synchronous"
        )
    if not isinstance(value, TelemetryExporter):
        raise TelemetryExporterError(
            f"telemetry exporter factory {identity} must return "
            f"TelemetryExporter; got {type(value).__name__}"
        )
    return value


def _exporter_name(signal: str) -> str:
    explicit = os.getenv(f"OTEL_{signal.upper()}_EXPORTER")
    if explicit is not None and explicit.strip():
        return explicit.strip().lower()
    if os.getenv("OTEL_EXPORTER_OTLP_ENDPOINT", "").strip():
        return "otlp"
    current = f"OTEL_EXPORTER_OTLP_{signal.upper()}_ENDPOINT"
    other = (
        "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"
        if signal == "traces"
        else "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
    )
    if os.getenv(current, "").strip():
        return "otlp"
    if os.getenv(other, "").strip():
        return "none"
    return "otlp"


def _trace_exporter(name: str) -> Any | None:
    """Build the configured built-in trace exporter, failing clearly if OTel extras are absent."""

    if name == "none":
        return None
    if name == "console":
        try:
            from opentelemetry.sdk.trace.export import ConsoleSpanExporter
        except ImportError:
            raise TelemetryExporterError(
                f"console trace export requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
            ) from None
        return ConsoleSpanExporter()
    if name != "otlp":
        raise ValueError(f"unsupported OTEL_TRACES_EXPORTER: {name}")
    protocol = os.getenv(
        "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
        os.getenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf"),
    ).strip()
    if protocol != "http/protobuf":
        raise ValueError(
            "Harnest's bundled exporter supports OTLP http/protobuf; set "
            "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf"
        )
    try:
        from opentelemetry.exporter.otlp.proto.http.trace_exporter import (
            OTLPSpanExporter,
        )
    except ImportError:
        raise TelemetryExporterError(
            "OTLP trace export requires opentelemetry-exporter-otlp-proto-http; "
            f"{_TELEMETRY_INSTALL_HINT}"
        ) from None
    return OTLPSpanExporter()


def _log_exporter(name: str) -> Any | None:
    """Build the configured built-in log exporter, failing clearly if OTel extras are absent."""

    if name == "none":
        return None
    if name == "console":
        try:
            from opentelemetry.sdk._logs.export import ConsoleLogRecordExporter
        except ImportError:
            raise TelemetryExporterError(
                f"console log export requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
            ) from None
        return ConsoleLogRecordExporter()
    if name != "otlp":
        raise ValueError(f"unsupported OTEL_LOGS_EXPORTER: {name}")
    protocol = os.getenv(
        "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
        os.getenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf"),
    ).strip()
    if protocol != "http/protobuf":
        raise ValueError(
            "Harnest's bundled exporter supports OTLP http/protobuf; set "
            "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf"
        )
    try:
        from opentelemetry.exporter.otlp.proto.http._log_exporter import OTLPLogExporter
    except ImportError:
        raise TelemetryExporterError(
            "OTLP log export requires opentelemetry-exporter-otlp-proto-http; "
            f"{_TELEMETRY_INSTALL_HINT}"
        ) from None
    return OTLPLogExporter()


class _ConsoleHandler(logging.StreamHandler):
    """Follow stderr across temporary captures instead of retaining a closed stream."""

    def emit(self, record: logging.LogRecord) -> None:
        """Resolve the stream under the handler lock for the entire write and flush."""
        stream = sys.stderr
        if stream is None or stream.closed:
            return
        self.stream = stream
        try:
            super().emit(record)
        finally:
            # The embedding process owns the stream and may close it after the call.
            self.stream = None


def _configure_agent_logger(logger_provider: Any | None) -> None:
    """Replace only Harnest's handlers when installing console and OTLP logging."""
    agent_logger = logging.getLogger("harnest.agent")
    agent_logger.setLevel(_level())
    agent_logger.propagate = False
    for handler in tuple(agent_logger.handlers):
        if getattr(handler, "__harnest_telemetry__", False):
            agent_logger.removeHandler(handler)
            handler.close()
    if _boolean("HARNEST_LOG_CONSOLE", True):
        console = _ConsoleHandler()
        console.__harnest_telemetry__ = True
        console.setFormatter(_JSONFormatter())
        agent_logger.addHandler(console)
    if logger_provider is not None:
        try:
            from opentelemetry.instrumentation.logging.handler import LoggingHandler
        except ImportError:
            # OTel's SDK owns the handler. The instrumentation package merely
            # re-exports it in some release trains and is not required here.
            from opentelemetry.sdk._logs import LoggingHandler

        handler = LoggingHandler(level=logging.NOTSET, logger_provider=logger_provider)
        handler.__harnest_telemetry__ = True
        agent_logger.addHandler(handler)


def configure_observability(
    service_name: str,
    *,
    framework: str,
    service_version: str | None = None,
    span_exporter: Any | None = None,
    log_exporter: Any | None = None,
    exporters: Sequence[TelemetryExporter] = (),
    exporter_factories: Sequence[Any] = (),
    use_global_providers: bool = False,
    set_global_providers: bool = True,
) -> TelemetryState:
    """Configure console logging and optional OTLP traces/logs once per process."""

    global _STATE
    destinations = _validated_configuration(service_name, framework, exporters)
    with _LOCK:
        if _STATE is not None:
            return _STATE
        authored = resolve_telemetry_exporters(exporter_factories)
        destinations = _validated_destinations((*destinations, *authored))
        otel_enabled = _otel_enabled()
        enabled = _observability_enabled(
            otel_enabled, span_exporter, log_exporter, destinations
        )
        try:
            providers = _providers(
                enabled=enabled, service_name=service_name, framework=framework,
                service_version=service_version, span_exporter=span_exporter,
                log_exporter=log_exporter,
                use_global_providers=use_global_providers,
                set_global_providers=set_global_providers,
                exporters=destinations, otel_enabled=otel_enabled,
            )
        except BaseException:
            _shutdown_exporters(destinations)
            raise
        (
            tracer_provider,
            logger_provider,
            owns_tracer_provider,
            owns_logger_provider,
            span_processors,
            log_processors,
        ) = providers
        _configure_agent_logger(logger_provider)
        _STATE = TelemetryState(
            service_name=service_name.strip(),
            framework=framework,
            enabled=enabled,
            tracer_provider=tracer_provider,
            logger_provider=logger_provider,
            owns_tracer_provider=owns_tracer_provider,
            owns_logger_provider=owns_logger_provider,
            span_processors=span_processors,
            log_processors=log_processors,
        )
        if any(
            (
                _STATE.owns_tracer_provider,
                _STATE.owns_logger_provider,
                bool(_STATE.span_processors),
                bool(_STATE.log_processors),
            )
        ):
            atexit.register(_STATE.shutdown)
        return _STATE


def _validated_configuration(
    service_name: str,
    framework: str,
    exporters: Sequence[TelemetryExporter],
) -> tuple[TelemetryExporter, ...]:
    """Validate stable bootstrap inputs before claiming the process singleton."""

    if not isinstance(service_name, str) or not service_name.strip():
        raise ValueError("telemetry service_name must be a non-empty string")
    require_framework(framework, "telemetry framework")
    return _validated_destinations(exporters)


def _validated_destinations(
    exporters: Sequence[TelemetryExporter],
) -> tuple[TelemetryExporter, ...]:
    """Require typed destinations with unique stable names."""

    destinations = tuple(exporters)
    if any(not isinstance(item, TelemetryExporter) for item in destinations):
        raise TypeError("exporters must contain only TelemetryExporter values")
    names = [item.name for item in destinations]
    duplicates = sorted({name for name in names if names.count(name) > 1})
    if duplicates:
        raise TelemetryExporterError(
            "duplicate telemetry exporter names: " + ", ".join(duplicates)
        )
    return destinations


def _observability_enabled(
    otel_enabled: bool,
    span_exporter: Any | None,
    log_exporter: Any | None,
    exporters: Sequence[TelemetryExporter],
) -> bool:
    """Enable providers when any environment or authored destination exists."""

    return any(
        (
            otel_enabled,
            span_exporter is not None,
            log_exporter is not None,
            bool(exporters),
        )
    )


def _providers(
    **options: Any,
) -> tuple[
    Any | None,
    Any | None,
    bool,
    bool,
    tuple[Any, ...],
    tuple[Any, ...],
]:
    """Create providers or extend adopted providers with authored exporters."""

    if not options["enabled"]:
        return None, None, False, False, (), ()
    # Explicit Harnest telemetry export requires opentelemetry-api at minimum.
    if trace is None:
        raise TelemetryExporterError(
            f"Harnest OpenTelemetry export requires opentelemetry-api; {_TELEMETRY_INSTALL_HINT}"
        )
    resource_cache: list[Any] = []

    def get_resource() -> Any:
        """Lazily construct the SDK Resource only when Harnest creates a provider."""

        if not resource_cache:
            resource_cache.append(_telemetry_resource(options))
        return resource_cache[0]

    tracer_provider, owns_tracer = _select_tracer_provider(get_resource, options)
    logger_provider, owns_logger = _select_logger_provider(
        get_resource, options, adopted_tracer=not owns_tracer
    )
    span_exporters = _signal_exporters(
        options, "traces", include_environment=owns_tracer
    )
    log_exporters = _signal_exporters(
        options, "logs", include_environment=owns_logger
    )
    span_processors, log_processors = _attach_exporters(
        tracer_provider,
        logger_provider,
        span_exporters,
        log_exporters,
    )
    _publish_global_providers(
        options,
        tracer_provider=tracer_provider,
        logger_provider=logger_provider,
        owns_tracer=owns_tracer,
        owns_logger=owns_logger,
    )
    return (
        tracer_provider,
        logger_provider,
        owns_tracer,
        owns_logger,
        span_processors,
        log_processors,
    )


def _publish_global_providers(
    options: Mapping[str, Any],
    *,
    tracer_provider: Any | None,
    logger_provider: Any | None,
    owns_tracer: bool,
    owns_logger: bool,
) -> None:
    """Publish Harnest-owned providers globally without overwriting user-configured providers."""

    if not options["set_global_providers"]:
        return
    if owns_tracer and tracer_provider is not None and trace is not None:
        # Never replace a non-proxy TracerProvider already registered by user/BYO-OTel code.
        if not _is_user_configured_tracer_provider(trace.get_tracer_provider()):
            trace.set_tracer_provider(tracer_provider)
    if owns_logger and logger_provider is not None:
        from opentelemetry import _logs

        _logs.set_logger_provider(logger_provider)


def _telemetry_resource(options: Mapping[str, Any]) -> Any:
    """Build the shared resource used by providers Harnest creates."""

    try:
        from opentelemetry.sdk.resources import Resource
    except ImportError:
        raise TelemetryExporterError(
            f"Harnest OpenTelemetry providers require opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
        ) from None

    attributes = {
        "service.name": os.getenv("OTEL_SERVICE_NAME", options["service_name"]).strip(),
        "harnest.framework": options["framework"],
    }
    if options["service_version"]:
        attributes["service.version"] = options["service_version"]
    return Resource.create(attributes)


def _has_explicit_signal_exporters(options: Mapping[str, Any], signal: str) -> bool:
    """Report whether the caller explicitly registered Harnest exporters for one signal."""

    key = "span_exporter" if signal == "traces" else "log_exporter"
    if options[key] is not None:
        return True
    return any(getattr(item, signal) is not None for item in options["exporters"])


def _is_user_configured_tracer_provider(provider: Any) -> bool:
    """Detect a non-proxy global TracerProvider installed by user or BYO-OTel code."""

    if trace is None or provider is None:
        return False
    proxy_type = getattr(trace, "ProxyTracerProvider", None)
    noop_type = getattr(trace, "NoOpTracerProvider", None)
    ignored = tuple(item for item in (proxy_type, noop_type) if isinstance(item, type))
    if ignored and isinstance(provider, ignored):
        return False
    return callable(getattr(provider, "get_tracer", None))


def _select_tracer_provider(
    resource_factory: Any, options: Mapping[str, Any]
) -> tuple[Any, bool]:
    """Adopt a user-configured or capable tracer provider, or create a signal-local SDK provider."""

    assert trace is not None
    current = trace.get_tracer_provider()
    if _can_adopt(current, "add_span_processor", options):
        return current, False
    # Respect an existing BYO-OTel provider even without add_span_processor or opentelemetry-sdk.
    adoption_enabled = (
        options["use_global_providers"] or options["set_global_providers"]
    )
    if (
        adoption_enabled
        and _is_user_configured_tracer_provider(current)
        and not _has_explicit_signal_exporters(options, "traces")
    ):
        return current, False
    try:
        from opentelemetry.sdk.trace import TracerProvider
    except ImportError:
        raise TelemetryExporterError(
            f"Harnest OpenTelemetry tracing requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
        ) from None
    return TracerProvider(resource=resource_factory(), shutdown_on_exit=False), True


def _select_logger_provider(
    resource_factory: Any, options: Mapping[str, Any], *, adopted_tracer: bool
) -> tuple[Any | None, bool]:
    """Adopt a capable logger provider or create a signal-local SDK provider when needed."""

    try:
        from opentelemetry import _logs
    except ImportError:
        _logs = None
    if _logs is not None:
        current = _logs.get_logger_provider()
        if _can_adopt(current, "add_log_record_processor", options):
            return current, False
    try:
        from opentelemetry.sdk._logs import LoggerProvider
    except ImportError:
        # Pure BYO-OTel setups with an adopted tracer provider and no Harnest log exporters
        # should not fail solely because opentelemetry-sdk is absent.
        if adopted_tracer and not _has_explicit_signal_exporters(options, "logs"):
            return None, False
        raise TelemetryExporterError(
            f"Harnest OpenTelemetry logging requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
        ) from None
    return LoggerProvider(resource=resource_factory(), shutdown_on_exit=False), True


def _can_adopt(provider: Any, method: str, options: Mapping[str, Any]) -> bool:
    """Adopt globals only when requested and capable of accepting processors."""

    adoption_enabled = (
        options["use_global_providers"] or options["set_global_providers"]
    )
    return adoption_enabled and callable(getattr(provider, method, None))


def _signal_exporters(
    options: Mapping[str, Any], signal: str, *, include_environment: bool
) -> tuple[Any, ...]:
    """Select the default signal exporter and all authored destinations."""

    key = "span_exporter" if signal == "traces" else "log_exporter"
    values: list[Any] = []
    explicit = options[key]
    if explicit is not None:
        values.append(explicit)
    elif include_environment and options["otel_enabled"]:
        factory = _trace_exporter if signal == "traces" else _log_exporter
        selected = factory(_exporter_name(signal))
        if selected is not None:
            values.append(selected)
    values.extend(
        getattr(destination, signal)
        for destination in options["exporters"]
        if getattr(destination, signal) is not None
    )
    return tuple(values)


def _load_batch_processors() -> tuple[Any, Any]:
    """Import OpenTelemetry SDK batch processors or raise an actionable install hint."""

    try:
        from opentelemetry.sdk.trace.export import BatchSpanProcessor
        from opentelemetry.sdk._logs.export import BatchLogRecordProcessor
    except ImportError:
        raise TelemetryExporterError(
            f"attaching telemetry exporters requires opentelemetry-sdk; {_TELEMETRY_INSTALL_HINT}"
        ) from None
    return BatchSpanProcessor, BatchLogRecordProcessor


def _attach_signal_processors(
    provider: Any,
    method: str,
    exporters: Sequence[Any],
    processor_type: Any,
    label: str,
) -> tuple[Any, ...]:
    """Create and validate batch processors for one telemetry signal."""

    if not exporters:
        return ()
    adder = getattr(provider, method, None)
    if not callable(adder):
        raise TelemetryExporterError(
            f"the active {label} provider cannot accept telemetry exporters"
        )
    return tuple(processor_type(item) for item in exporters)


def _attach_exporters(
    tracer_provider: Any,
    logger_provider: Any,
    span_exporters: Sequence[Any],
    log_exporters: Sequence[Any],
) -> tuple[tuple[Any, ...], tuple[Any, ...]]:
    """Attach one batch processor per destination and return owned additions."""

    # Skip SDK processor imports altogether when BYO-OTel owns export and no Harnest exporters exist.
    if not span_exporters and not log_exporters:
        return (), ()
    batch_span, batch_log = _load_batch_processors()
    span_processors = _attach_signal_processors(
        tracer_provider, "add_span_processor", span_exporters, batch_span, "tracer"
    )
    log_processors = _attach_signal_processors(
        logger_provider, "add_log_record_processor", log_exporters, batch_log, "logger"
    )
    try:
        for processor in span_processors:
            tracer_provider.add_span_processor(processor)
        for processor in log_processors:
            logger_provider.add_log_record_processor(processor)
    except BaseException:
        _shutdown_processors((*log_processors, *span_processors))
        raise
    return span_processors, log_processors


def _shutdown_processors(processors: Sequence[Any]) -> None:
    """Release batch workers when provider attachment cannot complete."""

    for processor in reversed(processors):
        shutdown = getattr(processor, "shutdown", None)
        if callable(shutdown):
            shutdown()


def get_tracer(name: str, *, version: str | None = None) -> Any:
    """Return a tracer from Harnest's configured, global, or no-op telemetry provider."""

    state = _STATE
    if state is not None and state.tracer_provider is not None:
        return state.tracer_provider.get_tracer(name, version)
    # Fall back to a zero-overhead stub when opentelemetry-api is not installed.
    if trace is None:
        from .tracing import _NOOP_TRACER

        return _NOOP_TRACER
    return trace.get_tracer(name, version)


def instrument_fastapi(app: Any, state: TelemetryState) -> None:
    """Attach server request spans to one FastAPI application when instrumentation is installed."""

    if not state.enabled or state.tracer_provider is None:
        return
    _attach_telemetry_lifecycle(app, state)
    if getattr(app, "_is_instrumented_by_opentelemetry", False):
        return
    try:
        from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor
    except ImportError:
        # Teams bringing their own OTel setup may intentionally omit FastAPI auto-instrumentation.
        return

    excluded_urls = os.getenv("HARNEST_OTEL_EXCLUDED_URLS")
    if excluded_urls is None:
        excluded_urls = os.getenv(
            "OTEL_PYTHON_FASTAPI_EXCLUDED_URLS",
            (
                "/healthz,/.well-known/agent-card.json,"
                "/sessions/.*,/responses/.*,/approvals/.*,/client-tools/.*"
            ),
        )
    FastAPIInstrumentor.instrument_app(
        app,
        tracer_provider=state.tracer_provider,
        excluded_urls=excluded_urls,
    )


def _attach_telemetry_lifecycle(app: Any, state: TelemetryState) -> None:
    """Shut down owned providers and processors after the application lifespan."""

    router = getattr(app, "router", None)
    original = getattr(router, "lifespan_context", None)
    if not callable(original) or getattr(app, "__harnest_telemetry_lifespan__", False):
        return

    @asynccontextmanager
    async def lifespan(application: Any) -> AsyncIterator[None]:
        """Flush telemetry after the application and its resources shut down."""

        try:
            async with original(application):
                yield
        finally:
            state.shutdown()

    router.lifespan_context = lifespan
    app.__harnest_telemetry_lifespan__ = True


def _reset_for_testing() -> None:
    global _STATE
    with _LOCK:
        if _STATE is not None:
            _STATE.shutdown()
        _STATE = None
        _configure_agent_logger(None)


__all__ = [
    "TelemetryExporter",
    "TelemetryExporterError",
    "TelemetryState",
    "configure_observability",
    "get_tracer",
    "instrument_fastapi",
    "resolve_telemetry_exporters",
]
