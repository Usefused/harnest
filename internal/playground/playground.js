"use strict";

const ui = {
  agentName: document.querySelector("#agent-name"),
  agentDescription: document.querySelector("#agent-description"),
  agentFramework: document.querySelector("#agent-framework"),
  agentMode: document.querySelector("#agent-mode"),
  sessionSelect: document.querySelector("#session-select"),
  sessionPicker: document.querySelector("#session-picker"),
  sessionTrigger: document.querySelector("#session-trigger"),
  sessionValue: document.querySelector("#session-value"),
  sessionValueDetail: document.querySelector("#session-value-detail"),
  sessionMenu: document.querySelector("#session-menu"),
  sessionOptions: document.querySelector("#session-options"),
  sessionSearch: document.querySelector("#session-search"),
  sessionSearchEmpty: document.querySelector("#session-search-empty"),
  sessionState: document.querySelector("#session-state"),
  sessionStateEmpty: document.querySelector("#session-state-empty"),
  sessionId: document.querySelector("#session-id"),
  conversation: document.querySelector("#conversation"),
  emptyState: document.querySelector("#empty-state"),
  composer: document.querySelector("#composer"),
  input: document.querySelector("#message-input"),
  send: document.querySelector("#send-message"),
  status: document.querySelector("#connection-status"),
  statusText: document.querySelector("#status-text"),
  error: document.querySelector("#error-banner"),
  token: document.querySelector("#bearer-token"),
  transportNote: document.querySelector("#transport-note"),
  inspector: document.querySelector("#session-inspector"),
  inspectorToggle: document.querySelector("#toggle-inspector"),
  inspectorRefresh: document.querySelector("#refresh-state"),
  stateTab: document.querySelector("#state-tab"),
  traceTab: document.querySelector("#trace-tab"),
  logsTab: document.querySelector("#logs-tab"),
  stateView: document.querySelector("#state-view"),
  traceView: document.querySelector("#trace-view"),
  logsView: document.querySelector("#logs-view"),
  traceCount: document.querySelector("#trace-count"),
  traceTitle: document.querySelector("#trace-title"),
  traceStatus: document.querySelector("#trace-status"),
  traceRuns: document.querySelector("#trace-runs"),
  traceEmpty: document.querySelector("#trace-empty"),
  traceTimeline: document.querySelector("#trace-timeline"),
  traceId: document.querySelector("#trace-id"),
  logCount: document.querySelector("#log-count"),
  logSummary: document.querySelector("#log-summary"),
  logSearch: document.querySelector("#log-search"),
  logLevels: document.querySelector("#log-levels"),
  logsEmpty: document.querySelector("#logs-empty"),
  logsList: document.querySelector("#logs-list"),
  appearancePanel: document.querySelector("#appearance-panel"),
  themeTrigger: document.querySelector("#theme-trigger"),
  themeMenu: document.querySelector("#theme-menu"),
  workspaceEyebrow: document.querySelector("#workspace-eyebrow"),
  workspaceTitle: document.querySelector("#workspace-title"),
  chatWorkspace: document.querySelector("#chat-workspace"),
  evalWorkspace: document.querySelector("#eval-workspace"),
  evalRunner: document.querySelector("#eval-runner"),
  evalSuite: document.querySelector("#eval-suite"),
  evalTrajectory: document.querySelector("#eval-trajectory"),
  evalRun: document.querySelector("#run-eval"),
  evalRefresh: document.querySelector("#refresh-evals"),
  evalEmpty: document.querySelector("#eval-empty"),
  evalContent: document.querySelector("#eval-content"),
  evalCatalogSummary: document.querySelector("#eval-catalog-summary"),
  evalResults: document.querySelector("#eval-results"),
};

const themeStorageKey = "harnest.playground.theme";
const sessionQueryKey = "session";
const workspaceQueryKey = "view";
const workspaceNames = new Set(["chat", "evals", "work", "feedback"]);
const supportedThemes = new Set(["dark", "light", "system"]);
const themeNames = { dark: "Dark", light: "Light", system: "System" };

const runtime = {
  sessionId: "",
  generation: "",
  reloadCheck: null,
  replacement: null,
  preparingSend: false,
  transport: "stream",
  socket: null,
  liveSessionId: "",
  liveEnabled: false,
  feedback: false,
  busy: false,
  streamingBubble: null,
  typingBubble: null,
  thinkingPanel: null,
  inspectorView: "state",
  traces: [],
  selectedTraceId: "",
  logQuery: "",
  logLevel: "all",
  traceTimer: null,
  toolCards: new Map(),
  pendingToolCards: [],
  responseAssistantTurn: null,
  clientToolCards: new Map(),
  workspace: "chat",
  evalCatalog: null,
};

const transportNotes = {
  agui: "AG-UI streams text, tools, state and resumable agent actions.",
  stream: "SSE streams response events as they arrive.",
  response: "Wait for one complete JSON response.",
  live: "WebSocket live mode uses same-origin cookie authentication.",
};

