"""Static consumer examples: public domains must retain concrete IDE-visible types."""

from typing import Any, Mapping, assert_type

import harnest
from harnest import context, memory
from harnest.context import AgentResponse, AgentSession, MemoryContext, ScopedAssets, SessionContext, StorageContext
from harnest.credentials import CredentialContext
from harnest.decision_runtime import DecisionContext
from harnest.extensions import ExtensionContext
from harnest.mcp import MCPContext
from harnest.skills import SkillAccess
from harnest.context_sandboxes import ScopedSandboxes
from harnest.frameworks import FrameworkMetadata
from harnest.testing import assert_framework_adapter


@harnest.lifecycle.feedback.configure
def feedback_form() -> harnest.feedback.Feedback:
    """Keep feedback authoring discoverable from public domains."""
    reason = harnest.feedback.Reason("other", "Other")
    return harnest.feedback.Feedback(negative_reasons=(reason,))


assert_type(feedback_form(), harnest.feedback.Feedback)


@harnest.lifecycle.feedback.before
def validate_vote(ctx: harnest.feedback.FeedbackContext, vote: harnest.feedback.Vote) -> None:
    if not ctx.agent or vote.comment == "blocked":
        raise harnest.feedback.FeedbackRejected()


@harnest.lifecycle.feedback.after
async def observe_vote(ctx: harnest.feedback.FeedbackContext, event: harnest.feedback.FeedbackEvent) -> None:
    assert_type(ctx.event_id, str | None)
    assert_type(event.revision, int)


@harnest.lifecycle.feedback.on_error
def feedback_failed(ctx: harnest.feedback.FeedbackContext, failure: harnest.feedback.FeedbackFailure) -> None:
    assert_type(ctx.response_id, str)
    assert_type(failure.error_type, str)


feedback_backend: harnest.feedback.FeedbackStore = harnest.feedback.PostgresFeedbackStore("postgresql:///example")


class CompanyService:
    """Example application-owned resource exposed by a context provider."""

    def lookup(self) -> str:
        """Return an application-specific value."""
        return "result"


class CompanyContext(ExtensionContext):
    """An organization's typed extension context."""


async def authored_tool() -> None:
    """Check author-facing chains without invoking runtime-bound context in tests."""
    assert_type(harnest.context.current(), context.AgentContext)
    assert_type(context.agent_name, str)
    assert_type(context.framework, str)
    assert_type(context.invocation_id, str)
    assert_type(context.session_id, str)
    assert_type(context.user_id, str)
    assert_type(context.metadata, Mapping[str, Any])
    assert_type(context.depth, int)
    assert_type(context.is_root, bool)
    assert_type(context.parent_agent_name, str | None)
    assert_type(context.assets, ScopedAssets)
    assert_type(context.credentials, CredentialContext)
    assert_type(context.storage, StorageContext)
    assert_type(context.memory, MemoryContext)
    assert_type(context.decisions, DecisionContext)
    assert_type(context.mcp, MCPContext)
    assert_type(context.skills, SkillAccess)
    assert_type(context.sandboxes, ScopedSandboxes)
    assert_type(context.session.namespace("company"), SessionContext)
    assert_type(await context.session.delete("value"), bool)
    session = await context.agent.create_session()
    assert_type(session, AgentSession)
    assert_type(context.resource("company", CompanyService), CompanyService)
    assert_type(context.current().resource("company", CompanyService), CompanyService)
    assert_type(context.storage("company", CompanyService), CompanyService)
    assert_type(context.storage.resource("company", CompanyService), CompanyService)
    assert_type(context.extensions("company", CompanyContext), CompanyContext)
    assert_type(memory.InMemoryStore(), memory.InMemoryStore)
    assert_type(harnest.memory.InMemoryStore(), memory.InMemoryStore)


def response_text(response: AgentResponse) -> str:
    """Resolve public lazy contract imports to their actual attributes."""
    return response.output_text


from harnest import lifecycle
from harnest.task import task, TaskHandle
from harnest.skills import SkillContext


@task
async def queued_lookup(key: str, *, limit: int = 10) -> str:
    return key


@task(queue="company")
def sync_lookup(key: str) -> int:
    return len(key)


@harnest.durable.task(max_retries=1)
async def durable_lookup(key: str) -> str:
    return key


@harnest.durable.tool
async def durable_search(query: str) -> str:
    """Search a durable index."""
    return query


@harnest.durable.cron("0 9 * * *")
def durable_daily(limit: int = 5) -> int:
    return limit


