"""Record public export events from the installed wheel without contacting a service."""

from pathlib import Path

from harnest.evaluation import ExportEvent


class Recorder:
    """Use a separate client for each configured destination."""

    def __init__(self, options):
        self.path = Path(options["file"])

    async def start(self):
        self.events = []

    async def export(self, event: ExportEvent):
        self.events.append(event.model_dump_json(exclude_none=True))

    async def close(self):
        self.path.write_text("\n".join(self.events))
