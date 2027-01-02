// Command switchboard is the one binary of Switchboard. Its sub-commands are the roles of docs/design.md,
// section 4. So far: "gateway", "relay", "runner", "remote-runner", "edge" and "version". Each role checks its config only,
// without a start, with -check.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/cap/services"

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/portal"
	"github.com/Altirix/switchboard/internal/relay"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
)

// version is set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

const usage = `usage:
  switchboard gateway -config <file> [-check]         run the MCP gateway
  switchboard relay -config <file> [-check]           run the relay that pushes session branches
  switchboard runner -config <file> [-check]          run the root runner that starts servers as systemd units
  switchboard remote-runner -config <file> [-check]   run a runner on another host, which dials the gateway
  switchboard edge -config <file> [-check]            run the MCP endpoints of servers outside Switchboard, at the edge
  switchboard auth <login|token|header|proxy> ...     sign a command-line client in with OAuth
  switchboard version                                 print the version
  switchboard init -- <command> [args...]             run a unit's command; the runner starts it as a unit's PID 1

-check checks the config and exits: 0 when it is valid, 1 with each problem when not.
It does not check the host: files, sockets and ports are checked at start.`

// Times of the gateway process.
const (
	probeTimeout = 2 * time.Minute
	reapEvery    = 30 * time.Second
	// meterEvery is the time between two samples of what the servers use.
	meterEvery      = time.Minute
	shutdownTimeout = 30 * time.Second
)

func main() {
	// The first process of a unit's PID namespace handles its own signals: it passes them on to the unit's command.
	if isInit(os.Args[1:]) {
		os.Exit(runner.Init(os.Args[2:], os.Stderr))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// isInit reports whether the arguments run the first process of a unit (runner.Init).
func isInit(args []string) bool { return len(args) > 0 && args[0] == runner.InitCommand }

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		if len(args) == 1 {
			_, _ = fmt.Fprintln(stdout, version)
			return 0
		}
	case "auth":
		return authCommand(ctx, args[1:], stdout, stderr)
	case "gateway":
		return gatewayCommand(ctx, args[1:], stdout, stderr)
	case "relay":
		return relayCommand(ctx, args[1:], stdout, stderr)
	case "runner":
		return runnerCommand(ctx, "runner", args[1:], stdout, stderr)
	case "remote-runner":
		return runnerCommand(ctx, "remote-runner", args[1:], stdout, stderr)
	case "edge":
		return edgeCommand(ctx, args[1:], stdout, stderr)
	}
	_, _ = fmt.Fprintln(stderr, usage)
	return 2
}

// roleFlags are the flags of a role.
type roleFlags struct {
	// config is the config file.
	config string
	// check asks only for a check of the config.
	check bool
}

// parseRoleFlags reads the flags of a role: -config and -check.
func parseRoleFlags(name string, args []string, stderr io.Writer) (roleFlags, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f roleFlags
	fs.StringVar(&f.config, "config", "", "the config file (JSON)")
	fs.BoolVar(&f.check, "check", false, "check the config and exit")
	if err := fs.Parse(args); err != nil || f.config == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return roleFlags{}, false
	}
	return f, true
}

func relayCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseRoleFlags("relay", args, stderr)
	if !ok {
		return 2
	}
	cfg, err := relay.LoadConfig(f.config)
	if f.check {
		return reportCheck("relay", f.config, relayHostChecks, err, stdout, stderr)
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err == nil {
		var r *relay.Relay
		if r, err = relay.New(cfg, log); err == nil {
			log.Info("relay running", "gateway", cfg.Gateway, "version", version)
			err = r.Run(ctx)
		}
	}
	if err != nil {
		log.Error("relay stopped", "error", err.Error())
		return 1
	}
	log.Info("relay stopped")
	return 0
}