class ApiError extends Error {
  constructor(message, status) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

const endpoints = {
  agent: "/agent",
  sessions: "/sessions",
  responses: "/responses",
  live: "/live",
  traces: "/_harnest/traces",
  evals: "/_harnest/evals",
  evalRun: "/_harnest/evals/run",
};

function requestHeaders() {
  const headers = { "Content-Type": "application/json" };
  const token = ui.token.value.trim();
  if (token) headers.Authorization = `Bearer ${token}`;
  return headers;
}

async function api(path, options = {}) {
  const response = await fetch(path, { ...options, headers: {...requestHeaders(), ...options.headers} });
  if (!response.ok) throw await responseError(response);
  return response;
}

async function responseError(response) {
  let detail = `Request failed with HTTP ${response.status}`;
  try {
    const body = await response.json();
    if (typeof body.detail === "string") detail = body.detail;
  } catch (_error) {
    // Status text remains useful when an upstream proxy does not return JSON.
  }
  // Callers need the status to distinguish retryable transport failures from
  // one-time resources that can no longer be resumed.
  return new ApiError(detail, response.status);
}

function setStatus(message, tone = "pending") {
  ui.statusText.textContent = message;
  ui.status.dataset.tone = tone;
}

function showError(error) {
  const message = error instanceof Error ? error.message : String(error);
  ui.error.textContent = message;
  ui.error.hidden = false;
  setStatus("Request failed", "error");
}

function clearError() {
  ui.error.hidden = true;
  ui.error.textContent = "";
}

function pretty(value) {
  if (typeof value === "string") return value;
  return JSON.stringify(value, null, 2) ?? "null";
}

/** Use a shared icon size and expose every action to keyboards and screen readers. */
function messageAction(label, drawing, action) {
  const button = document.createElement("button");
  button.type = "button";
  button.className = "message-action";
  button.title = label;
  button.setAttribute("aria-label", label);
  const icon = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  icon.setAttribute("viewBox", "0 0 24 24");
  icon.setAttribute("aria-hidden", "true");
  const path = document.createElementNS(icon.namespaceURI, "path");
  path.setAttribute("d", drawing);
  icon.append(path);
  button.append(icon);
  button.addEventListener("click", action);
  return button;
}

/** Read on click so streamed Markdown is current and tool or feedback UI stays out. */
function messageActions(role, bubble) {
  const actions = document.createElement("div");
  actions.className = "turn-actions";
  const status = document.createElement("span");
  status.className = "sr-only";
  status.setAttribute("role", "status");
  const label = role === "user" ? "Copy user message" : "Copy agent response";
  const copyIcon = "M10 8h9a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-9a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2ZM5 16a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2";
  let timer;
  const copy = messageAction(label, copyIcon, async () => {
    const text = bubble.markdownSource ?? bubble.textContent;
    if (!text) return;
    clearTimeout(timer);
    try {
      await navigator.clipboard.writeText(text);
      copy.dataset.copied = "true";
      copy.firstElementChild.firstElementChild.setAttribute("d", "M4 12l5 5L20 6");
      copy.title = status.textContent = "Copied";
      status.className = "sr-only";
    } catch {
      status.className = "copy-error";
      status.textContent = "Clipboard unavailable. Select the text to copy it.";
    }
    timer = setTimeout(() => {
      copy.title = label;
      delete copy.dataset.copied;
      copy.firstElementChild.firstElementChild.setAttribute("d", copyIcon);
      status.textContent = "";
      status.className = "sr-only";
    }, status.className === "sr-only" ? 1800 : 5000);
  });
  actions.append(copy, status);
  return actions;
}

/** Add one visible chat turn without merging activity across tool boundaries. */
function appendTurn(role, text = "") {
  ui.emptyState?.remove();
  const turn = document.createElement("article");
  turn.className = `turn ${role}`;
  const label = document.createElement("span");
  label.className = "turn-label";
  label.textContent = role === "user" ? "You" : "Agent";
  const bubble = document.createElement("div");
  bubble.className = "bubble";
  if (role === "assistant") setAssistantText(bubble, text);
  else bubble.textContent = text;
  turn.append(label, bubble, messageActions(role, bubble));
  if (role === "assistant" && text) {
    runtime.responseAssistantTurn = turn;
  }
  ui.conversation.append(turn);
  scrollConversation();
  return bubble;
}

/** Retain Markdown source separately: rendered text cannot reconstruct stream deltas. */
function setAssistantText(bubble, text) {
  bubble.markdownSource = text;
  bubble.classList.add("markdown-body");
  // Only the bundled parser may produce HTML here; raw HTML and unsafe URLs
  // are disabled in its shared configuration for every response transport.
  bubble.innerHTML = harnestMarkdown.render(text);
}

/** Show an activity indicator until the runtime supplies a concrete event. */
function showTypingIndicator() {
  clearTypingIndicator();
  const bubble = appendTurn("assistant");
  bubble.classList.add("typing-bubble");
  bubble.setAttribute("aria-label", "Agent is typing");
  const label = document.createElement("span");
  label.className = "typing-label";
  label.textContent = "Thinking";
  const dots = document.createElement("span");
  dots.className = "typing-dots";
  for (let index = 0; index < 3; index += 1) {
    const dot = document.createElement("span");
    dot.className = "typing-dot";
    dots.append(dot);
  }
  bubble.append(label, dots);
  runtime.typingBubble = bubble;
}

function takeTypingBubble() {
  const bubble = runtime.typingBubble;
  if (!bubble) return null;
  bubble.replaceChildren();
  bubble.classList.remove("typing-bubble");
  bubble.removeAttribute("aria-label");
  runtime.typingBubble = null;
  return bubble;
}

function clearTypingIndicator() {
  runtime.typingBubble?.closest(".turn")?.remove();
  runtime.typingBubble = null;
}

/** Render provider-exposed reasoning separately from the assistant's answer. */
function appendThinking(delta, agent = "") {
  clearTypingIndicator();
  const owner = agent || "Agent";
  if (!runtime.thinkingPanel || runtime.thinkingPanel.dataset.agent !== owner) {
    const panel = document.createElement("details");
    panel.className = "thinking-event";
    panel.dataset.agent = owner;
    panel.open = true;
    const summary = document.createElement("summary");
    summary.textContent = owner === "Agent" ? "Thinking" : `Thinking · ${owner}`;
    const contents = document.createElement("pre");
    panel.append(summary, contents);
    ui.conversation.append(panel);
    runtime.thinkingPanel = panel;
  }
  runtime.thinkingPanel.querySelector("pre").textContent += delta;
  scrollConversation();
}

/** Close one reasoning segment before a tool or answer begins. */
function closeThinkingBoundary() {
  if (!runtime.thinkingPanel) return;
  runtime.thinkingPanel.open = false;
  runtime.thinkingPanel = null;
}

/** Show portable agent/node lifecycle activity without exposing native state. */
function appendAgentActivity(item) {
  const panel = document.createElement("div");
  panel.className = "agent-activity";
  const activity = String(item.activity || "active").replaceAll("_", " ");
  const owner = item.agent || "Agent";
  panel.textContent = item.target
    ? `${owner} · ${activity} → ${item.target}`
    : `${owner} · ${activity}`;
  ui.conversation.append(panel);
  scrollConversation();
}

/** Show normalized model metadata and reveal raw provider values only when enabled. */
function appendAgentMetadata(item) {
  const hasRaw = item.raw && typeof item.raw === "object";
  const panel = document.createElement(hasRaw ? "details" : "div");
  panel.className = "agent-metadata";
  const usage = item.usage || {};
  const counts = [];
  if (Number.isInteger(usage.inputTokens)) counts.push(`${usage.inputTokens} input`);
  if (Number.isInteger(usage.outputTokens)) counts.push(`${usage.outputTokens} output`);
  const labels = [item.agent || "Agent", item.model, item.finishReason, ...counts].filter(Boolean);
  const label = document.createElement(hasRaw ? "summary" : "span");
  label.textContent = labels.join(" · ") || "Agent metadata";
  panel.append(label);
  if (hasRaw) {
    const contents = document.createElement("pre");
    contents.textContent = pretty(item.raw);
    panel.append(contents);
  }
  ui.conversation.append(panel);
  scrollConversation();
}

/** Clear every visible and pending artifact owned by the previous session. */
function resetConversation() {
  clearTypingIndicator();
  runtime.thinkingPanel = null;
  runtime.streamingBubble = null;
  runtime.responseAssistantTurn = null;
  runtime.toolCards.clear();
  runtime.pendingToolCards = [];
  runtime.clientToolCards.clear();
  // Reuse the bundled empty state so a session switch restores the same
  // accessible starting point shown on the first page load.
  ui.conversation.replaceChildren(ui.emptyState);
}

function toolKey(name, callId) {
  return callId || name || `tool-${runtime.toolCards.size + 1}`;
}

function createToolCard(name, callId) {
  const detail = document.createElement("details");
  detail.className = "tool-event";
  detail.dataset.status = "running";
  detail.open = false;
  const summary = document.createElement("summary");
  const mark = document.createElement("span");
  mark.className = "tool-mark";
  mark.textContent = "⚙";
  const heading = document.createElement("span");
  heading.className = "tool-heading";
  const title = document.createElement("strong");
  title.textContent = name || "Unnamed tool";
  const identifier = document.createElement("small");
  identifier.textContent = callId || "Agent tool call";
  // The visible identifier truncates responsively; retain the complete value
  // for pointer users without duplicating it in the compact summary.
  identifier.title = identifier.textContent;
  heading.append(title, identifier);
  const status = document.createElement("span");
  status.className = "tool-status";
  status.textContent = "Running";
  summary.append(mark, heading, status);
  const sections = document.createElement("div");
  sections.className = "tool-sections";
  detail.append(summary, sections);
  ui.conversation.append(detail);
  return { detail, sections, status };
}

/** Add a wrapping payload section so large tool values stay inside their card. */
function appendToolSection(card, label, value) {
  const section = document.createElement("section");
  section.className = "tool-section";
  const heading = document.createElement("span");
  heading.className = "tool-section-label";
  heading.textContent = label;
  const contents = document.createElement("pre");
  contents.textContent = pretty(value);
  section.append(heading, contents);
  card.sections.append(section);
}

function appendToolCall(name, value, callId) {
  const key = toolKey(name, callId);
  const card = createToolCard(name, callId);
  appendToolSection(card, "Arguments", value ?? {});
  runtime.toolCards.set(key, card);
  rememberPendingTool(card);
  placePendingTools(runtime.responseAssistantTurn);
  scrollConversation();
}

function appendToolResult(name, value, callId) {
  const key = toolKey(name, callId);
  const card = runtime.toolCards.get(key) || createToolCard(name, callId);
  appendToolSection(card, "Result", value);
  card.detail.dataset.status = "completed";
  card.status.textContent = "Completed";
  runtime.toolCards.set(key, card);
  scrollConversation();
}

/** Close only outstanding calls when a request terminates before a tool result. */
function failRunningTools() {
  for (const card of runtime.toolCards.values()) {
    if (card.detail.dataset.status !== "running") continue;
    card.detail.dataset.status = "failed";
    card.status.textContent = "Failed";
  }
}

function rememberPendingTool(card) {
  if (!runtime.pendingToolCards.includes(card)) runtime.pendingToolCards.push(card);
}

/** Place a tool after the assistant segment that initiated it, when present. */
function placePendingTools(turn) {
  if (turn) {
    attachPendingTools(turn);
    return;
  }
  // Calls made before any visible text stay inline instead of moving behind a
  // later response and misrepresenting when the model invoked them.
  runtime.pendingToolCards = [];
}

/** Move tool activity beneath the assistant segment that preceded the call. */
function attachPendingTools(turn) {
  if (!turn || !runtime.pendingToolCards.length) return;
  let tray = turn.querySelector(".turn-tools");
  if (!tray) {
    tray = createToolTray();
    tray.className = "turn-tools";
    tray.setAttribute("aria-label", "Tools called by the agent");
    turn.append(tray);
  }
  const list = tray.querySelector(".turn-tool-list");
  for (const card of runtime.pendingToolCards) {
    // Individual calls remain collapsed inside the group so several tools do
    // not turn one assistant reply into a wall of implementation detail.
    card.detail.open = false;
    list.append(card.detail);
    bindToolAccordion(card.detail, list);
  }
  runtime.pendingToolCards = [];
  updateToolTraySummary(tray);
}

/** Allow only one tool payload in a grouped reply to be open at a time. */
function bindToolAccordion(detail, list) {
  if (detail.dataset.accordionBound) return;
  detail.dataset.accordionBound = "true";
  detail.addEventListener("toggle", () => {
    if (!detail.open) return;
    for (const sibling of list.querySelectorAll(".tool-event[open]")) {
      if (sibling !== detail) sibling.open = false;
    }
  });
}

/** Build one disclosure that can summarize any number of tool calls. */
function createToolTray() {
  const tray = document.createElement("details");
  const summary = document.createElement("summary");
  const icon = document.createElement("span");
  icon.className = "turn-tools-icon";
  icon.textContent = "⚙";
  const label = document.createElement("span");
  label.className = "turn-tools-label";
  const caret = createToolTrayCaret();
  summary.append(icon, label, caret);
  const list = document.createElement("div");
  list.className = "turn-tool-list";
  tray.append(summary, list);
  return tray;
}

/** Create a consistently aligned chevron without relying on font glyph metrics. */
function createToolTrayCaret() {
  const namespace = "http://www.w3.org/2000/svg";
  const caret = document.createElementNS(namespace, "svg");
  caret.classList.add("turn-tools-caret");
  caret.setAttribute("viewBox", "0 0 16 16");
  caret.setAttribute("aria-hidden", "true");
  const path = document.createElementNS(namespace, "path");
  path.setAttribute("d", "M3.5 6 8 10.5 12.5 6");
  path.setAttribute("fill", "none");
  path.setAttribute("stroke", "currentColor");
  path.setAttribute("stroke-width", "2");
  path.setAttribute("stroke-linecap", "round");
  path.setAttribute("stroke-linejoin", "round");
  caret.append(path);
  return caret;
}

/** Keep the collapsed tagline accurate as later tool calls join the reply. */
function updateToolTraySummary(tray) {
  const tools = [...tray.querySelectorAll(".tool-event")];
  const names = tools.map((tool) => tool.querySelector(".tool-heading strong")?.textContent);
  const label = tray.querySelector(".turn-tools-label");
  label.textContent = tools.length === 1
    ? `Used ${names[0] || "a tool"}`
    : `Used ${tools.length} tools`;
  tray.title = names.filter(Boolean).join(", ");
}

function appendResult(value) {
  const panel = document.createElement("div");
  panel.className = "result-event";
  const contents = document.createElement("pre");
  contents.textContent = pretty(value);
  panel.append(contents);
  ui.conversation.append(panel);
  scrollConversation();
}

/** Display opted-in decision results separately from the assistant reply. */
function appendDecisionResult(item) {
  const panel = document.createElement("details");
  panel.className = "result-event";
  const title = document.createElement("summary");
  title.textContent = `Decision: ${item.value?.decision || "result"}`;
  const contents = document.createElement("pre");
  contents.textContent = pretty(item.value);
  panel.append(title, contents);
  ui.conversation.append(panel);
  scrollConversation();
}

function scrollConversation() {
  ui.conversation.scrollTop = ui.conversation.scrollHeight;
}

/** Render canonical output while tolerating adapter-specific event ordering. */
function renderOutput(items, fallback = "") {
  let displayedText = false;
  for (const item of items || []) displayedText = renderOutputItem(item) || displayedText;
  closeThinkingBoundary();
  if (!displayedText && fallback) appendTurn("assistant", fallback);
}

function renderOutputItem(item) {
  if (item.type === "message") {
    closeThinkingBoundary();
    const text = (item.content || []).map((part) => part.text || "").join("");
    if (text) appendTurn("assistant", text);
    return Boolean(text);
  }
  if (item.type === "thinking") {
    const text = (item.content || []).map((part) => part.text || "").join("");
    if (text) appendThinking(text, item.agent);
  }
  if (item.type === "ui_event") appendUIEvent(item);
  if (item.type === "agent_activity") appendAgentActivity(item);
  if (item.type === "agent_metadata") appendAgentMetadata(item);
  if (item.type === "decision_result") appendDecisionResult(item);
  if (item.type === "tool_call") {
    closeThinkingBoundary();
    appendToolCall(item.name, item.arguments, item.id);
  }
  if (item.type === "tool_result") {
    closeThinkingBoundary();
    appendToolResult(item.name, item.output, item.callId);
  }
  if (item.type === "output") {
    closeThinkingBoundary();
    appendResult(item.value);
  }
  return false;
}

/** Load agent identity and enable only its advertised transports. */
async function loadAgent() {
  const response = await api(endpoints.agent, { method: "GET" });
  const agent = await response.json();
  ui.agentName.textContent = agent.name || agent.id || "Unnamed agent";
  ui.agentDescription.textContent = agent.description || "No description provided.";
  ui.agentFramework.textContent = agent.framework || "custom";
  ui.agentMode.textContent = agent.mode || "managed";
  runtime.feedback = Boolean(agent.endpoints?.feedback && agent.feedback?.playground);
  if (runtime.feedback) harnestFeedback.restore();
  runtime.online = Boolean(agent.endpoints?.onlineEvaluations);
  if (runtime.online) await harnestOnline.checkAccess();
  runtime.inbox = Boolean(runtime.feedback && agent.endpoints?.feedbackInbox);
  if (runtime.inbox) await harnestFeedback.checkAccess();
  configureLiveTransport(agent);
  harnestAttachments.configure(agent);
  const agui = document.querySelector('.transport[data-transport="agui"]');
  agui.disabled = !agent.endpoints?.agui;
  agui.title = agui.disabled ? "AG-UI is disabled for this agent" : "";
}

/** Keep the Live control and any existing connection aligned with server discovery. */
function configureLiveTransport(agent) {
  runtime.liveEnabled = Boolean(agent.endpoints?.live);
  const button = document.querySelector('.transport[data-transport="live"]');
  button.disabled = !runtime.liveEnabled;
  // Explain disabled availability without offering a connection that cannot succeed.
  button.title = runtime.liveEnabled ? "" : "Live connections are disabled for this agent";
  // Reconnecting to an HTTP-only agent must not retain a stale live selection.
  if (!runtime.liveEnabled && runtime.transport === "live") {
    selectTransport(document.querySelector('.transport[data-transport="stream"]'));
  }
}

/** Switch developer views without discarding the conversation or retrieved context. */
async function selectWorkspace(name, { push = false } = {}) {
  name = workspaceNames.has(name) ? name : "chat";
  if (name === "feedback" && document.querySelector('[data-workspace="feedback"]').hidden) name = "chat";
  runtime.workspace = name;
  syncWorkspaceUrl(name, { push });
  const evaluating = name === "evals";
  document.body.classList.toggle("eval-mode", name !== "chat");
  ui.chatWorkspace.hidden = name !== "chat";
  ui.evalWorkspace.hidden = !evaluating;
  document.querySelector("#feedback-workspace").hidden = name !== "feedback";
  document.querySelector("#work-workspace").hidden = name !== "work";

  ui.workspaceEyebrow.textContent = evaluating ? "Evaluation" : "Playground";
  ui.workspaceTitle.textContent = evaluating ? "Evals" : "Conversation";
  ui.inspector.classList.remove("open");
  ui.inspectorToggle.setAttribute("aria-expanded", "false");
  for (const button of document.querySelectorAll(".workspace-nav-item")) {
    const active = button.dataset.workspace === name;
    button.classList.toggle("active", active);
    button.setAttribute("aria-pressed", String(active));
  }
  if (name === "feedback") {
    ui.workspaceEyebrow.textContent = "Feedback";
    ui.workspaceTitle.textContent = "Reviewer inbox";
    await harnestFeedback.openInbox();
  }
  if (name === "work") {
    ui.workspaceEyebrow.textContent = "Runtime"; ui.workspaceTitle.textContent = "Tasks & schedules";
    await harnestWork.open(api);
  }
  if (evaluating) {
    if (!runtime.evalCatalog) await loadEvals();
    if (typeof harnestBuilder !== "undefined") await harnestBuilder.openEvals(api, runtime.evalCatalog);
  }
}

/** Refresh validated suites and the effective installed metric catalog. */
async function loadEvals() {
  const response = await api(endpoints.evals, { method: "GET" });
  const catalog = await response.json();
  runtime.evalCatalog = catalog;
  renderEvalCatalog(catalog);
}

function renderEvalCatalog(catalog) {
  const suites = catalog.suites || [];
  ui.evalSuite.replaceChildren();
  for (const suite of suites) {
    const option = document.createElement("option");
    option.value = suite.id;
    option.textContent = `${suite.name} · ${suite.caseCount} case${suite.caseCount === 1 ? "" : "s"}`;
    ui.evalSuite.append(option);
  }
  const empty = suites.length === 0;
  ui.evalEmpty.hidden = !empty;
  ui.evalContent.hidden = empty;
  renderEvalCatalogSummary(catalog);
  if (typeof harnestBuilder !== "undefined") harnestBuilder.syncEvalSelection();
}

function renderEvalCatalogSummary(catalog) {
  const suites = catalog.suites || [];
  const cases = suites.reduce((total, suite) => total + suite.caseCount, 0);
  const custom = (catalog.metrics || []).filter((metric) => metric.custom).length;
  ui.evalCatalogSummary.replaceChildren(
    evalStat("Suites", suites.length),
    evalStat("Cases", cases),
    evalStat("Configured metrics", `${(catalog.metrics || []).length}${custom ? ` · ${custom} custom` : ""}`),
  );
}

function evalStat(label, value) {
  const card = document.createElement("div");
  card.className = "eval-stat";
  const caption = document.createElement("span");
  caption.textContent = label;
  const number = document.createElement("strong");
  number.textContent = String(value);
  card.append(caption, number);
  return card;
}

async function runEval(event) {
  event.preventDefault();
  if (!ui.evalSuite.value) return;
  clearError();
  ui.evalRun.disabled = true;
  ui.evalRun.textContent = "Running…";
  setStatus("Running eval", "pending");
  try {
    const response = await api(endpoints.evalRun, {
      method: "POST",
      body: JSON.stringify({
        suiteId: ui.evalSuite.value,
        trajectory: ui.evalTrajectory.value,
      }),
    });
    const result = await response.json();
    renderEvalResult(result);
    setStatus(result.status === "passed" ? "Eval passed" : "Eval failed", result.status === "passed" ? "ok" : "error");
  } catch (error) {
    showError(error);
  } finally {
    ui.evalRun.disabled = false;
    ui.evalRun.textContent = "Run eval";
  }
}

function renderEvalResult(result) {
  ui.evalResults.replaceChildren(evalRunSummary(result));
  if (result.failure) ui.evalResults.append(evalFailure(result.failure));
  const metrics = document.createElement("div");
  metrics.className = "eval-metrics";
  for (const metric of result.metrics || []) metrics.append(evalMetric(metric));
  if (metrics.childElementCount) ui.evalResults.append(metrics);
  for (const item of result.cases || []) ui.evalResults.append(evalCase(item));
}

function evalRunSummary(result) {
  const card = document.createElement("article");
  card.className = "eval-summary-card";
  card.dataset.status = result.status;
  const title = document.createElement("div");
  const heading = document.createElement("h3");
  heading.textContent = result.status === "passed" ? "Evaluation passed" : "Evaluation failed";
  const copy = document.createElement("p");
  copy.textContent = `${result.suiteId} · ${result.trajectory} trajectory`;
  title.append(heading, copy);
  card.append(
    title,
    evalSummaryNumber("Passed", result.summary.passedCases),
    evalSummaryNumber("Failed", result.summary.failedCases),
    evalSummaryNumber("Duration", `${result.durationMs} ms`),
  );
  return card;
}

function evalSummaryNumber(label, value) {
  const item = document.createElement("div");
  item.className = "eval-summary-number";
  const number = document.createElement("strong");
  number.textContent = String(value);
  const caption = document.createElement("span");
  caption.textContent = label;
  item.append(number, caption);
  return item;
}

function evalFailure(message) {
  const block = document.createElement("div");
  block.className = "eval-failure";
  block.textContent = message;
  return block;
}

function evalMetric(metric) {
  const card = document.createElement("article");
  card.className = "eval-metric";
  const heading = document.createElement("div");
  heading.className = "eval-metric-heading";
  const name = document.createElement("strong");
  name.textContent = metric.name;
  heading.append(name, evalBadge(metric.status));
  const score = document.createElement("p");
  score.textContent = `score ${evalNumber(metric.score)} · threshold ${evalNumber(metric.threshold)}`;
  card.append(heading, score);
  return card;
}

function evalBadge(status) {
  const badge = document.createElement("span");
  badge.className = "eval-badge";
  badge.dataset.status = status;
  badge.textContent = status;
  return badge;
}

function evalNumber(value) {
  return typeof value === "number" ? value.toFixed(3).replace(/0+$/, "").replace(/\.$/, "") : "—";
}

function evalCase(item) {
  const disclosure = document.createElement("details");
  disclosure.className = "eval-case";
  disclosure.open = item.status === "failed";
  const summary = document.createElement("summary");
  const title = document.createElement("span");
  title.className = "eval-case-title";
  const name = document.createElement("strong");
  name.textContent = item.id;
  const count = document.createElement("small");
  count.textContent = `${item.results.length} metric invocation${item.results.length === 1 ? "" : "s"}`;
  title.append(name, count);
  summary.append(title, evalBadge(item.status));
  const results = document.createElement("div");
  results.className = "eval-case-results";
  for (const invocation of item.results) results.append(evalInvocation(invocation));
  disclosure.append(summary, results);
  return disclosure;
}

function evalInvocation(invocation) {
  const card = document.createElement("article");
  card.className = "eval-invocation";
  const heading = document.createElement("div");
  heading.className = "eval-invocation-heading";
  const title = document.createElement("strong");
  title.textContent = `${invocation.metric} · ${evalNumber(invocation.score)} / ${evalNumber(invocation.threshold)}`;
  heading.append(title, evalBadge(invocation.status));
  const evidence = document.createElement("div");
  evidence.className = "eval-evidence";
  appendEvalEvidence(evidence, "Prompt", invocation.prompt);
  appendEvalEvidence(evidence, "Expected response", invocation.expectedResponse);
  appendEvalEvidence(evidence, "Actual response", invocation.actualResponse);
  appendEvalEvidence(evidence, "Expected tools", invocation.expectedToolCalls);
  appendEvalEvidence(evidence, "Actual tools", invocation.actualToolCalls);
  card.append(heading, evidence);
  return card;
}

function appendEvalEvidence(parent, label, value) {
  if (!value) return;
  const section = document.createElement("section");
  const caption = document.createElement("span");
  caption.textContent = label;
  const content = document.createElement("pre");
  content.textContent = value;
  section.append(caption, content);
  parent.append(section);
}

/** Refresh only the selection and credentials that initiated this request. */
async function loadSessions(preferredId = runtime.sessionId, restoreTranscript = true) {
  const id = runtime.sessionId, token = ui.token.value;
  const response = await api(endpoints.sessions, { method: "GET" });
  const body = await response.json();
  // Idle recovery must yield to a user action before issuing any follow-up lookup.
  if (!selectionMatches(id, token)) return;
  let sessions;
  try {
    sessions = await includePreferredSession(body.sessions || [], preferredId);
  } catch (error) {
    // A late lookup failure belongs to the abandoned selection, not the current UI.
    if (!selectionMatches(id, token)) return;
    // A missing bookmark can be replaced; a mistyped ID in the picker should still report an error.
    if (!preferredId || preferredId !== runtime.sessionId || !missingSession(error)) throw error;
    return replaceMissingSession(preferredId, token);
  }
  // The exact-session lookup is another network boundary where ownership may change.
  if (!selectionMatches(id, token)) return;
  replaceSessionOptions(sessions, preferredId);
  syncSessionUrl(runtime.sessionId);
  const selected = sessions.find((session) => session.id === runtime.sessionId);
  const loads = [loadSessionState(selected)];
  // Implicit creation already rendered the pending user turn; its new server
  // transcript is empty until the invocation begins and must not erase it.
  if (restoreTranscript) loads.push(loadSessionMessages());
  await Promise.all(loads);
}

/** Include an exact owned session even when it is outside the bounded list. */
async function includePreferredSession(sessions, preferredId) {
  if (!preferredId || sessions.some((session) => session.id === preferredId)) return sessions;
  const response = await api(`${endpoints.sessions}/${encodeURIComponent(preferredId)}`, { method: "GET" });
  return [await response.json(), ...sessions];
}

function replaceSessionOptions(sessions, preferredId) {
  ui.sessionSelect.replaceChildren();
  ui.sessionOptions.replaceChildren();
  if (!sessions.length) addSessionOption("", "No session", "Create one to begin");
  sessions.forEach((session, index) => addSessionOption(session.id, `Session ${index + 1}`, compactSessionId(session.id)));
  const available = sessions.some((session) => session.id === preferredId);
  setActiveSession(available ? preferredId : (sessions[0]?.id || ""));
  ui.sessionSelect.value = runtime.sessionId;
  syncSessionPicker();
  filterSessionOptions();
  ui.sessionId.textContent = runtime.sessionId || "Not created";
}

function addSessionOption(value, label, detail) {
  const option = document.createElement("option");
  option.value = value;
  option.textContent = label;
  option.dataset.detail = detail;
  ui.sessionSelect.append(option);

  const button = document.createElement("button");
  button.type = "button";
  button.className = "session-option harnest-select-option";
  button.dataset.value = value;
  button.setAttribute("role", "option");
  button.setAttribute("aria-label", value ? `${label}, ${value}` : label);
  button.innerHTML = `<span class="session-option-copy"><strong></strong><small></small></span><span class="harnest-select-check" aria-hidden="true">✓</span>`;
  button.querySelector("strong").textContent = label;
  button.querySelector("small").textContent = detail;
  button.addEventListener("click", () => chooseSession(value));
  button.addEventListener("keydown", moveSessionFocus);
  ui.sessionOptions.append(button);
}

function compactSessionId(sessionId) {
  if (!sessionId) return "Create one to begin";
  if (sessionId.length <= 20) return sessionId;
  return `${sessionId.slice(0, 12)}…${sessionId.slice(-6)}`;
}

/** Keep the compact mobile trigger named even when its visual caption is hidden. */
function syncSessionPicker() {
  const selected = ui.sessionSelect.selectedOptions[0];
  ui.sessionValue.textContent = selected?.textContent || "No session";
  ui.sessionTrigger.setAttribute("aria-label", `Active session: ${ui.sessionValue.textContent}`);
  ui.sessionValueDetail.textContent = selected?.dataset.detail || "Create one to begin";
  for (const option of ui.sessionOptions.querySelectorAll(".session-option")) {
    option.setAttribute("aria-selected", String(option.dataset.value === runtime.sessionId));
  }
}

function toggleSessionMenu(force) {
  const open = force ?? ui.sessionMenu.hidden;
  ui.sessionMenu.hidden = !open;
  ui.sessionTrigger.setAttribute("aria-expanded", String(open));
  if (open) {
    ui.sessionSearch.focus();
    return;
  }
  ui.sessionSearch.value = "";
  filterSessionOptions();
}

function chooseSession(sessionId) {
  toggleSessionMenu(false);
  ui.sessionSelect.value = sessionId;
  syncSessionPicker();
  runAction(() => changeSession(sessionId));
  ui.sessionTrigger.focus();
}

function moveSessionFocus(event) {
  const options = [...ui.sessionOptions.querySelectorAll(".session-option:not([hidden])")];
  if (!options.length) return;
  const index = options.indexOf(event.currentTarget);
  let target = index;
  if (event.key === "ArrowDown") target = (index + 1) % options.length;
  else if (event.key === "ArrowUp") target = (index - 1 + options.length) % options.length;
  else if (event.key === "Home") target = 0;
  else if (event.key === "End") target = options.length - 1;
  else if (event.key === "Escape") return closeSessionMenu();
  else return;
  event.preventDefault();
  options[target].focus();
}

/** Filter the bounded menu without fetching or retaining an unbounded catalog. */
function filterSessionOptions() {
  const query = ui.sessionSearch.value.trim().toLowerCase();
  let visible = 0;
  for (const option of ui.sessionOptions.querySelectorAll(".session-option")) {
    option.hidden = Boolean(query) && !option.dataset.value.toLowerCase().includes(query);
    if (!option.hidden) visible += 1;
  }
  ui.sessionSearchEmpty.hidden = visible > 0;
}

/** Resolve a full ID through the same ownership-scoped path used by deep links. */
async function selectSearchedSession() {
  const query = ui.sessionSearch.value.trim();
  const visible = ui.sessionOptions.querySelector(".session-option:not([hidden])");
  const sessionId = visible?.dataset.value || query;
  if (!sessionId) return;
  toggleSessionMenu(false);
  closeLiveSocket();
  if (visible) await changeSession(sessionId);
  else {
    await loadSessions(sessionId);
    await loadTraces();
  }
  setStatus("Session selected", "ok");
  ui.sessionTrigger.focus();
}

function closeSessionMenu() {
  toggleSessionMenu(false);
  ui.sessionTrigger.focus();
}

/** Only the session endpoint's own 404 confirms that a replacement is appropriate. */
function missingSession(error) {
  return error.status === 404 && error.message === "Session not found";
}

/** Bind asynchronous view updates to the session and credentials that requested them. */
function selectionMatches(id, token) {
  return runtime.sessionId === id && ui.token.value === token;
}

/** Recovery also yields while an invocation owns the current conversation. */
function stillSelected(id, token) {
  return selectionMatches(id, token) && !runtime.busy;
}

/** Replace a confirmed missing session without touching the composer draft. */
function replaceMissingSession(id, token) {
  if (!stillSelected(id, token)) return;
  const current = runtime.replacement;
  if (current?.id === id && current.token === token) return current.promise;
  const replacement = {id, token};
  runtime.replacement = replacement;
  replacement.promise = createSession(true, replacement).finally(() => {
    if (runtime.replacement === replacement) runtime.replacement = null;
  });
  return replacement.promise;
}

/** Read the selected session only after the reload supervisor has replaced the process. */
async function reconcileReload() {
  const id = runtime.sessionId, token = ui.token.value;
  const response = await api("/_harnest/generation", {cache: "no-store"});
  const generation = await response.text();
  if (generation === runtime.generation || !stillSelected(id, token)) return;
  try {
    await api(`${endpoints.sessions}/${encodeURIComponent(id)}`, {cache: "no-store"});
    if (!stillSelected(id, token)) return;
  } catch (error) {
    if (!missingSession(error)) throw error;
    if (!stillSelected(id, token)) return;
    if (!await replaceMissingSession(id, token)) return;
  }
  if (ui.token.value !== token) return;
  runtime.generation = generation;
}

/** Share foreground and background checks so a restart creates at most one replacement. */
function checkReload() {
  if (runtime.replacement) return runtime.replacement.promise;
  if (!runtime.generation || !runtime.sessionId || runtime.busy) return;
  if (!runtime.reloadCheck) {
    runtime.reloadCheck = reconcileReload().finally(() => { runtime.reloadCheck = null; });
  }
  return runtime.reloadCheck;
}

/** Retry silently while the server is starting; keep the current session on transient failures. */
function monitorReload() {
  if (!runtime.generation) return;
  const probe = () => {
    if (!document.hidden) checkReload()?.catch(() => {});
  };
  window.setInterval(probe, 3000);
  document.addEventListener("visibilitychange", probe);
  window.addEventListener("focus", probe);
}

/** Create a session, keeping the draft on recovery and the current turn on implicit creation. */
async function createSession(clearConversation = true, missing = null) {
  setStatus("Creating session…");
  const response = await api(endpoints.sessions, { method: "POST", body: "{}" });
  const session = await response.json();
  if (missing) {
    if (!stillSelected(missing.id, missing.token)) return;
    if (typeof harnestAgui !== "undefined") harnestAgui.forget(missing.id);
  }
  // Only this transition can inherit the expired session's files, even if the list refresh takes longer.
  setActiveSession(session.id, {clearConversation, preserveAttachments: Boolean(missing)});
  syncSessionUrl(session.id);
  closeLiveSocket();
  await loadSessions(session.id, clearConversation);
  // A user action during the refresh cancels the remainder of background recovery.
  if (missing && !stillSelected(session.id, missing.token)) return;
  await loadTraces(Boolean(missing));
  // Trace loading must not publish recovery status over a newer session or credential choice.
  if (missing && !stillSelected(session.id, missing.token)) return;
  clearError();
  setStatus(missing ? "Previous session expired. New session ready." : "Session ready", "ok");
  return session.id;
}

/** Preserve the current draft or rendered turn when creating an implicit session. */
async function ensureSession() {
  // A pending attachment must receive its asset ID from this same session.
  return runtime.sessionId || createSession(false);
}

/** Render state only while its original session and credential context still owns the view. */
async function loadSessionState(selected = null) {
  const id = runtime.sessionId, token = ui.token.value;
  // An empty selection clears state without making an unscoped request.
  if (!runtime.sessionId) {
    renderSessionState({});
    ui.sessionId.textContent = "Not created";
    return;
  }
  let session = selected;
  // List responses may already include the selected state, avoiding a second request.
  if (!session) {
    const response = await api(`${endpoints.sessions}/${encodeURIComponent(id)}`, { method: "GET" });
    session = await response.json();
  }
  // The picker or credentials may have changed while the session was being read.
  if (!selectionMatches(id, token)) return;
  renderSessionState(session.state || {});
  ui.sessionId.textContent = session.id;
}

/** Restore the portable transcript only while its requesting selection still owns the view. */
async function loadSessionMessages() {
  const id = runtime.sessionId, token = ui.token.value;
  // No selected session owns a transcript to fetch.
  if (!runtime.sessionId) return resetConversation();
  const path = `${endpoints.sessions}/${encodeURIComponent(id)}/messages`;
  const response = await api(path, { method: "GET" });
  const body = await response.json();
  // A late response must never erase a newer conversation.
  if (!selectionMatches(id, token)) return;
  renderSessionMessages(body.messages || []);
}

function renderSessionMessages(messages) {
  resetConversation();
  for (const message of messages) renderSessionMessage(message);
  if (runtime.feedback) harnestFeedback.restore();
}

function renderSessionMessage(message) {
  const content = sessionMessageText(message.content);
  if (!content) return;
  if (message.role === "user") appendTurn("user", content);
  else if (message.role === "assistant" || message.role === "system") {
    const turn = appendTurn("assistant", content).closest(".turn");
    if (message.role === "assistant" && message.id) turn.dataset.assistantMessage = message.id;
  }
  else appendResult(message.content);
}

/** Render ordered text and attachment labels without exposing raw data or asset IDs. */
function sessionMessageText(content) {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return content == null ? "" : pretty(content);
  let text = "";
  // Keep every attachment visible, including alongside ordinary message text.
  for (const part of content) {
    // The browser draft and the stored transcript use different metadata spellings.
    if (["asset_ref", "image", "audio", "video", "file"].includes(part?.type)) {
      text += `\n📎 ${part.filename || part.mediaType || part.mime_type || part.type}\n`;
    } else if (part?.type === "text") {
      // Preserve adjacent text segments without adding whitespace.
      text += part.text || "";
    }
  }
  return text.trim() || pretty(content);
}

function sessionIdFromLocation() {
  return new URLSearchParams(window.location.search).get(sessionQueryKey)?.trim() || "";
}

/** Keep the selected session shareable without persisting identity or tokens. */
function syncSessionUrl(sessionId) {
  const url = new URL(window.location.href);
  if (sessionId) url.searchParams.set(sessionQueryKey, sessionId);
  else url.searchParams.delete(sessionQueryKey);
  window.history.replaceState(window.history.state, "", url);
}

/** Read the active workspace from the URL, defaulting to the conversation. */
function workspaceFromLocation() {
  const name = new URLSearchParams(window.location.search).get(workspaceQueryKey)?.trim() || "";
  return workspaceNames.has(name) ? name : "chat";
}

/** Keep the active workspace shareable so browser back/forward follows tab changes. */
function syncWorkspaceUrl(name, { push = false } = {}) {
  const url = new URL(window.location.href);
  // Retired embedded Studio bookmarks return to Chat without losing the session.
  url.searchParams.delete("studioView");
  if (name && name !== "chat") url.searchParams.set(workspaceQueryKey, name);
  else url.searchParams.delete(workspaceQueryKey);
  window.history[push ? "pushState" : "replaceState"](window.history.state, "", url);
}

function renderSessionState(state) {
  const empty = !state || typeof state !== "object" || Object.keys(state).length === 0;
  ui.sessionState.hidden = false;
  ui.sessionStateEmpty.hidden = !empty;
  ui.sessionState.textContent = pretty(state || {});
}

/** Keep trace responses and errors scoped to the session and credentials that requested them. */
async function loadTraces(silent = false) {
  const id = runtime.sessionId, token = ui.token.value;
  // An empty selection has no trace history to query.
  if (!runtime.sessionId) {
    renderTraces([]);
    return;
  }
  try {
    const query = new URLSearchParams({ sessionId: id });
    const response = await api(`${endpoints.traces}?${query}`, { method: "GET" });
    const body = await response.json();
    // Background recovery cannot replace traces after the user changes ownership.
    if (!selectionMatches(id, token)) return;
    renderTraces(body.traces || []);
  } catch (error) {
    // Errors from an abandoned selection must not interrupt the current conversation.
    if (!silent && selectionMatches(id, token)) throw error;
  }
}

function renderTraces(traces) {
  runtime.traces = traces;
  ui.traceCount.textContent = String(traces.length);
  const selected = traces.find((trace) => trace.id === runtime.selectedTraceId) || traces[0];
  runtime.selectedTraceId = selected?.id || "";
  renderTraceRuns();
  renderTrace(selected);
  renderLogs();
}

function renderTraceRuns() {
  ui.traceRuns.replaceChildren();
  runtime.traces.slice(0, 6).forEach((trace, index) => {
    const button = document.createElement("button");
    button.type = "button";
    button.className = "trace-run";
    button.textContent = `Run ${runtime.traces.length - index}`;
    button.classList.toggle("active", trace.id === runtime.selectedTraceId || (!runtime.selectedTraceId && index === 0));
    button.addEventListener("click", () => selectTrace(trace.id));
    ui.traceRuns.append(button);
  });
}

function selectTrace(traceId) {
  runtime.selectedTraceId = traceId;
  renderTraceRuns();
  renderTrace(runtime.traces.find((trace) => trace.id === traceId));
}

function renderTrace(trace) {
  const available = Boolean(trace);
  ui.traceEmpty.hidden = available;
  ui.traceTimeline.hidden = !available;
  ui.traceTimeline.replaceChildren();
  ui.traceTitle.textContent = available ? traceTitle(trace) : "No trace yet";
  ui.traceStatus.textContent = trace?.status || "Idle";
  ui.traceStatus.dataset.status = trace?.status || "idle";
  ui.traceId.textContent = trace?.id || "Not created";
  if (trace?.id && runtime.sessionId) void loadRecordedSteps(trace, runtime.sessionId, ui.token.value);
  for (const entry of trace?.entries || []) {
    if (entry.category !== "log") ui.traceTimeline.append(traceEntry(entry));
  }
}

/** Fetch only step names and completion times for the still-selected run. */
async function loadRecordedSteps(trace, sessionId, token) {
  const query = new URLSearchParams({ sessionId });
  const steps = [];
  try {
    do {
      const path = `${endpoints.responses}/${encodeURIComponent(trace.id)}/steps?${query}`;
      const page = await (await api(path, { method: "GET" })).json();
      if (!selectionMatches(sessionId, token) || ui.traceId.textContent !== trace.id) return;
      steps.push(...page.steps);
      if (!page.nextCursor) break;
      query.set("cursor", page.nextCursor);
    } while (true);
  } catch {
    // Transient runs and older servers have no durable history.
    return;
  }
  ui.traceTimeline.querySelectorAll('[data-category="step"]').forEach(item => item.remove());
  for (const step of steps.sort((a, b) => a.completedAt - b.completedAt)) {
    const item = traceEntry({ category: "step", message: step.name });
    item.querySelector("small").textContent = "Recorded step";
    const time = item.querySelector("time");
    const completed = new Date(step.completedAt * 1000);
    time.dateTime = completed.toISOString();
    time.textContent = completed.toLocaleTimeString();
    ui.traceTimeline.append(item);
  }
}

function sessionLogs() {
  return runtime.traces.flatMap((trace, index) =>
    (trace.entries || [])
      .filter((entry) => entry.category === "log")
      .map((entry) => ({ entry, trace, run: runtime.traces.length - index })),
  );
}

function normalizedLogLevel(level) {
  const value = String(level || "INFO").toUpperCase();
  if (["CRITICAL", "FATAL", "ERROR"].includes(value)) return "error";
  if (["WARN", "WARNING"].includes(value)) return "warning";
  if (value === "DEBUG") return "debug";
  return "info";
}

function logMatches(item) {
  const level = normalizedLogLevel(item.entry.level);
  if (runtime.logLevel !== "all" && level !== runtime.logLevel) return false;
  const searchable = `${item.entry.message} ${item.entry.level} ${pretty(item.entry.detail || {})}`.toLowerCase();
  return searchable.includes(runtime.logQuery);
}

function renderLogs() {
  const logs = sessionLogs();
  const visible = logs.filter(logMatches);
  ui.logCount.textContent = String(logs.length);
  ui.logSummary.textContent = `${visible.length} of ${logs.length}`;
  ui.logsEmpty.hidden = visible.length > 0;
  ui.logsList.hidden = visible.length === 0;
  ui.logsList.replaceChildren(...visible.map(logEntry));
}

function logEntry(item) {
  const row = document.createElement("li");
  const level = normalizedLogLevel(item.entry.level);
  row.className = "log-entry";
  row.dataset.level = level;
  const heading = document.createElement("div");
  heading.className = "log-entry-heading";
  const badge = document.createElement("span");
  badge.className = "log-level-badge";
  badge.textContent = item.entry.level || "INFO";
  const run = document.createElement("span");
  run.textContent = `Run ${item.run} · +${Math.max(0, Math.round(Number(item.entry.offsetMs) || 0))}ms`;
  heading.append(badge, run);
  const message = document.createElement("strong");
  message.textContent = item.entry.message;
  row.append(heading, message);
  appendTraceDetail(row, item.entry.detail);
  return row;
}

function traceTitle(trace) {
  const duration = trace.durationMs == null ? "in progress" : `${Math.round(trace.durationMs)} ms`;
  const labels = { response: "JSON response", stream: "SSE stream", live: "Live WebSocket" };
  return `${labels[trace.transport] || "Agent request"} · ${duration}`;
}

function traceEntry(entry) {
  const item = document.createElement("li");
  item.className = "trace-entry";
  item.dataset.category = entry.category;
  const mark = document.createElement("span");
  mark.className = "trace-entry-mark";
  mark.textContent = traceMark(entry.category);
  const copy = document.createElement("div");
  copy.className = "trace-entry-copy";
  const title = document.createElement("strong");
  title.textContent = entry.message;
  const category = document.createElement("small");
  category.textContent = entry.category === "log" ? `${entry.level} log` : entry.category;
  copy.append(title, category);
  appendTraceDetail(copy, entry.detail);
  const time = document.createElement("time");
  time.textContent = `+${Math.max(0, Math.round(Number(entry.offsetMs) || 0))}ms`;
  item.append(mark, copy, time);
  return item;
}

function traceMark(category) {
  if (category === "tool") return "↯";
  if (category === "log") return "≡";
  if (category === "error") return "!";
  return "•";
}

function appendTraceDetail(parent, detail) {
  if (!detail || !Object.keys(detail).length) return;
  const disclosure = document.createElement("details");
  disclosure.className = "trace-detail";
  const summary = document.createElement("summary");
  summary.textContent = "Details";
  const contents = document.createElement("pre");
  contents.textContent = pretty(detail);
  disclosure.append(summary, contents);
  parent.append(disclosure);
}

function selectInspectorView(view) {
  runtime.inspectorView = view;
  const tracing = view === "trace";
  const logging = view === "logs";
  ui.stateView.hidden = tracing || logging;
  ui.traceView.hidden = !tracing;
  ui.logsView.hidden = !logging;
  ui.stateTab.classList.toggle("active", !tracing && !logging);
  ui.traceTab.classList.toggle("active", tracing);
  ui.logsTab.classList.toggle("active", logging);
  ui.stateTab.setAttribute("aria-selected", String(!tracing && !logging));
  ui.traceTab.setAttribute("aria-selected", String(tracing));
  ui.logsTab.setAttribute("aria-selected", String(logging));
  ui.inspectorToggle.textContent = logging ? "Logs" : tracing ? "Trace" : "State";
  if (tracing || logging) runAction(loadTraces);
}

function refreshInspector() {
  return runtime.inspectorView === "state" ? loadSessionState() : loadTraces();
}

function selectLogLevel(button) {
  runtime.logLevel = button.dataset.level;
  for (const option of ui.logLevels.querySelectorAll(".log-level")) {
    const active = option === button;
    option.classList.toggle("active", active);
    option.setAttribute("aria-pressed", String(active));
  }
  renderLogs();
}

function startTracePolling() {
  stopTracePolling();
  loadTraces(true);
  runtime.traceTimer = window.setInterval(() => loadTraces(true), 600);
}

function stopTracePolling() {
  if (runtime.traceTimer !== null) window.clearInterval(runtime.traceTimer);
  runtime.traceTimer = null;
}

/** Require a terminal response from the selected transport before declaring success. */
async function sendResponse(input) {
  const sessionId = await ensureSession();
  if (runtime.transport === "agui") return harnestAgui.run(sessionId, input);
  if (runtime.transport === "live") return sendLive(input, sessionId);
  const stream = runtime.transport === "stream";
  const response = await api(endpoints.responses, {
    method: "POST",
    body: JSON.stringify({ input, sessionId, stream }),
  });
  // A clean HTTP EOF can still interrupt a response between two complete frames.
  if (stream) {
    let completed = false;
    /** Record terminal delivery after the normal renderer accepts the frame. */
    function receive(frame) {
      handleStreamFrame(frame);
      // Pending actions also arrive in a response.completed frame.
      if (frame.type === "response.completed") completed = true;
    }
    await consumeSse(response, receive);
    // Leave partial text visible and route the failure through the standard retry UI.
    if (!completed) throw new Error("Stream ended before the response completed. The answer may be incomplete.");
    return;
  }
  renderCompleted(await response.json());
}

function renderCompleted(response, actionTransport = runtime.transport) {
  clearTypingIndicator();
  if (response.status === "requires_action") {
    renderRequiredAction(response.requiredAction, actionTransport);
    return;
  }
  renderOutput(response.output, response.outputText);
  if (response.result !== undefined && !(response.output || []).some((item) => item.type === "output")) {
    appendResult(response.result);
  }
  if (runtime.feedback) harnestFeedback.completed(response);
}

/** Route resumable actions to the protocol endpoint that owns their ID. */
function renderRequiredAction(action, transport) {
  if (action?.type === "human_approval") {
    appendApproval(action);
    return;
  }
  if (action?.type === "client_tool") {
    appendClientToolAction(action, transport);
    return;
  }
  throw new Error(`Unsupported required action: ${action?.type || "missing type"}`);
}

/** Render a prominent decision card only while an approval is pending. */
function appendApproval(action) {
  clearTypingIndicator();
  if (!action?.id) throw new Error("Approval response did not include an id");
  const panel = document.createElement("section");
  panel.className = "approval-event";
  const title = document.createElement("strong");
  title.textContent = action.action || "Human approval required";
  const message = document.createElement("p");
  message.textContent = action.message || "Approve this protected action?";
  const controls = document.createElement("div");
  controls.className = "approval-actions";
  const deny = approvalButton("Deny", "deny", "approval-button approval-button-deny");
  const approve = approvalButton("Approve", "approve", "approval-button approval-button-approve");
  for (const button of [deny, approve]) {
    button.addEventListener("click", () => decideApproval(action.id, button.dataset.decision, panel));
  }
  controls.append(deny, approve);
  panel.append(title, message, controls);
  ui.conversation.append(panel);
  scrollConversation();
  setStatus("Human approval required", "pending");
}

function approvalButton(label, decision, className) {
  const button = document.createElement("button");
  button.type = "button";
  button.className = className;
  button.dataset.decision = decision;
  button.textContent = label;
  return button;
}

/** Submit a one-time decision and surface resumed agent work in the chat. */
async function decideApproval(approvalId, decision, panel) {
  const buttons = panel.querySelectorAll("button");
  for (const button of buttons) button.disabled = true;
  clearError();
  // A denied run also continues: the model is told unless the tool says otherwise.
  startAgentResume(decision === "approve" ? "Resuming agent after approval…" : "Resuming agent after denial…");
  try {
    const response = await api(`/approvals/${encodeURIComponent(approvalId)}`, {
      method: "POST",
      body: JSON.stringify({ decision }),
    });
    const body = await response.json();
    await completeApprovalDecision(body, decision, panel);
  } catch (error) {
    if (approvalIsUnavailable(error)) {
      stopAgentResume();
      markApprovalUnavailable(panel);
      setStatus("Approval no longer available", "error");
      return;
    }
    for (const button of buttons) button.disabled = false;
    finishFailedRequest(error);
  }
}

function startAgentResume(message) {
  runtime.busy = true;
  runtime.responseAssistantTurn = null;
  ui.send.disabled = true;
  showTypingIndicator();
  startTracePolling();
  setStatus(message);
}

function stopAgentResume() {
  runtime.busy = false;
  ui.send.disabled = false;
  clearTypingIndicator();
  stopTracePolling();
  loadTraces(true);
}

async function completeApprovalDecision(body, decision, panel) {
  markApprovalResolved(panel, decision);
  if (body.status === "denied") {
    stopAgentResume();
    setStatus("Action denied", "ok");
    await loadSessionState();
    return;
  }
  // The approval decision arrived over HTTP, so any following client-tool
  // boundary must resume through its HTTP endpoint even if the run began Live.
  renderCompleted(body, "response");
  await finishRequest(
    body.status === "requires_action" ? "Another action is required" : "Response complete",
  );
  if (body.status === "requires_action") {
    const message = body.requiredAction?.type === "client_tool"
      ? "Client tool result required"
      : "Human approval required";
    setStatus(message, "pending");
  }
}

/** Collapse a consumed approval into a quiet, durable workflow event. */
function markApprovalResolved(panel, decision) {
  const approved = decision === "approve";
  const action = panel.querySelector("strong")?.textContent || "Protected action";
  const marker = document.createElement("span");
  marker.className = "approval-resolution-marker";
  marker.setAttribute("aria-hidden", "true");
  marker.textContent = approved ? "✓" : "×";
  const copy = document.createElement("span");
  copy.className = "approval-resolution-copy";
  const summary = document.createElement("span");
  summary.textContent = approved
    ? "You approved this workflow step"
    : "You denied this workflow step";
  const detail = document.createElement("small");
  detail.textContent = action;
  copy.append(summary, detail);
  panel.className = "approval-resolution";
  panel.dataset.status = approved ? "approved" : "denied";
  panel.replaceChildren(marker, copy);
}

function approvalIsUnavailable(error) {
  return error instanceof ApiError && [404, 409, 504].includes(error.status);
}

function markApprovalUnavailable(panel) {
  // A suspended Python task cannot survive expiry or a server restart, so the
  // card must not imply that retrying the same one-time decision can resume it.
  panel.dataset.status = "unavailable";
  const note = document.createElement("small");
  note.className = "approval-note";
  note.textContent = "This approval is no longer pending. Send the request again.";
  panel.querySelector(".approval-actions")?.replaceWith(note);
}

/** Render a host-owned tool request without misrepresenting it as approval. */
function appendClientToolAction(action, transport) {
  if (!action?.id || !action?.name) throw new Error("Client tool response is incomplete");
  if (runtime.clientToolCards.has(action.id)) return;
  clearTypingIndicator();
  const panel = document.createElement("section");
  panel.className = "client-tool-action";
  panel.dataset.status = "pending";
  const heading = document.createElement("div");
  heading.className = "client-tool-heading";
  const title = document.createElement("strong");
  title.textContent = action.name;
  const status = document.createElement("small");
  status.textContent = action.privateInput ? "Private input · only the authored response reaches the model" : "Client tool · awaiting host result";
  heading.append(title, status);
  const argumentsLabel = document.createElement("span");
  argumentsLabel.className = "client-tool-label";
  argumentsLabel.textContent = "Arguments";
  const argumentsValue = document.createElement("pre");
  argumentsValue.textContent = pretty(action.arguments ?? {});
  const form = clientToolResultForm(action, transport, panel);
  panel.append(heading, argumentsLabel, argumentsValue, form);
  runtime.clientToolCards.set(action.id, panel);
  ui.conversation.append(panel);
  scrollConversation();
  setStatus("Client tool result required", "pending");
}

/** Display private schemas separately from public tool arguments and submitted values. */
function clientToolResultForm(action, transport, panel) {
  const form = document.createElement("form");
  form.className = "client-tool-result";
  const label = document.createElement("label");
  label.textContent = action.privateInput ? "Private input JSON" : "Result JSON";
  const input = document.createElement("textarea");
  input.rows = 3;
  input.placeholder = action.privateInput ? '{"value": "..."}' : '{"result": "..."}';
  input.autocomplete = "off";
  input.spellcheck = false;
  if (action.privateInput && action.inputSchema) {
    const schema = document.createElement("pre");
    schema.textContent = pretty(action.inputSchema);
    form.append(schema);
  }
  input.setAttribute("aria-label", `Result for ${action.name}`);
  const submit = document.createElement("button");
  submit.type = "submit";
  submit.className = "approval-button approval-button-approve";
  submit.textContent = action.privateInput ? "Submit private input" : "Submit result";
  label.append(input);
  form.append(label, submit);
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    submitClientToolResult(action, transport, panel, input, submit);
  });
  return form;
}

