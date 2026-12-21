# Plugins (Retired)

> **Retired.** The legacy `plugins/<name>/mcp/*.py` + `skills/` format has been
> superseded by **Agent Plugins 1.0** in `agent-plugins/<name>/` (containing
> `plugin.json`, optional `mcp.json`, and optional `skills/`).

## Current layout: `agent-plugins/<name>/`

```text
agent-plugins/
└── warehouse/
    ├── plugin.json
    ├── mcp.json          # optional MCP server definitions
    └── skills/           # optional progressive-disclosure skills
        └── query-warehouse/
            ├── SKILL.md
            └── references/
```

Direct MCP servers live under `mcp/<name>.yaml` (declarative YAML; supports
`stdio`, `streamable_http`, and `sse` with `${NAME}` environment references):

```yaml
transport: streamable_http
url: ${BIGQUERY_MCP_URL}
prefix: bigquery
headersEnv:
  Authorization: BIGQUERY_MCP_TOKEN
allowTools:
  - run_query
```

In Go-authored agents (`agent.go`), declare MCP servers with
`harnest.NewMCPServer(name, harnest.MCPConfig{...})`.

## Discovery and composition rules

- `internal/agentir` discovers `agent-plugins/*/mcp.json` and
  `agent-plugins/*/skills/` alongside direct `mcp/*.yaml` and `skills/`
  folders in deterministic order.
- Each skill directory's `SKILL.md` frontmatter `name` must match its folder
  name.
- Duplicate skill names or conflicting identical MCP server configurations fail
  compilation instead of silently shadowing one another.
- Underscore-prefixed files (such as `mcp/_example.yaml`) are ignored as
  inactive examples.
- Use [extensions.md](extensions.md) for lifecycle hooks, storage providers,
  and reusable Go extensions. Use `subagents/` for additional agent definitions.
