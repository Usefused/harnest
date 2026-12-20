# LoopProtocol v1.1 (stdio)

Normative wire protocol connecting the Fused Go Harnest runtime to decoupled external agent wrappers (Google ADK, LangGraph, or custom loops) over newline-delimited JSON (`stdio`).

## Transport

- **v1 transport**: `stdio` only (one UTF-8 JSON object per line, max frame size `4 MiB`).
- Stdout carries protocol envelopes exclusively; diagnostics go to stderr.
- Request correlation uses the `id` field; reverse callbacks echo the parent turn `id` plus an incrementing `seq`.

## Lifecycle Ops (Harness → Wrapper)

- `initialize` → `{ initialized: { name, framework, capabilities } }`
  - `capabilities.governance_hooks`: list of enforced inner hooks (`before_tool`, `after_tool`, `before_model`, `after_model`).
- `health` → `{ ok: true }`
- `run` → stream of `event` frames and reverse `call` frames, terminated by `done`, `suspend`, or `failed`.
- `resume` → resumes a suspended `continuation_id` with payload/state, terminated by `done`, `suspend`, or `failed`.
- `cancel` → `{ ok: true }`
- `shutdown` → `{ ok: true }`

## Governance Reverse RPCs (Wrapper → Harness)

- `policy.before_tool`: `{ op, tool, args, call_id, framework, agent_name, session_id }`
  - Reply: `{ decision: "allow" | "deny" | "require_approval", reason?, on_deny?, approval_prompt?, modified_args? }`
- `policy.after_tool`: `{ op, tool, args, result, error, call_id, framework, agent_name, session_id }`
  - Reply: `{ rewritten_result?, drop? }`
- `policy.before_model`: `{ op, provider, model, tools, framework, agent_name, session_id }`
  - Reply: `{ decision: "allow" | "deny", reason?, model_override?, hide_tools?, system_directives? }`
- `policy.after_model`: `{ op, provider, model, input_tokens, output_tokens, text, framework, agent_name, session_id }`
  - Reply: `{ decision: "allow" | "deny", reason?, rewritten_output? }`

## Standard Reverse RPCs (Wrapper → Harness)

- `tool.call`, `approval.request`, `client_tool.request`, `state.get`, `journal.get`, `journal.put`.