/** Clear private values before transport, including when the server rejects the request. */
async function submitClientToolResult(action, transport, panel, input, submit) {
  clearError();
  let output;
  try {
    output = JSON.parse(input.value);
  } catch (_error) {
    if (action.privateInput) input.value = "";
    showError(new Error("Client tool result must be valid JSON"));
    return;
  }
  submit.disabled = true;
  panel.dataset.status = "submitting";
  if (action.privateInput) input.value = "";
  startAgentResume("Resuming agent with client tool result…");
  try {
    if (transport === "live") {
      submitLiveClientToolResult(action.id, output);
      markClientToolSubmitted(panel);
      return;
    }
    const response = await api(`/client-tools/${encodeURIComponent(action.id)}`, {
      method: "POST",
      body: JSON.stringify({ output }),
    });
    const body = await response.json();
    markClientToolSubmitted(panel);
    renderCompleted(body, "response");
    await finishRequest(
      body.status === "requires_action" ? "Another action is required" : "Client tool response complete",
    );
    if (body.status === "requires_action") setStatus("Agent action required", "pending");
  } catch (error) {
    submit.disabled = false;
    panel.dataset.status = "pending";
    finishFailedRequest(error);
  }
}

function submitLiveClientToolResult(requestId, output) {
  if (runtime.socket?.readyState !== WebSocket.OPEN) {
    throw new Error("Live connection is not available for this client tool result");
  }
  runtime.socket.send(JSON.stringify({ type: "client_tool.result", requestId, output }));
}

