# Conformance suite

Every language library builds a conformance binary that declares the units
below with the library's public API, then runs `cases.json` against it in both
`exec` and `serve` mode. The Python runner is
`tests/python/test_compiled_unit_conformance.py`.

## Units the binary must declare

| Name | Kind | Behaviour |
| --- | --- | --- |
| `calls_host` | tool | Input `{tool: string, text: string}`. Calls tool `tool` through Harnest with input `{text}` and returns `{"result": <reply>}`; when the call fails it returns `{"error": <message>, "kind": <kind>}` |
| `echo` | tool | Description `Echo the text back.` Input `{text: string}` (required). Returns `{"echo": text}` |
| `needs_approval` | tool | Input `{amount: integer}`. Over 100 it suspends with message `Approve <amount>?` and state `{"amount": amount}`; otherwise returns `{"status": "ok", "amount": amount}`. On resume it returns `{"status": "approved", "amount": amount}` or `{"status": "declined"}` |
| `fails` | tool | Input `{retryable: bool}`. Fails with message `requested failure` and the given `retryable` |
| `panics` | tool | Crashes inside the handler (Go `panic`, a thrown exception, …). The library must still answer with `failed` |
| `queue_receipt` | task | Queue `billing`, `max_retries` 2. Input `{order_id: string}`. Returns `{"queued": true}` with effect `defer_task` → `send_receipt` with `{"order_id": order_id}` |
| `nightly` | cron | Schedule `0 2 * * *`. Returns `{"ran": true}` |

## Matching rules

An `expect` value matches a response when every key in an expected object is
present with a matching value (extra keys are allowed), arrays match
element by element with equal length, and scalars are equal. Two special
objects relax this: `{"$contains": "text"}` matches a string containing the
text, and `{"$present": true}` matches any value.

## Calls back into Harnest

A case with a `host` list expects the unit to call back mid-call. Runners
answer each `call` message in order: they check it against the step's `call`
with the rules above, then send `{"v": 1, "id": <request id>, "reply": {"seq":
<call seq>, ...step.reply}}`. Runners keep stdin open until every case has its
final response, in both modes.

## Lifecycle steps

`step_cases.json` covers the `register` functions of the Go, Python and
JavaScript libraries. Each library's test registers the same project: every
step listed as a unit in `features` is replaced by a function with the behaviour
that the cases show, and the others are left out. The compiled `features` and
`modelRoles` must equal the file in every language, and the cases must pass
with the same matching rules. Inputs and results follow
`schemas/lifecycle-steps.schema.json`.
