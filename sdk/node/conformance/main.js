// Serves the conformance units so the shared fixtures can run against the JavaScript library.

import { run } from "../index.js";
import { units } from "./units.js";

// The fixed app description describe.app returns when HARNEST_CONFORMANCE_APP=fixture;
// it must match sdk/protocol/conformance/app_cases.json.
function fixtureApp() {
  return {
    apiVersion: "harnest.dev/ir/v1",
    metadata: { name: "conformance_app" },
    entrypoint: { kind: "agent", id: "root" },
    models: { default: { provider: "openai", model: "gpt-4o", apiKeyEnv: "OPENAI_API_KEY", apiStyle: "chat_completions" } },
    agents: { root: { name: "root", model: "default", tools: ["echo"] } },
    capabilities: {
      phases: ["before_model"], modelLifecycles: [], sessionStore: false, protectedStateKeys: [],
      assetStore: false, memoryStore: false, durabilityStore: false, customStores: [],
      credentialProvider: false, skillSources: [], httpRoutes: [], outputPolicy: null, feedbackConfig: null,
      telemetryExporter: false, resources: [], sandboxProviders: [],
    },
  };
}

// Only the provider suite opts in; the default suite proves unit-only workers report app: null.
const options = process.env.HARNEST_CONFORMANCE_APP === "fixture" ? { appDescription: fixtureApp } : {};
await run(units, options);
