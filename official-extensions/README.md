# Official Harnest Extensions

Fused maintains the [Threadify extension](threadify/) for workflows, event
subscriptions and optional filtered telemetry. Install the reviewed source
with `harnest extensions install ./official-extensions/threadify --project AGENT_DIR`
and run `harnest env sync AGENT_DIR`.

After publication, the short name `threadify` resolves to
`harnest-extension-threadify`. The CLI verifies the wheel’s publisher against
this repository's `publish-extensions.yml` workflow in the `pypi` environment.
See the [release procedure](../docs/releases.md) for publishing.

The [Docker](../examples/extensions/docker/), [Hatchet](../examples/extensions/hatchet/)
and [RAG](../examples/rag-agent/extensions/rag/) examples are local source
templates. Review and adapt them in the consuming project.
