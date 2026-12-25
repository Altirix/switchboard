package edge

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file is the edge as a client of its servers. All clients of the edge share one session with each server, so the
// edge keeps nothing for a client. The servers' own HTTP front, such as mcp-proxy, already gives all sessions one process.

const (
	// upstreamVersion is the protocol version that the edge asks its servers for.
	upstreamVersion = "2025-06-18"
	// openTimeout is the time for the handshake with a server and its list of tools.
	openTimeout = 15 * time.Second
	// cancelTimeout is the time to tell a server that a client went away.
	cancelTimeout = 5 * time.Second
	// maxAnswer bounds one message of a server. Screenshots and documents run to megabytes.
	maxAnswer = 64 << 20
	// maxPages bounds the pages of a server's list of tools.
	maxPages        = 50
	maxInstructions = 16 << 10
)

// errSessionGone means that the server no longer knows the session. It then did not run the request.
var errSessionGone = errors.New("the server does not know the session")

// server is one MCP server that the edge calls.
type server struct {
	name, url string
	deny      []string
	version   string
	client    *http.Client
	metrics   *metrics
	nextID    atomic.Int64
	// opening is held by the one request that opens a session.
	opening chan struct{}

	mu   sync.Mutex
	sess *upstreamSession
}

// upstreamSession is a session with a server. It does not change after the handshake, but for its tools.
type upstreamSession struct {
	id, version, instructions string
	tools                     atomic.Pointer[map[string]bool]
}

// newClient makes the HTTP client for the servers. It uses no proxy from the environment and follows no redirect: a
// server must not choose where the edge connects to.
func newClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // The standard library sets it.
	t.Proxy = nil
	t.MaxIdleConnsPerHost = 16
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// session gives the session with the server, and opens one when there is none.
func (s *server) session(ctx context.Context) (*upstreamSession, error) {
	if sess := s.current(); sess != nil {
		return sess, nil
	}
	select {
	case s.opening <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.opening }()
	if sess := s.current(); sess != nil {
		return sess, nil
	}
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	sess, err := s.open(ctx)
	s.answered(err)
	if err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}
	s.mu.Lock()
	s.sess = sess
	s.mu.Unlock()
	return sess, nil
}

func (s *server) current() *upstreamSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sess
}

// drop forgets a session that the server does not know, unless another request already opened a new one.
func (s *server) drop(sess *upstreamSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == sess {
		s.sess = nil
	}
}