function markClientToolSubmitted(panel) {
  panel.dataset.status = "submitted";
  const note = document.createElement("small");
  note.className = "client-tool-note";
  note.textContent = "Result submitted. The agent is continuing.";
  panel.querySelector(".client-tool-result")?.replaceWith(note);
}

async function consumeSse(response, handleFrame = handleStreamFrame) {
  if (!response.body) throw new Error("Streaming response did not include a body");
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  while (true) {
    const { value, done } = await reader.read();
    buffer += value || "";
    const parsed = consumeSseBuffer(buffer, done);
    buffer = parsed.rest;
    for (const frame of parsed.frames) handleFrame(frame);
    if (done) break;
  }
}

function consumeSseBuffer(buffer, done) {
  const chunks = buffer.replaceAll("\r\n", "\n").split("\n\n");
  const rest = done ? "" : chunks.pop();
  return { frames: chunks.map(parseSseFrame).filter(Boolean), rest };
}

function parseSseFrame(chunk) {
  const data = chunk.split("\n").find((line) => line.startsWith("data: "));
  return data ? JSON.parse(data.slice(6)) : null;
}

/** Render authored display data as inert text; custom events never execute browser code. */
function appendUIEvent(event) {
  const panel=document.createElement("details"), title=document.createElement("summary"), value=document.createElement("pre");
  panel.className="ui-event"; title.textContent=`UI event · ${event.name}`; value.textContent=pretty(event.value);
  panel.append(title,value); ui.conversation.append(panel); scrollConversation();
}

