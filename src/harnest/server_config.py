"""Validated configuration for the server embedded in a compiled agent."""

from __future__ import annotations

from dataclasses import dataclass, field, replace
import math
import os
from pathlib import Path
import re
import shutil
import stat
from typing import Any, Callable, Literal, Mapping

import yaml


SERVER_CONFIG_FILENAME = "server.yaml"
_API_VERSION = "harnest.dev/v1alpha1"
_MAX_CONFIG_BYTES = 64 * 1024
_MAX_REQUEST_BYTES = 1024 * 1024 * 1024
_ENVIRONMENT_REFERENCE_PATTERN = re.compile(r"^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$")
_SIZE_PATTERN = re.compile(r"^([1-9][0-9]*)(B|KiB|MiB|GiB)?$")
_SIZE_MULTIPLIERS = {
    None: 1,
    "B": 1,
    "KiB": 1024,
    "MiB": 1024 * 1024,
    "GiB": 1024 * 1024 * 1024,
}


class ServerConfigError(ValueError):
    """Server settings are unsafe or do not match the public contract."""


@dataclass(frozen=True, slots=True)
class HTTPServerConfig:
    """Configure the compiled agent's HTTP listener and request concurrency."""

    host: str = "127.0.0.1"
    port: int = 1907
    allow_remote: bool = False
    request_timeout_seconds: float = 300
    max_concurrent_requests: int = 8


@dataclass(frozen=True, slots=True)
class ServerLimits:
    """Set transport-independent limits enforced by the agent server."""

    max_request_bytes: int = 1024 * 1024


@dataclass(frozen=True, slots=True)
class PlaygroundConfig:
    """Control whether the local agent playground is exposed."""

    # Compiled production artifacts keep Playground disabled unless explicitly opted in.
    enabled: bool = False


@dataclass(frozen=True, slots=True)
class TLSServerConfig:
    """Configure optional TLS and mutual-TLS settings for the standalone server."""

    cert_file: str | None = None
    key_file: str | None = None
    ca_certs: str | None = None
    client_auth: Literal["none", "optional", "required"] = "none"

    @property
    def enabled(self) -> bool:
        """Report whether TLS serving is enabled by a configured certificate pair."""

        return self.cert_file is not None and self.key_file is not None


@dataclass(frozen=True, slots=True)
class ServerConfig:
    """Group validated listener, limit, UI, transport, and principal policy."""

    http: HTTPServerConfig = HTTPServerConfig()
    limits: ServerLimits = ServerLimits()
    playground: PlaygroundConfig = PlaygroundConfig()
    tls: TLSServerConfig = field(default_factory=TLSServerConfig)
    live: bool = False
    agent_principal: Literal["optional", "required"] = "optional"
    openapi: bool = True
    agui: bool = False
    a2a: bool = False
    framework_server: bool = False

    def with_overrides(
        self,
        *,
        host: str | None = None,
        port: int | None = None,
        request_timeout_seconds: float | None = None,
        max_concurrent_requests: int | None = None,
        allow_remote: bool | None = None,
        tls_cert_file: str | None = None,
        tls_key_file: str | None = None,
        tls_ca_certs: str | None = None,
        tls_client_auth: Literal["none", "optional", "required"] | None = None,
    ) -> "ServerConfig":
        """Apply the compiled launcher's explicit operational overrides."""

        http = replace(
            self.http,
            host=self.http.host if host is None else host,
            port=self.http.port if port is None else port,
            request_timeout_seconds=(
                self.http.request_timeout_seconds
                if request_timeout_seconds is None
                else request_timeout_seconds
            ),
            max_concurrent_requests=(
                self.http.max_concurrent_requests
                if max_concurrent_requests is None
                else max_concurrent_requests
            ),
            allow_remote=self.http.allow_remote if allow_remote is None else allow_remote,
        )
        tls = _merge_tls_overrides(
            self.tls,
            cert_file=tls_cert_file,
            key_file=tls_key_file,
            ca_certs=tls_ca_certs,
            client_auth=tls_client_auth,
        )
        return replace(self, http=_validate_http(http), tls=_validate_tls(tls))


