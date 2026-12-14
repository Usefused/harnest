/* Review production outcomes independently from offline suites and capture storage. */
const harnestOnline = (() => {
  const path = "/evaluations/online";
  const byId = id => document.getElementById(id);
  const panel = byId("online-results");
  const toggle = byId("online-toggle");
  const offline = byId("offline-toggle");
  let generation = 0;

  function node(tag, text, cls = "") {
    const el = document.createElement(tag);
    el.className = cls;
    el.textContent = text;
    return el;
  }

  function switchView(online) {
    panel.hidden = !online;
    byId("offline-results").hidden = online;
    toggle.setAttribute("aria-pressed", String(online));
    offline.setAttribute("aria-pressed", String(!online));
  }

  /** Remove scores before allowing different credentials to issue a request. */
  function clear() {
    generation++;
    switchView(false);
    byId("eval-switch").hidden = true;
    panel.replaceChildren();
  }

  async function checkAccess() {
    clear();
    const current = generation;
    try {
      await api(path, {method: "HEAD"});
      if (generation === current) byId("eval-switch").hidden = false;
    } catch (_) { /* Ordinary users retain the offline suite view. */ }
  }

  function controls() {
    const form = node("form", "", "inbox-filters");
    const mode = document.createElement("select");
    mode.name = "mode";
    mode.setAttribute("aria-label", "Selection");
    for (const [value, label] of [["", "All decisions"], ["defer", "Pending evaluation"],
      ["sample", "Baseline sample"], ["rule", "Targeted"], ["skip", "Excluded"]]) {
      mode.add(new Option(label, value));
    }
    form.append(mode);
    for (const name of ["revision", "reason"]) {
      const input = document.createElement("input");
      input.placeholder = name === "revision" ? "Revision" : "Reason code";
      input.name = name;
      input.setAttribute("aria-label", input.placeholder);
      input.maxLength = 96;
      form.append(input);
    }
    const apply = node("button", "Apply filters", "secondary-button");
    apply.type = "submit";
    form.append(apply);
    return form;
  }

  function summary(page) {
    const box = node("div", "", "inbox-summary");
    const coverage = page.eligible ? Math.round(100 * page.scored / page.eligible) + "%" : "—";
    for (const [label, value] of [["Responses", page.eligible], ["Selected", page.selected],
      ["Scored", page.scored], ["Errors", page.errors]]) {
      const metric = node("div", label);
      metric.append(node("strong", value));
      if (label === "Selected" && page.pending) metric.lastChild.append(node("span", page.pending + " pending"));
      if (label === "Scored" && page.eligible) metric.lastChild.append(node("span", "(" + coverage + ")"));
      box.append(metric);
    }
    return box;
  }

  /** Keep values aligned even when metric names wrap or a judge returned no score. */
  function grade(score) {
    const line = node("li", "", "online-grade");
    const name = node("span", score.metric);
    name.append(node("span", "v" + score.version, "online-version"));
    const value = node("span", score.score == null ? "—" : score.score.toFixed(2));
    const labels = {scored: "Scored", unscored: "Unscored", error: "Error", timeout: "Timed out",
      budget: "Budget reached", missing_evidence: "No evidence"};
    let status = labels[score.status] || score.status;
    if (score.score != null && score.threshold != null) {
      const passed = score.score >= score.threshold;
      status = passed ? "Passed" : "Below threshold";
      line.dataset.grade = passed ? "pass" : "fail";
      value.append(node("span", "Target " + score.threshold, "online-threshold"));
    }
    line.append(name, value, node("span", status, "online-status"));
    return line;
  }

  /** Show assignments without implying a score or a failed attempt. */
  function metricList(row) {
    const list = node("ul", "", "online-grades");
    list.setAttribute("aria-label", row.assignment ? "Assigned metrics" : "Metric scores and thresholds");
    for (const metric of row.assignment?.metrics || row.scores) {
      list.append(row.assignment ? grade({...metric, status: "Pending"}) : grade(metric));
    }
    return list;
  }

  function card(row) {
    const item = node("article", "", "inbox-card");
    const labels = {rule: "Targeted", skip: "Skipped", defer: "Pending evaluation"};
    const decision = labels[row.mode] || (row.selected ? "Sampled" : "Outside sample");
    const header = node("header", "", "inbox-heading");
    const date = new Date(row.completed_at);
    const time = node("time", date.toLocaleString(undefined, {dateStyle: "medium", timeStyle: "short"}));
    time.dateTime = date.toISOString();
    header.append(node("strong", row.reason || row.revision), node("span", decision, "inbox-tag"), time);
    const facts = [row.outcome];
    if (row.reason) facts.push(row.revision);
    if (row.elapsed_ms != null) facts.push(row.elapsed_ms + " ms");
    facts.push(row.tool_count + (row.tool_count === 1 ? " tool call" : " tool calls"));
    if (row.total_tokens != null) facts.push(row.total_tokens + " tokens");
    if (row.tool_error) facts.push("Tool error");
    item.append(header, node("p", facts.join(" · ")));
    if (row.assignment || row.scores.length) item.append(metricList(row));
    const footer = node("footer", "");
    const draft = node("button", "Draft regression case", "quiet-button");
    draft.type = "button";
    draft.addEventListener("click", () => runAction(() => harnestBuilder.draftRegression(api)));
    footer.append(node("small", row.response_id), draft);
    item.append(footer);
    return item;
  }

  async function open() {
    switchView(true);
    const heading = node("div", "", "eval-header");
    const refresh = node("button", "Refresh", "secondary-button compact-button");
    heading.append(node("h2", "Online evaluations"), refresh);
    const form = controls(), stats = node("div", ""), rows = node("div", "");
    const notice = node("p", "", "inbox-note");
    notice.setAttribute("role", "status");
    panel.replaceChildren(heading, stats, form, notice, rows);
    let filters = new URLSearchParams();

    async function load(cursor) {
      const current = ++generation;
      const params = new URLSearchParams(filters);
      if (cursor) params.set("cursor", cursor);
      else rows.replaceChildren();
      notice.textContent = "Loading results…";
      try {
        const response = await api(path + "?" + params);
        const page = await response.json();
        if (current !== generation) return;
        stats.replaceChildren(summary(page));
        const dropped = response.headers.get("X-Harnest-Online-Dropped") || "0";
        const count = page.eligible ? "Matching responses" : "No responses match these filters.";
        notice.textContent = count + (dropped === "0" ? "" : " · Dropped by this worker since startup: " + dropped);
        rows.querySelector(".online-more")?.remove();
        for (const row of page.items) rows.append(card(row));
        if (page.next_cursor) {
          const more = node("button", "Load more", "secondary-button online-more");
          more.addEventListener("click", () => load(page.next_cursor));
          rows.append(more);
        }
      } catch (error) {
        if (current !== generation) return;
        if ([401,403].includes(error.status)) return clear();
        if (!cursor) stats.replaceChildren();
        notice.textContent = "Could not load online evaluations. Try refreshing.";
      }
    }

    refresh.addEventListener("click", () => load());
    form.addEventListener("submit", event => {
      event.preventDefault();
      filters = new URLSearchParams();
      for (const [key, value] of new FormData(form)) if (value) filters.set(key, value);
      load();
    });
    await load();
  }

  toggle.addEventListener("click", open);
  offline.addEventListener("click", () => switchView(false));
  return {checkAccess, clear, offline: () => switchView(false)};
})();
