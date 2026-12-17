// Command switchboard is the one binary of Switchboard. Its sub-commands are the roles of docs/design.md,
// section 4. So far: "gateway", "relay" and "version".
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

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/portal"
	"github.com/Altirix/switchboard/internal/relay"
	"github.com/Altirix/switchboard/internal/runner"
)

// capabilities are the capabilities that this build knows (docs/design.md, section 3).
func capabilities() map[string]gateway.Factory {
	return map[string]gateway.Factory{
		workspace.Name:  workspace.New,
		relaycap.Name:   relaycap.New,
		storecap.Name:   storecap.New,
		unitscap.Name:   unitscap.New,
		sharedcap.Name:  sharedcap.New,
		cachecap.Name:   cachecap.New,
		recordscap.Name: recordscap.New,
	}
}

// version is set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

const usage = `usage:
  switchboard gateway -config <file>   run the MCP gateway
  switchboard relay -config <file>     run the relay that pushes session branches
  switchboard runner -config <file>    run the root runner that starts servers as systemd units
  switchboard version                  print the version`

// Times of the gateway process.
const (
	probeTimeout = 2 * time.Minute
	reapEvery    = 30 * time.Second
	// meterEvery is the time between two samples of what the servers use.
	meterEvery      = time.Minute
	shutdownTimeout = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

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
	case "gateway":
		return gatewayCommand(ctx, args[1:], stderr)
	case "relay":
		return relayCommand(ctx, args[1:], stderr)
	case "runner":
		return runnerCommand(ctx, args[1:], stderr)
	}
	_, _ = fmt.Fprintln(stderr, usage)
	return 2
}

// configFlag reads the one flag of a role: -config.
func configFlag(name string, args []string, stderr io.Writer) (string, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "the config file (JSON)")
	if err := fs.Parse(args); err != nil || *configPath == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return "", false
	}
	return *configPath, true
}

func relayCommand(ctx context.Context, args []string, stderr io.Writer) int {
	path, ok := configFlag("relay", args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := relay.LoadConfig(path)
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

func runnerCommand(ctx context.Context, args []string, stderr io.Writer) int {
	path, ok := configFlag("runner", args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := runner.LoadConfig(path)
	var l net.Listener
	if err == nil {
		l, err = runner.Listen(ctx, cfg, func(p string) error { return chownGroup(p, cfg.SocketGroup) })
	}
	if err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	log.Info("runner running", "socket", cfg.Socket, "version", version)
	if err := runner.NewServer(cfg, log).Serve(l); err != nil {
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

func gatewayCommand(ctx context.Context, args []string, stderr io.Writer) int {
	configPath, ok := configFlag("gateway", args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := gateway.LoadConfig(configPath)
	if err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	var l listeners
	// listen opens one listener. On an error it closes the ones open so far and logs msg.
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
		cfg.Portal != nil && !listen(&l.portal, cfg.Portal.Listen, "cannot listen for the portal") {
		return 1
	}
	if err := serve(ctx, cfg, l, log); err != nil {
		log.Error("gateway stopped", "error", err.Error())
		return 1
	}
	return 0
}

// listeners are the gateway's listeners. relay and portal are nil when the config has none.
type listeners struct {
	mcp, relay, portal net.Listener
}

func (l listeners) close() {
	for _, ln := range []net.Listener{l.mcp, l.relay, l.portal} {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

// portalOptions gives the portal the state of each capability that some kind has.
func portalOptions(cfg *gateway.Config, log *slog.Logger) portal.Options {
	opt := portal.Options{Log: log, Version: version}
	for _, k := range cfg.Kinds {
		if k.Has(unitscap.Name) {
			opt.Units = unitscap.Open(cfg)
		}
		if k.Has(cachecap.Name) {
			opt.Cache = cachecap.Open(cfg)
		}
		if k.Has(sharedcap.Name) {
			opt.Changes = sharedcap.OpenBook(cfg)
		}
		if k.Has(recordscap.Name) {
			opt.Records = recordscap.OpenBook(cfg)
		}
	}
	return opt
}

// prepare makes the gateway and the handlers of the side listeners, then probes the gateway.
func prepare(ctx context.Context, cfg gateway.Config, l listeners, log *slog.Logger) (*gateway.Server, map[net.Listener]http.Handler, error) {
	srv, err := gateway.New(cfg, gateway.Options{Log: log, Capabilities: capabilities()})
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
		pt, err := portal.New(srv, cfg, storecap.Open(&cfg), portalOptions(&cfg, log))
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
