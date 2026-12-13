"""Helpdesk agent whose credit and close tools, notify task, and digest are TypeScript."""

from harnest.agent import Agent
from harnest.model import LiteLLMModel


root_agent = Agent(
    name="js_units",
    model=LiteLLMModel.from_openai_environment(),
    description="Looks up support tickets, credits customers, and closes tickets.",
    history="session",
)
