// Package gateway is the MCP front end of Switchboard (docs/design.md, sections 5 and 6). It speaks Streamable HTTP
// to agents and stdio to one server process for each session.
package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/jsonrpc"

	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/state"
)

// SupportedVersions are the MCP protocol versions that the gateway offers, newest first (docs/design.md, section
// 6.2). It never offers the stateless one.
var SupportedVersions = []string{"2025-06-18", "2025-03-26"}

// The HTTP headers of the Streamable HTTP transport.
const (
	HeaderSession = "Mcp-Session-Id"
	HeaderVersion = "Mcp-Protocol-Version"
	// HeaderClient is the client's name that the edge sets from the token (docs/design.md, section 12.3). The docs
	// write it X-MCP-Client. Header names ignore case, and this is the canonical form.
	HeaderClient = "X-Mcp-Client"
)

// The gateway's own JSON-RPC error codes.
const (
	CodeSessionEnding = -32001
	CodeServerStopped = -32002
	CodeServerStart   = -32003
	CodeCallTimeout   = -32004
	CodeSessionLimit  = -32005
	CodeNoMemory      = -32006
	CodeDraining      = -32007
	CodeReplyTooLarge = -32008
	CodeClientLimit   = -32009
	// CodeRunnerAway answers a request for a kind whose runner is not connected. The client may try again later.
	CodeRunnerAway = -32010
	CodeNoScope    = -32011
)

// maxBatch is the most messages in one POST.
const maxBatch = 100

// Options are the parts of the outside world that a test can replace.
type Options struct {
	Log *slog.Logger
	Now func() time.Time
	// NewID makes a session's public handle (Session.ID). The secret Mcp-Session-Id is the handle, a dot and 128
	// random bits, and the gateway makes that part itself.
	NewID func() string
	// Heartbeat is the time between comment lines on an idle GET stream. Zero means 25 seconds.
	Heartbeat time.Duration
	// Capabilities make the capabilities that kinds name. A kind that names one without a factory is an error.
	Capabilities map[string]Factory
	// ReadyTimeout limits one run of the slow readiness checks. Zero means DefaultReadyTimeout.
	ReadyTimeout time.Duration
	// Usage reads what a session's server uses, for the meter. Nil means the server's own reading. The demo portal
	// gives fixed values, so that its pictures do not change from one run to the next.
	Usage func(*child.Process) (child.Usage, error)
	// State is the gateway's store. Nil means the file state.db in the config's state folder.
	State *state.Store
	// Relay keeps the relay's reports. Without it, the gateway refuses every report but done.
	Relay RelayBook
}

// Server is the gateway. It implements http.Handler.
type Server struct {
	cfg   Config
	opt   Options
	kinds map[string]*kindState
	// edge are the prefixes of cfg.TrustedProxies.
	edge []netip.Prefix

	events *eventLog
	// base is the context of work that no request owns, such as the end steps of a session.
	base context.Context //nolint:containedctx // Work that outlives a request, such as the end steps of a session, needs a context of its own.
	// ending counts the end paths that run, so that Shutdown waits for those that others started too.
	ending sync.WaitGroup
	// meter keeps what the servers use (docs/gateway.md, section 12).
	meter meter
	// projectsFile orders the writes of projects.json.
	projectsFile sync.Mutex

	mu       sync.Mutex
	projects map[string]*project
	sessions map[string]*Session
	parked   map[string]SessionInfo
	draining bool
	// drainingProjects are the projects that drain on their own, without the host.
	drainingProjects map[string]bool
	audit            *auditLog
	// ready keeps the results of the slow readiness checks. relaySeen is the time of the relay's last call, in Unix
	// nanoseconds, or 0.
	ready     *readyBook
	relaySeen atomic.Int64
	// probeRetry is the first wait before a failed probe on a runner runs again. New sets it to firstProbeRetry.
	probeRetry time.Duration
	// runners are the remote runners, or nil when the config has none.
	runners *remoteRunners
	// stopping is closed when Shutdown starts, which stop does.
	stopping chan struct{}
	stop     func()
}

// kindState is a kind with what the gateway made for it: the probe result, its capabilities and its tools.
type kindState struct {
	Kind
	name string
	// endpoints are the MCP addresses of each project of the kind. The key "" is the project's own.
	endpoints map[string]*endpoint
	caps      []Capability
	tools     map[string]Tool
	toolDefs  []json.RawMessage
}

