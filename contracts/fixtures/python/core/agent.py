"""Minimal managed ADK agent for the shared wire contract conformance suite."""

from harnest.agent import Agent, approval, client_tool, tool
from harnest.model import LiteLLMModel
from harnest.task import task


@task(queue="default", max_retries=1)
async def background_note(note: str) -> dict[str, str]:
    """Record a deferred note inside the background task runtime."""
    return {"note": note, "status": "completed"}


@tool
def add_numbers(a: int, b: int) -> int:
    """Return the sum of two integers."""
    return a + b


@approval.require_human_approval(message="Approve item?")
@tool
def needs_approval(item: str) -> str:
    """Perform a sensitive action that tells the model if denied."""
    return f"approved:{item}"


@approval.require_human_approval(message="Approve protected action?", on_deny="end_run")
@tool
def end_run_denied(item: str) -> str:
    """Perform a protected action that terminates the run if denied."""
    return f"allowed:{item}"


@client_tool
def pick_color(palette: str) -> str:
    """Ask the connected client to choose a color from the given palette."""
    return palette


@tool
def failing_tool(reason: str) -> str:
    """Raise a predictable error to verify tool failure handling."""
    raise RuntimeError(f"boom:{reason}")


@tool
async def defer_task(note: str) -> dict[str, str]:
    """Execute the background_note task helper; ADK agent.py tools lack compiled task bindings."""
    result = await background_note(note=note)
    return {"status": "queued", "result": result["status"], "note": result["note"]}


root_agent = Agent(
    name="contract_python",
    history="session",
    model=LiteLLMModel.from_openai_environment(),
    tools=[
        add_numbers,
        needs_approval,
        end_run_denied,
        pick_color,
        failing_tool,
        defer_task,
    ],
)