async def durable_declarations() -> None:
    """Keep signatures visible across all five durable declarations."""
    assert_type(await durable_lookup("key"), str)
    assert_type(await durable_search("query"), str)
    assert_type(durable_daily(), int)
    agent = harnest.durable.Agent("a", "model", tools=[durable_search])
    graph = harnest.durable.Graph("g", {"a": agent}, [harnest.graph.Edge(harnest.graph.START, "a")])
    assert_type(agent, harnest.durable.Agent)
    assert_type(graph, harnest.durable.Graph)


@context.provider("company")
def company_provider() -> CompanyService:
    return CompanyService()


@lifecycle.model.before
def before_model(value: str) -> str:
    return value


@lifecycle.model.after(order=2)
def after_model(value: int) -> int:
    return value


@lifecycle.framework_extension
def plugin_factory(value: str) -> CompanyService:
    return CompanyService()


@lifecycle.framework_extension(order=1)
def middleware_factory(value: int) -> CompanyService:
    return CompanyService()


@lifecycle.framework_extension(order=2, framework=["adk", "langgraph"])
def adk_plugin_factory(ctx: lifecycle.FrameworkExtensionContext) -> CompanyService:
    assert_type(ctx.framework, str)
    return CompanyService()


async def authored_decorators(skill: SkillContext) -> None:
    assert_type(await queued_lookup("key", limit=3), str)
    assert_type(sync_lookup("key"), int)
    assert_type(await queued_lookup.defer("key"), TaskHandle)
    assert_type(company_provider(), CompanyService)
    assert_type(before_model("request"), str)
    assert_type(after_model(1), int)
    assert_type(plugin_factory("plugin"), CompanyService)
    assert_type(middleware_factory(1), CompanyService)
    assert_type(skill.credentials, CredentialContext)
    assert_type(skill.storage, StorageContext)
    assert_type(skill.resource("company", CompanyService), CompanyService)


from harnest.agent import Agent, SubAgent, SubAgentError


async def runtime_subagent(model: str) -> str:
    async with SubAgent(Agent(name="helper", model=model, instruction="Help.")) as helper:
        reply: AgentResponse = await helper.run("Summarise this", request_timeout=30)
        assert_type(helper.session_id, str | None)
    try:
        await helper.run("again")
    except SubAgentError:
        pass
    started: SubAgent = await SubAgent(Agent(name="other", model=model, instruction="Help.")).start()
    await started.close()
    return reply.output_text


@harnest.evals.online(
    store="quality",
    metrics=(harnest.evals.Metric("quick", lambda event: float(not event.tool_error)),),
)
def review(event: harnest.evals.Event) -> harnest.evals.EvaluationDecision | None:
    """Keep sync parameters, optional decisions and metric handles visible."""
    assert_type(event.total_tokens, int | None)
    if event.tool_error:
        return harnest.evals.defer(metrics={"accuracy": "2"}, reason="tool_error")
    if event.used_tool("refund"):
        return harnest.evals.evaluate(metrics=["quick"], capture={"trace_id": event.trace_id})
    return None


@harnest.evals.on_tool_call(store="quality", name="refunds")
async def review_tool(call: harnest.evals.ToolCall) -> harnest.evals.EvaluationDecision:
    """Retain the specific return type of an async tool evaluation."""
    assert_type(call.duration_ms, int)
    assert_type(call.client, str | None)
    return harnest.evals.capture(trace_id=call.trace_id)


async def typed_online_hooks(event: harnest.evals.Event, call: harnest.evals.ToolCall) -> None:
    """Ensure decorators preserve authored return types through both execution models."""
    assert_type(review(event), harnest.evals.EvaluationDecision | None)
    assert_type(await review_tool(call), harnest.evals.EvaluationDecision)


online_store: harnest.evals.EvaluationStore = harnest.evals.SQLiteEvalStore(
    "quality.db", namespace="support"
)


async def pending_work() -> None:
    """Check the store-to-customer handoff using only public types."""
    page = await online_store.evaluations("agent", mode="defer")
    assert_type(page.pending, int)
    for result in page.items:
        if result.assignment is not None:
            assert_type(result.assignment, harnest.evals.EvaluationAssignment)
            assert_type(result.assignment.metrics[0], harnest.evals.AssignedMetric)
            assert_type(result.assignment.evidence, harnest.evals.Evidence | None)


