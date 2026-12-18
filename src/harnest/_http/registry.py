"""Route module protocol and discovery aggregation for the HTTP kernel."""

from __future__ import annotations

from typing import TYPE_CHECKING, Any, Mapping, Protocol

if TYPE_CHECKING:
    from .context import HttpContext


class RouteModule(Protocol):
    """Pluggable HTTP route group with self-describing discovery metadata."""

    name: str

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Report whether this module should mount routes for the given context."""

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Attach this module's HTTP or WebSocket routes to ``router``."""

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Return endpoint paths advertised on ``GET /agent`` when mounted."""

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Return extra top-level metadata merged into ``GET /agent``."""


class ModuleRegistry:
    """Track mounted route modules so discovery reflects only active surfaces."""

    def __init__(self) -> None:
        """Start with an empty mounted module list populated during router assembly."""

        self._modules: list[RouteModule] = []

    def register(self, module: RouteModule, router: Any, ctx: HttpContext) -> bool:
        """Mount ``module`` and record it only when its enablement check succeeds."""

        # Skip disabled modules before mounting so discovery and routing stay aligned.
        if not module.is_enabled(ctx):
            return False
        module.mount(router, ctx)
        self._modules.append(module)
        return True

    @property
    def mounted_names(self) -> tuple[str, ...]:
        """Return the ordered names of modules mounted on this router."""

        return tuple(module.name for module in self._modules)

    def endpoints(self, ctx: HttpContext) -> dict[str, str]:
        """Aggregate advertised endpoint mappings across all mounted modules."""

        collected: dict[str, str] = {}
        for module in self._modules:
            collected.update(module.endpoints(ctx))
        return collected

    def metadata(self, ctx: HttpContext) -> dict[str, Any]:
        """Aggregate extra discovery metadata across all mounted modules."""

        collected: dict[str, Any] = {}
        for module in self._modules:
            collected.update(module.metadata(ctx))
        return collected
