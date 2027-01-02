// Types for @harnest/sdk: Harnest agents, tools, tasks, cron jobs, lifecycle hooks and the embedded Runtime.

/** A JSON Schema describing a unit's input. The top level must be an object. */
export interface JSONSchema {
  type?: "object" | "string" | "integer" | "number" | "boolean" | "array" | "null";
  description?: string;
  properties?: Record<string, JSONSchema>;
  required?: readonly string[];
  items?: JSONSchema;
  enum?: readonly unknown[];
  minimum?: number;
  maximum?: number;
  minLength?: number;
  maxLength?: number;
  minItems?: number;
  maxItems?: number;
  [keyword: string]: unknown;
}

/** One input field, made by an s.* builder. Required unless .optional(). */
export interface Field<T, Optional extends boolean = false> {
  readonly schema: JSONSchema;
  readonly isOptional: Optional;
  /** Let callers leave this field out. */
  optional(): Field<T, true>;
  /** Set the description the model reads. */
  describe(text: string): Field<T, Optional>;
  /** Smallest value (numbers), length (strings), or item count (arrays). */
  min(limit: number): Field<T, Optional>;
  /** Largest value (numbers), length (strings), or item count (arrays). */
  max(limit: number): Field<T, Optional>;
}

/** An object field made by s.object(); keeps its fields for type inference. */
export interface ObjectField<S extends Shape, Optional extends boolean = false> extends Field<Infer<S>, Optional> {
  readonly shape: S;
  optional(): ObjectField<S, true>;
  describe(text: string): ObjectField<S, Optional>;
}

/** Input fields by name, as passed to tool({ input }) or s.object(). */
export type Shape = { readonly [name: string]: Field<unknown, boolean> };

type ValueOf<F> = F extends Field<infer T, boolean> ? T : never;
type RequiredNames<S extends Shape> = { [K in keyof S]: S[K] extends Field<unknown, false> ? K : never }[keyof S];
type OptionalNames<S extends Shape> = Exclude<keyof S, RequiredNames<S>>;
type Flatten<T> = { [K in keyof T]: T[K] } & {};

/** The TypeScript type of the input described by a shape. */
export type Infer<S extends Shape | Field<unknown, boolean>> = S extends Field<infer T, boolean>
  ? T
  : S extends Shape
    ? Flatten<{ [K in RequiredNames<S>]: ValueOf<S[K]> } & { [K in OptionalNames<S>]?: ValueOf<S[K]> }>
    : never;

/** Builders for input fields. Each produces standard JSON Schema for Harnest. */
export const s: {
  string(description?: string): Field<string>;
  number(description?: string): Field<number>;
  integer(description?: string): Field<number>;
  boolean(description?: string): Field<boolean>;
  enum<const Values extends readonly (string | number)[]>(
    values: Values,
    description?: string,
  ): Field<Values[number]>;
  array<Item extends Field<unknown, boolean>>(items: Item, description?: string): Field<ValueOf<Item>[]>;
  object<S extends Shape>(shape: S, description?: string): ObjectField<S>;
  /** A field from raw JSON Schema; give its TypeScript type as a type argument. */
  schema<T = unknown>(schema: JSONSchema): Field<T>;
};
export function isField(value: unknown): value is Field<unknown, boolean>;

/** Placeholder emitted whenever a Credential is formatted or serialized to JSON. */
export const REDACTED_CREDENTIAL_VALUE: "[REDACTED]";

/** Opaque wrapper around a resolved secret value so logs and JSON never expose it. */
export declare class Credential {
  constructor(raw: unknown);
  reveal(): string;
  toString(): string;
  toJSON(): string;
}

/** Opaque mid-call pause marker returned from ctx.requestApproval() inside run(). */
export declare class Suspension {
  readonly message: string;
  readonly state: unknown;
  constructor(message: string, state?: unknown);
}

/** One call's identity, deadline, and requested effects. Read configuration and secrets from process.env. */
export interface Ctx {
  /** The Harnest agent run this call belongs to; shared by every call in the run. */
  readonly invocationId: string;
  /** Unique to this call. Use it as an idempotency key with other services. */
  readonly callId: string;
  /** The conversation session owning this call. */
  readonly sessionId: string;
  modelDelta(text: string, type?: "text.delta" | "reasoning.delta"): Promise<void>;
  /** The executing framework name when supplied by the host. */
  readonly framework: string;
  /** The name of the agent currently executing this unit. */
  readonly agentName: string;
  /** The delegating parent agent name for subagent calls. */
  readonly parentAgentName: string;
  /** Nested subagent depth (0 for the root agent). */
  readonly depth: number;
  /** Whether this call executes in the top-level root agent. */
  readonly isRoot: boolean;
  /** Replay-stable key for this call. */
  readonly idempotencyKey: string;
  /** Shallow copy of host-supplied invocation metadata. */
  readonly metadata: Record<string, unknown>;
  /** The user or system the call runs for, when known. */
  readonly principal: string | null;
  /** Aborts when Harnest's deadline for the call passes. Pass it to fetch(). */
  readonly signal: AbortSignal;
  /** Write one log line; Harnest collects it with the call. */
  log(level: "debug" | "info" | "warning" | "error", message: string): void;
  /** Queue a task (JS, Go, or Python, by file name) after this call succeeds. */
  deferTask(task: string, input?: Record<string, unknown>): void;
  /** Pause a tool until a human decides. Return the result from run(). */
  requestApproval(message: string, state?: unknown): Suspension;
  /** Ask an inline responder for a decision. */
  requestApprovalLive(message: string, options?: { input?: Record<string, unknown>; state?: unknown }): Promise<{approved: boolean; reason?: string}>;
  /** Call any of the agent's tools (Python, Go, or JS) through Harnest; approvals still apply. */
  readonly tools: {
    call<Result = unknown>(name: string, input?: Record<string, unknown>): Promise<Result>;
  };
  /** The agent's sandboxes by name, as Python's context.sandboxes. */
  readonly sandboxes: { readonly [name: string]: Sandbox };
  /**
   * A custom store by name, as Python's context.storage(name). Calling a method
   * runs it on the store with the arguments as keyword arguments, and resolves
   * to its JSON-serialised result.
   */
  storage(name: string): Store;
  /** Public and server-private session state helpers. */
  readonly lease: SessionLease;
  startSubagent(name: string, timeoutSeconds?: number): Promise<ChildAgent>;
  readonly state: SessionStateHelper;
  /** Durable session-scoped journal read/write helpers. */
  readonly journal: JournalHelper;
  /** Principal-scoped credential resolution with optional OAuth/provider scopes. */
  readonly credentials: CredentialsHelper;
  /** Binary asset storage helpers. */
  readonly assets: AssetsHelper;
  /** Bounded custom UI event emitter (<= 64 KiB JSON). */
  readonly ui: { emit(event: Record<string, unknown>): Promise<unknown> };
  /** Progressive-disclosure skill listing, loading, and learning helpers. */
  readonly skills: SkillsHelper;
  /** Scoped long-term memory search and write helpers. */
  readonly memory: MemoryHelper;
  /** Invoke tools, resources, and prompts on a named MCP server. */
  mcp(server: string): MCPHelper;
  /** Bind a reusable task without dispatching it. */
  readonly tasks: {
    create(options: {
      name: string;
      target: TaskTarget;
      arguments?: Record<string, unknown>;
      durable?: boolean;
      max_retries?: number;
      idempotency_key?: string;
    }): Promise<TaskHandle>;
    defer(task: string, input?: Record<string, unknown>, options?: { queue?: string; delay_ms?: number }): Promise<{ task_id: string }>;
  };
  /** Schedule a task handle, task ID, task object or worker-local callback using five-field UTC cron. */
  readonly cron: {
    create(options: {
      name: string;
      target: TaskTarget | TaskHandle;
      schedule: string;
      arguments?: Record<string, unknown>;
      prompt?: string;
      max_runs?: number;
      max_consecutive_failures?: number;
    }): Promise<{ id: string; status: string; ephemeral?: boolean }>;
  };
  /** Fetch an invocation-scoped resource by name. */
  resource<Result = unknown>(name: string): Promise<Result>;
  /** Invoke a client-hosted tool via client_tool.request. */
  clientTool<Result = unknown>(name: string, input?: Record<string, unknown>): Promise<Result>;
}

