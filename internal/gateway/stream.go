package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// streamBuffer is how many messages wait for a slow GET stream. More are dropped.
const streamBuffer = 64

// streamMaxBytes bounds the bytes that wait for a slow GET stream. A message that would pass it closes the stream.
const streamMaxBytes = 8 << 20

// streamStallBeats is how many heartbeats one write to a GET stream may take: about two minutes. A client that reads
// nothing for so long is gone. Without the limit, it would hold its connection after the session's end, and the
// gateway's stop would wait for it.
const streamStallBeats = 5

// get serves the GET stream: notifications and requests from the server to the client (docs/design.md, section
// 6.2). A session has at most one. The stream is not activity: it does not keep a session from going idle.
func (s *Server) get(w http.ResponseWriter, r *http.Request, p *project, ep *endpoint, c caller) {
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		http.Error(w, "Accept must include text/event-stream", http.StatusNotAcceptable)
		return
	}
	sess, status := s.lookup(r.Header.Get(HeaderSession), p, ep, c)
	if sess == nil {
		badStatus(w, status)
		return
	}
	ch := make(chan []byte, streamBuffer)
	sess.mu.Lock()
	switch {
	case sess.state.leaving():
		sess.mu.Unlock()
		badStatus(w, http.StatusNotFound)
		return
	case sess.stream != nil:
		sess.mu.Unlock()
		http.Error(w, "this session already has a GET stream", http.StatusConflict)
		return
	}
	sess.stream, sess.streamBytes = ch, 0
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		if sess.stream == ch {
			sess.stream, sess.streamBytes = nil, 0
		}
		sess.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if rc.Flush() != nil {
		return
	}
	beat := time.NewTicker(s.opt.Heartbeat)
	defer beat.Stop()
	// A later request on the connection has no write deadline.
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case b, ok := <-ch:
			if !ok {
				return
			}
			sess.mu.Lock()
			if sess.stream == ch {
				sess.streamBytes -= len(b)
			}
			sess.mu.Unlock()
			_ = rc.SetWriteDeadline(time.Now().Add(streamStallBeats * s.opt.Heartbeat))
			_, err = fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		case <-beat.C:
			_ = rc.SetWriteDeadline(time.Now().Add(streamStallBeats * s.opt.Heartbeat))
			_, err = fmt.Fprint(w, ": keep-alive\n\n")
		}
		if err != nil || rc.Flush() != nil {
			return
		}
	}
}
