/* Render server-defined feedback without putting form data into chat messages. */
const harnestFeedback = (() => {
  function element(tag, text = "") {
    const node = document.createElement(tag);
    node.textContent = text;
    return node;
  }

  function button(label, action) {
    const node = element("button", label);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  /** Rating codes stay stable even when the author changes the display labels. */
  function thumb(rating, label, choose) {
    const node = messageAction(label,
      "M7 10v11H3V10h4l5-7a2 2 0 0 1 3 2l-1 5h5a2 2 0 0 1 2 2.5l-2 7A2 2 0 0 1 17 21H7",
      () => choose(rating));
    node.dataset.rating = rating;
    return node;
  }

  function details(form, rating, vote, save, cancel) {
    const choice = form[rating];
    const editor = element("form");
    editor.className = "feedback-details";
    if (choice.reasons.length) {
      const reason = element("select");
      reason.name = "reason";
      reason.required = choice.requireReason;
      reason.setAttribute("aria-label", "Feedback reason");
      reason.add(new Option(reason.required ? "Choose a reason" : "Reason (optional)", ""));
      for (const item of choice.reasons) reason.add(new Option(item.label, item.code));
      reason.value = vote?.reason || "";
      editor.append(reason);
    }
    for (const [name, label, limit] of [
      ["comment", "Comment", form.maxCommentLength],
      ["correction", "Suggested correction", form.maxCorrectionLength],
    ]) {
      if (!limit) continue;
      const field = element("textarea");
      field.name = name;
      field.rows = 2;
      field.maxLength = limit;
      field.placeholder = label + " (optional)";
      field.setAttribute("aria-label", label);
      field.value = vote?.[name] || "";
      editor.append(field);
    }
    const actions = element("div");
    const submit = element("button", "Save feedback");
    submit.type = "submit";
    actions.append(submit, button("Cancel", cancel));
    editor.append(actions);
    editor.onsubmit = event => {
      event.preventDefault();
      const value = {rating};
      for (const [key, text] of new FormData(editor)) if (text.trim()) value[key] = text.trim();
      save(value);
    };
    return editor;
  }

  function render(turn, path, state, token) {
    const group = element("section");
    group.className = "turn-feedback";
    group.setAttribute("aria-label", state.form.prompt);
    group.title = "Feedback expires " + new Date(state.expiresAt * 1000).toLocaleDateString();
    const row = element("div");
    const status = element("span");
    status.setAttribute("role", "status");
    const {form} = state;
    const thumbs = ["positive", "negative"].map(r => thumb(r, form[r].label, choose));
    for (const node of thumbs) node.title = form.prompt + " · " + node.title;
    const edit = messageAction("Edit feedback details",
      "M14 5l5 5M4 15L16 3a2 2 0 0 1 3 0l2 2a2 2 0 0 1 0 3L9 20l-6 1Z",
      () => showEditor(state.vote.rating));
    status.className = "sr-only";
    row.append(...thumbs, edit, status);
    group.append(row);
    let saving = false;

    function refresh() {
      for (const node of thumbs) node.setAttribute("aria-pressed", String(state.vote?.rating === node.dataset.rating));
      edit.hidden = !state.vote || !(form[state.vote.rating].reasons.length || form.maxCommentLength || form.maxCorrectionLength);
    }

    function choose(rating) {
      if (saving) return;
      if (state.vote?.rating === rating) return save(null);
      if (form[rating].requireReason) return showEditor(rating);
      save({rating});
    }

    function showEditor(rating) {
      const vote = state.vote?.rating === rating ? state.vote : null;
      const focus = () => thumbs.find(node => node.dataset.rating === rating).focus();
      const editor = details(form, rating, vote, save, () => {
        editor.remove();
        focus();
      });
      group.replaceChildren(row, editor);
      // Let the shared native-select enhancer attach the keyboard trigger first.
      requestAnimationFrame(() => editor.querySelector("button, textarea, select")?.focus());
    }

    async function save(vote) {
      if (saving || token !== ui.token.value) return;
      saving = true;
      group.inert = true;
      status.className = "sr-only";
      status.textContent = "Saving…";
      try {
        const response = await api(path, {
          method: vote ? "PUT" : "DELETE",
          headers: {"If-Match": '"' + state.revision + '"'},
          body: vote ? JSON.stringify(vote) : undefined,
        });
        const wasEditing = group.children.length > 1;
        state = vote ? await response.json() : {
          ...state, vote: null, revision: Number(response.headers.get("etag").slice(1, -1)),
        };
        group.replaceChildren(row);
        refresh();
        status.textContent = vote ? "Saved" : "Removed";
        if (vote && !wasEditing && !edit.hidden) showEditor(vote.rating);
      } catch (error) {
        // Keep an unsaved draft on a transient failure. Never overwrite a newer vote.
        status.className = "feedback-error";
        status.textContent = error.status === 412 ? "Vote changed. Reload to edit." : "Couldn't save. Try again.";
      } finally {
        group.inert = false;
        saving = false;
      }
    }
    refresh();
    (turn.querySelector(".turn-actions") || turn).append(group);
  }

  function resource(id, session) {
    return "/responses/" + encodeURIComponent(id) + "/feedback?" + new URLSearchParams({sessionId: session});
  }

  /** A transcript ID and a response ID differ across adapters. Keep only their
   * association in this tab, never the answer, feedback text or credentials. */
  function association(session, message) {
    return "harnest.feedback." + JSON.stringify([session, message.id]);
  }

  async function remember(response, id, turn, token) {
    const session = response.sessionId;
    if (!response.outputText) return;
    try {
      const result = await api("/sessions/" + encodeURIComponent(session) + "/messages");
      const page = await result.json();
      const last = page.messages?.at(-1);
      // Never guess from a partial transcript or overwrite an earlier binding.
      if (!selectionMatches(session, token) || !turn.isConnected || page.nextCursor) return;
      if (!last?.id || last.role !== "assistant" || sessionMessageText(last.content) !== response.outputText) return;
      const key = association(session, last);
      if (!sessionStorage.getItem(key)) sessionStorage.setItem(key, id);
    } catch {
      // Storage restrictions and agents without history still support current turns.
    }
  }

  /** Fetch saved states by authenticated owner, in bounded transcript pages. */
  async function restore() {
    if (!runtime.feedback) return;
    const session = runtime.sessionId, token = ui.token.value;
    const pending = new Map();
    try {
      for (const turn of ui.conversation.querySelectorAll("[data-assistant-message]")) {
        if (turn.dataset.feedbackId) continue;
        const id = sessionStorage.getItem(association(session, {id: turn.dataset.assistantMessage}));
        if (id) pending.set(id, turn);
      }
      const ids = [...pending.keys()];
      while (ids.length) {
        const params = new URLSearchParams();
        for (const id of ids.splice(0, 50)) params.append("responseId", id);
        const response = await api("/sessions/" + encodeURIComponent(session) + "/feedback?" + params, {cache: "no-store"});
        const votes = await response.json();
        if (!selectionMatches(session, token)) return;
        for (const [id, state] of Object.entries(votes)) {
          const turn = pending.get(id);
          if (!turn?.isConnected || turn.dataset.feedbackId || !state.form.playground) continue;
          turn.dataset.feedbackId = id;
          render(turn, resource(id, session), state, token);
        }
      }
    } catch {
      // Feedback availability never blocks loading the conversation.
    }
  }

  /** Ignore failed, pending and unregistered responses without affecting the answer. */
  async function completed(response, turn = runtime.responseAssistantTurn) {
    const id = response.responseId || response.id;
    const session = response.sessionId;
    if (!runtime.feedback || response.status !== "completed" || !id || !session) return;
    turn ||= ui.conversation.querySelector(".result-event:last-child");
    if (!turn || turn.dataset.feedbackId || !turn.isConnected) return;
    turn.dataset.feedbackId = id;
    const token = ui.token.value;
    const path = resource(id, session);
    try {
      const state = await (await api(path, {cache: "no-store"})).json();
      if (!turn.isConnected || !selectionMatches(session, token) || !state.form.playground) return;
      const pinned = ui.conversation.scrollHeight - ui.conversation.clientHeight - ui.conversation.scrollTop < 40;
      render(turn, path, state, token);
      remember(response, id, turn, token);
      if (pinned) scrollConversation();
    } catch (error) {
      if (error.status !== 404 && turn.isConnected) {
        const retry = button("Retry loading feedback", () => {
          retry.remove();
          delete turn.dataset.feedbackId;
          completed(response, turn);
        });
        turn.append(retry);
      }
    }
  }

  const inboxPath = "/feedback/inbox";
  let generation = 0;

  /** Invalidate pending requests immediately on credential changes. */
  function clearInbox() {
    ++generation;
    document.querySelector('[data-workspace="feedback"]').hidden = true;
    document.querySelector("#feedback-workspace").replaceChildren();
  }

  async function checkAccess() {
    clearInbox();
    const current = generation;
    try {
      await api(inboxPath, {method: "HEAD"});
      if (current === generation) document.querySelector('[data-workspace="feedback"]').hidden = false;
    } catch (_) { /* Access is optional and independent of chat availability. */ }
  }

  function selectFilter(label, name, options) {
    const select = element("select");
    select.name = name;
    select.setAttribute("aria-label", label);
    for (const [value, text] of options) select.add(new Option(text, value));
    return select;
  }

  function filters() {
    const form = element("form");
    form.className = "inbox-filters";
    form.append(
      selectFilter("Review status", "reviewed", [["", "All statuses"], ["false", "Pending"], ["true", "Reviewed"]]),
      selectFilter("Vote rating", "rating", [["", "All ratings"], ["positive", "Positive"], ["negative", "Negative"]])
    );
    const reason = element("input");
    reason.name = "reason";
    reason.placeholder = "Reason code";
    reason.setAttribute("aria-label", reason.placeholder);
    reason.pattern = "[a-z][a-z0-9_\\-]{0,63}";
    form.append(reason);
    for (const [name, label] of [["since", "From"], ["until", "Through"]]) {
      const wrapper = element("label", label);
      const date = element("input");
      date.type = "date";
      date.name = name;
      wrapper.append(date);
      form.append(wrapper);
    }
    const apply = element("button", "Apply filters");
    apply.className = "secondary-button";
    form.append(apply);
    return form;
  }

  /** Convert inclusive calendar dates to half-open local midnight boundaries. */
  function filterParams(form) {
    const params = new URLSearchParams();
    for (const [key, value] of new FormData(form)) {
      if (!value) continue;
      if (key === "since" || key === "until") {
        const date = new Date(value + "T00:00:00");
        if (key === "until") date.setDate(date.getDate() + 1);
        params.set(key, String(date.getTime() / 1000));
      } else params.set(key, value);
    }
    return params;
  }

  function totals(page) {
    const summary = element("div");
    summary.className = "inbox-summary";
    const votes = page.positive + page.negative;
    const ratio = (n, d) => d ? Math.round(100 * n / d) + "%" : "—";
    for (const [label, value] of [
      ["Rated answers", votes + " / " + page.eligible], ["Coverage", ratio(votes, page.eligible)],
      ["Positive", ratio(page.positive, votes)], ["Pending", page.pending]
    ]) {
      const metric = element("div", label);
      metric.append(element("strong", value));
      summary.append(metric);
    }
    return summary;
  }

  function reviewCard(row, update) {
    const card = element("article");
    card.className = "inbox-card";
    const vote = row.vote;
    const status = row.reviewed ? "Reviewed" : "Pending";
    const title = vote.rating === "positive" ? "Positive" : "Negative";
    const header = element("header");
    header.className = "inbox-heading";
    const tag = element("span", status);
    tag.className = "inbox-tag";
    const date = new Date(row.updatedAt);
    const time = element("time", date.toLocaleString(undefined, {dateStyle: "medium", timeStyle: "short"}));
    header.append(element("strong", [title, vote.reason].filter(Boolean).join(" · ")), tag, time);
    card.append(header);
    for (const [key, label] of [["comment", "Comment"], ["correction", "Suggested correction"]]) {
      if (vote[key]) card.append(element("p", label), element("div", vote[key]));
    }
    const actions = element("footer");
    const mark = button(row.reviewed ? "Reopen" : "Mark reviewed", () => update(row, mark));
    mark.className = "secondary-button compact-button";
    actions.append(element("small", row.responseId), mark);
    if (row.reviewed && vote.rating === "negative") {
      const draft = button("Draft eval", () => runAction(() => harnestBuilder.draftRegression(api)));
      draft.className = "quiet-button";
      actions.append(draft);
    }
    card.append(actions);
    return card;
  }

  async function openInbox() {
    const current = ++generation;
    const panel = document.querySelector("#feedback-workspace");
    const form = filters();
    const summary = element("div"), results = element("div"), notice = element("p");
    notice.setAttribute("role", "status");
    notice.className = "inbox-note";
    panel.replaceChildren(summary, form, notice, results);
    let params, request = 0;

    async function update(row, mark) {
      const ticket = request;
      mark.disabled = true;
      try {
        await api(inboxPath + "/" + encodeURIComponent(row.responseId), {
          method: "PUT", body: JSON.stringify({revision: row.revision, reviewed: !row.reviewed})
        });
        if (ticket === request && current === generation) await load();
      } catch (error) {
        if (current !== generation || ticket !== request) return;
        if ([403, 404, 412].includes(error.status)) {
          await load();
          notice.textContent = "Feedback changed. Review the refreshed list.";
        } else {
          notice.textContent = "Could not update review status. Try again.";
          mark.disabled = false;
        }
      }
    }

    async function load(cursor = "") {
      const ticket = ++request;
      const query = new URLSearchParams(params);
      if (cursor) query.set("cursor", cursor);
      else results.replaceChildren();
      notice.textContent = "Loading feedback…";
      try {
        const page = await (await api(inboxPath + "?" + query)).json();
        if (current !== generation || ticket !== request) return;
        summary.replaceChildren(totals(page));
        notice.textContent = page.items.length ? "Totals cover all answers completed in the date range." : "No votes match these filters.";
        results.querySelector(".inbox-more")?.remove();
        for (const row of page.items) results.append(reviewCard(row, update));
        if (page.nextCursor) {
          const more = button("Load more", () => load(page.nextCursor));
          more.className = "secondary-button inbox-more";
          results.append(more);
        }
      } catch (error) {
        if (current !== generation || ticket !== request) return;
        if (error.status === 403 || error.status === 401) {
          clearInbox();
          await selectWorkspace("chat");
          return;
        }
        if (!cursor) summary.replaceChildren();
        notice.textContent = error.status === 422 ? "Check your filters and date range." : "Could not load votes. Try again.";
      }
    }

    form.addEventListener("submit", event => {
      event.preventDefault();
      params = filterParams(form);
      load();
    });
    return load();
  }

  return {completed, restore, checkAccess, openInbox, clearInbox};
})();
