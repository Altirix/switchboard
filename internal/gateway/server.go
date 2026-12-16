// Package gateway is the MCP front end of Switchboard (docs/design.md, sections 5 and 6). It speaks Streamable HTTP
// to agents and stdio to one server process for each session.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	// Capabilities make the capabilities that kinds name. A kind that names one without a factory is an error.
	Capabilities map[string]Factory
}

// Server is the gateway. It implements http.Handler.
type Server struct {
	cfg   Config
	opt   Options
	kinds map[string]*kindState

	events *eventLog
	epoch  string
	// base is the context of work that no request owns, such as the end steps of a session.
	base context.Context

	mu       sync.Mutex
	projects map[string]*project
	sessions map[string]*Session
	parked   map[string]SessionInfo
	audit    *auditLog
}

// kindState is a kind with what the gateway made for it: the probe result, its capabilities and its tools.
type kindState struct {
	Kind
	name     string
	probe    probeResult
	caps     []Capability
	tools    map[string]Tool
	toolDefs []json.RawMessage
}

type project struct {
	Project
	kind *kindState
}

func (p *project) dir(stateDir string) string { return filepath.Join(stateDir, "projects", p.Name) }

// New makes a server: it builds each kind's capabilities and reads projects.json. Call Probe before it serves.
func New(cfg Config, opt Options) (*Server, error) {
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
	s := &Server{
		cfg: cfg, opt: opt, kinds: map[string]*kindState{}, events: newEventLog(10000), epoch: newSessionID(), base: context.Background(), projects: map[string]*project{}, sessions: map[string]*Session{},
		parked: map[string]SessionInfo{}, audit: &auditLog{path: filepath.Join(cfg.StateDir, "audit", "audit.jsonl")},
	}
	if err := s.audit.load(); err != nil {
		return nil, err
	}
	for _, name := range cfg.KindNames() {
		k, err := s.newKind(name, cfg.Kinds[name])
		if err != nil {
			return nil, err
		}
		s.kinds[name] = k
		if !k.Projects {
			s.projects[name] = &project{Project: Project{Name: name, Kind: name, MaxSessions: k.MaxSessions}, kind: k}
		}
	}
	stored, err := loadProjects(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range stored {
		if err := s.addProject(p); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) newKind(name string, k Kind) (*kindState, error) {
	ks := &kindState{Kind: k, name: name, tools: map[string]Tool{}}
	tools := coreTools()
	for _, c := range k.Capabilities {
		f := s.opt.Capabilities[c]
		if f == nil {
			return nil, fmt.Errorf("kind %s: capability %s is not built into this gateway", name, c)
		}
		capability, err := f(CapabilityEnv{KindName: name, Kind: k, Config: &s.cfg, Log: s.opt.Log.With("kind", name, "capability", c)})
		if err != nil {
			return nil, fmt.Errorf("kind %s: capability %s: %w", name, c, err)
		}
		ks.caps = append(ks.caps, capability)
		if tp, ok := capability.(ToolProvider); ok {
			tools = append(tools, tp.Tools()...)
		}
	}
	for _, t := range tools {
		if _, dup := ks.tools[t.Name()]; dup || t.Name() == "" {
			return nil, fmt.Errorf("kind %s: tool %q is given twice or has no name", name, t.Name())
		}
		ks.tools[t.Name()] = t
		ks.toolDefs = append(ks.toolDefs, t.Definition)
	}
	return ks, nil
}

// addProject checks a project and adds it to the table, without saving.
func (s *Server) addProject(p Project) error {
	if err := p.complete(&s.cfg); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.projects[p.Name]; ok {
		return fmt.Errorf("project %s: %w", p.Name, ErrProjectExists)
	}
	s.projects[p.Name] = &project{Project: p, kind: s.kinds[p.Kind]}
	return nil
}

// AddProject adds a project and saves projects.json. The project is live at once (docs/design.md, section 14b).
func (s *Server) AddProject(p Project) (Project, error) {
	if err := s.addProject(p); err != nil {
		return Project{}, err
	}
	if err := s.saveProjects(); err != nil {
		s.mu.Lock()
		delete(s.projects, p.Name)
		s.mu.Unlock()
		return Project{}, err
	}
	s.mu.Lock()
	added := s.projects[p.Name].Project
	s.mu.Unlock()
	s.Emit(Event{Type: EventProjectAdded, Project: added.Name})
	return added, nil
}

// ErrProjectBusy is returned when a project to remove has sessions.
var ErrProjectBusy = errors.New("the project has sessions: end them first")

// RemoveProject removes a project of a kind with projects. Its folder stays in the state folder.
func (s *Server) RemoveProject(name string) error {
	s.mu.Lock()
	p := s.projects[name]
	if p == nil || !p.kind.Projects {
		s.mu.Unlock()
		return fmt.Errorf("project %s: not found", name)
	}
	for _, sess := range s.sessions {
		if sess.project == p {
			s.mu.Unlock()
			return fmt.Errorf("project %s: %w", name, ErrProjectBusy)
		}
	}
	delete(s.projects, name)
	s.mu.Unlock()
	if err := s.saveProjects(); err != nil {
		s.mu.Lock()
		s.projects[name] = p
		s.mu.Unlock()
		return err
	}
	return nil
}

// Projects gives every project, sorted by name.
func (s *Server) Projects() []Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Project, 0, len(s.projects))
	for _, p := range s.projects {
		out = append(out, p.Project)
	}
	slices.SortFunc(out, byName)
	return out
}

