"""Shared argument and JSON checks for every durability store and the record facade."""

from __future__ import annotations

import json
import math
import re
from typing import Any


_KIND = re.compile(r"^[a-z][a-z0-9_.-]{0,63}$")
MAX_KEY_LENGTH = 1024
MAX_LIMIT = 1000
MAX_VALUE_BYTES = 4 * 1024 * 1024


def require_kind(kind: Any) -> str:
    """Accept only short lowercase kinds so every backend can index them."""

    if not isinstance(kind, str) or not _KIND.fullmatch(kind):
        raise ValueError("durability kind must match [a-z][a-z0-9_.-]{0,63}")
    return kind


def require_key(key: Any, *, name: str = "key", allow_empty: bool = False) -> str:
    """Accept bounded text keys; NUL is rejected because SQL and Redis treat it differently."""

    if not isinstance(key, str) or (not key and not allow_empty):
        raise ValueError(f"durability {name} must be non-empty text")
    if len(key) > MAX_KEY_LENGTH or "\x00" in key:
        raise ValueError(f"durability {name} must be at most {MAX_KEY_LENGTH} characters without NUL")
    return key


def require_limit(limit: Any) -> int:
    """Keep every set-based operation bounded inside the datastore."""

    if type(limit) is not int or not 1 <= limit <= MAX_LIMIT:
        raise ValueError(f"durability limit must be an integer from 1 to {MAX_LIMIT}")
    return limit


def require_time(value: Any, name: str, *, optional: bool = False) -> float | None:
    """Accept finite epoch seconds; booleans are rejected as accidental flags."""

    if value is None and optional:
        return None
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value):
        raise ValueError(f"durability {name} must be finite epoch seconds")
    return float(value)


def require_positive(value: Any, name: str) -> float:
    """Leases must move forward; a zero lease would be claimable immediately."""

    seconds = require_time(value, name)
    if seconds is None or seconds <= 0:
        raise ValueError(f"durability {name} must be greater than zero")
    return seconds


def require_version(value: Any) -> int | None:
    """Versions start at one, so zero or negative values can never match."""

    if value is None:
        return None
    if type(value) is not int or value < 1:
        raise ValueError("durability expected_version must be a positive integer")
    return value


def require_list_options(kind: Any, prefix: Any, limit: Any, cursor: Any) -> None:
    """Validate one list call: kind, possibly empty prefix, bounded limit, optional cursor."""

    require_kind(kind)
    require_key(prefix, name="prefix", allow_empty=True)
    require_limit(limit)
    if cursor is not None:
        require_key(cursor, name="cursor")


def require_put_options(
    *,
    if_absent: Any,
    expected_version: Any,
    due_at: Any,
    expires_at: Any,
    lease_token: Any,
    lease_expires_at: Any,
) -> None:
    """Reject contradictory conditions and half-specified leases before any write."""

    if type(if_absent) is not bool:
        raise ValueError("durability if_absent must be a boolean")
    require_version(expected_version)
    if if_absent and expected_version is not None:
        raise ValueError("durability put accepts if_absent or expected_version, not both")
    require_time(due_at, "due_at", optional=True)
    require_time(expires_at, "expires_at", optional=True)
    require_time(lease_expires_at, "lease_expires_at", optional=True)
    if (lease_token is None) != (lease_expires_at is None):
        raise ValueError("durability lease_token and lease_expires_at are set together")
    if lease_token is not None:
        require_key(lease_token, name="lease_token")


def encode_json(value: Any) -> str:
    """Serialize strictly: no NaN, no non-JSON objects, bounded size."""

    try:
        text = json.dumps(value, ensure_ascii=False, allow_nan=False, separators=(",", ":"))
    except (TypeError, ValueError):
        # Exception text could echo payload content, so only the type crosses.
        raise TypeError("durability value must be JSON-serializable") from None
    if len(text.encode("utf-8")) > MAX_VALUE_BYTES:
        raise ValueError(f"durability value exceeds {MAX_VALUE_BYTES} bytes")
    return text


def decode_json(text: str) -> Any:
    """Restore a stored value; stores call this so callers never share mutable state."""

    return json.loads(text)


def prefix_upper_bound(prefix: str) -> str | None:
    """Return the smallest string greater than every key starting with prefix.

    Range scans on (kind, key) stay index-friendly without LIKE, whose wildcard
    escaping differs between SQLite and PostgreSQL.
    """

    for index in range(len(prefix) - 1, -1, -1):
        point = ord(prefix[index])
        if point < 0x10FFFF:
            # Surrogates cannot be encoded as UTF-8, so skip past that block.
            following = 0xE000 if 0xD7FF <= point < 0xE000 else point + 1
            return prefix[:index] + chr(following)
    return None
