"""Run channel ownership and restart cases against real PostgreSQL transactions."""

import os
import unittest
import uuid

from test_task_store_postgres import isolated_store
import test_channel_worker as contract


_DSN = os.environ.get("HARNEST_TEST_POSTGRES_DSN")


@unittest.skipUnless(_DSN, "set HARNEST_TEST_POSTGRES_DSN for durable channel worker integration")
class PostgresChannelWorkerTests(contract.ChannelWorkerTests):
    async def asyncSetUp(self):
        """Use a fresh test scope and register cleanup before closing the shared pool."""
        self.prefix, self.scopes = uuid.uuid4().hex, set()
        await super().asyncSetUp()
        self.store = await isolated_store(self)
        await self.store.start()
        self.addAsyncCleanup(self.store.close)
        self.worker = self.make_worker()

    async def test_fresh_pool_recovers_admitted_input_and_unsent_reply(self):
        """Close all connections at both crash boundaries and recover through a new pool."""
        await self.worker.admit(self.event)
        await self.store.close()
        await self.store.start()
        await self.make_worker().step()
        self.invoke.assert_awaited_once()
        self.send.assert_not_awaited()
        await self.store.close()
        await self.store.start()
        await self.make_worker().step()
        self.send.assert_awaited_once()
        self.invoke.assert_awaited_once()

    async def test_queued_event_through_compiled_agent_to_threaded_reply(self):
        """Keep the PostgreSQL restart, real HTTP invocation and deduplication boundary."""
        from pathlib import Path
        import tempfile
        import httpx
        from harnest.bundle import compile_artifact
        from harnest.channels import ChannelHTTPInvoker
        from harnest.runtime import create_fastapi_app
        from _http_compiled_channel_fixture import write_agent
        from _session_store_fixture import write_session_store

        with tempfile.TemporaryDirectory() as directory:
            source, artifact = Path(directory) / "source", Path(directory) / "artifact"
            write_agent(source)
            write_session_store(source)
            compile_artifact(source, artifact, framework="adk")
            app = create_fastapi_app(artifact)
            async with app.router.lifespan_context(app), httpx.AsyncClient(
                transport=httpx.ASGITransport(app=app), base_url="http://agent.test",
            ) as agent:
                invoke = ChannelHTTPInvoker(agent, lambda actor: {
                    "Authorization": "Bearer test-worker", "X-Channel-Actor": actor,
                })
                worker = self.make_worker(invoke=invoke)
                await worker.admit(self.event)
                self.send.assert_not_awaited()
                await self.store.close()
                await self.store.start()
                await worker.step()
                await worker.step()
                await worker.admit(self.event)
                await worker.step()
                self.send.assert_awaited_once()
                reply = self.send.await_args.args[0]
                self.assertEqual(reply.content, self.event.content)
                self.assertEqual(reply.reply_to, {"thread_id": self.event.message_id})
