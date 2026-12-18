"""LangGraph adapter: how Harnest compiles, serves, and evaluates LangGraph agents.

This class is the table of contents for the LangGraph package. Each hook is
short and delegates to a module beside it; most of the adapter lives in two:

- ``lowering.py`` turns ``Agent`` definitions into LangChain agents and
  ``Graph`` definitions into compiled ``StateGraph`` applications
  (``lower_agent``, ``lower_graph``).
- ``runtime.py`` is ``LangGraphRuntimeDriver``, which runs the compiled graph
  for every Harnest transport (``create_runtime_driver``).

How LangGraph differs from the default contract, and why:

- Middleware is fixed when a graph is compiled, so ``framework_extensions``
  go straight into ``lower_agent``/``lower_graph`` and there is no
  ``wrap_managed`` application. For the same reason advanced graphs cannot
  take discovered middleware (``attach_advanced_extensions``).
- LangGraph saves checkpoints itself through a saver, so
  ``managed_checkpointer`` returns ``HarnestCheckpointSaver``
  (``checkpoint.py``) backed by the lifecycle's Harnest store.
- Durable tools pause with LangGraph's ``interrupt``, and the resulting
  ``GraphInterrupt`` is reported by ``is_suspension`` so hooks let it pass.
- LangGraph uses the ADK evaluation engine until it has its own, so
  ``evaluation.py`` presents the LangGraph runtime to that engine as an
  importable agent module.

Every hook imports LangGraph and LangChain lazily so selecting another framework
never requires them to be installed.
"""

from __future__ import annotations

from collections.abc import Callable, Mapping, Sequence
from typing import TYPE_CHECKING, Any, ClassVar

from ..base import (
    AdvancedTarget,
    AdvancedTargetError,
    FrameworkAdapter,
    FrameworkConventionError,
    FrameworkDependencyError,
    RuntimeSessions,
    sdk_isinstance,
)

if TYPE_CHECKING:
    from ...agent import AgentDefinition, _AdvancedAgentDefinition
    from ...graph import Graph