/** A reusable task's opaque, session-bound reference. */
export interface TaskHandle {
  readonly task_id: string;
  run(): Promise<unknown>;
  readonly name: string;
  readonly durable: boolean;
}

/** A deployed task or a local callback in a serving worker. */
export type TaskTarget = string | TaskDefinition | ((ctx: Ctx, args: Record<string, unknown>) => Awaitable<unknown>);

/** Public and server-private session state operations. */
export interface SessionSnapshot {
  id: string;
  state: Record<string, unknown> | null;
  server_state: Record<string, unknown> | null;
}

export interface SessionLease {
  /** Read the active lease without mutating the session. */
  snapshot(): Promise<SessionSnapshot>;
  /** Merge public state while rejecting protected keys. */
  patchState(data: Record<string, unknown>): Promise<SessionSnapshot>;
  /** Replace public state while preserving runtime keys. */
  replaceState(data: Record<string, unknown>): Promise<SessionSnapshot>;
  /** Replace the application data visible to the caller. */
  replaceApplicationData(data: Record<string, unknown>): Promise<SessionSnapshot>;
  /** Merge server-side state under the active lease. */
  patchServerState(data: Record<string, unknown>): Promise<SessionSnapshot>;
  /** Replace the trusted server-side state. */
  replaceServerState(data: Record<string, unknown>): Promise<SessionSnapshot>;
}

export interface ChildAgent {
  run(input: unknown, state?: Record<string, unknown>): Promise<EmbeddedRunResult>;
  resume(payload: Record<string, unknown>, state?: Record<string, unknown>): Promise<EmbeddedRunResult>;
  close(): Promise<void>;
}

export interface SessionStateHelper {
  namespace(prefix: string): SessionStateHelper;
  get<Result = unknown>(key?: string): Promise<Result>;
  set(key: string, value: unknown): Promise<unknown>;
  update(updates: Record<string, unknown>): Promise<unknown>;
  delete(key: string): Promise<unknown>;
  serverGet<Result = unknown>(key: string): Promise<Result>;
  serverSet(key: string, value: unknown): Promise<unknown>;
  serverDelete(key: string): Promise<unknown>;
  serverSnapshot(): Promise<Record<string, unknown>>;
}

/** Durable key-value journal operations. */
export interface JournalHelper {
  get<Result = unknown>(key: string): Promise<Result>;
  put(key: string, value: unknown): Promise<unknown>;
}

/** Credential resolution helpers supporting explicit scope lists. */
export interface CredentialsHelper {
  get<Result = unknown>(name: string, options?: { scopes?: readonly string[] }): Promise<Result>;
  resolve(name: string, options?: { scopes?: readonly string[] }): Promise<Credential>;
}

/** Binary asset storage operations. */
export interface AssetsHelper {
  put<Result = unknown>(filename: string, mimeType: string, data: Uint8Array | string): Promise<Result>;
  get<Result = unknown>(assetId: string): Promise<Result>;
  stat<Result = unknown>(assetId: string): Promise<Result>;
  delete(assetId: string): Promise<unknown>;
  url(assetId: string, ttlSeconds?: number): Promise<unknown>;
}

/** Progressive-disclosure skill helpers. */
export interface SkillsHelper {
  list<Result = unknown>(): Promise<Result>;
  load<Result = unknown>(id: string, version?: string): Promise<Result>;
  loadResource<Result = unknown>(id: string, path: string): Promise<Result>;
  recordOutcome(successful: boolean): Promise<unknown>;
  propose(name: string, reason?: string): Promise<unknown>;
}

/** Long-term scoped memory helpers. */
export interface MemoryHelper {
  search<Result = unknown>(scope: string, prefix?: string, limit?: number): Promise<Result>;
  store(scope: string, key: string, value: unknown): Promise<unknown>;
}

/** MCP server helper bound to one named server. */
export interface MCPHelper {
  call<Result = unknown>(tool: string, args?: Record<string, unknown>): Promise<Result>;
  readResource<Result = unknown>(uri: string): Promise<Result>;
  getPrompt<Result = unknown>(name: string, args?: Record<string, unknown>): Promise<Result>;
}

/** One of the agent's sandboxes. */
export interface Sandbox {
  run(code: string, options?: { files?: readonly SandboxFile[] }): Promise<SandboxResult>;
}

/** A file passed to or produced by a sandbox; content is base64. */
export interface SandboxFile {
  name: string;
  content_base64: string;
  mime_type?: string;
}

export interface SandboxResult {
  status: "succeeded" | "failed" | "timed_out" | "output_limit_exceeded" | "cancelled";
  exit_code: number | null;
  stdout: string;
  stderr: string;
  files: SandboxFile[];
}

/** Methods of a custom store, called through Harnest. */
export type Store = {
  readonly [method: string]: <Result = unknown>(args?: Record<string, unknown>) => Promise<Result>;
};

/** A call back into Harnest failed. */
export class HostError extends Error {
  /** not_found, denied, error, unavailable, or cancelled. */
  readonly kind: string;
  /** The operation that failed, such as "tool.call". */
  readonly op: string;
}

/** Returned by Ctx.requestApproval. */
export interface Suspension {
  readonly message: string;
  readonly state: unknown;
}

/** The human decision delivered to onResume. */
export interface Resumption<State = unknown> {
  readonly approved: boolean;
  readonly reason: string;
  readonly state: State;
}

type Result = unknown;
type Awaitable<T> = T | Promise<T>;

interface CommonMeta {
  /** Optional explicit unit name when declared inline inside agent.ts or graph. */
  name?: string;
  /** What the unit does. Models read this for tools. */
  description: string;
  /** Harnest stops a call that runs longer than this. */
  durable?: boolean;
  timeoutSeconds?: number;
}

interface Common<Input> extends CommonMeta {
  run(ctx: Ctx, input: Input): Awaitable<Result | Suspension>;
}

/** Input as s.* fields (required unless .optional()) or an s.object(...). */
interface FieldInput<S extends Shape> {
  input: S | ObjectField<S>;
}

/** Input as a raw JSON Schema object; give the TypeScript type as a type argument. */
interface SchemaInput {
  input?: JSONSchema;
}

interface ToolOptionsBase<Input, State> extends CommonMeta {
  /** Ask a human before every call. Placeholders such as {order_id} use the input. */
  approval?: string;
  /** After a denial of approval, tell the model (the default) or end the run. */
  onDeny?: "tell_model" | "end_run";
  /** Agent Runtime Principal permission required to expose and run this tool. */
  permission?: string;
  /** Canned confirmation message returned to the model after client-collected private input. */
  privateInputResponse?: string;
  outputSchema?: Record<string, unknown>;
  /** TTL in seconds for pending human approval waits on this tool. */
  approvalTimeoutSeconds?: number;
  /** TTL in seconds for pending client-tool waits on this tool. */
  clientToolTimeoutSeconds?: number;
  /** Handle the decision after run() returned ctx.requestApproval(...). */
  onResume?(ctx: Ctx, decision: Resumption<State>): Awaitable<Result>;
}

