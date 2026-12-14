"""Append evaluation results to a local JSON Lines file."""

import os
from pathlib import Path

from harnest.evaluation import ExportEvent


class Log:
    """Keep the output path local to the running service or test process."""

    def __init__(self, options):
        self.path = Path(os.getenv("QUALITY_LOG", ".harnest/quality.jsonl"))

    async def start(self):
        """Create the folder on first use."""
        self.path.parent.mkdir(parents=True, exist_ok=True)

    async def export(self, event: ExportEvent):
        """Write only the fields in the public export contract."""
        with self.path.open("a", encoding="utf-8") as stream:
            print(event.model_dump_json(exclude_none=True), file=stream)

    async def close(self):
        """Each delivery already closes its file."""
