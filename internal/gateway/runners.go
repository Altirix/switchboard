package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// This file is the gateway's side of the remote runners (docs/design.md, section 6.6): the listener that they dial,
// the check of each one, and the sessions that they run.

// errRunnerAway is the cause of a request that needs a remote runner that is not connected.
var errRunnerAway = errors.New("the kind's remote runner is not connected; try again later")

// remoteRunners are the remote runners of the config, and the connection of each one that is in.
type remoteRunners struct {
	srv    *Server
	tokens map[string][]byte
	tls    *tls.Config

	mu    sync.Mutex
	state map[string]*runnerState
}

// runnerState is what the gateway knows of one remote runner.
type runnerState struct {
	// client is the runner's connection, or nil when it is not connected.
	client *remote.Client
	// back is closed when the runner connects next.
	back  chan struct{}
	hello remote.Hello
	since time.Time
	// refused is why the gateway refused the runner's last try, if it did.
	refused string
	// servers are the servers that run on the runner, by session. They outlive a broken connection.
	servers map[string]*remote.Server
	// ended are the sessions that ended while the runner was away. The runner ends them when it comes back.
	ended []remote.EndRequest
	// lost parks the runner's sessions when it does not come back within its grace.
	lost *time.Timer
}

// newRemoteRunners reads the runners' tokens and the listener's certificate. The runner of the gateway's host is one
// of them, as LocalRunner. It gives nil when the config has no runner.
func newRemoteRunners(s *Server) (*remoteRunners, error) {
	rc := s.cfg.Runners
	if rc == nil && s.cfg.Runner == nil {
		return nil, nil //nolint:nilnil // No runners is a valid answer.
	}
	r := &remoteRunners{srv: s, tokens: map[string][]byte{}, state: map[string]*runnerState{}}
	files := map[string]string{}
	if rc != nil {
		for name, rr := range rc.Remote {
			files[name] = rr.TokenFile
		}
	}
	if s.cfg.Runner != nil {
		files[LocalRunner] = s.cfg.Runner.TokenFile
	}
	for name, file := range files {
		t, err := remote.ReadToken(file)
		if err != nil {
			return nil, fmt.Errorf("runner %s: %w", name, err)
		}
		r.tokens[name] = t
		r.state[name] = &runnerState{servers: map[string]*remote.Server{}, back: make(chan struct{})}
	}
	if rc != nil && !rc.Insecure {
		cert, err := tls.LoadX509KeyPair(rc.CertFile, rc.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("runners: certificate: %w", err)
		}
		r.tls = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	}
	return r, nil
}

// ServeRunners takes the connections of remote runners on l until l is closed or ctx ends.
func (s *Server) ServeRunners(ctx context.Context, l net.Listener) error {
	if s.runners == nil {
		return errors.New("the config has no runners")
	}
	if s.runners.tls != nil {
		l = tls.NewListener(l, s.runners.tls)
	}
	return s.serveRunners(ctx, l)
}

// ServeLocalRunner takes the connections of the runner of the gateway's host on l, the unix socket of the config's
// runner, until l is closed or ctx ends.
func (s *Server) ServeLocalRunner(ctx context.Context, l net.Listener) error {
	if s.cfg.Runner == nil {
		return errors.New("the config has no runner")
	}
	return s.serveRunners(ctx, l)
}

// serveRunners takes the runners' connections on l.
func (s *Server) serveRunners(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("runners: accept: %w", err)
		}
		go s.runners.serve(ctx, c)
	}
}

// greetTimeout bounds the TLS handshake of a runner's connection.
const greetTimeout = 10 * time.Second

