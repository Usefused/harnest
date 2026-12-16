"""Exercise scoped notification delivery, deadline ordering and shutdown races."""

import asyncio
import time
import unittest

from harnest._runtime_events import Subscription, publish


class RuntimeEventTests(unittest.IsolatedAsyncioTestCase):
    async def test_fanout_scope_and_cleanup(self):
        """Wake all matching consumers, including across threads, without retaining closed ones."""
        store = object()
        topic = ("task", "agent")
        with Subscription(store, topic) as first, Subscription(store, topic) as second:
            waiting = asyncio.create_task(first.wait(None))
            await asyncio.sleep(0)
            publish(object(), topic)
            publish(store, ("task", "other"))
            publish(store, ("feedback", "agent"))
            await asyncio.sleep(0.01)
            self.assertFalse(waiting.done())
            await asyncio.to_thread(publish, store, topic)
            await asyncio.wait_for(asyncio.gather(waiting, second.wait(None)), 1)
            first.close()
            publish(store, topic)
            await asyncio.wait_for(second.wait(None), 1)
            with self.assertRaises(TimeoutError):
                await asyncio.wait_for(first.wait(None), 0.03)

    async def test_burst_between_scan_and_wait_is_consumed_once(self):
        """Coalesce hints for a single durable scan even when the worker was busy."""
        source = object()
        with Subscription(source, ("timer", "run"), ("task", "app")) as changes:
            for _ in range(100):
                publish(source, ("task", "app"))
            publish(source, ("timer", "run"))
            await asyncio.wait_for(changes.wait(None), 1)
            with self.assertRaises(TimeoutError):
                await asyncio.wait_for(changes.wait(None), 0.03)
            # A cancelled wait must not strand the next notification.
            publish(source, ("timer", "run"))
            await asyncio.wait_for(changes.wait(None), 1)

    async def test_earlier_deadline_interrupts_sleep_and_keeps_later_work(self):
        """A scheduled wake survives immediate writes and a separate recovery timeout."""
        store = object()
        topic = ("timer", "app")
        with Subscription(store, topic) as changes:
            publish(store, topic, due_at=time.time() + 60)
            waiting = asyncio.create_task(changes.wait(None))
            await asyncio.sleep(0)
            due = time.time() + 0.08
            publish(store, topic, due_at=due)
            await asyncio.wait_for(waiting, 1)
            self.assertGreaterEqual(time.time(), due)
            later = time.time() + 0.08
            publish(store, topic, due_at=later)
            publish(store, topic)
            await changes.wait(None)
            await changes.wait(0.01)
            await asyncio.wait_for(changes.wait(None), 1)
            self.assertGreaterEqual(time.time(), later)
