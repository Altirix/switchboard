// The portal's small script (docs/portal.md, PD02 and PD03). The pages work without it, only less live.
"use strict";
(function () {
  const live = document.getElementById("live");
  const word = live && live.querySelector("[data-live-word]");
  const dot = live && live.querySelector(".dot");
  function setLive(state) {
    if (!live) return;
    live.dataset.state = state;
    const marks = { live: ["●", "live"], reconnecting: ["◌", "reconnecting"], off: ["○", "not live"] };
    dot.textContent = marks[state][0];
    word.textContent = marks[state][1];
  }

  // Reload the main content when the gateway reports an event, unless the owner is typing or a menu is open.
  let timer = null;
  function busy() {
    const a = document.activeElement;
    return (a && a.closest("main") && /^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName)) ||
      document.querySelector("main details[open]") || document.querySelector(".upload-progress:not([hidden])");
  }
  async function refresh() {
    // A new frame would drop the display's connection.
    if (document.querySelector("[data-display]")) return;
    if (busy()) { schedule(); return; }
    try {
      const resp = await fetch(location.href, { headers: { Accept: "text/html" }, credentials: "same-origin" });
      if (!resp.ok) return;
      const doc = new DOMParser().parseFromString(await resp.text(), "text/html");
      const next = doc.getElementById("main");
      if (next) { document.getElementById("main").replaceChildren(...next.childNodes); bind(document.getElementById("main")); }
    } catch (e) { /* The next event tries again. */ }
  }
  function schedule() { clearTimeout(timer); timer = setTimeout(refresh, 500); }

  if (window.EventSource && live) {
    let es;
    let stale = null;
    const connect = () => {
      es = new EventSource(document.body.dataset.events || "/api/v1/events");
      es.onopen = () => { setLive("live"); clearTimeout(stale); stale = null; document.body.classList.remove("stale"); };
      // Each failed try gives an error. The first one starts the time.
      es.onerror = () => { setLive("reconnecting"); stale ??= setTimeout(() => document.body.classList.add("stale"), 10000); };
      ["session_start", "session_end", "branch_updated", "branch_pushed", "push_refused", "project_added"].forEach((t) => es.addEventListener(t, schedule));
    };
    connect();
  }

  function bind(root) {
    root.querySelectorAll("[data-copy]").forEach((b) => b.addEventListener("click", () => {
      navigator.clipboard.writeText(b.dataset.copy).then(() => { b.textContent = "Copied"; setTimeout(() => { b.textContent = "Copy"; }, 1500); });
    }));
    // Keyboard: give the keys to an element, such as the display's frame.
    root.querySelectorAll("[data-focus]").forEach((b) => b.addEventListener("click", () => {
      const t = document.getElementById(b.dataset.focus);
      if (t) { t.focus(); }
    }));
    root.querySelectorAll("[data-autosubmit]").forEach((s) => s.addEventListener("change", () => s.form.submit()));
    root.querySelectorAll("form[data-upload]").forEach(bindUpload);
  }

  // Upload with progress: PUT the file to the API, so the gateway streams it into the store.
  function bindUpload(form) {
    const input = form.querySelector("input[type=file]");
    const box = form.querySelector(".upload-progress");
    const bar = box.querySelector("progress");
    const text = box.querySelector("[data-upload-text]");
    form.addEventListener("dragover", (e) => { e.preventDefault(); });
    form.addEventListener("drop", (e) => { e.preventDefault(); if (e.dataTransfer.files.length) { input.files = e.dataTransfer.files; form.requestSubmit(); } });
    form.addEventListener("submit", (e) => {
      const file = input.files[0];
      if (!file) return;
      e.preventDefault();
      const xhr = new XMLHttpRequest();
      xhr.open("PUT", form.dataset.upload + encodeURIComponent(file.name));
      xhr.setRequestHeader("X-Portal-Request", "1");
      box.hidden = false;
      box.querySelector("[data-upload-name]").textContent = file.name;
      box.querySelector("[data-upload-cancel]").onclick = () => xhr.abort();
      xhr.upload.onprogress = (p) => { if (p.lengthComputable) { bar.value = Math.round(p.loaded * 100 / p.total); text.textContent = bar.value + "%"; } };
      xhr.onload = () => {
        let body = {};
        try { body = JSON.parse(xhr.responseText); } catch (err) { /* Not JSON. */ }
        if (xhr.status === 201) {
          const s = body.sample;
          const params = new URLSearchParams(location.search);
          location.href = location.pathname + "/" + s.sha256 + "?project=" + encodeURIComponent(params.get("project") || "") +
            "&name=" + encodeURIComponent(s.name) + "&msg=" + (body.sameContent && body.sameContent.length ? "duplicate" : "uploaded");
        } else { text.textContent = "Failed: " + (body.error || xhr.status); }
      };
      xhr.onerror = () => { text.textContent = "Failed: the connection was lost."; };
      xhr.onabort = () => { box.hidden = true; };
      xhr.send(file);
    });
  }

  // The display of a session (docs/design.md, section 12.6) runs in a sandbox and opens no connection. Its page asks
  // for one with a port, and this script passes the bytes between the port and the session's WebSocket. The address
  // is the display's own folder: the page in the sandbox does not choose it.
  let display = null;
  window.addEventListener("message", (e) => {
    const frame = document.querySelector("[data-display]");
    if (!frame || e.source !== frame.contentWindow || e.data !== "switchboard-display" || e.ports.length !== 1) return;
    const port = e.ports[0];
    const url = new URL(frame.src);
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    url.pathname = url.pathname.split("/").slice(0, 6).join("/") + "/websockify";
    url.search = "";
    // A page that connects again, such as after a reload, has no use for its old connection.
    if (display) display.close();
    const ws = display = new WebSocket(url);
    ws.binaryType = "arraybuffer";
    ws.onopen = () => {
      port.postMessage({ type: "open" });
      // A browser does not let a page in a sandbox take the focus.
      if (document.activeElement === document.body) frame.focus();
    };
    ws.onmessage = (m) => { if (m.data instanceof ArrayBuffer) port.postMessage(m.data, [m.data]); };
    ws.onclose = (c) => port.postMessage({ type: "close", code: c.code, clean: c.wasClean });
    port.onmessage = (m) => {
      if (m.data === "close") ws.close();
      else if (m.data instanceof ArrayBuffer && ws.readyState === WebSocket.OPEN) ws.send(m.data);
    };
  });

  const menu = document.querySelector("[data-menu]");
  if (menu) menu.addEventListener("click", () => {
    const nav = document.getElementById("nav");
    nav.classList.toggle("open");
    menu.setAttribute("aria-expanded", nav.classList.contains("open"));
  });
  const host = document.querySelector("[data-host-switch]");
  if (host) host.addEventListener("change", () => { location.href = host.value; });
  document.addEventListener("keydown", (e) => {
    if (e.key === "/" && !/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement.tagName)) {
      const f = document.querySelector("main input, main select");
      if (f) { e.preventDefault(); f.focus(); }
    }
  });
  bind(document);
})();
