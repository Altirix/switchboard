// The WebSocket of a display's page (docs/design.md, section 12.6). The page runs in a sandbox with an origin of its
// own, so it can open no connection to the portal. This takes the place of WebSocket: it passes the bytes to the
// portal's page around it, which holds the real WebSocket of the session (portal.js).
"use strict";
window.WebSocket = class {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  binaryType = "arraybuffer";
  protocol = "";
  readyState = 0;
  onopen = null;
  onmessage = null;
  onclose = null;
  onerror = null;
  #port;

  constructor() {
    const { port1, port2 } = new MessageChannel();
    this.#port = port1;
    port1.onmessage = ({ data }) => {
      if (data instanceof ArrayBuffer) {
        this.onmessage?.({ data });
      } else if (data.type === "open") {
        this.readyState = 1;
        this.onopen?.({});
      } else if (this.readyState !== 3) {
        this.readyState = 3;
        port1.close();
        this.onclose?.({ code: data.code, reason: "", wasClean: data.clean });
      }
    };
    window.parent.postMessage("switchboard-display", "*", [port2]);
  }

  // A view can be a part of a larger buffer, so this sends a copy of the part only.
  send(data) {
    const part = data instanceof ArrayBuffer ? data.slice(0) : new Uint8Array(data.buffer, data.byteOffset, data.byteLength).slice().buffer;
    this.#port.postMessage(part, [part]);
  }

  close() {
    if (this.readyState < 2) {
      this.readyState = 2;
      this.#port.postMessage("close");
    }
  }
};

// The portal's page can give the keys to the frame only. Pass them on to the display's canvas.
window.addEventListener("focus", () => {
  if (document.activeElement === document.body) document.querySelector("canvas")?.focus();
});
