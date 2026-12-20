# Repository guidance

Follow [docs/development.md](docs/development.md) for Harnest source-quality and
verification requirements.

## Implementation guidance

- Add a concise doc comment to every new or modified function (including test
  helpers) and a nearby comment to every new or modified decision-logic
  statement (guards, conditionals, branches, switches, validation paths,
  fallbacks, retries, policy checks, and state transitions) explaining intent,
  rationale, or invariants.
- Keep every Go function in `cmd`, `engine`, `internal`, and `schemas` at
  cyclomatic complexity 10 or below.

## Codebase guide

- `docs/codebase/` is the guide for changing Harnest itself. Keep its pages
  accurate when you move responsibilities between files or areas.
- Every source file needs a comment above its `package` clause (Go) or a
  module docstring (Python) whose first sentence says what the file owns. Run
  `python3 scripts/codebase_map.py` to regenerate `docs/codebase/files.md`.

## Documentation ownership

- Present Harnest as a product built and maintained by Fused. Keep the GitHub
  README heading linked to `https://usefused.com`.
- Canonical public Harnest documentation lives at
  `https://usefused.com/docs/harnest` (`Usefused/mintlify-docs` under
  `harnest/`). Do not add new end-user guides under this repository's `docs/`
  directory.

## Changelog

- Add or update a concise entry under `## Unreleased` in `CHANGELOG.md` for
  externally observable features, fixes, and compatibility changes.

## Skills

- Keep every `SKILL.md` at 400 words or fewer, including YAML frontmatter.
- Move conditional detail, schemas, and extended examples into linked
  `references/` files.