// serve checks one runner's connection, and keeps it until it ends.
func (r *remoteRunners) serve(ctx context.Context, c net.Conn) {
	if tc, ok := c.(*tls.Conn); ok {
		hctx, cancel := context.WithTimeout(ctx, greetTimeout)
		err := tc.HandshakeContext(hctx)
		cancel()
		if err != nil {
			r.srv.opt.Log.Warn("runner TLS handshake", "address", c.RemoteAddr().String(), "error", err.Error())
			_ = c.Close()
			return
		}
	}
	client, hello, err := remote.Accept(ctx, c, r.check)
	if err != nil {
		r.refused(c.RemoteAddr().String(), hello.Name, err)
		return
	}
	r.connected(ctx, hello, client)
	r.srv.probeRemote(ctx, hello, client)
	select {
	case <-client.Done():
	case <-ctx.Done():
		_ = client.Close()
	}
	r.disconnected(hello.Name, client)
}

// check lets in a runner of the config with its own token, the protocol of this gateway, and each kind that the
// gateway gives it.
func (r *remoteRunners) check(h remote.Hello) error {
	// One answer, and one compare of a token, for both causes: a stranger learns no runner's name from the gateway.
	want, ok := r.tokens[h.Name]
	switch {
	case !remote.SameToken(h.Token, want) || !ok:
		return errUnknownRunner
	case h.Protocol != remote.Protocol:
		return fmt.Errorf("protocol %d: this gateway speaks %d", h.Protocol, remote.Protocol)
	case h.Shared != (h.Name == LocalRunner):
		return errors.New("only the runner of the gateway's host is shared, and it must be")
	}
	var errs []error
	for _, kind := range r.kindsOf(h.Name) {
		k := r.srv.cfg.Kinds[kind]
		errs = append(errs, k.checkOffer(kind, h.Kinds))
	}
	return errors.Join(errs...)
}

// kindsOf gives the kinds that a runner runs, in order.
func (r *remoteRunners) kindsOf(name string) []string {
	var out []string
	for _, kind := range r.srv.cfg.KindNames() {
		if r.srv.kinds[kind].runs == name {
			out = append(out, kind)
		}
	}
	return out
}

// errUnknownRunner refuses a runner whose name is not in the config, or whose token is wrong.
var errUnknownRunner = errors.New("the runner's name is not in the gateway's config, or it has a wrong token")

// refused records a runner that the gateway did not let in, in the audit.
func (r *remoteRunners) refused(addr, name string, err error) {
	name = logtext.Bound(logtext.Clean(name), maxClient)
	r.srv.opt.Log.Warn("runner refused", "address", addr, "runner", name, "error", err.Error())
	if !errors.Is(err, remote.ErrRefused) {
		return // The connection broke before the runner said who it is.
	}
	r.mu.Lock()
	if st := r.state[name]; st != nil {
		st.refused = err.Error()
	}
	r.mu.Unlock()
	r.srv.Audit(AuditEntry{Actor: "runner:" + name, Action: "runner.connect", Target: addr, Result: "refused", Detail: err.Error()})
}

// connected keeps the runner's new connection. A runner that connects again replaces its old connection, and takes
// its servers again: within its grace, they wait on the runner.
func (r *remoteRunners) connected(ctx context.Context, h remote.Hello, c *remote.Client) {
	r.mu.Lock()
	st := r.state[h.Name]
	old := st.client
	st.client, st.hello, st.since, st.refused = c, h, r.srv.opt.Now(), ""
	close(st.back)
	st.back = make(chan struct{})
	if st.lost != nil {
		st.lost.Stop()
		st.lost = nil
	}
	servers, ended := maps.Clone(st.servers), st.ended
	st.ended = nil
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	r.srv.opt.Log.Info("runner connected", "runner", h.Name, "version", logtext.Clean(h.Version), "servers", len(servers))
	r.srv.Audit(AuditEntry{Actor: "runner:" + h.Name, Action: "runner.connect", Detail: "version " + logtext.Bound(h.Version, maxClient)})
	for id, srv := range servers {
		if err := srv.Reattach(ctx, c); err != nil {
			if broke(ctx, c) {
				// The runner has the server still. Its next connection takes it, or lose ends it after the grace.
				r.srv.opt.Log.Warn("the runner's connection broke before it gave the server back", "runner", h.Name, "session", id)
				continue
			}
			r.srv.opt.Log.Warn("the runner did not give the server back", "runner", h.Name, "session", id, "error", err.Error())
			if sess := r.srv.session(id); sess != nil && sess.LocksEnforced() {
				sess.endLost(ctx, c)
			}
			srv.Lose()
		}
	}
	for _, req := range ended {
		go r.srv.endOn(c, req)
	}
}