export type ToolOptions<Input, State> =
  | (ToolOptionsBase<Input, State> & {
      /** Mark this tool as executed by the client/browser session. */
      clientTool?: false;
      /** Mark this tool as collecting one-shot private input excluded from durable history. */
      privateInput?: false;
      run(ctx: Ctx, input: Input): Awaitable<Result | Suspension>;
    })
  | (ToolOptionsBase<Input, State> &
      (
        | {
            /** Mark this tool as executed by the client/browser session. */
            clientTool: true;
            /** Mark this tool as collecting one-shot private input excluded from durable history. */
            privateInput?: boolean;
          }
        | {
            /** Mark this tool as executed by the client/browser session. */
            clientTool?: boolean;
            /** Mark this tool as collecting one-shot private input excluded from durable history. */
            privateInput: true;
          }
      ) & {
        /** Optional stub; client-hosted and private-input tools execute on the client. */
        run?(ctx: Ctx, input: Input): Awaitable<Result | Suspension>;
      });

export interface HookOptions<Input> extends Common<Input> {}

export interface TaskOptions<Input> extends Common<Input> {
  queue?: string;
  maxRetries?: number;
}

/** Each job has either a fixed expression or explicit authorization for dynamic scheduling. */
export type CronOptions = (
  | { schedule: string; dynamic?: false; agentManaged?: false }
  | { dynamic: true; schedule?: never; agentManaged?: boolean }
) & {
  description: string;
  queue?: string;
  maxRetries?: number;
  durable?: boolean;
  timeoutSeconds?: number;
  run(ctx: Ctx): Awaitable<Result>;
};

/** A declared unit. Default-export it from its file. */
export interface UnitDefinition {
  readonly kind: "tool" | "task" | "cron" | "hook";
}

/**
 * Declare a model-callable tool. With s.* fields the input type is inferred.
 * onResume's state defaults to the input type, the usual thing to save with
 * ctx.requestApproval(message, input); annotate the decision parameter to use
 * another type.
 */
export function tool<S extends Shape, State = Infer<S>>(
  options: ToolOptions<Infer<S>, State> & FieldInput<S>,
): UnitDefinition;
/** Declare a tool whose whole input is one field, such as a generated model. */
export function tool<Input extends object, State = Input>(
  options: ToolOptions<Input, State> & { input: Field<Input> },
): UnitDefinition;
export function tool<Input = Record<string, unknown>, State = unknown>(
  options: ToolOptions<Input, State> & SchemaInput,
): UnitDefinition;
/** Declare a queued task. With s.* fields the input type is inferred. */
export interface TaskDefinition<Input = Record<string, unknown>> extends UnitDefinition {
  readonly kind: "task";
  run(ctx: Ctx, input: Input): Awaitable<Result>;
}
export function task<S extends Shape>(options: TaskOptions<Infer<S>> & FieldInput<S>): TaskDefinition<Infer<S>>;
export function task<Input extends object>(options: TaskOptions<Input> & { input: Field<Input> }): TaskDefinition<Input>;
export function task<Input = Record<string, unknown>>(options: TaskOptions<Input> & SchemaInput): TaskDefinition<Input>;

/** Declare a fixed UTC schedule. */
export function cron(options: CronOptions): UnitDefinition;
/** Declare a private host-invoked lifecycle hook (never exposed to the model). */
export function hook<S extends Shape>(options: HookOptions<Infer<S>> & FieldInput<S>): UnitDefinition;
export function hook<Input extends object>(options: HookOptions<Input> & { input: Field<Input> }): UnitDefinition;
export function hook<Input = Record<string, unknown>>(options: HookOptions<Input> & SchemaInput): UnitDefinition;

/** Throw for temporary failures such as timeouts or rate limits. */
export class RetryableError extends Error {
  readonly retryable: true;
}
export function retryable(error: unknown): RetryableError;

/** Options for run(). */
export interface RunOptions {
  /**
   * Answers describe.app with the whole app (AppDescription in sdk/protocol/PROTOCOL.md).
   * Return null for none. Never include secret values; name environment variables only.
   */
  appDescription?: () => Record<string, unknown> | null | Promise<Record<string, unknown> | null>;
}

/** Called by Harnest's generated entry module. */
export function run(units: ReadonlyArray<readonly [string, UnitDefinition]>, options?: RunOptions): Promise<void>;
export function isUnit(value: unknown): value is UnitDefinition;

export const START: "START";
export const END: "END";
export const LIFECYCLE_PHASES: ReadonlySet<LifecyclePhase>;

export interface ModelDefinition {
  readonly name: string;
  toIR(): Record<string, unknown>;
}

import type { OutputPolicy, PortableAgentOptions, PortableModelOptions, RuntimeOptions } from "./portable.js";
export type * from "./portable.js";
export type ScheduledTarget = {
  queue?: string;
  durable?: boolean;
  timeoutSeconds?: number;
} & (
  | { dynamic: true; agentManaged?: boolean; agentTurn: true; maxRetries?: 0 }
  | { task: string; schedule: string; maxRetries?: number }
  | { task: string; dynamic: true; agentManaged?: boolean; maxRetries?: number }
);
export function configureApp(options: { runtime?: RuntimeOptions; crons?: Record<string, ScheduledTarget> } & Partial<Record<"mcpServers" | "remoteAgents" | "extensions" | "sandboxes" | "skills" | "dataModels", Record<string, unknown>>>): void;
export interface ModelOptions extends PortableModelOptions {
  name?: string;
  provider?: string;
  model?: string;
  apiStyle?: string;
  baseUrlEnv?: string;
  apiKeyEnv?: string;
  modelEnv?: string;
  temperature?: number;
  maxOutputTokens?: number;
  baseUrl?: string;
  /** Header names mapped to environment variable names or `${NAME}` templates. */
  headersEnv?: Record<string, string>;
  /** Certificate files for a model behind a private network. */
  caFile?: string;
  certFile?: string;
  keyFile?: string;
}

export interface AgentDefinition {
  readonly name: string;
  readonly description?: string;
  toIR(): Record<string, unknown>;
}

export type InlineToolRef =
  | string
  | UnitDefinition
  | readonly [string, UnitDefinition]
  | ((ctx: Ctx, input: Record<string, unknown>) => unknown);

export interface AgentOptions extends PortableAgentOptions {
  instructionFile?: string;
  name: string;
  instructions?: string;
  model?: string | ModelDefinition;
  description?: string;
  tools?: ReadonlyArray<InlineToolRef> | Record<string, InlineToolRef>;
  subagents?: ReadonlyArray<string | AgentDefinition>;
  mcpServers?: ReadonlyArray<string>;
  skills?: ReadonlyArray<string>;
  sandboxes?: ReadonlyArray<string>;
  permissions?: ReadonlyArray<string>;
  hooks?: Record<string, InlineToolRef | ReadonlyArray<InlineToolRef>>;
  outputSchema?: Record<string, unknown>;
}

export interface GraphDefinition {
  readonly name: string;
  readonly description?: string;
  addAgent(nodeId: string, target: string | AgentDefinition): GraphDefinition;
  addUnit(nodeId: string, target: InlineToolRef): GraphDefinition;
  addJoin(nodeId: string): GraphDefinition;
  addEdge(source: string, target: string, route?: unknown): GraphDefinition;
  toIR(): Record<string, unknown>;
}

export interface GraphOptions {
  name: string;
  description?: string;
  maxConcurrency?: number;
  outputSchema?: Record<string, unknown>;
}

export type LifecyclePhase =
  | "authenticate"
  | "before_invoke"
  | "after_invoke"
  | "on_event"
  | "on_error"
  | "before_model"
  | "after_model"
  | "on_model_error"
  | "before_tool"
  | "after_tool"
  | "on_tool_error"
  | "http_scope"
  | "before_create_session"
  | "before_list_sessions"
  | "session_created"
  | "before_http"
  | "after_http"
  | "on_http_error"
  | "http_agent_principal"
  | "before_mcp"
  | "after_mcp"
  | "on_mcp_error"
  | "feedback_configure"
  | "feedback_before"
  | "feedback_after"
  | "feedback_on_error"
  | "online_eval";