DEFAULT_SERVER_CONFIG = ServerConfig()
_EMBEDDED_DEFAULT_SERVER_CONFIG = ServerConfig(live=True)
_OPTIONAL_TLS_MISSING: Any = object()
_LISTENER_ONLY_FIELDS = frozenset(
    {
        "http.port",
        "http.allowRemote",
        "tls.certFile",
        "tls.keyFile",
        "tls.caCerts",
        "tls.clientAuth",
    }
)
DEFAULT_SERVER_YAML = """apiVersion: harnest.dev/v1alpha1
kind: Server
openapi: true
a2a: false
agui: false
live: false
frameworkServer: false
agentPrincipal: optional
http:
  host: 127.0.0.1
  port: 1907
  allowRemote: false
  requestTimeoutSeconds: 300
  maxConcurrentRequests: 8
limits:
  maxRequestBytes: 1MiB
playground:
  enabled: false
"""


class _UniqueKeyLoader(yaml.SafeLoader):
    pass


def _construct_mapping(loader: Any, node: Any, deep: bool = False) -> dict[Any, Any]:
    """Reject ambiguous keys in both project and legacy server documents."""

    seen: set[Any] = set()
    for key_node, _value_node in node.value:
        key = loader.construct_object(key_node, deep=False)
        # Restrict keys before set membership so complex YAML keys fail cleanly.
        if not isinstance(key, str):
            raise ServerConfigError("configuration mapping keys must be strings")
        # Never let YAML silently choose the last security-sensitive setting.
        if key in seen:
            raise ServerConfigError(f"duplicate configuration key: {key}")
        seen.add(key)
    return yaml.SafeLoader.construct_mapping(loader, node, deep=deep)


_UniqueKeyLoader.add_constructor(
    yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG,
    _construct_mapping,
)


def load_server_config(
    path: str | Path,
    *,
    environment: Mapping[str, str] | None = None,
) -> ServerConfig:
    """Load server.yaml and resolve exact environment references."""

    effective_environment = os.environ if environment is None else environment
    return _load_server_config(path, effective_environment)


def load_app_server_config(
    path: str | Path,
    *,
    environment: Mapping[str, str] | None = None,
    explicit_fields: frozenset[str] = frozenset(),
) -> ServerConfig:
    """Load compiled server.yaml for in-process app embedding without listener-only env failures."""

    config_path = Path(path)
    # Artifacts compiled without server.yaml preserve the historical embedding defaults.
    if not config_path.exists() and not config_path.is_symlink():
        return _EMBEDDED_DEFAULT_SERVER_CONFIG
    effective_environment = os.environ if environment is None else environment
    # Listener-only fields and explicit caller overrides still pass template syntax
    # validation without requiring unrelated deployment environment variables.
    deferred_fields = _LISTENER_ONLY_FIELDS | frozenset(explicit_fields)
    return _decode_config(
        _read_yaml(config_path),
        config_path,
        effective_environment,
        deferred_fields=deferred_fields,
    )


def validate_server_config_template(path: str | Path) -> None:
    """Validate authored structure without resolving deployment environment."""

    _load_server_config(path, None)


def load_compile_server_capabilities(path: str | Path) -> dict[str, bool]:
    """Read transport capability flags at compile time without requiring deployment env vars.

    Unresolved ``${ENV}`` references stay conservatively enabled so embedded executable
    pruning never removes a transport or server surface that runtime configuration may enable.
    """

    root = _read_yaml(Path(path))
    if not isinstance(root, Mapping):
        raise ServerConfigError(f"{path}: server.yaml must be a mapping")
    playground_raw = root.get("playground")
    playground_value = (
        playground_raw.get("enabled") if isinstance(playground_raw, Mapping) else False
    )
    framework_raw = root.get("frameworkServer", False)
    # A dynamic ${ENV} frameworkServer toggle can select either surface at runtime.
    framework_dynamic = _is_environment_reference(framework_raw)
    framework_server = True if framework_dynamic else bool(framework_raw)
    neutral_server = True if framework_dynamic else not framework_server
    return {
        "a2a": _compile_boolean_capability(root.get("a2a", False)),
        "agui": _compile_boolean_capability(root.get("agui", False)),
        "live": _compile_boolean_capability(root.get("live", False)),
        "playground": _compile_boolean_capability(playground_value),
        "frameworkServer": framework_server,
        "neutralServer": neutral_server,
    }


def _is_environment_reference(value: Any) -> bool:
    """Report whether a validated scalar uses exact ``${NAME}`` deferral syntax."""

    return isinstance(value, str) and _ENVIRONMENT_REFERENCE_PATTERN.match(value) is not None


