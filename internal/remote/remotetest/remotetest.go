// Package remotetest runs a shared runner for the tests of a gateway: the runner of the gateway's host, with fakes of
// systemd-run and systemctl. Call testcmd.Main with runnertest.Commands first in TestMain.
package remotetest

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runnertest"
)

// token is the shared runner's token in the tests.
const token = "local-runner-token-0123456789abcdef-012345"

// Shared is a shared runner, before it runs. The gateway's config takes Socket and TokenFile as its runner. Fake is
// the folder of the fakes' records.
type Shared struct {
	Socket, TokenFile, Fake string
	Config                  remote.Config
}

// New makes a shared runner with fake systemd tools, for a gateway with the state folder stateDir, and the kinds.
func New(tb testing.TB, stateDir string, kinds map[string]remote.Kind) *Shared {
	tb.Helper()
	dir, err := os.MkdirTemp("", "sr") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &Shared{Socket: filepath.Join(dir, "r.sock"), TokenFile: filepath.Join(dir, "token"), Fake: filepath.Join(dir, "fake")}
	if err := os.MkdirAll(s.Fake, 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(s.TokenFile, []byte(token), 0o600); err != nil {
		tb.Fatal(err)
	}
	s.Config = remote.Config{
		Gateway: "unix:" + s.Socket, Shared: true, Name: "local", TokenFile: s.TokenFile, StateDir: stateDir,
		Group: "switchboard", ReconnectGrace: conf.Duration(time.Minute), Kinds: kinds,
		SystemdRun: runnertest.Link(tb, s.Fake, "systemd-run"), Systemctl: runnertest.Link(tb, s.Fake, "systemctl"),
	}
	return s
}

// Start listens on the socket, serves it with serve, the gateway's ServeLocalRunner, and runs the runner until the
// test ends. stop stops the runner earlier, as systemd does: the runner ends its sessions first.
func (s *Shared) Start(tb testing.TB, serve func(context.Context, net.Listener) error) (stop func()) {
	tb.Helper()
	b, err := json.Marshal(s.Config)
	if err != nil {
		tb.Fatal(err)
	}
	cfg, err := remote.ParseConfig(b)
	if err != nil {
		tb.Fatal(err)
	}
	a, err := remote.New(cfg, "test", nil)
	if err != nil {
		tb.Fatal(err)
	}
	a.Retry = 20 * time.Millisecond
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", s.Socket)
	if err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served, ran := make(chan struct{}), make(chan struct{})
	go func() {
		_ = serve(ctx, l)
		close(served)
	}()
	runCtx, stopRunner := context.WithCancel(ctx)
	go func() {
		_ = a.Run(runCtx)
		close(ran)
	}()
	tb.Cleanup(func() {
		cancel()
		<-ran
		<-served
	})
	return func() {
		stopRunner()
		<-ran
	}
}

// Wait waits until cond holds, such as until the gateway has the runner's kinds.
func Wait(tb testing.TB, what string, cond func() bool) {
	tb.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(30 * time.Second)
	for !cond() {
		select {
		case <-tick.C:
		case <-deadline:
			tb.Fatalf("timed out waiting for %s", what)
		}
	}
}