export interface LifecycleHookConfig {
  name?: string;
  description?: string;
  order?: number;
  timeoutSeconds?: number;
  run: (ctx: Ctx, request: Record<string, unknown>) => unknown;
}

export type LifecycleRegistrar = (
  configOrFn: LifecycleHookConfig | ((ctx: Ctx, request: Record<string, unknown>) => unknown),
) => UnitDefinition;

/** Wire model message exchanged with custom model providers and token callbacks. */
export interface ModelMessage {
  role: string;
  content?: unknown;
  name?: string;
  tool_call_id?: string;
  tool_calls?: ModelToolCall[];
  [key: string]: unknown;
}

/** One tool invocation requested by a model. */
export interface ModelToolCall {
  id: string;
  name: string;
  arguments?: Record<string, unknown>;
  [key: string]: unknown;
}

/** Tool schema passed to custom model providers and token callbacks. */
export interface ModelToolSchema {
  name: string;
  description?: string;
  parameters?: Record<string, unknown>;
  [key: string]: unknown;
}

/** Token usage counts returned by a model call. */
export interface ModelUsage {
  input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
  cached_input_tokens?: number;
  [key: string]: unknown;
}

/** Input passed to a custom lifecycle.modelProvider handler. Extra fields added by modelLifecycle.before are preserved. */
export interface ModelStreamRequest {
  model_id?: string;
  model?: Record<string, unknown>;
  messages?: ModelMessage[];
  tools?: ModelToolSchema[];
  tool_choice?: unknown;
  response_format?: Record<string, unknown>;
  max_output_tokens?: number;
  [key: string]: unknown;
}

/** Authoritative final response returned by lifecycle.modelProvider or rewritten by lifecycle.modelLifecycle.after. */
export interface ModelStreamResult {
  text?: string;
  reasoning?: string;
  tool_calls?: ModelToolCall[];
  usage?: ModelUsage;
  [key: string]: unknown;
}

/** Hooks customizing one model ID's request, response, error, and shutdown lifecycle. */
export interface ModelLifecycleHooks {
  before?: (ctx: Ctx, request: ModelStreamRequest) => Awaitable<ModelStreamRequest | null | undefined | void>;
  after?: (ctx: Ctx, response: ModelStreamResult) => Awaitable<ModelStreamResult | null | undefined | void>;
  onError?: (ctx: Ctx) => Awaitable<void>;
  close?: (ctx: Ctx) => Awaitable<void>;
}

/** Stored conversation session record managed by lifecycle.sessionStore. */
export interface SessionRecord {
  id: string;
  user_id?: string;
  messages?: ModelMessage[];
  state?: Record<string, unknown>;
  server_state?: Record<string, unknown>;
  metadata?: Record<string, unknown>;
  hidden?: boolean;
  ttl_seconds?: number;
  expires_at?: string;
  created_at?: string;
  updated_at?: string;
  checkpoint?: Record<string, unknown> | null;
  [key: string]: unknown;
}

/** Result returned by journal or memory key lookups. */
export interface FoundValue<T = unknown> {
  value?: T;
  found: boolean;
}

/** Hooks implementing a custom session and durable journal backend. */
export interface SessionStoreHooks {
  get?: (ctx: Ctx, input: { session_id: string }) => Awaitable<SessionRecord | null | undefined>;
  put?: (ctx: Ctx, input: { session: SessionRecord }) => Awaitable<void>;
  list?: (ctx: Ctx, input: { user_id: string }) => Awaitable<SessionRecord[]>;
  delete?: (ctx: Ctx, input: { session_id: string }) => Awaitable<void>;
  getJournal?: (ctx: Ctx, input: { session_id: string; key: string }) => Awaitable<FoundValue>;
  putJournal?: (ctx: Ctx, input: { session_id: string; key: string; value: unknown }) => Awaitable<void>;
}

/** Stored binary/media asset metadata and payload. */
export interface AssetRecord {
  id: string;
  session_id?: string;
  user_id?: string;
  filename?: string;
  mime_type?: string;
  size_bytes?: number;
  data?: string;
  created_at?: string;
  [key: string]: unknown;
}

/** Upload payload received by lifecycle.assetStore.put. */
export interface AssetPutRequest {
  id?: string;
  session_id?: string;
  user_id?: string;
  filename?: string;
  mime_type: string;
  data: string;
  [key: string]: unknown;
}

/** Hooks implementing a custom binary/media asset store. */
export interface AssetStoreHooks {
  get?: (ctx: Ctx, input: { asset_id: string }) => Awaitable<AssetRecord | null | undefined>;
  put?: (ctx: Ctx, input: AssetPutRequest) => Awaitable<AssetRecord>;
  delete?: (ctx: Ctx, input: { asset_id: string }) => Awaitable<void>;
}

/** Hooks implementing a custom scoped long-term key-value memory store. */
export interface MemoryStoreHooks {
  get?: (ctx: Ctx, input: { scope: string; key: string }) => Awaitable<FoundValue>;
  put?: (ctx: Ctx, input: { scope: string; key: string; value: unknown }) => Awaitable<void>;
  search?: (ctx: Ctx, input: { scope: string; prefix: string; limit: number }) => Awaitable<Record<string, unknown>>;
  delete?: (ctx: Ctx, input: { scope: string; key: string }) => Awaitable<void>;
}

/** Durable run status record managed by lifecycle.durabilityStore. */
export interface RunStatusRecord {
  run_id: string;
  session_id: string;
  user_id?: string;
  status: string;
  response?: Record<string, unknown>;
  error?: string;
  updated_at?: string;
  [key: string]: unknown;
}

/** Durable wait/continuation record managed by lifecycle.durabilityStore. */
export interface WaitRecord {
  continuation_id: string;
  run_id: string;
  session_id: string;
  user_id?: string;
  reason: string;
  message?: string;
  payload?: Record<string, unknown>;
  state?: Record<string, unknown>;
  status: string;
  created_at?: string;
  [key: string]: unknown;
}

/** Durable A2A protocol task record managed by lifecycle.durabilityStore. */
export interface A2ATaskRecord {
  id: string;
  context_id?: string;
  user_id?: string;
  state: string;
  payload?: Record<string, unknown>;
  updated_at?: string;
  [key: string]: unknown;
}

/** Hooks implementing a custom durability store for run statuses, waits, leases, and A2A tasks. */
export interface DurabilityStoreHooks {
  saveRunStatus?: (ctx: Ctx, record: RunStatusRecord) => Awaitable<void>;
  getRunStatus?: (ctx: Ctx, input: { run_id: string }) => Awaitable<RunStatusRecord | null | undefined>;
  listRunStatuses?: (ctx: Ctx, input: { user_id: string; limit: number }) => Awaitable<RunStatusRecord[]>;
  saveWait?: (ctx: Ctx, record: WaitRecord) => Awaitable<void>;
  getWait?: (ctx: Ctx, input: { continuation_id: string }) => Awaitable<WaitRecord | null | undefined>;
  listWaits?: (ctx: Ctx, input: { user_id: string }) => Awaitable<WaitRecord[]>;
  deleteWait?: (ctx: Ctx, input: { continuation_id: string }) => Awaitable<void>;
  acquireLease?: (ctx: Ctx, input: { run_id: string; owner: string; ttl_ms: number }) => Awaitable<boolean>;
  releaseLease?: (ctx: Ctx, input: { run_id: string; owner: string }) => Awaitable<void>;
  saveA2ATask?: (ctx: Ctx, record: A2ATaskRecord) => Awaitable<void>;
  getA2ATask?: (ctx: Ctx, input: { task_id: string }) => Awaitable<A2ATaskRecord | null | undefined>;
  listA2ATasks?: (ctx: Ctx, input: { user_id: string; limit: number; offset: number }) => Awaitable<A2ATaskRecord[]>;
}

