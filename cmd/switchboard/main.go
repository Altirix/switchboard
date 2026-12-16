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
	"syscall"
	"time"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/portal"
	"github.com/Altirix/switchboard/internal/relay"
)

// capabilities are the capabilities that this build knows (docs/design.md, section 3).
func capabilities() map[string]gateway.Factory {
	return map[string]gateway.Factory{
		workspace.Name: workspace.New,
		relaycap.Name:  relaycap.New,
		storecap.Name:  storecap.New,
		unitscap.Name:  unitscap.New,
	}
}

// version is set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

const usage = `usage:
  switchboard gateway -config <file>   run the MCP gateway
  switchboard relay -config <file>     run the relay that pushes session branches
  switchboard version                  print the version`

// Times of the gateway process.
const (
	probeTimeout    = 2 * time.Minute
	reapEvery       = 30 * time.Second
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
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		log.Error("cannot listen", "error", err.Error())
		return 1
	}
	l := listeners{mcp: ln}
	if cfg.Relay != nil {
		if l.relay, err = (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Relay.Listen); err != nil {
			l.close()
			log.Error("cannot listen for the relay", "error", err.Error())
			return 1
		}
	}
	if cfg.Portal != nil {
		if l.portal, err = (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Portal.Listen); err != nil {
			l.close()
			log.Error("cannot listen for the portal", "error", err.Error())
			return 1
		}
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

// serve runs the gateway on its listeners until ctx ends. Then it ends every session.
func serve(ctx context.Context, cfg gateway.Config, l listeners, log *slog.Logger) error {
	srv, err := gateway.New(cfg, gateway.Options{Log: log, Capabilities: capabilities()})
	if err != nil {
		l.close()
		return err
	}
	side := map[net.Listener]http.Handler{}
	if l.relay != nil {
		api, err := srv.NewRelayAPI()
		if err != nil {
			l.close()
			return err
		}
		side[l.relay] = api
	}
	if l.portal != nil {
		opt := portal.Options{Log: log}
		for _, k := range cfg.Kinds {
			if k.Has(unitscap.Name) {
				opt.Units = unitscap.Open(&cfg)
			}
		}
		pt, err := portal.New(srv, cfg, storecap.Open(&cfg), opt)
		if err != nil {
			l.close()
			return err
		}
		side[l.portal] = pt
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	err = srv.Probe(probeCtx)
	cancel()
	if err != nil {
		l.close()
		return err
	}
	hs := httpServer(srv)
	ln := l.mcp
	for sl, h := range side {
		hsSide := httpServer(h)
		go func() { _ = hsSide.Serve(sl) }()
		defer func() { _ = hsSide.Close() }()
		log.Info(map[bool]string{true: "relay API listening", false: "portal listening"}[sl == l.relay], "address", sl.Addr().String())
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
	served := make(chan error, 1)
	go func() { served <- hs.Serve(ln) }()
	log.Info("gateway listening", "address", ln.Addr().String(), "version", version)
	var serveErr error
	select {
	case serveErr = <-served:
	case <-ctx.Done():
	}
	// Close the listener first. Open GET streams and long calls end when their sessions end, so the HTTP shutdown
	// can finish. A session that an initialize made in between ends in the last step.
	shutCtx, cancelShut := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancelShut()
	shut := make(chan error, 1)
	go func() { shut <- hs.Shutdown(shutCtx) }()
	srv.Shutdown()
	shutErr := <-shut
	srv.Shutdown()
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	log.Info("gateway stopped")
	return errors.Join(serveErr, shutErr)
}

// httpServer serves h. A client that does not send its headers in 10 seconds is cut off.
func httpServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
}