// breakWait is how long a connection may take to show that it broke, after a request on it failed.
const breakWait = time.Second

// broke reports whether a request failed because its connection to the runner ended, and not by the runner's answer.
func broke(ctx context.Context, c *remote.Client) bool {
	select {
	case <-c.Done():
		return true
	case <-ctx.Done(): // The gateway takes no more connections, and closes this one.
		return true
	case <-time.After(breakWait):
		return false
	}
}

// disconnected forgets the runner's connection, unless a newer one has replaced it. The calls of its sessions end
// with a retryable error. When the runner does not come back within its grace, its sessions are parked.
func (r *remoteRunners) disconnected(name string, c *remote.Client) {
	r.mu.Lock()
	st := r.state[name]
	gone, grace := st.client == c, st.hello.Grace
	if gone {
		st.client = nil
		st.lost = time.AfterFunc(grace, func() { r.lose(name) })
	}
	r.mu.Unlock()
	if !gone {
		return
	}
	r.srv.opt.Log.Warn("runner disconnected; its sessions wait for it", "runner", name, "grace", grace.String())
	for _, sess := range r.sessionsOf(name) {
		sess.cancelCalls(errRunnerAway)
	}
}

// cancelCalls cancels the calls that the session's server runs now, with cause.
func (s *Session) cancelCalls(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.inflight {
		cancel(cause)
	}
}

// lose parks the sessions of a runner that did not come back within its grace. The runner has ended them.
func (r *remoteRunners) lose(name string) {
	r.mu.Lock()
	st := r.state[name]
	back := st.client != nil
	servers := maps.Clone(st.servers)
	if !back {
		st.lost, st.ended = nil, nil
	}
	r.mu.Unlock()
	if back {
		return
	}
	for _, srv := range servers {
		srv.Lose()
	}
	for _, sess := range r.sessionsOf(name) {
		go sess.endParked(reasonRunnerLost, errRunnerLost)
	}
}

// reasonRunnerLost is the reason of a session that its runner lost.
const reasonRunnerLost = "runner lost"

// errRunnerLost parks a session whose runner did not come back within its grace.
var errRunnerLost = errors.New("the remote runner did not come back within its grace, and ended the session")

// sessionsOf gives the live sessions of the runner's kinds.
func (r *remoteRunners) sessionsOf(name string) []*Session {
	var out []*Session
	for _, sess := range r.srv.all() {
		if sess.project.kind.runs == name {
			out = append(out, sess)
		}
	}
	return out
}

// keep keeps a session's server, so the runner's next connection takes it again, until it is done.
func (r *remoteRunners) keep(name, session string, srv *remote.Server) {
	r.mu.Lock()
	r.state[name].servers[session] = srv
	r.mu.Unlock()
	go func() {
		<-srv.Done()
		r.mu.Lock()
		if r.state[name].servers[session] == srv {
			delete(r.state[name].servers, session)
		}
		r.mu.Unlock()
	}()
}

// client gives the connection of a runner, or errRunnerAway.
func (r *remoteRunners) client(name string) (*remote.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.state[name]; st != nil && st.client != nil {
		return st.client, nil
	}
	return nil, errRunnerAway
}

// await gives the connection of a runner of the config, and waits for it until ctx ends.
func (r *remoteRunners) await(ctx context.Context, name string) (*remote.Client, error) {
	for {
		r.mu.Lock()
		c, back := r.state[name].client, r.state[name].back
		r.mu.Unlock()
		if c != nil {
			return c, nil
		}
		select {
		case <-back:
		case <-ctx.Done():
			return nil, errRunnerAway
		}
	}
}

