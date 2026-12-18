"""Exercise code-first feedback across discovery, transport and durable ownership."""

import asyncio
import json
from pathlib import Path
import sqlite3
import tempfile
import time
import unittest
from unittest.mock import patch

from fastapi.testclient import TestClient

from harnest.extension_loader import ExtensionDiscoveryError, discover_extensions
from harnest.feedback import (
    Feedback,
    FeedbackKey,
    FeedbackQuery,
    Reason,
    SQLiteFeedbackStore,
    StaleFeedback,
    Vote,
)
from harnest.runtime_auth import AuthPrincipal
from harnest.neutral_runtime import create_neutral_app
from harnest.playground_authoring import authoring_workspace
from _session_store_fixture import write_session_store
from test_neutral_runtime import ApprovalDriver, FakeDriver, HeaderAuthenticator


class FeedbackTests(unittest.TestCase):
    def setUp(self):
        """Keep local browser databases and authored factories test-scoped."""
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.enterContext(patch("pathlib.Path.home", return_value=self.root))
        write_session_store(self.root)

    def policy(self, expression):
        """Load the same public factory a compiled project would discover."""
        tree = self.root / "lifecycle"
        (tree / "feedback.py").write_text(
            "from harnest import lifecycle\n"
            "from harnest.feedback import Feedback, Reason\n"
            "@lifecycle.feedback.configure\n"
            f"def form(): return {expression}\n",
            encoding="utf-8",
        )
        return discover_extensions(tree, framework="langgraph")

    def client(self, driver=None, **kwargs):
        """Use the launcher-owned local boundary without global environment changes."""
        kwargs.setdefault("playground_enabled", True)
        kwargs.setdefault("live_enabled", True)
        with authoring_workspace(None, eval_root=self.root):
            app = create_neutral_app(driver or FakeDriver(), **kwargs)
        return self.enterContext(TestClient(app))

    @staticmethod
    def answer(client):
        """Return the resource URL from the ordinary Responses envelope."""
        response = client.post("/responses", json={"input": "private question"}).json()
        return f"/responses/{response['id']}/feedback?sessionId={response['sessionId']}"

    def test_local_identity_etags_restart_and_withdrawal(self):
        client = self.client()
        path = self.answer(client)
        initial = client.get(path)
        self.assertEqual(initial.headers["etag"], '"0"')
        self.assertIsNone(initial.json()["vote"])
        vote = {"rating": "negative", "reason": "incomplete"}
        saved = client.put(path, json=vote, headers={"If-Match": '"0"'})
        self.assertEqual(saved.headers["etag"], '"1"')
        self.assertEqual(
            client.put(path, json=saved.json()["vote"]).json(), saved.json()
        )
        self.assertEqual(
            client.delete(path, headers={"If-Match": '"0"'}).status_code, 412
        )
        self.assertEqual(
            client.put(path, json={**vote, "comment": "private"}).status_code, 422
        )
        self.assertEqual(
            client.put(
                path, json=vote, headers={"Origin": "https://other.example"}
            ).status_code,
            403,
        )
        other = self.client()
        for method in ("GET", "PUT", "DELETE"):
            self.assertEqual(other.request(method, path, json=vote).status_code, 404)
        other.cookies.update(client.cookies)
        self.assertEqual(other.get(path).json(), saved.json())
        response_id = path.split("/")[2]
        batch = f"/sessions/{path.split('=')[-1]}/feedback"
        page = other.get(batch, params={"responseId": [response_id, "missing"]})
        self.assertEqual(page.json(), {response_id: saved.json()})
        other.cookies.clear()
        self.assertEqual(
            other.get(batch, params={"responseId": response_id}).json(), {}
        )
        other.cookies.update(client.cookies)
        self.assertEqual(other.get(path + "-changed").status_code, 404)
        self.assertEqual(
            other.put(path, json={"rating": "positive"}).json()["revision"], 2
        )
        self.assertEqual(other.delete(path).status_code, 204)
        self.assertEqual(other.delete(path).headers["etag"], '"3"')
        self.assertIsNone(other.get(path).json()["vote"])
        db = next(self.root.rglob("*.sqlite3"))
        self.assertNotIn(b"private question", db.read_bytes())

    def test_discovery_and_localized_client_codes(self):
        policy = self.policy(
            'Feedback(prompt="Resolved?", playground=False, allow_comments=True, '
            'max_comment_length=6, negative_reasons=(Reason("bad", "Incorrect"),), '
            "require_reason_on_negative=True, positive_reasons=())"
        )
        client = self.client(lifecycle_extensions=policy.listeners)
        self.assertFalse(client.get("/agent").json()["feedback"]["playground"])
        methods = client.get("/openapi.json").json()["paths"][
            "/responses/{response_id}/feedback"
        ]
        self.assertEqual(set(methods), {"get", "put", "delete"})
        self.assertIn(
            "rating",
            methods["put"]["requestBody"]["content"]["application/json"]["schema"][
                "required"
            ],
        )
        path = self.answer(client)
        form = client.get(path).json()["form"]
        self.assertEqual(form["positive"]["reasons"], [])
        self.assertEqual(
            form["negative"]["reasons"], [{"code": "bad", "label": "Incorrect"}]
        )
        vote = {"rating": "negative", "reason": "bad", "comment": "错误"}
        for invalid in (
            {"rating": "negative"},
            {**vote, "reason": "Incorrect"},
            {**vote, "owner": "forged"},
            {**vote, "correction": "no"},
            {**vote, "rating": "positive"},
            {**vote, "comment": "too long"},
        ):
            self.assertEqual(client.put(path, json=invalid).status_code, 422)
        self.assertEqual(client.put(path, json=vote).json()["vote"]["comment"], "错误")
        self.assertEqual(
            client.put(path, json={"rating": "positive"}).json()["revision"], 2
        )

    def test_disabled_and_invalid_forms(self):
        for settings in (
            dict(retention_days=0),
            dict(max_comment_length=True),
            dict(negative_reasons=(), require_reason_on_negative=True),
            dict(positive_reasons=(Reason("same", "A"), Reason("same", "B"))),
        ):
            with self.assertRaises(ValueError):
                Feedback(**settings)
        with self.assertRaises(ExtensionDiscoveryError):
            self.policy("None")
        with self.assertRaises(ExtensionDiscoveryError):
            self.policy('Feedback(store="missing")')
        disabled = self.policy("Feedback(enabled=False)")
        client = self.client(lifecycle_extensions=disabled.listeners)
        self.assertNotIn("feedback", client.get("/agent").json()["endpoints"])
        self.assertEqual(client.get(self.answer(client)).status_code, 404)
        self.assertFalse(list(self.root.rglob("*.sqlite3")))
        (self.root / "lifecycle" / "duplicate.py").write_text(
            "from harnest import lifecycle\n@lifecycle.feedback.configure\ndef duplicate(): pass\n"
        )
        with self.assertRaisesRegex(ExtensionDiscoveryError, "declared once"):
            self.policy("Feedback()")

    def test_deployment_requires_identity_and_named_storage(self):
        original = self.policy("Feedback()")
        with self.assertRaisesRegex(ValueError, "authentication"):
            create_neutral_app(FakeDriver(), lifecycle_extensions=original.listeners)
        with self.assertRaisesRegex(ValueError, "named"):
            create_neutral_app(
                FakeDriver(),
                lifecycle_extensions=original.listeners,
                authenticator=HeaderAuthenticator(),
            )
        (self.root / "lifecycle" / "votes.py").write_text(
            "from harnest import lifecycle\n"
            "from harnest.feedback import SQLiteFeedbackStore\n"
            "@lifecycle.storage.custom('quality')\n"
            f"def votes(): return SQLiteFeedbackStore({str(self.root / 'votes.db')!r})\n"
        )
        config = self.policy("Feedback(store='quality')")
        app = create_neutral_app(
            FakeDriver(),
            playground_enabled=False,
            lifecycle_extensions=config.listeners,
            custom_stores=config.storage_registry.custom,
            authenticator=HeaderAuthenticator(),
        )
        with TestClient(app, headers={"x-test-user": "alice"}) as client:
            path = self.answer(client)
            self.assertEqual(client.get(path).status_code, 200)
            self.assertEqual(
                client.get(path, headers={"x-test-user": "bob"}).status_code, 404
            )

    def test_local_review_scope_and_pagination(self):
        policy = self.policy("Feedback(allow_comments=True)")
        client = self.client(lifecycle_extensions=policy.listeners)
        path = "/feedback/inbox"
        self.assertEqual(
            client.get("/agent").json()["endpoints"]["feedbackInbox"], path
        )
        self.assertEqual(client.head(path).status_code, 204)
        for rating in ("negative", "positive"):
            url = self.answer(client)
            self.assertEqual(
                client.put(
                    url, json={"rating": rating, "comment": "private"}
                ).status_code,
                200,
            )
        page = client.get(path, params={"limit": 1})
        self.assertEqual(page.headers["cache-control"], "no-store")
        data = page.json()
        self.assertEqual((data["eligible"], data["pending"]), (2, 2))
        row = data["items"][0]
        self.assertNotIn("owner", row)
        other = self.client()
        self.assertEqual(other.get(path).json()["eligible"], 0)
        target = path + "/" + row["responseId"]
        change = {"revision": 1, "reviewed": True}
        self.assertEqual(other.put(target, json=change).status_code, 404)
        self.assertEqual(
            client.put(
                target, json=change, headers={"origin": "https://elsewhere.test"}
            ).status_code,
            403,
        )
        self.assertEqual(
            client.put(target, json={**change, "reviewed": 1}).status_code, 422
        )
        self.assertEqual(client.put(target, json=change).status_code, 204)
        self.assertEqual(
            client.get(path, params={"reviewed": True}).json()["items"][0][
                "responseId"
            ],
            row["responseId"],
        )
        second = client.get(path, params={"cursor": data["nextCursor"]}).json()
        self.assertNotEqual(second["items"][0]["responseId"], row["responseId"])
        self.assertIsNone(second["nextCursor"])
        self.assertEqual(client.get(path, params={"until": 1}).json()["eligible"], 0)
        for params in ({"since": 2, "until": 1}, {"cursor": "invalid"}, {"limit": 101}):
            self.assertEqual(client.get(path, params=params).status_code, 422)

    def test_authenticated_review_requires_trusted_boolean(self):
        class Auth:
            async def authenticate(self, connection):
                user = connection.headers["x-test-user"]
                return AuthPrincipal(
                    user,
                    {
                        "harnest:feedback:review": {
                            "reviewer": True,
                            "spoof": "true",
                        }.get(user)
                    },
                )

        client = self.client(authenticator=Auth())
        client.headers.update({"x-test-user": "alice"})
        answer = self.answer(client)
        client.put(answer, json={"rating": "negative"}).raise_for_status()
        inbox = "/feedback/inbox"
        target = inbox + "/" + answer.split("/")[2]
        change = {"reviewed": True, "revision": 1}
        for user in ("alice", "spoof"):
            client.headers.update({"x-test-user": user})
            self.assertEqual(client.head(inbox).status_code, 403)
            self.assertEqual(client.get(inbox).status_code, 403)
            self.assertEqual(client.put(target, json=change).status_code, 403)
        client.headers.update({"x-test-user": "reviewer"})
        self.assertEqual(client.get(answer).status_code, 404)
        self.assertEqual(client.get(inbox).json()["negative"], 1)
        self.assertEqual(client.put(target, json=change).status_code, 204)
        client.put(
            answer, json={"rating": "positive"}, headers={"x-test-user": "alice"}
        ).raise_for_status()
        self.assertEqual(client.put(target, json=change).status_code, 412)
        self.assertEqual(client.get(inbox).json()["pending"], 1)

    def test_discovered_hooks_veto_retry_and_withdrawal(self):
        (self.root / "lifecycle" / "events.py").write_text("""
import queue
from harnest import lifecycle
from harnest.feedback import FeedbackRejected
events = queue.Queue()
@lifecycle.feedback.before
def validate(ctx, vote):
    events.put(("before", vote.rating))
    if vote.comment == "blocked": raise FeedbackRejected("private veto")
    if vote.comment == "broken": raise KeyError("private error")
@lifecycle.feedback.after
async def changed(ctx, event):
    events.put((ctx, event))
    if ctx.attempt == 1 and event.kind == "created": raise ValueError("private error")
@lifecycle.feedback.on_error
def failed(ctx, failure):
    events.put((failure.phase, failure.error_type))
""")
        policy = self.policy("Feedback(allow_comments=True)")
        events = next(
            x.callback for x in policy.listeners if x.phase == "feedback_before"
        ).__globals__["events"]
        client = self.client(lifecycle_extensions=policy.listeners)
        path = self.answer(client)
        vote = {"rating": "negative", "comment": "private"}
        self.assertEqual(
            self.client(lifecycle_extensions=policy.listeners)
            .put(path, json=vote)
            .status_code,
            404,
        )
        self.assertTrue(events.empty())
        for text, status in (("blocked", 422), ("broken", 503)):
            result = client.put(path, json={**vote, "comment": text})
            self.assertEqual(result.status_code, status)
            self.assertNotIn("private", result.text)
            self.assertEqual(events.get(timeout=2), ("before", "negative"))
        self.assertEqual(events.get(timeout=2), ("before", "KeyError"))
        self.assertEqual(client.get(path).json()["revision"], 0)
        self.assertEqual(client.put(path, json=vote).json()["revision"], 1)
        self.assertEqual(events.get(timeout=2), ("before", "negative"))
        ctx, event = events.get(timeout=2)
        self.assertEqual(event.kind, "created")
        self.assertNotIn("private", repr(event))
        self.assertEqual(events.get(timeout=2), ("after", "ValueError"))
        self.assertEqual(client.put(path, json=vote).json()["revision"], 1)
        self.assertEqual(client.delete(path).status_code, 204)
        retry, same = events.get(timeout=5)
        self.assertEqual(
            (retry.event_id, retry.attempt, same), (ctx.event_id, 2, event)
        )
        self.assertEqual(events.get(timeout=2)[1].kind, "withdrawn")
        self.assertTrue(events.empty())

    def test_stream_live_and_approval_finality(self):
        client = self.client()
        stream = client.post("/responses", json={"input": "hello", "stream": True})
        frames = [
            json.loads(line[5:])
            for line in stream.text.splitlines()
            if line.startswith("data:")
        ]
        final = frames[-1]
        session = final["sessionId"]
        self.assertEqual(
            client.get(
                f"/responses/{final['responseId']}/feedback?sessionId={session}"
            ).status_code,
            200,
        )
        with client.websocket_connect("/live") as socket:
            socket.send_json({"type": "connect", "sessionId": session})
            socket.receive_json()
            socket.send_json(
                {"type": "response.create", "requestId": "1", "input": "hello"}
            )
            frame = socket.receive_json()
            while frame["type"] != "response.completed":
                frame = socket.receive_json()
            socket.send_json({"type": "session.close"})
        self.assertEqual(
            client.get(
                f"/responses/{frame['responseId']}/feedback?sessionId={session}"
            ).status_code,
            200,
        )
        client = self.client(ApprovalDriver())
        request = client.post("/responses", json={"input": "record"}).json()
        path = f"/responses/{request['id']}/feedback?sessionId={request['sessionId']}"
        self.assertEqual(client.get(path).status_code, 404)
        client.post(
            f"/approvals/{request['requiredAction']['id']}",
            json={"decision": "approve"},
        )
        self.assertEqual(client.get(path).status_code, 200)

    def test_storage_failure_isolated(self):
        client = self.client()
        with patch.object(
            SQLiteFeedbackStore, "register", side_effect=OSError("private")
        ):
            with self.assertLogs("harnest.agent.feedback.audit", "WARNING") as capture:
                path = self.answer(client)
        self.assertNotIn("private", str(capture.output))
        self.assertEqual(client.get(path).status_code, 404)
        with patch.object(
            SQLiteFeedbackStore, "replace", side_effect=OSError("private")
        ):
            response = client.put(path, json={"rating": "positive"})
            self.assertEqual(response.status_code, 503)
            self.assertNotIn("private", response.text)


