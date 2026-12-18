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
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the gateway's side of the remote runners (docs/design.md, section 6.6): the listener that they dial,
// the check of each one, and the sessions that they run.

// CodeRunnerAway answers a request for a kind whose remote runner is not connected. The client may try again later.
const CodeRunnerAway = -32010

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
	hello  remote.Hello
	since  time.Time
	// refused is why the gateway refused the runner's last try, if it did.
	refused string
}

// newRemoteRunners reads the runners' tokens and the listener's certificate. It gives nil when the config has no
// runners.
func newRemoteRunners(s *Server) (*remoteRunners, error) {
	rc := s.cfg.Runners
	if rc == nil {
		return nil, nil //nolint:nilnil // No runners is a valid answer.
	}
	r := &remoteRunners{srv: s, tokens: map[string][]byte{}, state: map[string]*runnerState{}}
	for name, rr := range rc.Remote {
		t, err := remote.ReadToken(rr.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("runner %s: %w", name, err)
		}
		r.tokens[name] = t
		r.state[name] = &runnerState{}
	}
	if !rc.Insecure {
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
	r.connected(hello, client)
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
	want, ok := r.tokens[h.Name]
	switch {
	case !ok:
		return errors.New("the runner's name is not in the gateway's config")
	case !remote.SameToken(h.Token, want):
		return errors.New("wrong token")
	case h.Protocol != remote.Protocol:
		return fmt.Errorf("protocol %d: this gateway speaks %d", h.Protocol, remote.Protocol)
	}
	var errs []error
	for _, kind := range r.srv.cfg.Runners.Remote[h.Name].Kinds {
		k := r.srv.cfg.Kinds[kind]
		errs = append(errs, k.checkOffer(kind, h.Kinds))
	}
	return errors.Join(errs...)
}

// refused records a runner that the gateway did not let in, in the audit.
func (r *remoteRunners) refused(addr, name string, err error) {
	name = bounded(logtext.Clean(name), maxClient)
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

// connected keeps the runner's new connection. A runner that connects again replaces its old connection.
func (r *remoteRunners) connected(h remote.Hello, c *remote.Client) {
	r.mu.Lock()
	st := r.state[h.Name]
	old := st.client
	st.client, st.hello, st.since, st.refused = c, h, r.srv.opt.Now(), ""
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	r.srv.opt.Log.Info("runner connected", "runner", h.Name, "version", logtext.Clean(h.Version))
	r.srv.Audit(AuditEntry{Actor: "runner:" + h.Name, Action: "runner.connect", Detail: "version " + h.Version})
}

// disconnected forgets the runner's connection, unless a newer one has replaced it.
func (r *remoteRunners) disconnected(name string, c *remote.Client) {
	r.mu.Lock()
	st := r.state[name]
	gone := st.client == c
	if gone {
		st.client = nil
	}
	r.mu.Unlock()
	if gone {
		r.srv.opt.Log.Warn("runner disconnected", "runner", name)
	}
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

// capOf gives the cap of a remote kind's units, as its runner said when it last connected.
func (r *remoteRunners) capOf(runnerName, kind string) runner.Limits {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state[runnerName].hello.Kinds[kind].Cap
}

// probeRemote probes each kind of a runner that has just connected, and each endpoint of the kind with a server of
// its own on the runner. The runner's config may have changed since it last connected. An endpoint whose probe fails
// keeps its earlier probe.
func (s *Server) probeRemote(ctx context.Context, h remote.Hello, c *remote.Client) {
	for _, kind := range slices.Sorted(slices.Values(s.cfg.Runners.Remote[h.Name].Kinds)) {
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
			pctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
			r, err := remoteProbe(pctx, c, k, epName)
			cancel()
			if err != nil {
				s.opt.Log.Error("probe", "kind", kind, "endpoint", epName, "runner", h.Name, "error", err.Error())
				continue
			}
			ep.setProbe(r)
			s.opt.Log.Info("probe", "kind", kind, "endpoint", epName, "runner", h.Name, "tools", len(r.Tools))
			s.warnMissing(k, ep)
		}
	}
}

// remoteProbeTimeout bounds the probe of one remote kind.
const remoteProbeTimeout = 2 * time.Minute

func remoteProbe(ctx context.Context, c *remote.Client, k *kindState, endpoint string) (probeResult, error) {
	grace := time.Duration(k.StopGrace)
	proc, err := c.Start(ctx, remote.StartRequest{Kind: k.name, Probe: true, Endpoint: endpoint, Grace: grace}, child.Spec{})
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
	if k.runner == "" {
		return nil
	}
	if _, err := s.runners.client(k.runner); err != nil {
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
	c, err := s.srv.runners.client(k.runner)
	if err != nil {
		return nil, err
	}
	req := remote.StartRequest{
		Kind: k.name, Project: s.project.Name, Session: s.id, Client: s.client, Limits: s.srv.spawnLimits(s.project.Project),
		Grace: s.grace(),
	}
	if s.srv.runners.ownServer(k.runner, k.name, s.endpoint.name) {
		req.Endpoint = s.endpoint.name
	}
	if k.Has("sidecars") {
		s.followSidecars(ctx, c, req)
	}
	return c.Start(ctx, req, spec)
}

// followSidecars passes the lines of the session's sidecars on the runner to the gateway's log. It opens the stream
// once, before the first start, so no line is lost. The stream ends when the session ends on the runner, or the
// connection ends: the next start opens it again.
func (s *Session) followSidecars(ctx context.Context, c *remote.Client, req remote.StartRequest) {
	s.mu.Lock()
	following := s.following
	s.following = true
	s.mu.Unlock()
	if following {
		return
	}
	lines, err := c.Logs(context.WithoutCancel(ctx), req)
	if err != nil {
		s.mu.Lock()
		s.following = false
		s.mu.Unlock()
		s.Log().Warn("cannot follow the sidecars", "error", err.Error())
		return
	}
	go func() {
		for l := range lines {
			s.Log().Info("sidecar", "sidecar", l.Sidecar, "line", logtext.Clean(l.Line))
		}
		s.mu.Lock()
		s.following = false
		s.mu.Unlock()
	}()
}

// endRemote stops the session's sidecars on its runner. With remove, the runner also deletes the session's folders.
// A runner that is away ends its sessions itself. Like the end steps, it does not use the context of a request.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached end path; nolintlint sees no issue here.
func (s *Session) endRemote(remove bool) {
	c, err := s.srv.runners.client(s.project.kind.runner)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.srv.base, endTimeout)
	defer cancel()
	if err := c.End(ctx, s.id, remove); err != nil {
		s.Log().Warn("the runner did not end the session", "error", err.Error())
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
}

// Runners gives the remote runners of the config, in the order of their names.
func (s *Server) Runners() []RunnerInfo {
	if s.runners == nil {
		return nil
	}
	r := s.runners
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RunnerInfo, 0, len(r.state))
	for _, name := range slices.Sorted(maps.Keys(r.state)) {
		st := r.state[name]
		info := RunnerInfo{Name: name, Kinds: s.cfg.Runners.Remote[name].Kinds, Connected: st.client != nil, Refused: st.refused}
		if st.client != nil {
			info.Since, info.Version = st.since, st.hello.Version
		}
		out = append(out, info)
	}
	return out
}

// readiness is the readiness check of the remote runners. Each runner in the config runs at least one kind, so each one
// must be connected. A runner within its reconnect grace is not ready: its sessions wait for it, but a new session
// of its kinds cannot start until it is back.
func (r *remoteRunners) readiness() Check {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, st := range r.state {
		if st.client == nil {
			return Check{Name: CheckRunners, Reason: "a remote runner is not connected"}
		}
	}
	return Check{Name: CheckRunners, OK: true}
}