function handleStreamFrame(frame) {
  if (frame.type === "response.ui_event") appendUIEvent(frame);
  if (frame.type === "response.created") beginStreamingOutput();
  if (frame.type === "response.thinking.delta") appendThinking(frame.delta || "", frame.agent);
  if (frame.type === "response.agent_activity") appendAgentActivity(frame);
  if (frame.type === "response.agent_metadata") appendAgentMetadata(frame);
  if (frame.type === "response.decision_result") appendDecisionResult(frame);
  if (frame.type === "response.text.delta") appendStreamingText(frame.delta || "");
  if (frame.type === "response.tool_call") {
    beginToolBoundary();
    appendToolCall(frame.name, frame.arguments, frame.id);
    if (runtime.busy) showTypingIndicator();
  }
  if (frame.type === "response.tool_result") {
    appendToolResult(frame.name, frame.output, frame.callId);
    if (runtime.busy && !runtime.streamingBubble) showTypingIndicator();
  }
  if (frame.type === "client_tool.requested") {
    appendClientToolAction(frame.clientTool, runtime.transport);
  }
  if (frame.type === "response.completed") finishStreamingOutput(frame);
  if (frame.type === "error") throw new Error(frame.error || "Agent stream failed");
}

/** End the current text segment before rendering its tool activity. */
function beginToolBoundary() {
  clearTypingIndicator();
  closeThinkingBoundary();
  runtime.streamingBubble = null;
}