def _compile_boolean_capability(value: Any) -> bool:
    """Keep env-deferred booleans enabled during compile-time pruning."""

    if _is_environment_reference(value):
        return True
    return bool(value)


def _load_server_config(
    path: str | Path,
    environment: Mapping[str, str] | None,
) -> ServerConfig:
    """Read once so compilation and startup share parsing and validation."""

    config_path = Path(path)
    return _decode_config(_read_yaml(config_path), config_path, environment)


def _read_yaml(path: Path, *, max_bytes: int | None = _MAX_CONFIG_BYTES) -> Any:
    """Read regular YAML with the owning document's size and key policy."""

    contents = _read_config(path, max_bytes=max_bytes)
    try:
        return yaml.load(contents, Loader=_UniqueKeyLoader)
    except (ServerConfigError, yaml.YAMLError) as exc:
        raise ServerConfigError(f"invalid {path}: {exc}") from exc


def project_server_config_yaml(directory: str | Path) -> str:
    """Validate one authored server source and preserve startup-only references."""

    root = Path(directory)
    project = root / "config.yaml"
    legacy = root / SERVER_CONFIG_FILENAME
    # Direct Python compilation may have no deployment config; it still gets defaults.
    if project.exists() or project.is_symlink():
        # Deployment config historically has no server-file size limit; apply
        # that limit to the extracted runtime document, not unrelated settings.
        config = _mapping(_read_yaml(project, max_bytes=None), str(project))
        # Presence, including an empty section, claims sole ownership of server policy.
        if "server" in config:
            if legacy.exists() or legacy.is_symlink():
                raise ServerConfigError(
                    "choose config.yaml server or legacy server.yaml, not both; "
                    "move the legacy settings into server and remove server.yaml"
                )
            document = _project_server_document(config["server"])
            _decode_config(document, project, None)
            contents = yaml.safe_dump(document, sort_keys=False)
            # The generated file must fit the same bound enforced at startup.
            if len(contents.encode("utf-8")) > _MAX_CONFIG_BYTES:
                raise ServerConfigError(f"server configuration exceeds 64KiB: {project}")
            return contents
    # Preserve legacy bytes and their strict versioned contract for existing projects.
    if legacy.exists() or legacy.is_symlink():
        validate_server_config_template(legacy)
        return _read_config(legacy)
    return DEFAULT_SERVER_YAML


def _project_server_document(value: Any) -> dict[str, Any]:
    """Fill omitted fields without resolving environment values or hiding typos."""

    settings = _mapping(value, "config.yaml server")
    document = yaml.safe_load(DEFAULT_SERVER_YAML)
    sections = {
        "http",
        "limits",
        "playground",
        "tls",
        "live",
        "agentPrincipal",
        "openapi",
        "agui",
        "a2a",
        "frameworkServer",
    }
    _require_keys(dict.fromkeys(sections) | dict(settings), sections, "server")
    for name, item in settings.items():
        # Scalar policies replace defaults; structured sections merge supplied fields.
        if name in {
            "live",
            "agentPrincipal",
            "openapi",
            "agui",
            "a2a",
            "frameworkServer",
        }:
            document[name] = item
            continue
        overrides = _mapping(item, f"server.{name}")
        # Optional sections like tls are emitted only when explicitly configured.
        base = document.get(name, {})
        document[name] = base | dict(overrides)
    return document


def materialize_server_config(source: str | Path, destination: str | Path) -> None:
    """Validate authored policy and place its mutable copy beside the launcher."""

    source_path = Path(source)
    destination_path = Path(destination)
    if source_path.exists() or source_path.is_symlink():
        # Compilation must preserve references for the deployment environment;
        # only the standalone launcher is allowed to resolve their values.
        validate_server_config_template(source_path)
        shutil.copyfile(source_path, destination_path)
        return
    destination_path.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")


def format_byte_size(value: int) -> str:
    for suffix, multiplier in (("GiB", 1024**3), ("MiB", 1024**2), ("KiB", 1024)):
        if value % multiplier == 0:
            return f"{value // multiplier}{suffix}"
    return f"{value}B"


def validate_max_request_bytes(value: Any) -> int:
    """Apply the same safety ceiling to YAML and embedding API values."""

    return _byte_size(value, "max_request_bytes")


