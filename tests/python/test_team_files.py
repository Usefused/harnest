"""A File field takes any format, and the team's own tool reads what the model cannot."""

from __future__ import annotations

import base64
import importlib.util
from pathlib import Path
import re
import tempfile
import textwrap
from typing import Annotated, Any
import unittest

from fastapi.testclient import TestClient
from pydantic import BaseModel

from harnest.assets import AssetScope, MemoryAssetStore, Stored
from harnest.bundle import compile_artifact
from harnest.content import Audio, File
from harnest.context import activate_context, create_agent_context
from harnest.runtime import create_fastapi_app
from harnest.stored_media_view import view_tool_for

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]
_MP3 = b"ID3\x04\0\0\0\0\0\0 voice"
_FILES = {
    "text/csv": b"city,sales\nLeeds,7\n",
    "application/vnd.openxmlformats-officedocument.wordprocessingml.document": b"PK\x03\x04 word",
    "audio/mpeg": _MP3,
    "application/octet-stream": b"\x00\x01 custom",
}
_AGENT = """
from typing import Annotated
from pydantic import BaseModel
from harnest.agent import Agent
from harnest.assets import Stored
from harnest.content import Audio, File, Image
from _subagent_fixture import model

class Message(BaseModel):
    text: str
    file: %s

root_agent = Agent(name="reader", model=model("%s", "file_reader"), instruction="Read.", input_schema=Message)
"""
_TOOL = """
from harnest import context
from harnest.agent import tool
from _subagent_fixture import record

@tool
async def read_file(asset_id: str) -> str:
    '''Read a file that you cannot see.'''

    data = await context.assets.get(asset_id)
    record("read", data)
    return f"{len(data)} bytes"
"""