async def shared_judges(registry: harnest.decisions.Decisions) -> None:
    """Expose the same score, decision and metric contracts across public namespaces."""
    judge = harnest.judges.Judge(rubric="Rate completeness")
    provider: harnest.decisions.DecisionProvider = judge
    assert_type(await judge.score({"answer": "Yes"}), float | None)
    check = harnest.judges.DecisionJudge(registry, "triage", "team", expected="billing")
    assert_type(await check.evaluate({"input": "Invoice"}), harnest.decisions.DecisionEvaluation)
    assert_type(await check.score({"input": "Invoice"}), float)
    harnest.evals.Metric("department", check)
    harnest.evals.Metric("quality", judge)
    assert_type(harnest.model.LiteLLMModel.from_openai_environment(model="judge"), harnest.model.LiteLLMModel)


@harnest.judges.Judge.function("steps", metered=False)
def has_steps(state: Mapping[str, str]) -> bool:
    """Check the public type preserved by the callable decorator."""
    return "download" in state["answer"]


async def reusable_components(exporter: harnest.evals.EvaluationExporter,
                              event: harnest.evals.ExportEvent) -> None:
    """The same check can be used by a graph, online scoring and a suite."""
    assert_type(has_steps, harnest.judges.BoundJudge[bool])
    assert_type(await has_steps.evaluate({}), harnest.judges.Judgment[bool])
    assert_type(await has_steps.score({}), float | None)
    assert_type(harnest.judges.Judge.configured("steps"), harnest.judges.BoundJudge[Any])
    assert_type(harnest.evals.Metric.from_judge(has_steps), harnest.evals.Metric)
    harnest.evals.metric(has_steps)
    outcome = harnest.evals.EvalMetricOutcome(metric="steps", score=1.0, status="scored")
    result = harnest.evals.EvalRunnerResult("passed", outcomes=(outcome,))
    assert_type(result.outcomes, tuple[harnest.evals.EvalMetricOutcome, ...])
    assert_type(await exporter.export(event), None)


# Plugin authors check their adapter by entry-point path and get its metadata back.
assert_type(assert_framework_adapter("harnest_example.adapter:ExampleFramework"), FrameworkMetadata)


@lifecycle.session.before_create
def enforce_session_policy(
    ctx: lifecycle.SessionPolicyContext,
    request: lifecycle.SessionCreateRequest,
) -> lifecycle.SessionCreateRequest:
    """Keep session policy hooks and claims discoverable via public lifecycle types."""
    assert_type(ctx.claims, Mapping[str, Any])
    assert_type(request.ttl_seconds, float | None)
    assert_type(request.hidden, bool)
    return request


@lifecycle.session.before_list
def filter_session_list(
    ctx: lifecycle.SessionPolicyContext,
    query: lifecycle.SessionListQuery,
) -> lifecycle.SessionListQuery:
    """Keep session list policy hooks typed through the public lifecycle namespace."""
    assert_type(ctx.user_id, str)
    assert_type(query.include_hidden, bool)
    return query


async def public_runtime_and_policy_helpers(
    smoke: harnest.testing.SmokeClient,
    model_ctx: harnest.model.ModelLifecycleContext,
    model_request: harnest.model.ModelCallRequest,
    descriptors: tuple[harnest.skills.SkillDescriptor, ...],
) -> None:
    """Keep new auth, skill, model, session, unit, TLS, and testing APIs strictly typed."""
    assert_type(harnest.auth.active_principal(), harnest.auth.AuthPrincipal | None)
    assert_type(harnest.skills.rank_skill_descriptors(descriptors, "triage"), tuple[harnest.skills.SkillDescriptor, ...])
    assert_type(harnest.runtime.is_compiling(), bool)
    assert_type(harnest.model.DeferredModel(lambda: "openai/gpt-4o-mini", lazy=True), harnest.model.DeferredModel)
    assert_type(harnest.server.TLSServerConfig().enabled, bool)
    assert_type(model_ctx.claims, Mapping[str, Any])
    assert_type(model_ctx.state, Mapping[str, Any])
    assert_type(model_ctx.server_state, Mapping[str, Any])
    updated_request = model_request.with_model("openai/gpt-4o-mini").hide_tools("x").append_directive("be concise")
    assert_type(updated_request, harnest.model.ModelCallRequest)
    assert_type(await context.session.server_snapshot(), Mapping[str, Any])
    assert_type(harnest.units.registered_hooks(), tuple[str, ...])
    assert_type(harnest.testing.inspect_app(smoke), harnest.testing.AppRuntime)
    assert_type(smoke.runtime, harnest.testing.AppRuntime)
    with harnest.testing.override_model("openai/gpt-4o-mini"):
        pass
    with harnest.testing.replace_model(smoke, "openai/gpt-4o-mini") as handle:
        assert_type(handle, harnest.testing.AppRuntime)
