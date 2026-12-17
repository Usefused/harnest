from pathlib import Path


def write_session_store(root: Path) -> None:
    """Supply memory providers without changing the entrypoint's recovery policy."""
    lifecycle = root / "lifecycle"
    lifecycle.mkdir(parents=True, exist_ok=True)
    (lifecycle / "sessions.py").write_text(
        "from harnest import lifecycle\n"
        "from harnest.session import InMemorySessionStore\n"
        "@lifecycle.storage.sessions\n"
        "def session_store(): return InMemorySessionStore()\n",
        encoding="utf-8",
    )
    (lifecycle / "checkpoints.py").write_text(
        "from harnest.checkpoint import MemoryStore\n"
        "from harnest import lifecycle\n"
        "@lifecycle.storage.durability\n"
        "def checkpointer(): return MemoryStore()\n",
        encoding="utf-8",
    )
