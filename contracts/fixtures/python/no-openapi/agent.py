"""Minimal managed ADK agent with OpenAPI disabled for discovery tests."""

from harnest.agent import Agent
from harnest.model import LiteLLMModel


root_agent = Agent(
    name="contract_python_no_openapi",
    history="session",
    model=LiteLLMModel.from_openai_environment(),
)