// capOf gives the cap of a remote kind's units, as its runner said when it last connected.
func (r *remoteRunners) capOf(runnerName, kind string) runner.Limits {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state[runnerName].hello.Kinds[kind].Cap
}

// probeRemote probes the kinds of a runner that has just connected. The runner's config may have changed since it last
// connected. It tries a probe that failed again, until each one has worked or the connection ends.
func (s *Server) probeRemote(ctx context.Context, h remote.Hello, c *remote.Client) {
	done := map[*endpoint]bool{}
	for wait := s.probeRetry; !s.probeKinds(ctx, h, c, done); wait = min(2*wait, maxProbeRetry) {
		select {
		case <-ctx.Done():
			return
		case <-c.Done():
			return
		case <-time.After(wait):
		}
	}
}

// firstProbeRetry is the wait before the gateway tries a failed probe again. Each wait is twice the last one, up to
// maxProbeRetry.
const (
	firstProbeRetry = 5 * time.Second
	maxProbeRetry   = 5 * time.Minute
)

// probeKinds probes each kind of a runner, and each endpoint of the kind with a server of its own on the runner, but
// not those in done. It adds each one that works to done, and reports whether all have worked. An endpoint whose probe
// fails keeps its earlier probe.
func (s *Server) probeKinds(ctx context.Context, h remote.Hello, c *remote.Client, done map[*endpoint]bool) bool {
	all := true
	for _, kind := range s.runners.kindsOf(h.Name) {
		k := s.kinds[kind]
		own := h.Kinds[kind].Endpoints
		for _, epName := range append([]string{""}, k.endpointNames()...) {
			ep := k.endpoints[epName]
			if epName != "" && !slices.Contains(own, epName) {
				if main := k.main().seen.Load(); main != nil { // It runs the kind's server.
					ep.setProbe(main.probe)
					s.warnMissing(k, ep)
				}
				continue
			}
			if done[ep] {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
			r, err := s.remoteProbe(pctx, c, k, epName)
			cancel()
			if err != nil {
				s.opt.Log.Error("probe", "kind", kind, "endpoint", epName, "runner", h.Name, "error", err.Error())
				all = false
				continue
			}
			ep.setProbe(r)
			done[ep] = true
			s.opt.Log.Info("probe", "kind", kind, "endpoint", epName, "runner", h.Name, "tools", len(r.Tools))
			s.warnMissing(k, ep)
		}
	}
	return all
}

// remoteProbeTimeout bounds the probe of one remote kind.
const remoteProbeTimeout = 2 * time.Minute

func (s *Server) remoteProbe(ctx context.Context, c *remote.Client, k *kindState, endpoint string) (probeResult, error) {
	grace := time.Duration(k.StopGrace)
	proc, err := startServer(s.answerServer, func(onMessage func(jsonrpc.Message)) (*child.Process, error) {
		srv, err := c.Start(ctx, remote.StartRequest{Kind: k.name, Probe: true, Endpoint: endpoint, Grace: grace}, child.Spec{OnMessage: onMessage})
		if err != nil {
			return nil, err
		}
		return srv.Process, nil
	})
	if err != nil {
		return probeResult{}, err
	}
	defer proc.Stop(grace)
	return probeCalls(ctx, proc)
}

// ownServer reports whether the kind's endpoint runs a server of its own on the kind's runner, as the runner said when
// it last connected.
func (r *remoteRunners) ownServer(runnerName, kind, endpoint string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return endpoint != "" && slices.Contains(r.state[runnerName].hello.Kinds[kind].Endpoints, endpoint)
}

// kindReady refuses a session of a remote kind while its runner is away, or before the first probe of the session's
// endpoint.
func (s *Server) kindReady(k *kindState, ep *endpoint) error {
	if k.runs == "" {
		return nil
	}
	if _, err := s.runners.client(k.runs); err != nil {
		return err
	}
	if ep.seen.Load() == nil {
		return errors.New("the kind's remote runner has connected, but its probe has not finished; try again later")
	}
	return nil
}

// startRemote starts the session's server on its kind's remote runner. The lines of its sidecars go to the gateway's
// log until the server stops.
func (s *Session) startRemote(ctx context.Context, spec child.Spec) (*child.Process, error) {
	k := s.project.kind
	c, err := s.srv.runners.client(k.runs)
	if err != nil {
		return nil, err
	}
	req := remote.StartRequest{
		Kind: k.name, Project: s.project.Name, Session: s.id, Client: s.client, Limits: s.srv.spawnLimits(s.project.Project),
		Grace: s.grace(),
	}
	if k.runs == LocalRunner {
		req.Workdir, req.Locked = s.Workdir(), s.locked(ctx)
	}
	if s.srv.runners.ownServer(k.runs, k.name, s.endpoint.name) {
		req.Endpoint = s.endpoint.name
	}
	// A start that fails may leave a unit on the runner.
	s.units.unsure.Store(true)
	if k.Has("sidecars") {
		s.units.sidecars.Store(true)
		s.followSidecars(ctx, c, req)
	}
	srv, err := c.Start(ctx, req, spec)
	if err != nil {
		return nil, err
	}
	s.units.server.Store(srv)
	s.units.unsure.Store(false)
	s.srv.runners.keep(k.runs, s.id, srv)
	return srv.Process, nil
}

// followSidecars passes the lines of the session's sidecars on the runner to the gateway's log. It opens the stream
// once, before the first start, so no line is lost. The stream ends when the session ends on the runner, or the
// connection ends: the next start opens it again.
func (s *Session) followSidecars(ctx context.Context, c *remote.Client, req remote.StartRequest) {
	if s.following.Swap(true) {
		return
	}
	lines, ended, err := c.Logs(context.WithoutCancel(ctx), req)
	if err != nil {
		s.following.Store(false)
		s.Log().Warn("cannot follow the sidecars", "error", err.Error())
		return
	}
	go func() {
		for l := range lines {
			s.Log().Info("sidecar", "sidecar", l.Sidecar, "line", logtext.Clean(l.Line))
		}
		if ended() {
			s.units.sidecars.Store(false)
		}
		s.following.Store(false)
	}()
}

// endRemote stops the session's sidecars on its runner. With remove, the runner also deletes the session's folders.
// A runner that is away ends the session when it comes back, or all its sessions past its grace.
func (s *Session) endRemote(remove bool) {
	r := s.srv.runners
	r.mu.Lock()
	st := r.state[s.project.kind.runs]
	c := st.client
	if c == nil && remove {
		st.ended = append(st.ended, s.endRequest(remove))
	}
	r.mu.Unlock()
	if c != nil {
		s.srv.endOn(c, s.endRequest(remove))
	}
}

// endRequest is the request that ends the session on its runner. The runner of the gateway's host then opens what the
// session's units left closed, as the end steps read the files, and the gateway deletes them.
func (s *Session) endRequest(remove bool) remote.EndRequest {
	r := remote.EndRequest{Session: s.id, Remove: remove}
	if remove && s.project.kind.runs == LocalRunner {
		r.Open = s.project.Name
	}
	return r
}

// endOn ends a session on the runner of c. Like the end steps, it does not use the context of a request.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached end path; nolintlint sees no issue here.
func (s *Server) endOn(c *remote.Client, req remote.EndRequest) {
	ctx, cancel := context.WithTimeout(s.base, endTimeout)
	defer cancel()
	if err := c.End(ctx, req); err != nil {
		s.opt.Log.Warn("the runner did not end the session", "session", req.Session, "error", err.Error())
	}
}

// RunnerInfo is a remote runner, for the portal.
type RunnerInfo struct {
	Name      string    `json:"name"`
	Kinds     []string  `json:"kinds"`
	Connected bool      `json:"connected"`
	Since     time.Time `json:"since,omitzero"`
	Version   string    `json:"version,omitempty"`
	// Refused is why the gateway refused the runner's last try, until it lets the runner in.
	Refused string `json:"refused,omitempty"`
	// Sessions are the live sessions of the runner's kinds. Memory and CPU are what their servers use now, as the
	// gateway's meter last read them: bytes, and cores.
	Sessions int     `json:"sessions"`
	Memory   int64   `json:"memory"`
	CPU      float64 `json:"cpu"`
}

// Runners gives the remote runners of the config, in the order of their names.
func (s *Server) Runners() []RunnerInfo {
	if s.runners == nil {
		return nil
	}
	sessions := map[string]int{}
	for _, sess := range s.all() {
		sessions[sess.project.kind.runs]++
	}
	type use struct {
		memory int64
		cpu    float64
	}
	uses := map[string]use{}
	for _, u := range s.Use() {
		if sess := s.session(u.Session); sess != nil {
			runner := sess.project.kind.runs
			uses[runner] = use{memory: uses[runner].memory + u.Memory, cpu: uses[runner].cpu + u.CPU}
		}
	}
	r := s.runners
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RunnerInfo, 0, len(r.state))
	for _, name := range slices.Sorted(maps.Keys(r.state)) {
		st := r.state[name]
		info := RunnerInfo{
			Name: name, Kinds: r.kindsOf(name), Connected: st.client != nil, Refused: st.refused,
			Sessions: sessions[name], Memory: uses[name].memory, CPU: uses[name].cpu,
		}
		if st.client != nil {
			info.Since, info.Version = st.since, st.hello.Version
		}
		out = append(out, info)
	}
	return out
}