// New makes a server: it checks the files of the host that the config names, builds each kind's capabilities and
// reads projects.json. Call Probe before it serves.
func New(cfg Config, opt Options) (*Server, error) {
	opt, err := opt.complete(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, opt: opt, kinds: map[string]*kindState{}, events: newEventLog(10000), base: context.Background(), projects: map[string]*project{}, sessions: map[string]*Session{},
		parked: map[string]SessionInfo{}, drainingProjects: map[string]bool{}, meter: meter{history: map[string][]UsePoint{}}, audit: &auditLog{path: filepath.Join(cfg.StateDir, "audit", "audit.jsonl")},
	}
	s.stopping = make(chan struct{})
	s.stop = sync.OnceFunc(func() { close(s.stopping) })
	if err := cfg.checkViewFolders(); err != nil {
		return nil, err
	}
	if err := s.audit.load(); err != nil {
		return nil, err
	}
	if err := errors.Join(loadLimits(s.base, opt.State, cfg.StateDir), loadScopes(s.base, opt.State, cfg.StateDir)); err != nil {
		return nil, err
	}
	s.ready = &readyBook{checks: []*slowCheck{{name: CheckState, run: s.checkState}, {name: CheckSpace, run: s.checkSpace}}}
	s.probeRetry = firstProbeRetry
	if s.runners, err = newRemoteRunners(s); err != nil {
		return nil, err
	}
	edge, err := ParsePrefixes(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}
	s.edge = edge
	warn(opt.Log, cfg.Warnings())
	for _, name := range cfg.KindNames() {
		k, err := s.newKind(name, cfg.Kinds[name])
		if err != nil {
			return nil, err
		}
		s.kinds[name] = k
		if !k.Projects {
			s.projects[name] = &project{Project: Project{ID: "kind-" + name, Name: name, Kind: name, MaxSessions: k.MaxSessions}, kind: k}
		}
	}
	stored, err := loadProjects(s.base, opt.State, cfg.StateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range stored {
		if _, err := s.addProject(p); err != nil {
			return nil, err
		}
	}
	s.writeProjectsFile()
	return s, nil
}

// warn logs the weak parts of the config at start.
func warn(log *slog.Logger, warnings []string) {
	for _, w := range warnings {
		log.Warn("weak config", "warning", w)
	}
}

func (s *Server) newKind(name string, k Kind) (*kindState, error) {
	k.runs = s.cfg.runsOf(k)
	ks := &kindState{Kind: k, name: name, tools: map[string]Tool{}}
	tools := coreTools()
	for _, c := range k.Capabilities {
		if slices.Contains(coreCapabilities, c) {
			continue
		}
		f := s.opt.Capabilities[c]
		if f == nil {
			return nil, fmt.Errorf("kind %s: capability %s is not built into this gateway", name, c)
		}
		capability, err := f(CapabilityEnv{KindName: name, Kind: k, Config: &s.cfg, Builds: s.BuildRunner()})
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
	return ks, ks.newEndpoints()
}

// session gives a live session, or nil.
func (s *Server) session(id string) *Session {
	return locked(&s.mu, func() *Session { return s.sessions[id] })
}

// ServeHTTP routes /<project>/mcp, /<project>/<endpoint>/mcp and the readiness probe.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == ReadyPath {
		s.serveReady(w, r)
		return
	}
	c, err := s.callerOf(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	// The scope comes first, so that a caller whose scope does not admit it cannot tell which projects exist.
	p, ep := s.route(r.URL.Path)
	if !s.admits(r.Context(), r, c, p) {
		refuseScope(w)
		return
	}
	if p == nil {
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
		s.post(w, r, p, ep, c)
	case http.MethodGet:
		s.get(w, r, p, ep, c)
	case http.MethodDelete:
		s.deleteSession(w, r, p, ep, c)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) post(w http.ResponseWriter, r *http.Request, p *project, ep *endpoint, c caller) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	// MaxBytesReader fails first, at the same limit, and makes the server close the connection after the answer.
	body, err := guard.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBody), s.cfg.MaxBody)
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
		writeError(w, http.StatusBadRequest, nil, jsonrpc.CodeParseError, err.Error())
		return
	}
	if len(msgs) > maxBatch {
		badRequest(w, fmt.Sprintf("a batch may hold at most %d messages", maxBatch))
		return
	}
	sid := r.Header.Get(HeaderSession)
	if slices.ContainsFunc(msgs, func(m jsonrpc.Message) bool { return m.Method == "initialize" }) {
		if batch || sid != "" {
			badRequest(w, "initialize must be a single message without "+HeaderSession)
			return
		}
		s.initialize(w, r, p, ep, c, msgs[0])
		return
	}
	sess, status := s.lookup(sid, p, ep, c)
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

// lookup finds the session of a request, or gives the HTTP status for a missing (400) or unknown (404) id, or for
// another scope (403). A session is known only by its secret id, at the address of its project and endpoint, and only
// to the caller that the edge named when it opened. Its handle, such as from a commit's trailer, does not reach it.
func (s *Server) lookup(sid string, p *project, ep *endpoint, c caller) (*Session, int) {
	if sid == "" {
		return nil, http.StatusBadRequest
	}
	// gosec follows a request header through a function call into the session's paths, but not through a map read.
	s.mu.Lock()
	sess := s.sessions[handleOf(sid)]
	s.mu.Unlock()
	switch {
	case sess == nil || !sess.opens(sid) || sess.project.Name != p.Name || sess.endpoint != ep || sess.edge.client != c.client:
		return nil, http.StatusNotFound
	case sess.edge.scope != c.scope:
		return nil, http.StatusForbidden
	}
	return sess, http.StatusOK
}

