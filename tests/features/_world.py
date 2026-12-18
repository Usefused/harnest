"""Everything outside the agent: a model and the author's own services.

It runs in the test process, so it keeps its state when an agent server is killed.
"""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
from typing import Any


@dataclass
class Call:
    """One request that a service received and acted on."""

    service: str
    order: str
    idempotency_key: str | None


@dataclass
class Hold:
    """A service that has done its work but does not answer yet."""

    reached: threading.Event = field(default_factory=threading.Event)
    released: threading.Event = field(default_factory=threading.Event)

    def wait(self, timeout: float = 20) -> None:
        """Return once an agent is waiting for this service."""
        if not self.reached.wait(timeout):
            raise AssertionError("the agent never called this service")


class World:
    """Serve the model and the shop on one local port."""

    def __init__(self) -> None:
        self.calls: list[Call] = []
        self._holds: dict[str, Hold] = {}
        self._lock = threading.Lock()
        world = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_args: Any) -> None:
                """Keep request logs out of the test output."""

            def do_POST(self) -> None:
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                try:
                    if self.path.startswith("/shop/"):
                        _send_json(self, world._act(self.path.removeprefix("/shop/"), body))
                    else:
                        _complete(self, body)
                except (BrokenPipeError, ConnectionResetError):
                    pass  # The agent was killed while it waited for this answer.

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._server.daemon_threads = True
        self.url = f"http://127.0.0.1:{self._server.server_port}"
        threading.Thread(target=self._server.serve_forever, daemon=True).start()

    def close(self) -> None:
        for hold in self._holds.values():
            hold.released.set()
        self._server.shutdown()
        self._server.server_close()

    def count(self, service: str, order: str) -> int:
        """Count what happened to an order. Repeats with the same idempotency key count once."""
        calls = [item for item in self.calls if (item.service, item.order) == (service, order)]
        keyed = {item.idempotency_key for item in calls if item.idempotency_key}
        return len(keyed) + sum(item.idempotency_key is None for item in calls)

    @contextmanager
    def hold(self, service: str) -> Iterator[Hold]:
        """Let a service act, but keep its answer back until the block ends."""
        hold = self._holds[service] = Hold()
        try:
            yield hold
        finally:
            del self._holds[service]
            hold.released.set()

    def _act(self, service: str, body: dict[str, Any]) -> dict[str, str]:
        with self._lock:
            self.calls.append(Call(service, body["order"], body.get("idempotency_key")))
        hold = self._holds.get(service)
        if hold:
            hold.reached.set()
            hold.released.wait(60)
        return {"reference": f"{service}-{body['order']}"}


def _plan(body: dict[str, Any]) -> tuple[str, Any]:
    """Decide like a very obedient model.

    "reserve A-1 then pay A-1" calls those two tools in order. The answer starts with
    the number of user messages in the conversation, so a lost or repeated one shows.
    """
    messages = body["messages"]
    users = [index for index, item in enumerate(messages) if item["role"] == "user"]
    request = _text(messages[users[-1]]["content"])
    results = _tool_results(messages[users[-1]:])
    offered = {item["function"]["name"] for item in body.get("tools") or ()}
    steps = [part.split(maxsplit=1) for part in request.split(" then ")]
    if len(results) < len(steps) and steps[len(results)][0] in offered:
        name, order = steps[len(results)]
        return "call", (name, {"order_id": order})
    return "text", f"[{len(users)}] {' and '.join(results) or request}"


def _tool_results(messages: list[dict[str, Any]]) -> list[str]:
    return [_text(item["content"]) for item in messages if item["role"] == "tool"]


def _text(content: Any) -> str:
    """Read plain or part-based message content, and unwrap a tool's result."""
    if isinstance(content, list):
        content = "".join(part.get("text", "") for part in content)
    try:
        value = json.loads(content)
    except ValueError:
        return content
    if isinstance(value, dict):
        value = value.get("result", value)
    return value if isinstance(value, str) else json.dumps(value)


def _complete(handler: BaseHTTPRequestHandler, body: dict[str, Any]) -> None:
    """Answer one OpenAI chat completion, streamed or not."""
    kind, value = _plan(body)
    if kind == "call":
        name, arguments = value
        # The position keeps IDs unique within a conversation and equal when a run repeats a turn.
        tool = {"id": f"call_{len(body['messages'])}", "type": "function",
                "function": {"name": name, "arguments": json.dumps(arguments)}}
        parts, finish = [{"role": "assistant", "content": None, "tool_calls": [{"index": 0, **tool}]}], "tool_calls"
        message = {"role": "assistant", "content": None, "tool_calls": [tool]}
    else:
        parts = [{"role": "assistant", "content": word + " "} for word in value.split()[:-1]]
        parts.append({"role": "assistant", "content": value.split()[-1]})
        finish, message = "stop", {"role": "assistant", "content": value}
    common = {"id": "chatcmpl-1", "created": 0, "model": body["model"]}
    usage = {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
    if not body.get("stream"):
        choice = {"index": 0, "message": message, "finish_reason": finish}
        _send_json(handler, {**common, "object": "chat.completion", "choices": [choice], "usage": usage})
        return
    handler.send_response(200)
    handler.send_header("Content-Type", "text/event-stream")
    handler.end_headers()
    choices = [{"index": 0, "delta": part, "finish_reason": None} for part in parts]
    choices.append({"index": 0, "delta": {}, "finish_reason": finish})
    for choice in choices:
        chunk = {**common, "object": "chat.completion.chunk", "choices": [choice]}
        handler.wfile.write(f"data: {json.dumps(chunk)}\n\n".encode())
        handler.wfile.flush()
    handler.wfile.write(b"data: [DONE]\n\n")


def _send_json(handler: BaseHTTPRequestHandler, value: dict[str, Any]) -> None:
    payload = json.dumps(value).encode()
    handler.send_response(200)
    handler.send_header("Content-Type", "application/json")
    handler.send_header("Content-Length", str(len(payload)))
    handler.end_headers()
    handler.wfile.write(payload)
