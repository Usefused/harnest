"""What the model receives for a stored file, with and without signed links."""

from __future__ import annotations

import base64
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import textwrap
from types import ModuleType, SimpleNamespace
from typing import Annotated, Any
import unittest
from unittest import mock

from fastapi.testclient import TestClient
from pydantic import BaseModel

from harnest import stored_media_delivery
from harnest.assets import AssetScope, MemoryAssetStore, Stored
from harnest.bundle import compile_artifact
from harnest.content import Image
from harnest.context import activate_context, create_agent_context
from harnest.runtime import create_fastapi_app
from harnest.stored_media import StoredMediaReference
from harnest.stored_media_delivery import deliver_stored_media
from harnest.stored_media_view import FileView, view_tool_for

try:
    from langchain_litellm.chat_models.litellm import _convert_message_to_dict
except ImportError:  # pragma: no cover - optional backend dependency
    _convert_message_to_dict = None

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]
_PNG = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk"
    "YAAAAAYAAjCB0C8AAAAASUVORK5CYII="
)
_PNG64 = base64.b64encode(_PNG).decode("ascii")
_TOOL = f"""
from typing import Annotated
from pydantic import BaseModel
from harnest.agent import tool
from harnest.assets import Stored
from harnest.content import Image

class Chart(BaseModel):
    image: Annotated[Image, Stored(store="default")]

@tool(output_schema=Chart)
async def draw(topic: str) -> Chart:
    '''Draw a chart.'''

    return Chart(image=Image(media_type="image/png", data="{_PNG64}"))
"""
_STORED = 'Annotated[Image, Stored(store="default")]'
_ALWAYS = 'Annotated[Image, Stored(show="always")]'
_AGENT = """
from typing import Annotated
from pydantic import BaseModel
from harnest.agent import Agent
from harnest.assets import Stored
from harnest.content import Image
from _delivery_stores import MODELS

class Question(BaseModel):
    text: str
    image: %s

root_agent = Agent(name="artist", model=MODELS[-1], instruction="Draw."%s)
"""
_STORE = """
from harnest import lifecycle
from _delivery_stores import STORES

@lifecycle.storage.assets("default")
def files():
    return STORES[-1]
"""


class LinkStore(MemoryAssetStore):
    """A storage that, like S3, can hand out links."""

    async def signed_url(self, *, scope: AssetScope, asset_id: str, expires_in: float) -> str:
        return "https://files.example/chart"


def _seen_by_adk(request: Any) -> list[Any]:
    """List the media and notes in one ADK model request."""

    seen: list[Any] = []
    for content in request.contents or ():
        for part in content.parts or ():
            if part.inline_data:
                seen.append(part.inline_data.data)
            elif part.file_data:
                seen.append(part.file_data.file_uri)
            elif part.text and part.text.startswith("["):
                seen.append(part.text)
    return seen


def _seen_by_langgraph(messages: Any) -> list[Any]:
    """List the media and notes in one LangGraph model request."""

    for message in messages:
        _require_provider_blocks(message)
    blocks = [
        block for message in messages if isinstance(message.content, list)
        for block in message.content
    ]
    seen = [_seen_block(block) for block in blocks]
    return [item for item in seen if item is not None]


def _seen_block(block: dict[str, Any]) -> Any:
    """Return the file, link, or note of one block."""

    if "base64" in block:
        return base64.b64decode(block["base64"])
    text = str(block.get("text", ""))
    return block.get("url") or (text if text.startswith("[A stored") else None)


def _require_provider_blocks(message: Any) -> None:
    """Reject a block that the provider adapter cannot read, as a real call would."""

    if _convert_message_to_dict is None:
        return
    for block in _convert_message_to_dict(message)["content"] or ():
        if not isinstance(block, str) and block["type"] not in {"text", "image_url"}:
            raise AssertionError(block)


