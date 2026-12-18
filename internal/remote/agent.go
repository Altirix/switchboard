package remote

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	// Connected, when set, gets each change of the connection: true once the gateway let the runner in, false when
	// the connection has ended. A test waits on it.
	Connected func(bool)

	mu       sync.Mutex
	sessions map[string]*session
	// units are the units that run now, by name.
	units map[string]ownUnit
}

// New makes a remote runner. It reads the token file and the CA file.
func New(cfg Config, version string, log *slog.Logger) (*Agent, error) {
	token, err := ReadToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	tc, err := cfg.tlsOptions().clientTLS()
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Agent{
		cfg: cfg, token: token, tls: tc, log: log, version: version, Retry: 2 * time.Second, CgroupRoot: runner.CgroupRoot,
		sessions: map[string]*session{}, units: map[string]ownUnit{},
	}, nil
}

// Run dials the gateway and serves it until ctx ends. When the connection fails or ends, it dials again.
func (a *Agent) Run(ctx context.Context) error {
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
	a.dropAll()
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
		Grace: time.Duration(a.cfg.ReconnectGrace), Kinds: a.cfg.offers(),
	}
	var welcome Welcome
	err = writeJSONLine(c, hello)
	if err == nil {
		err = readJSONLine(br, &welcome)
	}
	_ = c.SetDeadline(time.Time{})
	if err == nil && welcome.Error != "" {
		err = fmt.Errorf("the gateway refused the runner: %s", welcome.Error)
	}
	if err != nil {
		_ = c.Close()
		return err
	}
	a.log.Info("connected to the gateway", "gateway", a.cfg.Gateway)
	a.notify(true)
	err = serveLink(ctx, &bufConn{Conn: c, r: br}, a.handler())
	a.notify(false)
	a.log.Warn("the connection to the gateway ended")
	a.dropAll()
	return err
}

func (a *Agent) notify(up bool) {
	if a.Connected != nil {
		a.Connected(up)
	}
}

// dial opens the connection: TCP, then TLS unless the config is insecure.
func (a *Agent) dial(ctx context.Context) (net.Conn, error) {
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
	mux.HandleFunc("POST "+PathSignal, a.signal)
	mux.HandleFunc("POST "+PathEnd, a.end)
	mux.HandleFunc("GET "+PathUsage, a.usage)
	mux.HandleFunc("POST "+PathLogs, a.logs)
	return mux
}

// refuse answers a request that the runner does not run, and logs why.
func (a *Agent) refuse(w http.ResponseWriter, status int, err error) {
	a.log.Warn("request refused", "error", err.Error())
	http.Error(w, err.Error(), status)
}

// errNoUnit refuses a unit that this runner did not start, or that has ended.
var errNoUnit = errors.New("the unit was not started by this runner, or has ended")