function beginStreamingOutput() {
  runtime.streamingBubble = null;
  runtime.thinkingPanel = null;
  runtime.responseAssistantTurn = null;
}

/** Stream visible text into the assistant turn that will own tool metadata. */
function appendStreamingText(delta) {
  closeThinkingBoundary();
  if (!runtime.streamingBubble) runtime.streamingBubble = takeTypingBubble() || appendTurn("assistant");
  runtime.responseAssistantTurn = runtime.streamingBubble.closest(".turn");
  setAssistantText(runtime.streamingBubble, (runtime.streamingBubble.markdownSource || "") + delta);
  scrollConversation();
}

/** Complete the visible segment without duplicating text across tool boundaries. */
function finishStreamingOutput(frame) {
  closeThinkingBoundary();
  if (frame.status === "requires_action") {
    renderRequiredAction(frame.requiredAction, runtime.transport);
    runtime.streamingBubble = null;
    return;
  }
  // Tool transitions can create a fresh processing bubble after visible text;
  // completion must remove that indicator without duplicating the text bubble.
  if (runtime.streamingBubble) {
    clearTypingIndicator();
  } else if (frame.outputText && !runtime.responseAssistantTurn) {
    const bubble = takeTypingBubble() || appendTurn("assistant");
    runtime.responseAssistantTurn = bubble.closest(".turn");
    setAssistantText(bubble, frame.outputText);
  } else {
    clearTypingIndicator();
  }
  const graphOutputs = (frame.output || []).filter((item) => item.type === "output");
  for (const output of graphOutputs) appendResult(output.value);
  if (frame.result !== undefined && !graphOutputs.length) appendResult(frame.result);
  if (runtime.feedback) harnestFeedback.completed(frame);
  runtime.streamingBubble = null;
}

