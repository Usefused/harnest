"""Redis durability store for deployments that already run Redis with persistence."""

from __future__ import annotations

from collections.abc import Callable, Mapping, Sequence
import hashlib
import secrets
import time
from typing import Any

from ._durability_types import Page, Record
from ._durability_validation import (
    decode_json,
    encode_json,
    prefix_upper_bound,
    require_key,
    require_kind,
    require_limit,
    require_list_options,
    require_positive,
    require_put_options,
    require_time,
    require_version,
)
from . import durability_store_redis_scripts as scripts


_SCHEMA_VERSION = "1"


from ._claim_controls import ControlledClaims


class RedisDurabilityStore(ControlledClaims):
    """Implement both durability tiers with Redis hashes, sorted sets and Lua.

    Durability depends on the Redis deployment: enable AOF persistence and
    replication for production. All keys for one ``prefix`` share a Redis
    Cluster hash slot so every Lua script stays atomic, which also means one
    store is not sharded across a cluster.
    """

    def __init__(
        self,
        url: str,
        *,
        prefix: str = "harnest",
        client_options: Mapping[str, Any] | None = None,
        clock: Callable[[], float] = time.time,
        _client: Any = None,
    ) -> None:
        """Keep connection settings without importing redis-py until ``start``."""

        require_key(prefix, name="prefix")
        self._url = url
        prefix = prefix.rstrip(":")
        slot = hashlib.sha256(prefix.encode("utf-8")).hexdigest()[:16]
        self._base = f"{prefix}:{{{slot}}}:durability"
        self._client_options = dict(client_options or {})
        self._clock = clock
        self._client = _client
        self._owns_client = _client is None

    async def start(self) -> None:
        """Open the client and claim or verify the schema marker."""

        if self._client is None:
            # Imported here so harnest.durability never needs the redis extra.
            from .store_redis import _create_client

            self._client = _create_client(self._url, self._client_options)
        marker = self._base + ":schema"
        await self._client.set(marker, _SCHEMA_VERSION, nx=True)
        version = _text(await self._client.get(marker))
        if version != _SCHEMA_VERSION:
            raise RuntimeError(f"unsupported Harnest Redis durability schema {version!r}")

    async def close(self) -> None:
        """Close only a client this instance created."""

        client, self._client = self._client, None
        if client is not None and self._owns_client:
            await client.aclose()

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Read one record hash and apply retention with this store's clock."""

        require_kind(kind)
        require_key(key)
        fields = await self._require_client().hgetall(self._record_key(kind, key))
        record = _record(kind, _pairs(fields))
        return record if record is not None and _alive(record, self._clock()) else None

    async def _read_records(self, kind: str, keys: list[str]) -> list[Record]:
        """Pipeline checkpoint hash reads in one round trip."""

        async with self._require_client().pipeline(transaction=False) as pipeline:
            for key in keys:
                pipeline.hgetall(self._record_key(kind, key))
            rows = await pipeline.execute()
        now = self._clock()
        records = (_record(kind, _pairs(fields)) for fields in rows)
        return [row for row in records if row is not None and _alive(row, now)]

    async def put_record(
        self,
        kind: str,
        key: str,
        value: Any,
        *,
        if_absent: bool = False,
        expected_version: int | None = None,
        due_at: float | None = None,
        expires_at: float | None = None,
        lease_token: str | None = None,
        lease_expires_at: float | None = None,
    ) -> Record | None:
        """Write the whole record and its indexes in one script."""

        require_kind(kind)
        require_key(key)
        require_put_options(
            if_absent=if_absent, expected_version=expected_version, due_at=due_at,
            expires_at=expires_at, lease_token=lease_token, lease_expires_at=lease_expires_at,
        )
        text = encode_json(value)
        version = await self._eval(
            scripts.PUT, self._record_keys(kind, key),
            (kind, key, text, "1" if if_absent else "0", _arg(expected_version), _arg(due_at),
             _arg(expires_at), _arg(lease_token), _arg(lease_expires_at), repr(self._clock()),
             _digest(key)),
        )
        if version is None:
            return None
        return Record(
            kind, key, decode_json(text), int(version), due_at=due_at, lease_token=lease_token,
            lease_expires_at=lease_expires_at, expires_at=expires_at,
        )

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete the live record and drop it from every index."""

        require_kind(kind)
        require_key(key)
        require_version(expected_version)
        removed = await self._eval(
            scripts.DELETE, self._record_keys(kind, key),
            (kind, key, _arg(expected_version), repr(self._clock()), _digest(key)),
        )
        return int(removed) == 1

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """Scan the lexicographic key index inside Redis, skipping expired records."""

        require_list_options(kind, prefix, limit, cursor)
        more, rows = await self._eval(
            scripts.LIST, (self._index_key(kind),),
            (self._record_prefix(kind), _lex_min(prefix, cursor), _lex_max(prefix), limit,
             repr(self._clock())),
        )
        records = tuple(_required(kind, row) for row in rows)
        return Page(records, records[-1].key if int(more) and records else None)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Lease records from the front of the claimable-time index."""

        require_kind(kind)
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        require_limit(limit)
        assert moment is not None
        rows = await self._eval(
            scripts.CLAIM, (self._due_key(kind),),
            (self._record_prefix(kind), repr(moment), limit, repr(moment + seconds),
             secrets.token_hex(14)),
        )
        return tuple(_required(kind, row) for row in rows)

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Extend a lease only for its exact, unexpired token."""

        require_kind(kind)
        require_key(key)
        require_key(lease_token, name="lease_token")
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        assert moment is not None
        row = await self._eval(
            scripts.RENEW, (self._record_key(kind, key), self._due_key(kind)),
            (_digest(key), lease_token, repr(moment), repr(moment + seconds)),
        )
        return None if row is None else _record(kind, _pairs(row))

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delete a bounded batch of records past retention, with their indexes."""

        moment = require_time(now, "now")
        require_limit(limit)
        removed = await self._eval(
            scripts.PURGE, (self._base + ":exp",), (self._base, repr(moment), limit)
        )
        return int(removed)

    def _record_keys(self, kind: str, key: str) -> tuple[str, str, str, str]:
        """Return the record hash and the three indexes one record lives in."""

        return (self._record_key(kind, key), self._due_key(kind), self._index_key(kind),
                self._base + ":exp")

    def _record_prefix(self, kind: str) -> str:
        """Scripts append a key's digest to this to find its record hash."""

        return f"{self._base}:r:{kind}:"

    def _record_key(self, kind: str, key: str) -> str:
        """Name the hash by a digest so raw identifiers stay out of key names."""

        return self._record_prefix(kind) + _digest(key)

    def _due_key(self, kind: str) -> str:
        """Sorted set of keys scored by when each becomes claimable."""

        return f"{self._base}:due:{kind}"

    def _index_key(self, kind: str) -> str:
        """Lexicographic set of every key of one kind, for prefix listing."""

        return f"{self._base}:keys:{kind}"

    async def _eval(self, script: str, keys: Sequence[str], arguments: Sequence[Any]) -> Any:
        """Run one script with its declared keys."""

        return await self._require_client().eval(script, len(keys), *keys, *arguments)

    def _require_client(self) -> Any:
        """Reject use before ``start``."""

        if self._client is None:
            raise RuntimeError("RedisDurabilityStore.start() must be called first")
        return self._client


