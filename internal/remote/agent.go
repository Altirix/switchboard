package remote

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
)

// Agent is a remote runner. It runs as root, like the local runner, and starts each server and sidecar as a
// transient systemd unit.
type Agent struct {
	cfg     Config
	token   []byte
	tls     *tls.Config
	log     *slog.Logger
	version string
	// Retry is the wait before the runner dials again, after a connection failed or ended. New sets it to 2s.
	Retry time.Duration
	// ChownGroup gives a folder to the config's group. Nil leaves the folder's group as it is.
	ChownGroup func(path string) error
	// CgroupRoot is the cgroup folder of the units. New sets it to runner.CgroupRoot.
	CgroupRoot string
	// Init is the switchboard binary, which runs each unit's command as the child of PID 1 (runner.Init). Empty runs
	// the command as PID 1 itself.
	Init string
	// Connected, when set, gets each change of the connection: true once the gateway let the runner in, false when
	// the connection has ended. A test waits on it.
	Connected func(bool)

	mu       sync.Mutex
	sessions map[string]*session
	// units are the units that this runner started and that run now, by name.
	units map[string]*unit
	// stopping is set when the runner stops: no unit starts from then on.
	stopping bool
	// servers are the servers of the sessions and of the probe, by session, so a new stream can take one again.
	servers map[string]*serverIO
	// probing has one token: the right to run a probe.
	probing chan struct{}
	// lost ends every session when the gateway does not come back within the grace.
	lost *time.Timer
}

// New makes a remote runner. It reads the token file and the CA file.
func New(cfg Config, version string, log *slog.Logger) (*Agent, error) {
	token, err := ReadToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	var tc *tls.Config
	if !cfg.Shared {
		if tc, err = cfg.tlsOptions().clientTLS(); err != nil {
			return nil, err
		}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Agent{
		cfg: cfg, token: token, tls: tc, log: log, version: version, Retry: 2 * time.Second, CgroupRoot: runner.CgroupRoot,
		sessions: map[string]*session{}, units: map[string]*unit{}, servers: map[string]*serverIO{},
		probing: make(chan struct{}, 1),
	}, nil
}

// Run dials the gateway and serves it until ctx ends. When the connection fails or ends, it dials again.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.stopLeftovers(); err != nil {
		a.log.Error("cannot stop the units of an earlier run", "error", err.Error())
	}
	// Folders of an earlier run belong to sessions that no longer run.
	for _, d := range []string{"sessions", "sock", "probe"} {
		if err := os.RemoveAll(filepath.Join(a.cfg.StateDir, d)); err != nil {
			return fmt.Errorf("old folders: %w", err)
		}
	}
	for ctx.Err() == nil {
		if err := a.connect(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("connection to the gateway", "error", err.Error())
		}
		select {
		case <-ctx.Done():
		case <-time.After(a.Retry):
		}
	}
	a.shutDown()
	return nil
}

// connect makes one connection and serves it until it ends.
func (a *Agent) connect(ctx context.Context) error {
	c, err := a.dial(ctx)
	if err != nil {
		return err
	}
	br := bufio.NewReader(c)
	_ = c.SetDeadline(time.Now().Add(greetTimeout))
	hello := Hello{
		Name: a.cfg.Name, Token: string(a.token), Protocol: Protocol, Version: a.version,
		Grace: time.Duration(a.cfg.ReconnectGrace), Kinds: a.cfg.offers(), Shared: a.cfg.Shared,
	}
	var welcome Welcome
	// The runner stops: it does not wait for the greeting's deadline.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	err = writeJSONLine(c, hello)
	if err == nil {
		err = readJSONLine(br, &welcome)
	}
	stop()
	_ = c.SetDeadline(time.Time{})
	if err == nil && welcome.Error != "" {
		err = fmt.Errorf("the gateway refused the runner: %s", welcome.Error)
	}
	if err != nil {
		_ = c.Close()
		return err
	}
	a.log.Info("connected to the gateway", "gateway", a.cfg.Gateway)
	a.found()
	a.notify(true)
	// When the runner stops, it ends its servers and sessions first. Their streams end, and the gateway sees each
	// session end, not a lost runner.
	link, cancelLink := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelLink()
	ending := context.AfterFunc(ctx, func() {
		a.shutDown()
		cancelLink()
	})
	defer ending()
	err = serveLink(link, &bufConn{Conn: c, r: br}, a.handler())
	a.notify(false)
	grace := time.Duration(a.cfg.ReconnectGrace)
	a.log.Warn("the connection to the gateway ended; the sessions wait for it", "grace", grace.String())
	a.mu.Lock()
	a.lost = time.AfterFunc(grace, func() {
		a.log.Warn("the gateway did not come back; ending every session")
		a.dropAll()
	})
	a.mu.Unlock()
	return err
}

// shutDown ends every session, then each unit that is left, such as a build. No unit starts from now on.
func (a *Agent) shutDown() {
	a.mu.Lock()
	a.stopping = true
	a.mu.Unlock()
	a.dropAll()
	a.mu.Lock()
	left := slices.Collect(maps.Values(a.units))
	a.mu.Unlock()
	var wg sync.WaitGroup
	for _, u := range left {
		wg.Go(u.kill)
	}
	wg.Wait()
}

// found stops the wait for the gateway: it is back within the grace, and its sessions go on.
func (a *Agent) found() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lost != nil {
		a.lost.Stop()
		a.lost = nil
	}
}

func (a *Agent) notify(up bool) {
	if a.Connected != nil {
		a.Connected(up)
	}
}

// dial opens the connection: the gateway's unix socket for a shared runner, else TCP, then TLS unless the config is
// insecure.
func (a *Agent) dial(ctx context.Context) (net.Conn, error) {
	if path, ok := strings.CutPrefix(a.cfg.Gateway, "unix:"); ok && a.cfg.Shared {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			err = a.checkGatewayUser(c)
		}
		if err != nil && c != nil {
			_ = c.Close()
			c = nil
		}
		return c, err
	}
	u, err := url.Parse(a.cfg.Gateway)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil || a.tls == nil {
		return c, err
	}
	tc := tls.Client(c, a.tls)
	hctx, cancel := context.WithTimeout(ctx, greetTimeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("tls: %w", err)
	}
	return tc, nil
}

// handler is the runner's API.
func (a *Agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PathStart, a.start)
	mux.HandleFunc("POST "+PathAttach, a.attach)
	mux.HandleFunc("POST "+PathSignal, a.signal)
	mux.HandleFunc("POST "+PathEnd, a.end)
	mux.HandleFunc("GET "+PathUsage, a.usage)
	mux.HandleFunc("POST "+PathLogs, a.logs)
	mux.HandleFunc("POST "+PathView, a.view)
	if a.cfg.Shared {
		mux.HandleFunc("POST "+PathBind, a.bind)
		mux.HandleFunc("POST "+PathPause, a.pause)
		mux.HandleFunc("POST "+PathBuild, a.build)
	}
	return mux
}

// refuse answers a request that the runner does not run, and logs why.
func (a *Agent) refuse(w http.ResponseWriter, status int, err error) {
	a.log.Warn("request refused", "error", err.Error())
	http.Error(w, err.Error(), status)
}

// errNoUnit refuses a unit that this runner did not start, or that has ended.
var errNoUnit = errors.New("the unit was not started by this runner, or has ended")
