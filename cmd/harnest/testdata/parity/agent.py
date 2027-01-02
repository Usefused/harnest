"""Defines the Python version of the portable runtime fixture using the unified lifecycle.* API."""

from harnest.sdk import tool, Agent, Model, configure_app, every_turns, sample_runs, lifecycle


@tool
async def probe(ctx) -> str:
    """Check the live service callbacks and originating event stream."""
    assert (await ctx.request_approval_live("check"))["approved"]
    assert await ctx.client_tool("test", {}) == "done"
    assert len(await ctx.skills.list()) == 1
    assert await ctx.skills.load_resource("sample", "readme.txt") == "note"
    assert (await ctx.resource("state"))["ready"]
    await ctx.ui.emit({"type": "probe"})
    # Embedded tests supply the standalone task separately from agent tools.
    if "embedded_task" in globals():
        assert await (await ctx.tasks.create(name="named", target="embedded_task")).run() == 42
        assert await (await ctx.tasks.create(name="inline", target=lambda *_: 41)).run() == 41
    assert ctx.agent_name == "review" and ctx.is_root and ctx.framework == "harnest", ctx.agent_name
    assert (await ctx.lease.snapshot())["id"] == ctx.session_id
    child = await ctx.start_subagent("helper", timeout_seconds=10)
    try:
        assert (await child.run("help"))["status"] == "done"
        record("child.done")
    finally:
        await child.close()
    record("host.probe")
    return "verified"


root_agent = Agent(
    "review", instructions="Review", history="turn", tools=[probe], max_steps=3, max_tokens=500,
    subagents=[Agent("helper", instructions="Assist", model=Model("helper_model", provider="local", model="child"))],
    max_tool_concurrency=2, doom_loop_threshold=2,
    model=Model(provider="local", model="echo", top_p=0.7, prompt_cache=False),
    token_policy={"max_model_calls": 2, "enforce": False}, output_policy={"tool_activity": False},
)


sessions = {}
resources = set()


def record(operation):
    """Only operation names belong in the shared test trace."""
    with open("PARITY_TRACE", "a", encoding="utf-8") as trace:
        print(operation, file=trace)


def judge(ctx, run):
    """Score finished runs without a network model."""
    record("evals_improvement.judge")
    return {"scores": {"ok": 1}}


configure_app(crons={"reminder": {"dynamic": True, "agent_turn": True, "agent_managed": True, "max_retries": 0}}, runtime={
    "auth": {"mode": "header", "headerName": "X-User"},
    "decisions": {"safe": {"kind": "predicate", "prompt": "Safe?"}},
    "protected_state_keys": ["owner"],
    "output_policy": {"thinking": False},
    "feedback_config": {"enabled": False, "ttl_seconds": 25},
})
lifecycle.memory(
    capture={"notes": "Notes"}, when=every_turns(1),
    load=lambda _, q: "remember-" + q["user_id"],
    extract=lambda _, data: {"fields": {"notes": "fixture"}},
    save=lambda _, snapshot: record("memory.save"),
)
lifecycle.evals_improvement(select=sample_runs(1), judge=judge)


@lifecycle.model_provider("local")
async def stream_local(ctx, data):
    """Stream deterministic fixture responses once resource and lifecycle preconditions hold."""
    record("model.stream")
    # A child does not load its parent’s memory.
    if data.get("model_id") == "child":
        record("child.stream")
        return {"text": "child"}
    # Require both the memory and model lifecycle callbacks.
    assert "state" in resources, "missing app resource"
    assert data["prepared"] and "remember-ada" in str(data["messages"])
    # Request the tool only on the first inference.
    if "probed" not in resources:
        resources.add("probed")
        calls = [{"id": "p", "name": "probe", "arguments": {}}]
        # Bundle fixtures additionally supply a governed Python framework unit.
        if "governed" in str(data.get("tools")):
            calls.append({"id": "g", "name": "governed", "arguments": {"prompt": "check"}})
        return {"tool_calls": calls}
    await ctx.model_delta("answer")
    return {"text": "answer"}


def _before_model(data):
    """Mark outgoing requests so stream_local can verify model_lifecycle ran."""
    record("model.before")
    data["prepared"] = True
    return data


def _after_model(_res):
    """Rewrite final response text deterministically."""
    record("model.after")
    return {"text": "answer!"}


lifecycle.model_lifecycle(
    before=_before_model,
    after=_after_model,
    on_error=lambda: record("model.error"),
    close=lambda: record("model.close"),
)


def _put_session(req):
    """Persist session record for read-after-write verification."""
    record("store.session.put")
    sessions[req["session"]["id"]] = req["session"]


def _get_session(req):
    """Fetch persisted session record by ID."""
    record("store.session.get")
    return sessions.get(req["session_id"])


lifecycle.session_store(put=_put_session, get=_get_session)
lifecycle.asset_store(get=lambda _req: (record("store.asset.get"), {"id": "asset"})[1])
lifecycle.memory_store(get=lambda _req: (record("store.memory.get"), {"value": "note", "found": True})[1])
lifecycle.durability_store(acquire_lease=lambda _req: (record("store.durability.acquire_lease"), True)[1])
lifecycle.durability_codec(
    encode=lambda _req: (record("store.durability.encode"), "b2s=")[1],
    decode=lambda req: (record("store.durability.decode"), {"codec": req["data"]})[1],
)
lifecycle.custom_store("records", lambda req: (record("store.custom"), req["method"])[1])
lifecycle.credentials(lambda _req: (record("credential.resolve"), "fixture")[1])
lifecycle.skill_source(
    "library",
    list=lambda _req: (record("skill.list"), {"items": [{"id": "sample", "name": "sample", "description": "Example"}]})[1],
    resource=lambda _req: (record("skill.resource"), {"content": "note"})[1],
)
lifecycle.telemetry(export=lambda _b: record("telemetry.export"), shutdown=lambda: record("telemetry.shutdown"))
lifecycle.sandbox_provider("box", lambda _req: (record("sandbox.run"), {"status": "ok", "stdout": "box"})[1])
lifecycle.http_route("/fixture", lambda _req: (record("http.request"), {"status": 201, "body": "b2s="})[1])
lifecycle.online_evaluator(lambda _lease: (record("eval.score"), {"passed": 1})[1])
lifecycle.eval_exporter(lambda _ev: record("eval.export"))
lifecycle.interaction(
    approve=lambda _req: (record("approval.request"), {"approved": True})[1],
    client_tool=lambda _req: (record("client_tool.request"), {"output": "done"})[1],
)
lifecycle.token_scope("review", lambda _req: (record("token.scope"), {"max_model_calls": 3})[1])
lifecycle.resource(
    "state",
    start=lambda: (record("resource.start"), resources.add("state")),
    close=lambda: (record("resource.close"), resources.discard("state")),
    get=lambda: (record("resource.get"), {"ready": "state" in resources})[1],
)
lifecycle.token_counter("review", lambda _req: (record("token.count"), {"tokens": 5})[1])
lifecycle.token_observer("review", lambda _rep: record("token.observe"))
lifecycle.tool_selector("review", lambda req: (record("token.select"), req.get("tools"))[1])
lifecycle.request_transform("review", lambda req: (record("token.transform"), req)[1])