def _read_config(path: Path, *, max_bytes: int | None = _MAX_CONFIG_BYTES) -> str:
    """Require a regular UTF-8 file and enforce the server document size bound."""

    try:
        info = path.lstat()
    except OSError as exc:
        raise ServerConfigError(f"read {path}: {exc}") from exc
    # Never follow authored links or read special files as server policy.
    if not stat.S_ISREG(info.st_mode):
        raise ServerConfigError(f"server configuration must be a regular file: {path}")
    # Project files may be larger; only the extracted server document is bounded.
    if max_bytes is not None and info.st_size > max_bytes:
        raise ServerConfigError(f"server configuration exceeds 64KiB: {path}")
    try:
        return path.read_text(encoding="utf-8")
    except (OSError, UnicodeError) as exc:
        raise ServerConfigError(f"read {path}: {exc}") from exc


def _field_environment(
    environment: Mapping[str, str] | None,
    name: str,
    deferred_fields: frozenset[str],
) -> Mapping[str, str] | None:
    """Withhold environment lookup for template-only or caller-overridden fields."""

    # Returning None still validates exact ${NAME} syntax and literal types
    # while skipping env resolution for fields this caller does not consume.
    if environment is None or name in deferred_fields:
        return None
    return environment


def _decode_config(
    value: Any,
    path: Path,
    environment: Mapping[str, str] | None,
    *,
    deferred_fields: frozenset[str] = frozenset(),
) -> ServerConfig:
    """Validate compiled policy while preserving defaults for existing documents."""

    # Older compiled/authored server files exposed WebSockets unconditionally;
    # optional A2A, AG-UI, and native framework servers now require explicit opt-in.
    root = {
        "live": True,
        "agentPrincipal": "optional",
        "openapi": True,
        "agui": False,
        "a2a": False,
        "frameworkServer": False,
        "tls": _OPTIONAL_TLS_MISSING,
        **_mapping(value, "server.yaml"),
    }
    _require_keys(
        root,
        {
            "apiVersion",
            "kind",
            "http",
            "limits",
            "playground",
            "tls",
            "live",
            "agentPrincipal",
            "openapi",
            "agui",
            "a2a",
            "frameworkServer",
        },
        "server.yaml",
    )
    # Reject unrelated document kinds before decoding their settings.
    if root["apiVersion"] != _API_VERSION or root["kind"] != "Server":
        raise ServerConfigError(
            f"{path}: unsupported apiVersion/kind "
            f"{root['apiVersion']!r}/{root['kind']!r}"
        )
    return ServerConfig(
        http=_decode_http(root["http"], environment, deferred_fields=deferred_fields),
        limits=_decode_limits(
            root["limits"], environment, deferred_fields=deferred_fields
        ),
        playground=_decode_playground(
            root["playground"], environment, deferred_fields=deferred_fields
        ),
        tls=_decode_tls(root["tls"], environment, deferred_fields=deferred_fields),
        live=_resolved_boolean(
            root["live"],
            "live",
            _field_environment(environment, "live", deferred_fields),
        ),
        agent_principal=_agent_principal_mode(root["agentPrincipal"]),
        openapi=_resolved_boolean(
            root["openapi"],
            "openapi",
            _field_environment(environment, "openapi", deferred_fields),
        ),
        agui=_resolved_boolean(
            root["agui"],
            "agui",
            _field_environment(environment, "agui", deferred_fields),
        ),
        a2a=_resolved_boolean(
            root["a2a"],
            "a2a",
            _field_environment(environment, "a2a", deferred_fields),
        ),
        framework_server=_resolved_boolean(
            root["frameworkServer"],
            "frameworkServer",
            _field_environment(environment, "frameworkServer", deferred_fields),
        ),
    )


def _agent_principal_mode(value: Any) -> Literal["optional", "required"]:
    """Decode the fail-closed custom-route principal policy."""

    if value not in {"optional", "required"}:
        raise ServerConfigError(
            "agentPrincipal must be either 'optional' or 'required'"
        )
    return value


