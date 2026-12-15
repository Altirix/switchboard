// Package gateway is the MCP front end of Switchboard (docs/design.md, sections 5 and 6). It speaks Streamable HTTP
// to agents and stdio to one server process for each session.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// SupportedVersions are the MCP protocol versions that the gateway offers, newest first (docs/design.md, section
// 6.2). It never offers the stateless one.
var SupportedVersions = []string{"2025-06-18", "2025-03-26"}

// The HTTP headers of the Streamable HTTP transport.
const (
	HeaderSession = "Mcp-Session-Id"
	HeaderVersion = "Mcp-Protocol-Version"
)

// The gateway's own JSON-RPC error codes.
const (
	CodeSessionEnding = -32001
	CodeServerStopped = -32002
	CodeServerStart   = -32003
	CodeCallTimeout   = -32004
	CodeSessionLimit  = -32005
)

// Options are the parts of the outside world that a test can replace.
type Options struct {
	Log   *slog.Logger
	Now   func() time.Time
	NewID func() string
	// Heartbeat is the time between comment lines on an idle GET stream. Zero means 25 seconds.
	Heartbeat time.Duration
}

// Server is the gateway. It implements http.Handler.
type Server struct {
	cfg      Config
	opt      Options
	projects map[string]*project

	mu       sync.Mutex
	sessions map[string]*Session
}

type project struct {
	Project
	probe probeResult
}

// New makes a server. Call Probe before it serves.
func New(cfg Config, opt Options) *Server {
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.NewID == nil {
		opt.NewID = newSessionID
	}
	if opt.Heartbeat <= 0 {
		opt.Heartbeat = 25 * time.Second
	}
	s := &Server{cfg: cfg, opt: opt, projects: map[string]*project{}, sessions: map[string]*Session{}}
	for _, p := range cfg.Projects {
		s.projects[p.Name] = &project{Project: p}
	}
	return s
}

// newSessionID gives 128 random bits in base32: visible ASCII, as the transport asks.
func newSessionID() string {
	return rand.Text()
}

// ServeHTTP routes /<project>/mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/mcp")
	p := s.projects[name]
	if !ok || p == nil {
		http.NotFound(w, r)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !slices.Contains(s.cfg.AllowedOrigins, o) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if v := r.Header.Get(HeaderVersion); v != "" && !slices.Contains(SupportedVersions, v) {
		http.Error(w, "unsupported "+HeaderVersion+": "+v, http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.post(w, r, p)
	case http.MethodGet:
		s.get(w, r, p)
	case http.MethodDelete:
		s.deleteSession(w, r, p)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) post(w http.ResponseWriter, r *http.Request, p *project) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "cannot read the body", http.StatusBadRequest)
		return
	}
	msgs, batch, err := jsonrpc.Parse(body)
	if err != nil {
		writeMessages(w, http.StatusBadRequest, []jsonrpc.Message{jsonrpc.NewError(nil, jsonrpc.CodeParseError, err.Error())}, false)
		return
	}
	sid := r.Header.Get(HeaderSession)
	if slices.ContainsFunc(msgs, func(m jsonrpc.Message) bool { return m.Method == "initialize" }) {
		if batch || sid != "" {
			badRequest(w, "initialize must be a single message without "+HeaderSession)
			return
		}
		s.initialize(w, p, msgs[0])
		return
	}
	sess, status := s.lookup(sid, p)
	if sess == nil {
		badStatus(w, status)
		return
	}
	replies := sess.handleAll(r.Context(), msgs)
	if len(replies) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeMessages(w, http.StatusOK, replies, batch)
}

// lookup finds the session of a request, or gives the HTTP status for a missing (400) or unknown (404) id.
func (s *Server) lookup(sid string, p *project) (*Session, int) {
	if sid == "" {
		return nil, http.StatusBadRequest
	}
	s.mu.Lock()
	sess := s.sessions[sid]
	s.mu.Unlock()
	if sess == nil || sess.project != p {
		return nil, http.StatusNotFound
	}
	return sess, http.StatusOK
}

func badStatus(w http.ResponseWriter, status int) {
	if status == http.StatusBadRequest {
		badRequest(w, "missing "+HeaderSession)
		return
	}
	writeMessages(w, status, []jsonrpc.Message{jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, "session not found: initialize again")}, false)
}

func badRequest(w http.ResponseWriter, message string) {
	writeMessages(w, http.StatusBadRequest, []jsonrpc.Message{jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, message)}, false)
}

func writeMessages(w http.ResponseWriter, status int, msgs []jsonrpc.Message, batch bool) {
	b, err := jsonrpc.Encode(msgs, batch)
	if err != nil {
		http.Error(w, "cannot encode the reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
	ClientInfo      struct {
		Name string `json:"name"`
	} `json:"clientInfo"`
}

// negotiate gives the client's version when the gateway offers it, else the newest that the gateway offers.
func negotiate(v string) string {
	if slices.Contains(SupportedVersions, v) {
		return v
	}
	return SupportedVersions[0]
}

// initialize answers initialize without the server process (docs/design.md, section 5.1, step 1).
func (s *Server) initialize(w http.ResponseWriter, p *project, m jsonrpc.Message) {
	var params initializeParams
	if m.Kind() != jsonrpc.Request || json.Unmarshal(m.Params, &params) != nil {
		badRequest(w, "initialize must be a request with params")
		return
	}
	version := negotiate(params.ProtocolVersion)
	s.mu.Lock()
	n := 0
	for _, sess := range s.sessions {
		if sess.project == p {
			n++
		}
	}
	if n >= p.MaxSessions {
		s.mu.Unlock()
		writeMessages(w, http.StatusServiceUnavailable, []jsonrpc.Message{jsonrpc.NewError(m.ID, CodeSessionLimit,
			"the project has its limit of sessions; end one and try again")}, false)
		return
	}
	sess := newSession(s, p, s.opt.NewID(), params.ClientInfo.Name, version, m.Params)
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	s.opt.Log.Info("session start", "session", sess.id, "project", p.Name, "client", sess.client, "version", version)

	result := map[string]any{"protocolVersion": version, "capabilities": p.probe.Capabilities, "serverInfo": p.probe.ServerInfo}
	if p.probe.Instructions != "" {
		result["instructions"] = p.probe.Instructions
	}
	reply, err := jsonrpc.NewResult(m.ID, result)
	if err != nil {
		http.Error(w, "cannot encode the reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set(HeaderSession, sess.id)
	writeMessages(w, http.StatusOK, []jsonrpc.Message{reply}, false)
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request, p *project) {
	sess, status := s.lookup(r.Header.Get(HeaderSession), p)
	if sess == nil {
		badStatus(w, status)
		return
	}
	sess.end("client delete")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) remove(id string) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *Server) all() []*Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

// Reap ends each session that has been idle longer than its project allows (docs/design.md, section 5.4). It
// returns when they have ended.
func (s *Server) Reap() {
	now := s.opt.Now()
	var wg sync.WaitGroup
	for _, sess := range s.all() {
		if sess.idleFor(now) > time.Duration(sess.project.IdleTimeout) {
			wg.Go(func() { sess.end("idle") })
		}
	}
	wg.Wait()
}

// RunReaper calls Reap at each tick until ctx ends.
func (s *Server) RunReaper(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Reap()
		}
	}
}

// Shutdown ends every session and returns when they have ended.
func (s *Server) Shutdown() {
	var wg sync.WaitGroup
	for _, sess := range s.all() {
		wg.Go(func() { sess.end("shutdown") })
	}
	wg.Wait()
}
