// Exercise the shipped Playground picker with browser-like files and recording HTTP handlers.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { runInNewContext } from "node:vm";

const source = readFileSync(new URL("../../internal/playground/attachments.js", import.meta.url), "utf8");

/** Provide the small DOM surface the picker uses without adding a browser dependency to make quality. */
class Element {
  children = [];
  listeners = {};
  /** Register a picker or chip action for the test to invoke. */
  addEventListener(name, callback) { this.listeners[name] = callback; }
  /** Store accessibility metadata alongside the rendered file labels. */
  setAttribute(key, value) { this[key] = value; }
  /** Append child elements in browser order. */
  append(...items) { this.children.push(...items); }
  /** Replace previously rendered chips. */
  replaceChildren(...items) { this.children = items; }
  /** Allow the picker to take focus after removal. */
  focus() {}
}

/** Load the production picker with one selected session and record raw uploads and rollbacks. */
function setup() {
  const nodes = { "#file-input": new Element(), "#attach-files": new Element(), "#attachments": new Element() };
  const requests = [], removed = [];
  const sandbox = {
    document: {
      /** Bind production selectors to their corresponding controls. */
      querySelector(id) { return nodes[id]; },
      /** Provide independent DOM nodes for each new file chip. */
      createElement() { return new Element(); },
    },
    runtime: {}, ui: { token: { value: "test" } }, endpoints: { sessions: "/sessions" },
    /** Supply a session that must be escaped when building the upload URL. */
    async ensureSession() { return "file session"; },
    /** Keep uploads bound to the submitting user. */
    selectionMatches(id, token) { return id === "file session" && token === "test"; },
    /** Retain the original credentials for cleanup. */
    requestHeaders() { return { Authorization: "Bearer test" }; },
    /** Ignore visual progress in the headless fixture. */
    setStatus() {},
    /** Record each file as the browser would upload it, rejecting the sample empty file. */
    async api(path, options) {
      requests.push({ path, ...options });
      // An empty file simulates a 415 response after earlier uploads succeeded.
      if (!options.body.size) throw new Error("empty upload");
      return Response.json({ assetId: "asset_" + requests.length, mediaType: options.headers["Content-Type"], filename: options.body.name });
    },
    /** Capture any DELETEs emitted during rollback. */
    async fetch(path, options) { removed.push({ path, ...options }); },
  };
  const picker = runInNewContext(source + "\nharnestAttachments", sandbox);
  picker.configure({ endpoints: { assets: "/sessions/{sessionId}/assets" }, entrypoint: { kind: "agent" } });
  return { picker, input: nodes["#file-input"], attach: nodes["#attach-files"], list: nodes["#attachments"], requests, removed };
}

// Verify selection, removal and assembly of the actual file-only submission.
test("Playground sends raw files once and submits the returned IDs", async function submitFiles() {
  const { picker, input, attach, list, requests } = setup();
  assert.equal(attach.hidden, false);
  const csv = new File(["secret,123"], "café.csv", { type: "text/csv" });
  input.files = [new File(["skip"], "skip.txt"), csv];
  input.listeners.change();
  assert.equal(list.children.length, 2);
  list.children[0].children[2].listeners.click();
  assert.equal(list.children[0].children[0].textContent, csv.name);
  assert.equal(requests.length, 0);
  const content = await picker.prepare("");
  assert.equal(requests.length, 1);
  assert.equal(requests[0].path, "/sessions/file%20session/assets");
  assert.equal(requests[0].body, csv);
  assert.match(requests[0].headers["Content-Disposition"], /caf%C3%A9.csv/);
  assert.deepEqual(JSON.parse(JSON.stringify(content)), [{ type: "file", assetId: "asset_1", mediaType: "text/csv", filename: csv.name }]);
  picker.clear();
  assert.equal(picker.hasFiles(), false);
  assert.equal(list.hidden, true);
  assert.equal(await picker.prepare("plain text"), "plain text");
});

// Verify an incomplete batch never sends partial content and can be fixed without reselecting files.
test("Playground rolls back a partial batch and retains the draft for retry", async function retryFiles() {
  const { picker, input, list, removed } = setup();
  input.files = [new File(["keep"], "first.txt"), new File([], "empty.bin")];
  input.listeners.change();
  await assert.rejects(picker.prepare("read"), /empty upload/);
  assert.equal(removed[0].method, "DELETE");
  assert.equal(removed[0].path, "/sessions/file%20session/assets/asset_1");
  assert.equal(removed[0].headers.Authorization, "Bearer test");
  assert.equal(list.children.length, 2);
  list.children[1].children[2].listeners.click();
  const content = await picker.prepare("read");
  assert.equal(content[0].text, "read");
  assert.equal(content[1].assetId, "asset_3");
  assert.equal(content[1].mediaType, "application/octet-stream");
});
