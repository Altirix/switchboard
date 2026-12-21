// The stand-in for noVNC's script: it sends three bytes to the session's display and shows what comes back.
const socket = new WebSocket("the portal's page picks the address");
socket.onopen = () => socket.send(new Uint8Array([0, 1, 2, 3, 0]).subarray(1, 4));
socket.onmessage = (e) => { document.body.dataset.echo = new Uint8Array(e.data).join(); };
socket.onclose = () => { document.body.dataset.closed = "yes"; };
export {};
