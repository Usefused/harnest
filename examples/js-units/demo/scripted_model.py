"""A scripted OpenAI-compatible model for demonstrating the js-units agent.

It plays the model's part deterministically: look the ticket up, then call
issue_credit or close_ticket depending on the request, then summarise the
tool results in plain text. Every request is logged so the demo can show
exactly what the agent sent.
"""

from __future__ import annotations

import json
import re
import sys
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any


def text_of(content: Any) -> str:
    if isinstance(content, list):
        return " ".join(part.get("text", "") for part in content if isinstance(part, dict))
    return str(content or "")


def plan(messages: list[dict[str, Any]]) -> dict[str, Any]:
    """Return either a tool call or a final answer for this turn."""

    last_user = max(i for i, message in enumerate(messages) if message["role"] == "user")
    request = text_of(messages[last_user]["content"])
    results = [m for m in messages[last_user + 1:] if m["role"] == "tool"]
    found = re.search(r"T-\d+", request)
    ticket = found.group(0) if found else "T-100"
    if "resolve" in request.lower() and not results:
        # resolve_ticket looks the ticket up and closes it itself, by calling
        # the Python and TypeScript tools back through Harnest.
        return {"tool": "resolve_ticket", "arguments": {"ticket_id": ticket, "resolution": {"summary": "Courier re-delivered"}}}
    if not results:
        return {"tool": "lookup_ticket", "arguments": {"ticket_id": ticket}}
    if len(results) == 1 and "resolve" not in request.lower():
        if "close" in request.lower():
            return {"tool": "close_ticket", "arguments": {"ticket_id": ticket, "note": "Replacement sent"}}
        pounds = re.search(r"£(\d+)", request)
        pence = int(pounds.group(1)) * 100 if pounds else 1000
        return {"tool": "issue_credit", "arguments": {"ticket_id": ticket, "amount_pence": pence}}
    outcome = json.loads(text_of(results[-1]["content"]) or "{}")
    return {"text": f"Done. Result from the TypeScript tool: {json.dumps(outcome, ensure_ascii=False)}"}


def completion(step: dict[str, Any], model: str) -> dict[str, Any]:
    if "tool" in step:
        message = {"role": "assistant", "content": None, "tool_calls": [{
            "id": f"call_{uuid.uuid4().hex[:12]}", "type": "function",
            "function": {"name": step["tool"], "arguments": json.dumps(step["arguments"])},
        }]}
        reason = "tool_calls"
    else:
        message, reason = {"role": "assistant", "content": step["text"]}, "stop"
    return {
        "id": f"chatcmpl-{uuid.uuid4().hex[:12]}", "object": "chat.completion", "created": int(time.time()),
        "model": model, "choices": [{"index": 0, "message": message, "finish_reason": reason}],
        "usage": {"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
    }


def stream_chunks(response: dict[str, Any]) -> list[dict[str, Any]]:
    """Turn a completion into OpenAI streaming chunks."""

    choice = response["choices"][0]
    delta = dict(choice["message"])
    if delta.get("tool_calls"):
        delta["tool_calls"] = [dict(call, index=index) for index, call in enumerate(delta["tool_calls"])]
    base = {key: response[key] for key in ("id", "created", "model")} | {"object": "chat.completion.chunk"}
    return [
        base | {"choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
        base | {"choices": [{"index": 0, "delta": {}, "finish_reason": choice["finish_reason"]}]},
    ]


class Handler(BaseHTTPRequestHandler):
    def do_POST(self) -> None:  # noqa: N802 - http.server naming
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        step = plan(body["messages"])
        tools = [tool["function"]["name"] for tool in body.get("tools", [])]
        print(f"[model] tools offered={tools} -> {json.dumps(step)}", file=sys.stderr, flush=True)
        response = completion(step, body.get("model", "scripted"))
        if body.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for chunk in stream_chunks(response):
                self.wfile.write(f"data: {json.dumps(chunk)}\n\n".encode())
            self.wfile.write(b"data: [DONE]\n\n")
            return
        encoded = json.dumps(response).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def log_message(self, *_: Any) -> None:
        return


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