class LangGraphFramework(FrameworkAdapter):
    """Lower portable definitions to compiled LangGraph graphs."""

    framework_extension_label: ClassVar[str] = "LangChain AgentMiddleware"
    # LangGraph re-enters the interrupted tool, so a resumed handle can restore
    # the authored exception contract without placing an exception in state.
    resume_reenters_tool: ClassVar[bool] = True
    retains_live_tool_frame: ClassVar[bool] = False

    # -- Compile -----------------------------------------------------------

    def lower_agent(
        self,
        definition: AgentDefinition,
        *,
        framework_extensions: Sequence[Any],
        checkpointer: Any,
    ) -> Any:
        """Compile one managed agent with middleware and the managed checkpointer."""

        from .lowering import lower_agent

        return lower_agent(
            definition, middleware=framework_extensions, checkpointer=checkpointer
        )

    def lower_graph(
        self,
        graph: Graph,
        *,
        framework_extensions: Sequence[Any],
        checkpointer: Any,
    ) -> Any:
        """Compile one portable graph with middleware and the managed checkpointer."""

        from .lowering import lower_graph

        return lower_graph(graph, middleware=framework_extensions, checkpointer=checkpointer)

    def validate_advanced(
        self, value: _AdvancedAgentDefinition, *, fallback_name: str
    ) -> AdvancedTarget:
        """Accept only compiled Pregel targets at the advanced ownership boundary."""

        try:
            from langgraph.pregel import Pregel
        except ImportError as exc:  # pragma: no cover - optional backend
            raise FrameworkDependencyError(
                "advanced LangGraph mode requires langgraph"
            ) from exc

        target = value.target
        if not isinstance(target, Pregel):
            raise AdvancedTargetError(
                "advanced LangGraph mode expects a compiled langgraph Pregel"
            )
        target.validate()
        return AdvancedTarget.named(
            target, authored_name=value.name, fallback_name=fallback_name
        )

    def attach_advanced_extensions(
        self,
        advanced: AdvancedTarget,
        framework_extensions: Sequence[Any],
        prepend_extensions: Sequence[Any] = (),
    ) -> AdvancedTarget:
        """Middleware is fixed once an advanced graph has been compiled."""

        if not framework_extensions and not prepend_extensions:
            return advanced
        raise FrameworkConventionError(
            "advanced LangGraph applications cannot attach discovered middleware "
            "after graph compilation; apply it before Agent.advanced(...)"
        )

    def child_output(self, definition: Any, result: Any) -> tuple[Any, Any]:
        """Unwrap graph state while preserving an agent's structured result verbatim."""
        from ...graph import Graph

        output = result.result
        if isinstance(definition, Graph) and definition.output_schema is None and isinstance(output, dict):
            return output.get("value", result.text), output.get("route")
        return super().child_output(definition, result)

    def managed_checkpointer(self, provider: Any) -> Any | None:
        """Install Harnest storage through LangGraph's checkpoint protocol."""

        from .storage import _checkpointer

        return _checkpointer(provider)

    async def recovery_invocation_id(self, store: Any, scope: Any) -> str | None:
        """Identify a resumable native checkpoint, or decline automatic replay."""

        checkpoint = await store.get_checkpoint(scope=scope, namespace="")
        return scope.run_id if checkpoint is not None else None

    def validate_advanced_checkpointer(
        self, advanced: AdvancedTarget, provider: Any
    ) -> AdvancedTarget | None:
        """Bind an absent saver on a private copy and reject competing owners."""

        from ...checkpoint import HarnestStore
        from .storage import LangGraphStore

        native = getattr(advanced.target, "checkpointer", None)
        if provider is None and native is None:
            return
        if isinstance(provider, LangGraphStore):
            if native is not provider:
                raise FrameworkConventionError(
                    "advanced LangGraph target must compile with the same LangGraphStore "
                    "returned by @lifecycle.storage.durability"
                )
            return
        if not isinstance(provider, HarnestStore):
            raise FrameworkConventionError(
                "advanced LangGraph agents require HarnestStore or LangGraphStore with durable.Agent.advanced and @lifecycle.storage.durability"
            )
        if native is None:
            from copy import copy
            from dataclasses import replace

            # Recovery policy becomes known after the native graph
            # was authored. Never change an object shared by other compilations.
            target = copy(advanced.target)
            target.checkpointer = self.managed_checkpointer(provider)
            return replace(advanced, target=target)
        if getattr(native, "store", None) is not provider:
            raise FrameworkConventionError(
                "advanced LangGraph target must compile with "
                "store.framework_checkpointer() when Harnest owns checkpointing"
            )

    # -- Run ---------------------------------------------------------------

    def build_litellm_model(self, model: Any) -> Any:
        """Build LangChain's ``ChatLiteLLM`` adapter for one ``LiteLLMModel``."""

        from .models import build_litellm_model

        return build_litellm_model(model)

    def create_runtime_driver(
        self,
        application: Any,
        *,
        card: Mapping[str, Any] | None,
        extra_endpoints: Mapping[str, str] | None,
        sessions: RuntimeSessions,
        extension_manager: Any | None,
    ) -> Any:
        """Resolve compiled versus host-injected LangGraph session ownership."""

        from ...runtime import AgentRuntimeError
        from .runtime import LangGraphRuntimeDriver

        lifecycle_store = application.runtime_capabilities.session_store
        if lifecycle_store is not None and sessions.store is not None:
            raise AgentRuntimeError(
                "@lifecycle.storage.sessions cannot be combined with an injected "
                "LangGraph session store"
            )
        return LangGraphRuntimeDriver(
            application,
            card=card,
            session_store=(
                lifecycle_store if lifecycle_store is not None else sessions.store
            ),
        )

    def replace_model(self, target: Any, model: Any) -> Callable[[], None]:
        """Swap the active LangChain chat model across managed LangGraph agent slots."""

        from .lowering import _model_override_slots

        slots = _model_override_slots(target)
        # Fail closed when a target has no managed LangGraph agent middleware slots.
        if not slots:
            raise self._unsupported(
                "live model replacement on targets without managed LangGraph agent nodes"
            )
        resolved = _resolve_langgraph_replacement_model(model)
        previous = [(slot, slot.current) for slot in slots]
        for slot in slots:
            slot.current = resolved

        def _restore() -> None:
            """Restore every managed LangGraph slot's previous model override."""

            for slot, prior in previous:
                slot.current = prior

        return _restore

    # -- Lifecycle ---------------------------------------------------------

    def framework_extension_type(self) -> type[Any]:
        """Return LangChain's agent middleware base class."""

        from langchain.agents.middleware import AgentMiddleware

        return AgentMiddleware

    def is_injected_tool_context(self, value: Any) -> bool:
        """LangGraph injects a ``ToolRuntime`` into tools that declare one."""

        # The module check avoids importing LangGraph for every non-LangGraph argument.
        return type(value).__module__.startswith("langgraph.") and sdk_isinstance(
            value, "langgraph.prebuilt.tool_node", "ToolRuntime"
        )

    def model_lifecycle_extension(self, pipeline: Any) -> Any:
        """Adapt portable model hooks to one LangChain agent middleware."""

        from .model_hooks import _langgraph_middleware

        return _langgraph_middleware(pipeline)

    # -- Messages ----------------------------------------------------------

    def is_user_turn(self, message: dict[str, Any]) -> bool:
        """LangChain marks human turns with the ``human`` message type."""

        return message.get("type") == "human"

    def is_instruction(self, message: dict[str, Any]) -> bool:
        """Pin system/developer messages independently of conversation retention."""

        return message.get("type") in {"system", "developer"}

    def reduce_tool_result(self, message: dict[str, Any], limit: int) -> None:
        """Keep non-text content blocks intact, including media and provider data."""

        from .tokens import reduce_tool_result_text

        reduce_tool_result_text(message, limit)

    # -- MCP ---------------------------------------------------------------

    def mcp_tools(
        self,
        calls: Any,
        schemas: list[Any],
        *,
        server_name: str | None,
        interceptors: Any,
    ) -> list[Any]:
        """Convert MCP schemas with the LangChain MCP adapters."""

        from langchain_mcp_adapters.tools import convert_mcp_tool_to_langchain_tool

        return [
            convert_mcp_tool_to_langchain_tool(
                calls,
                schema,
                server_name=server_name,
                tool_name_prefix=True,
                tool_interceptors=interceptors,
            )
            for schema in schemas
        ]

    # -- Durable tools -----------------------------------------------------

    def is_suspension(self, error: BaseException) -> bool:
        """Recognize checkpoint interrupts without importing an optional SDK."""

        error_type = type(error)
        return (
            error_type.__name__ == "GraphInterrupt"
            and error_type.__module__.startswith("langgraph.")
        )

    def suspend_durable(self, pending: Any) -> Any:
        """Suspend through LangGraph's checkpointed ``interrupt``."""

        from langgraph.types import interrupt

        return interrupt(pending.public())

    # -- Evaluations -------------------------------------------------------

    def run_builtin_evals(
        self,
        *,
        artifact: Any,
        application: Any,
        suite: Any,
        trajectory: str,
        print_results: bool,
        result_output: Any,
    ) -> int:
        """Evaluate the compiled LangGraph application with this adapter's engine."""

        from .evaluation import run_builtin_evals

        return run_builtin_evals(
            application,
            suite,
            trajectory=trajectory,
            print_results=print_results,
            result_output=result_output,
            engine=self.evaluator(),
        )

    def evaluator(self) -> Any:
        """Score LangGraph agents with the ADK evaluation engine until a native one exists."""

        from ...evaluators.adk import evaluator

        return evaluator

    def playground_eval_agent_module(self, application: Any, driver: Any) -> Any:
        """Evaluate the active neutral LangGraph driver."""

        from ..._evaluation import EvaluationError
        from .evaluation import runtime_eval_agent_module

        if driver is None:
            raise EvaluationError("LangGraph playground evals require a runtime driver")
        return runtime_eval_agent_module(driver)


def _resolve_langgraph_replacement_model(model: Any) -> Any:
    """Resolve a live LangGraph model replacement into a LangChain BaseChatModel."""

    from langchain_core.language_models import BaseChatModel

    from ...model import LiteLLMModel, ModelConnector
    from ..context import framework_scope

    # Pass native LangChain chat models straight through for ModelRequest.override().
    if isinstance(model, BaseChatModel):
        return model
    # Build Harnest ModelConnector replacements inside LangGraph scope.
    if isinstance(model, ModelConnector):
        with framework_scope("langgraph"):
            built = model.build()
        if not isinstance(built, BaseChatModel):
            raise TypeError("LangGraph replace_model connector must build a BaseChatModel")
        return built
    # Resolve provider-qualified or LangChain model strings into executable BaseChatModel objects.
    if isinstance(model, str):
        if "/" in model:
            with framework_scope("langgraph"):
                return LiteLLMModel(model).build()
        from langchain.chat_models import init_chat_model

        return init_chat_model(model)
    raise TypeError(
        "LangGraph replace_model requires a BaseChatModel, ModelConnector, or model string"
    )


__all__ = ["LangGraphFramework"]
