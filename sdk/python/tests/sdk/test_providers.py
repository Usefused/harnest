"""Unit tests verifying all 22 typed lifecycle.* providers in harnest.sdk."""

from __future__ import annotations

import base64
import json
import unittest

import harnest.sdk as sdk
from harnest.sdk import Credential, UnitContext, build_app_description, lifecycle, reset_app_registry
from harnest.sdk.app import get_app_registry
from harnest.sdk.portable import FIELDS


async def _invoke_binding(kind: str, name: str, operation: str, payload: dict | None = None):
    """Look up the private unit bound to (kind, name) and invoke it with the goappbridge wire envelope."""
    desc = build_app_description()
    assert desc is not None
    bindings = desc["runtime"]["bindings"]
    matches = [unit_id for unit_id, spec in bindings.items() if spec["kind"] == kind and spec["name"] == name]
    assert len(matches) == 1, f"expected 1 binding for {kind}:{name}, got {matches}"
    unit = get_app_registry().units[matches[0]]
    ctx = UnitContext(unit=unit.name, request_id="req-1")
    return await unit.run(ctx, {"name": name, "operation": operation, "input": payload or {}})


class TypedProviderTests(unittest.IsolatedAsyncioTestCase):
    """Exercise all 22 typed lifecycle providers, decorator forms, fallbacks, and validation errors."""

    def setUp(self) -> None:
        """Start each test with an empty authoring registry."""
        reset_app_registry()

    def tearDown(self) -> None:
        """Reset registry declarations after each test."""
        reset_app_registry()

    def test_removed_raw_registrars_are_absent(self) -> None:
        """Verify raw register_provider, register_factory, and top-level register_* aliases were removed."""
        removed = (
            "register_provider",
            "register_factory",
            "run_factory_phase",
            "run_all_factory_phases",
            "register_memory",
            "register_compaction",
            "register_evals_improvement",
            "register_skills_improvement",
            "register_small_model",
            "register_decision_model",
        )
        for name in removed:
            self.assertFalse(hasattr(sdk, name), f"{name} should not be exported from harnest.sdk")

    async def test_all_22_typed_providers_bind_and_dispatch(self) -> None:
        """Every IR binding kind registers through lifecycle.* and dispatches clean typed inputs/outputs."""
        sessions: dict[str, dict] = {}
        events: list[str] = []

        @lifecycle.model_provider("local")
        async def local_model(ctx, req):
            """Echo model ID and before-hook flag."""
            return {"text": f"echo:{req['model_id']}:{req['prepared']}"}

        lifecycle.model_lifecycle(
            before=lambda req: {**req, "prepared": True},
            after=lambda res: {**res, "text": f"{res['text']}!"},
            on_error=lambda: events.append("model.error"),
            close=lambda: events.append("model.close"),
        )
        lifecycle.session_store(
            put=lambda req: sessions.__setitem__(req["session"]["id"], req["session"]),
            get=lambda req: sessions.get(req["session_id"]),
            list=lambda _req: list(sessions.values()),
            delete=lambda req: sessions.pop(req["session_id"], None),
            get_journal=lambda req: {"value": f"j:{req['key']}", "found": True},
            put_journal=lambda req: events.append(f"journal:{req['key']}"),
        )
        lifecycle.asset_store(
            put=lambda req: {"id": "a1", "mime_type": req["mime_type"]},
            get=lambda req: {"id": req["asset_id"]},
            delete=lambda req: events.append(f"asset.del:{req['asset_id']}"),
        )
        lifecycle.memory_store(
            put=lambda req: events.append(f"mem.put:{req['key']}"),
            get=lambda req: {"value": f"v:{req['key']}", "found": True},
            search=lambda _req: {"k1": "v1"},
            delete=lambda req: events.append(f"mem.del:{req['key']}"),
        )
        lifecycle.durability_store(
            save_run_status=lambda rec: events.append(f"run:{rec['run_id']}"),
            get_run_status=lambda req: {"run_id": req["run_id"], "session_id": "s1", "status": "done"},
            list_run_statuses=lambda _req: [{"run_id": "r1", "session_id": "s1", "status": "done"}],
            save_wait=lambda rec: events.append(f"wait:{rec['continuation_id']}"),
            get_wait=lambda req: {"continuation_id": req["continuation_id"], "status": "waiting"},
            list_waits=lambda _req: [],
            delete_wait=lambda req: events.append(f"wait.del:{req['continuation_id']}"),
            acquire_lease=lambda _req: True,
            release_lease=lambda req: events.append(f"lease.rel:{req['run_id']}"),
            save_a2a_task=lambda rec: events.append(f"a2a:{rec['id']}"),
            get_a2a_task=lambda req: {"id": req["task_id"], "state": "completed"},
            list_a2a_tasks=lambda _req: [],
        )
        lifecycle.durability_codec(
            encode=lambda req: json.dumps(req["value"]).encode("utf-8"),
            decode=lambda req: json.loads(base64.b64decode(req["data"]).decode("utf-8")),
        )
        oauth_tokens: dict[tuple[str, str], dict[str, Any]] = {}
        lifecycle.mcp_oauth_store(
            get_token=lambda req: oauth_tokens.get((req["user_id"], req["server_id"])),
            put_token=lambda req: oauth_tokens.__setitem__((req["user_id"], req["server_id"]), req["token"]),
            delete_token=lambda req: oauth_tokens.pop((req["user_id"], req["server_id"]), None),
            list_user_servers=lambda req: [s for u, s in oauth_tokens if u == req["user_id"]],
        )

        class RecordsStore:
            """Object-based custom store verifying method dispatch."""

            def lookup(self, ctx, args):
                """Return formatted ID."""
                return f"found:{args['id']}"

        lifecycle.custom_store("records", RecordsStore())

        @lifecycle.credentials
        def resolve_cred(req):
            """Return an opaque Credential wrapper."""
            return Credential(f"secret:{req['audience']}")

        lifecycle.skill_source(
            "lib",
            list=lambda _req: {"items": [{"id": "s1", "name": "s1", "description": "Skill"}]},
            load=lambda req: {"descriptor": {"id": req["id"], "name": req["id"], "description": "Skill"}, "content": "#"},
            resource=lambda req: {"content": f"res:{req['path']}"},
        )
        lifecycle.telemetry(
            export=lambda batch: events.append(f"spans:{len(batch['spans'])}"),
            shutdown=lambda: events.append("telemetry.shutdown"),
        )

        @lifecycle.sandbox_provider("box")
        def run_box(req):
            """Echo sandbox code."""
            return {"status": "succeeded", "exit_code": 0, "stdout": req["code"], "stderr": "", "files": []}

        @lifecycle.http_route("/ping")
        def ping_route(req):
            """Return raw bytes body which the adapter base64-encodes."""
            return {"status": 201, "body": b"ok"}

        lifecycle.resource(
            "db",
            start=lambda: events.append("db.start"),
            get=lambda: {"ready": True},
            close=lambda: events.append("db.close"),
        )
        lifecycle.token_counter("review", lambda _req: {"tokens": 7})
        lifecycle.token_observer("review", lambda report: events.append(f"obs:{report['phase']}"))
        lifecycle.tool_selector("review", lambda req: req["tools"])
        lifecycle.request_transform("review", lambda req: {**req, "transformed": True})
        lifecycle.token_scope("review", lambda _req: {"max_model_calls": 4})
        lifecycle.interaction(
            approve=lambda _req: {"approved": True},
            client_tool=lambda req: {"output": f"client:{req['name']}"},
        )
        lifecycle.online_evaluator(lambda _lease: {"passed": 1})
        lifecycle.eval_exporter(lambda ev: events.append(f"eval:{ev['type']}"))

        desc = build_app_description()
        assert desc is not None
        bound_kinds = sorted(spec["kind"] for spec in desc["runtime"]["bindings"].values())
        self.assertEqual(bound_kinds, sorted(FIELDS["Providers"].values()))

        # Exercise wire envelope dispatch end-to-end.
        prepared = await _invoke_binding("modelLifecycle", "default", "model.before", {"model_id": "m1"})
        self.assertTrue(prepared["prepared"])
        streamed = await _invoke_binding("modelProvider", "local", "model.stream", prepared)
        self.assertEqual(streamed, {"text": "echo:m1:True"})
        after = await _invoke_binding("modelLifecycle", "default", "model.after", streamed)
        self.assertEqual(after, {"text": "echo:m1:True!"})
        await _invoke_binding("modelLifecycle", "default", "model.error")
        await _invoke_binding("modelLifecycle", "default", "model.close")

        await _invoke_binding("sessionStore", "default", "store.session.put", {"session": {"id": "s1"}})
        self.assertEqual(
            await _invoke_binding("sessionStore", "default", "store.session.get", {"session_id": "s1"}),
            {"session": {"id": "s1"}},
        )
        self.assertEqual(
            await _invoke_binding("sessionStore", "default", "store.session.get_journal", {"session_id": "s1", "key": "k"}),
            {"value": "j:k", "found": True},
        )
        self.assertEqual(
            await _invoke_binding("assetStore", "default", "store.asset.get", {"asset_id": "a1"}),
            {"asset": {"id": "a1"}},
        )
        self.assertEqual(
            await _invoke_binding("memoryStore", "default", "store.memory.search", {"scope": "s", "prefix": "", "limit": 5}),
            {"items": {"k1": "v1"}},
        )
        self.assertEqual(
            await _invoke_binding("durabilityStore", "default", "store.durability.acquire_lease", {"run_id": "r", "owner": "o", "ttl_ms": 100}),
            {"acquired": True},
        )
        encoded = await _invoke_binding("durabilityCodec", "default", "store.durability.encode", {"value": {"ok": 1}})
        self.assertEqual(
            await _invoke_binding("durabilityCodec", "default", "store.durability.decode", encoded),
            {"value": {"ok": 1}},
        )
        await _invoke_binding("mcpOAuthStore", "default", "store.mcp_oauth.put_token", {"user_id": "u1", "server_id": "github", "token": {"access_token": "tok-1"}})
        self.assertEqual(
            await _invoke_binding("mcpOAuthStore", "default", "store.mcp_oauth.get_token", {"user_id": "u1", "server_id": "github"}),
            {"token": {"access_token": "tok-1"}},
        )
        self.assertEqual(
            await _invoke_binding("mcpOAuthStore", "default", "store.mcp_oauth.pop_flow", {"state": "st1"}),
            {"unsupported": True},
        )
        self.assertEqual(
            await _invoke_binding("customStore", "records", "store.custom", {"store": "records", "method": "lookup", "args": {"id": 9}}),
            {"result": "found:9"},
        )
        self.assertEqual(
            await _invoke_binding("credentialProvider", "default", "credential.resolve", {"audience": "api"}),
            {"credential": "secret:api"},
        )
        self.assertEqual(
            await _invoke_binding("httpRoute", "/ping", "http.request", {"method": "GET", "url": "/ping", "headers": {}}),
            {"status": 201, "body": "b2s="},
        )
        self.assertEqual(
            await _invoke_binding("interaction", "default", "approval.request", {}),
            {"approved": True},
        )
        self.assertEqual(
            await _invoke_binding("interaction", "default", "client_tool.request", {"name": "pick"}),
            {"output": "client:pick"},
        )
        self.assertEqual(
            await _invoke_binding("onlineEvaluator", "default", "eval.score", {}),
            {"passed": 1},
        )
        self.assertEqual(
            await _invoke_binding("resource", "db", "resource.get", {}),
            {"ready": True},
        )
        await _invoke_binding("spanExporter", "default", "telemetry.export", {"spans": [{"name": "s"}]})
        await _invoke_binding("spanExporter", "default", "telemetry.shutdown", {})
        self.assertIn("spans:1", events)
        self.assertIn("telemetry.shutdown", events)
        self.assertIn("model.close", events)

    async def test_omitted_hooks_validation_and_duplicate_slots(self) -> None:
        """Verify safe defaults on omitted hooks, eager validation errors, and duplicate rejection."""
        lifecycle.session_store()
        self.assertEqual(
            await _invoke_binding("sessionStore", "default", "store.session.get", {"session_id": "missing"}),
            {},
        )
        self.assertEqual(
            await _invoke_binding("sessionStore", "default", "store.session.get_journal", {"session_id": "s", "key": "k"}),
            {"found": False},
        )
        lifecycle.model_lifecycle("custom")
        self.assertEqual(
            await _invoke_binding("modelLifecycle", "custom", "model.before", {"x": 1}),
            {"x": 1},
        )
        with self.assertRaisesRegex(ValueError, "more than once"):
            lifecycle.session_store()
        with self.assertRaisesRegex(TypeError, "requires 'decode'"):
            lifecycle.durability_codec(encode=lambda _r: b"ok")
        with self.assertRaisesRegex(TypeError, "unknown modelLifecycle hook"):
            lifecycle.model_lifecycle({"bogus": lambda: None})


if __name__ == "__main__":
    unittest.main()