def _model(framework: str, calls: list[list[Any]], drawings: int = 1, view: bool = False) -> Any:
    """Wrap the scripted lead model so every request is recorded first."""

    model = fixture.model(framework, "lead")
    drawn = [("draw", {"topic": str(index)}) for index in range(drawings)]

    def plan(_texts: list[str], result: str | None) -> tuple[str, Any]:
        if view and len(calls) == 2:
            note = next(item for item in calls[1] if isinstance(item, str))
            return "call", ("view_stored_file", {"asset_id": note.rstrip("]").rpartition(" ")[2]})
        return ("text", "done") if result is not None else ("call", drawn)

    fixture._PLANS["lead_media"] = plan
    if framework == "adk":
        class Recording(type(model)):  # type: ignore[misc]
            async def generate_content_async(self, llm_request: Any, stream: bool = False):
                calls.append(_seen_by_adk(llm_request))
                for content in llm_request.contents:
                    # The scripted plan would take a note for a new question.
                    content.parts = [part for part in content.parts if not (part.text or "").startswith("[")]
                async for item in super().generate_content_async(llm_request, stream):
                    yield item

        return Recording(model="lead_media")

    class RecordingGraph(type(model)):  # type: ignore[misc]
        def _generate(self, messages: Any, stop: Any = None, run_manager: Any = None, **kwargs: Any):
            calls.append(_seen_by_langgraph(messages))
            return super()._generate(messages, stop, run_manager, **kwargs)

    return RecordingGraph(plan="lead_media")


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class StoredMediaConversationTests(unittest.TestCase):
    """Follow one stored picture through a conversation on the real server."""

    def client(
        self, framework: str, store: MemoryAssetStore, *, sent: str = "", returned: str = _STORED, drawings: int = 1, view: bool = False, named: str = "default"
    ) -> tuple[TestClient, list[list[Any]]]:
        """Serve an agent that receives and returns one picture of the given types."""

        calls: list[list[Any]] = []
        module: Any = ModuleType("_delivery_stores")
        module.STORES, module.MODELS = [store], [_model(framework, calls, drawings, view)]
        sys.modules[module.__name__] = module
        self.addCleanup(sys.modules.pop, module.__name__, None)
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name) / "source"
        files = {
            "agent.py": _AGENT % (sent or "Image", ", input_schema=Question" if sent else ""),
            "instructions.md": "Draw.\n",
            "agent-card.yaml": "name: Artist\ndescription: Draws\nversion: 0.1.0\n",
            "tools/draw.py": _TOOL.replace(_STORED, returned),
            "lifecycle/assets.py": _STORE.replace("default", named),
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
        calls.clear()
        return client, calls

    def ask(self, client: TestClient, value: Any = "draw") -> None:
        """Send one message and require a completed answer."""

        reply = client.post("/responses", json={"input": value, "sessionId": "s1"})
        self.assertEqual(reply.status_code, 200, reply.text)
        self.assertEqual(reply.json()["status"], "completed", reply.text)

    def test_a_store_without_links_sends_the_file_and_history_keeps_a_reference(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                client, calls = self.client(framework, MemoryAssetStore())
                self.ask(client)
                self.assertEqual(calls, [[], [_PNG]])
                self.ask(client)
                # The next message pays only for the new picture.
                self.assertEqual(calls[2:], [[], [_PNG]])
                messages = client.get("/sessions/s1/messages").text
                self.assertNotIn(_PNG64[:40], messages)
                self.assertNotIn("harnestStored", messages)

    def test_a_picture_reaches_the_model_once_whoever_sent_it(self) -> None:
        question = {"text": "draw", "image": {"type": "image", "mediaType": "image/png", "data": _PNG64}}
        for framework in FRAMEWORKS:
            for kind in ("Image", _STORED):
                with self.subTest(framework=framework, sent=kind):
                    client, calls = self.client(framework, MemoryAssetStore(), sent=kind, returned="Image")
                    self.ask(client, question)
                    first, second = ([item for item in call if item == _PNG] for call in calls)
                    self.assertEqual([first, second], [[_PNG], [_PNG]])
                    messages = client.get("/sessions/s1/messages").text
                    self.assertNotIn(_PNG64[:40], messages)

    def test_pictures_of_two_tools_called_together_all_arrive(self) -> None:
        for framework in FRAMEWORKS:
            for kind in ("Image", _STORED):
                with self.subTest(framework=framework, returned=kind):
                    client, calls = self.client(framework, MemoryAssetStore(), returned=kind, drawings=2)
                    self.ask(client)
                    self.assertEqual([item for item in calls[1] if item == _PNG], [_PNG, _PNG])

    def test_a_store_with_links_still_sends_the_link(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                client, calls = self.client(framework, LinkStore())
                self.ask(client)
                self.assertEqual(calls, [[], ["https://files.example/chart"]])

    def test_a_large_file_becomes_a_note(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                store = MemoryAssetStore()
                client, calls = self.client(framework, store)
                with mock.patch.object(stored_media_delivery, "MAX_DIRECT_IMAGE_BYTES", 10):
                    self.ask(client)
                self.assertIn("too large to show", calls[1][0])

    def test_an_uploaded_picture_reaches_the_model(self) -> None:
        for framework in FRAMEWORKS:
            for kind in ("Image", _STORED):
                with self.subTest(framework=framework, sent=kind):
                    client, calls = self.client(framework, MemoryAssetStore(), sent=kind, returned="Image")
                    upload = client.post(
                        "/sessions/s1/assets", content=_PNG, headers={"Content-Type": "image/png"}
                    )
                    self.assertEqual(upload.status_code, 201, upload.text)
                    # A client can pass the answer to its upload on unchanged.
                    self.ask(client, {"text": "draw", "image": upload.json()})
                    self.assertEqual(calls[0], [_PNG])
                    # As with a picture inside the message, later calls do not
                    # pay for it again.
                    self.ask(client, {"text": "draw", "image": upload.json()})
                    self.assertEqual([item for item in calls[2] if item == _PNG], [_PNG])

    def test_a_named_store_and_its_links_still_work_on_the_next_message(self) -> None:
        question = {"text": "draw", "image": {"type": "image", "mediaType": "image/png", "data": _PNG64}}
        kept = 'Annotated[Image, Stored(store="media"%s)]'
        link = "https://files.example/chart"
        for framework in FRAMEWORKS:
            for show, again in (("", []), (', show="always"', [link])):
                with self.subTest(framework=framework, show=show):
                    client, calls = self.client(framework, LinkStore(), sent=kept % show, returned="Image", named="media")
                    self.ask(client, question)
                    self.ask(client, question)
                    self.assertEqual([item for item in calls[2] if item == link], [*again, link])
                    messages = client.get("/sessions/s1/messages").text
                    self.assertNotIn("harnestStored", messages)

    def test_show_always_sends_the_file_again_until_it_expires(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                store = MemoryAssetStore()
                client, calls = self.client(framework, store, returned=_ALWAYS)
                self.ask(client)
                self.ask(client)
                self.assertEqual(calls[2:], [[_PNG], [_PNG, _PNG]])
                store._assets.clear()
                self.ask(client)
                self.assertIn("no longer available", calls[4][0])

    def test_the_model_opens_an_earlier_picture_again(self) -> None:
        question = {"text": "draw", "image": {"type": "image", "mediaType": "image/png", "data": _PNG64}}
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                client, calls = self.client(framework, MemoryAssetStore(), sent=_STORED, view=True)
                self.ask(client, question)
                # It sees the picture, asks for it again by the assetId in the
                # note, and then has it in front of it once more.
                self.assertEqual(calls[0], [_PNG])
                notes = [item for item in calls[1] if isinstance(item, str)]
                self.assertIn("view_stored_file", notes[0])
                self.assertEqual([item for item in calls[2] if item == _PNG], [_PNG])
                self.assertNotIn("harnestStored", client.get("/sessions/s1/messages").text)


class DeliveryTests(unittest.IsolatedAsyncioTestCase):
    """Check the choice between link, bytes, and note on its own."""

    async def save(self, store: MemoryAssetStore, media_type: str, data: bytes) -> StoredMediaReference:
        """Store one file and return the reference that history would keep."""

        async def chunks():
            yield data

        record = await store.save(scope=self.scope, media_type=media_type, chunks=chunks())
        return StoredMediaReference("file", "media", record.asset_id, 60)

    async def asyncSetUp(self) -> None:
        self.scope = AssetScope("user", "session")

    async def test_images_and_other_files_have_their_own_limit(self) -> None:
        store = MemoryAssetStore()
        data = b"x" * (stored_media_delivery.MAX_DIRECT_IMAGE_BYTES + 1)
        image = await deliver_stored_media(
            await self.save(store, "image/png", data), {"media": store}, self.scope
        )
        document = await deliver_stored_media(
            await self.save(store, "application/pdf", data), {"media": store}, self.scope
        )
        self.assertIn("image/png, 3.0 MB", image.note or "")
        self.assertIsNone(image.data)
        self.assertEqual(document.data, data)
        self.assertNotIn("xxx", repr(document))

    async def test_another_user_never_receives_the_file(self) -> None:
        store = MemoryAssetStore()
        reference = await self.save(store, "image/png", _PNG)
        for scope in (AssetScope("other", "session"), AssetScope("user", "other")):
            result = await deliver_stored_media(reference, {"media": store}, scope)
            self.assertIsNone(result.data)
            self.assertNotIn(reference.asset_id, json.dumps(result.note))

    async def test_wrong_setup_still_fails(self) -> None:
        class Insecure(MemoryAssetStore):
            async def signed_url(self, **_: Any) -> str:
                return "http://files.example/chart"

        store = Insecure()
        reference = await self.save(store, "image/png", _PNG)
        with self.assertRaisesRegex(RuntimeError, "invalid model URL"):
            await deliver_stored_media(reference, {"media": store}, self.scope)
        with self.assertRaisesRegex(RuntimeError, "storage is unavailable"):
            await deliver_stored_media(reference, {}, self.scope)

    async def test_a_file_that_changes_size_is_refused(self) -> None:
        class Broken(MemoryAssetStore):
            async def open(self, **_: Any):
                yield b"short"

        store = Broken()
        reference = await self.save(store, "image/png", _PNG)
        with self.assertRaisesRegex(RuntimeError, "changed while reading"):
            await deliver_stored_media(reference, {"media": store}, self.scope)


class ViewToolTests(unittest.IsolatedAsyncioTestCase):
    """Add the viewing tool only where it helps, and keep it inside one conversation."""

    def definition(self, **values: Any) -> SimpleNamespace:
        return SimpleNamespace(**{"input_schema": None, "output_schema": None, "mcp": (), **values})

    def test_only_agents_with_stored_fields_get_the_tool(self) -> None:
        class Plain(BaseModel):
            image: Image

        class Kept(BaseModel):
            images: list[Annotated[Image, Stored()]]

        class Always(BaseModel):
            image: Annotated[Image, Stored(show="always")]

        for schema, expected in ((None, False), (Plain, False), (Always, False), (Kept, True)):
            with self.subTest(schema=schema):
                found = view_tool_for(self.definition(input_schema=schema), ())
                self.assertEqual(found is not None, expected)
        structured = self.definition(input_schema=Kept, output_schema=Plain)
        self.assertIsNone(view_tool_for(structured, ()))

    def test_a_picture_that_the_model_made_stays_in_view(self) -> None:
        self.assertTrue(FileView(answered=True).hides_upload())
        self.assertFalse(FileView(answered=True, own_output=True).hides_upload())

    def test_show_accepts_two_values(self) -> None:
        with self.assertRaisesRegex(ValueError, '"once" or "always"'):
            Stored(show="never")  # type: ignore[arg-type]

    async def test_the_tool_opens_only_files_of_this_conversation(self) -> None:
        class Kept(BaseModel):
            image: Annotated[Image, Stored(store="media", expires_in=300)]

        async def chunks():
            yield _PNG

        store, scope = MemoryAssetStore(), AssetScope("user", "session")
        own = await store.save(scope=scope, media_type="image/png", chunks=chunks())
        other = await store.save(scope=AssetScope("other", "session"), media_type="image/png", chunks=chunks())
        view = view_tool_for(self.definition(input_schema=Kept), ())
        active = create_agent_context(
            framework="adk", agent_name="a", invocation_id="run", user_id="user", session_id="session",
            metadata={}, resources={}, asset_stores={"media": store},
        )
        with activate_context(active):
            found = await view(asset_id=own.asset_id)
            self.assertEqual(found["file"]["harnestStored"], {"expiresIn": 300})
            for wrong in (other.asset_id, "missing", "", "..", "../other/" + own.asset_id):
                with self.subTest(asset_id=wrong):
                    self.assertEqual((await view(asset_id=wrong))["status"], "not_found")


if __name__ == "__main__":
    unittest.main()
