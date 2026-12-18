"""An order desk whose runs continue after a crash."""

from harnest import durable
from harnest.model import LiteLLMModel

root_agent = durable.Agent(
    name="orders",
    model=LiteLLMModel.from_openai_environment(),
    lease_seconds=2,
)