func badStatus(w http.ResponseWriter, status int) {
	switch status {
	case http.StatusBadRequest:
		badRequest(w, "missing "+HeaderSession)
	case http.StatusForbidden:
		refuseScope(w)
	default:
		writeError(w, status, nil, jsonrpc.CodeInvalidRequest, "session not found: initialize again")
	}
}

func badRequest(w http.ResponseWriter, message string) {
	writeError(w, http.StatusBadRequest, nil, jsonrpc.CodeInvalidRequest, message)
}

func writeError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	writeMessages(w, status, []jsonrpc.Message{jsonrpc.NewError(id, code, message)}, false)
}

func writeMessages(w http.ResponseWriter, status int, msgs []jsonrpc.Message, batch bool) {
	b, err := jsonrpc.Encode(msgs, batch)
	writeBody(w, status, b, err)
}

// writeBody sends a JSON body, or a server error when it could not be encoded.
func writeBody(w http.ResponseWriter, status int, b []byte, err error) {
	if err != nil {
		http.Error(w, "cannot encode the reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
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
func (s *Server) initialize(w http.ResponseWriter, r *http.Request, p *project, ep *endpoint, c caller, m jsonrpc.Message) {
	var params initializeParams
	if m.Kind() != jsonrpc.Request || json.Unmarshal(m.Params, &params) != nil {
		badRequest(w, "initialize must be a request with params")
		return
	}
	if err := s.kindReady(p.kind, ep); err != nil {
		writeError(w, http.StatusServiceUnavailable, m.ID, CodeRunnerAway, err.Error())
		return
	}
	version := negotiate(params.ProtocolVersion)
	sess := newSession(s, p, s.opt.NewID(), params.ClientInfo.Name, version, m.Params)
	sess.endpoint, sess.edge = ep, c
	switch {
	case c.scope != "":
		// The owner named the scope, so its name counts as a name from the edge does.
		sess.client = ScopePrefix + c.scope
	case c.client != "":
		sess.client = c.client
	}
	if code, err := s.admit(sess); err != nil {
		writeError(w, http.StatusServiceUnavailable, m.ID, code, err.Error())
		return
	}
	if err := s.open(sess, r.URL.Query()); err != nil {
		writeError(w, http.StatusBadRequest, m.ID, jsonrpc.CodeInvalidParams, err.Error())
		return
	}
	s.opt.Log.Info("session start", "session", sess.id, "project", p.Name, "endpoint", ep.name, "client", logtext.Clean(sess.client), "user", logtext.Clean(sess.edge.user), "version", logtext.Clean(version))
	sess.Emit(Event{Type: EventSessionStart, Detail: sess.client})
	s.Audit(AuditEntry{Actor: sess.actor(), User: sess.edge.user, Project: p.Name, Session: sess.id, Action: "session.start", Target: sess.auditTarget()})

	probe := ep.probed()
	res := map[string]any{"protocolVersion": version, "capabilities": probe.Capabilities, "serverInfo": probe.ServerInfo}
	if probe.Instructions != "" {
		res["instructions"] = probe.Instructions
	}
	w.Header().Set(HeaderSession, sess.secret)
	writeMessages(w, http.StatusOK, []jsonrpc.Message{result(m.ID, res)}, false)
}

// open runs the Open hooks of a new session. When one refuses, the session is gone.
func (s *Server) open(sess *Session, query url.Values) error {
	for _, o := range hooks[Opener](sess.project.kind.caps) {
		if err := o.Open(sess, query); err != nil {
			s.remove(sess.id)
			sess.release()
			return err
		}
	}
	return nil
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request, p *project, ep *endpoint, c caller) {
	sess, status := s.lookup(r.Header.Get(HeaderSession), p, ep, c)
	if sess == nil {
		badStatus(w, status)
		return
	}
	sess.end("client delete")
	w.WriteHeader(http.StatusNoContent)
}

// complete fills the options that the caller left out.
func (opt Options) complete(stateDir string) (Options, error) {
	opt.Log = cmp.Or(opt.Log, slog.New(slog.DiscardHandler))
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.NewID == nil {
		opt.NewID = newHandle
	}
	if opt.Usage == nil {
		opt.Usage = (*child.Process).Usage
	}
	if opt.Heartbeat <= 0 {
		opt.Heartbeat = 25 * time.Second
	}
	if opt.ReadyTimeout <= 0 {
		opt.ReadyTimeout = DefaultReadyTimeout
	}
	if opt.State == nil {
		var err error
		if opt.State, err = OpenState(stateDir); err != nil {
			return opt, err
		}
	}
	return opt, nil
}

// OpenState opens the store of a state folder, and makes the folder when it is not there.
func OpenState(stateDir string) (*state.Store, error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	return state.Open(filepath.Join(stateDir, "state.db"))
}

// State gives the gateway's store.
func (s *Server) State() *state.Store { return s.opt.State }