def _decode_http(
    value: Any,
    environment: Mapping[str, str] | None,
    *,
    deferred_fields: frozenset[str] = frozenset(),
) -> HTTPServerConfig:
    """Decode and validate the http section with per-field environment deferral."""

    data = _mapping(value, "http")
    _require_keys(
        data,
        {
            "host",
            "port",
            "allowRemote",
            "requestTimeoutSeconds",
            "maxConcurrentRequests",
        },
        "http",
    )
    return _validate_http(
        HTTPServerConfig(
            host=_resolved_text(
                data["host"],
                "http.host",
                _field_environment(environment, "http.host", deferred_fields),
            ),
            port=_resolved_integer(
                data["port"],
                "http.port",
                _field_environment(environment, "http.port", deferred_fields),
                minimum=1,
                maximum=65535,
            ),
            allow_remote=_resolved_boolean(
                data["allowRemote"],
                "http.allowRemote",
                _field_environment(environment, "http.allowRemote", deferred_fields),
            ),
            request_timeout_seconds=_resolved_number(
                data["requestTimeoutSeconds"],
                "http.requestTimeoutSeconds",
                _field_environment(
                    environment, "http.requestTimeoutSeconds", deferred_fields
                ),
                maximum=86400,
            ),
            max_concurrent_requests=_resolved_integer(
                data["maxConcurrentRequests"],
                "http.maxConcurrentRequests",
                _field_environment(
                    environment, "http.maxConcurrentRequests", deferred_fields
                ),
                minimum=1,
                maximum=100000,
            ),
        )
    )


def _validate_http(config: HTTPServerConfig) -> HTTPServerConfig:
    host = _text(config.host, "http.host")
    port = _integer(config.port, "http.port", minimum=1, maximum=65535)
    timeout = _number(
        config.request_timeout_seconds,
        "http.requestTimeoutSeconds",
        maximum=86400,
    )
    concurrency = _integer(
        config.max_concurrent_requests,
        "http.maxConcurrentRequests",
        minimum=1,
        maximum=100000,
    )
    allow_remote = _boolean(config.allow_remote, "http.allowRemote")
    return HTTPServerConfig(host, port, allow_remote, timeout, concurrency)


def _decode_limits(
    value: Any,
    environment: Mapping[str, str] | None,
    *,
    deferred_fields: frozenset[str] = frozenset(),
) -> ServerLimits:
    """Decode and validate the limits section with per-field environment deferral."""

    data = _mapping(value, "limits")
    _require_keys(data, {"maxRequestBytes"}, "limits")
    return ServerLimits(
        _resolved_byte_size(
            data["maxRequestBytes"],
            "limits.maxRequestBytes",
            _field_environment(
                environment, "limits.maxRequestBytes", deferred_fields
            ),
        )
    )


def _decode_playground(
    value: Any,
    environment: Mapping[str, str] | None,
    *,
    deferred_fields: frozenset[str] = frozenset(),
) -> PlaygroundConfig:
    """Decode and validate the playground section with per-field environment deferral."""

    data = _mapping(value, "playground")
    _require_keys(data, {"enabled"}, "playground")
    return PlaygroundConfig(
        _resolved_boolean(
            data["enabled"],
            "playground.enabled",
            _field_environment(
                environment, "playground.enabled", deferred_fields
            ),
        )
    )


def _merge_tls_overrides(
    current: TLSServerConfig,
    *,
    cert_file: str | None,
    key_file: str | None,
    ca_certs: str | None,
    client_auth: Literal["none", "optional", "required"] | None,
) -> TLSServerConfig:
    """Merge explicit CLI TLS overrides on top of server.yaml TLS settings."""

    return replace(
        current,
        cert_file=current.cert_file if cert_file is None else cert_file,
        key_file=current.key_file if key_file is None else key_file,
        ca_certs=current.ca_certs if ca_certs is None else ca_certs,
        client_auth=current.client_auth if client_auth is None else client_auth,
    )


def _decode_tls(
    value: Any,
    environment: Mapping[str, str] | None,
    *,
    deferred_fields: frozenset[str] = frozenset(),
) -> TLSServerConfig:
    """Decode and validate the optional tls section with per-field environment deferral."""

    # Omitted tls blocks default to plain HTTP without requiring an empty mapping.
    if value is _OPTIONAL_TLS_MISSING:
        return TLSServerConfig()
    data = _mapping(value, "tls")
    allowed = {"certFile", "keyFile", "caCerts", "clientAuth"}
    unknown = sorted(set(data) - allowed)
    # Fail closed on unrecognized keys so misspelled TLS settings are never ignored.
    if unknown:
        raise ServerConfigError(f"tls fields are invalid: unknown {unknown}")
    cert_file = (
        _resolved_text(
            data["certFile"],
            "tls.certFile",
            _field_environment(environment, "tls.certFile", deferred_fields),
        )
        if "certFile" in data
        else None
    )
    key_file = (
        _resolved_text(
            data["keyFile"],
            "tls.keyFile",
            _field_environment(environment, "tls.keyFile", deferred_fields),
        )
        if "keyFile" in data
        else None
    )
    ca_certs = (
        _resolved_text(
            data["caCerts"],
            "tls.caCerts",
            _field_environment(environment, "tls.caCerts", deferred_fields),
        )
        if "caCerts" in data
        else None
    )
    client_auth: Literal["none", "optional", "required"] = (
        _resolved_client_auth(
            data["clientAuth"],
            "tls.clientAuth",
            _field_environment(environment, "tls.clientAuth", deferred_fields),
        )
        if "clientAuth" in data
        else "none"
    )
    return _validate_tls(
        TLSServerConfig(
            cert_file=cert_file,
            key_file=key_file,
            ca_certs=ca_certs,
            client_auth=client_auth,
        )
    )


