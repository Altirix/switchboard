package portal

import "net/http"

// This file is what the portal's two proxies pass on: the hub's proxy to a peer, and the proxy to a sidecar's display.
// The far side of each may be hostile. So each list names what passes, and all else stays.

var (
	// toPeerHeaders are the headers of the owner's request that a peer needs. The edge may add others that hold the
	// owner's sign-in, such as a cookie or an access token. The hub adds its own after these (toPeer).
	toPeerHeaders = append([]string{
		"Accept", "Accept-Encoding", "Content-Type", "If-Modified-Since", "If-None-Match", "If-Range", "Origin", "Range",
		"Referer", HeaderRequest, HeaderUser, "User-Agent",
	}, toSocketHeaders...)

	// peerHeaders are the headers of a peer's answer that the hub passes on. The hub sets the security headers itself,
	// and a peer sets no cookie, CORS, cache clearing, reporting or service worker scope on the portal's origin.
	peerHeaders = []string{
		"Accept-Ranges", "Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Length", "Content-Range",
		"Content-Type", "Date", "ETag", "Last-Modified", "Location", "Retry-After", "Vary", "X-Accel-Buffering",
	}

	// toSocketHeaders are the headers of a request for a display's WebSocket, and socketHeaders those of its answer.
	toSocketHeaders = []string{
		"Connection", "Sec-WebSocket-Extensions", "Sec-WebSocket-Key", "Sec-WebSocket-Protocol", "Sec-WebSocket-Version", "Upgrade",
	}
	socketHeaders = []string{"Connection", "Date", "Sec-WebSocket-Accept", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Upgrade"}
)

// onlyHeaders gives the headers of h that keep names.
func onlyHeaders(h http.Header, keep []string) http.Header {
	out := make(http.Header, len(keep))
	for _, k := range keep {
		if v := h.Values(k); len(v) > 0 {
			out[http.CanonicalHeaderKey(k)] = v
		}
	}
	return out
}

// finalAnswer is the writer of a proxy's answer. It drops each informational answer, such as 103 Early Hints: the
// proxy passes one on with all its headers, before the check of the real answer.
type finalAnswer struct{ http.ResponseWriter }

func (w finalAnswer) WriteHeader(status int) {
	if status >= http.StatusOK || status == http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
	}
}

// Unwrap lets the proxy flush the event stream and take over the connection of a WebSocket.
func (w finalAnswer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
