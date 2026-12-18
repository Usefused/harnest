"""Count the pages of a PDF from its page tree, without a PDF library.

The result backs an authored limit, so this answers ``None`` instead of guessing
when a file is damaged, encrypted in a way that hides its structure, or built to
be expensive to read.
"""

from __future__ import annotations

import re
from typing import Any, NamedTuple
import zlib

_MAX_OBJECTS = 300_000
_MAX_TOKENS = 500_000
_MAX_INFLATED_BYTES = 64 * 1024 * 1024

_MARKER = re.compile(rb"(\d{1,10})\s+\d{1,5}\s+obj\b|\bstream\r?\n|\btrailer\b")
_TOKEN = re.compile(
    rb"%[^\r\n]*|<<|>>|\[|\]|\(|/[^\s()<>\[\]{}/%]*|<[0-9A-Fa-f\s]*>|[^\s()<>\[\]{}/%]+"
)
_STRING_PART = re.compile(rb"\\.|[()]", re.S)
_INTEGER = re.compile(rb"\d{1,10}")
_ESCAPE = re.compile(rb"#([0-9A-Fa-f]{2})")


class _Ref(NamedTuple):
    """Point to another object of the same file by its number."""

    number: int


class _Unreadable(Exception):
    """Stop without an answer; the reason is never shown to a caller."""


def pdf_page_count(data: bytes) -> int | None:
    """Return the number of pages, or ``None`` when it cannot be established."""

    try:
        return _Reader(data).page_count()
    except (_Unreadable, RecursionError, ValueError, zlib.error):
        return None