class FeedbackStoreTests(unittest.IsolatedAsyncioTestCase):
    async def test_committed_vote_wakes_a_separate_listener(self):
        """Separate hook instances sharing the same store wake before the retry scan."""
        from types import SimpleNamespace
        from harnest.feedback_hooks import FeedbackHooks, feedback_workers
        from harnest.lifecycle import LifecycleListener

        idle = asyncio.Event()
        delivered = asyncio.Event()

        class Outbox(SQLiteFeedbackStore):
            async def claim(self, *args):
                """Let the writer wait until the listener has drained the initial page."""
                job = await super().claim(*args)
                if job is None:
                    idle.set()
                return job

        async def after(ctx, event):
            """Observe the durable delivery without inspecting the vote."""
            delivered.set()

        store = Outbox(Path(self.enterContext(tempfile.TemporaryDirectory())) / "votes.sqlite3")
        await store.start()
        self.addAsyncCleanup(store.close)
        key = FeedbackKey("agent", "id", "owner")
        await store.register(key, int(time.time()) + 100)
        listeners = [LifecycleListener("feedback_after", after, 0, "hooks.py", 1, "after")]
        reader = FeedbackHooks("agent", store, listeners)
        writer = FeedbackHooks("agent", store, listeners)
        async with feedback_workers(SimpleNamespace(state=SimpleNamespace(feedback_hooks=reader))):
            await asyncio.wait_for(idle.wait(), 1)
            idle.clear()
            await writer.mutate(key, Vote(rating="positive"), 0)
            await asyncio.wait_for(idle.wait(), 0.5)
            self.assertTrue(delivered.is_set())

    async def test_atomic_edits_scoped_queries_and_expiry(self):
        path = Path(self.enterContext(tempfile.TemporaryDirectory())) / "votes.sqlite3"
        store = SQLiteFeedbackStore(path)
        await store.start()
        key = FeedbackKey("agent", "id", "owner")
        expiry = int(time.time()) + 100
        self.assertTrue(await store.register(key, expiry))
        self.assertFalse(await store.register(key, expiry + 500))
        with self.assertRaises(KeyError):
            await store.read(FeedbackKey("another", "id", "owner"))
        results = await asyncio.gather(
            store.replace(key, Vote(rating="positive"), 0),
            SQLiteFeedbackStore(path).replace(key, Vote(rating="negative"), 0),
            return_exceptions=True,
        )
        self.assertEqual(
            sum(isinstance(result, StaleFeedback) for result in results), 1
        )
        statements = []
        connect = sqlite3.connect

        def traced(*args, **kwargs):
            db = connect(*args, **kwargs)
            db.set_trace_callback(statements.append)
            return db

        with patch("sqlite3.connect", side_effect=traced):
            self.assertEqual((await store.read(key)).expires_at, expiry)
            page = await store.read_many("agent", "owner", ("id", "unknown"))
            await store.inbox(FeedbackQuery("agent", ""))
        # One SELECT per owner lookup and two for the entire reviewer page.
        self.assertEqual(sum(sql.startswith("SELECT") for sql in statements), 4)
        self.assertEqual(list(page), ["id"])
        with patch("time.time", return_value=expiry):
            with self.assertRaises(KeyError):
                await store.read(key)
            with self.assertRaises(KeyError):
                await store.replace(key, None, None)
        await store.close()
