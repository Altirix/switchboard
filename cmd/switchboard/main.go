// Command switchboard is the one binary of Switchboard. Its sub-commands are the roles of docs/design.md,
// section 4. So far: "gateway" and "version".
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

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

// capabilities are the capabilities that this build knows (docs/design.md, section 3).
func capabilities() map[string]gateway.Factory {
	return map[string]gateway.Factory{
		workspace.Name: workspace.New,
	}
}

// version is set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

const usage = `usage:
  switchboard gateway -config <file>   run the MCP gateway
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
	}
	_, _ = fmt.Fprintln(stderr, usage)
	return 2
}

func gatewayCommand(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "the gateway's config file (JSON)")
	if err := fs.Parse(args); err != nil || *configPath == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := gateway.LoadConfig(*configPath)
	if err != nil {
		log.Error("cannot start", "error", err.Error())
		return 1
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		log.Error("cannot listen", "error", err.Error())
		return 1
	}
	if err := serve(ctx, cfg, ln, log); err != nil {
		log.Error("gateway stopped", "error", err.Error())
		return 1
	}
	return 0
}

// serve runs the gateway on ln until ctx ends, then ends every session.
func serve(ctx context.Context, cfg gateway.Config, ln net.Listener, log *slog.Logger) error {
	srv, err := gateway.New(cfg, gateway.Options{Log: log, Capabilities: capabilities()})
	if err != nil {
		_ = ln.Close()
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	err = srv.Probe(probeCtx)
	cancel()
	if err != nil {
		_ = ln.Close()
		return err
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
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
