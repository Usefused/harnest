// Zero-dependency bidirectional SidecarProtocol v1 NDJSON client for `harnest sidecar`.

import { spawn } from "node:child_process";
import fs from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import readline from "node:readline";
import { fileURLToPath } from "node:url";

export const PROTOCOL_VERSION = 1;

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const require = createRequire(import.meta.url);

/** Check whether candidate points to an executable file on disk. */
function isExecutableFile(candidate) {
  if (!candidate) return false;
  try {
    const st = fs.statSync(candidate);
    if (!st.isFile()) return false;
    fs.accessSync(candidate, fs.constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

/** Load the stamped sidecar binary path written by offline `harnest sdk install node`, if present. */
function loadStampedBinary() {
  const stampFile = path.join(__dirname, "_sidecar_binary.js");
  if (!fs.existsSync(stampFile)) return "";
  try {
    const raw = fs.readFileSync(stampFile, "utf8");
    const match = raw.match(/DEFAULT_BINARY\s*=\s*(".*")/);
    return match ? JSON.parse(match[1]) : "";
  } catch {
    return "";
  }
}

/** Locate an optional platform npm engine package (`@harnest/engine-<platform>-<arch>`). */
function loadPlatformPackageBinary() {
  const pkgName = `@harnest/engine-${process.platform}-${process.arch}`;
  try {
    const pkgJson = require.resolve(`${pkgName}/package.json`);
    const exeName = process.platform === "win32" ? "harnest.exe" : "harnest";
    const candidate = path.join(path.dirname(pkgJson), "bin", exeName);
    return isExecutableFile(candidate) ? candidate : "";
  } catch {
    return "";
  }
}

/** Search PATH for a `harnest` executable without spawning a shell. */
function findOnPath() {
  const names = process.platform === "win32" ? ["harnest.exe", "harnest.cmd", "harnest"] : ["harnest"];
  const dirs = String(process.env.PATH || "").split(path.delimiter).filter(Boolean);
  for (const dir of dirs) {
    for (const name of names) {
      const candidate = path.join(dir, name);
      if (isExecutableFile(candidate)) return candidate;
    }
  }
  return "";
}

/** Resolve the sidecar binary: explicit -> HARNEST_BINARY -> stamped install -> platform npm pkg -> PATH. */
export function resolveSidecarBinary(explicit = "") {
  if (explicit && String(explicit).trim()) return String(explicit).trim();
  const envBin = String(process.env.HARNEST_BINARY || "").trim();
  if (envBin) return envBin;
  const stamped = loadStampedBinary();
  if (isExecutableFile(stamped)) return stamped;
  const pkgBin = loadPlatformPackageBinary();
  if (pkgBin) return pkgBin;
  const pathBin = findOnPath();
  if (pathBin) return pathBin;
  throw new Error(
    "Could not locate `harnest` sidecar binary. Run `harnest sdk install node`, set HARNEST_BINARY, or add `harnest` to PATH.",
  );
}

/** Normalize string or array pack arguments into an array of strings. */
function normalizePacks(pack) {
  if (!pack) return [];
  if (Array.isArray(pack)) return pack.filter(Boolean).map(String);
  return [String(pack)];
}

/** Structured error raised when `harnest sidecar` reports an RPC failure or exits unexpectedly. */
export class SidecarError extends Error {
  constructor(code, message) {
    super(`${code}: ${message}`);
    this.name = "SidecarError";
    this.code = code;
    this.detail = message;
  }
}

/** Multiplexed stdio NDJSON client talking to `harnest sidecar`. */
export class SidecarClient {
  constructor(options = {}) {
    this.packs = normalizePacks(options.pack);
    this.explicitBinary = options.binary || "";
    this.cwd = options.cwd || undefined;
    this.env = options.env || undefined;
    this.onCall = options.onCall || null;

    this.proc = null;
    this.rl = null;
    this.seq = 0;
    this.pending = new Map();
    this.eventHandlers = new Map();
    this.stderrTail = [];
  }

  /** Replace the handler invoked for reverse `unit.invoke` calls from Go. */
  setCallHandler(handler) {
    this.onCall = handler;
  }

  /** Spawn the sidecar subprocess lazily if not already running. */
  async start() {
    if (this.proc && this.proc.exitCode === null) return;
    const bin = resolveSidecarBinary(this.explicitBinary);
    const args = ["sidecar"];
    for (const p of this.packs) args.push("--governance", p);
    if (this.cwd) args.push("--cwd", String(this.cwd));
    const env = this.env ? { ...process.env, ...this.env } : process.env;
    const proc = spawn(bin, args, {
      cwd: this.cwd,
      env,
      stdio: ["pipe", "pipe", "pipe"],
    });
    this.proc = proc;
    this.stderrTail = [];

    // Capture recent stderr lines for clearer diagnostics on unexpected termination.
    proc.stderr.setEncoding("utf8");
    proc.stderr.on("data", (chunk) => {
      for (const line of String(chunk).split(/\r?\n/)) {
        if (!line) continue;
        this.stderrTail.push(line);
        if (this.stderrTail.length > 20) this.stderrTail.shift();
      }
    });

    const rl = readline.createInterface({ input: proc.stdout, crlfDelay: Infinity });
    this.rl = rl;
    rl.on("line", (line) => {
      this._handleLine(line);
    });
    proc.on("close", (code, signal) => {
      const suffix = this.stderrTail.length ? ` (${this.stderrTail.slice(-3).join(" | ")})` : "";
      this._failPending(`sidecar exited (code=${code}, signal=${signal})${suffix}`);
      this.proc = null;
      this.rl = null;
    });
  }

  /** Send one SidecarProtocol request and await its result while forwarding live stream events. */
  async request(op, params = {}, options = {}) {
    await this.start();
    const reqId = `req_${++this.seq}`;
    return new Promise((resolve, reject) => {
      this.pending.set(reqId, { resolve, reject });
      if (typeof options.onEvent === "function") {
        this.eventHandlers.set(reqId, options.onEvent);
      }
      this._writeEnvelope({ v: PROTOCOL_VERSION, id: reqId, op, params }).catch((err) => {
        this.pending.delete(reqId);
        this.eventHandlers.delete(reqId);
        reject(err);
      });
    });
  }

  /** Perform the sidecar.hello handshake and return active Pack metadata and Pack tools. */
  async hello() {
    return (await this.request("sidecar.hello")) || {};
  }

  /** Gracefully terminate the sidecar subprocess and reject any remaining pending requests. */
  async close() {
    const proc = this.proc;
    if (!proc) return;
    try {
      await this._writeEnvelope({ v: PROTOCOL_VERSION, id: "shutdown", op: "sidecar.shutdown" });
    } catch {
      // Ignore write failures when shutting down an already-closed pipe.
    }
    try {
      proc.stdin.end();
    } catch {
      // Ignore double-close errors.
    }
    await new Promise((resolve) => {
      const timer = setTimeout(() => {
        try {
          proc.kill("SIGTERM");
        } catch {
          // Process may have exited between timer scheduling and kill.
        }
        resolve();
      }, 1500);
      proc.once("close", () => {
        clearTimeout(timer);
        resolve();
      });
    });
    this.rl?.close();
    this.rl = null;
    this.proc = null;
    this._failPending("sidecar client closed");
  }

  /** Write one serialized NDJSON envelope to sidecar stdin. */
  _writeEnvelope(env) {
    return new Promise((resolve, reject) => {
      const proc = this.proc;
      if (!proc || !proc.stdin || proc.stdin.destroyed) {
        reject(new SidecarError("sidecar_closed", "sidecar process is not running"));
        return;
      }
      proc.stdin.write(`${JSON.stringify(env)}\n`, "utf8", (err) => {
        if (err) reject(err);
        else resolve();
      });
    });
  }

  /** Decode and route one NDJSON line emitted by the Go sidecar. */
  _handleLine(raw) {
    const trimmed = String(raw || "").trim();
    if (!trimmed) return;
    let env;
    try {
      env = JSON.parse(trimmed);
    } catch {
      return;
    }
    const id = String(env.id || "");
    // Deliver streaming events without settling the enclosing request promise.
    if (env.event) {
      const handler = this.eventHandlers.get(id);
      if (handler) handler(env.event);
      return;
    }
    // Dispatch reverse unit.invoke callbacks asynchronously so stdin reading stays non-blocking.
    if (env.call) {
      this._handleReverseCall(id, env.call);
      return;
    }
    const waiter = this.pending.get(id);
    if (!waiter) return;
    this.pending.delete(id);
    this.eventHandlers.delete(id);
    if (env.error) {
      waiter.reject(new SidecarError(String(env.error.code || "sidecar_error"), String(env.error.message || "")));
    } else {
      waiter.resolve(env.result);
    }
  }

  /** Execute one outbound Go reverse call and transmit its correlated reply frame. */
  async _handleReverseCall(callId, call) {
    let reply;
    if (typeof this.onCall !== "function") {
      reply = { ok: false, error: { message: "no host unit handler registered" } };
    } else {
      try {
        reply = await this.onCall(call);
      } catch (err) {
        reply = { ok: false, error: { message: err instanceof Error ? err.message : String(err) } };
      }
    }
    try {
      await this._writeEnvelope({ v: PROTOCOL_VERSION, id: callId, reply });
    } catch {
      // Ignore write errors if the sidecar already exited.
    }
  }

  /** Reject all pending requests when the sidecar exits or closes. */
  _failPending(reason) {
    const err = new SidecarError("sidecar_closed", reason);
    for (const waiter of this.pending.values()) waiter.reject(err);
    this.pending.clear();
    this.eventHandlers.clear();
  }
}
