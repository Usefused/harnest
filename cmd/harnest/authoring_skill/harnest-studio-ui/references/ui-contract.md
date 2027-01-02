# Studio UI contract

## IDE types

Install the type-only package `@harnest/studio-ui` from `studio/ui_sdk` in the Harnest
repository as a development dependency. Import `Activate`, `ViewActivate`, `ServiceActivate`,
or `StudioContext` from `@harnest/studio-ui` with `import type`.
For example, `export const activate: ViewActivate = (studio, host) => { ... }` gives
React/TypeScript code a typed mount container and host API without a runtime dependency.
Use `Activate` when handling both visual and service slots; its host is nullable.
Augment `StudioCommandMap` and `StudioStateMap` for company names; built-in arguments
remain checked. `request<T>(path, method, body)` defaults its response to `unknown`;
`transport` uses a full `/api/...` path. Types do not grant capabilities or validate
server responses. See https://usefused.com/docs/harnest/studio/mods for examples.

## Manifest and ownership

UI belongs to a pack agent, created with `harnest init NAME --pack`. Put a `ui` block in its `studio/studio.yaml`:

```yaml
ui:
  assets: [assets/welcome.html]
  contributions:
    - id: welcome
      title: Team welcome
      slot: welcome
      mode: frame
      entry: assets/welcome.html
      replaces: fused-studio/welcome
      permissions: [state.connection]
```

Every runtime file must be listed under `assets`: HTML, JS, CSS, JSON, or TXT. Paths are relative to `studio/`. Links and traversal are rejected. A company CLI contains only listed files, so build inputs and `node_modules` stay with the author. Edits require restarting Studio.

| Slot | Contract |
| --- | --- |
| `welcome` | One resolved view; default shell shows it with no selected project |
| `workspace.tabs` | Additional views presented as tabs by the default shell |
| `inspector.sections` | Additional sections in the default inspector |
| `shell` | One resolved trusted module implementing the workspace |
| `service` | Trusted module with a null mount container |

Studio puts the agent's name before each `id`, as in `support-agent/welcome`. `replaces` must name a built-in contribution in the same slot. A `welcome` or `shell` contribution always needs it. Missing targets and two contributions with one target stop the build. Built-in IDs are `fused-studio/shell`, `fused-studio/welcome`, and `fused-studio/appearance`. Appearance is a service contribution.

## Themes and layouts

```yaml
ui:
  themes:
    - id: ocean
      title: Ocean
      tokens:
        accent: '#76b7ff'
        accent-ink: '#081729'
        font-ui: 'Inter, sans-serif'
  layouts:
    - id: assistant-first
      title: Assistant first
      order: [inspector, workspace, sidebar]
      hidden: []
```

Merge these fields into an existing `ui` mapping; do not duplicate the YAML key. Common tokens include `bg`, `panel`, `soft`, `hover`, `line`, `text`, `muted`, `accent`, `accent-ink`, `danger`, `font-ui`, `font-code`, `font-size`, `editor-bg`, `editor-gutter`, and `editor-size`. Values are literals, not `url()`, CSS functions, or arbitrary stylesheet syntax. `studio-` token names are reserved.

Order lists all three regions exactly once; `hidden` may include sidebar or inspector. The default shell applies column order on desktop; at 960px or narrower its assistant/inspector uses a collapsible drawer. The first company theme and layout are active until a person chooses another. Appearance selection is per workspace in browser storage: preview, Save, Cancel, and reset. One selected theme overlays bundled tokens. This preference does not automatically theme isolated frames.

## Frames

Frames are sandboxed with scripts but without same-origin access. Embed all CSS and JavaScript directly in the HTML. Network calls and external styles, scripts, and fonts are blocked. Data images are permitted. There is no command bridge.

Listen for a parent `message` whose type is `studio:init`, verify `event.source === parent`, and obtain `event.ports[0]`. Its messages carry `type: studio:state`, `name`, and `value`. Only requested permissions are sent:

- `state.connection`: `connection` value `{ ready }`.
- `state.project`: `project` value `{ id, name, framework }`, or null.

No tokens, source, filesystem paths, or provider credentials are sent. State listeners should handle disconnected or null states.

## Trusted modules

Change `mode` to `module`, use a declared `.js` entry, and export `activate(studio, host)`. Return a cleanup function for listeners, subscriptions, registered commands, and owned views. `ui.styles` lists declared `.css` assets loaded into the shared document. Launch `harnest studio` with `--trust-ui` only when the user has authorized page access for these screens. A company CLI always trusts its own. Without trust, modules and global styles are omitted; frames/themes/layouts remain.

Core context APIs:

- `mountHTML(host, path)` mounts a declared fragment relative to the module.
- `request(path, method?, body?)` and `transport(path, options)` provide authenticated JSON/streaming access relative to `/api/`.
- `state.publish(name, value)` and `state.subscribe(name, listener)` share cloned snapshots.
- `commands.register(id, handler)` and `commands.execute(id, ...args)` supply command routing.
- `slots.register(name, adapter)` lets the shell present `(host, contribution)`.
- `navigation.guard(handler)` registers a synchronous unsaved-change guard.
- `appearance.catalog/current/preview/save/reset` expose appearance controls.

Subscriptions and registrations return disposers. The default shell publishes project/connection and registers `studio.project.create`, `studio.project.refresh`, and `studio.file.open`; a replacement shell must supply any commands its contributions expect. It declares `data-studio-region` regions and `data-studio-slot` containers. Do not assume arbitrary default-shell DOM IDs exist in a replacement.

The shell also publishes `jobs` snapshots and provides `studio.editor.isDirty`, `studio.jobs.run(body)`, `studio.notice(message)`, and `studio.proposal.review(projectId, proposal)`. Job submission returns a job; observe its terminal state. Proposal review presents proposed changes without applying them automatically. These interfaces are for trusted modules, not frame permissions.

## Validation and recovery

```sh
harnest studio                # in the folder of the pack agent
harnest compile . --output ./dist/acme
```

Studio checks every declaration at startup and prints the one that is wrong; `harnest compile` stops on it. Neither executes modules. Use `acme studio` in an empty folder to test the welcome page. Test `?safe-ui=1` to restore the built-in UI while preserving the company's resources. Public reference: https://usefused.com/docs/harnest/studio/mods