def _resolved_client_auth(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
) -> Literal["none", "optional", "required"]:
    """Resolve a TLS clientAuth literal or exact ${ENV} reference."""

    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder="none",
        expected="'none', 'optional', or 'required'",
        parser=lambda item, _from_environment: _client_auth_mode(item, name),
    )


def _client_auth_mode(
    value: Any, name: str
) -> Literal["none", "optional", "required"]:
    """Validate a TLS client authentication policy mode."""

    # Narrow strictly to the three supported SSL verify modes.
    if value == "none":
        return "none"
    if value == "optional":
        return "optional"
    if value == "required":
        return "required"
    raise ServerConfigError(f"{name} must be 'none', 'optional', or 'required'")


def _optional_text(value: Any, name: str) -> str | None:
    """Validate an optional string path field when supplied."""

    # Preserve omitted TLS path fields while rejecting empty or non-string values.
    if value is None:
        return None
    return _text(value, name)


def _validate_tls(config: TLSServerConfig) -> TLSServerConfig:
    """Enforce certificate pairing and mTLS invariants across YAML and CLI settings."""

    cert_file = _optional_text(config.cert_file, "tls.certFile")
    key_file = _optional_text(config.key_file, "tls.keyFile")
    ca_certs = _optional_text(config.ca_certs, "tls.caCerts")
    client_auth = _client_auth_mode(config.client_auth, "tls.clientAuth")
    # Certificate and private key must always be paired so partial TLS fails closed.
    if (cert_file is None) != (key_file is None):
        raise ServerConfigError(
            "tls.certFile and tls.keyFile must be configured together"
        )
    # Client certificate verification settings are meaningless without server TLS enabled.
    if cert_file is None and (ca_certs is not None or client_auth != "none"):
        raise ServerConfigError(
            "tls.caCerts and tls.clientAuth require tls.certFile and tls.keyFile"
        )
    # Mandatory mTLS requires an explicit CA bundle to validate peer certificates.
    if client_auth == "required" and ca_certs is None:
        raise ServerConfigError("tls.clientAuth 'required' requires tls.caCerts")
    return TLSServerConfig(
        cert_file=cert_file,
        key_file=key_file,
        ca_certs=ca_certs,
        client_auth=client_auth,
    )


def _mapping(value: Any, name: str) -> Mapping[str, Any]:
    if not isinstance(value, Mapping) or any(not isinstance(key, str) for key in value):
        raise ServerConfigError(f"{name} must be a mapping with string keys")
    return value


def _require_keys(value: Mapping[str, Any], expected: set[str], name: str) -> None:
    actual = set(value)
    if actual != expected:
        missing = sorted(expected - actual)
        unknown = sorted(actual - expected)
        detail = []
        if missing:
            detail.append(f"missing {missing}")
        if unknown:
            detail.append(f"unknown {unknown}")
        raise ServerConfigError(f"{name} fields are invalid: {', '.join(detail)}")


def _resolve_scalar(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
    *,
    placeholder: Any,
    expected: str,
    parser: Callable[[Any, bool], Any],
) -> Any:
    reference = (
        _ENVIRONMENT_REFERENCE_PATTERN.fullmatch(value)
        if isinstance(value, str)
        else None
    )
    if reference is None:
        if isinstance(value, str) and "$" in value:
            raise ServerConfigError(
                f"{name} environment references must use exact ${{NAME}} syntax"
            )
        return parser(value, False)

    variable = reference.group(1)
    if environment is None:
        return placeholder
    if variable not in environment:
        raise ServerConfigError(
            f"environment variable {variable} required by {name} is unset"
        )
    raw_value = environment[variable]
    if not isinstance(raw_value, str) or not raw_value.strip():
        raise ServerConfigError(
            f"environment variable {variable} required by {name} is empty"
        )
    try:
        return parser(raw_value.strip(), True)
    except (TypeError, ValueError):
        # Environment values may contain credentials or gateway details, so a
        # diagnostic identifies only the variable and destination field.
        raise ServerConfigError(
            f"environment variable {variable} is invalid for {name}; expected {expected}"
        ) from None


