"""Let a model look again at a stored file that it has already seen once."""

from __future__ import annotations

from collections.abc import Iterable
from typing import Any, NamedTuple, get_args

from ._agent_tool import tool
from .asset_policy import Stored
from .assets import AssetRecord, AssetScope
from .content import Audio, Video
from .stored_media import StoredMediaReference, stored_media_marker, stored_policies

VIEW_STORED_FILE = "view_stored_file"
_HEARD_KINDS = {"audio": Audio, "video": Video}
_NOT_FOUND = "There is no file with this assetId in this conversation, or it is no longer available."


def view_tool_for(definition: Any, tools: Iterable[Any]) -> Any | None:
    """Create the viewing tool for an agent that shows stored files once.

    Most agents store nothing and get no extra tool. An agent that only returns
    a structured answer keeps none as well, because a tool would change how the
    framework asks its model for that answer. Its model keeps seeing the files.
    """

    available = tuple(tools)
    if definition.output_schema is not None and not (available or definition.mcp):
        return None
    schemas = [
        definition.input_schema,
        *(getattr(item, "__harnest_output_schema__", None) for item in available),
    ]
    fields = [
        field
        for schema in schemas
        if schema is not None
        for field in stored_policies(schema)
        if field[1].show == "once"
    ]
    return _create_view_tool(fields) if fields else None


class FileView(NamedTuple):
    """What one message's files are to the model that is about to be called."""

    answered: bool = False
    can_reopen: bool = False
    own_output: bool = False

    def hides_stored(self, reference: StoredMediaReference) -> bool:
        """Show a ``Stored`` file again only if the model could not reopen it."""

        return self.answered and self.can_reopen and not reference.always

    def hides_upload(self) -> bool:
        """Treat an upload without ``Stored`` like a file inside the message.

        A picture that the model made itself stays, so it can be asked to change it.
        """

        return self.answered and not self.own_output

    def note(self, kind: str, asset_id: str) -> str:
        """Stand in for a file that the model saw in an earlier call."""

        if not self.can_reopen:
            return f"[Harnest {kind} content]"
        return (
            f"[A stored {kind} from earlier. To see it again, "
            f"call {VIEW_STORED_FILE} with asset_id {asset_id}]"
        )


def _create_view_tool(fields: Iterable[tuple[Any, Stored]]) -> Any:
    """Bind what the agent's own fields say about files and link lifetimes."""

    lifetimes: dict[str, float] = {}
    shown = {"image"}
    for annotation, policy in fields:
        # Audio in a File field belongs to a tool. In an Audio field the model
        # heard it, so opening it again must let the model hear it too.
        shown |= {kind for kind, media in _HEARD_KINDS.items() if _accepts(annotation, media)}
        lifetimes[policy.store] = max(policy.expires_in, lifetimes.get(policy.store, 0))

    @tool
    async def view_stored_file(asset_id: str) -> dict[str, Any]:
        """Look again at a stored image or file from this conversation.

        You see each stored file once. Afterwards only its assetId remains. Call
        this when you need to look at the file again to answer.

        Args:
            asset_id: The exact assetId of the file.
        """

        from . import context

        active = context.current()
        scope = AssetScope(active.user_id, active.session_id)
        if _is_plain_id(asset_id):
            for name, storage in active._asset_stores.items():
                record = await storage.stat(scope=scope, asset_id=asset_id)
                if record is not None:
                    return {"file": _marker(name, record, lifetimes.get(name), shown)}
        return {"status": "not_found", "message": _NOT_FOUND}

    return view_stored_file


def _accepts(annotation: Any, media: type) -> bool:
    """Look for a media type in a field, including inside ``X | None``."""

    return annotation is media or media in get_args(annotation)


def _is_plain_id(asset_id: str) -> bool:
    """Refuse paths, because the model chooses this value and a store may join it."""

    return (
        0 < len(asset_id) <= 512
        and asset_id.strip(".") != ""
        and not any(character in asset_id for character in "/\\\x00")
    )


def _marker(
    store: str, record: AssetRecord, expires_in: float | None, shown: set[str]
) -> dict[str, Any]:
    """Describe the file as a new reference, which the next model call resolves."""

    family = record.media_type.partition("/")[0]
    return {
        "type": family if family in shown else "file",
        "store": store,
        "assetId": record.asset_id,
        "mediaType": record.media_type,
        "sizeBytes": record.size_bytes,
        **stored_media_marker(Stored(store=store, expires_in=expires_in or Stored().expires_in)),
    }


__all__ = ["VIEW_STORED_FILE", "FileView", "view_tool_for"]
