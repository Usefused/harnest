"""Optional session-scoped binary asset upload, stat, range streaming, and delete routes."""

from __future__ import annotations

from collections.abc import AsyncIterator
from typing import Any, Mapping

from fastapi import HTTPException
from fastapi.responses import StreamingResponse
from starlette.requests import Request
from starlette.responses import Response

from ..assets import (
    DEFAULT_MAX_ASSET_BYTES,
    AssetQuotaError,
    AssetRecord,
    AssetScope,
    AssetStore,
)
from .context import HttpContext, read_request_body


def _asset_record_payload(record: AssetRecord) -> dict[str, Any]:
    """Render only reference and trusted metadata after a successful upload."""

    metadata = record.metadata
    value: dict[str, Any] = {
        "assetId": record.asset_id,
        "mediaType": record.media_type,
        "sizeBytes": record.size_bytes,
    }
    if metadata is not None:
        for public, internal in (
            ("width", "width"),
            ("height", "height"),
            ("durationSeconds", "duration_seconds"),
            ("pageCount", "page_count"),
            ("frameCount", "frame_count"),
            ("channels", "channel_count"),
            ("sampleRateHz", "sample_rate_hz"),
        ):
            item = getattr(metadata, internal, None)
            if item is not None:
                value[public] = item
    return value


def _single_byte_range(value: str) -> bool:
    """Reject range units and multipart forms the endpoint does not support."""

    return value.startswith("bytes=") and "," not in value


def _parse_byte_range(value: str | None, size: int) -> tuple[int, int] | None:
    """Parse one bounded inclusive byte range or reject ambiguous forms."""

    if value is None:
        return None
    if not _single_byte_range(value):
        raise ValueError("invalid asset range")
    start_text, separator, end_text = value[6:].partition("-")
    if (
        not separator
        or not start_text.isdigit()
        or (end_text and not end_text.isdigit())
    ):
        raise ValueError("invalid asset range")
    start = int(start_text)
    end = size - 1 if not end_text else int(end_text)
    if start >= size or end < start:
        raise ValueError("invalid asset range")
    return start, min(end, size - 1)


async def _asset_stream(
    store: AssetStore,
    scope: AssetScope,
    asset_id: str,
    *,
    start: int,
    end: int,
) -> AsyncIterator[bytes]:
    """Yield only the selected range without exposing identifiers on failure."""

    offset = 0
    async for chunk in store.open(scope=scope, asset_id=asset_id):
        chunk_end = offset + len(chunk) - 1
        if chunk_end >= start and offset <= end:
            local_start = max(0, start - offset)
            local_end = min(len(chunk), end - offset + 1)
            yield chunk[local_start:local_end]
        offset += len(chunk)
        if offset > end:
            return


def _download_headers(
    record: AssetRecord,
    selected: tuple[int, int] | None,
    start: int,
    end: int,
) -> dict[str, str]:
    """Build safe download headers, forcing attachment for uninspected media types."""

    from ..asset_inspection import INSPECTED_MEDIA_TYPES

    headers = {
        "Content-Length": str(end - start + 1),
        "Accept-Ranges": "bytes",
        "Cache-Control": "private, no-store",
        "X-Content-Type-Options": "nosniff",
    }
    if selected is not None:
        headers["Content-Range"] = f"bytes {start}-{end}/{record.size_bytes}"
    if record.media_type not in INSPECTED_MEDIA_TYPES:
        # The uploader chose this type. Shown in place, HTML or SVG would run
        # scripts with the access of the signed-in user.
        headers["Content-Disposition"] = "attachment"
    return headers


class AssetsRoutes:
    """Mount session-scoped asset upload, stat, byte-range streaming, and delete routes."""

    name = "assets"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount asset routes only when asset storage endpoints are enabled."""

        return ctx.assets_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise asset collection and item URLs on /agent."""

        del ctx
        return {
            "assets": "/sessions/{sessionId}/assets",
            "asset": "/sessions/{sessionId}/assets/{assetId}",
        }

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register authenticated session-scoped asset CRUD and streaming routes."""

        @router.post("/sessions/{session_id}/assets", status_code=201)
        async def upload_asset(session_id: str, request: Request) -> dict[str, Any]:
            """Inspect and atomically store one authenticated session asset."""

            from ..asset_inspection import inspect_asset

            scope = await ctx.asset_scope(session_id, request)
            media_type = (
                request.headers.get("content-type", "").partition(";")[0].strip()
            )
            if not media_type:
                raise HTTPException(
                    status_code=415, detail="Asset Content-Type is required"
                )
            body = await read_request_body(request, DEFAULT_MAX_ASSET_BYTES)
            try:
                inspected_metadata, inspected_type = inspect_asset(body, media_type)

                async def chunks() -> AsyncIterator[bytes]:
                    """Yield the inspected body once to the streaming store API."""

                    yield body

                record = await ctx.assets.save(
                    scope=scope,
                    media_type=inspected_type,
                    chunks=chunks(),
                    metadata=inspected_metadata,
                )
            except AssetQuotaError as exc:
                raise HTTPException(status_code=413, detail=str(exc)) from exc
            except ValueError as exc:
                raise HTTPException(status_code=415, detail=str(exc)) from exc
            return _asset_record_payload(record)

        @router.head("/sessions/{session_id}/assets/{asset_id}")
        async def stat_asset(
            session_id: str, asset_id: str, request: Request
        ) -> Response:
            """Return trusted asset metadata without reading its content."""

            scope = await ctx.asset_scope(session_id, request)
            record = await ctx.assets.stat(scope=scope, asset_id=asset_id)
            if record is None:
                raise HTTPException(status_code=404, detail="Asset not found")
            return Response(
                status_code=200,
                media_type=record.media_type,
                headers={
                    "Content-Length": str(record.size_bytes),
                    "Accept-Ranges": "bytes",
                    "Cache-Control": "private, no-store",
                    "X-Content-Type-Options": "nosniff",
                },
            )

        @router.get("/sessions/{session_id}/assets/{asset_id}")
        async def download_asset(
            session_id: str, asset_id: str, request: Request
        ) -> Any:
            """Stream one authenticated asset with single-range support."""

            scope = await ctx.asset_scope(session_id, request)
            record = await ctx.assets.stat(scope=scope, asset_id=asset_id)
            if record is None:
                raise HTTPException(status_code=404, detail="Asset not found")
            try:
                selected = _parse_byte_range(
                    request.headers.get("range"), record.size_bytes
                )
            except ValueError as exc:
                raise HTTPException(
                    status_code=416,
                    detail="Invalid asset range",
                    headers={"Content-Range": f"bytes */{record.size_bytes}"},
                ) from exc
            start, end = selected or (0, record.size_bytes - 1)
            headers = _download_headers(record, selected, start, end)
            return StreamingResponse(
                _asset_stream(ctx.assets, scope, asset_id, start=start, end=end),
                status_code=206 if selected is not None else 200,
                media_type=record.media_type,
                headers=headers,
            )

        @router.delete("/sessions/{session_id}/assets/{asset_id}", status_code=204)
        async def delete_asset(
            session_id: str, asset_id: str, request: Request
        ) -> Response:
            """Delete one owned asset without revealing cross-scope existence."""

            scope = await ctx.asset_scope(session_id, request)
            if not await ctx.assets.delete(scope=scope, asset_id=asset_id):
                raise HTTPException(status_code=404, detail="Asset not found")
            return Response(status_code=204)
