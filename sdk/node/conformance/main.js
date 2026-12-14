// Serves the conformance units so the shared fixtures can run against the JavaScript library.

import { run } from "../index.js";
import { units } from "./units.js";

await run(units);