/** Hooks implementing a custom durability serialization codec. */
export interface DurabilityCodecHooks {
  encode: (ctx: Ctx, input: { value: unknown }) => Awaitable<string | Uint8Array>;
  decode: (ctx: Ctx, input: { data: string }) => Awaitable<unknown>;
}

/** Per-user MCP OAuth 2.1 token record persisted by lifecycle.mcpOAuthStore. */
export interface MCPOAuthToken {
  access_token: string;
  refresh_token?: string;
  client_secret?: string;
  token_type?: string;
  scope?: string;
  expires_at?: string;
  client_id?: string;
  token_url?: string;
  revoke_url?: string;
  resource?: string;
  auth_method?: string;
}

/** Pending single-use PKCE handshake record persisted across replicas by lifecycle.mcpOAuthStore. */
export interface MCPOAuthPendingFlow {
  state: string;
  user_id: string;
  server_id: string;
  code_verifier: string;
  redirect_uri: string;
  return_url?: string;
  resource?: string;
  client_id: string;
  client_secret?: string;
  auth_method?: string;
  token_url: string;
  revoke_url?: string;
  scopes?: string[];
  expires_at: string;
}

/** Hooks implementing a bring-your-own-DB store for per-user MCP OAuth 2.1 tokens and optional multi-replica PKCE flows. */
export interface MCPOAuthStoreHooks {
  getToken?: (ctx: Ctx, input: { user_id: string; server_id: string }) => Awaitable<MCPOAuthToken | null | undefined>;
  putToken?: (ctx: Ctx, input: { user_id: string; server_id: string; token: MCPOAuthToken }) => Awaitable<void>;
  deleteToken?: (ctx: Ctx, input: { user_id: string; server_id: string }) => Awaitable<void>;
  listUserServers?: (ctx: Ctx, input: { user_id: string }) => Awaitable<string[]>;
  putFlow?: (ctx: Ctx, input: { flow: MCPOAuthPendingFlow }) => Awaitable<void>;
  popFlow?: (ctx: Ctx, input: { state: string }) => Awaitable<MCPOAuthPendingFlow | null | undefined>;
  abortFlow?: (ctx: Ctx, input: { server_id: string; state: string }) => Awaitable<void>;
  deleteUserFlows?: (ctx: Ctx, input: { user_id: string; server_id: string }) => Awaitable<void>;
}

/** Request passed to a function-style lifecycle.customStore handler. */
export interface CustomStoreRequest {
  store: string;
  method: string;
  args: Record<string, unknown>;
}

/** Either a dynamic dispatcher function or a static map of named custom store methods. */
export type CustomStoreHandler =
  | ((ctx: Ctx, request: CustomStoreRequest) => Awaitable<unknown>)
  | Record<string, (ctx: Ctx, args: Record<string, unknown>) => Awaitable<unknown>>;

/** Scoped credential lookup request passed to lifecycle.credentials. */
export interface CredentialRequest {
  name?: string;
  audience?: string;
  scopes?: string[];
  framework?: string;
  agent_name?: string;
  invocation_id?: string;
  session_id?: string;
  principal?: Record<string, unknown>;
}

/** Summary entry returned by lifecycle.skillSource.list. */
export interface SkillDescriptor {
  id: string;
  name: string;
  description: string;
  version?: string;
  tags?: string[];
  resources?: string[];
}

/** Paginated skill listing returned by lifecycle.skillSource.list. */
export interface SkillPage {
  items: SkillDescriptor[];
  next_cursor?: string;
}

/** Full skill document returned by lifecycle.skillSource.load. */
export interface SkillDocument {
  descriptor: SkillDescriptor;
  content: string;
}

/** Supporting file returned by lifecycle.skillSource.resource. */
export interface SkillResource {
  skill_id?: string;
  version?: string;
  path?: string;
  content: string;
}

/** Hooks implementing a dynamic progressive-disclosure skill source. */
export interface SkillSourceHooks {
  list?: (ctx: Ctx, input: { source: string; query: string; cursor: string; limit: number }) => Awaitable<SkillPage>;
  load?: (ctx: Ctx, input: { source: string; id: string; version: string }) => Awaitable<SkillDocument>;
  resource?: (ctx: Ctx, input: { source: string; id: string; path: string; version: string }) => Awaitable<SkillResource>;
}

/** Completed telemetry span forwarded to lifecycle.telemetry. */
export interface ExportedSpan {
  trace_id: string;
  span_id: string;
  parent_id?: string;
  name: string;
  start_time: string;
  end_time: string;
  attributes?: Record<string, unknown>;
  error?: string;
}

/** Hooks implementing a custom telemetry span exporter. */
export interface TelemetryHooks {
  export?: (ctx: Ctx, batch: { spans: ExportedSpan[] }) => Awaitable<void>;
  shutdown?: (ctx: Ctx) => Awaitable<void>;
}

/** Code execution request passed to lifecycle.sandboxProvider. */
export interface SandboxRunRequest {
  name: string;
  code: string;
  files?: SandboxFile[];
  timeout_seconds?: number;
  session_id?: string;
  call_id?: string;
}

/** Incoming HTTP request forwarded to lifecycle.httpRoute. */
export interface HTTPRouteRequest {
  method: string;
  url: string;
  headers: Record<string, string[]>;
  body?: string;
}

/** HTTP response returned by lifecycle.httpRoute. Binary bodies may be Uint8Array or base64 strings. */
export interface HTTPRouteResponse {
  status: number;
  headers?: Record<string, string[]>;
  body?: string | Uint8Array;
}

/** Hooks managing startup, projection, and shutdown for a named application resource. */
export interface ResourceHooks<Projection = unknown> {
  start?: (ctx: Ctx) => Awaitable<void>;
  close?: (ctx: Ctx) => Awaitable<void>;
  get?: (ctx: Ctx) => Awaitable<Projection>;
}

/** Token count estimate returned by lifecycle.tokenCounter. */
export interface TokenCount {
  tokens: number;
  estimated?: boolean;
}

/** Content-free token budget observation passed to lifecycle.tokenObserver. */
export interface TokenReport {
  agent_name?: string;
  phase?: string;
  model_calls?: number;
  estimated_input_tokens?: number;
  input_tokens_estimated?: boolean;
  max_input_tokens?: number;
  max_output_tokens?: number;
  context_window?: number;
  reserve_output_tokens?: number;
  input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
  cached_input_tokens?: number;
  dropped_messages?: number;
  truncated_tool_results?: number;
  selected_tools?: number;
  removed_tools?: number;
  dry_run?: boolean;
  exceeded?: boolean;
  actions?: string[];
  [key: string]: unknown;
}

/** Trusted run identity passed to lifecycle.tokenScope. */
export interface TokenScopeRequest {
  run_id: string;
  session_id: string;
  user_id: string;
}

/** Per-run token policy overrides returned by lifecycle.tokenScope. */
export interface TokenScopePatch {
  enabled?: boolean;
  observe?: boolean;
  enforce?: boolean;
  max_input_tokens?: number;
  max_output_tokens?: number;
  max_total_tokens?: number;
  max_model_calls?: number;
  context_window?: number;
  reserve_output_tokens?: number;
  output_token_parameter?: "max_tokens" | "max_completion_tokens" | "max_output_tokens";
  keep_recent_turns?: number;
  max_tool_result_chars?: number;
  on_exceed?: "error" | "compact" | "truncate" | "warn";
  dry_run?: boolean;
}

/** Live human approval prompt delivered to lifecycle.interaction.approve. */
export interface ApprovalRequest {
  message?: string;
  tool_name?: string;
  input?: Record<string, unknown>;
  state?: unknown;
  [key: string]: unknown;
}

/** Decision returned by lifecycle.interaction.approve. */
export interface ApprovalDecision {
  approved: boolean;
  reason?: string;
}

