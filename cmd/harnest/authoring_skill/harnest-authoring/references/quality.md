# Code quality

Apply these rules when changing Harnest's own Go, SDK, and Studio source.

- Keep every repository `SKILL.md`, including frontmatter, at 400 words or
  fewer. Move conditional detail into linked references.
- Keep every Go function and method at cyclomatic complexity 10 or below
  (`go tool gocyclo -over 10 cmd engine internal schemas`).
- Add a concise explanatory comment to every new or modified function (including
  test helpers) and to every new or modified decision-logic statement.
- Give every Go source file a doc comment directly above its `package` clause
  whose first sentence states what the file owns.
- Keep shared behavior in one place and separate policy from I/O, transport,
  serialization, and persistence concerns.
- Emit privacy-safe OTEL audit telemetry for durable user or agent runtime
  changes without logging prompts, payloads, credentials, or secrets.
- Run `make quality` and `make test` before completing a Harnest source change.