// open does the handshake. It reads the tools too, because the metrics name only a tool that the server lists.
func (s *server) open(ctx context.Context) (*upstreamSession, error) {
	params, err := json.Marshal(map[string]any{
		"protocolVersion": upstreamVersion, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": serverName, "version": s.version},
	})
	if err != nil {
		return nil, err
	}
	sess := &upstreamSession{}
	req := jsonrpc.NewRequest(s.nextID.Add(1), "initialize", params)
	m, header, err := s.post(ctx, sess, req)
	if err != nil {
		return nil, err
	}
	if m.Error != nil {
		return nil, m.Error
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
	}
	if err := json.Unmarshal(m.Result, &res); err != nil {
		return nil, fmt.Errorf("the answer to initialize: %w", err)
	}
	sess.id = header.Get(headerSession)
	sess.version = cmp.Or(res.ProtocolVersion, upstreamVersion)
	sess.instructions = strings.ToValidUTF8(res.Instructions[:min(len(res.Instructions), maxInstructions)], "")
	if _, _, err := s.post(ctx, sess, jsonrpc.NewNotification("notifications/initialized", nil)); err != nil {
		return nil, err
	}
	if _, err := s.listWith(ctx, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// request sends a request in the shared session, and gives the server's answer: a result or an error. When the server
// ended the session, it opens a new one and sends the request once more.
func (s *server) request(ctx context.Context, method string, params json.RawMessage) (jsonrpc.Message, error) {
	var m jsonrpc.Message
	err := s.inSession(ctx, func(sess *upstreamSession) error {
		var err error
		m, err = s.requestWith(ctx, sess, method, params)
		return err
	})
	return m, err
}

// inSession runs do with the session, and once more with a new session when the server does not know the first.
func (s *server) inSession(ctx context.Context, do func(*upstreamSession) error) error {
	sess, err := s.session(ctx)
	if err == nil {
		if err = do(sess); errors.Is(err, errSessionGone) {
			s.drop(sess)
			if sess, err = s.session(ctx); err == nil {
				err = do(sess)
			}
		}
	}
	s.answered(err)
	return err
}

// answered notes for the metrics whether the server answered. A client that went away says nothing about the server.
func (s *server) answered(err error) {
	if !errors.Is(err, context.Canceled) {
		s.metrics.answered(s.name, err == nil)
	}
}

func (s *server) requestWith(ctx context.Context, sess *upstreamSession, method string, params json.RawMessage) (jsonrpc.Message, error) {
	req := jsonrpc.NewRequest(s.nextID.Add(1), method, params)
	m, _, err := s.post(ctx, sess, req)
	if err != nil && ctx.Err() != nil {
		s.cancel(ctx, sess, req.ID)
	}
	return m, err
}

// cancel tells the server to stop work on a request whose client went away or whose time is over. To a server of the
// 2025 versions, a closed connection does not say so.
func (s *server) cancel(ctx context.Context, sess *upstreamSession, id json.RawMessage) {
	params := json.RawMessage(`{"requestId":` + string(id) + `}`)
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	go func() {
		defer stop()
		_, _, _ = s.post(ctx, sess, jsonrpc.NewNotification("notifications/cancelled", params))
	}()
}

// tool is one tool of a server, as raw JSON by key.
type tool map[string]json.RawMessage

func (t tool) name() string {
	var name string
	_ = json.Unmarshal(t["name"], &name) // An invalid name stays empty.
	return name
}

// list gives the tools of the server that are not denied.
func (s *server) list(ctx context.Context) ([]tool, error) {
	var tools []tool
	err := s.inSession(ctx, func(sess *upstreamSession) error {
		var err error
		tools, err = s.listWith(ctx, sess)
		return err
	})
	return tools, err
}

func (s *server) listWith(ctx context.Context, sess *upstreamSession) ([]tool, error) {
	var tools []tool
	known := map[string]bool{}
	params := json.RawMessage(`{}`)
	for range maxPages {
		page, next, err := s.listPage(ctx, sess, params)
		if err != nil {
			return nil, err
		}
		for _, t := range page {
			if name := t.name(); name != "" && !known[name] {
				known[name] = true
				if !slices.Contains(s.deny, name) {
					tools = append(tools, t)
				}
			}
		}
		if next == nil {
			sess.tools.Store(&known)
			return tools, nil
		}
		params = next
	}
	return nil, fmt.Errorf("the list of tools has more than %d pages", maxPages)
}

// listPage gives one page of the server's tools, and the params of the next page, or nil after the last one.
func (s *server) listPage(ctx context.Context, sess *upstreamSession, params json.RawMessage) ([]tool, json.RawMessage, error) {
	m, err := s.requestWith(ctx, sess, "tools/list", params)
	if err != nil {
		return nil, nil, err
	}
	if m.Error != nil {
		return nil, nil, m.Error
	}
	var page struct {
		Tools      []tool `json:"tools"`
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(m.Result, &page); err != nil {
		return nil, nil, fmt.Errorf("the answer to tools/list: %w", err)
	}
	if page.NextCursor == "" {
		return page.Tools, nil, nil
	}
	next, err := json.Marshal(map[string]string{"cursor": page.NextCursor})
	return page.Tools, next, err
}

// lists reports whether the server listed the tool the last time.
func (s *server) lists(name string) bool {
	sess := s.current()
	if sess == nil {
		return false
	}
	known := sess.tools.Load()
	return known != nil && (*known)[name]
}

// post sends one message. For a request it gives the server's answer.
func (s *server) post(ctx context.Context, sess *upstreamSession, m jsonrpc.Message) (jsonrpc.Message, http.Header, error) {
	body, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		return jsonrpc.Message{}, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return jsonrpc.Message{}, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sess.version != "" {
		req.Header.Set(headerVersion, sess.version)
	}
	if sess.id != "" {
		req.Header.Set(headerSession, sess.id)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return jsonrpc.Message{}, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	// The spec asks for 404. Some servers answer 400 to a session id that they do not know.
	case sess.id != "" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest):
		return jsonrpc.Message{}, nil, fmt.Errorf("%w: HTTP %d", errSessionGone, resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return jsonrpc.Message{}, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	case m.Kind() == jsonrpc.Notification:
		return jsonrpc.Message{}, resp.Header, nil
	}
	answer, err := readAnswer(resp, m.ID)
	return answer, resp.Header, err
}

// readAnswer reads the answer to the request id: one JSON message, or an event stream that holds it.
func readAnswer(resp *http.Response, id json.RawMessage) (jsonrpc.Message, error) {
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch media {
	case "application/json":
		b, err := guard.ReadAll(resp.Body, maxAnswer)
		if err != nil {
			return jsonrpc.Message{}, err
		}
		m, ok := answerTo(b, id)
		if !ok {
			return jsonrpc.Message{}, errors.New("the server's message is not an answer to the request")
		}
		return m, nil
	case "text/event-stream":
		return readEvents(resp.Body, id)
	}
	return jsonrpc.Message{}, fmt.Errorf("the answer has the content type %q", logtext.Bound(media, maxName))
}

// readEvents reads an event stream up to the answer to the request id. The server's notifications before it, such as
// its progress, go no further.
func readEvents(r io.Reader, id json.RawMessage) (jsonrpc.Message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxAnswer)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(data)+len(value) > maxAnswer {
				return jsonrpc.Message{}, guard.ErrTooLarge
			}
			// JSON may have a line break between its tokens, so the lines of one event join without one.
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
			continue
		}
		if len(line) == 0 {
			if m, ok := answerTo(data, id); ok {
				return m, nil
			}
			data = data[:0]
		}
	}
	if err := sc.Err(); err != nil {
		return jsonrpc.Message{}, err
	}
	return jsonrpc.Message{}, errors.New("the event stream ended without the answer")
}

// answerTo reads b as the answer to the request id.
func answerTo(b []byte, id json.RawMessage) (jsonrpc.Message, bool) {
	var m jsonrpc.Message
	if json.Unmarshal(b, &m) != nil || m.Kind() != jsonrpc.Response || jsonrpc.IDKey(m.ID) != jsonrpc.IDKey(id) {
		return jsonrpc.Message{}, false
	}
	return m, true
}