def _resolved_text(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
) -> str:
    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder="environment-reference",
        expected="a non-empty string",
        parser=lambda item, _from_environment: _text(item, name),
    )


def _resolved_boolean(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
) -> bool:
    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder=False,
        expected="true or false",
        parser=lambda item, from_environment: _boolean(
            _environment_boolean(item) if from_environment else item,
            name,
        ),
    )


def _resolved_integer(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
    *,
    minimum: int,
    maximum: int,
) -> int:
    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder=minimum,
        expected=f"an integer between {minimum} and {maximum}",
        parser=lambda item, from_environment: _integer(
            _environment_integer(item) if from_environment else item,
            name,
            minimum=minimum,
            maximum=maximum,
        ),
    )


def _resolved_number(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
    *,
    maximum: float,
) -> float:
    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder=1.0,
        expected=f"a number greater than zero and at most {maximum:g}",
        parser=lambda item, from_environment: _number(
            _environment_number(item) if from_environment else item,
            name,
            maximum=maximum,
        ),
    )


def _resolved_byte_size(
    value: Any,
    name: str,
    environment: Mapping[str, str] | None,
) -> int:
    return _resolve_scalar(
        value,
        name,
        environment,
        placeholder=1024,
        expected="bytes between 1KiB and 1GiB",
        parser=lambda item, _from_environment: _byte_size(item, name),
    )


def _environment_boolean(value: Any) -> bool:
    if value == "true":
        return True
    if value == "false":
        return False
    raise ValueError("invalid environment boolean")


def _environment_integer(value: Any) -> int:
    if not isinstance(value, str) or not re.fullmatch(r"[0-9]+", value):
        raise ValueError("invalid environment integer")
    return int(value)


def _environment_number(value: Any) -> float:
    if not isinstance(value, str):
        raise ValueError("invalid environment number")
    return float(value)


def _text(value: Any, name: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise ServerConfigError(f"{name} must be a non-empty string")
    return value.strip()


def _boolean(value: Any, name: str) -> bool:
    if not isinstance(value, bool):
        raise ServerConfigError(f"{name} must be boolean")
    return value


def _integer(value: Any, name: str, *, minimum: int, maximum: int) -> int:
    if isinstance(value, bool) or not isinstance(value, int):
        raise ServerConfigError(f"{name} must be an integer")
    if value < minimum or value > maximum:
        raise ServerConfigError(f"{name} must be between {minimum} and {maximum}")
    return value


def _number(value: Any, name: str, *, maximum: float) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ServerConfigError(f"{name} must be a number")
    result = float(value)
    if not math.isfinite(result) or result <= 0 or result > maximum:
        raise ServerConfigError(f"{name} must be greater than zero and at most {maximum:g}")
    return result


def _byte_size(value: Any, name: str) -> int:
    if isinstance(value, bool):
        raise ServerConfigError(f"{name} must be bytes or a binary size such as 10MiB")
    if isinstance(value, int):
        result = value
    elif isinstance(value, str) and (match := _SIZE_PATTERN.fullmatch(value)):
        result = int(match.group(1)) * _SIZE_MULTIPLIERS[match.group(2)]
    else:
        raise ServerConfigError(f"{name} must be bytes or a binary size such as 10MiB")
    if result < 1024 or result > _MAX_REQUEST_BYTES:
        raise ServerConfigError(f"{name} must be between 1KiB and 1GiB")
    return result


__all__ = [
    "DEFAULT_SERVER_CONFIG",
    "DEFAULT_SERVER_YAML",
    "HTTPServerConfig",
    "PlaygroundConfig",
    "SERVER_CONFIG_FILENAME",
    "ServerConfig",
    "ServerConfigError",
    "ServerLimits",
    "TLSServerConfig",
    "format_byte_size",
    "load_app_server_config",
    "load_server_config",
    "materialize_server_config",
    "project_server_config_yaml",
    "validate_server_config_template",
    "validate_max_request_bytes",
]