// readiness gives the readiness checks of the runners: CheckRunner for the runner of the gateway's host, and
// CheckRunners for the remote ones. Each runner in the config runs a kind, so each one must be connected. A runner
// within its reconnect grace is not ready: its sessions wait for it, but a new session of its kinds cannot start
// until it is back.
func (r *remoteRunners) readiness() []Check {
	r.mu.Lock()
	defer r.mu.Unlock()
	local, remotes := Check{Name: CheckRunner, OK: true}, Check{Name: CheckRunners, OK: true}
	for name, st := range r.state {
		switch {
		case st.client != nil:
		case name == LocalRunner:
			local = Check{Name: CheckRunner, Reason: "the runner is not connected"}
		default:
			remotes = Check{Name: CheckRunners, Reason: "a remote runner is not connected"}
		}
	}
	var out []Check
	if _, ok := r.state[LocalRunner]; ok {
		out = append(out, local)
	}
	if len(r.state) > len(out) {
		out = append(out, remotes)
	}
	return out
}

// DialSidecar connects to the socket of a sidecar of a live session: on the gateway's host, or over a stream of the
// session's remote runner. The portal carries a display's WebSocket on it.
func (s *Server) DialSidecar(ctx context.Context, session, name string) (net.Conn, error) {
	sess := s.session(session)
	if sess == nil {
		return nil, ErrNoSession
	}
	if !runner.ShortName(name) {
		// The name builds a socket's path: it must not leave the session's folder of sockets.
		return nil, fmt.Errorf("sidecar %q: not a sidecar's name", name)
	}
	k := sess.project.kind
	if k.runner == "" {
		// The gateway's own sidecars, and those of the runner of its host, have their sockets in its state folder.
		return sidecar.Dial(ctx, runner.SocketPath(runner.SocketDir(s.cfg.StateDir, session), name))
	}
	c, err := s.runners.client(k.runner)
	if err != nil {
		return nil, err
	}
	return c.View(ctx, session, name)
}

// BuildRunner runs a build on the runner of the gateway's host, and gives the builder's exit code.
type BuildRunner func(ctx context.Context, r remote.BuildRequest) (int, error)

// BuildRunner gives the runner of builds: the runner of the gateway's host, or nil without it. The builds then run
// as the gateway's child processes.
func (s *Server) BuildRunner() BuildRunner {
	if s.cfg.Runner == nil {
		return nil
	}
	return func(ctx context.Context, r remote.BuildRequest) (int, error) {
		c, err := s.runners.client(LocalRunner)
		if err != nil {
			return 0, err
		}
		return c.Build(ctx, r)
	}
}