/** Client-hosted tool call forwarded to lifecycle.interaction.clientTool. */
export interface ClientToolRequest {
  name?: string;
  input?: Record<string, unknown>;
  [key: string]: unknown;
}

/** Result returned by lifecycle.interaction.clientTool. */
export interface ClientToolResult {
  output?: unknown;
  is_err?: boolean;
  error?: string;
}

/** Hooks handling live approvals and client-hosted tool execution. */
export interface InteractionHooks {
  approve?: (ctx: Ctx, request: ApprovalRequest) => Awaitable<ApprovalDecision>;
  clientTool?: (ctx: Ctx, request: ClientToolRequest) => Awaitable<ClientToolResult>;
}

/** Options for lifecycle.memory(). */
export interface MemoryFeatureOptions {
  /**
   * Names each kind of detail and describes it for the small model, which looks for nothing else. Required with save,
   * unless extract is your own function.
   */
  capture?: Record<string, string>;
  /** How long a conversation rests before the remaining turns are read. The default is 30. */
  idleMinutes?: number;
  /** Limits what load adds to one run. The default is 4000. */
  maxBytes?: number;
  when?: LifecycleStep<MemoryProgress, boolean> | string;
  /** Finds the details to save. Await extractMemory inside your own function to judge what it found before save. */
  extract?: LifecycleStep<MemoryInput, MemoryExtract> | string;
  /** The output hook: receives what was found. A retry sends the same snapshot again, so write by its id. */
  save?: LifecycleStep<MemorySnapshot, unknown> | string;
  /** The input hook: returns what the agent should know about the user, as text or any JSON value. */
  load?: LifecycleStep<MemoryQuery, unknown> | string;
}

/** Options for lifecycle.compaction(). */
export interface CompactionFeatureOptions {
  keepMessages?: number;
  when?: LifecycleStep<ContextUse, boolean> | string;
  summarize?: LifecycleStep<History, Summary> | string;
}

/** Options for lifecycle.evalsImprovement(). */
export interface EvalsImprovementOptions {
  /** Names each yes/no question about a run. */
  checks?: Record<string, string>;
  /** The lowest score that passes in `harnest test --evals`. The default is 0.5. */
  passScore?: number;
  /** The most evaluator calls for live runs in one day (UTC). Runs beyond it are stored without scores, with the reason. */
  dailyLimit?: number;
  /** Stored with every score. Raise it when your own evaluator changes. */
  version?: string;
  select?: LifecycleStep<FinishedRun, boolean> | string;
  /** The project's evaluator. It scores live runs and every case of `harnest test --evals`. */
  judge?: LifecycleStep<RunToJudge, Judgement> | string;
  onResult?: LifecycleStep<EvalResult, unknown> | string;
}

/** Options for lifecycle.skillsImprovement(). */
export interface SkillsImprovementOptions {
  /** "agent" is the default and shares skills with everyone. "user" keeps those of each signed-in user separate. */
  scope?: "agent" | "user";
  capture?: LifecycleStep<WorkflowRun, Workflow | null | undefined> | string;
  decide?: LifecycleStep<DecideInput, SkillDecision> | string;
  draft?: LifecycleStep<DraftInput, SkillDraft | null | undefined> | string;
  /**
   * Decides what happens to a finished draft: saveProposal, the default, releaseSkill, or your own function, which can
   * await either one.
   */
  onProposal?: LifecycleStep<SkillProposal, unknown> | string;
}

/** Unified entry point for everything registered in lifecycle/: phase hooks, runtime providers, and features. */
export interface LifecycleNamespace {
  // Phase hooks (all 27 canonical runtime phases).
  on(
    phase: LifecyclePhase,
    configOrFn: LifecycleHookConfig | ((ctx: Ctx, request: Record<string, unknown>) => unknown),
  ): UnitDefinition;
  authenticate: LifecycleRegistrar;
  beforeInvoke: LifecycleRegistrar;
  afterInvoke: LifecycleRegistrar;
  onEvent: LifecycleRegistrar;
  onError: LifecycleRegistrar;
  beforeModel: LifecycleRegistrar;
  afterModel: LifecycleRegistrar;
  onModelError: LifecycleRegistrar;
  beforeTool: LifecycleRegistrar;
  afterTool: LifecycleRegistrar;
  onToolError: LifecycleRegistrar;
  httpScope: LifecycleRegistrar;
  beforeCreateSession: LifecycleRegistrar;
  beforeListSessions: LifecycleRegistrar;
  sessionCreated: LifecycleRegistrar;
  beforeHttp: LifecycleRegistrar;
  afterHttp: LifecycleRegistrar;
  onHttpError: LifecycleRegistrar;
  httpAgentPrincipal: LifecycleRegistrar;
  beforeMcp: LifecycleRegistrar;
  afterMcp: LifecycleRegistrar;
  onMcpError: LifecycleRegistrar;
  feedbackConfigure: LifecycleRegistrar;
  feedbackBefore: LifecycleRegistrar;
  feedbackAfter: LifecycleRegistrar;
  feedbackOnError: LifecycleRegistrar;
  onlineEval: LifecycleRegistrar;

  // Lifecycle features and background model roles.
  smallModel(model: ModelDefinition): void;
  decisionModel(model: ModelDefinition): void;
  memory(options?: MemoryFeatureOptions): void;
  compaction(options?: CompactionFeatureOptions): void;
  evalsImprovement(options?: EvalsImprovementOptions): void;
  skillsImprovement(options?: SkillsImprovementOptions): void;
  outputPolicy(policy: OutputPolicy): void;

  // Typed runtime providers (all 22 portable application bindings).
  modelProvider(name: string, run: (ctx: Ctx, request: ModelStreamRequest) => Awaitable<ModelStreamResult>): void;
  modelLifecycle(hooks: ModelLifecycleHooks): void;
  modelLifecycle(modelId: string, hooks: ModelLifecycleHooks): void;
  sessionStore(hooks: SessionStoreHooks): void;
  assetStore(hooks: AssetStoreHooks): void;
  memoryStore(hooks: MemoryStoreHooks): void;
  durabilityStore(hooks: DurabilityStoreHooks): void;
  durabilityCodec(hooks: DurabilityCodecHooks): void;
  mcpOAuthStore(hooks: MCPOAuthStoreHooks): void;
  customStore(name: string, handler: CustomStoreHandler): void;
  credentials(run: (ctx: Ctx, request: CredentialRequest) => Awaitable<string | Credential>): void;
  skillSource(name: string, hooks: SkillSourceHooks): void;
  telemetry(hooksOrFn: TelemetryHooks | ((ctx: Ctx, batch: { spans: ExportedSpan[] }) => Awaitable<void>)): void;
  sandboxProvider(name: string, run: (ctx: Ctx, request: SandboxRunRequest) => Awaitable<SandboxResult>): void;
  httpRoute(pattern: string, run: (ctx: Ctx, request: HTTPRouteRequest) => Awaitable<HTTPRouteResponse>): void;
  resource<Projection = unknown>(name: string, hooks: ResourceHooks<Projection>): void;
  tokenCounter(agentId: string, run: (ctx: Ctx, input: { messages: ModelMessage[]; tools: ModelToolSchema[] }) => Awaitable<TokenCount>): void;
  tokenObserver(agentId: string, run: (ctx: Ctx, report: TokenReport) => Awaitable<void>): void;
  toolSelector(agentId: string, run: (ctx: Ctx, input: { messages: ModelMessage[]; tools: ModelToolSchema[] }) => Awaitable<ModelToolSchema[]>): void;
  requestTransform(agentId: string, run: (ctx: Ctx, input: { messages: ModelMessage[]; tools: ModelToolSchema[] }) => Awaitable<{ messages?: ModelMessage[]; tools?: ModelToolSchema[] } | null | undefined | void>): void;
  tokenScope(agentId: string, run: (ctx: Ctx, input: TokenScopeRequest) => Awaitable<TokenScopePatch>): void;
  interaction(hooks: InteractionHooks): void;
  onlineEvaluator(run: (ctx: Ctx, lease: Record<string, unknown>) => Awaitable<Record<string, unknown>>): void;
  evalExporter(run: (ctx: Ctx, event: Record<string, unknown>) => Awaitable<void>): void;
}

