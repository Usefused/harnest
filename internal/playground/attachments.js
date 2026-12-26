"use strict";

/** Keep local File objects in the composer until Send and submit only session asset references. */
const harnestAttachments = (() => {
  const picker = document.querySelector("#file-input");
  const attach = document.querySelector("#attach-files");
  const list = document.querySelector("#attachments");
  const files = [];

  /** Show a removable file label without interpreting the filename as markup. */
  function chip(file, index) {
    const row = document.createElement("div");
    row.className = "file-chip";
    const name = document.createElement("span");
    name.textContent = name.title = file.name;
    const size = document.createElement("small");
    size.textContent = `${Math.ceil(file.size / 1024)} KB`;
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "quiet-button";
    remove.textContent = "×";
    remove.setAttribute("aria-label", `Remove ${file.name}`);
    remove.disabled = runtime.preparingSend;
    // Only the current draft changes. No server asset exists until submission.
    remove.addEventListener("click", function removeFile() {
      files.splice(index, 1);
      render();
      attach.focus();
    });
    row.append(name, size, remove);
    return row;
  }

  /** Keep the file list and picker consistent with the submit lock. */
  function render() {
    attach.disabled = runtime.preparingSend;
    list.hidden = !files.length;
    list.replaceChildren(...files.map(chip));
  }

  /** Release the draft's local file references on send or an identity change. */
  function clear() {
    files.length = 0;
    picker.value = "";
    render();
  }

  /** Open the native multiple-file chooser in the user's click handler. */
  function openPicker() {
    picker.click();
  }

  /** Append new selections and allow selecting the same file again after removal. */
  function selectFiles() {
    // A pending upload owns its list until the batch completes.
    if (!runtime.preparingSend) files.push(...picker.files);
    picker.value = "";
    render();
  }

  /** Encode a Unicode filename for the RFC 5987 Content-Disposition parameter. */
  function disposition(name) {
    /** Escape punctuation that encodeURIComponent leaves outside the RFC attribute alphabet. */
    function escapeChar(char) {
      return "%" + char.charCodeAt(0).toString(16);
    }
    return "attachment; filename*=UTF-8''" + encodeURIComponent(name).replace(/['()*]/g, escapeChar);
  }

  /** Upload raw bytes to the selected session only, preserving the original browser filename. */
  async function upload(path, file) {
    const response = await api(path, {
      method: "POST",
      headers: {
        "Content-Type": file.type || "application/octet-stream",
        "Content-Disposition": disposition(file.name),
      },
      body: file,
    });
    const { assetId, mediaType, filename } = await response.json();
    // Only server-issued references can appear in a message.
    if (!assetId || !mediaType) throw new Error("The server did not return a file reference.");
    return { type: "file", assetId, mediaType, filename: filename || file.name };
  }

  /** Build a single ordered message, rolling back partial uploads if a batch fails. */
  async function prepare(text) {
    // Plain text keeps the existing request shape, including for schema-driven agents.
    if (!files.length) return text;
    const token = ui.token.value;
    const sessionId = await ensureSession();
    const path = `${endpoints.sessions}/${encodeURIComponent(sessionId)}/assets`;
    const uploaded = [];
    const batch = files.slice();
    // Never move a pending upload between identities during session creation.
    if (!selectionMatches(sessionId, token) || !batch.length) throw new Error("File selection changed. Please try again.");
    const headers = requestHeaders();
    try {
      // Upload sequentially to bound browser memory and preserve selection order.
      for (const file of batch) {
        setStatus(`Uploading ${uploaded.length + 1} of ${batch.length}…`);
        uploaded.push(await upload(path, file));
        // Stop before the next file or message if the user changed session or credentials.
        if (!selectionMatches(sessionId, token)) throw new Error("Session changed during upload.");
      }
    } catch (error) {
      // Cleanup must use the original identity and preserve the actionable upload error.
      await Promise.allSettled(uploaded.map(function discard(part) {
        return fetch(`${path}/${encodeURIComponent(part.assetId)}`, { method: "DELETE", headers });
      }));
      throw error;
    }
    // A standalone file is a complete turn without an artificial text prompt.
    return text ? [{ type: "text", text }, ...uploaded] : uploaded;
  }

  /** Enable the picker only for agents with session storage and the default chat contract. */
  function configure(agent) {
    attach.hidden = !agent.endpoints?.assets || agent.entrypoint?.kind !== "agent" || Boolean(Object.keys(agent.inputSchema || {}).length);
    // A different agent may no longer accept the pending attachments.
    if (attach.hidden) clear();
  }

  /** Report whether an attachment-only turn can be submitted. */
  function hasFiles() {
    return files.length > 0;
  }

  attach.addEventListener("click", openPicker);
  picker.addEventListener("change", selectFiles);
  return { configure, hasFiles, prepare, clear, render };
})();
