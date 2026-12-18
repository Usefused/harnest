import asyncio
from contextlib import redirect_stderr, redirect_stdout
import importlib.util
from io import StringIO
import os
import ssl
import sys
import tempfile
import threading
from pathlib import Path
from types import SimpleNamespace
from typing import Any
import unittest
from unittest.mock import patch

from harnest.runtime import (
    _start_stdin_watchdog,
    create_fastapi_app,
    main as runtime_main,
)
from harnest.server import TLSServerConfig as PublicTLSServerConfig
from harnest.server_concurrency import ConcurrencyLimitMiddleware, playground_page_request
from harnest.server_limits import RequestSizeLimitMiddleware
from harnest.server_config import (
    DEFAULT_SERVER_YAML,
    ServerConfigError,
    TLSServerConfig,
    load_app_server_config,
    load_server_config,
    materialize_server_config,
    validate_server_config_template,
)


class ServerConfigTests(unittest.TestCase):
    def test_openapi_policy_defaults_and_environment_references(self):
        """Keep old artifacts enabled while allowing strict deployment-time opt-out."""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(DEFAULT_SERVER_YAML.replace("openapi: true\n", ""), encoding="utf-8")
            self.assertTrue(load_server_config(path).openapi)
            path.write_text(DEFAULT_SERVER_YAML.replace("openapi: true", "openapi: ${API_DOCS}"), encoding="utf-8")
            self.assertFalse(load_server_config(path, environment={"API_DOCS": "false"}).openapi)
            with self.assertRaises(ServerConfigError):
                load_server_config(path, environment={"API_DOCS": "nope"})

    def test_agui_and_a2a_policies_default_off_and_validate_environment(self):
        """AG-UI and A2A default to false when omitted and validate startup env templates."""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(
                DEFAULT_SERVER_YAML.replace("agui: false\n", "").replace("a2a: false\n", "")
            )
            loaded = load_server_config(path)
            self.assertFalse(loaded.agui)
            self.assertFalse(loaded.a2a)
            path.write_text(
                DEFAULT_SERVER_YAML.replace("agui: false", "agui: ${AGUI}").replace(
                    "a2a: false", "a2a: ${A2A}"
                )
            )
            enabled = load_server_config(
                path, environment={"AGUI": "true", "A2A": "true"}
            )
            self.assertTrue(enabled.agui)
            self.assertTrue(enabled.a2a)
            with self.assertRaises(ServerConfigError):
                load_server_config(
                    path, environment={"AGUI": "private-invalid-value", "A2A": "false"}
                )
            with self.assertRaises(ServerConfigError):
                load_server_config(
                    path, environment={"AGUI": "false", "A2A": "private-invalid-value"}
                )

    def test_api_startup_urls_follow_effective_host_port_and_visibility(self):
        """Print discoverable resources only when enabled, including usable IPv6 URLs."""
        from harnest.runtime_openapi import announce_openapi

        for host, authority in (("localhost", "localhost"), ("0.0.0.0", "127.0.0.1"), ("::", "[::1]")):
            stream = StringIO()
            app = SimpleNamespace(state=SimpleNamespace(openapi_enabled=True))
            with redirect_stdout(stream):
                announce_openapi(app, host=host, port=9123)
            for path in ("/docs", "/openapi.json", "/openapi.yaml"):
                self.assertIn(f"http://{authority}:9123{path}", stream.getvalue())
        stream = StringIO()
        app.state.openapi_enabled = False
        with redirect_stdout(stream):
            announce_openapi(app, host="localhost", port=9123)
        self.assertEqual(stream.getvalue(), "")

    def test_default_port_and_generated_config_use_1907(self):
        """Keep implicit serving and newly materialized configuration aligned."""
        from harnest.server_config import HTTPServerConfig

        self.assertEqual(HTTPServerConfig().port, 1907)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            self.assertEqual(load_server_config(path).http.port, 1907)
            path.write_text(DEFAULT_SERVER_YAML.replace("1907", "8080"), encoding="utf-8")
            self.assertEqual(load_server_config(path).http.port, 8080)

    def test_compiled_launcher_playground_defaults_off_and_honors_explicit_opt_in(self):
        """Production launchers disable Playground by default unless server.yaml or --playground opts in."""
        from harnest.runtime import _create_server_app
        from harnest.server_config import ServerConfig, PlaygroundConfig

        cases = (
            (None, False, None, False),
            (None, True, None, True),
            (None, False, True, True),
            (Path("/tmp/ui"), True, None, True),
            (Path("/tmp/ui"), False, True, True),
            (Path("/tmp/ui"), True, False, False),
            (Path("/tmp/ui"), False, None, False),
        )
        for assets, enabled, cli_override, expected in cases:
            with self.subTest(assets=assets, enabled=enabled, cli_override=cli_override):
                args = SimpleNamespace(
                    artifact=Path("/tmp/agent"),
                    playground_assets=assets,
                    playground=cli_override,
                )
                with patch("harnest.runtime.create_fastapi_app") as create_app:
                    _create_server_app(
                        args, ServerConfig(playground=PlaygroundConfig(enabled=enabled))
                    )
                self.assertEqual(create_app.call_args.kwargs["playground_enabled"], expected)

    def test_eval_capture_root_is_limited_to_local_cli_serve(self):
        """A workspace hint alone must not enable writes in deployed or remote launchers."""
        from harnest.runtime import _local_eval_root
        from harnest.server_config import HTTPServerConfig

        root, assets = Path("/tmp/workspace"), Path("/tmp/ui")
        with patch.dict(os.environ, {"HARNEST_PLAYGROUND_EVAL_ROOT": str(root)}):
            self.assertEqual(_local_eval_root(assets, HTTPServerConfig()), root)
            self.assertIsNone(_local_eval_root(None, HTTPServerConfig()))
            self.assertIsNone(_local_eval_root(assets, HTTPServerConfig(allow_remote=True)))
            self.assertIsNone(_local_eval_root(assets, HTTPServerConfig(host="0.0.0.0")))

    def test_loads_strict_versioned_configuration_and_binary_size(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(
                DEFAULT_SERVER_YAML.replace("1MiB", "10MiB")
                .replace("port: 1907", "port: 9090")
                .replace("enabled: false", "enabled: true"),
                encoding="utf-8",
            )

            config = load_server_config(path)

            self.assertEqual(config.http.port, 9090)
            self.assertEqual(config.limits.max_request_bytes, 10 * 1024 * 1024)
            self.assertTrue(config.playground.enabled)

    def test_agent_principal_policy_defaults_optional_and_accepts_required(self):
        """Keep compatibility while allowing custom routes to fail closed."""

        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            self.assertEqual(load_server_config(path).agent_principal, "optional")
            path.write_text(
                DEFAULT_SERVER_YAML.replace(
                    "agentPrincipal: optional", "agentPrincipal: required"
                ),
                encoding="utf-8",
            )
            self.assertEqual(load_server_config(path).agent_principal, "required")
            path.write_text(
                DEFAULT_SERVER_YAML.replace(
                    "agentPrincipal: optional", "agentPrincipal: unrestricted"
                ),
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ServerConfigError, "agentPrincipal"):
                load_server_config(path)

    def test_rejects_unknown_duplicate_unsafe_and_excessive_values(self):
        cases = {
            "unknown": DEFAULT_SERVER_YAML + "unexpected: true\n",
            "duplicate": DEFAULT_SERVER_YAML + "playground:\n  enabled: true\n",
            "oversized": DEFAULT_SERVER_YAML.replace("1MiB", "2GiB"),
            "wrong_kind": DEFAULT_SERVER_YAML.replace("kind: Server", "kind: Agent"),
            "not_finite": DEFAULT_SERVER_YAML.replace(
                "requestTimeoutSeconds: 300", "requestTimeoutSeconds: .nan"
            ),
            "non_string_key": DEFAULT_SERVER_YAML.replace(
                "  host: 127.0.0.1", "  ? [host]\n  : 127.0.0.1"
            ),
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, contents in cases.items():
                path = root / f"{name}.yaml"
                path.write_text(contents, encoding="utf-8")
                with self.subTest(name=name), self.assertRaises(ServerConfigError):
                    load_server_config(path)
            target = root / "target.yaml"
            target.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            link = root / "link.yaml"
            link.symlink_to(target)
            with self.assertRaises(ServerConfigError):
                load_server_config(link)

    def test_materializes_default_or_preserves_valid_authored_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            missing = root / "missing.yaml"
            generated = root / "generated.yaml"
            materialize_server_config(missing, generated)
            self.assertEqual(generated.read_text(encoding="utf-8"), DEFAULT_SERVER_YAML)

            authored = root / "authored.yaml"
            contents = DEFAULT_SERVER_YAML.replace("1MiB", "3MiB")
            authored.write_text(contents, encoding="utf-8")
            copied = root / "copied.yaml"
            materialize_server_config(authored, copied)
            self.assertEqual(copied.read_text(encoding="utf-8"), contents)

            templated = root / "templated.yaml"
            template_contents = DEFAULT_SERVER_YAML.replace(
                "port: 1907", "port: ${PORT}"
            )
            templated.write_text(template_contents, encoding="utf-8")
            templated_copy = root / "templated-copy.yaml"
            materialize_server_config(templated, templated_copy)
            self.assertEqual(
                templated_copy.read_text(encoding="utf-8"), template_contents
            )

    def test_resolves_exact_environment_references_for_all_scalar_types(self):
        contents = (
            DEFAULT_SERVER_YAML.replace("host: 127.0.0.1", "host: ${HOST}")
            .replace("port: 1907", "port: ${PORT}")
            .replace("allowRemote: false", "allowRemote: ${ALLOW_REMOTE}")
            .replace(
                "requestTimeoutSeconds: 300", "requestTimeoutSeconds: ${TIMEOUT}"
            )
            .replace(
                "maxConcurrentRequests: 8", "maxConcurrentRequests: ${CONCURRENCY}"
            )
            .replace("maxRequestBytes: 1MiB", "maxRequestBytes: ${MAX_BYTES}")
            .replace("enabled: false", "enabled: ${PLAYGROUND}")
        )
        environment = {
            "HOST": "localhost",
            "PORT": "9092",
            "ALLOW_REMOTE": "false",
            "TIMEOUT": "12.5",
            "CONCURRENCY": "17",
            "MAX_BYTES": "3MiB",
            "PLAYGROUND": "true",
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(contents, encoding="utf-8")

            config = load_server_config(path, environment=environment)

        self.assertEqual(config.http.host, "localhost")
        self.assertEqual(config.http.port, 9092)
        self.assertFalse(config.http.allow_remote)
        self.assertEqual(config.http.request_timeout_seconds, 12.5)
        self.assertEqual(config.http.max_concurrent_requests, 17)
        self.assertEqual(config.limits.max_request_bytes, 3 * 1024 * 1024)
        self.assertTrue(config.playground.enabled)

    def test_environment_failures_name_reference_and_field_without_value(self):
        contents = DEFAULT_SERVER_YAML.replace("port: 1907", "port: ${PORT}")
        cases = {
            "missing": ({}, "unset"),
            "empty": ({"PORT": "  "}, "empty"),
            "invalid": ({"PORT": "private-value-do-not-report"}, "invalid"),
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(contents, encoding="utf-8")
            for name, (environment, expected) in cases.items():
                with self.subTest(name=name), self.assertRaises(
                    ServerConfigError
                ) as caught:
                    load_server_config(path, environment=environment)
                message = str(caught.exception)
                self.assertIn("PORT", message)
                self.assertIn("http.port", message)
                self.assertIn(expected, message)
                self.assertNotIn("private-value-do-not-report", message)

    def test_rejects_short_and_partial_environment_syntax_during_compilation(self):
        cases = {
            "short": "$HOST",
            "prefix": "server-${HOST}",
            "suffix": "${HOST}.internal",
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, host in cases.items():
                path = root / f"{name}.yaml"
                path.write_text(
                    DEFAULT_SERVER_YAML.replace("127.0.0.1", host),
                    encoding="utf-8",
                )
                with self.subTest(name=name), self.assertRaisesRegex(
                    ServerConfigError, r"http\.host.*exact \$\{NAME\}"
                ):
                    validate_server_config_template(path)

    def test_serve_command_reads_adjacent_configuration_without_overrides(self):
        with tempfile.TemporaryDirectory() as directory:
            artifact = Path(directory)
            (artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace("port: 1907", "port: ${SERVER_PORT}")
                .replace("1MiB", "${SERVER_MAX_BYTES}")
                .replace("enabled: false", "enabled: ${SERVER_PLAYGROUND}")
                .replace("agentPrincipal: optional", "agentPrincipal: required"),
                encoding="utf-8",
            )
            captured = {}

            class App:
                def add_middleware(self, middleware, **options):
                    captured["middleware"] = (middleware, options)

            def create_app(path, **options):
                captured["artifact"] = path
                captured["options"] = options
                return App()

            def run(app, **options):
                captured["app"] = app
                captured["uvicorn"] = options

            uvicorn = SimpleNamespace(run=run)
            environment = {
                "SERVER_PORT": "9091",
                "SERVER_MAX_BYTES": "2MiB",
                "SERVER_PLAYGROUND": "false",
            }
            with patch("harnest.runtime.create_fastapi_app", side_effect=create_app):
                with patch.dict(os.environ, environment, clear=False), patch.dict(
                    sys.modules, {"uvicorn": uvicorn}
                ):
                    result = runtime_main(["--artifact", str(artifact), "serve"])

            self.assertEqual(result, 0)
            self.assertEqual(captured["uvicorn"]["port"], 9091)
            self.assertEqual(captured["options"]["max_request_bytes"], 2 * 1024 * 1024)
            self.assertFalse(captured["options"]["playground_enabled"])
            self.assertTrue(captured["options"]["agent_principal_required"])
            # The request cap is enforced in-app, not by uvicorn's connection
            # count, and nothing is exempt when the Playground is disabled.
            self.assertNotIn("limit_concurrency", captured["uvicorn"])
            middleware, middleware_options = captured["middleware"]
            self.assertIs(middleware, ConcurrencyLimitMiddleware)
            self.assertEqual(middleware_options["max_concurrent_requests"], 8)
            self.assertFalse(middleware_options["exempt"](
                {"type": "http", "method": "GET", "path": "/_harnest/playground.js"}
            ))

    def test_compiled_launcher_does_not_print_invalid_environment_value(self):
        with tempfile.TemporaryDirectory() as directory:
            artifact = Path(directory)
            (artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace("port: 1907", "port: ${SERVER_PORT}"),
                encoding="utf-8",
            )
            stderr = StringIO()
            environment = {"SERVER_PORT": "sensitive-value-do-not-report"}

            with patch.dict(os.environ, environment, clear=False), redirect_stderr(
                stderr
            ):
                result = runtime_main(["--artifact", str(artifact), "serve"])

        output = stderr.getvalue()
        self.assertEqual(result, 2)
        self.assertIn("SERVER_PORT", output)
        self.assertIn("http.port", output)
        self.assertNotIn("sensitive-value-do-not-report", output)

    def test_tls_config_decoding_env_resolution_and_validation(self) -> None:
        """Decode tls YAML settings, resolve ${ENV} references, and enforce pairing/mTLS invariants."""

        self.assertIs(PublicTLSServerConfig, TLSServerConfig)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            path = root / "server.yaml"
            # Omitted tls block defaults to disabled TLS.
            path.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            default_config = load_server_config(path)
            self.assertEqual(default_config.tls, TLSServerConfig())
            self.assertFalse(default_config.tls.enabled)

            # All four TLS fields support exact ${ENV} template resolution.
            templated = (
                DEFAULT_SERVER_YAML
                + "tls:\n"
                + "  certFile: ${TLS_CERT}\n"
                + "  keyFile: ${TLS_KEY}\n"
                + "  caCerts: ${TLS_CA}\n"
                + "  clientAuth: ${TLS_AUTH}\n"
            )
            path.write_text(templated, encoding="utf-8")
            validate_server_config_template(path)
            resolved = load_server_config(
                path,
                environment={
                    "TLS_CERT": "/etc/certs/server.pem",
                    "TLS_KEY": "/etc/certs/server.key",
                    "TLS_CA": "/etc/certs/ca.pem",
                    "TLS_AUTH": "required",
                },
            )
            self.assertTrue(resolved.tls.enabled)
            self.assertEqual(resolved.tls.cert_file, "/etc/certs/server.pem")
            self.assertEqual(resolved.tls.key_file, "/etc/certs/server.key")
            self.assertEqual(resolved.tls.ca_certs, "/etc/certs/ca.pem")
            self.assertEqual(resolved.tls.client_auth, "required")

            # Invalid env values identify field and variable without leaking sensitive content.
            with self.assertRaises(ServerConfigError) as caught:
                load_server_config(
                    path,
                    environment={
                        "TLS_CERT": "/etc/certs/server.pem",
                        "TLS_KEY": "/etc/certs/server.key",
                        "TLS_CA": "/etc/certs/ca.pem",
                        "TLS_AUTH": "secret-invalid-mode",
                    },
                )
            self.assertIn("TLS_AUTH", str(caught.exception))
            self.assertIn("tls.clientAuth", str(caught.exception))
            self.assertNotIn("secret-invalid-mode", str(caught.exception))

            # Every invalid TLS combination must fail closed with ServerConfigError.
            invalid_sections = {
                "cert_only": "tls:\n  certFile: /tmp/cert.pem\n",
                "key_only": "tls:\n  keyFile: /tmp/key.pem\n",
                "ca_without_cert": "tls:\n  caCerts: /tmp/ca.pem\n",
                "client_auth_without_cert": "tls:\n  clientAuth: optional\n",
                "required_without_ca": (
                    "tls:\n  certFile: /tmp/cert.pem\n  keyFile: /tmp/key.pem\n"
                    "  clientAuth: required\n"
                ),
                "bad_client_auth": (
                    "tls:\n  certFile: /tmp/cert.pem\n  keyFile: /tmp/key.pem\n"
                    "  clientAuth: strict\n"
                ),
                "unknown_key": "tls:\n  unknownField: value\n",
                "null_section": "tls: null\n",
            }
            for name, section in invalid_sections.items():
                path.write_text(DEFAULT_SERVER_YAML + section, encoding="utf-8")
                with self.subTest(case=name), self.assertRaises(ServerConfigError):
                    load_server_config(path)

    def test_load_app_server_config_defers_tls_env_vars_while_validating_syntax(self) -> None:
        """In-process embedding skips unset TLS ${ENV} vars while keeping syntax and pairing checks."""

        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "server.yaml"
            path.write_text(
                DEFAULT_SERVER_YAML
                + "tls:\n"
                + "  certFile: ${UNSET_TLS_CERT}\n"
                + "  keyFile: ${UNSET_TLS_KEY}\n"
                + "  caCerts: ${UNSET_TLS_CA}\n"
                + "  clientAuth: ${UNSET_TLS_AUTH}\n",
                encoding="utf-8",
            )
            config = load_app_server_config(path, environment={})
            self.assertEqual(config.http.host, "127.0.0.1")

            # Bad template syntax on a listener-only TLS field must still fail closed.
            path.write_text(
                DEFAULT_SERVER_YAML
                + "tls:\n  certFile: $BAD_TLS_CERT\n  keyFile: ${UNSET_TLS_KEY}\n",
                encoding="utf-8",
            )
            with self.assertRaises(ServerConfigError):
                load_app_server_config(path, environment={})

            # Missing pairing on TLS template fields must also fail closed during embedding.
            path.write_text(
                DEFAULT_SERVER_YAML + "tls:\n  certFile: ${UNSET_TLS_CERT}\n",
                encoding="utf-8",
            )
            with self.assertRaises(ServerConfigError):
                load_app_server_config(path, environment={})

    def test_serve_command_tls_flags_uvicorn_kwargs_openapi_scheme_and_file_guards(
        self,
    ) -> None:
        """Forward ssl_* kwargs and https:// URLs only when TLS is active, failing on symlinks/missing files."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            artifact = root / "artifact"
            artifact.mkdir()
            (artifact / "server.yaml").write_text(DEFAULT_SERVER_YAML, encoding="utf-8")

            cert = root / "server.pem"
            key = root / "server.key"
            ca = root / "ca.pem"
            cert.write_text("CERT", encoding="utf-8")
            key.write_text("KEY", encoding="utf-8")
            ca.write_text("CA", encoding="utf-8")

            def _run_serve(extra_args: list[str]) -> tuple[int, dict[str, Any], str, str]:
                """Run runtime_main serve with mocked app/uvicorn and capture outputs."""

                captured: dict[str, Any] = {}

                class _FakeApp:
                    """Minimal FastAPI stand-in recording middleware and openapi state."""

                    def __init__(self) -> None:
                        """Initialize openapi state matching a real neutral app."""

                        self.state = SimpleNamespace(openapi_enabled=True)

                    def add_middleware(self, middleware: Any, **options: Any) -> None:
                        """Record installed middleware without mutating anything."""

                        captured["middleware"] = (middleware, options)

                def _create_app(path: Path, **options: Any) -> _FakeApp:
                    """Capture app creation options and return the stub app."""

                    captured["artifact"] = path
                    captured["options"] = options
                    return _FakeApp()

                def _run(app: Any, **options: Any) -> None:
                    """Capture kwargs forwarded to uvicorn.run."""

                    captured["app"] = app
                    captured["uvicorn"] = options

                stdout = StringIO()
                stderr = StringIO()
                uvicorn = SimpleNamespace(run=_run)
                with (
                    patch("harnest.runtime.create_fastapi_app", side_effect=_create_app),
                    patch.dict(sys.modules, {"uvicorn": uvicorn}),
                    redirect_stdout(stdout),
                    redirect_stderr(stderr),
                ):
                    code = runtime_main(["--artifact", str(artifact), "serve", *extra_args])
                return code, captured, stdout.getvalue(), stderr.getvalue()

            # Non-TLS serve must NOT forward any ssl_* kwargs and announces http://.
            code, captured, out, _err = _run_serve([])
            self.assertEqual(code, 0)
            for key_name in ("ssl_certfile", "ssl_keyfile", "ssl_ca_certs", "ssl_cert_reqs"):
                self.assertNotIn(key_name, captured["uvicorn"])
            self.assertIn("http://127.0.0.1:1907/docs", out)

            # CLI TLS flags override server.yaml, forward ssl_* kwargs, and announce https://.
            for mode, expected_reqs in (
                ("none", ssl.CERT_NONE),
                ("optional", ssl.CERT_OPTIONAL),
                ("required", ssl.CERT_REQUIRED),
            ):
                with self.subTest(client_auth=mode):
                    code, captured, out, _err = _run_serve(
                        [
                            "--ssl-certfile",
                            str(cert),
                            "--ssl-keyfile",
                            str(key),
                            "--ssl-ca-certs",
                            str(ca),
                            "--ssl-client-auth",
                            mode,
                        ]
                    )
                    self.assertEqual(code, 0)
                    self.assertEqual(captured["uvicorn"]["ssl_certfile"], str(cert))
                    self.assertEqual(captured["uvicorn"]["ssl_keyfile"], str(key))
                    self.assertEqual(captured["uvicorn"]["ssl_ca_certs"], str(ca))
                    self.assertEqual(captured["uvicorn"]["ssl_cert_reqs"], expected_reqs)
                    self.assertIn("https://127.0.0.1:1907/docs", out)

            # Missing cert file fails closed with exit code 2 before starting uvicorn.
            code, captured, _out, err = _run_serve(
                ["--ssl-certfile", str(root / "missing.pem"), "--ssl-keyfile", str(key)]
            )
            self.assertEqual(code, 2)
            self.assertNotIn("uvicorn", captured)
            self.assertIn("tls.certFile", err)

            # Symlinked key file fails closed with exit code 2.
            key_link = root / "key-link.pem"
            key_link.symlink_to(key)
            code, captured, _out, err = _run_serve(
                ["--ssl-certfile", str(cert), "--ssl-keyfile", str(key_link)]
            )
            self.assertEqual(code, 2)
            self.assertNotIn("uvicorn", captured)
            self.assertIn("regular non-symlink file", err)

            # Unpaired CLI flags fail closed with exit code 2.
            code, captured, _out, err = _run_serve(["--ssl-certfile", str(cert)])
            self.assertEqual(code, 2)
            self.assertNotIn("uvicorn", captured)
            self.assertIn("together", err)

    def test_announce_openapi_honors_explicit_https_scheme(self) -> None:
        """announce_openapi preserves http:// by default and prints https:// when requested."""

        from harnest.runtime_openapi import announce_openapi

        stream = StringIO()
        app = SimpleNamespace(state=SimpleNamespace(openapi_enabled=True))
        with redirect_stdout(stream):
            announce_openapi(app, host="127.0.0.1", port=8443, scheme="https")
        output = stream.getvalue()
        for path in ("/docs", "/openapi.json", "/openapi.yaml"):
            self.assertIn(f"https://127.0.0.1:8443{path}", output)

    def test_stdin_watchdog_triggers_callback_on_eof_and_serve_activations(self) -> None:
        """Start daemon stdin watchdog on --watch-stdin or HARNEST_WATCH_STDIN=1 and fire on EOF."""

        # Direct pipe test verifies the thread blocks while stdin stays open and fires immediately on EOF.
        read_fd, write_fd = os.pipe()
        reader = os.fdopen(read_fd, "rb", buffering=0)
        fired = threading.Event()
        try:
            with patch.object(sys, "stdin", SimpleNamespace(buffer=reader)):
                thread = _start_stdin_watchdog(on_eof=fired.set)
            self.assertTrue(thread.daemon)
            os.write(write_fd, b"keepalive")
            # Ensure data written to stdin does not prematurely trigger shutdown.
            self.assertFalse(fired.wait(timeout=0.05))
            os.close(write_fd)
            write_fd = -1
            self.assertTrue(fired.wait(timeout=2.0))
            thread.join(timeout=2.0)
            self.assertFalse(thread.is_alive())
        finally:
            if write_fd >= 0:
                os.close(write_fd)
            reader.close()

        # Verify both --watch-stdin and HARNEST_WATCH_STDIN=1 invoke _start_stdin_watchdog in serve.
        with tempfile.TemporaryDirectory() as directory:
            artifact = Path(directory)
            (artifact / "server.yaml").write_text(DEFAULT_SERVER_YAML, encoding="utf-8")

            class _StubApp:
                """Minimal stub app for testing serve watchdog activation."""

                state = SimpleNamespace(openapi_enabled=False)

                def add_middleware(self, *_args: Any, **_kwargs: Any) -> None:
                    """Accept middleware registration without side effects."""

            uvicorn = SimpleNamespace(run=lambda *_a, **_kw: None)
            for label, argv, env, expected_calls in (
                ("disabled", ["--artifact", str(artifact), "serve"], {}, 0),
                ("flag", ["--artifact", str(artifact), "serve", "--watch-stdin"], {}, 1),
                ("env", ["--artifact", str(artifact), "serve"], {"HARNEST_WATCH_STDIN": "1"}, 1),
                # The Go launcher accepts these same values, so Python must too.
                ("env true", ["--artifact", str(artifact), "serve"], {"HARNEST_WATCH_STDIN": " True "}, 1),
                ("env off", ["--artifact", str(artifact), "serve"], {"HARNEST_WATCH_STDIN": "false"}, 0),
            ):
                with self.subTest(case=label):
                    with (
                        patch("harnest.runtime.create_fastapi_app", return_value=_StubApp()),
                        patch("harnest.runtime._start_stdin_watchdog") as start_watchdog,
                        patch.dict(sys.modules, {"uvicorn": uvicorn}),
                        patch.dict(os.environ, env, clear=False),
                    ):
                        # Explicitly remove HARNEST_WATCH_STDIN when verifying disabled behavior.
                        if "HARNEST_WATCH_STDIN" not in env:
                            os.environ.pop("HARNEST_WATCH_STDIN", None)
                        code = runtime_main(argv)
                    self.assertEqual(code, 0)
                    self.assertEqual(start_watchdog.call_count, expected_calls)


async def _consume_once(_scope, receive, _send):
    """Consume one message so middleware tests exercise the wrapped application."""

    await receive()


class ServerLimitMiddlewareTests(unittest.TestCase):
    def test_rejects_chunked_http_body_without_content_length(self):
        received = [
            {"type": "http.request", "body": b"x" * 2048, "more_body": False}
        ]
        sent = []

        async def receive():
            return received.pop(0)

        async def send(message):
            sent.append(message)

        middleware = RequestSizeLimitMiddleware(
            _consume_once,
            max_request_bytes=1024,
        )
        asyncio.run(middleware({"type": "http", "headers": []}, receive, send))

        self.assertEqual(sent[0]["status"], 413)
        self.assertIn(b"Request body exceeds 1KiB", sent[1]["body"])

    def test_closes_oversized_websocket_frame(self):
        received = [{"type": "websocket.receive", "text": "x" * 2048}]
        sent = []

        async def receive():
            return received.pop(0)

        async def send(message):
            sent.append(message)

        middleware = RequestSizeLimitMiddleware(
            _consume_once,
            max_request_bytes=1024,
        )
        asyncio.run(middleware({"type": "websocket"}, receive, send))

        self.assertEqual(sent, [{"type": "websocket.close", "code": 1009}])

    def test_asset_upload_uses_fixed_binary_ceiling_only_on_collection_route(self):
        received = [
            {"type": "http.request", "body": b"x" * 2048, "more_body": False}
        ]
        sent = []

        async def receive():
            return received.pop(0)

        async def send(message):
            sent.append(message)

        middleware = RequestSizeLimitMiddleware(
            _consume_once,
            max_request_bytes=1024,
            max_asset_bytes=3072,
        )
        scope = {
            "type": "http",
            "method": "POST",
            "path": "/sessions/demo/assets",
            "headers": [(b"content-length", b"2048")],
        }

        asyncio.run(middleware(scope, receive, send))

        self.assertEqual(sent, [])


class ConcurrencyLimitMiddlewareTests(unittest.TestCase):
    """The request cap counts in-flight work, not Playground page loads."""

    def test_rejects_requests_beyond_cap_and_frees_slot_after_completion(self):
        sent = []
        release = asyncio.Event()

        async def held(scope, receive, send):
            await release.wait()
            await send({"type": "http.response.start", "status": 200, "headers": []})

        async def send(message):
            sent.append(message)

        middleware = ConcurrencyLimitMiddleware(held, max_concurrent_requests=1)
        agent = {"type": "http", "method": "POST", "path": "/responses"}

        async def scenario():
            first = asyncio.create_task(middleware(agent, None, send))
            await asyncio.sleep(0)
            await middleware(agent, None, send)
            release.set()
            await first
            await middleware(agent, None, send)

        asyncio.run(scenario())

        self.assertEqual([m.get("status") for m in sent if "status" in m], [503, 200, 200])
        self.assertEqual(sent[1], {"type": "http.response.body", "body": b"Service Unavailable"})

    def test_playground_reads_bypass_cap_while_writes_still_count(self):
        sent = []
        release = asyncio.Event()

        async def held(scope, receive, send):
            if scope["path"] == "/responses":
                await release.wait()
            await send({"type": "http.response.start", "status": 200, "headers": []})

        async def send(message):
            sent.append(message)

        middleware = ConcurrencyLimitMiddleware(
            held, max_concurrent_requests=1, exempt=playground_page_request
        )

        async def scenario():
            busy = asyncio.create_task(
                middleware({"type": "http", "method": "POST", "path": "/responses"}, None, send)
            )
            await asyncio.sleep(0)
            for path in ("/", "/_harnest/playground.js", "/_harnest/evals"):
                await middleware({"type": "http", "method": "GET", "path": path}, None, send)
            await middleware(
                {"type": "http", "method": "POST", "path": "/_harnest/evals/run"}, None, send
            )
            release.set()
            await busy

        asyncio.run(scenario())

        statuses = [m["status"] for m in sent if m["type"] == "http.response.start"]
        self.assertEqual(statuses, [200, 200, 200, 503, 200])

    def test_websocket_beyond_cap_is_refused(self):
        release = asyncio.Event()
        sent = []

        async def held(scope, receive, send):
            await release.wait()

        async def send(message):
            sent.append(message)

        middleware = ConcurrencyLimitMiddleware(held, max_concurrent_requests=1)

        async def scenario():
            first = asyncio.create_task(middleware({"type": "websocket", "path": "/live"}, None, send))
            await asyncio.sleep(0)
            await middleware({"type": "websocket", "path": "/live"}, None, send)
            await middleware(
                {"type": "websocket", "path": "/live", "extensions": {"websocket.http.response": {}}},
                None,
                send,
            )
            release.set()
            await first

        asyncio.run(scenario())

        self.assertEqual(sent[0], {"type": "websocket.close", "code": 1013})
        self.assertEqual(sent[1]["type"], "websocket.http.response.start")
        self.assertEqual(sent[1]["status"], 503)

    def test_rejects_invalid_cap(self):
        for value in (0, -1, True, "8"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                ConcurrencyLimitMiddleware(object(), max_concurrent_requests=value)


def _compile_graph_artifact(root: Path, *, delay_seconds: float = 0.0) -> Path:
    """Compile a minimal model-free managed graph artifact for server.yaml tests."""
    from harnest.bundle import compile_artifact
    from _session_store_fixture import write_session_store

    source = root / "source"
    artifact = root / "artifact"
    source.mkdir()
    body = (
        f"    await asyncio.sleep({delay_seconds})\n"
        if delay_seconds > 0
        else ""
    )
    (source / "agent.py").write_text(
        "import asyncio\n"
        "from harnest.graph import START, Edge, Event, Graph\n\n"
        "async def respond(value):\n"
        '    """Return deterministic text after an optional delay."""\n'
        f"{body}"
        '    return Event(output="ok", message="ok")\n\n'
        'root_agent = Graph(name="cfg_fixture", nodes={"respond": respond}, '
        'edges=(Edge(START, "respond"),))\n',
        encoding="utf-8",
    )
    (source / "instructions.md").write_text("Respond deterministically.\n", encoding="utf-8")
    (source / "agent-card.yaml").write_text(
        "name: Config fixture\ndescription: Offline server config test.\nversion: 1.0.0\n",
        encoding="utf-8",
    )
    write_session_store(source)
    compile_artifact(source, artifact, framework="langgraph")
    return artifact


@unittest.skipUnless(
    importlib.util.find_spec("langgraph"),
    "langgraph dependency is not installed",
)
class CreateFastAPIAppServerConfigTests(unittest.TestCase):
    """Verify create_fastapi_app inherits compiled server.yaml and honors explicit overrides."""

    def test_create_fastapi_app_inherits_compiled_server_yaml_settings(self) -> None:
        """Omitted create_fastapi_app options inherit compiled server.yaml policy end to end."""
        from fastapi.testclient import TestClient
        from starlette.websockets import WebSocketDisconnect

        custom_yaml = (
            DEFAULT_SERVER_YAML.replace("host: 127.0.0.1", "host: localhost")
            .replace("requestTimeoutSeconds: 300", "requestTimeoutSeconds: 0.05")
            .replace("maxConcurrentRequests: 8", "maxConcurrentRequests: 3")
            .replace("maxRequestBytes: 1MiB", "maxRequestBytes: 1024")
            .replace("openapi: true", "openapi: false")
            .replace("agentPrincipal: optional", "agentPrincipal: required")
        )
        with tempfile.TemporaryDirectory() as directory:
            artifact = _compile_graph_artifact(Path(directory))
            (artifact / "server.yaml").write_text(custom_yaml, encoding="utf-8")
            captured: dict[str, Any] = {}

            def record_build(path: Any, **kwargs: Any) -> Any:
                """Capture merged settings forwarded into _build_fastapi_app."""
                captured.update(kwargs)
                return SimpleNamespace(add_middleware=lambda *_a, **_kw: None)

            with patch("harnest.runtime._build_fastapi_app", side_effect=record_build):
                create_fastapi_app(artifact)

            self.assertEqual(captured["bind_host"], "localhost")
            self.assertEqual(captured["request_timeout"], 0.05)
            self.assertEqual(captured["max_concurrency"], 3)
            self.assertEqual(captured["max_request_bytes"], 1024)
            self.assertFalse(captured["playground_enabled"])
            self.assertFalse(captured["openapi_enabled"])
            self.assertFalse(captured["live_enabled"])
            self.assertFalse(captured["agui_enabled"])
            self.assertFalse(captured["a2a_enabled"])
            self.assertFalse(captured["framework_server"])
            self.assertTrue(captured["agent_principal_required"])

            with TestClient(create_fastapi_app(artifact)) as client:
                self.assertEqual(client.get("/").status_code, 404)
                self.assertEqual(client.get("/openapi.json").status_code, 404)
                self.assertEqual(client.get("/docs").status_code, 404)
                self.assertEqual(client.post("/agui", json={"messages": []}).status_code, 404)
                self.assertEqual(client.post("/responses", json={"input": "hi"}).status_code, 403)
                oversized = client.post(
                    "/responses",
                    content=b"x" * 1025,
                    headers={"content-type": "application/json"},
                )
                self.assertEqual(oversized.status_code, 413)
                with self.assertRaises(WebSocketDisconnect) as closed:
                    with client.websocket_connect("/live"):
                        self.fail("live websocket must stay disabled")
                self.assertEqual(closed.exception.code, 1008)

        with tempfile.TemporaryDirectory() as directory:
            slow_artifact = _compile_graph_artifact(Path(directory), delay_seconds=0.25)
            (slow_artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace(
                    "requestTimeoutSeconds: 300", "requestTimeoutSeconds: 0.05"
                ),
                encoding="utf-8",
            )
            with TestClient(create_fastapi_app(slow_artifact)) as client:
                timed_out = client.post("/responses", json={"input": "slow"})
                self.assertEqual(timed_out.status_code, 504)

    def test_create_fastapi_app_explicit_kwargs_override_server_yaml(self) -> None:
        """Explicit keyword overrides supersede server.yaml and skip overridden env vars."""
        from fastapi.testclient import TestClient

        templated_yaml = (
            DEFAULT_SERVER_YAML.replace("host: 127.0.0.1", "host: ${UNSET_APP_HOST}")
            .replace("port: 1907", "port: ${UNSET_APP_PORT}")
            .replace(
                "requestTimeoutSeconds: 300",
                "requestTimeoutSeconds: ${UNSET_APP_TIMEOUT}",
            )
            .replace(
                "maxConcurrentRequests: 8",
                "maxConcurrentRequests: ${UNSET_APP_CONCURRENCY}",
            )
            .replace("maxRequestBytes: 1MiB", "maxRequestBytes: ${UNSET_APP_BYTES}")
            .replace("enabled: false", "enabled: ${UNSET_APP_PLAYGROUND}")
            .replace("openapi: true", "openapi: false")
            .replace("agentPrincipal: optional", "agentPrincipal: required")
        )
        with tempfile.TemporaryDirectory() as directory:
            artifact = _compile_graph_artifact(Path(directory))
            (artifact / "server.yaml").write_text(templated_yaml, encoding="utf-8")
            app = create_fastapi_app(
                artifact,
                bind_host="testserver",
                request_timeout=30,
                max_concurrency=4,
                max_request_bytes=4096,
                playground_enabled=True,
                openapi_enabled=True,
                live_enabled=True,
                agui_enabled=True,
                agent_principal_required=False,
            )
            with TestClient(app) as client:
                self.assertEqual(client.get("/openapi.json").status_code, 200)
                self.assertEqual(
                    client.post("/agui", json={"messages": [], "state": {}}).status_code,
                    200,
                )
                reply = client.post(
                    "/responses", json={"input": "x" * 1500}
                )
                self.assertEqual(reply.status_code, 200, reply.text)
                with client.websocket_connect("/live") as socket:
                    socket.send_json({"type": "connect"})
                    self.assertEqual(socket.receive_json()["type"], "session.connected")
                    socket.send_json({"type": "session.close"})

    def test_create_fastapi_app_ignores_unset_listener_placeholders_only(self) -> None:
        """Unset ${PORT}/${ALLOW_REMOTE} do not block embedding, but bad syntax or used env vars fail."""
        from fastapi.testclient import TestClient

        with tempfile.TemporaryDirectory() as directory:
            artifact = _compile_graph_artifact(Path(directory))
            (artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace("port: 1907", "port: ${UNSET_LISTENER_PORT}")
                .replace("allowRemote: false", "allowRemote: ${UNSET_ALLOW_REMOTE}")
                .replace("live: false", "live: true"),
                encoding="utf-8",
            )
            with TestClient(create_fastapi_app(artifact)) as client:
                with client.websocket_connect("/live") as socket:
                    socket.send_json({"type": "connect"})
                    self.assertEqual(socket.receive_json()["type"], "session.connected")
                    socket.send_json({"type": "session.close"})

            # Bad template syntax still fails closed even on listener-only fields.
            (artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace("port: 1907", "port: $PORT"),
                encoding="utf-8",
            )
            with self.assertRaises(ServerConfigError):
                create_fastapi_app(artifact)

            # Unset env placeholder on a consumed app field fails closed when not overridden.
            (artifact / "server.yaml").write_text(
                DEFAULT_SERVER_YAML.replace(
                    "maxRequestBytes: 1MiB", "maxRequestBytes: ${UNSET_REQ_BYTES}"
                ),
                encoding="utf-8",
            )
            with self.assertRaises(ServerConfigError):
                create_fastapi_app(artifact)

    def test_create_fastapi_app_missing_fallback_malformed_symlink_and_validation(
        self,
    ) -> None:
        """Missing server.yaml falls back cleanly; malformed/symlink files and bad args fail closed."""
        from fastapi.testclient import TestClient

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            artifact = _compile_graph_artifact(root)
            config_path = artifact / "server.yaml"
            config_path.unlink()

            fallback = load_app_server_config(config_path)
            self.assertTrue(fallback.live)
            self.assertEqual(fallback.http.host, "127.0.0.1")

            with TestClient(create_fastapi_app(artifact)) as client:
                self.assertEqual(client.get("/openapi.json").status_code, 200)
                self.assertEqual(client.post("/responses", json={"input": "hi"}).status_code, 200)
                with client.websocket_connect("/live") as socket:
                    socket.send_json({"type": "connect"})
                    self.assertEqual(socket.receive_json()["type"], "session.connected")
                    socket.send_json({"type": "session.close"})

            # Explicit invalid values preserve exact ValueError and TypeError diagnostics.
            with self.assertRaises(ValueError):
                create_fastapi_app(artifact, request_timeout=0)
            with self.assertRaises(ValueError):
                create_fastapi_app(artifact, max_concurrency=0)
            for flag in (
                "live_enabled",
                "agui_enabled",
                "a2a_enabled",
                "framework_server",
                "openapi_enabled",
                "playground_enabled",
                "agent_principal_required",
            ):
                with self.subTest(flag=flag), self.assertRaises(TypeError):
                    create_fastapi_app(artifact, **{flag: "true"})

            # Malformed YAML fails closed with ServerConfigError.
            config_path.write_text(
                DEFAULT_SERVER_YAML + "playground:\n  enabled: false\n",
                encoding="utf-8",
            )
            with self.assertRaises(ServerConfigError):
                create_fastapi_app(artifact)

            # Symlinked server.yaml fails closed with ServerConfigError.
            target = root / "real-server.yaml"
            target.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            config_path.unlink()
            config_path.symlink_to(target)
            with self.assertRaises(ServerConfigError):
                create_fastapi_app(artifact)


if __name__ == "__main__":
    unittest.main()