export function model(options?: ModelOptions): ModelDefinition;
export function agent(options: AgentOptions): AgentDefinition;
export function graph(options: GraphOptions): GraphDefinition;
export const lifecycle: LifecycleNamespace;
export function isAppRoot(value: unknown): value is AgentDefinition | GraphDefinition;
export function buildAppDescription(explicitRoot?: unknown): Record<string, unknown> | null;
/** Combine folder units with inline units and build the describe.app worker bundle. */
export function buildNodeAppWorker(
  folderUnits?: ReadonlyArray<readonly [string, UnitDefinition]>,
  explicitRoot?: unknown,
): {
  units: ReadonlyArray<readonly [string, UnitDefinition]>;
  appDescription: () => Record<string, unknown> | null;
};
export function resetAppRegistry(): void;

export interface SidecarOptions {
  binary?: string;
  cwd?: string;
  env?: Record<string, string>;
}

export interface StreamEventFrame {
  type: string;
  data?: Record<string, unknown>;
}

export interface EmbeddedRunOptions {
  state?: Record<string, unknown>;
  metadata?: Record<string, unknown>;
  userId?: string;
  claims?: Record<string, unknown>;
  sessionId?: string;
  runId?: string;
  onEvent?: (event: StreamEventFrame) => void;
}

export interface EmbeddedResumeOptions extends Omit<EmbeddedRunOptions, "metadata"> {
  reason?: string;
  approved?: boolean;
  payload?: Record<string, unknown>;
}

export interface EmbeddedRunResult {
  run_id?: string;
  session_id?: string;
  status: "done" | "suspend" | "failed";
  text?: string;
  output?: unknown;
  state_delta?: Record<string, unknown>;
  suspend?: Record<string, unknown>;
  error_code?: string;
  error_message?: string;
  metadata?: Record<string, unknown>;
}

export interface EmbeddedFeedbackVote {
  rating: "positive" | "negative";
  reason?: string;
  comment?: string;
  correction?: string;
}

export interface EmbeddedFeedbackState {
  response_id?: string;
  form: Record<string, unknown>;
  vote: EmbeddedFeedbackVote | null;
  revision: number;
  expires_at: number;
}

export interface EmbeddedFeedbackGetOptions {
  sessionId?: string;
  session_id?: string;
  userId?: string;
  user_id?: string;
  claims?: Record<string, unknown>;
}

export interface EmbeddedFeedbackSubmitOptions extends EmbeddedFeedbackGetOptions {
  rating: "positive" | "negative";
  reason?: string;
  comment?: string;
  correction?: string;
  expectedRevision?: number;
  expected_revision?: number;
}

export interface EmbeddedFeedbackDeleteOptions extends EmbeddedFeedbackGetOptions {
  expectedRevision?: number;
  expected_revision?: number;
}

export const PROTOCOL_VERSION: 1;
export function resolveSidecarBinary(explicit?: string): string;
export declare class SidecarError extends Error {
  readonly code: string;
  readonly detail: string;
  constructor(code: string, message: string);
}
export declare class SidecarClient {
  constructor(options?: SidecarOptions & { onCall?: (call: Record<string, unknown>) => Promise<Record<string, unknown>> });
  setCallHandler(handler: (call: Record<string, unknown>) => Promise<Record<string, unknown>>): void;
  start(): Promise<void>;
  request(op: string, params?: Record<string, unknown>, options?: { onEvent?: (event: StreamEventFrame) => void }): Promise<unknown>;
  hello(): Promise<Record<string, unknown>>;
  close(): Promise<void>;
}
declare global {
  /** Known only to newer TypeScript library settings. Declaring it again is allowed. */
  interface SymbolConstructor {
    readonly asyncDispose: unique symbol;
  }
}

export interface EmbeddedRuntimeOptions extends SidecarOptions {
  workspace?: string;
  editable?: boolean;
  pack?: string;
  units?: Record<string, UnitDefinition>;
}

export interface EvaluationOptions {
  userId?: string;
  config?: { trajectory?: "strict" | "business"; criteria?: Record<string, unknown>; customMetrics?: string[] };
}
export interface EvaluationResult {
  kind: "EvalRunResult";
  status: string;
  trajectory: "strict" | "business";
  summary: { suiteCount: number; caseCount: number; passedCases: number; failedCases: number; notEvaluatedCases: number };
  evalSetResults: Record<string, unknown>[];
  error?: { type: string; message: string };
}
export declare class Runtime {
  readonly client: SidecarClient;
  constructor(appRoot: unknown, options?: EmbeddedRuntimeOptions);
  static fromBundle(directory: string, options?: EmbeddedRuntimeOptions): Runtime;
  static start(appRoot: unknown, options?: EmbeddedRuntimeOptions): Promise<Runtime>;
  start(): Promise<Record<string, unknown>>;
  /** Start the runtime HTTP listener, bound to loopback by default. */
  serve(options?: { host?: string; port?: number; allowRemote?: boolean }): Promise<string>;
  evaluate(set: Record<string, unknown>, options?: EvaluationOptions): Promise<EvaluationResult>;
  runTo(input: unknown, write: (line: string) => void, options?: Omit<EmbeddedRunOptions, "onEvent"> & {format?: "text" | "json" | "ndjson"}): Promise<void>;
  run(input: unknown, options?: EmbeddedRunOptions): Promise<EmbeddedRunResult>;
  stream(input: unknown, options?: EmbeddedRunOptions): AsyncGenerator<StreamEventFrame, void, unknown>;
  resume(continuationId: string, options?: EmbeddedResumeOptions): Promise<EmbeddedRunResult>;
  getFeedback(responseId: string, options?: EmbeddedFeedbackGetOptions): Promise<EmbeddedFeedbackState>;
  submitFeedback(responseId: string, options: EmbeddedFeedbackSubmitOptions): Promise<EmbeddedFeedbackState>;
  deleteFeedback(responseId: string, options?: EmbeddedFeedbackDeleteOptions): Promise<number>;
  close(): Promise<void>;
  [Symbol.asyncDispose](): Promise<void>;
}

/**
 * One line of a conversation. Tool calls and results are rendered as text. The role "schedule" marks a prompt that a
 * schedule sent instead of the user.
 */
export interface ConversationLine {
  role: string;
  text: string;
  tool?: string;
}

/** How much of a conversation is not in memory yet. */
export interface MemoryProgress {
  session_id: string;
  user_id: string;
  /** Counts what the user sent. Scheduled prompts are left out. */
  turns: number;
  idle: boolean;
}

/** The part of a conversation to extract details from. */
export interface MemoryInput {
  session_id: string;
  user_id: string;
  capture: Record<string, string>;
  messages: ConversationLine[];
  known?: unknown;
  previous_summary?: string;
}

/** The details that were found. Empty fields mean nothing was worth keeping. */
export interface MemoryExtract {
  fields: Record<string, unknown>;
  summary?: string;
}

/** What save stores. It may run twice, so write by id. */
export interface MemorySnapshot {
  id: string;
  session_id: string;
  user_id: string;
  fields: Record<string, unknown>;
  created_at: string;
}

/** Asks for what is known about the user of a run. */
export interface MemoryQuery {
  session_id: string;
  user_id: string;
  text: string;
  max_bytes: number;
}

/** How full the model's context is. characters and limit use the same unit. */
export interface ContextUse {
  session_id: string;
  messages: number;
  characters: number;
  limit: number;
}

