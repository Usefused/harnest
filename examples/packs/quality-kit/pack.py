"""Scaffold independently selected evaluation components using only local Python."""

from typing import Literal

from pydantic import BaseModel, Field

from harnest.authoring import ChangePlan, ProjectContext, ProjectPack


class Options(BaseModel):
    """Limit selections to components supplied by this pack."""

    judge: Literal["rules", "strict"] | None = None
    runners: list[Literal["regression"]] = Field(default_factory=list, max_length=1)
    exporters: list[Literal["quality"]] = Field(default_factory=list, max_length=1)


pack = ProjectPack(1, options=Options, templates="templates")


@pack.initialize
def initialize(context: ProjectContext) -> ChangePlan:
    """Leave unselected keys and existing project files under the author's control."""
    options = context.options
    changes = []

    def add(module, key, value):
        """Track the implementation and its registration together."""
        changes.append(context.files.from_template(f"lib/{module}.py", template=f"{module}.py"))
        changes.append(context.yaml.set("config.yaml", key=("spec", "evaluation", *key), value=value))

    if options.judge:
        add("invoice_checks", ("judges", "invoice_steps"), {
            "default": options.judge,
            "implementations": {
                "rules": {"entrypoint": "harnest.lib.invoice_checks:build"},
                "strict": {"entrypoint": "harnest.lib.invoice_checks:build", "options": {"strict": True}},
            },
        })
    if options.runners:
        add("regression", ("runners",), [{"name": "regression", "entrypoint": "harnest.lib.regression:run"}])
    if options.exporters:
        add("quality_log", ("exporters",), [{
            "name": "quality", "entrypoint": "harnest.lib.quality_log:Log", "sources": ["online", "offline"],
        }])
    return ChangePlan(*changes)
