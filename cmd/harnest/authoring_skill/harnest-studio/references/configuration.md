# Studio launch and company configuration

## Launch and validate

```sh
harnest studio                      # in the folder of the pack agent, to try the setup
harnest compile . --output ./dist/acme
acme studio                         # what teams run; loads the setup in any folder
```

The workspace must exist. Both an agent root and a directory containing agents are supported. `--workspace` selects another folder and `--port` a loopback port. Check `--help` when working with an older installed release rather than inventing unsupported flags.

The setup lives in the `studio/` folder of an agent created with `harnest init NAME --pack`. `studio/studio.yaml` describes it, and its name, version and title are those of the agent. Studio reads only `studio.yaml` and the files it names, at startup. A minimal settings file is:

```yaml
builder:
  model: openai/company-coding-model
  api_base: https://ai.company.example/v1
  api_key_env: COMPANY_AI_KEY
  timeout: 240
  max_tokens: 12000
```

Replace example model and endpoint values with the team's actual service. Only set fields the team needs. `api_key_env` is a variable name, not `${NAME}` interpolation and not the credential itself. Do not print resolved credentials. Standard provider environment variables remain usable without a builder-specific key.

## Precedence and TLS

Explicit local environment settings override the setup:

| Setup field | Environment override |
| --- | --- |
| `model` | `HARNEST_BUILDER_MODEL` |
| `api_base` | `HARNEST_BUILDER_API_BASE` |
| `api_key_env` lookup | `HARNEST_BUILDER_API_KEY` (actual secret value) |
| `ca_bundle` | `HARNEST_BUILDER_CA_BUNDLE` (local PEM path) |
| `timeout` | `HARNEST_BUILDER_TIMEOUT_SECONDS` |
| `max_tokens` | `HARNEST_BUILDER_MAX_TOKENS` |

Request model and budget selections override launch defaults. Timeout is 1–1800 seconds; output budget is 1–131072 tokens. Defaults are 120 seconds and 12000 tokens. `api_base` must not contain embedded credentials or query parameters.

An optional `ca_bundle: certificates/company-ca.pem` snapshots trusted PEM certificates. A local CA override replaces that bundle. Include all required CAs, retain hostname/certificate verification, and never put a private key in the setup. This is server trust, not an mTLS client identity.

## Project resources

`resources` entries use `id`, `kind`, `title`, and a `files` mapping from **destination in the agent** to **source in the `studio/` folder**. Supported kinds are `component`, `extension`, `agent-skill`, `builder-skill`, `profile`, `service`, `template`, and `bundle`.

- A `template` starts a new agent in `acme studio`: the original, with the files of the template added. Teams can also add it to an agent they already have. Its `config.yaml` only fills in settings that the original leaves empty.
- `harnest compile` adds every resource to a new agent and stops when one changes the original. No resource can bring instructions, extensions, lifecycle hooks, or files that the pack already has.
- Profiles alone use `config` overlays for agent `config.yaml`; they do not configure Studio's builder.
- Bundles use `includes` instead of `files` or `config`.
- Builder skills contain Markdown guidance. Agent Skills remain agent-owned runtime resources.
- Installation is a reviewed project change through Studio. Loading a catalog does not install or execute its files.

## Recover

Screens that run JavaScript, stylesheets and `builder` settings work for the author only with `--trust-ui`. A company CLI trusts its own.

When the setup has a mistake, `harnest studio` prints it and starts without the setup. In the browser, `?safe-ui=1` (the "Restore default UI" link) keeps the company's resources and builder settings and restores the built-in screens.