/** The older part of a conversation to shorten. */
export interface History {
  session_id: string;
  messages: ConversationLine[];
  previous_summary?: string;
}

/** Replaces older messages in the model's context. The conversation itself stays stored. */
export interface Summary {
  summary: string;
}

/** Identifies a completed answer. */
export interface FinishedRun {
  run_id: string;
  session_id: string;
  user_id: string;
  agent: string;
  /** True when a schedule started the run instead of a user. */
  scheduled: boolean;
}

/** A finished run with its messages and the questions about it. */
export interface RunToJudge extends FinishedRun {
  /** "run" is a finished conversation turn, "test" is a case of `harnest test --evals`. */
  source: "run" | "test";
  request: string;
  answer: string;
  /** The reference answer of a test case. Live runs have none. */
  expected?: string;
  checks: Record<string, string>;
  messages: ConversationLine[];
}

/** One score from 0 to 1 for each check. */
export interface Judgement {
  scores: Record<string, number>;
  /** Explains scores in the output of `harnest test --evals`. Never stored for live runs. */
  reasons?: Record<string, string>;
}

/** The scores of a run. They never contain conversation text. */
export interface EvalResult extends FinishedRun {
  scores: Record<string, number>;
  /** Which version of the evaluator produced each score. */
  versions: Record<string, string>;
  /** The lowest passing score. */
  pass_score: number;
}

/** One completed run, as the capture step sees it. */
export interface WorkflowRun {
  run_id: string;
  session_id: string;
  user_id?: string;
  agent: string;
  status: string;
  /** Set only when a tool called ctx.skills.recordOutcome. */
  outcome?: "succeeded" | "failed";
  request: string;
  answer: string;
  /** Calls with the same step number ran in parallel. */
  tool_calls: { step: number; name: string; arguments?: Record<string, unknown>; output?: string; ok: boolean }[];
}

/** The shape of a run: the request and the tools, in order. Tools in the same step ran in parallel. */
export interface Workflow {
  run_id: string;
  session_id: string;
  request: string;
  steps: string[][];
  /**
   * Whatever your decide step wants to know about the run, up to 2000 bytes of JSON. Harnest stores it with the run, also
   * after its conversation is deleted, and never reads it.
   */
  facts?: Record<string, unknown>;
}

/** Runs that did the same kind of work. */
export interface WorkflowGroup {
  name: string;
  steps: string[][];
  /** The latest 20 runs, with the facts that your capture step recorded. count includes older runs. */
  runs: { run_id: string; session_id: string; facts?: Record<string, unknown> }[];
  count: number;
  status: "open" | "proposed" | "published" | "rejected" | "retired";
  proposal_id?: string;
  last_seen?: number;
}

/** What the decide step receives. */
export interface DecideInput {
  workflow: Workflow;
  groups: WorkflowGroup[];
  skills: { name: string; description: string }[];
}

/** Places a workflow in a group. An empty group ignores the workflow. */
export interface SkillDecision {
  group: string;
  create: boolean;
  reason?: string;
}

/** What the draft step receives. Runs whose session was deleted are missing. */
export interface DraftInput {
  group: WorkflowGroup;
  reason?: string;
  runs: WorkflowRun[];
}

/** A skill that nobody has reviewed yet. */
export interface SkillDraft {
  name: string;
  description: string;
  instructions: string;
}

/** A draft with the runs behind it. onProposal may run twice, so write by id. */
export interface SkillProposal extends SkillDraft {
  id: string;
  /** The only user the skill is for. Missing when everyone shares the agent's skills. */
  user_id?: string;
  group: string;
  reason?: string;
  tools: string[];
  runs: string[];
  requested?: boolean;
}

/** A function that does the work of one lifecycle step. A string names a hook in another lifecycle file instead. */
export type LifecycleStep<Input, Output> = (ctx: Ctx, input: Input) => Awaitable<Output>;

/** One question for the decision model. Build it with predicate, choice or score. */
export interface Question {
  readonly kind: "predicate" | "choice" | "score";
  readonly name: string;
  readonly prompt: string;
  readonly choices?: readonly string[];
  readonly min_score?: number;
  readonly max_score?: number;
}

/** The decision model's answer to one question, in the property that is named after the question's kind. */
export interface DecisionAnswer {
  kind: "predicate" | "choice" | "score";
  predicate?: boolean;
  choice?: string;
  score?: number;
  /** How sure the model says it is, from 0 to 1. */
  confidence?: number;
  rationale?: string;
}

/** Ask a yes/no question. The answer is in `predicate`. */
export function predicate(name: string, prompt: string): Question;
/** Ask which one of the choices fits. The answer is in `choice`. */
export function choice(name: string, prompt: string, ...choices: string[]): Question;
/** Ask for a number between min and max, 0 to 1 by default. The answer is in `score`. */
export function score(name: string, prompt: string, min?: number, max?: number): Question;
/**
 * Ask the decision model questions about input, all in one call. Each answer has the name of its question. Works in any
 * hook or tool, and needs only the model that lifecycle.decisionModel connects. The model treats input as data, so put
 * text from users there and not into a question.
 */
export function decide(ctx: Ctx, input: unknown, ...questions: (Question | { name: string })[]): Promise<Record<string, DecisionAnswer>>;

/** Look for memories after this many user messages, and when a conversation goes idle. */
export function everyTurns(turns: number): LifecycleStep<MemoryProgress, boolean>;
/** Shorten a conversation once it fills this part of the context, such as 0.8. */
export function nearContextLimit(ratio: number): LifecycleStep<ContextUse, boolean>;
/** Score this part of all finished runs, such as 0.1 for one in ten. */
export function sampleRuns(rate: number): LifecycleStep<FinishedRun, boolean>;
export function extractMemory(ctx: Ctx, input: MemoryInput): Promise<MemoryExtract>;
export function summarizeHistory(ctx: Ctx, history: History): Promise<Summary>;
export function judgeRun(ctx: Ctx, run: RunToJudge): Promise<Judgement>;
export function recordScores(ctx: Ctx, result: EvalResult): Promise<void>;
export function captureWorkflow(ctx: Ctx, run: WorkflowRun): Promise<Workflow | null>;
/** Ask the decision model which runs are alike and whether they are worth a skill after this many of them. */
export function decideSkill(runs?: number): LifecycleStep<DecideInput, SkillDecision>;
/** Group runs that used the same tools in the same order. This needs no decision model. */
export function sameToolSequence(runs?: number): LifecycleStep<DecideInput, SkillDecision>;
export function draftSkill(ctx: Ctx, input: DraftInput): Promise<SkillDraft>;
/** Store the draft, withheld from the agent until a person releases it. */
export function saveProposal(ctx: Ctx, proposal: SkillProposal): Promise<void>;
/**
 * Store the draft and give it to the agent from the next turn, without waiting for a person. It replaces an earlier
 * version of the same name.
 */
export function releaseSkill(ctx: Ctx, proposal: SkillProposal): Promise<void>;

export class ThresholdPolicy {
  constructor(minimum: number, inclusive?: boolean);
  allows(score: number): boolean;
}
export class ChoicePolicy {
  constructor(allowed?: readonly string[], fallback?: string);
  resolve(choice: string): string;
}
export class DailyBudget {
  constructor(maxCalls: number, now?: () => Date);
  allow(): boolean;
  remaining(): number;
}
export type JudgeRequest = Partial<Question> & {input?: unknown; threshold?: number; metadata?: Record<string, unknown>};
export class BoundJudge<T = DecisionAnswer> {
  constructor(provider: (request: JudgeRequest) => Awaitable<T>, template: JudgeRequest, budget?: DailyBudget);
  decide(request: JudgeRequest): Promise<T>;
  evaluate(input: unknown): Promise<T>;
}