// runnerCommand runs a runner: the runner of the gateway's host, as role runner, or a remote one, as role
// remote-runner. Both are a remote.Agent; the first one's config is shared.
func runnerCommand(ctx context.Context, role string, args []string, stdout, stderr io.Writer) int {
	f, ok := parseRoleFlags(role, args, stderr)
	if !ok {
		return 2
	}
	cfg, err := remote.LoadConfig(f.config)
	if err == nil && cfg.Shared != (role == "runner") {
		err = errors.New("config: the runner role needs a shared config, and the remote-runner role one that is not")
	}
	if f.check {
		return reportCheck(role, f.config, runnerHostChecks, err, stdout, stderr)
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	var a *remote.Agent
	if err == nil {
		a, err = remote.New(cfg, version, log)
	}
	if err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	a.ChownGroup = func(p string) error { return chownGroup(p, cfg.Group) }
	// Each unit runs its command under this binary's init (runner.Init).
	if a.Init, err = os.Executable(); err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	log.Info("runner running", "gateway", cfg.Gateway, "name", cfg.Name, "version", version)
	if err := a.Run(ctx); err != nil {
		log.Error("runner stopped", "error", err.Error())
		return 1
	}
	log.Info("runner stopped")
	return 0
}

// chownGroup gives path to group, or leaves it when group is empty.

func chownGroup(path, group string) error {
	if group == "" {
		return nil
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return err
	}
	return os.Chown(path, -1, gid)
}

func gatewayCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseRoleFlags("gateway", args, stderr)
	if !ok {
		return 2
	}
	cfg, err := gateway.LoadConfig(f.config)
	if f.check {
		code := reportCheck("gateway", f.config, gatewayHostChecks, err, stdout, stderr)
		if err == nil {
			for _, w := range cfg.Warnings() {
				_, _ = fmt.Fprintf(stdout, "Warning: %s.\n", w)
			}
		}
		return code
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	l, ok := openListeners(ctx, &cfg, log)
	if !ok {
		return 1
	}
	if err := serve(ctx, cfg, l, log); err != nil {
		log.Error("gateway stopped", "error", err.Error())
		return 1
	}
	return 0
}

// openListeners opens each listener of the config. On an error it closes the ones open so far and logs it.
func openListeners(ctx context.Context, cfg *gateway.Config, log *slog.Logger) (listeners, bool) {
	var l listeners
	// listen opens one listener, or logs msg.
	listen := func(ln *net.Listener, addr, msg string) bool {
		var err error
		if *ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", addr); err != nil {
			l.close()
			log.Error(msg, "error", err.Error())
		}
		return err == nil
	}
	if !listen(&l.mcp, cfg.Listen, "cannot listen") ||
		cfg.Relay != nil && !listen(&l.relay, cfg.Relay.Listen, "cannot listen for the relay") ||
		cfg.Portal != nil && !listen(&l.portal, cfg.Portal.Listen, "cannot listen for the portal") ||
		cfg.Runners != nil && !listen(&l.runners, cfg.Runners.Listen, "cannot listen for the remote runners") {
		return l, false
	}
	if cfg.Runner != nil {
		var err error
		if l.local, err = listenUnix(ctx, cfg.Runner.Socket); err != nil {
			l.close()
			log.Error("cannot listen for the runner", "error", err.Error())
			return l, false
		}
	}
	return l, true
}

// listeners are the gateway's listeners. relay, portal, runners and local are nil when the config has none.
type listeners struct {
	mcp, relay, portal, runners, local net.Listener
}