class _Reader:
    """Read single objects of one file within a fixed amount of work."""

    def __init__(self, data: bytes) -> None:
        """Locate every object, with later definitions replacing earlier ones."""

        self._objects: dict[int, tuple[bytes, int]] = {}
        self._root: Any = None
        self._tokens_left = _MAX_TOKENS
        self._bytes_left = _MAX_INFLATED_BYTES
        self._index(data)

    def page_count(self) -> int | None:
        """Compare the pages found with the number that the file states."""

        tree = self._dictionary(self._root).get(b"/Pages")
        pages = self._count_leaves(tree)
        # A file where the two disagree is damaged or misleading, and other
        # readers may see a different number of pages.
        stated = self._resolve(self._dictionary(tree).get(b"/Count"))
        return pages if stated == pages else None

    def _index(self, data: bytes) -> None:
        position = header = 0
        while (marker := _MARKER.search(data, position)) is not None:
            position = marker.end()
            if marker[1] is not None:
                self._add(int(marker[1]), data, position)
                header = position
            elif marker[0] == b"trailer":
                self._read_root(data, position)
            else:
                end = data.find(b"endstream", position)
                if end < 0:
                    raise _Unreadable
                self._read_stream(data, header, marker.start(), data[position:end])
                position = end

    def _add(self, number: int, data: bytes, position: int) -> None:
        self._objects[number] = (data, position)
        if len(self._objects) > _MAX_OBJECTS:
            raise _Unreadable

    def _read_root(self, data: bytes, position: int) -> None:
        """Remember the catalog that the newest trailer names."""

        trailer = self._parse(data, position)
        if isinstance(trailer, dict):
            self._root = trailer.get(b"/Root", self._root)

    def _read_stream(self, data: bytes, header: int, end: int, payload: bytes) -> None:
        """Use the two kinds of stream that describe the file itself."""

        description = data[header:end]
        if b"/XRef" in description:
            self._read_root(data, header)
        elif b"/ObjStm" in description:
            self._unpack_objects(self._parse(data, header), payload)

    def _unpack_objects(self, description: Any, payload: bytes) -> None:
        """Locate the objects that one compressed stream contains."""

        if not isinstance(description, dict) or description.get(b"/Filter") not in (
            b"/FlateDecode", [b"/FlateDecode"],
        ):
            raise _Unreadable
        first, count = description.get(b"/First"), description.get(b"/N")
        if not isinstance(first, int) or not isinstance(count, int):
            raise _Unreadable
        # A small file can unpack to an enormous one, so the total is bounded.
        content = zlib.decompressobj().decompress(payload, self._bytes_left + 1)
        self._bytes_left -= len(content)
        if self._bytes_left < 0:
            raise _Unreadable
        numbers = [int(item) for item in content[:first].split()[: 2 * count]]
        for number, offset in zip(numbers[::2], numbers[1::2]):
            self._add(number, content, first + offset)

    def _count_leaves(self, tree: Any) -> int:
        """Walk the page tree, which must reach every node exactly once."""

        pages = 0
        seen: set[int] = set()
        waiting = [tree]
        while waiting:
            item = waiting.pop()
            if not isinstance(item, _Ref) or item.number in seen:
                raise _Unreadable
            seen.add(item.number)
            node = self._dictionary(item)
            kind = self._resolve(node.get(b"/Type"))
            children = self._resolve(node.get(b"/Kids"))
            if kind == b"/Pages" and isinstance(children, list):
                waiting.extend(children)
            elif kind == b"/Page":
                pages += 1
            else:
                raise _Unreadable
        return pages

    def _dictionary(self, value: Any) -> dict[bytes, Any]:
        """Follow a reference that must lead to a dictionary."""

        resolved = self._resolve(value)
        if not isinstance(resolved, dict):
            raise _Unreadable
        return resolved

    def _resolve(self, value: Any) -> Any:
        """Follow at most a few references to the value behind them."""

        for _ in range(8):
            if not isinstance(value, _Ref):
                return value
            if value.number not in self._objects:
                raise _Unreadable
            value = self._parse(*self._objects[value.number])
        raise _Unreadable

    def _parse(self, data: bytes, position: int) -> Any:
        """Read one value: a dictionary, array, name, number, or reference."""

        levels: list[list[Any]] = [[]]
        while len(levels) > 1 or not levels[0]:
            token = _TOKEN.search(data, position)
            self._tokens_left -= 1
            if token is None or self._tokens_left < 0:
                raise _Unreadable
            position, text = token.end(), token[0]
            if text in (b"<<", b"["):
                levels.append([])
            elif text in (b">>", b"]"):
                _close(levels, text)
            elif text == b"(":
                position = _skip_string(data, position)
                levels[-1].append(None)
            elif not text.startswith(b"%"):
                _append_scalar(levels[-1], text)
        return levels[0][0]


def _append_scalar(level: list[Any], text: bytes) -> None:
    """Add one simple value, joining ``12 0 R`` into a reference."""

    if text == b"R" and len(level) >= 2 and isinstance(level[-2], int):
        number = level[-2]
        level[-2:] = [_Ref(number)]
    elif text.startswith(b"/") and b"#" in text:
        # An escaped name can hide a page from a plain comparison.
        level.append(_ESCAPE.sub(lambda item: bytes([int(item[1], 16)]), text))
    else:
        level.append(int(text) if _INTEGER.fullmatch(text) else text)


def _close(levels: list[list[Any]], bracket: bytes) -> None:
    """Move the container that a closing bracket completes into its parent."""

    items = levels.pop()
    if not levels:
        raise _Unreadable
    if bracket == b"]":
        levels[-1].append(items)
        return
    if len(items) % 2 or not all(isinstance(key, bytes) for key in items[::2]):
        raise _Unreadable
    levels[-1].append(dict(zip(items[::2], items[1::2])))


def _skip_string(data: bytes, position: int) -> int:
    """Find the end of a text string, which may contain brackets and names."""

    depth = 1
    for part in _STRING_PART.finditer(data, position):
        if part[0] == b"(":
            depth += 1
        elif part[0] == b")":
            depth -= 1
        if depth == 0:
            return part.end()
    raise _Unreadable


__all__ = ["pdf_page_count"]