def _arg(value: Any) -> str:
    """Encode optional script arguments; floats keep full precision via repr."""

    if value is None:
        return ""
    return repr(float(value)) if isinstance(value, float) else str(value)


def _lex_min(prefix: str, cursor: str | None) -> str:
    """Start after the cursor when it is inside the prefix range, else at the prefix."""

    # Index members are ``key NUL digest``; ``cursor + \x01`` sorts after every
    # member for the cursor itself and before every longer key.
    if cursor is not None and cursor >= prefix:
        return "[" + cursor + "\x01"
    return "[" + prefix if prefix else "-"


def _lex_max(prefix: str) -> str:
    """Stop before the first key that no longer starts with the prefix."""

    bound = prefix_upper_bound(prefix)
    return "+" if bound is None else "(" + bound


def _digest(key: str) -> str:
    """Name a record by a digest so raw identifiers stay out of Redis key names."""

    return hashlib.sha1(key.encode("utf-8")).hexdigest()


def _pairs(fields: Any) -> dict[str, str]:
    """Normalize HGETALL replies (mapping or flat list, bytes or text)."""

    if isinstance(fields, Mapping):
        return {_text(name): _text(value) for name, value in fields.items()}
    items = list(fields)
    return {_text(items[index]): _text(items[index + 1]) for index in range(0, len(items), 2)}


def _record(kind: str, fields: Mapping[str, str]) -> Record | None:
    """Build a record from one hash; an empty hash means the record does not exist."""

    if not fields:
        return None
    return Record(
        kind, fields["key"], decode_json(fields["value"]), int(fields["version"]),
        due_at=_float(fields.get("due_at")), lease_token=fields.get("lease_token"),
        lease_expires_at=_float(fields.get("lease_expires_at")),
        expires_at=_float(fields.get("expires_at")),
    )


def _required(kind: str, row: Any) -> Record:
    """Script results always contain whole hashes."""

    record = _record(kind, _pairs(row))
    assert record is not None
    return record


def _alive(record: Record, now: float) -> bool:
    """Expired records are treated as deleted even before they are purged."""

    return record.expires_at is None or record.expires_at > now


def _float(value: str | None) -> float | None:
    """Parse an optional stored number."""

    return None if value is None else float(value)


def _text(value: Any) -> str:
    """Decode redis-py replies whether or not ``decode_responses`` is set."""

    return value.decode("utf-8") if isinstance(value, bytes) else str(value)


__all__ = ["RedisDurabilityStore"]