async function sendLive(input, sessionId) {
  const socket = await ensureLiveSocket(sessionId);
  beginStreamingOutput();
  socket.send(JSON.stringify({
    type: "response.create",
    requestId: crypto.randomUUID(),
    input,
  }));
}

/** Open a live session only while the current server advertises WebSockets. */
function ensureLiveSocket(sessionId) {
  // Discovery can change on reconnect; never reuse a stale live connection.
  if (!runtime.liveEnabled) return Promise.reject(new Error("Live connections are disabled for this agent"));
  // Keep a healthy connection when it already belongs to the selected session.
  if (runtime.socket?.readyState === WebSocket.OPEN && runtime.liveSessionId === sessionId) {
    return Promise.resolve(runtime.socket);
  }
  closeLiveSocket();
  return openLiveSocket(sessionId);
}

function openLiveSocket(sessionId) {
  const scheme = location.protocol === "https:" ? "wss" : "ws";
  const socket = new WebSocket(`${scheme}://${location.host}${endpoints.live}`);
  runtime.socket = socket;
  runtime.liveSessionId = sessionId;
  setStatus("Connecting live session…");
  return new Promise((resolve, reject) => {
    socket.addEventListener("open", () => socket.send(JSON.stringify({ type: "connect", sessionId })));
    socket.addEventListener("message", (event) => handleLiveMessage(event, socket, resolve, reject));
    socket.addEventListener("error", () => reject(new Error("Live connection failed")), { once: true });
    socket.addEventListener("close", () => {
      handleLiveClose();
      reject(new Error("Live connection closed before the session was ready"));
    });
  });
}

function handleLiveMessage(event, socket, resolve, reject) {
  const frame = JSON.parse(event.data);
  if (frame.type === "session.connected") {
    setStatus("Live session connected", "ok");
    resolve(socket);
    return;
  }
  try {
    handleStreamFrame(frame);
    if (frame.type === "response.completed") {
      const message = frame.status === "requires_action" ? "Approval required" : "Live response complete";
      finishRequest(message);
    }
  } catch (error) {
    reject(error);
    finishFailedRequest(error);
  }
}

function handleLiveClose() {
  const interrupted = runtime.transport === "live" && runtime.busy;
  runtime.socket = null;
  runtime.liveSessionId = "";
  if (interrupted) {
    // A transport failure must release the composer; otherwise one dropped
    // socket leaves the playground unable to send another request.
    finishFailedRequest(new Error("Live connection closed before the response completed"));
  } else if (runtime.transport === "live") {
    setStatus("Live disconnected", "error");
  }
}

function closeLiveSocket() {
  if (runtime.socket) runtime.socket.close(1000, "Session changed");
  runtime.socket = null;
  runtime.liveSessionId = "";
}

/** Validate and upload the current draft before starting any of the four chat transports. */
async function submitMessage(event) {
  event.preventDefault();
  // File-only submissions are valid, but an overlapping submission must never upload twice.
  if (runtime.busy || runtime.preparingSend || (!ui.input.value.trim() && !harnestAttachments.hasFiles())) return;
  runtime.preparingSend = true;
  ui.send.disabled = ui.input.readOnly = true;
  harnestAttachments.render();
  let input;
  try {
    // Validate before consuming the draft, including sends between two idle checks.
    await checkReload();
    // Resolve pending AG-UI actions before creating any new session assets.
    if (harnestAgui.pending(runtime.sessionId)) throw new Error("Complete the pending AG-UI actions before sending another message.");
    input = await harnestAttachments.prepare(ui.input.value.trim());
  } catch (error) {
    // Retain the original draft and picker selection on a failed upload.
    showError(error);
    return;
  } finally {
    // Unlock file controls for retries and for the next draft.
    runtime.preparingSend = false;
    ui.input.readOnly = false;
    ui.send.disabled = runtime.busy;
    harnestAttachments.render();
  }
  // A session switch during preparation may have discarded a file-only draft.
  if (!input || runtime.busy) return;
  harnestAttachments.clear();
  startRequest(sessionMessageText(input));
  try {
    await sendResponse(input);
    if (!["live", "agui"].includes(runtime.transport)) await finishRequest("Response complete");
  } catch (error) {
    finishFailedRequest(error);
  }
}

