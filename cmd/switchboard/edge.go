package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/edge"
)

// edgeDrain is the time that running calls get at a stop. The sockets of systemd stay open, so new clients wait.
const edgeDrain = 30 * time.Second

func edgeCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f, ok := parseRoleFlags("edge", args, stderr)
	if !ok {
		return 2
	}
	cfg, err := edge.LoadConfig(f.config)
	if f.check {
		return reportCheck("edge", f.config, edgeHostChecks, err, stdout, stderr)
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err == nil {
		err = serveEdge(ctx, cfg, log)
	}
	if err != nil {
		log.Error("edge stopped", "error", err.Error())
		return 1
	}
	log.Info("edge stopped")
	return 0
}

// serveEdge serves each listener of the config until ctx ends, and then lets the running calls end.
func serveEdge(ctx context.Context, cfg edge.Config, log *slog.Logger) error {
	passed, err := systemdListeners(os.Getenv, os.Getpid(), 3)
	if err != nil {
		return err
	}
	e := edge.New(cfg, edge.Options{Log: log, Version: version})
	open := map[net.Listener]http.Handler{}
	defer func() {
		for ln := range open {
			_ = ln.Close()
		}
	}()
	listen := func(what, address string, h http.Handler) error {
		ln := passed[what]
		if address != edge.AddressSystemd {
			if ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", address); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		if ln == nil {
			return fmt.Errorf("listener %s: systemd gave no socket with this name", what)
		}
		open[ln] = h
		log.Info("edge listening", "listener", what, "address", ln.Addr().String(), "version", version)
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Listeners)) {
		if err := listen(name, cfg.Listeners[name].Address, e.Handler(cfg.Listeners[name])); err != nil {
			return err
		}
	}
	if cfg.Metrics != "" {
		if err := listen("metrics", cfg.Metrics, e.Metrics()); err != nil {
			return err
		}
	}
	return serveAll(ctx, open)
}

// serveAll serves each handler until ctx ends or one listener fails.
func serveAll(ctx context.Context, open map[net.Listener]http.Handler) error {
	served := make(chan error, len(open))
	servers := make([]*http.Server, 0, len(open))
	for ln, h := range open {
		hs := httpServer(h)
		servers = append(servers, hs)
		go func() { served <- hs.Serve(limitListen(ln, maxConns)) }()
	}
	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), edgeDrain)
	defer cancel()
	var wg sync.WaitGroup
	for _, hs := range servers {
		wg.Go(func() {
			if hs.Shutdown(drain) != nil {
				// A call that needs longer ends with its connection.
				_ = hs.Close()
			}
		})
	}
	wg.Wait()
	return err
}

// systemdListeners gives the sockets that systemd passed to this process, by FileDescriptorName (sd_listen_fds(3)).
// first is the first file descriptor: 3 for systemd.
func systemdListeners(getenv func(string) string, pid, first int) (map[string]net.Listener, error) {
	if getenv("LISTEN_PID") != strconv.Itoa(pid) {
		return map[string]net.Listener{}, nil
	}
	n, err := strconv.Atoi(getenv("LISTEN_FDS"))
	names := strings.Split(getenv("LISTEN_FDNAMES"), ":")
	if err != nil || n != len(names) {
		return nil, errors.New("systemd's LISTEN_FDS and LISTEN_FDNAMES do not fit")
	}
	out := map[string]net.Listener{}
	for i, name := range names {
		f := os.NewFile(uintptr(first+i), name)
		ln, err := net.FileListener(f)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("the socket %s of systemd: %w", name, err)
		}
		out[name] = ln
	}
	return out, nil
}