func (s *Server) saveProjects() error {
	var stored []Project
	for _, p := range s.Projects() {
		if s.kinds[p.Kind].Projects {
			stored = append(stored, p)
		}
	}
	if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("projects: %w", err)
	}
	return saveProjects(s.cfg.StateDir, stored)
}

func (s *Server) project(name string) *project {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.projects[name]
}

// newSessionID gives 128 random bits in base32: visible ASCII, as the transport asks.
func newSessionID() string {
	return rand.Text()
}

// ServeHTTP routes /<project>/mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/mcp")
	p := s.project(name)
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
		s.initialize(w, r, p, msgs[0])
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
	_, _ = w.Write(b) //nolint:gosec // G705: the body is JSON, sent as application/json, not HTML.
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
func (s *Server) initialize(w http.ResponseWriter, r *http.Request, p *project, m jsonrpc.Message) {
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
	if err := s.open(sess, r.URL.Query()); err != nil {
		writeMessages(w, http.StatusBadRequest, []jsonrpc.Message{jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, err.Error())}, false)
		return
	}
	s.opt.Log.Info("session start", "session", sess.id, "project", p.Name, "client", sess.client, "version", version)
	sess.Emit(Event{Type: EventSessionStart, Detail: sess.client})

	probe := p.kind.probe
	result := map[string]any{"protocolVersion": version, "capabilities": probe.Capabilities, "serverInfo": probe.ServerInfo}
	if probe.Instructions != "" {
		result["instructions"] = probe.Instructions
	}
	reply, err := jsonrpc.NewResult(m.ID, result)
	if err != nil {
		http.Error(w, "cannot encode the reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set(HeaderSession, sess.id)
	writeMessages(w, http.StatusOK, []jsonrpc.Message{reply}, false)
}

// open runs the Open hooks of a new session. When one refuses, the session is gone.
func (s *Server) open(sess *Session, query url.Values) error {
	for _, c := range sess.project.kind.caps {
		o, ok := c.(Opener)
		if !ok {
			continue
		}
		if err := o.Open(sess, query); err != nil {
			s.remove(sess.id)
			sess.release()
			return err
		}
	}
	return nil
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
		if sess.idleFor(now) > time.Duration(sess.project.kind.IdleTimeout) {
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
