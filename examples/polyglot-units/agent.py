"""Support agent whose refund tool, receipt task, and nightly job are written in Go."""

from harnest.agent import Agent
from harnest.model import LiteLLMModel


root_agent = Agent(
    name="polyglot_units",
    model=LiteLLMModel.from_openai_environment(),
    description="Looks up orders and refunds them.",
    history="session",
)