def _reader_step(user_texts: list[str], tool_result: str | None) -> tuple[str, Any]:
    """Give the newest file to the tool, then report what the tool said."""

    if tool_result is not None:
        return "text", f"The file has {tool_result}"
    found = re.findall(r"give it asset_id ([^\]\s]+)\]", " ".join(user_texts))
    return ("call", ("read_file", {"asset_id": found[-1]})) if found else ("text", " ".join(user_texts))


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class TeamFileTests(unittest.TestCase):
    """Send files that no provider accepts through the real server."""

    def client(self, framework: str, field: str = "Annotated[File, Stored()]") -> TestClient:
        """Serve an agent with one file field and a tool that reads files."""

        fixture.JOURNAL.clear()
        fixture._PLANS["file_reader"] = _reader_step
        self.addCleanup(fixture._PLANS.pop, "file_reader", None)
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name) / "source"
        files = {
            "agent.py": _AGENT % (field, framework),
            "instructions.md": "Read.\n",
            "agent-card.yaml": "name: Reader\ndescription: Reads\nversion: 0.1.0\n",
            "tools/read_file.py": _TOOL,
        }
        for name, text in files.items():
            (root / name).parent.mkdir(parents=True, exist_ok=True)
            (root / name).write_text(textwrap.dedent(text).lstrip(), encoding="utf-8")
        write_session_store(root)
        compile_artifact(root, Path(directory.name) / "bundle", framework=framework)
        client = TestClient(create_fastapi_app(Path(directory.name) / "bundle"))
        client.__enter__()
        self.addCleanup(client.__exit__, None, None, None)
        client.post("/sessions", json={"id": "s1"})
        return client

    def send(self, client: TestClient, file: Any) -> Any:
        return client.post(
            "/responses", json={"input": {"text": "Read this.", "file": file}, "sessionId": "s1"}
        )

    def inline(self, data: bytes, media_type: str, kind: str = "file") -> dict[str, str]:
        return {"type": kind, "mediaType": media_type, "data": base64.b64encode(data).decode()}

    def test_the_teams_tool_reads_any_file(self) -> None:
        for framework in FRAMEWORKS:
            client = self.client(framework)
            for media_type, data in _FILES.items():
                upload = client.post("/sessions/s1/assets", content=data, headers={"Content-Type": media_type})
                self.assertEqual(upload.status_code, 201, upload.text)
                self.assertEqual(upload.json()["mediaType"], media_type)
                for way, file in (("uploaded", upload.json()), ("inline", self.inline(data, media_type))):
                    with self.subTest(framework=framework, media_type=media_type, way=way):
                        reply = self.send(client, file)
                        self.assertEqual(reply.status_code, 200, reply.text)
                        self.assertIn(f"{len(data)} bytes", reply.json()["outputText"])
                        self.assertEqual(fixture.entries("read")[-1], data)

    def test_an_upload_works_without_stored(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                client = self.client(framework, "File")
                data = _FILES["text/csv"]
                upload = client.post("/sessions/s1/assets", content=data, headers={"Content-Type": "text/csv"})
                self.assertIn("19 bytes", self.send(client, upload.json()).json()["outputText"])

    def test_an_unsaved_file_explains_itself_to_the_developer(self) -> None:
        for framework in FRAMEWORKS:
            client = self.client(framework, "File")
            with self.subTest(framework=framework), self.assertLogs(
                "harnest.agent.stored_media", level="WARNING"
            ) as logs:
                reply = self.send(client, self.inline(_FILES["text/csv"], "text/csv"))
                self.assertEqual(reply.status_code, 200, reply.text)
                self.assertIn("its content is not available", reply.json()["outputText"])
            self.assertIn("Add Stored()", str(logs.records[0].__dict__))

    def test_fields_for_the_model_still_refuse_unknown_formats(self) -> None:
        client = self.client(FRAMEWORKS[0], "Image")
        for media_type in ("image/heic", "text/csv"):
            with self.subTest(media_type=media_type):
                reply = self.send(client, self.inline(b"unknown", media_type, "image"))
                self.assertEqual(reply.status_code, 400, reply.text)

    def test_a_download_never_runs_as_a_page(self) -> None:
        client = self.client(FRAMEWORKS[0])
        for media_type, data, expected in (
            ("text/html", b"<script>1</script>", "attachment"),
            ("image/svg+xml", b"<svg onload='1'/>", "attachment"),
            ("audio/mpeg", _MP3, None),
        ):
            with self.subTest(media_type=media_type):
                asset = client.post("/sessions/s1/assets", content=data, headers={"Content-Type": media_type}).json()
                reply = client.get(f"/sessions/s1/assets/{asset['assetId']}")
                self.assertEqual(reply.content, data)
                self.assertEqual(reply.headers.get("content-disposition"), expected)
                self.assertEqual(reply.headers["x-content-type-options"], "nosniff")


class ReopenedAudioTests(unittest.IsolatedAsyncioTestCase):
    """Opening a file again must give it back to whoever read it the first time."""

    async def test_the_field_decides_who_hears_audio_again(self) -> None:
        class Heard(BaseModel):
            sound: Annotated[Audio, Stored()] | None = None

        class Filed(BaseModel):
            sound: Annotated[File, Stored()]

        async def chunks():
            yield _MP3

        store, scope = MemoryAssetStore(), AssetScope("user", "session")
        record = await store.save(scope=scope, media_type="audio/mpeg", chunks=chunks())
        active = create_agent_context(
            framework="adk", agent_name="a", invocation_id="run", user_id="user", session_id="session",
            metadata={}, resources={}, asset_stores={"default": store},
        )
        for schema, kind in ((Heard, "audio"), (Filed, "file")):
            definition = type("Definition", (), {"input_schema": schema, "output_schema": None, "mcp": ()})
            with self.subTest(schema=schema.__name__), activate_context(active):
                found = await view_tool_for(definition, ())(asset_id=record.asset_id)
                self.assertEqual(found["file"]["type"], kind)


if __name__ == "__main__":
    unittest.main()
