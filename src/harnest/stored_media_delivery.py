"""Choose how one stored file reaches the model: a link, its bytes, or a note."""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass

from .asset_inspection import INSPECTED_MEDIA_TYPES
from .assets import AssetRecord, AssetScope, AssetStorage, AssetURLStorage
from .logging import get_logger
from .stored_media import StoredMediaReference

# Bytes are sent again on every model call, so they stay within what the major
# providers accept in one request. A storage with signed links has no such limit.
MAX_DIRECT_IMAGE_BYTES = 3 * 1024 * 1024
MAX_DIRECT_FILE_BYTES = 20 * 1024 * 1024

_MODEL_KINDS = frozenset({"image", "audio", "video"})
_MODEL_FILE_TYPES = frozenset(
    {"application/pdf", "image/gif", "image/jpeg", "image/png", "image/webp"}
)

_LOGGER = get_logger("stored_media")


@dataclass(frozen=True, slots=True, repr=False)
class StoredMediaDelivery:
    """What one model call receives; exactly one of the three values is set."""

    media_type: str = ""
    url: str | None = None
    data: bytes | None = None
    note: str | None = None

    def __repr__(self) -> str:
        """Keep links and file content out of debug output."""

        return f"StoredMediaDelivery(media_type={self.media_type!r})"


async def deliver_stored_media(
    reference: StoredMediaReference,
    stores: Mapping[str, AssetStorage],
    scope: AssetScope,
) -> StoredMediaDelivery:
    """Resolve one reference immediately before a model call.

    History keeps only the reference, so a file that has since expired becomes
    a note. Raising here would fail every later message of the conversation.
    """

    storage = stores.get(reference.store)
    if storage is None:
        raise RuntimeError("declared asset storage is unavailable")
    record = await storage.stat(scope=scope, asset_id=reference.asset_id)
    if record is None:
        _LOGGER.warning("stored_media.missing", kind=reference.kind)
        return StoredMediaDelivery(
            note=f"[A stored {reference.kind} was here, but it is no longer available.]"
        )
    if not model_can_read(reference.kind, record.media_type):
        return StoredMediaDelivery(note=_tool_note(record))
    if isinstance(storage, AssetURLStorage):
        return await _signed_link(reference, storage, scope, record)
    limit = _direct_limit(record.media_type)
    if record.size_bytes > limit:
        _LOGGER.warning(
            "stored_media.too_large",
            media_type=record.media_type,
            size_bytes=record.size_bytes,
            max_bytes=limit,
        )
        return StoredMediaDelivery(note=_too_large_note(reference.kind, record))
    data = await read_asset_bytes(storage, scope, record)
    return StoredMediaDelivery(record.media_type, data=data)


def model_can_read(kind: str, media_type: str) -> bool:
    """Decide by the authored field who reads a file: the model or a tool.

    ``Image``, ``Audio``, and ``Video`` are promises that the model gets the
    content. A ``File`` can be anything, and providers fail the whole request
    for a format that they do not know.
    """

    if kind in _MODEL_KINDS:
        return True
    readable = INSPECTED_MEDIA_TYPES if kind == "asset" else _MODEL_FILE_TYPES
    return media_type in readable


async def tool_only_note(
    kind: str, asset_id: str, storage: AssetStorage | None, scope: AssetScope
) -> str | None:
    """Return the standing note of a file that the model was never shown."""

    if kind in _MODEL_KINDS or storage is None:
        return None
    record = await storage.stat(scope=scope, asset_id=asset_id)
    if record is None or model_can_read(kind, record.media_type):
        return None
    return _tool_note(record)


def unsaved_file_note(media_type: str, size_bytes: int) -> str:
    """Describe a file that no one can read, and tell the developer why."""

    _LOGGER.warning(
        "stored_media.unreadable",
        media_type=media_type,
        hint="The model cannot read this file, and it is not saved. "
        "Add Stored() to the File field, so that a tool can read it.",
    )
    return f"[A file was sent ({media_type}, {_size(size_bytes)}), but its content is not available.]"


def _tool_note(record: AssetRecord) -> str:
    """Name the file by the ID that an authored tool needs to open it."""

    return (
        f"[A file is here ({record.media_type}, {_size(record.size_bytes)}). You cannot see its "
        f"content. If one of your tools reads files, give it asset_id {record.asset_id}]"
    )


def _size(size_bytes: int) -> str:
    """Write a size the way people do."""

    if size_bytes < 1024:
        return f"{size_bytes} bytes"
    if size_bytes < 1024 * 1024:
        return f"{round(size_bytes / 1024)} KB"
    return f"{size_bytes / (1024 * 1024):.1f} MB"


async def read_asset_bytes(
    storage: AssetStorage, scope: AssetScope, record: AssetRecord
) -> bytes:
    """Read a whole asset while holding the storage to its recorded size."""

    data = bytearray()
    async for chunk in storage.open(scope=scope, asset_id=record.asset_id):
        data.extend(chunk)
        if len(data) > record.size_bytes:
            break
    if len(data) != record.size_bytes:
        raise RuntimeError("content asset changed while reading")
    return bytes(data)


async def _signed_link(
    reference: StoredMediaReference,
    storage: AssetURLStorage,
    scope: AssetScope,
    record: AssetRecord,
) -> StoredMediaDelivery:
    """Create one fresh link and refuse any that is not encrypted."""

    url = await storage.signed_url(
        scope=scope, asset_id=reference.asset_id, expires_in=reference.expires_in
    )
    if not isinstance(url, str) or not url.startswith("https://"):
        raise RuntimeError("declared asset storage returned an invalid model URL")
    return StoredMediaDelivery(record.media_type, url=url)


def _direct_limit(media_type: str) -> int:
    """Return the largest size that is sent to the model as bytes."""

    if media_type.startswith("image/"):
        return MAX_DIRECT_IMAGE_BYTES
    return MAX_DIRECT_FILE_BYTES


def _too_large_note(kind: str, record: AssetRecord) -> str:
    """Tell the model that a file exists without pretending it can be seen."""

    return (
        f"[A stored {kind} is here ({record.media_type}, {_size(record.size_bytes)}), "
        "but it is too large to show to you.]"
    )


__all__ = [
    "MAX_DIRECT_FILE_BYTES",
    "MAX_DIRECT_IMAGE_BYTES",
    "StoredMediaDelivery",
    "deliver_stored_media",
    "model_can_read",
    "read_asset_bytes",
    "tool_only_note",
    "unsaved_file_note",
]