// listenUnix listens on a unix socket that only the gateway's user may open: the runner of its host dials it as
// root.
func listenUnix(ctx context.Context, path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("old socket: %w", err)
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

func (l listeners) close() {
	for _, ln := range []net.Listener{l.mcp, l.relay, l.portal, l.runners, l.local} {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

// portalOptions gives the portal the services of each capability that some kind has.
func portalOptions(cfg *gateway.Config, svc *services.Services, log *slog.Logger) portal.Options {
	opt := portal.Options{Log: log, Version: version}
	for _, k := range cfg.Kinds {
		if k.Has(unitscap.Name) {
			opt.Units = svc.Units
		}
		if k.Has(cachecap.Name) {
			opt.Cache = svc.Cache
		}
		if k.Has(sharedcap.Name) {
			opt.Changes = svc.Changes
		}
		if k.Has(recordscap.Name) {
			opt.Records = svc.Records
		}
		if k.Has(relaycap.Name) {
			opt.Relay = svc.Relay
		}
	}
	return opt
}

// prepare makes the gateway, its services and the handlers of the side listeners, then probes the gateway.
func prepare(ctx context.Context, cfg gateway.Config, l listeners, log *slog.Logger) (*gateway.Server, map[net.Listener]http.Handler, error) {
	st, err := gateway.OpenState(cfg.StateDir)
	if err != nil {
		return nil, nil, err
	}
	svc := services.New(&cfg, st, log)
	srv, err := gateway.New(cfg, svc.Options(gateway.Options{Log: log, State: st}))
	if err != nil {
		return nil, nil, err
	}
	side := map[net.Listener]http.Handler{}
	if l.relay != nil {
		api, err := srv.NewRelayAPI()
		if err != nil {
			return nil, nil, err
		}
		side[l.relay] = api
	}
	if l.portal != nil {
		pt, err := portal.New(ctx, srv, cfg, svc.Samples, portalOptions(&cfg, svc, log))
		if err != nil {
			return nil, nil, err
		}
		side[l.portal] = pt
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return srv, side, srv.Probe(probeCtx)
}

// serve runs the gateway on its listeners until ctx ends. Then it ends every session.
func serve(ctx context.Context, cfg gateway.Config, l listeners, log *slog.Logger) error {
	srv, side, err := prepare(ctx, cfg, l, log)
	if err != nil {
		l.close()
		return err
	}
	hs := httpServer(srv)
	for sl, h := range side {
		hsSide := httpServer(h)
		go func() { _ = hsSide.Serve(limitListen(sl, maxConns)) }()
		defer func() { _ = hsSide.Close() }()
		what := "portal listening"
		if sl == l.relay {
			what = "relay API listening"
		}
		log.Info(what, "address", sl.Addr().String())
	}
	// The relay API serves now, so the orphans' pushes can go through.
	orphans, err := srv.Recover()
	if err != nil {
		log.Error("crash recovery", "error", err.Error())
	}
	log.Info("crash recovery", "orphans", orphans)
	reapCtx, stopReaper := context.WithCancel(ctx)
	defer stopReaper()
	go srv.RunReaper(reapCtx, reapEvery)
	go srv.RunMeter(reapCtx, meterEvery)
	if pt, ok := side[l.portal].(*portal.Portal); ok {
		go pt.RunPeers(reapCtx)
	}
	// The runners stay connected until the sessions have ended, so each one ends its sessions on the runner.
	runnersCtx, stopRunners := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRunners()
	if l.runners != nil {
		log.Info("remote runners listening", "address", l.runners.Addr().String())
		go func() {
			if err := srv.ServeRunners(runnersCtx, limitListen(l.runners, maxConns)); err != nil {
				log.Error("remote runners", "error", err.Error())
			}
		}()
	}
	if l.local != nil {
		log.Info("runner socket listening", "socket", l.local.Addr().String())
		go func() {
			if err := srv.ServeLocalRunner(runnersCtx, l.local); err != nil {
				log.Error("runner", "error", err.Error())
			}
		}()
	}
	served := make(chan error, 1)
	go func() { served <- hs.Serve(limitListen(l.mcp, maxConns)) }()
	log.Info("gateway listening", "address", l.mcp.Addr().String(), "version", version)
	var serveErr error
	select {
	case serveErr = <-served:
	case <-ctx.Done():
	}
	shutErr := shutdown(ctx, hs, srv)
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	log.Info("gateway stopped")
	return errors.Join(serveErr, shutErr)
}

// shutdown closes the listener first. Open GET streams and long calls end when their sessions end, so the HTTP
// shutdown can finish. A session that an initialize made in between ends in the last step.
func shutdown(ctx context.Context, hs *http.Server, srv *gateway.Server) error {
	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	shut := make(chan error, 1)
	go func() { shut <- hs.Shutdown(shutCtx) }()
	srv.Shutdown()
	err := <-shut
	srv.Shutdown()
	return err
}
