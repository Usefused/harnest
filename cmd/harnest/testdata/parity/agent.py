"""Defines the Python version of the portable runtime fixture."""

from harnest.sdk import tool, Agent, Model, configure_app, every_turns, sample_runs, register_provider, register_memory, register_evals_improvement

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


async def provider(ctx, req):
    """Respond deterministically to each service reached by the fixture."""
    record(req["operation"])
    data = req["input"] or {}
    # Keep the final answer dependent on the entire request pipeline.
    match req["operation"]:
        # Resource initialization must be visible to providers in the same app.
        case "resource.start":
            resources.add(req["name"])
            return None
        case "resource.close":
            resources.discard(req["name"])
            return None
        # Exercise the same private callbacks on both transports.
        case "eval.score":
            return {"passed": 1}
        case "token.scope":
            return {"max_model_calls": 3}
        case "approval.request":
            return {"approved": True}
        case "client_tool.request":
            return {"output": "done"}
        case "resource.get":
            return {"ready": "state" in resources}
        case "model.before":
            data["prepared"] = True
        case "model.stream":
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
        case "model.after":
            return {"text": "answer!"}
        case "token.count":
            return {"tokens": 5}
        case "token.select":
            return data.get("tools")
        case "store.durability.encode":
            return {"data": "b2s="}
        case "store.durability.decode":
            return {"value": {"codec": data["data"]}}
        case "store.session.put":
            sessions[data["session"]["id"]] = data["session"]
            return None
        case "store.session.get":
            return {"session": sessions.get(data["session_id"])}
        case "store.memory.get":
            return {"value": "note", "found": True}
        case "store.asset.get":
            return {"asset": {"id": "asset"}}
        case "sandbox.run":
            return {"status": "ok", "stdout": "box"}
        case "skill.resource":
            return {"content": "note"}
        case "skill.list":
            return {"items": [{"id": "sample", "name": "sample", "description": "Example"}]}
        case "store.durability.acquire_lease":
            return {"acquired": True}
        case "store.custom":
            return {"result": data["method"]}
        case "credential.resolve":
            return {"credential": "fixture"}
        case "http.request":
            return {"status": 201, "body": "b2s="}
    return data


configure_app(crons={"reminder": {"dynamic": True, "agent_turn": True, "agent_managed": True, "max_retries": 0}}, runtime={
    "auth": {"mode": "header", "headerName": "X-User"},
    "decisions": {"safe": {"kind": "predicate", "prompt": "Safe?"}},
    "protected_state_keys": ["owner"],
    "output_policy": {"thinking": False},
    "feedback_config": {"enabled": False, "ttl_seconds": 25},
})
register_memory(
    capture={"notes": "Notes"}, when=every_turns(1),
    load=lambda _, q: "remember-" + q["user_id"],
    extract=lambda _, data: {"fields": {"notes": "fixture"}},
    save=lambda _, snapshot: record("memory.save"),
)
register_evals_improvement(select=sample_runs(1), judge=judge)
register_provider("modelProvider", "local", provider)
register_provider("modelLifecycle", "default", provider)
register_provider("sessionStore", "default", provider)
register_provider("assetStore", "default", provider)
register_provider("memoryStore", "default", provider)
register_provider("durabilityStore", "default", provider)
register_provider("durabilityCodec", "default", provider)
register_provider("customStore", "records", provider)
register_provider("credentialProvider", "default", provider)
register_provider("skillSource", "library", provider)
register_provider("spanExporter", "default", provider)
register_provider("sandboxProvider", "box", provider)
register_provider("httpRoute", "/fixture", provider)
register_provider("onlineEvaluator", "default", provider)
register_provider("evalExporter", "default", provider)
register_provider("interaction", "default", provider)
register_provider("tokenScope", "review", provider)
register_provider("resource", "state", provider)
register_provider("tokenCounter", "review", provider)
register_provider("tokenObserver", "review", provider)
register_provider("toolSelector", "review", provider)
register_provider("requestTransform", "review", provider)
