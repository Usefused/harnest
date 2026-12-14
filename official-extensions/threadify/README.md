# Threadify Harnest Extension

Managed Threadify workflows, subscriptions and filtered telemetry for Harnest. This is a Harnest Extension, not an Agent Plugin.

## Table of contents

- [Installation](#installation)
- [Usage](#usage)

## Installation

After publication, install from the agent folder.

    harnest extensions install threadify
    harnest env sync .

Before publication, pass the local `official-extensions/threadify` directory from the [Harnest repository](https://github.com/Usefused/harnest) to the install command.

## Usage

Set `THREADIFY_ENGINE_URL` and `THREADIFY_API_KEY` before starting the agent. Use a trusted workflow key and a role authorized by the Engine.

```python
from harnest.extensions.threadify import threadify

async def open_refund(order_id: str):
    return await threadify.thread(
        f"refund:{order_id}", {"contract": "agent_refund:1", "role": "processor"}
    )
```

The extension owns the connection and event handlers. The SDK 0.6 series uses `wait_for` to request permission before a governed action.

See the [extension guide](https://usefused.com/docs/harnest/build/extensions/official/threadify).