function startRequest(input) {
  clearError();
  runtime.selectedTraceId = "";
  runtime.responseAssistantTurn = null;
  runtime.busy = true;
  ui.send.disabled = true;
  ui.input.value = "";
  resizeComposer();
  appendTurn("user", input);
  showTypingIndicator();
  startTracePolling();
}

async function finishRequest(message) {
  runtime.busy = false;
  ui.send.disabled = false;
  setStatus(message, "ok");
  stopTracePolling();
  try {
    if (typeof harnestAgui !== "undefined" && harnestAgui.pending(runtime.sessionId)) await loadTraces();
    else await Promise.all([loadSessionState(), loadTraces()]);
  } catch (error) {
    showError(error);
  }
}

function finishFailedRequest(error) {
  runtime.busy = false;
  ui.send.disabled = false;
  clearTypingIndicator();
  stopTracePolling();
  // A transport-level failure has no response.tool_result frame to close the
  // active card, but it is still a terminal outcome for every outstanding call.
  failRunningTools();
  loadTraces(true);
  showError(error);
}

/** Select an available transport and retire connections owned by the previous one. */
function selectTransport(button) {
  // Disabled controls can also be reached by programmatic selection.
  if (button.disabled || runtime.busy) return;
  runtime.transport = button.dataset.transport;
  button.closest(".segmented").dataset.active = runtime.transport;
  for (const candidate of document.querySelectorAll(".transport")) {
    const active = candidate === button;
    candidate.classList.toggle("active", active);
    candidate.setAttribute("aria-checked", String(active));
  }
  ui.transportNote.textContent = transportNotes[runtime.transport];
  // HTTP transports no longer own a WebSocket connection.
  if (runtime.transport !== "live") closeLiveSocket();
  setStatus(`${button.textContent.trim()} mode ready`, "ok");
}

function storedTheme() {
  try {
    const theme = window.localStorage.getItem(themeStorageKey);
    return supportedThemes.has(theme) ? theme : "system";
  } catch (_error) {
    // Privacy modes may block storage, but appearance must remain usable in-page.
    return "system";
  }
}

function selectTheme(theme, persist = true) {
  const selectedTheme = supportedThemes.has(theme) ? theme : "system";
  document.documentElement.dataset.theme = selectedTheme;
  ui.themeTrigger.dataset.theme = selectedTheme;
  ui.themeTrigger.setAttribute("aria-label", `Appearance: ${themeNames[selectedTheme]}`);
  ui.themeTrigger.title = `Appearance: ${themeNames[selectedTheme]}`;
  for (const button of ui.themeMenu.querySelectorAll(".theme-option")) {
    const active = button.dataset.themeOption === selectedTheme;
    button.classList.toggle("active", active);
    button.setAttribute("aria-checked", String(active));
  }
  toggleThemeMenu(false);
  if (!persist) return;
  try {
    window.localStorage.setItem(themeStorageKey, selectedTheme);
  } catch (_error) {
    // The selected theme still applies for this page when persistence is unavailable.
  }
}

function toggleThemeMenu(force) {
  const open = force ?? ui.themeMenu.hidden;
  ui.themeMenu.hidden = !open;
  ui.themeTrigger.setAttribute("aria-expanded", String(open));
  if (open) ui.themeMenu.querySelector('[aria-checked="true"]')?.focus();
}

function closeThemeMenu() {
  toggleThemeMenu(false);
  ui.themeTrigger.focus();
}

function moveThemeFocus(event, index) {
  const options = [...ui.themeMenu.querySelectorAll(".theme-option")];
  let target = index;
  if (event.key === "ArrowDown") target = (index + 1) % options.length;
  else if (event.key === "ArrowUp") target = (index - 1 + options.length) % options.length;
  else if (event.key === "Home") target = 0;
  else if (event.key === "End") target = options.length - 1;
  else if (event.key === "Escape") return closeThemeMenu();
  else return;
  event.preventDefault();
  options[target].focus();
}

/** Wire composer, session, and workspace controls after the page has loaded. */
function bindEvents() {
  // Files selected under one identity must never be uploaded under another.
  ui.token.addEventListener("input", function resetIdentity() {
    harnestAttachments.clear();
    if (runtime.online) harnestOnline.clear();
    if (!runtime.inbox) return;
    harnestFeedback.clearInbox();
    if (runtime.workspace === "feedback") selectWorkspace("chat");
  });
  ui.token.addEventListener("change", () => {
    if (runtime.online) harnestOnline.checkAccess();
    if (runtime.inbox) harnestFeedback.checkAccess();
  });
  document.querySelector("#save-as-eval").addEventListener("click", () => runAction(async () => {
    if (runtime.online) harnestOnline.offline();
    await selectWorkspace("evals");
    await harnestBuilder.captureConversation();
  }));
  ui.composer.addEventListener("submit", submitMessage);
  ui.input.addEventListener("input", resizeComposer);
  ui.input.addEventListener("keydown", (event) => {
    if (event.key !== "Enter" || event.shiftKey) return;
    event.preventDefault();
    ui.composer.requestSubmit();
  });
  document.querySelector("#new-session").addEventListener("click", () => runAction(createSession));
  document.querySelector("#refresh-sessions").addEventListener("click", () => runAction(loadSessions));
  ui.inspectorRefresh.addEventListener("click", () => runAction(refreshInspector));
  ui.stateTab.addEventListener("click", () => selectInspectorView("state"));
  ui.traceTab.addEventListener("click", () => selectInspectorView("trace"));
  ui.logsTab.addEventListener("click", () => selectInspectorView("logs"));
  ui.logSearch.addEventListener("input", () => {
    runtime.logQuery = ui.logSearch.value.trim().toLowerCase();
    renderLogs();
  });
  for (const button of ui.logLevels.querySelectorAll(".log-level")) {
    button.addEventListener("click", () => selectLogLevel(button));
  }
  ui.inspectorToggle.addEventListener("click", toggleInspector);
  ui.evalRunner.addEventListener("submit", runEval);
  ui.evalRefresh.addEventListener("click", () => runAction(async () => { await loadEvals(); await harnestBuilder.openEvals(api, runtime.evalCatalog); }));
  for (const button of document.querySelectorAll(".workspace-nav-item")) {
    button.addEventListener("click", () => runAction(() => selectWorkspace(button.dataset.workspace, { push: true })));
  }
  window.addEventListener("popstate", () => runAction(() => selectWorkspace(workspaceFromLocation())));
  ui.sessionTrigger.addEventListener("click", () => toggleSessionMenu());
  ui.sessionTrigger.addEventListener("keydown", (event) => {
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      toggleSessionMenu(true);
    }
  });
  document.addEventListener("pointerdown", (event) => {
    if (!ui.sessionPicker.contains(event.target)) toggleSessionMenu(false);
    if (!ui.appearancePanel.contains(event.target)) toggleThemeMenu(false);
  });
  ui.sessionSelect.addEventListener("change", () => runAction(() => changeSession(ui.sessionSelect.value)));
  ui.sessionSearch.addEventListener("input", filterSessionOptions);
  ui.sessionSearch.addEventListener("keydown", (event) => {
    if (event.key === "Escape") return closeSessionMenu();
    if (event.key !== "Enter") return;
    event.preventDefault();
    runAction(selectSearchedSession);
  });
  for (const button of document.querySelectorAll(".transport")) {
    button.addEventListener("click", () => selectTransport(button));
  }
  ui.themeTrigger.addEventListener("click", () => toggleThemeMenu());
  ui.themeTrigger.addEventListener("keydown", (event) => {
    if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
    event.preventDefault();
    toggleThemeMenu(true);
  });
  for (const [index, button] of [...ui.themeMenu.querySelectorAll(".theme-option")].entries()) {
    button.addEventListener("click", () => {
      selectTheme(button.dataset.themeOption);
      ui.themeTrigger.focus();
    });
    button.addEventListener("keydown", (event) => moveThemeFocus(event, index));
  }
}

function toggleInspector() {
  const open = ui.inspector.classList.toggle("open");
  ui.inspectorToggle.setAttribute("aria-expanded", String(open));
}

function resizeComposer() {
  ui.input.style.height = "auto";
  ui.input.style.height = `${Math.min(ui.input.scrollHeight, 160)}px`;
}

async function runAction(action) {
  clearError();
  try {
    await action();
  } catch (error) {
    showError(error);
  }
}

async function changeSession(sessionId) {
  setActiveSession(sessionId);
  syncSessionUrl(sessionId);
  runtime.selectedTraceId = "";
  ui.sessionSelect.value = sessionId;
  syncSessionPicker();
  closeLiveSocket();
  await Promise.all([loadSessionState(), loadSessionMessages(), loadTraces()]);
  setStatus(sessionId ? "Session selected" : "No session", sessionId ? "ok" : "pending");
}

/** Select a session and discard local files on explicit ownership changes. */
function setActiveSession(sessionId, {clearConversation = true, preserveAttachments = false} = {}) {
  const changed = runtime.sessionId !== sessionId;
  if (changed && clearConversation && (runtime.busy || (typeof harnestAgui !== "undefined" && harnestAgui.pending(runtime.sessionId)))) throw new Error("Finish or cancel the active run before changing sessions.");
  runtime.sessionId = sessionId;
  // A background refresh must never exempt a later user selection from draft cleanup.
  if (changed && clearConversation && !preserveAttachments) harnestAttachments.clear();
  if (changed && clearConversation) resetConversation();
}

/** Restore session and normalize retired workspace links even when chat loading fails. */
async function initialize() {
  runtime.generation = document.body.dataset.reloadGeneration;
  selectTheme(storedTheme(), false);
  bindEvents();
  resizeComposer();
  try {
    const requestedSessionId = sessionIdFromLocation();
    if (requestedSessionId) setActiveSession(requestedSessionId);
    await Promise.all([loadAgent(), loadSessions(requestedSessionId)]);
    await loadTraces(true);
    setStatus(runtime.sessionId ? "Ready" : "No session", "ok");
  } catch (error) {
    if (runtime.generation) runtime.generation = "unverified";
    showError(error);
  }
  monitorReload();
  // A failed chat-only load must not strand a deep link on the wrong workspace.
  try {
    await selectWorkspace(workspaceFromLocation());
  } catch (error) {
    showError(error);
  }
}

initialize();
